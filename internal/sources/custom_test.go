package sources

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCustomSourcesLifecycleAndGitHubSyncMerge(t *testing.T) {
	ctx := context.Background()
	// Upstream ZIP deliberately includes reserved paths 自定义/evil.js and 推荐/recommended.js
	// which must be filtered out and never overwrite local custom scripts.
	zipData := archive(t,
		zipEntry{"包/优质/good.js", "// @name Good\n// upstream good", 0, false},
		zipEntry{"包/自定义/my.js", "// UPSTREAM ATTEMPTED OVERWRITE", 0, false},
		zipEntry{"包/推荐/recommended.js", "// UPSTREAM RESERVED", 0, false},
	)
	m, _ := fixture(t, zipData)
	h := handler(m)

	// 1. Cold-start: upload a custom script before any GitHub sync has ever run.
	firstBody := "\xef\xbb\xbf// @name My Custom\n// @version 1.0.0\nconsole.log('v1');\n"
	created, err := m.UpsertCustom(ctx, "my.js", []byte(firstBody), "")
	if err != nil {
		t.Fatal("cold-start UpsertCustom failed:", err)
	}
	if !created.Created || created.Reused || created.Script.Path != "自定义/my.js" {
		t.Fatalf("unexpected created result: %+v", created)
	}
	// UTF-8 BOM should be stripped cleanly.
	if created.Script.Size != int64(len(firstBody)-3) {
		t.Fatalf("BOM not stripped: size=%d", created.Script.Size)
	}
	manifest, err := m.Status(ctx)
	if err != nil || manifest.Tag != "custom-only" || len(manifest.Files) != 1 {
		t.Fatalf("cold-start status invalid: %+v, err=%v", manifest, err)
	}
	w := request(t, h, "/lx/script?path="+url.QueryEscape("自定义/my.js"), 200)
	if !strings.Contains(w.Body.String(), "console.log('v1')") {
		t.Fatalf("unexpected script body: %s", w.Body.String())
	}

	// 2. CAS conflict when attempting to create duplicate with empty expectedSHA256,
	// and uppercase .JS extension canonicalization to lowercase .js.
	_, err = m.UpsertCustom(ctx, "MY.JS", []byte("// collision"), "")
	var conflict *CustomConflictError
	if !errors.As(err, &conflict) || conflict.ExistingSHA256 != created.Script.SHA256 {
		t.Fatalf("expected CAS conflict with existing sha256, got: %v", err)
	}
	upperCreated, err := m.UpsertCustom(ctx, "UpperExt.JS", []byte("// upper ext"), "")
	if err != nil || upperCreated.Script.Name != "UpperExt.js" || upperCreated.Script.Path != "自定义/UpperExt.js" {
		t.Fatalf("expected .JS canonicalized to .js, got %+v err=%v", upperCreated, err)
	}
	if _, err = m.DeleteCustom(ctx, "UPPEREXT.JS", upperCreated.Script.SHA256); err != nil {
		t.Fatalf("case-insensitive DeleteCustom failed: %v", err)
	}

	// 3. Delete last custom script during cold-start returns to uninitialized state cleanly.
	genAfterClear, err := m.DeleteCustom(ctx, "my.js", created.Script.SHA256)
	if err != nil || genAfterClear != "" {
		t.Fatalf("expected clean cold-start reset, got gen=%q err=%v", genAfterClear, err)
	}
	request(t, h, "/lx/sources", 503)

	// 4. Re-add custom script, then run GitHub sync: both upstream and custom must coexist,
	// and upstream's 自定义/my.js must NOT overwrite our local custom script!
	created, err = m.UpsertCustom(ctx, "my.js", []byte("// local custom v1"), "")
	if err != nil {
		t.Fatal(err)
	}
	syncRep := syncOK(t, m)
	if syncRep.Unchanged || syncRep.Files != 2 {
		t.Fatalf("expected 2 merged files (1 upstream + 1 custom), got %+v", syncRep)
	}
	w = request(t, h, "/lx/script?path="+url.QueryEscape("自定义/my.js"), 200)
	if w.Body.String() != "// local custom v1" {
		t.Fatalf("upstream overwrote custom script: %q", w.Body.String())
	}
	request(t, h, "/lx/script?path="+url.QueryEscape("优质/good.js"), 200)

	// 5. Re-running GitHub sync when neither upstream nor custom changed reports Unchanged.
	unchanged := syncOK(t, m)
	if !unchanged.Unchanged || unchanged.Generation != syncRep.Generation {
		t.Fatalf("expected unchanged sync, got %+v", unchanged)
	}

	// 6. Updating custom script via CAS preserves upstream files without hitting GitHub.
	sameEdit, err := m.UpsertCustom(ctx, "my.js", []byte("// local custom v1"), created.Script.SHA256)
	if err != nil || !sameEdit.Reused || sameEdit.Generation != syncRep.Generation {
		t.Fatalf("expected reused generation for identical content, got %+v err=%v", sameEdit, err)
	}
	updated, err := m.UpsertCustom(ctx, "my.js", []byte("// local custom v2"), created.Script.SHA256)
	if err != nil || updated.Created || updated.Reused || updated.Generation == syncRep.Generation {
		t.Fatalf("expected updated generation, got %+v err=%v", updated, err)
	}
	// Stale expectedSHA256 must fail with conflict.
	if _, err = m.UpsertCustom(ctx, "my.js", []byte("// stale"), created.Script.SHA256); !errors.Is(err, ErrCustomConflict) {
		t.Fatalf("stale CAS write accepted: %v", err)
	}
	if _, err = m.DeleteCustom(ctx, "my.js", created.Script.SHA256); !errors.Is(err, ErrCustomConflict) {
		t.Fatalf("stale CAS delete accepted: %v", err)
	}

	// 7. ReadScriptText works for both custom and synced scripts.
	file, gen, text, err := m.ReadScriptText(ctx, "自定义/my.js", MaxCustomFileBytes)
	if err != nil || gen != updated.Generation || text != "// local custom v2" || file.SHA256 != updated.Script.SHA256 {
		t.Fatalf("ReadScriptText mismatch: file=%+v gen=%s text=%q err=%v", file, gen, text, err)
	}
	if _, _, upText, err := m.ReadScriptText(ctx, "优质/good.js", MaxCustomFileBytes); err != nil || !strings.Contains(upText, "upstream good") {
		t.Fatalf("ReadScriptText upstream failed: %q %v", upText, err)
	}

	// 8. InspectCustom and BackupCustom verify integrity.
	count, totalBytes, err := m.InspectCustom(ctx)
	if err != nil || count != 1 || totalBytes != int64(len("// local custom v2")) {
		t.Fatalf("InspectCustom: count=%d bytes=%d err=%v", count, totalBytes, err)
	}
	backupDir := t.TempDir()
	hashes, err := m.BackupCustom(ctx, backupDir)
	if err != nil || hashes["my.js"] != updated.Script.SHA256 {
		t.Fatalf("BackupCustom failed: %v %v", hashes, err)
	}
	if b, err := os.ReadFile(filepath.Join(backupDir, "custom", "my.js")); err != nil || string(b) != "// local custom v2" {
		t.Fatalf("backed up custom file mismatch: %q %v", string(b), err)
	}

	// 9. Deleting custom script while upstream exists keeps upstream intact.
	afterDelGen, err := m.DeleteCustom(ctx, "my.js", updated.Script.SHA256)
	if err != nil || afterDelGen == "" || afterDelGen == updated.Generation {
		t.Fatalf("DeleteCustom failed: gen=%q err=%v", afterDelGen, err)
	}
	request(t, h, "/lx/script?path="+url.QueryEscape("自定义/my.js"), 404)
	w = request(t, h, "/lx/sources", 200)
	var catalog struct {
		Sources []struct{ Path string }
	}
	_ = json.Unmarshal(w.Body.Bytes(), &catalog)
	if len(catalog.Sources) != 1 || catalog.Sources[0].Path != "优质/good.js" {
		t.Fatalf("expected only upstream script after delete, got %+v", catalog.Sources)
	}
}

