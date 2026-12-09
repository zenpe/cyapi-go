package sourcerecommendation

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"cyapi-go/internal/sourcecheck"
)

type AutomaticOptions struct {
	Enabled       bool
	FullInterval  time.Duration
	WatchInterval time.Duration
	Policy        Policy
}
type PlatformStatus struct {
	TargetSHA256       string        `json:"targetSha256"`
	TargetPath         string        `json:"targetPath,omitempty"`
	Mode               string        `json:"mode,omitempty"`
	Health             string        `json:"health"`
	Stale              bool          `json:"stale"`
	DecisionReason     string        `json:"decisionReason"`
	Evidence           *Evidence     `json:"evidence,omitempty"`
	Baseline           *Evidence     `json:"baseline,omitempty"`
	Candidate          *Target       `json:"candidate,omitempty"`
	CandidateEvidence  *Evidence     `json:"candidateEvidence,omitempty"`
	CandidateLookahead int           `json:"candidateLookahead,omitempty"`
	Confirmation       *Confirmation `json:"confirmation,omitempty"`
	NextCheck          time.Time     `json:"nextCheck"`
	FailedChecks       int           `json:"failedChecks,omitempty"`
}
type scanItem struct {
	Platform string `json:"platform"`
	Target   Target `json:"target"`
}
type AutomaticRuntime struct {
	Policy             string                     `json:"policy"`
	ControlRevision    uint64                     `json:"controlRevision"`
	Platforms          map[string]*PlatformStatus `json:"platforms"`
	Queue              []scanItem                 `json:"queue"`
	Done               map[string]bool            `json:"done"`
	Generation         string                     `json:"generation"`
	FullDue            time.Time                  `json:"fullDue"`
	SliceStarted       time.Time                  `json:"sliceStarted"`
	ResumeAt           time.Time                  `json:"resumeAt"`
	LastAttempt        time.Time                  `json:"lastAttempt"`
	LastCompleted      time.Time                  `json:"lastCompleted"`
	RetryAt            time.Time                  `json:"retryAt"`
	Failures           int                        `json:"failures"`
	LastError          string                     `json:"lastError"`
	ActiveReused       bool                       `json:"activeReused,omitempty"`
	ForceFresh         map[string]bool            `json:"forceFresh,omitempty"`
	ActiveRunID        string                     `json:"activeRunId"`
	ActivePlatform     string                     `json:"activePlatform"`
	ActiveItems        []scanItem                 `json:"activeItems,omitempty"`
	ActiveRevision     uint64                     `json:"activeRevision"`
	RequestedID        string                     `json:"requestedId"`
	ClientCheckPending bool                       `json:"clientCheckPending"`
	LastClientCheck    time.Time                  `json:"lastClientCheck"`
	MetadataIndex      int                        `json:"metadataIndex"`
	MetadataDue        time.Time                  `json:"metadataDue"`
	LastEarlyScan      time.Time                  `json:"lastEarlyScan"`
	CompletedTasks     int64                      `json:"completedTasks"`
	ResourceBytes      int64                      `json:"resourceBytes"`
}
type Automatic struct {
	Store        *Store
	Controller   *sourcecheck.Controller
	Options      AutomaticOptions
	Metadata     sourcecheck.MetadataLoader
	Log          *slog.Logger
	Now          func() time.Time
	mu           sync.Mutex
	metadataBusy bool
}

