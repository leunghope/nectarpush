package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type testManifestFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

func writeManifest(t *testing.T, root string, round string, roundStart *int64, startedAt, finishedAt int64) string {
	t.Helper()
	var files []testManifestFile
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == manifestName || rel == placeholder {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		files = append(files, testManifestFile{Path: rel, Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// keep canonical order
	for i := 0; i < len(files); i++ {
		for j := i + 1; j < len(files); j++ {
			if files[j].Path < files[i].Path {
				files[i], files[j] = files[j], files[i]
			}
		}
	}
	h := sha256.New()
	for _, f := range files {
		h.Write([]byte(f.Path + "\x00" + itoa(f.Size) + "\x00" + f.SHA256 + "\n"))
	}
	digest := hex.EncodeToString(h.Sum(nil))
	doc := map[string]any{
		"schema":       1,
		"buildId":      "test-build-" + round,
		"startedAtMs":  startedAt,
		"finishedAtMs": finishedAt,
		"files":        files,
		"digest":       digest,
	}
	if round != "" {
		doc["round"] = round
	}
	if roundStart != nil {
		doc["roundStartedAtMs"] = *roundStart
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, manifestName), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return digest
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [24]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// makeDist creates a valid built dist with a matching manifest. startedAt is
// the manifest build start; file mtimes are set to startedAt+1.
func makeDist(t *testing.T, dir, round string, roundStart *int64, startedAt int64) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	index := "<!doctype html><html><body><div id=\"root\"></div><script type=\"module\" src=\"/assets/app.js\"></script></body></html>"
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(index), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "assets", "app.js"), []byte("console.log('nectar');\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	digest := writeManifest(t, dir, round, roundStart, startedAt, startedAt+1000)
	files := []string{filepath.Join(dir, "index.html"), filepath.Join(dir, "assets", "app.js")}
	for _, f := range files {
		when := time.UnixMilli(startedAt + 1)
		if err := os.Chtimes(f, when, when); err != nil {
			t.Fatal(err)
		}
	}
	return digest
}

func TestValidateDistAcceptsFreshBuild(t *testing.T) {
	dir := t.TempDir()
	start := time.Now().UnixMilli()
	roundStart := start
	digest := makeDist(t, dir, "round-1", &roundStart, start)
	dist, err := validateDist(dir, options{notOlderThanMS: roundStart, round: "round-1"})
	if err != nil {
		t.Fatalf("validateDist: %v", err)
	}
	if dist.Digest != digest {
		t.Fatalf("digest = %s, want %s", dist.Digest, digest)
	}
	if len(dist.Files) != 2 {
		t.Fatalf("files = %d, want 2", len(dist.Files))
	}
	// A fresh manual build (no round marker) remains verifiable without a round start.
	manualDir := t.TempDir()
	manualStart := time.Now().UnixMilli()
	makeDist(t, manualDir, "", nil, manualStart)
	if _, err := validateDist(manualDir, options{}); err != nil {
		t.Fatalf("manual validateDist: %v", err)
	}
}

func TestValidateDistRejectsPlaceholderOnly(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, placeholder), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := validateDist(dir, options{}); err == nil || !strings.Contains(err.Error(), "no built files") {
		t.Fatalf("placeholder-only error = %v, want no built files", err)
	}
}

func TestValidateDistRejectsMissingOrEmptyIndex(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "assets", "app.js"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := validateDist(dir, options{}); err == nil || !strings.Contains(err.Error(), "index.html") {
		t.Fatalf("missing index error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.html"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := validateDist(dir, options{}); err == nil || !strings.Contains(err.Error(), "index.html") {
		t.Fatalf("empty index error = %v", err)
	}
}

func TestValidateDistRejectsMissingAssets(t *testing.T) {
	// index references an asset that is absent
	dir := t.TempDir()
	start := time.Now().UnixMilli()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(`<div id="root"></div><script src="/assets/missing.js"></script>`), 0o644); err != nil {
		t.Fatal(err)
	}
	writeManifest(t, dir, "", nil, start, start+1000)
	if _, err := validateDist(dir, options{}); err == nil || !strings.Contains(err.Error(), "missing or empty asset") {
		t.Fatalf("missing asset error = %v", err)
	}

	// index references no assets at all
	dir2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir2, "index.html"), []byte(`<div id="root"></div>`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := validateDist(dir2, options{}); err == nil || !strings.Contains(err.Error(), "references no built assets") {
		t.Fatalf("no asset refs error = %v", err)
	}
}

func TestValidateDistRejectsOldOrTamperedArtifacts(t *testing.T) {
	// Missing manifest: foreign/old artifact.
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(`<div id="root"></div><script src="/assets/app.js"></script>`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "assets", "app.js"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := validateDist(dir, options{}); err == nil || !strings.Contains(err.Error(), "no .np-build-manifest.json") {
		t.Fatalf("missing manifest error = %v", err)
	}

	// Tampered hash after manifest.
	tampered := t.TempDir()
	start := time.Now().UnixMilli()
	makeDist(t, tampered, "", nil, start)
	if err := os.WriteFile(filepath.Join(tampered, "assets", "app.js"), []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := validateDist(tampered, options{}); err == nil || !strings.Contains(err.Error(), "does not match the build manifest hash") {
		t.Fatalf("tampered error = %v", err)
	}

	// Extra stale file not in manifest.
	extra := t.TempDir()
	start = time.Now().UnixMilli()
	makeDist(t, extra, "", nil, start)
	if err := os.WriteFile(filepath.Join(extra, "assets", "old.js"), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := validateDist(extra, options{}); err == nil || !strings.Contains(err.Error(), "not recorded") {
		t.Fatalf("extra stale file error = %v", err)
	}

	// Different build round (artifacts from an earlier round).
	old := t.TempDir()
	oldStart := time.Now().Add(-time.Hour).UnixMilli()
	oldRound := oldStart
	makeDist(t, old, "round-1", &oldRound, oldStart)
	if _, err := validateDist(old, options{notOlderThanMS: oldStart + 60_000, round: "round-2"}); err == nil || !strings.Contains(err.Error(), "different build round") {
		t.Fatalf("old round error = %v", err)
	}

	// Round marker missing while a round start is required.
	noRound := t.TempDir()
	start = time.Now().UnixMilli()
	makeDist(t, noRound, "", nil, start)
	if _, err := validateDist(noRound, options{notOlderThanMS: start}); err == nil || !strings.Contains(err.Error(), "without a round-start marker") {
		t.Fatalf("missing round marker error = %v", err)
	}
}

func TestRecordWritesEmbeddedMetadataAndRejectsMismatchedDest(t *testing.T) {
	src := t.TempDir()
	roundStart := time.Now().UnixMilli()
	digest := makeDist(t, src, "round-3", &roundStart, roundStart)
	dest := t.TempDir()
	copyFile(t, filepath.Join(src, "index.html"), filepath.Join(dest, "index.html"))
	copyFile(t, filepath.Join(src, "assets", "app.js"), filepath.Join(dest, "assets", "app.js"))
	if err := os.WriteFile(filepath.Join(dest, placeholder), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "embedmeta_gen.go")
	if err := runRecord([]string{"--source", src, "--dest", dest, "--out", out, "--not-older-than", itoa(roundStart), "--round", "round-3"}); err != nil {
		t.Fatalf("runRecord: %v", err)
	}
	generated, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	text := string(generated)
	for _, want := range []string{
		"embeddedBuildInfo = BuildInfo{",
		`WebDigest:      "` + digest + `"`,
		`BuildID:        "test-build-round-3"`,
		`Round:          "round-3"`,
		`embeddedMeta["index.html"]`,
		`embeddedMeta[".gitkeep"]`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("generated file missing %q\n%s", want, text)
		}
	}

	// Tamper the copied destination: record must refuse before generating.
	if err := os.WriteFile(filepath.Join(dest, "assets", "app.js"), []byte("old copy"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runRecord([]string{"--source", src, "--dest", dest, "--out", filepath.Join(t.TempDir(), "x.go")}); err == nil || !strings.Contains(err.Error(), "does not match the validated web dist") {
		t.Fatalf("tampered destination error = %v", err)
	}

	// Extra file in destination must be refused too.
	dest2 := t.TempDir()
	copyFile(t, filepath.Join(src, "index.html"), filepath.Join(dest2, "index.html"))
	copyFile(t, filepath.Join(src, "assets", "app.js"), filepath.Join(dest2, "assets", "app.js"))
	if err := os.WriteFile(filepath.Join(dest2, "assets", "stale.js"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runRecord([]string{"--source", src, "--dest", dest2, "--out", filepath.Join(t.TempDir(), "x.go")}); err == nil || !strings.Contains(err.Error(), "unexpected file") {
		t.Fatalf("extra destination file error = %v", err)
	}
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, st.Mode().Perm()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(dst, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
}
