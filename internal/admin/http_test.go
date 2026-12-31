package admin

import (
	"context"
	"cyapi-go/internal/config"
	"cyapi-go/internal/server"
	"cyapi-go/internal/sourcecheck"
	"cyapi-go/internal/sourcerecommendation"
	"cyapi-go/internal/sources"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestPermissionsSampleCASAndStatic(t *testing.T) {
	svc := &sourcecheck.Service{Directory: t.TempDir()}
	c := sourcecheck.NewController(context.Background(), svc)
	guard := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "" {
				w.WriteHeader(401)
				return
			}
			next(w, r)
		}
	}
	h := New(svc, c, nil, guard, []int64{7}, func(_ context.Context, p, id string) (sourcecheck.Metadata, error) {
		return sourcecheck.Metadata{TrackID: id, Title: "Test", Artist: "Artist", DurationMS: 200000}, nil
	}, slog.Default())
	h.userID = func(r *http.Request) int64 {
		if r.Header.Get("Authorization") == "admin" {
			return 7
		}
		return 8
	}
	h.WithRecommendations(sourcerecommendation.New(t.TempDir(), t.TempDir(), nil, svc), false)
	mux := http.NewServeMux()
	h.Register(mux)
	call := func(method, path, token, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", token)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	for token, want := range map[string]int{"": 401, "user": 403, "admin": 200} {
		w := call("GET", "/admin/source-checks/samples", token, "")
		if w.Code != want {
			t.Fatal(token, w.Code)
		}
	}
	for token, want := range map[string]int{"": 401, "user": 403} {
		for _, method := range []string{"GET", "POST"} {
			if w := call(method, "/admin/source-recommendations", token, `{}`); w.Code != want {
				t.Fatal(method, token, w.Code)
			}
		}
	}
	if w := call("GET", "/admin/source-recommendations", "admin", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"enabled":false`) {
		t.Fatal("recommendation admin", w.Code, w.Body.String())
	}
	w := call("GET", "/admin/source-checks/samples", "admin", "")
	var state struct{ Version string }
	json.Unmarshal(w.Body.Bytes(), &state)
	body := `{"platform":"qq","trackId":"test123","expectedVersion":"` + state.Version + `"}`
	w = call("POST", "/admin/source-checks/samples", "admin", body)
	if w.Code != 201 {
		t.Fatal(w.Code, w.Body.String())
	}
	w = call("POST", "/admin/source-checks/samples", "admin", body)
	if w.Code != 409 {
		t.Fatal("stale write", w.Code)
	}
	w = call("POST", "/admin/source-checks/samples", "admin", `{"unknown":true}`)
	if w.Code != 400 {
		t.Fatal(w.Code)
	}
	w = call("GET", "/admin/source-management", "", "")
	if w.Code != 200 || w.Header().Get("Content-Security-Policy") == "" {
		t.Fatal("page", w.Code)
	}
	w = call("GET", "/admin/source-management/assets/app.js", "", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "source-checks") {
		t.Fatal("asset", w.Code)
	}
}

type noopReady struct{}

func (noopReady) CheckSchema(context.Context) error { return nil }

func TestCustomSourcesLargeBodyCASAndOverview(t *testing.T) {
	srcDir := t.TempDir()
	opts := sources.DefaultOptions(srcDir)
	opts.ReserveBytes = 0
	mgr, err := sources.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	svc := &sourcecheck.Service{Directory: t.TempDir(), Sources: mgr}
	ctrl := sourcecheck.NewController(context.Background(), svc)
	guard := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "" {
				w.WriteHeader(401)
				return
			}
			next(w, r)
		}
	}
	h := New(svc, ctrl, mgr, guard, []int64{7}, func(_ context.Context, p, id string) (sourcecheck.Metadata, error) {
		return sourcecheck.Metadata{TrackID: id, Title: "Song", Artist: "Singer", DurationMS: 200000}, nil
	}, slog.Default())
	h.userID = func(r *http.Request) int64 {
		if r.Header.Get("Authorization") == "admin" {
			return 7
		}
		return 9
	}
	srv := server.NewHandler(config.Server{}, noopReady{}, slog.Default(), h.Register)

	call := func(method, target, token, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, target, strings.NewReader(body))
		if token != "" {
			r.Header.Set("Authorization", token)
		}
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w
	}

	// Non-admin and unauthenticated calls must be rejected.
	if w := call("POST", "/admin/custom-sources", "", `{}`); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := call("POST", "/admin/custom-sources", "user", `{}`); w.Code != 403 {
		t.Fatal(w.Code)
	}

	// Upload a >1 MiB custom script through server.NewHandler (verifies 4 MiB route body limit).
	largeScript := "// @name Big Custom Source\n// @version 2.1.0\n// @author SelfHosted\n" + strings.Repeat("const pad = '0123456789abcdef';\n", 36000)
	if len(largeScript) <= 1<<20 {
		t.Fatal("fixture must exceed 1 MiB")
	}
	payloadBytes, _ := json.Marshal(map[string]any{
		"name":           "big-custom.js",
		"content":        largeScript,
		"expectedSha256": "",
	})
	w := call("POST", "/admin/custom-sources", "admin", string(payloadBytes))
	if w.Code != 201 {
		t.Fatalf("expected 201 for >1 MiB custom upload, got %d: %s", w.Code, w.Body.String())
	}
	var created struct {
		Created bool
		Script  struct {
			Name   string
			Path   string
			SHA256 string
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || !created.Created || created.Script.Path != "自定义/big-custom.js" {
		t.Fatalf("unexpected create response: %+v err=%v", created, err)
	}

	// Duplicate create without expectedSha256 returns 409 with exists=true and currentSha256.
	w = call("POST", "/admin/custom-sources", "admin", `{"name":"big-custom.js","content":"// overwrite?","expectedSha256":""}`)
	if w.Code != 409 {
		t.Fatalf("expected 409 conflict, got %d: %s", w.Code, w.Body.String())
	}
	var conflict struct {
		Exists        bool   `json:"exists"`
		CurrentSHA256 string `json:"currentSha256"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &conflict)
	if !conflict.Exists || conflict.CurrentSHA256 != created.Script.SHA256 {
		t.Fatalf("unexpected conflict payload: %+v", conflict)
	}

	// Read script content & parsed header metadata.
	w = call("GET", "/admin/source-content?path="+url.QueryEscape("自定义/big-custom.js"), "admin", "")
	if w.Code != 200 {
		t.Fatalf("source-content failed: %d %s", w.Code, w.Body.String())
	}
	var detail struct {
		Custom   bool
		Editable bool
		SHA256   string
		Meta     struct {
			Name, Version, Author string
		}
	}
	_ = json.Unmarshal(w.Body.Bytes(), &detail)
	if !detail.Custom || !detail.Editable || detail.Meta.Name != "Big Custom Source" || detail.Meta.Version != "2.1.0" || detail.Meta.Author != "SelfHosted" {
		t.Fatalf("unexpected script detail: %+v", detail)
	}

	// Overview includes catalog counts and marks custom: true.
	w = call("GET", "/admin/source-checks/overview", "admin", "")
	if w.Code != 200 {
		t.Fatalf("overview failed: %d %s", w.Code, w.Body.String())
	}
	var ov struct {
		Catalog struct {
			Available   bool
			Tag         string
			CustomCount int
			SyncedCount int
		}
		Sources []struct {
			Path   string
			Custom bool
		}
	}
	_ = json.Unmarshal(w.Body.Bytes(), &ov)
	if !ov.Catalog.Available || ov.Catalog.CustomCount != 1 || len(ov.Sources) != 1 || !ov.Sources[0].Custom {
		t.Fatalf("unexpected overview: %+v", ov)
	}

	// CAS update and CAS delete.
	w = call("POST", "/admin/custom-sources", "admin", `{"name":"big-custom.js","content":"// updated v2","expectedSha256":"`+created.Script.SHA256+`"}`)
	if w.Code != 200 {
		t.Fatalf("CAS update failed: %d %s", w.Code, w.Body.String())
	}
	var updated struct {
		Script struct{ SHA256 string }
	}
	_ = json.Unmarshal(w.Body.Bytes(), &updated)

	// Stale delete rejected with 409.
	if w = call("DELETE", "/admin/custom-sources/big-custom.js", "admin", `{"expectedSha256":"`+created.Script.SHA256+`"}`); w.Code != 409 {
		t.Fatalf("expected 409 on stale delete, got %d", w.Code)
	}
	// Exact CAS delete succeeds.
	if w = call("DELETE", "/admin/custom-sources/big-custom.js", "admin", `{"expectedSha256":"`+updated.Script.SHA256+`"}`); w.Code != 200 {
		t.Fatalf("delete failed: %d %s", w.Code, w.Body.String())
	}
}
