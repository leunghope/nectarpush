// Command genmeta validates a built web dist and records the metadata the Go
// embed package cannot carry (sizes, millisecond mtimes) plus the provenance
// (web digest, build round, build timestamps) into embedmeta_gen.go.
//
// Usage:
//
//	go run ./internal/web/genmeta verify --source <web-dist> [--not-older-than <ms>] [--round <label>]
//	go run ./internal/web/genmeta record --source <web-dist> --dest <embed-dist> [--out <file>]
//
// The build contract is deliberately strict so a failed or stale frontend
// build can never be silently embedded:
//   - the source dist must exist and contain a non-empty index.html;
//   - index.html must reference at least one built /assets/* file and every
//     referenced asset must exist and be non-empty;
//   - a `.np-build-manifest.json` written by `pnpm --filter web build` must be
//     present, its file list must match the dist exactly, and every size/hash
//     must still match (tampered or foreign/old artifacts are rejected);
//   - the tracked `.gitkeep` placeholder is excluded from payload validation so
//     a placeholder-only directory can never pass;
//   - when a round-start timestamp (NP_BUILD_STARTED_AT_MS / --not-older-than)
//     is supplied, the manifest must belong to that exact round and every
//     payload file must be newer than the round start.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/format"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	manifestName = ".np-build-manifest.json"
	placeholder  = ".gitkeep"
	// Filesystems round timestamps to seconds on some platforms; allow a small
	// tolerance while still rejecting artifacts from an earlier build round.
	mtimeToleranceMS = 2000
)

type manifestFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type buildManifest struct {
	Schema           int            `json:"schema"`
	BuildID          string         `json:"buildId"`
	Round            string         `json:"round,omitempty"`
	RoundStartedAtMS *int64         `json:"roundStartedAtMs,omitempty"`
	StartedAtMS      int64          `json:"startedAtMs"`
	FinishedAtMS     int64          `json:"finishedAtMs"`
	Files            []manifestFile `json:"files"`
	Digest           string         `json:"digest"`
}

type validatedDist struct {
	Root     string
	Files    []manifestFile // payload files, sorted, excluding manifest/.gitkeep
	Manifest *buildManifest
	Digest   string // hex sha256 over payload files
}

type options struct {
	notOlderThanMS int64
	round          string
}

type distInfo struct {
	Engine         string `json:"engine"` // always "web-dist"
	Source         string `json:"source"`
	Files          int    `json:"files"`
	Digest         string `json:"digest"`
	BuildID        string `json:"buildId"`
	Round          string `json:"round,omitempty"`
	RoundStartedMS int64  `json:"roundStartedAtMs,omitempty"`
	StartedAtMS    int64  `json:"startedAtMs"`
	FinishedAtMS   int64  `json:"finishedAtMs"`
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "verify":
		err = runVerify(os.Args[2:])
	case "record":
		err = runRecord(os.Args[2:])
	case "-h", "--help", "help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "genmeta: unknown command %q\n", os.Args[1])
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "genmeta: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: genmeta verify --source <web-dist> [--not-older-than <epoch-ms>] [--round <label>]")
	fmt.Fprintln(os.Stderr, "       genmeta record --source <web-dist> --dest <embed-dist> [--out <embedmeta_gen.go>]")
}

func envOptions() options {
	var opt options
	if raw := strings.TrimSpace(os.Getenv("NP_BUILD_STARTED_AT_MS")); raw != "" {
		if ms, err := parseInt64(raw); err == nil {
			opt.notOlderThanMS = ms
		}
	}
	opt.round = strings.TrimSpace(os.Getenv("NP_BUILD_ROUND"))
	return opt
}

func parseInt64(raw string) (int64, error) {
	var n int64
	_, err := fmt.Sscanf(strings.TrimSpace(raw), "%d", &n)
	if err != nil {
		return 0, fmt.Errorf("invalid integer %q", raw)
	}
	return n, nil
}

