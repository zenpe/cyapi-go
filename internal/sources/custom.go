package sources

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"golang.org/x/text/unicode/norm"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	CustomFolder        = "自定义"
	CustomPrefix        = CustomFolder + "/"
	customStoreDir      = "custom"
	MaxCustomFiles      = 64
	MaxCustomFileBytes  = 2 << 20
	MaxCustomTotalBytes = 16 << 20
	emptySHA256         = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

var (
	ErrCustomInvalid  = errors.New("invalid custom source name or content")
	ErrCustomConflict = errors.New("custom source version conflict")
	ErrCustomNotFound = errors.New("custom source not found")
	ErrCustomLimit    = errors.New("custom source quota exceeded")
)

type CustomConflictError struct {
	ExistingSHA256 string
}

func (e *CustomConflictError) Error() string { return ErrCustomConflict.Error() }
func (e *CustomConflictError) Unwrap() error { return ErrCustomConflict }

type CustomScript struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
	Content string `json:"content,omitempty"`
}

type CustomMutationResult struct {
	Generation string       `json:"generation"`
	Created    bool         `json:"created"`
	Reused     bool         `json:"reused,omitempty"`
	Script     CustomScript `json:"script"`
}

type storedCustomFile struct {
	name    string
	size    int64
	sha256  string
	content []byte
}

func IsCustomPath(p string) bool {
	return strings.HasPrefix(p, CustomPrefix)
}

func CustomName(p string) (string, bool) {
	if !IsCustomPath(p) {
		return "", false
	}
	name := strings.TrimPrefix(p, CustomPrefix)
	if !validCustomName(name) {
		return "", false
	}
	return name, true
}

func canonicalCustomName(name string) (string, bool) {
	name = strings.TrimSpace(name)
	if !validCustomName(name) {
		return "", false
	}
	return name[:len(name)-3] + ".js", true
}

