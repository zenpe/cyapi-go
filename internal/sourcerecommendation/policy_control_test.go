package sourcerecommendation

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestPerPlatformControlAndPolicies(t *testing.T) {
	dir := t.TempDir()
	store := New(filepath.Join(dir, "recs"), filepath.Join(dir, "sources"), nil, nil)
	ctx := context.Background()

	// Pause only QQ; netease must remain auto.
	st, err := store.AutomaticControl(ctx, ControlInput{
		Platform: "qq",
		Mode:     "paused",
	})
	if err != nil {
		t.Fatalf("pause qq failed: %v", err)
	}
	if st.Mode("qq") != "paused" || st.Mode("netease") != "auto" || st.Paused {
		t.Fatalf("unexpected modes after per-platform pause: %+v", st)
	}

	// Set netease to pinned.
	st, err = store.AutomaticControl(ctx, ControlInput{
		ExpectedPlanID:   st.CurrentPlanID,
		ExpectedRevision: st.ControlRevision,
		Platform:         "netease",
		Mode:             "pinned",
	})
	if err != nil {
		t.Fatalf("pin netease failed: %v", err)
	}
	if st.Mode("netease") != "pinned" {
		t.Fatalf("expected pinned mode, got %s", st.Mode("netease"))
	}

	// AutomaticPublish must reject pinned/paused platforms.
	_, err = store.AutomaticPublish(ctx, st, "netease", Evidence{Platform: "netease"}, "", DefaultPolicy(), time.Now().UTC(), true)
	if err != ErrConflict {
		t.Fatalf("expected ErrConflict for pinned platform publish, got %v", err)
	}

	// Block & prefer policies persist and match accurately.
	st, pol, err := store.AutomaticUpdatePolicy(ctx, PolicyInput{
		ExpectedPlanID:   st.CurrentPlanID,
		ExpectedRevision: st.ControlRevision,
		Action:           "block",
		Platform:         "qq",
		Scope:            "path",
		Value:            "bad.js",
		Note:             "promo audio",
	}, 1)
	if err != nil {
		t.Fatalf("block policy failed: %v", err)
	}
	if !pol.IsBlocked("qq", "bad.js", "any") || pol.IsBlocked("netease", "bad.js", "any") {
		t.Fatalf("unexpected block matching: %+v", pol)
	}

	st, pol, err = store.AutomaticUpdatePolicy(ctx, PolicyInput{
		ExpectedPlanID:   st.CurrentPlanID,
		ExpectedRevision: st.ControlRevision,
		Action:           "prefer",
		Platform:         "netease",
		Value:            "good.js",
	}, 1)
	if err != nil {
		t.Fatalf("prefer policy failed: %v", err)
	}
	if !pol.IsPreferred("netease", "good.js") || pol.IsPreferred("qq", "good.js") {
		t.Fatalf("unexpected prefer matching: %+v", pol)
	}

	// Global pause must not be lifted by per-platform control or select.
	st, err = store.AutomaticControl(ctx, ControlInput{
		ExpectedPlanID:   st.CurrentPlanID,
		ExpectedRevision: st.ControlRevision,
		Paused:           true,
	})
	if err != nil {
		t.Fatalf("global pause failed: %v", err)
	}
	if _, err = store.AutomaticControl(ctx, ControlInput{
		ExpectedPlanID:   st.CurrentPlanID,
		ExpectedRevision: st.ControlRevision,
		Platform:         "qq",
		Mode:             "auto",
	}); err != ErrConflict {
		t.Fatalf("expected ErrConflict when lifting global pause via per-platform control, got %v", err)
	}
	if _, err = store.AutomaticSelect(ctx, SelectInput{
		ExpectedPlanID:   st.CurrentPlanID,
		ExpectedRevision: st.ControlRevision,
		Platform:         "qq",
		Path:             "good.js",
		SHA256:           digest([]byte("good")),
	}, 1); err != ErrConflict {
		t.Fatalf("expected ErrConflict for AutomaticSelect during global pause, got %v", err)
	}
}

func TestEvidenceRankingPrefersOfficialCDNAndSpeed(t *testing.T) {
	a := Evidence{Target: Target{Path: "a.js"}, P: 3, V: 3, OfficialHosts: 0, ThirdParty: 3, AvgElapsedMS: 100}
	b := Evidence{Target: Target{Path: "b.js"}, P: 3, V: 3, OfficialHosts: 3, ThirdParty: 0, AvgElapsedMS: 300}
	c := Evidence{Target: Target{Path: "c.js"}, P: 3, V: 3, OfficialHosts: 3, ThirdParty: 0, AvgElapsedMS: 120}

	if !evidenceBetter(b, a) {
		t.Fatal("expected official CDN source to outrank third-party relay")
	}
	if !evidenceBetter(c, b) {
		t.Fatal("expected faster official CDN source to outrank slower one")
	}

	// Missing AvgElapsedMS must maintain strict weak ordering (no A>B>C>A cycles).
	x := Evidence{Target: Target{Path: "a.js"}, P: 3, V: 3, AvgElapsedMS: 200}
	y := Evidence{Target: Target{Path: "b.js"}, P: 3, V: 3, AvgElapsedMS: 0}
	z := Evidence{Target: Target{Path: "c.js"}, P: 3, V: 3, AvgElapsedMS: 100}
	if !evidenceBetter(z, x) || !evidenceBetter(x, y) || !evidenceBetter(z, y) {
		t.Fatal("expected strict weak ordering when elapsed time is missing")
	}
	if evidenceBetter(y, z) {
		t.Fatal("missing elapsed time must not beat measured elapsed time")
	}
}