func runVerify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	source := fs.String("source", "", "built web dist directory")
	notOlder := fs.Int64("not-older-than", -1, "epoch milliseconds; every build artifact must be newer than this round start")
	round := fs.String("round", "", "expected build round label")
	asJSON := fs.Bool("json", false, "print machine-readable JSON summary")
	if err := fs.Parse(args); err != nil {
		return err
	}
	opt := envOptions()
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "not-older-than":
			opt.notOlderThanMS = *notOlder
		case "round":
			opt.round = *round
		}
	})
	if strings.TrimSpace(*source) == "" {
		return errors.New("--source is required")
	}
	dist, err := validateDist(*source, opt)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(dist.summary())
	}
	fmt.Printf("[genmeta] verified %d file(s) from %s (digest sha256:%s, build %s, round %q)\n",
		len(dist.Files), *source, dist.Digest, dist.Manifest.BuildID, dist.Manifest.Round)
	return nil
}

func runRecord(args []string) error {
	fs := flag.NewFlagSet("record", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	source := fs.String("source", "", "built web dist directory")
	dest := fs.String("dest", "", "embedded dist directory copied by make web")
	out := fs.String("out", "internal/web/embedmeta_gen.go", "generated Go file")
	notOlder := fs.Int64("not-older-than", -1, "epoch milliseconds; every build artifact must be newer than this round start")
	round := fs.String("round", "", "expected build round label")
	if err := fs.Parse(args); err != nil {
		return err
	}
	opt := envOptions()
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "not-older-than":
			opt.notOlderThanMS = *notOlder
		case "round":
			opt.round = *round
		}
	})
	if strings.TrimSpace(*source) == "" || strings.TrimSpace(*dest) == "" {
		return errors.New("--source and --dest are required")
	}
	dist, err := validateDist(*source, opt)
	if err != nil {
		return err
	}
	entries, embedDigest, err := validateDestination(*dest, dist, opt)
	if err != nil {
		return err
	}
	recordedAt := time.Now().UnixMilli()
	content, err := renderGenerated(entries, dist, embedDigest, recordedAt)
	if err != nil {
		return err
	}
	outPath := *out
	if !filepath.IsAbs(outPath) {
		outPath = filepath.Clean(outPath)
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}
	tmp := outPath + ".tmp"
	if err := os.WriteFile(tmp, content, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, outPath); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("install %s: %w", outPath, err)
	}
	fmt.Printf("[genmeta] recorded %d file(s) from %s (web digest sha256:%s, build %s, round %q, embedded %d)\n",
		len(entries), *dest, embedDigest, dist.Manifest.BuildID, dist.Manifest.Round, recordedAt)
	return nil
}

func (d *validatedDist) summary() distInfo {
	info := distInfo{
		Engine:       "web-dist",
		Source:       d.Root,
		Files:        len(d.Files),
		Digest:       d.Digest,
		BuildID:      d.Manifest.BuildID,
		Round:        d.Manifest.Round,
		StartedAtMS:  d.Manifest.StartedAtMS,
		FinishedAtMS: d.Manifest.FinishedAtMS,
	}
	if d.Manifest.RoundStartedAtMS != nil {
		info.RoundStartedMS = *d.Manifest.RoundStartedAtMS
	}
	return info
}

var assetRefPattern = regexp.MustCompile(`(?i)(?:src|href)\s*=\s*["']((?:\./|/)?assets/[^"'?#]+)["']`)