func validCustomName(name string) bool {
	if name == "" || strings.ContainsAny(name, `/\`) {
		return false
	}
	return isScript(CustomPrefix + name)
}

func cleanCustomContent(raw []byte) ([]byte, error) {
	b := bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))
	if len(b) == 0 {
		return nil, ErrCustomInvalid
	}
	if int64(len(b)) > MaxCustomFileBytes {
		return nil, ErrCustomLimit
	}
	if !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0 {
		return nil, ErrCustomInvalid
	}
	return b, nil
}

func normalizeCustomKey(name string) string {
	return strings.ToLower(norm.NFC.String(name))
}

func (m *Manager) readCustomStore(ctx context.Context, root *os.Root, cleanTemp bool) ([]storedCustomFile, error) {
	info, e := root.Lstat(customStoreDir)
	if errors.Is(e, os.ErrNotExist) {
		return nil, nil
	}
	if e != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("invalid custom source directory")
	}
	dir, e := root.OpenRoot(customStoreDir)
	if e != nil {
		return nil, e
	}
	defer dir.Close()
	f, e := dir.Open(".")
	if e != nil {
		return nil, e
	}
	entries, e := f.ReadDir(-1)
	f.Close()
	if e != nil {
		return nil, e
	}
	var out []storedCustomFile
	seen := map[string]bool{}
	var total int64
	for _, entry := range entries {
		if e := checkContext(ctx); e != nil {
			return nil, e
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".tmp-") && entry.Type().IsRegular() {
			if cleanTemp {
				_ = dir.Remove(name)
			}
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 || !entry.Type().IsRegular() || !validCustomName(name) {
			return nil, errors.New("unrecognized or linked file in custom source directory")
		}
		key := normalizeCustomKey(name)
		if seen[key] {
			return nil, errors.New("colliding filenames in custom source directory")
		}
		seen[key] = true
		file, e := dir.Open(name)
		if e != nil {
			return nil, e
		}
		data, readErr := io.ReadAll(io.LimitReader(contextReader{ctx, file}, MaxCustomFileBytes+1))
		file.Close()
		if readErr != nil {
			return nil, readErr
		}
		cleaned, e := cleanCustomContent(data)
		if e != nil {
			return nil, e
		}
		total += int64(len(cleaned))
		if len(out)+1 > MaxCustomFiles || total > MaxCustomTotalBytes {
			return nil, ErrCustomLimit
		}
		sum := sha256.Sum256(cleaned)
		out = append(out, storedCustomFile{
			name:    name,
			size:    int64(len(cleaned)),
			sha256:  hex.EncodeToString(sum[:]),
			content: cleaned,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, nil
}

func (m *Manager) stageCustomFiles(ctx context.Context, root *os.Root, attempt string, dirs map[string]bool) ([]File, error) {
	items, e := m.readCustomStore(ctx, root, true)
	if e != nil || len(items) == 0 {
		return nil, e
	}
	return writeCustomToAttempt(ctx, root, attempt, items, dirs)
}

func writeCustomToAttempt(ctx context.Context, root *os.Root, attempt string, items []storedCustomFile, dirs map[string]bool) ([]File, error) {
	if len(items) == 0 {
		return nil, nil
	}
	customDir := attempt + "/files/" + CustomFolder
	if e := root.MkdirAll(customDir, 0700); e != nil {
		return nil, e
	}
	dirs[attempt+"/files"] = true
	dirs[customDir] = true
	out := make([]File, 0, len(items))
	for _, item := range items {
		if e := checkContext(ctx); e != nil {
			return nil, e
		}
		relPath := CustomPrefix + item.name
		target := attempt + "/files/" + relPath
		outFile, e := root.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			return nil, e
		}
		n, writeErr := outFile.Write(item.content)
		syncErr := outFile.Sync()
		closeErr := outFile.Close()
		if writeErr != nil || syncErr != nil || closeErr != nil || int64(n) != item.size {
			return nil, errors.New("failed to write custom source into staging")
		}
		out = append(out, File{Path: relPath, Size: item.size, SHA256: item.sha256})
	}
	return out, nil
}

func (m *Manager) writeCustomFileAtomically(root *os.Root, name string, content []byte) error {
	if e := root.MkdirAll(customStoreDir, 0700); e != nil {
		return e
	}
	info, e := root.Lstat(customStoreDir)
	if e != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("invalid custom source directory")
	}
	var nonce [8]byte
	if _, e := rand.Read(nonce[:]); e != nil {
		return e
	}
	tmpRel := customStoreDir + "/.tmp-" + hex.EncodeToString(nonce[:])
	f, e := root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	defer root.Remove(tmpRel)
	_, writeErr := f.Write(content)
	syncErr := f.Sync()
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	if syncErr != nil {
		return syncErr
	}
	if closeErr != nil {
		return closeErr
	}
	from := filepath.Join(m.o.Directory, customStoreDir, path.Base(tmpRel))
	to := filepath.Join(m.o.Directory, customStoreDir, name)
	if e := m.replace(from, to); e != nil {
		return e
	}
	return syncDir(filepath.Join(m.o.Directory, customStoreDir))
}

func (m *Manager) stageAndPublishLocal(ctx context.Context, root *os.Root, items []storedCustomFile, commitStore, rollbackStore func() error) (string, error) {
	_, ptrErr := root.Lstat("current.json")
	hasPointer := ptrErr == nil
	if ptrErr != nil && !errors.Is(ptrErr, os.ErrNotExist) {
		return "", ErrUnavailable
	}
	var old *Snapshot
	if hasPointer {
		var e error
		old, e = m.Current()
		if e != nil {
			return "", ErrUnavailable
		}
		defer old.Close()
	}

	var upstreamEntries []File
	var upstreamBytes int64
	if old != nil {
		for _, entry := range old.Manifest.Files {
			if IsCustomPath(entry.Path) || entry.Path == RecommendedPath {
				continue
			}
			upstreamEntries = append(upstreamEntries, entry)
			upstreamBytes += entry.Size
		}
	}
	var customBytes int64
	for _, item := range items {
		customBytes += item.size
	}

	// If cold-start (no upstream release synced yet) and all custom files are deleted,
	// return cleanly to uninitialized state when empty catalogs are disallowed.
	hasUpstreamRelease := old != nil && (old.Manifest.ReleaseID != 0 || len(upstreamEntries) > 0)
	if !hasUpstreamRelease && len(items) == 0 && !m.o.AllowEmpty {
		if e := commitStore(); e != nil {
			return "", e
		}
		if hasPointer {
			_ = root.Remove("current.json")
			_ = syncDir(m.o.Directory)
		}
		_ = m.gc(root, "")
		return "", nil
	}

	if e := m.space(upstreamBytes + customBytes + m.o.ReserveBytes); e != nil {
		return "", e
	}

	var nonce [8]byte
	if _, e := rand.Read(nonce[:]); e != nil {
		return "", e
	}
	suffix := hex.EncodeToString(nonce[:])
	generation := "g-" + strings.ReplaceAll(m.now().UTC().Format("20060102150405.000000"), ".", "") + "-" + suffix
	attempt := "staging/attempt-" + suffix
	if e := root.Mkdir(attempt, 0700); e != nil {
		return "", e
	}
	defer root.RemoveAll(attempt)
	if e := root.Mkdir(attempt+"/files", 0700); e != nil {
		return "", e
	}

	manifest := Manifest{
		Format:        Format,
		Generation:    generation,
		Repo:          m.o.Repo,
		Tag:           "custom-only",
		ArchiveSHA256: emptySHA256,
		ConfigSHA256:  configHash(m.o),
		PublishedAt:   m.now().UTC().Format(timeFormat),
		Files:         []File{},
	}
	if old != nil && hasUpstreamRelease {
		manifest.Repo = old.Manifest.Repo
		manifest.ReleaseID = old.Manifest.ReleaseID
		manifest.AssetID = old.Manifest.AssetID
		manifest.Tag = old.Manifest.Tag
		manifest.AssetName = old.Manifest.AssetName
		manifest.AssetUpdatedAt = old.Manifest.AssetUpdatedAt
		manifest.ArchiveSHA256 = old.Manifest.ArchiveSHA256
		manifest.ConfigSHA256 = old.Manifest.ConfigSHA256
	}

	dirs := map[string]bool{attempt + "/files": true}
	for _, entry := range upstreamEntries {
		if e := checkContext(ctx); e != nil {
			return "", e
		}
		target := attempt + "/files/" + entry.Path
		dir := path.Dir(target)
		if e := root.MkdirAll(dir, 0700); e != nil {
			return "", e
		}
		for d := dir; strings.HasPrefix(d, attempt+"/files"); d = path.Dir(d) {
			dirs[d] = true
			if d == attempt+"/files" {
				break
			}
		}
		src, e := old.Open(entry)
		if e != nil {
			return "", ErrUnavailable
		}
		dst, e := root.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			src.Close()
			return "", e
		}
		h := sha256.New()
		n, copyErr := io.Copy(io.MultiWriter(dst, h), io.LimitReader(contextReader{ctx, src}, entry.Size+1))
		srcErr := src.Close()
		syncErr := dst.Sync()
		dstErr := dst.Close()
		if copyErr != nil || srcErr != nil || syncErr != nil || dstErr != nil || n != entry.Size || hex.EncodeToString(h.Sum(nil)) != entry.SHA256 {
			return "", ErrUnavailable
		}
		manifest.Files = append(manifest.Files, entry)
	}

	customEntries, e := writeCustomToAttempt(ctx, root, attempt, items, dirs)
	if e != nil {
		return "", e
	}
	manifest.Files = append(manifest.Files, customEntries...)
	sort.Slice(manifest.Files, func(i, j int) bool { return manifest.Files[i].Path < manifest.Files[j].Path })

	{
		f, e := root.OpenFile(attempt+"/manifest.json", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			return "", e
		}
		e = writeJSON(f, manifest)
		closeErr := f.Close()
		if e != nil {
			return "", e
		}
		if closeErr != nil {
			return "", closeErr
		}
	}
	lease, e := root.OpenFile(attempt+"/.read.lock", os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if e != nil {
		return "", e
	}
	e = lease.Sync()
	lease.Close()
	if e != nil {
		return "", e
	}
	orderedDirs := make([]string, 0, len(dirs)+1)
	for d := range dirs {
		orderedDirs = append(orderedDirs, d)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(orderedDirs)))
	orderedDirs = append(orderedDirs, attempt)
	for _, d := range orderedDirs {
		if e := syncDir(filepath.Join(m.o.Directory, filepath.FromSlash(d))); e != nil {
			return "", e
		}
	}
	if e := checkContext(ctx); e != nil {
		return "", e
	}
	if e := root.Rename(attempt, "versions/"+generation); e != nil {
		return "", e
	}
	if e := syncDir(filepath.Join(m.o.Directory, "versions")); e != nil {
		_ = removeTree(root, "versions/"+generation)
		return "", e
	}
	if e := commitStore(); e != nil {
		_ = removeTree(root, "versions/"+generation)
		return "", e
	}
	if e := m.publish(generation); e != nil {
		if rollbackStore != nil {
			_ = rollbackStore()
		}
		_ = removeTree(root, "versions/"+generation)
		return "", e
	}
	_ = m.gc(root, generation)
	return generation, nil
}

// UpsertCustom creates or updates a custom script under 自定义/<name> using CAS on expectedSHA256.
// For a new script, pass expectedSHA256 == "". For updating an existing script, pass its current SHA-256.
func (m *Manager) UpsertCustom(ctx context.Context, name string, rawContent []byte, expectedSHA256 string) (CustomMutationResult, error) {
	canonName, ok := canonicalCustomName(name)
	if !ok || (expectedSHA256 != "" && !validDigest(expectedSHA256)) {
		return CustomMutationResult{}, ErrCustomInvalid
	}
	name = canonName
	content, e := cleanCustomContent(rawContent)
	if e != nil {
		return CustomMutationResult{}, e
	}
	sum := sha256.Sum256(content)
	newHash := hex.EncodeToString(sum[:])

	lock, root, e := m.acquire()
	if e != nil {
		return CustomMutationResult{}, e
	}
	defer root.Close()
	defer func() { unlockFile(lock); lock.Close() }()
	if e := m.cleanupStaging(root); e != nil {
		return CustomMutationResult{}, e
	}

	items, e := m.readCustomStore(ctx, root, true)
	if e != nil {
		return CustomMutationResult{}, e
	}

	key := normalizeCustomKey(name)
	matchIdx := -1
	var otherTotal int64
	for i, item := range items {
		if normalizeCustomKey(item.name) == key {
			matchIdx = i
		} else {
			otherTotal += item.size
		}
	}

	created := matchIdx < 0
	targetName := name
	if matchIdx >= 0 {
		existing := items[matchIdx]
		targetName = existing.name
		if expectedSHA256 == "" || expectedSHA256 != existing.sha256 {
			return CustomMutationResult{}, &CustomConflictError{ExistingSHA256: existing.sha256}
		}
		if existing.sha256 == newHash {
			if cur, err := m.Current(); err == nil {
				gen := cur.Manifest.Generation
				hasEntry := false
				for _, f := range cur.Manifest.Files {
					if f.Path == CustomPrefix+targetName && f.SHA256 == newHash {
						hasEntry = true
						break
					}
				}
				valid := hasEntry && cur.Verify(ctx) == nil
				cur.Close()
				if valid {
					return CustomMutationResult{
						Generation: gen,
						Created:    false,
						Reused:     true,
						Script:     CustomScript{Name: targetName, Path: CustomPrefix + targetName, Size: int64(len(content)), SHA256: newHash},
					}, nil
				}
			}
		}
	} else {
		if expectedSHA256 != "" {
			return CustomMutationResult{}, &CustomConflictError{ExistingSHA256: ""}
		}
		if len(items)+1 > MaxCustomFiles {
			return CustomMutationResult{}, ErrCustomLimit
		}
	}
	if otherTotal+int64(len(content)) > MaxCustomTotalBytes {
		return CustomMutationResult{}, ErrCustomLimit
	}

	var previousContent []byte
	if matchIdx >= 0 {
		previousContent = items[matchIdx].content
	}
	updated := storedCustomFile{name: targetName, size: int64(len(content)), sha256: newHash, content: content}
	if matchIdx >= 0 {
		items[matchIdx] = updated
	} else {
		items = append(items, updated)
		sort.Slice(items, func(i, j int) bool { return items[i].name < items[j].name })
	}

	gen, e := m.stageAndPublishLocal(
		ctx,
		root,
		items,
		func() error {
			return m.writeCustomFileAtomically(root, targetName, content)
		},
		func() error {
			if previousContent != nil {
				return m.writeCustomFileAtomically(root, targetName, previousContent)
			}
			err := root.Remove(customStoreDir + "/" + targetName)
			_ = syncDir(filepath.Join(m.o.Directory, customStoreDir))
			return err
		},
	)
	if e != nil {
		return CustomMutationResult{}, e
	}
	return CustomMutationResult{
		Generation: gen,
		Created:    created,
		Script:     CustomScript{Name: targetName, Path: CustomPrefix + targetName, Size: updated.size, SHA256: newHash},
	}, nil
}

// DeleteCustom removes CustomPrefix+<name> using CAS on expectedSHA256 and publishes a new generation.
func (m *Manager) DeleteCustom(ctx context.Context, name string, expectedSHA256 string) (string, error) {
	canonName, ok := canonicalCustomName(name)
	if !ok || !validDigest(expectedSHA256) {
		return "", ErrCustomInvalid
	}
	name = canonName
	lock, root, e := m.acquire()
	if e != nil {
		return "", e
	}
	defer root.Close()
	defer func() { unlockFile(lock); lock.Close() }()
	if e := m.cleanupStaging(root); e != nil {
		return "", e
	}

	items, e := m.readCustomStore(ctx, root, true)
	if e != nil {
		return "", e
	}
	key := normalizeCustomKey(name)
	matchIdx := -1
	for i, item := range items {
		if normalizeCustomKey(item.name) == key {
			matchIdx = i
			break
		}
	}
	if matchIdx < 0 {
		return "", ErrCustomNotFound
	}
	targetName := items[matchIdx].name
	if items[matchIdx].sha256 != expectedSHA256 {
		return "", &CustomConflictError{ExistingSHA256: items[matchIdx].sha256}
	}

	deletedContent := items[matchIdx].content
	remaining := append([]storedCustomFile{}, items[:matchIdx]...)
	remaining = append(remaining, items[matchIdx+1:]...)

	return m.stageAndPublishLocal(
		ctx,
		root,
		remaining,
		func() error {
			if e := root.Remove(customStoreDir + "/" + targetName); e != nil {
				return e
			}
			return syncDir(filepath.Join(m.o.Directory, customStoreDir))
		},
		func() error {
			return m.writeCustomFileAtomically(root, targetName, deletedContent)
		},
	)
}

// ReadScriptText reads a verified UTF-8 script from the current snapshot for admin preview/editing.
func (m *Manager) ReadScriptText(ctx context.Context, scriptPath string, maxBytes int64) (File, string, string, error) {
	if maxBytes <= 0 || maxBytes > 8<<20 {
		return File{}, "", "", errors.New("invalid script read limit")
	}
	if !isScript(scriptPath) || scriptPath == RecommendedPath {
		return File{}, "", "", ErrCustomInvalid
	}
	gen, scripts, e := m.ReadVerifiedScripts(ctx, scriptPath, maxBytes, maxBytes)
	if e != nil {
		if strings.Contains(e.Error(), "no matching scripts") {
			return File{}, "", "", ErrCustomNotFound
		}
		return File{}, "", "", e
	}
	if len(scripts) != 1 {
		return File{}, "", "", ErrCustomNotFound
	}
	if !utf8.Valid(scripts[0].Content) {
		return File{}, "", "", errors.New("script is not valid UTF-8 text")
	}
	return scripts[0].File, gen, string(scripts[0].Content), nil
}

// InspectCustom performs a read-only integrity and quota check on the custom directory for doctor.
func (m *Manager) InspectCustom(ctx context.Context) (int, int64, error) {
	info, e := os.Lstat(m.o.Directory)
	if errors.Is(e, os.ErrNotExist) {
		return 0, 0, nil
	}
	if e != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return 0, 0, errors.New("source root must not be a symlink")
	}
	root, e := os.OpenRoot(m.o.Directory)
	if e != nil {
		return 0, 0, e
	}
	defer root.Close()
	items, e := m.readCustomStore(ctx, root, false)
	if e != nil {
		return 0, 0, e
	}
	var total int64
	for _, item := range items {
		total += item.size
	}
	return len(items), total, nil
}

// BackupCustom copies verified custom scripts into destSourcesDir/custom and returns name->sha256.
func (m *Manager) BackupCustom(ctx context.Context, destSourcesDir string) (map[string]string, error) {
	info, e := os.Lstat(m.o.Directory)
	if errors.Is(e, os.ErrNotExist) {
		return nil, nil
	}
	if e != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("source root must not be a symlink")
	}
	root, e := os.OpenRoot(m.o.Directory)
	if e != nil {
		return nil, e
	}
	defer root.Close()
	items, e := m.readCustomStore(ctx, root, false)
	if e != nil || len(items) == 0 {
		return nil, e
	}
	customDest := filepath.Join(destSourcesDir, customStoreDir)
	if e := os.MkdirAll(customDest, 0700); e != nil {
		return nil, e
	}
	hashes := make(map[string]string, len(items))
	for _, item := range items {
		if e := checkContext(ctx); e != nil {
			return nil, e
		}
		target := filepath.Join(customDest, item.name)
		f, e := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			return nil, e
		}
		n, writeErr := f.Write(item.content)
		syncErr := f.Sync()
		closeErr := f.Close()
		if writeErr != nil || syncErr != nil || closeErr != nil || int64(n) != item.size {
			return nil, errors.New("failed to back up custom source")
		}
		hashes[item.name] = item.sha256
	}
	return hashes, nil
}
