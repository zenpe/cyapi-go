package sourcecheck

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

// WorkerMain consumes one bounded job. It is dispatched before service/config initialization.
func WorkerMain(ctx context.Context, input io.Reader, output io.Writer, allowUnconfined bool) error {
	var j Job
	if e := decodeLimited(input, &j, MaxJobBytes); e != nil {
		return fmt.Errorf("worker input: %w", e)
	}
	if e := j.validate(); e != nil {
		return e
	}
	isolation, cleanup, e := isolateWorker(allowUnconfined)
	if e != nil {
		return e
	}
	defer cleanup()
	ctx, cancel := context.WithTimeout(ctx, TaskTimeout)
	defer cancel()
	result := executeJob(ctx, j, newHTTPClient())
	result.Isolation = isolation
	return json.NewEncoder(output).Encode(result)
}

// BatchWorkerMain runs up to MaxBatchSamples jobs for one script inside a single
// isolated OS process, optimistically reusing the initialized goja VM across
// samples (falling back to a fresh VM if a reused sample fails) and honoring
// fail-fast thresholds when configured.
func BatchWorkerMain(ctx context.Context, input io.Reader, output io.Writer, allowUnconfined bool) error {
	var b BatchJob
	if e := decodeLimited(input, &b, MaxJobBytes); e != nil {
		return fmt.Errorf("worker batch input: %w", e)
	}
	if e := b.validate(); e != nil {
		return e
	}
	isolation, cleanup, e := isolateWorker(allowUnconfined)
	if e != nil {
		return e
	}
	defer cleanup()
	return runBatch(ctx, b, output, isolation, func() *http.Client { return newHTTPClientForHosts(b.BlockedHosts) })
}

func runBatch(ctx context.Context, b BatchJob, output io.Writer, isolation string, newClient func() *http.Client) error {
	enc := json.NewEncoder(output)
	var cached *session
	defer func() {
		if cached != nil {
			cached.close()
		}
	}()
	passed := 0
	for i := range b.Samples {
		item := b.item(i)
		remaining := len(b.Samples) - i
		if b.MinPositive > 0 && passed+remaining < b.MinPositive {
			r := resultFor(item)
			r.FailureOrigin = "source"
			r.Reason = "fail_fast_skipped: threshold unreachable"
			r.Isolation = isolation
			finalizeResult(&r)
			if err := enc.Encode(r); err != nil {
				return err
			}
			continue
		}
		if ctx.Err() != nil {
			r := resultFor(item)
			r.Outcome = OutcomeCanceled
			r.FailureOrigin = "probe"
			r.Reason = safe(ctx.Err())
			r.Isolation = isolation
			finalizeResult(&r)
			if err := enc.Encode(r); err != nil {
				return err
			}
			continue
		}
		started := time.Now()
		client := newClient()
		var r Result
		if cached == nil {
			s, initRes, ok := initSession(ctx, item, client)
			if !ok {
				r = initRes
				r.Isolation = isolation
			} else {
				cached = s
				r = resolveInSession(ctx, cached, client, item, initRes)
				r.Isolation = isolation
			}
		} else {
			resetErr := cached.resetForSample(client)
			if resetErr == nil {
				r = resolveInSession(ctx, cached, client, item, resultFor(item))
			}
			if resetErr != nil || (ctx.Err() == nil && r.Initialization == "ok" && r.Resource.Status != "recognized_audio") {
				cached.close()
				cached = nil
				client.CloseIdleConnections()
				client = newClient()
				s, initRes, ok := initSession(ctx, item, client)
				if ok {
					cached = s
					r = resolveInSession(ctx, cached, client, item, initRes)
				} else {
					r = initRes
				}
			}
			r.Isolation = isolation
		}
		r.ElapsedMS = time.Since(started).Milliseconds()
		client.CloseIdleConnections()
		if ClassifyResult(r) == OutcomeRecognized {
			passed++
		}
		if err := enc.Encode(r); err != nil {
			return err
		}
	}
	return nil
}

func executeJob(ctx context.Context, j Job, client *http.Client) (r Result) {
	ctx, cancel := context.WithTimeout(ctx, TaskTimeout)
	defer cancel()
	s, initRes, ok := initSession(ctx, j, client)
	if !ok {
		return initRes
	}
	defer s.close()
	return resolveInSession(ctx, s, client, j, initRes)
}