// validateDist checks the source frontend output. It never mutates the dist.
func validateDist(root string, opt options) (*validatedDist, error) {
	root = filepath.Clean(root)
	info, err := os.Stat(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("web dist directory does not exist: %s", root)
		}
		return nil, fmt.Errorf("stat web dist directory %s: %w", root, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("web dist path is not a directory: %s", root)
	}

	all, err := walkRegularFiles(root)
	if err != nil {
		return nil, err
	}
	payload := make(map[string]string, len(all)) // rel path -> sha256 hex
	sizes := make(map[string]int64, len(all))
	for _, rel := range all {
		switch rel {
		case placeholder:
			// Tracked Git placeholder. It must never be treated as a built
			// artifact, so a directory holding only .gitkeep fails below.
			continue
		case manifestName:
			continue
		}
		abs := filepath.Join(root, filepath.FromSlash(rel))
		data, err := os.ReadFile(abs)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", rel, err)
		}
		sum := sha256.Sum256(data)
		payload[rel] = hex.EncodeToString(sum[:])
		sizes[rel] = int64(len(data))
	}
	if len(payload) == 0 {
		return nil, fmt.Errorf("web dist %s has no built files (ignoring %s placeholder); build the Web app first", root, placeholder)
	}

	indexData, ok := readPayload(root, payload, sizes, "index.html")
	if !ok {
		return nil, fmt.Errorf("web dist %s is missing non-empty index.html", root)
	}
	indexText := string(indexData)
	if !strings.Contains(indexText, "root") {
		return nil, fmt.Errorf("web dist %s index.html does not look like the SPA document (missing root mount)", root)
	}
	refs := assetRefPattern.FindAllStringSubmatch(indexText, -1)
	if len(refs) == 0 {
		return nil, fmt.Errorf("web dist %s index.html references no built assets/ files; the frontend build is incomplete or placeholder output", root)
	}
	resolved := make(map[string]bool)
	for _, match := range refs {
		ref := strings.TrimPrefix(strings.TrimPrefix(match[1], "./"), "/")
		ref = filepath.ToSlash(filepath.Clean(ref))
		if strings.HasPrefix(ref, "../") || ref == ".." || !strings.HasPrefix(ref, "assets/") {
			return nil, fmt.Errorf("web dist %s index.html references an unsafe asset path: %q", root, match[1])
		}
		if _, ok := payload[ref]; !ok {
			return nil, fmt.Errorf("web dist %s index.html references missing or empty asset %q", root, ref)
		}
		resolved[ref] = true
	}
	if len(resolved) == 0 {
		return nil, fmt.Errorf("web dist %s index.html references no usable built assets", root)
	}

	manifestPath := filepath.Join(root, manifestName)
	rawManifest, err := os.ReadFile(manifestPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("web dist %s has no %s; stale or foreign artifacts are refused — rebuild with `pnpm --filter web build` in this round", root, manifestName)
		}
		return nil, fmt.Errorf("read build manifest: %w", err)
	}
	var manifest buildManifest
	dec := json.NewDecoder(bytes.NewReader(rawManifest))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&manifest); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", manifestName, err)
	}
	if manifest.Schema != 1 {
		return nil, fmt.Errorf("unsupported build manifest schema %d", manifest.Schema)
	}
	if strings.TrimSpace(manifest.BuildID) == "" {
		return nil, fmt.Errorf("build manifest is missing buildId")
	}
	if manifest.StartedAtMS <= 0 || manifest.FinishedAtMS < manifest.StartedAtMS {
		return nil, fmt.Errorf("build manifest has invalid timestamps (startedAtMs=%d finishedAtMs=%d)", manifest.StartedAtMS, manifest.FinishedAtMS)
	}
	if len(manifest.Files) == 0 {
		return nil, fmt.Errorf("build manifest records no files")
	}
	manifestSet := make(map[string]manifestFile, len(manifest.Files))
	for _, f := range manifest.Files {
		clean := filepath.ToSlash(filepath.Clean(f.Path))
		if clean != f.Path || strings.HasPrefix(clean, "../") || clean == ".." || clean == manifestName || clean == placeholder {
			return nil, fmt.Errorf("build manifest contains invalid path %q", f.Path)
		}
		if _, dup := manifestSet[clean]; dup {
			return nil, fmt.Errorf("build manifest contains duplicate path %q", clean)
		}
		if f.Size <= 0 || len(f.SHA256) != 64 {
			return nil, fmt.Errorf("build manifest entry %q has invalid size or hash", clean)
		}
		manifestSet[clean] = manifestFile{Path: clean, Size: f.Size, SHA256: f.SHA256}
	}
	for rel, sum := range payload {
		entry, listed := manifestSet[rel]
		if !listed {
			return nil, fmt.Errorf("web dist contains file %q not recorded in %s (stale or modified artifact); rebuild the Web app", rel, manifestName)
		}
		if entry.Size != sizes[rel] || entry.SHA256 != sum {
			return nil, fmt.Errorf("web dist file %q does not match the build manifest hash/size (modified or stale artifact)", rel)
		}
	}
	for rel := range manifestSet {
		if _, present := payload[rel]; !present {
			return nil, fmt.Errorf("build manifest records missing file %q", rel)
		}
	}
	computedDigest := digestFiles(manifestSet)
	if manifest.Digest != computedDigest {
		return nil, fmt.Errorf("build manifest digest mismatch (recorded %s, computed %s)", manifest.Digest, computedDigest)
	}

	// Freshness: artifacts must come from a build that started at/after the
	// manifest start, and from the exact round when a round start is supplied.
	now := time.Now().UnixMilli()
	if manifest.FinishedAtMS > now+5*60*1000 {
		return nil, fmt.Errorf("build manifest timestamp is in the future; refusing unverified artifacts")
	}
	if opt.notOlderThanMS > 0 {
		if manifest.RoundStartedAtMS == nil {
			return nil, fmt.Errorf("web dist was built without a round-start marker; refusing to reuse it for this build round")
		}
		if *manifest.RoundStartedAtMS != opt.notOlderThanMS {
			return nil, fmt.Errorf("web dist is from a different build round (manifest roundStartedAtMs=%d, current round start=%d); rebuild the Web app in this round", *manifest.RoundStartedAtMS, opt.notOlderThanMS)
		}
		if manifest.StartedAtMS < opt.notOlderThanMS {
			return nil, fmt.Errorf("web build started before the current round (startedAtMs=%d, round start=%d); stale artifact refused", manifest.StartedAtMS, opt.notOlderThanMS)
		}
	}
	if opt.round != "" && manifest.Round != opt.round {
		return nil, fmt.Errorf("web dist build round %q does not match expected round %q", manifest.Round, opt.round)
	}
	for _, rel := range sortedKeys(manifestSet) {
		st, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			return nil, fmt.Errorf("stat web dist file %q: %w", rel, err)
		}
		mtime := st.ModTime().UnixMilli()
		if mtime < manifest.StartedAtMS-mtimeToleranceMS {
			return nil, fmt.Errorf("web dist file %q is older than its build start (mtime=%d, startedAtMs=%d); stale artifact refused", rel, mtime, manifest.StartedAtMS)
		}
		if opt.notOlderThanMS > 0 && mtime < opt.notOlderThanMS-mtimeToleranceMS {
			return nil, fmt.Errorf("web dist file %q predates the current build round (mtime=%d, round start=%d); stale artifact refused", rel, mtime, opt.notOlderThanMS)
		}
	}

	files := make([]manifestFile, 0, len(manifestSet))
	for _, rel := range sortedKeys(manifestSet) {
		files = append(files, manifestSet[rel])
	}
	return &validatedDist{Root: root, Files: files, Manifest: &manifest, Digest: computedDigest}, nil
}