func (a *Automatic) now() time.Time {
	if a.Now != nil {
		return a.Now().UTC()
	}
	return time.Now().UTC()
}
func (a *Automatic) runtime() (AutomaticRuntime, error) {
	var r AutomaticRuntime
	e := automaticJSON(a.Store.autoPath("runtime.json"), &r)
	if e != nil && !errors.Is(e, os.ErrNotExist) {
		return r, e
	}
	if r.Platforms == nil {
		r.Platforms = map[string]*PlatformStatus{}
	}
	if r.ForceFresh == nil {
		r.ForceFresh = map[string]bool{}
		if r.RequestedID != "" {
			r.ForceFresh["qq"], r.ForceFresh["netease"] = true, true
		}
	}
	if r.Done == nil {
		r.Done = map[string]bool{}
	}
	for _, p := range []string{"qq", "netease"} {
		if r.Platforms[p] == nil {
			r.Platforms[p] = &PlatformStatus{Health: "unavailable"}
		}
	}
	if r.Policy != a.Options.Policy.Fingerprint() {
		for _, p := range r.Platforms {
			p.Confirmation = nil
			p.Candidate = nil
			p.FailedChecks = 0
			p.NextCheck = time.Time{}
			p.DecisionReason = "awaiting_check"
		}
		r.FullDue = a.now()
		r.Policy = a.Options.Policy.Fingerprint()
	}
	for _, status := range r.Platforms {
		status.Candidate = nil
		status.Confirmation = nil
	}
	return r, nil
}
func (a *Automatic) load() (AutomaticState, Plan, AutomaticRuntime, error) {
	unlock, e := a.Store.lock(context.Background())
	if e != nil {
		return AutomaticState{}, Plan{}, AutomaticRuntime{}, e
	}
	defer unlock()
	st, e := a.Store.automaticState()
	if e != nil {
		return st, Plan{}, AutomaticRuntime{}, e
	}
	p := Plan{Targets: map[string]Target{}}
	if st.CurrentPlanID != "" {
		p, e = a.Store.plan(st.CurrentPlanID)
		if e != nil {
			return st, p, AutomaticRuntime{}, e
		}
	}
	r, e := a.runtime()
	return st, p, r, e
}
func (a *Automatic) save(r AutomaticRuntime) error {
	unlock, e := a.Store.lock(context.Background())
	if e != nil {
		return e
	}
	defer unlock()
	return saveJSON(a.Store.autoPath("runtime.json"), r)
}
func (a *Automatic) Run(ctx context.Context) {
	a.mu.Lock()
	_, _, r, e := a.load()
	if e == nil {
		// Preserve a persisted explicit cancellation for Tick to consume;
		// restarting must not turn the canceled batch back into queued work.
		explicitlyCanceled := false
		if r.ActiveRunID != "" {
			if report, err := a.Store.Checks.Report(r.ActiveRunID); err == nil {
				explicitlyCanceled = report.State == "canceled" && report.CancellationReason == "user"
			}
		}
		if !explicitlyCanceled {
			r.requeueActive()
			r.ActiveRunID = ""
			r.ActivePlatform = ""
		}
		for _, p := range r.Platforms {
			p.Confirmation = nil
		}
		e = a.save(r)
	}
	a.mu.Unlock()
	if e != nil && a.Log != nil {
		a.Log.Error("automatic recommendation recovery failed", "error", e)
	}
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		if e = a.Tick(ctx); e != nil && a.Log != nil {
			a.Log.Warn("automatic recommendation deferred", "error", e)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
func (a *Automatic) deferFailure(r AutomaticRuntime, e error) error {
	r.Failures++
	n := r.Failures
	if n > 4 {
		n = 4
	}
	r.RetryAt = a.now().Add(time.Duration(1<<uint(n-1)) * 10 * time.Minute)
	if p := r.Platforms[r.ActivePlatform]; p != nil && len(r.ActiveItems) == 0 {
		p.NextCheck = r.RetryAt
		p.DecisionReason = "check_failed_retry_scheduled"
	}
	r.requeueActive()
	r.LastError = "automatic_check_failed"
	r.ActiveRunID = ""
	r.ActivePlatform = ""
	for _, p := range r.Platforms {
		p.Confirmation = nil
	}
	if save := a.save(r); save != nil {
		return save
	}
	return e
}
func (a *Automatic) Tick(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	st, plan, r, e := a.load()
	if e != nil {
		return e
	}
	now := a.now()
	targetChanged := false
	for _, platform := range []string{"qq", "netease"} {
		target := plan.Targets[platform]
		if r.Platforms[platform].TargetSHA256 != target.SHA256 {
			r.dropPlatform(platform)
			r.Platforms[platform] = &PlatformStatus{TargetSHA256: target.SHA256, Health: "unavailable", DecisionReason: "awaiting_check", NextCheck: now}
			if target.SHA256 != "" {
				r.ForceFresh[platform] = true
			}
			if target.SHA256 == "" {
				delete(r.Done, "platform:"+platform)
				r.FullDue = now
			}
			targetChanged = true
		}
	}
	if targetChanged {
		if err := a.save(r); err != nil {
			return err
		}
	}
	if r.syncControlRevision(st.ControlRevision) {
		if e := a.save(r); e != nil {
			return e
		}
	}
	if !a.Options.Enabled || st.Paused {
		if r.ActiveRunID != "" {
			_ = a.Controller.Interrupt(r.ActiveRunID)
			r.requeueActive()
			r.ActiveRunID = ""
			r.ActivePlatform = ""
			for _, p := range r.Platforms {
				p.Confirmation = nil
			}
			return a.save(r)
		}
		return nil
	}
	if r.ActiveRunID != "" {
		report, e := a.Store.Checks.Report(r.ActiveRunID)
		if e != nil {
			return a.deferFailure(r, e)
		}
		if report.State == "running" {
			return nil
		}
		if !r.ActiveReused {
			r.CompletedTasks += int64(report.Completed)
			for _, result := range report.Results {
				r.ResourceBytes += int64(result.Resource.Bytes)
			}
		}
		if report.State == "canceled" && report.CancellationReason == "user" {
			// An explicit task cancellation ends this automatic cycle. It is
			// neither source evidence nor a transient failure to requeue.
			r.ActiveRunID = ""
			r.ActivePlatform = ""
			r.ActiveItems = nil
			r.Queue = nil
			r.RequestedID = ""
			r.ForceFresh = map[string]bool{}
			r.ClientCheckPending = false
			r.FullDue = now.Add(a.Options.FullInterval)
			r.RetryAt = time.Time{}
			r.Failures = 0
			r.LastError = ""
			for _, status := range r.Platforms {
				status.FailedChecks = 0
				status.NextCheck = now.Add(a.Options.WatchInterval)
				status.DecisionReason = "check_canceled"
			}
			return a.save(r)
		}
		platform := r.ActivePlatform
		if st.ControlRevision != r.ActiveRevision {
			r.requeueActive()
			r.ActiveRunID = ""
			r.ActivePlatform = ""
			return a.save(r)
		}
		evidenceAt := now
		var reusedTarget *Target
		if r.ActiveReused {
			_, version, err := a.Store.Checks.Samples(ctx)
			if err != nil {
				return err
			}
			var ok bool
			target := plan.Targets[platform]
			if len(r.ActiveItems) > 0 {
				target = r.ActiveItems[0].Target
			}
			reusedTarget = &target
			evidenceAt, ok = a.reuseTime(report, target, platform, version, now)
			if !ok {
				r.requeueActive()
				r.ActiveRunID, r.ActivePlatform, r.ActiveReused = "", "", false
				return a.save(r)
			}
		}
		observations, e := Evaluate(report, platform, a.Options.Policy, now)
		if e != nil {
			return a.deferFailure(r, e)
		}
		if reusedTarget != nil {
			// A manual full report may contain many scripts. Consume only the
			// scheduled group, preserving one-candidate discovery semantics.
			for _, x := range observations {
				if x.Target == *reusedTarget {
					observations = []Evidence{x}
					break
				}
			}
		}
		discovery := len(r.ActiveItems) > 0
		if !r.ActiveReused {
			r.LastCompleted = now
		}
		r.ActiveReused = false
		status := r.Platforms[platform]
		var current *Evidence
		for i := range observations {
			x := &observations[i]
			if t, ok := plan.Targets[platform]; ok && x.Target == t {
				current = x
			}
		}
		policies, pe := a.Store.AutomaticPolicies(ctx)
		if pe != nil {
			return a.deferFailure(r, pe)
		}
		if current != nil {
			status.NextCheck = evidenceAt.Add(a.Options.WatchInterval)
			previous := status.Evidence
			if previous == nil || previous.Target != current.Target || previous.SampleVersion != current.SampleVersion || previous.ProbeVersion != current.ProbeVersion || now.Before(previous.CheckedAt) || now.Sub(previous.CheckedAt) > a.Options.Policy.MaxAge {
				status.FailedChecks = 0
			}
			status.TargetSHA256 = current.Target.SHA256
			status.Evidence = current
			switch {
			case policies.IsBlocked(platform, current.Target.Path, current.Target.SHA256):
				status.FailedChecks = 2
				status.Health = "degraded"
				status.DecisionReason = "blocked_by_policy"
				if st.Mode(platform) == "auto" && !discovery {
					r.FullDue = now
					delete(r.Done, "platform:"+platform)
					r.Generation = ""
				}
			case current.P >= a.Options.Policy.MinPositive:
				status.FailedChecks = 0
				status.Health = "available"
				status.DecisionReason = "current_source_healthy"
				r.dropPlatform(platform)
			case current.E > 0:
				// Restricted probe evidence does not prove a source failure.
				status.FailedChecks = 0
				status.Health = "limited"
				status.DecisionReason = "probe_limited"
				r.dropPlatform(platform)
			default:
				status.Health = "degraded"
				alreadySearching := status.FailedChecks >= 2
				if !alreadySearching {
					status.FailedChecks++
				}
				if status.FailedChecks == 1 {
					status.DecisionReason = "awaiting_failure_recheck"
					status.NextCheck = now.Add(time.Minute)
				} else {
					if st.Mode(platform) == "pinned" {
						status.DecisionReason = "pinned_source_unhealthy"
					} else {
						status.DecisionReason = "searching_replacement"
						if !discovery && !alreadySearching {
							r.FullDue = now
							// Reopen this platform even if the other platform's search
							// is still using the queue from an earlier publication.
							delete(r.Done, "platform:"+platform)
							r.Generation = ""
						}
					}
				}
			}
		}
		// Keep a qualifying incumbent. Only initial selection, a twice-failed
		// incumbent, or a blocked incumbent permits publication; pinned platforms never auto-replace.
		incumbentBlocked := policies.IsBlocked(platform, plan.Targets[platform].Path, plan.Targets[platform].SHA256)
		canSelect := st.Mode(platform) == "auto" && (plan.Targets[platform].SHA256 == "" || incumbentBlocked || (current != nil && status.FailedChecks >= 2))
		if canSelect {
			var winner *Evidence
			if prev := status.CandidateEvidence; prev != nil && prev.SampleVersion == sampleVersionFor(observations, prev.SampleVersion) && !policies.IsBlocked(platform, prev.Target.Path, prev.Target.SHA256) && now.Sub(prev.StartedAt) <= a.Options.Policy.MaxAge && prev.Target != plan.Targets[platform] {
				cp := *prev
				winner = &cp
			}
			for i := range observations {
				x := observations[i]
				if x.Target == plan.Targets[platform] || x.P < a.Options.Policy.MinPositive || policies.IsBlocked(platform, x.Target.Path, x.Target.SHA256) {
					continue
				}
				if winner == nil || evidenceBetter(x, *winner) {
					cp := x
					winner = &cp
				}
			}
			selected := false
			if winner != nil {
				needsLookahead := discovery && r.hasPlatform(platform) && (winner.P < winner.N || (winner.ThirdParty > 0 && winner.OfficialHosts == 0))
				if needsLookahead {
					if status.CandidateEvidence == nil {
						status.CandidateLookahead = 2
					} else {
						status.CandidateLookahead--
					}
				}
				if needsLookahead && status.CandidateLookahead > 0 {
					t := winner.Target
					status.Candidate = &t
					status.CandidateEvidence = winner
					status.DecisionReason = "comparing_candidates"
				} else {
					expected := st
					expected.ControlRevision = r.ActiveRevision
					_, e = a.Store.AutomaticPublish(ctx, expected, platform, *winner, plan.Targets[platform].SHA256, a.Options.Policy, now, a.Options.Enabled)
					if e != nil {
						status.Candidate = nil
						status.CandidateEvidence = nil
						status.CandidateLookahead = 0
						status.DecisionReason = "publication_inputs_changed"
						// Retry discovery after backoff instead of losing the final candidate.
						r.FullDue = now
						return a.deferFailure(r, e)
					}
					status.TargetSHA256 = winner.Target.SHA256
					status.Evidence = winner
					status.Health = "available"
					status.NextCheck = evidenceAt.Add(a.Options.WatchInterval)
					status.FailedChecks = 0
					status.Candidate = nil
					status.CandidateEvidence = nil
					status.CandidateLookahead = 0
					status.DecisionReason = "initial_source_selected"
					if plan.Targets[platform].SHA256 != "" {
						status.DecisionReason = "replaced_after_failed_recheck"
					}
					r.dropPlatform(platform)
					selected = true
				}
			}
			if !selected && status.CandidateEvidence == nil {
				if plan.Targets[platform].SHA256 == "" {
					status.DecisionReason = "searching_initial_source"
				}
				if discovery && !r.hasPlatform(platform) {
					status.DecisionReason = "no_eligible_source"
				}
			}
		}
		if !discovery || !r.hasPlatform(platform) || status.Health == "available" {
			delete(r.ForceFresh, platform)
		}
		if len(r.ForceFresh) == 0 {
			r.RequestedID = ""
		}
		if discovery && len(r.Queue) == 0 {
			// Advance from completion too: an inherited queue may have an
			// already-expired deadline and must not restart immediately.
			r.FullDue = now.Add(a.Options.FullInterval)
		}
		r.ActiveRunID, r.ActivePlatform = "", ""
		r.ActiveItems = nil
		r.Failures = 0
		r.LastError = ""
		return a.save(r)
	}
	if now.Before(r.RetryAt) || a.Controller.ActiveID() != "" {
		return nil
	}
	dirty := false
	// Retire legacy background discovery for published platforms. Only a
	// confirmed failure may open replacement search; manual reports are separate.
	for platform, target := range plan.Targets {
		if target.SHA256 != "" && r.Platforms[platform].FailedChecks < 2 && (!r.Done["platform:"+platform] || r.hasPlatform(platform)) {
			dirty = true
			r.dropPlatform(platform)
		}
	}
	if r.ClientCheckPending {
		// Advance ordinary scheduling, preserving the scan queue, backoff,
		// slice budget and pending failure rechecks.
		r.ClientCheckPending = false
		r.FullDue = now
		for _, status := range r.Platforms {
			status.NextCheck = time.Time{}
		}
		if e := a.save(r); e != nil {
			return e
		}
	}
	// Refresh one old sample at a time; metadata I/O is bounded and never becomes
	// a script failure. Compare stable fields, not the refresh timestamp.
	if a.Metadata != nil && !a.metadataBusy && !now.Before(r.MetadataDue) {
		set, version, e := a.Store.Checks.Samples(ctx)
		if e != nil {
			return a.deferFailure(r, e)
		}
		if r.MetadataIndex < len(set.Samples) {
			index := r.MetadataIndex
			old := set.Samples[index]
			work, cancel := context.WithTimeout(ctx, 8*time.Second)
			a.metadataBusy = true
			a.mu.Unlock()
			m, err := a.Metadata(work, old.Platform, old.TrackID)
			cancel()
			a.mu.Lock()
			a.metadataBusy = false
			if ctx.Err() != nil {
				return ctx.Err()
			}
			latestState, _, latestRuntime, loadErr := a.load()
			if loadErr != nil {
				return loadErr
			}
			if latestState.ControlRevision != st.ControlRevision || latestState.CurrentPlanID != st.CurrentPlanID || latestState.Paused {
				return nil
			}
			// Preserve requests and worker changes admitted while I/O ran.
			r = latestRuntime
			if err == nil {
				next, err := sourcecheck.SampleFromMetadata(old.Platform, m)
				if err == nil {
					next.ID = old.ID
					next.Enabled = old.Enabled
					next.DurationEvidence = old.DurationEvidence
					if next.ExpectedDurationMS != nil && next.DurationEvidence == "" {
						next.DurationEvidence = "official song-detail metadata"
					}
					ob, _ := json.Marshal(old)
					nb, _ := json.Marshal(next)
					if !bytesEqual(ob, nb) {
						_, _, err = a.Store.Checks.ChangeSamples(ctx, version, func(s *sourcecheck.SampleSet) error { s.Samples[index] = next; return nil })
					}
				}
				if err != nil {
					r.LastError = "sample_metadata_refresh_failed"
				}
			} else {
				r.LastError = "sample_metadata_refresh_failed"
			}
			r.MetadataIndex++
			if r.MetadataIndex >= len(set.Samples) {
				r.MetadataIndex = 0
				r.MetadataDue = now.Add(6 * time.Hour)
			}
			return a.save(r)
		}
		dirty = true
		r.MetadataIndex = 0
		r.MetadataDue = now.Add(6 * time.Hour)
	}
	var platform string
	var candidates []Target
	full := false
	catalogChanged := false
	policies, pe := a.Store.AutomaticPolicies(ctx)
	if pe != nil {
		return a.deferFailure(r, pe)
	}
	for _, p := range []string{"qq", "netease"} {
		t := plan.Targets[p]
		if st.Mode(p) == "auto" && t.SHA256 != "" && policies.IsBlocked(p, t.Path, t.SHA256) {
			if r.Platforms[p].FailedChecks < 2 {
				r.Platforms[p].FailedChecks = 2
				r.Platforms[p].DecisionReason = "blocked_by_policy"
				r.FullDue = now
				delete(r.Done, "platform:"+p)
				r.Generation = ""
				dirty = true
			}
		}
	}
	if len(r.Queue) == 0 && now.Before(r.FullDue) && !now.Before(r.ResumeAt) {
		needsSource := false
		for _, p := range []string{"qq", "netease"} {
			if st.Mode(p) == "auto" && (plan.Targets[p].SHA256 == "" || r.Platforms[p].FailedChecks >= 2) {
				needsSource = true
			}
		}
		if needsSource {
			// Read only the local snapshot metadata. Full verification remains
			// at batch preparation; healthy platforms never start discovery.
			snapshot, err := a.Store.Sources.Current()
			if err != nil {
				return a.deferFailure(r, err)
			}
			catalogChanged = r.Generation != "" && snapshot.Manifest.Generation != r.Generation
			snapshot.Close()
		}
	}
	// Normal watches inspect only the incumbent, including one scheduled recheck.
	for _, p := range []string{"qq", "netease"} {
		if st.Mode(p) == "paused" {
			continue
		}
		if st.Mode(p) == "auto" && policies.IsBlocked(p, plan.Targets[p].Path, plan.Targets[p].SHA256) {
			continue
		}
		status := r.Platforms[p]
		if !now.Before(status.NextCheck) && plan.Targets[p].SHA256 != "" {
			platform = p
			break
		}
	}
	if platform == "" && (!now.Before(r.FullDue) || len(r.Queue) > 0 || r.RequestedID != "" || catalogChanged) && !now.Before(r.ResumeAt) {
		manifest, e := a.Store.Sources.Status(ctx)
		if e != nil {
			return a.deferFailure(r, e)
		}
		if len(r.Queue) == 0 || manifest.Generation != r.Generation {
			dirty = true
			if len(r.Queue) == 0 {
				if !catalogChanged {
					r.Done = map[string]bool{}
				}
				r.SliceStarted = time.Time{}
				r.FullDue = now.Add(a.Options.FullInterval)
			}
			r.Generation = manifest.Generation
			r.Queue = nil
			for _, p := range []string{"qq", "netease"} {
				if st.Mode(p) != "auto" {
					continue
				}
				if plan.Targets[p].SHA256 != "" && r.Platforms[p].FailedChecks < 2 {
					continue
				}
				if r.Done["platform:"+p] {
					continue
				}
				for _, f := range manifest.Files {
					if strings.HasSuffix(f.Path, ".js") {
						if policies.IsBlocked(p, f.Path, f.SHA256) {
							continue
						}
						t := Target{f.Path, f.SHA256, scriptName(f.Path)}
						key := p + f.Path + f.SHA256
						if !r.Done[key] && t != plan.Targets[p] {
							r.Queue = append(r.Queue, scanItem{p, t})
						}
					}
				}
			}
			sort.SliceStable(r.Queue, func(i, j int) bool {
				pi := policies.IsPreferred(r.Queue[i].Platform, r.Queue[i].Target.Path)
				pj := policies.IsPreferred(r.Queue[j].Platform, r.Queue[j].Target.Path)
				if pi != pj {
					return pi
				}
				return r.Queue[i].Platform+r.Queue[i].Target.Path < r.Queue[j].Platform+r.Queue[j].Target.Path
			})
		}
		if len(r.Queue) > 0 {
			for _, item := range r.Queue {
				// Wait for the incumbent recheck before spending resources on its alternatives.
				if r.Platforms[item.Platform].FailedChecks == 1 {
					continue
				}
				if platform == "" || r.Platforms[item.Platform].FailedChecks >= 2 {
					platform = item.Platform
					full = true
				}
				if r.Platforms[item.Platform].FailedChecks >= 2 {
					break
				}
			}
		}
	}
	if platform == "" {
		if !dirty && r.RequestedID == "" && len(r.ForceFresh) == 0 {
			return nil
		}
		r.RequestedID = ""
		r.ForceFresh = map[string]bool{}
		return a.save(r)
	}
	set, sampleVersion, e := a.Store.Checks.Samples(ctx)
	if e != nil {
		return a.deferFailure(r, e)
	}
	n := 0
	for _, s := range set.Samples {
		if s.Enabled && s.Platform == platform {
			n++
		}
	}
	if n < a.Options.Policy.MinSamples {
		delete(r.ForceFresh, platform)
		if len(r.ForceFresh) == 0 {
			r.RequestedID = ""
		}
		status := r.Platforms[platform]
		status.Confirmation = nil
		status.DecisionReason = "insufficient_samples"
		status.NextCheck = now.Add(a.Options.WatchInterval)
		if full {
			r.dropPlatform(platform)
		}
		return a.save(r)
	}
	// One candidate per discovery batch lets initial selection stop early.
	if full {
		remaining := make([]scanItem, 0, len(r.Queue))
		for _, item := range r.Queue {
			if item.Platform == platform && len(r.ActiveItems) == 0 {
				r.ActiveItems = append(r.ActiveItems, item)
				r.Done[item.Platform+item.Target.Path+item.Target.SHA256] = true
				if item.Target != plan.Targets[platform] {
					candidates = append(candidates, item.Target)
				}
			} else {
				remaining = append(remaining, item)
			}
		}
		r.Queue = remaining
	}
	selections := []sourcecheck.ScriptSelection{}
	// Replacement batches recheck the incumbent so recovery stops the search,
	// unless the incumbent is blocked by administrative policy.
	if t := plan.Targets[platform]; t.SHA256 != "" && !policies.IsBlocked(platform, t.Path, t.SHA256) && (!full || r.Platforms[platform].FailedChecks >= 2) {
		selections = append(selections, sourcecheck.ScriptSelection{Path: t.Path, SHA256: t.SHA256, Archived: true})
	}
	for _, t := range candidates {
		if t != plan.Targets[platform] {
			selections = append(selections, sourcecheck.ScriptSelection{Path: t.Path, SHA256: t.SHA256, MinPositive: a.Options.Policy.MinPositive})
		}
	}
	if len(selections) == 0 {
		r.ActiveItems = nil
		return a.save(r)
	}
	budget := time.Duration(n*len(selections))*sourcecheck.TaskTimeout + time.Minute
	if full {
		if r.SliceStarted.IsZero() {
			r.SliceStarted = now
		}
		if now.Sub(r.SliceStarted)+budget > 3*time.Hour {
			r.requeueActive()
			r.ResumeAt = now.Add(10 * time.Minute)
			r.SliceStarted = time.Time{}
			return a.save(r)
		}
	}
	r.ActivePlatform = platform
	r.ActiveReused = false
	// Reuse ordinary watches and initial candidates only. Rechecks and
	// replacement batches must observe the incumbent afresh.
	status := r.Platforms[platform]
	if !r.ForceFresh[platform] && status.FailedChecks == 0 && len(selections) == 1 && (full || status.DecisionReason != "awaiting_check") {
		target := plan.Targets[platform]
		if full {
			target = candidates[0]
		}
		exclude := ""
		if previous := r.Platforms[platform].Evidence; previous != nil {
			exclude = previous.RunID
		}
		if id := a.reusableReport(ctx, target, platform, sampleVersion, exclude, now); id != "" {
			r.ActiveRunID, r.ActiveRevision, r.ActiveReused = id, st.ControlRevision, true
			return a.save(r)
		}
	}
	id, _, e := a.Controller.Start(ctx, sourcecheck.RunOptions{Platform: platform, Selections: selections, Timeout: budget})
	if errors.Is(e, sourcecheck.ErrBusy) {
		r.ActivePlatform = ""
		r.requeueActive()
		return a.save(r)
	}
	if e != nil {
		return a.deferFailure(r, e)
	}
	r.ActiveRunID = id
	r.ActivePlatform = platform
	r.ActiveRevision = st.ControlRevision
	r.LastAttempt = now
	return a.save(r)
}
func bytesEqual(a, b []byte) bool { return string(a) == string(b) }
func (a *Automatic) Request(ctx context.Context, in ControlInput) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, _, r, e := a.load()
	if e != nil {
		return "", e
	}
	if st.CurrentPlanID != in.ExpectedPlanID || st.ControlRevision != in.ExpectedRevision || !a.Options.Enabled || st.Paused {
		return "", ErrConflict
	}
	if in.Platform != "" && in.Platform != "qq" && in.Platform != "netease" {
		return "", ErrInvalid
	}
	if in.Platform != "" && st.Mode(in.Platform) == "paused" {
		return "", ErrConflict
	}
	r.syncControlRevision(st.ControlRevision)
	if r.RequestedID != "" {
		return r.RequestedID, nil
	}
	if a.Controller.ActiveID() != "" || r.ActiveRunID != "" {
		return "", sourcecheck.ErrBusy
	}
	r.RequestedID, e = newID("check-")
	if e != nil {
		return "", e
	}
	r.RetryAt = time.Time{}
	if in.Platform != "" {
		if r.ForceFresh == nil {
			r.ForceFresh = map[string]bool{}
		}
		r.ForceFresh[in.Platform] = true
		r.Platforms[in.Platform].NextCheck = time.Time{}
	} else {
		r.ForceFresh = map[string]bool{"qq": true, "netease": true}
		for _, status := range r.Platforms {
			status.NextCheck = time.Time{}
		}
	}
	e = a.save(r)
	return r.RequestedID, e
}
func (a *Automatic) Status(ctx context.Context, private bool) (map[string]any, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, p, r, e := a.load()
	if e != nil {
		return nil, e
	}
	now := a.now()
	platforms := map[string]any{}
	for _, platform := range []string{"qq", "netease"} {
		status := r.Platforms[platform]
		status.Stale = status.Evidence != nil && (now.Before(status.Evidence.CheckedAt) || now.Sub(status.Evidence.CheckedAt) > a.Options.Policy.MaxAge)
		if p.Targets[platform].SHA256 != status.TargetSHA256 {
			status = &PlatformStatus{TargetSHA256: p.Targets[platform].SHA256, Health: "unavailable", Stale: false, DecisionReason: "awaiting_check", NextCheck: now}
		}
		status.TargetPath = p.Targets[platform].Path
		status.Mode = st.Mode(platform)
		if private {
			platforms[platform] = status
		} else {
			row := map[string]any{"targetSha256": status.TargetSHA256, "targetPath": status.TargetPath, "mode": status.Mode, "health": status.Health, "stale": status.Stale, "decisionReason": status.DecisionReason}
			if x := status.Evidence; x != nil {
				row["checkedAt"] = x.CheckedAt
				row["n"] = x.N
				row["p"] = x.P
				row["v"] = x.V
				row["f"] = x.F
				row["e"] = x.E
				row["u"] = x.U
				row["unsupported"] = x.Unsupported
			}
			platforms[platform] = row
		}
	}
	out := map[string]any{"format": 1, "planId": st.CurrentPlanID, "enabled": a.Options.Enabled, "paused": st.Paused, "platforms": platforms}
	if private {
		out["state"] = st
		out["runtime"] = r
		if policies, err := a.Store.AutomaticPolicies(ctx); err == nil {
			out["policies"] = policies
		}
		if r.ActiveRunID != "" {
			if report, err := a.Store.Checks.Report(r.ActiveRunID); err == nil {
				out["progress"] = map[string]any{"runId": report.RunID, "completed": report.Completed, "planned": report.Planned, "state": report.State}
			}
		}
	}
	return out, nil
}
func (a *Automatic) CancelOwned() {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, _, r, e := a.load()
	if e == nil && r.ActiveRunID != "" {
		_ = a.Controller.Interrupt(r.ActiveRunID)
	}
}

func (r *AutomaticRuntime) syncControlRevision(revision uint64) bool {
	if r.ControlRevision == revision {
		return false
	}
	r.ControlRevision = revision
	r.RequestedID = ""
	r.ForceFresh = map[string]bool{}
	r.ClientCheckPending = false
	r.Queue = nil
	r.Generation = ""
	for _, p := range r.Platforms {
		p.Confirmation = nil
		p.Candidate = nil
		p.CandidateEvidence = nil
		p.CandidateLookahead = 0
		p.FailedChecks = 0
	}
	return true
}

func (r *AutomaticRuntime) requeueActive() {
	if len(r.ActiveItems) == 0 {
		return
	}
	r.Queue = append(r.ActiveItems, r.Queue...)
	for _, item := range r.ActiveItems {
		delete(r.Done, item.Platform+item.Target.Path+item.Target.SHA256)
	}
	r.ActiveItems = nil
}

func (r *AutomaticRuntime) dropPlatform(platform string) {
	// Catalog refreshes must not re-enqueue a platform already settled in this search.
	r.Done["platform:"+platform] = true
	if p := r.Platforms[platform]; p != nil {
		p.Candidate = nil
		p.CandidateEvidence = nil
		p.CandidateLookahead = 0
	}
	kept := make([]scanItem, 0, len(r.Queue))
	for _, item := range r.Queue {
		if item.Platform != platform {
			kept = append(kept, item)
		}
	}
	r.Queue = kept
}
func sampleVersionFor(observations []Evidence, fallback string) string {
	if len(observations) > 0 && observations[0].SampleVersion != "" {
		return observations[0].SampleVersion
	}
	return fallback
}

func (r *AutomaticRuntime) hasPlatform(platform string) bool {
	for _, item := range r.Queue {
		if item.Platform == platform {
			return true
		}
	}
	return false
}