func TestCustomSourcesValidationRejectsUnsafeInputs(t *testing.T) {
	ctx := context.Background()
	m, _ := fixture(t, archive(t, zipEntry{"a.js", "//a", 0, false}))
	for _, badName := range []string{"", "noext", ".js", "../escape.js", "sub/nested.js", `sub\nested.js`, "CON.js", "bad:name.js"} {
		if _, err := m.UpsertCustom(ctx, badName, []byte("// ok"), ""); !errors.Is(err, ErrCustomInvalid) {
			t.Fatalf("unsafe name %q not rejected: %v", badName, err)
		}
	}
	for _, badBody := range [][]byte{nil, {}, []byte("has\x00nul"), {0xff, 0xfe, 0xfd}} {
		if _, err := m.UpsertCustom(ctx, "valid.js", badBody, ""); !errors.Is(err, ErrCustomInvalid) {
			t.Fatalf("unsafe content %v not rejected: %v", badBody, err)
		}
	}
	oversized := bytesRepeat('a', MaxCustomFileBytes+1)
	if _, err := m.UpsertCustom(ctx, "huge.js", oversized, ""); !errors.Is(err, ErrCustomLimit) {
		t.Fatalf("oversized custom script not rejected: %v", err)
	}
}

func TestCustomSourcesAtomicRollbackOnPublishFailure(t *testing.T) {
	ctx := context.Background()
	m, _ := fixture(t, archive(t, zipEntry{"优质/up.js", "// upstream", 0, false}))
	base := syncOK(t, m)

	// 1. Injected publish failure on create must not leave orphan custom file behind.
	origReplace := m.replace
	m.replace = func(from, to string) error {
		if strings.HasSuffix(to, "current.json") {
			return errors.New("injected current.json replace failure")
		}
		return origReplace(from, to)
	}
	if _, err := m.UpsertCustom(ctx, "atomic.js", []byte("// v1"), ""); err == nil {
		t.Fatal("expected publish failure on create")
	}
	m.replace = origReplace
	if count, _, err := m.InspectCustom(ctx); err != nil || count != 0 {
		t.Fatalf("orphan custom file left after failed create: count=%d err=%v", count, err)
	}
	if snap, err := m.Current(); err != nil || snap.Manifest.Generation != base.Generation {
		t.Fatalf("current pointer corrupted after failed create: %v", err)
	} else {
		snap.Close()
	}

	// 2. Create v1 cleanly, then inject publish failure on update to v2 and delete:
	// custom/atomic.js must remain v1 and match current.json!
	created, err := m.UpsertCustom(ctx, "atomic.js", []byte("// v1"), "")
	if err != nil {
		t.Fatal(err)
	}
	m.replace = func(from, to string) error {
		if strings.HasSuffix(to, "current.json") {
			return errors.New("injected current.json replace failure")
		}
		return origReplace(from, to)
	}
	if _, err := m.UpsertCustom(ctx, "atomic.js", []byte("// v2"), created.Script.SHA256); err == nil {
		t.Fatal("expected publish failure on update")
	}
	if _, err := m.DeleteCustom(ctx, "atomic.js", created.Script.SHA256); err == nil {
		t.Fatal("expected publish failure on delete")
	}
	m.replace = origReplace

	raw, err := os.ReadFile(filepath.Join(m.o.Directory, "custom", "atomic.js"))
	if err != nil || string(raw) != "// v1" {
		t.Fatalf("custom store not rolled back to v1: %q err=%v", string(raw), err)
	}
	// Subsequent normal update with original v1 SHA-256 must succeed without CAS mismatch!
	if _, err := m.UpsertCustom(ctx, "atomic.js", []byte("// v2"), created.Script.SHA256); err != nil {
		t.Fatalf("subsequent CAS update failed after rollback: %v", err)
	}
	emptyStaging(t, m)
}

func bytesRepeat(b byte, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = b
	}
	return out
}