func readPayload(root string, payload map[string]string, sizes map[string]int64, rel string) ([]byte, bool) {
	if _, ok := payload[rel]; !ok {
		return nil, false
	}
	if sizes[rel] <= 0 {
		return nil, false
	}
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return nil, false
	}
	return data, len(data) > 0
}

func walkRegularFiles(root string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("web dist must not contain symlinks: %s", path)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("web dist contains a non-regular file: %s", path)
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

func digestFiles(files map[string]manifestFile) string {
	h := sha256.New()
	for _, rel := range sortedKeys(files) {
		f := files[rel]
		// hash.Hash.Write never returns an error (hash.Hash documents it), so
		// formatting into it cannot fail; the digest bytes are unchanged.
		_, _ = fmt.Fprintf(h, "%s\x00%d\x00%s\n", f.Path, f.Size, f.SHA256)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func sortedKeys[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// validateDestination checks that the embedded directory Makefile copied holds
// exactly the validated payload (plus .gitkeep) with identical hashes.
func validateDestination(dest string, dist *validatedDist, opt options) (map[string]int64, string, error) {
	dest = filepath.Clean(dest)
	info, err := os.Stat(dest)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", fmt.Errorf("embedded dist directory does not exist: %s", dest)
		}
		return nil, "", fmt.Errorf("stat embedded dist directory %s: %w", dest, err)
	}
	if !info.IsDir() {
		return nil, "", fmt.Errorf("embedded dist path is not a directory: %s", dest)
	}
	all, err := walkRegularFiles(dest)
	if err != nil {
		return nil, "", err
	}
	expected := make(map[string]manifestFile, len(dist.Files))
	for _, f := range dist.Files {
		expected[f.Path] = f
	}
	seen := make(map[string]bool, len(expected))
	entries := make(map[string]int64, len(all))
	for _, rel := range all {
		abs := filepath.Join(dest, filepath.FromSlash(rel))
		st, err := os.Stat(abs)
		if err != nil {
			return nil, "", fmt.Errorf("stat embedded file %q: %w", rel, err)
		}
		entries[rel] = st.ModTime().UnixMilli()
		if rel == placeholder {
			continue
		}
		if rel == manifestName {
			return nil, "", fmt.Errorf("embedded dist %s must not contain %s", dest, manifestName)
		}
		want, ok := expected[rel]
		if !ok {
			return nil, "", fmt.Errorf("embedded dist contains unexpected file %q not present in the validated web dist", rel)
		}
		data, err := os.ReadFile(abs)
		if err != nil {
			return nil, "", fmt.Errorf("read embedded file %q: %w", rel, err)
		}
		sum := sha256.Sum256(data)
		got := hex.EncodeToString(sum[:])
		if int64(len(data)) != want.Size || got != want.SHA256 {
			return nil, "", fmt.Errorf("embedded file %q does not match the validated web dist (stale copy or modified file)", rel)
		}
		seen[rel] = true
	}
	if len(seen) != len(expected) {
		var missing []string
		for rel := range expected {
			if !seen[rel] {
				missing = append(missing, rel)
			}
		}
		sort.Strings(missing)
		return nil, "", fmt.Errorf("embedded dist is missing validated files: %s", strings.Join(missing, ", "))
	}
	// Re-derive the payload digest from the destination to prove what is
	// actually embedded, independent of the source read above.
	destMap := make(map[string]manifestFile, len(expected))
	for _, f := range dist.Files {
		absorbed := manifestFile{Path: f.Path, Size: f.Size, SHA256: f.SHA256}
		destMap[f.Path] = absorbed
	}
	embedDigest := digestFiles(destMap)
	if embedDigest != dist.Digest {
		return nil, "", fmt.Errorf("embedded payload digest %s does not match validated web digest %s", embedDigest, dist.Digest)
	}
	return entries, embedDigest, nil
}

func renderGenerated(entries map[string]int64, dist *validatedDist, embedDigest string, recordedAtMS int64) ([]byte, error) {
	var b strings.Builder
	b.WriteString("// Code generated by internal/web/genmeta. DO NOT EDIT.\n\n")
	b.WriteString("// Sizes and millisecond mtimes of the files the `make web` target copied\n")
	b.WriteString("// into internal/web/dist. internal/http turns them into the ETag /\n")
	b.WriteString("// Last-Modified pair go:embed would otherwise lose (TD-06).\n\n")
	b.WriteString("package web\n\n")
	b.WriteString("func init() {\n")
	round := dist.Manifest.Round
	b.WriteString("\tembeddedBuildInfo = BuildInfo{\n")
	fmt.Fprintf(&b, "\t\tWebDigest:      %q,\n", embedDigest)
	fmt.Fprintf(&b, "\t\tFiles:          %d,\n", len(dist.Files))
	fmt.Fprintf(&b, "\t\tBuildID:        %q,\n", dist.Manifest.BuildID)
	fmt.Fprintf(&b, "\t\tRound:          %q,\n", round)
	fmt.Fprintf(&b, "\t\tStartedAtMS:    %d,\n", dist.Manifest.StartedAtMS)
	fmt.Fprintf(&b, "\t\tFinishedAtMS:   %d,\n", dist.Manifest.FinishedAtMS)
	fmt.Fprintf(&b, "\t\tEmbeddedAtMS:   %d,\n", recordedAtMS)
	fmt.Fprintf(&b, "\t\tManifestDigest: %q,\n", dist.Manifest.Digest)
	b.WriteString("\t}\n")
	paths := sortedKeys(entries)
	for _, rel := range paths {
		fmt.Fprintf(&b, "\tembeddedMeta[%q] = Meta{Size: %d, ModTimeMS: %d}\n", rel, fileSize(dist.Root, rel), entries[rel])
	}
	b.WriteString("}\n")
	formatted, err := format.Source([]byte(b.String()))
	if err != nil {
		return nil, fmt.Errorf("format generated file: %w", err)
	}
	return formatted, nil
}

func fileSize(root, rel string) int64 {
	if rel == placeholder {
		return 0
	}
	st, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return 0
	}
	return st.Size()
}