func initSession(ctx context.Context, j Job, client *http.Client) (s *session, r Result, ok bool) {
	r = resultFor(j)
	started := time.Now()
	defer func() {
		if !ok {
			if errors.Is(ctx.Err(), context.Canceled) {
				r.Outcome = OutcomeCanceled
			}
			finalizeResult(&r)
		}
	}()
	defer func() {
		if p := recover(); p != nil {
			ok = false
			if s != nil {
				s.close()
				s = nil
			}
			r.FailureOrigin = "probe"
			r.Reason = "worker panic: " + safe(p)
			r.ElapsedMS = time.Since(started).Milliseconds()
		}
	}()
	if err := j.validate(); err != nil {
		r.FailureOrigin = "sample"
		r.Reason = safe(err)
		return nil, r, false
	}
	if !utf8.Valid(j.Script) {
		r.FailureOrigin = "probe"
		r.Reason = "unsupported script encoding; UTF-8 required"
		return nil, r, false
	}
	var e error
	s, e = newSession(ctx, client)
	if e != nil {
		r.FailureOrigin = "probe"
		r.Reason = safe(e)
		return nil, r, false
	}
	fail := func(e error, origin string) {
		r.Reason = safe(e)
		r.FailureOrigin = origin
		if errors.Is(e, context.Canceled) {
			r.FailureOrigin = "probe"
			r.Outcome = OutcomeCanceled
		}
		if strings.Contains(r.Reason, "probe_limit") || strings.Contains(r.Reason, "probe_policy") || strings.Contains(r.Reason, "probe_breaker") || strings.Contains(r.Reason, "JS execution budget") {
			r.FailureOrigin = "probe"
		}
		recordHTTP(&r, s.events)
		r.ElapsedMS = time.Since(started).Milliseconds()
		s.close()
		s = nil
	}
	info := map[string]any{"name": annotation(string(j.Script), "name"), "version": annotation(string(j.Script), "version"), "author": annotation(string(j.Script), "author"), "description": annotation(string(j.Script), "description"), "scriptBase64": base64.StdEncoding.EncodeToString(j.Script)}
	r.Initialization = "failed"
	if e = s.eval("script-info", "__lx_setScriptInfo__("+jsJSON(info)+")"); e != nil {
		fail(e, "probe")
		return nil, r, false
	}
	e = s.eval(j.ScriptPath, "(function(){\n"+string(j.Script)+"\n})();")
	if e == nil {
		e = s.pump(func() bool { return s.ready != nil })
	}
	r.LoadMS = time.Since(started).Milliseconds()
	if e != nil {
		fail(e, "source")
		return nil, r, false
	}
	if s.ready["status"] == false {
		fail(fmt.Errorf("initialization rejected: %s", safe(s.ready["message"])), "source")
		return nil, r, false
	}
	r.Initialization = "ok"
	return s, r, true
}

func resolveInSession(ctx context.Context, s *session, client *http.Client, j Job, base Result) (r Result) {
	r = base
	started := time.Now()
	r.Initialization = "ok"
	defer func() {
		if errors.Is(ctx.Err(), context.Canceled) {
			r.Outcome = OutcomeCanceled
		}
		finalizeResult(&r)
	}()
	defer func() {
		if p := recover(); p != nil {
			r.FailureOrigin = "probe"
			r.Reason = "worker panic: " + safe(p)
		}
		r.ElapsedMS = r.LoadMS + time.Since(started).Milliseconds()
	}()
	defer func() { recordHTTP(&r, s.events) }()
	fail := func(e error, origin string) {
		r.Reason = safe(e)
		r.FailureOrigin = origin
		if errors.Is(e, context.Canceled) {
			r.FailureOrigin = "probe"
			r.Outcome = OutcomeCanceled
		}
		if strings.Contains(r.Reason, "probe_limit") || strings.Contains(r.Reason, "probe_policy") || strings.Contains(r.Reason, "probe_breaker") || strings.Contains(r.Reason, "JS execution budget") {
			r.FailureOrigin = "probe"
		}
	}
	platform, ok := obj(s.ready["sources"])[j.Sample.source()]
	if !ok {
		r.Initialization = "unsupported"
		r.Reason = "platform not declared"
		return
	}
	qualities, _ := obj(platform)["qualitys"].([]any)
	if len(qualities) > 0 {
		supported := false
		for _, q := range qualities {
			if q == j.Quality {
				supported = true
			}
		}
		if !supported {
			r.Initialization = "unsupported"
			r.Reason = "requested quality not declared"
			return
		}
	}
	s.cpu = 1500 * time.Millisecond
	s.deadline = time.Now().Add(12 * time.Second)
	s.requestKey = j.ID
	req := map[string]any{"requestKey": j.ID, "source": j.Sample.source(), "action": "musicUrl", "info": map[string]any{"musicInfo": j.Sample.lxMusicInfo(), "type": j.Quality}}
	resolveStart := time.Now()
	r.Resolution = "failed"
	e := s.eval("resolve", "__lx_sendRequest__("+jsJSON(req)+")")
	if e == nil {
		e = s.pump(func() bool { return s.response != nil })
	}
	r.ResolveMS = time.Since(resolveStart).Milliseconds()
	if e != nil {
		if errors.Is(e, context.DeadlineExceeded) {
			r.Resolution = "timeout"
		}
		if errors.Is(e, context.Canceled) {
			r.Resolution = "canceled"
		}
		fail(e, "source")
		return
	}
	if s.response["success"] != true {
		fail(fmt.Errorf("%s", safe(s.response["error"])), "source")
		return
	}
	raw, ok := s.response["url"].(string)
	u, e := url.Parse(raw)
	if !ok || e != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		r.Reason = "script returned invalid music URL"
		r.FailureOrigin = "source"
		return
	}
	r.Resolution = "ok"
	resourceCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	r.Resource = checkResource(resourceCtx, client, raw, j.Sample.ExpectedDurationMS)
	if r.Resource.Status != "recognized_audio" {
		r.FailureOrigin = "resource"
		r.Reason = r.Resource.Reason
		if strings.Contains(r.Reason, "probe_") {
			r.FailureOrigin = "probe"
		}
	}
	return
}

func recordHTTP(r *Result, events []map[string]any) {
	r.HTTP = events
	seen := map[string]bool{}
	for _, event := range events {
		msg := str(event["error"])
		if (strings.Contains(msg, "probe_policy") || strings.Contains(msg, "probe_limit") || strings.Contains(msg, "probe_breaker")) && !seen[msg] {
			r.ProbeIssues = append(r.ProbeIssues, safe(msg))
			seen[msg] = true
		}
	}
}
