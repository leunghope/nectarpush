package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// round2BinaryPath is a binary built from the current cmd/np sources by
// TestMain. Every CLI assertion in the round-2 suite runs this process so the
// evidence is produced by the same code under test, never by an old artifact.
var round2BinaryPath string

func TestMain(m *testing.M) {
	os.Exit(round2RunTestMain(m))
}

func round2RunTestMain(m *testing.M) int {
	if round2BinaryPath == "" {
		dir, err := os.MkdirTemp("", "np2-cli-testbin-*")
		if err != nil {
			fmt.Fprintf(os.Stderr, "round2: create binary dir: %v\n", err)
			return 1
		}
		bin := filepath.Join(dir, "np")
		cmd := exec.Command("go", "build", "-o", bin, ".")
		cmd.Env = round2EnvWithout(os.Environ(), "GOROOT")
		out, err := cmd.CombinedOutput()
		if err != nil {
			fmt.Fprintf(os.Stderr, "round2: build current np binary: %v\n%s\n", err, out)
			_ = os.RemoveAll(dir)
			return 1
		}
		round2BinaryPath = bin
		defer func() { _ = os.RemoveAll(dir) }()
	}
	return m.Run()
}

func round2EnvWithout(environ []string, keys ...string) []string {
	drop := map[string]bool{}
	for _, k := range keys {
		drop[k] = true
	}
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		name := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			name = kv[:i]
		}
		if drop[name] {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// round2Workspace is an isolated HOME/TMPDIR/working directory for a CLI run.
type round2Workspace struct {
	Root string
	Home string
	Tmp  string
}

func round2NewWorkspace(t *testing.T) *round2Workspace {
	t.Helper()
	root := t.TempDir()
	ws := &round2Workspace{Root: root, Home: filepath.Join(root, "home"), Tmp: filepath.Join(root, "tmp")}
	for _, dir := range []string{ws.Home, ws.Tmp} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("create workspace dir: %v", err)
		}
	}
	return ws
}

type round2CLIResult struct {
	Label  string
	Args   []string
	Stdout string
	Stderr string
	Code   int
}

func (r round2CLIResult) String() string {
	return fmt.Sprintf("%s exit=%d", r.Label, r.Code)
}

// round2RunCLI runs the freshly built np binary as a real subprocess. The
// environment is isolated: inherited DATABASE_URL/NP_*/HOME/TMPDIR/GOROOT and
// secrets are removed, then the workspace's HOME/TMPDIR are installed and
// overrides (including explicit empty values) are applied.
// round2Environ builds the isolated environment used for every subprocess:
// inherited DATABASE_URL/NP_*/HOME/TMPDIR/GOROOT and app secrets are removed;
// workspace HOME/TMPDIR are installed, then overrides (including explicit
// empty values) are applied.
func round2Environ(ws *round2Workspace, env map[string]string) []string {
	base := map[string]string{}
	for _, kv := range os.Environ() {
		i := strings.IndexByte(kv, '=')
		if i < 0 {
			continue
		}
		base[kv[:i]] = kv[i+1:]
	}
	for _, k := range []string{"DATABASE_URL", "GOROOT", "HOME", "TMPDIR", "SESSION_SECRET", "ENCRYPTION_KEY"} {
		delete(base, k)
	}
	for k := range base {
		if strings.HasPrefix(k, "NP_") {
			delete(base, k)
		}
	}
	base["HOME"] = ws.Home
	base["TMPDIR"] = ws.Tmp
	base["TZ"] = "UTC"
	for k, v := range env {
		base[k] = v
	}
	keys := make([]string, 0, len(base))
	for k := range base {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	environ := make([]string, 0, len(keys))
	for _, k := range keys {
		environ = append(environ, k+"="+base[k])
	}
	return environ
}

func round2RunCLI(t *testing.T, ws *round2Workspace, env map[string]string, args ...string) round2CLIResult {
	t.Helper()
	if ws == nil {
		t.Fatal("round2RunCLI: nil workspace")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, round2BinaryPath, args...)
	cmd.Dir = ws.Root
	cmd.Env = round2Environ(ws, env)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("CLI timed out: %v", args)
	}
	res := round2CLIResult{Label: strings.Join(args, " "), Args: args, Stdout: stdout.String(), Stderr: stderr.String()}
	if err == nil {
		res.Code = 0
		return res
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		res.Code = exitErr.ExitCode()
		return res
	}
	t.Fatalf("CLI failed to start: %v", err)
	return res
}

func round2RandomMarker(prefix string) string {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return prefix + hex.EncodeToString(buf)
}

// round2SensitiveForms returns raw and common encoded representations of a
// synthetic secret. The raw marker and the whole connection URL are both
// passed as secrets by callers; nothing here ever includes a real credential.
func round2SensitiveForms(secret string) []string {
	if secret == "" {
		return nil
	}
	forms := []string{
		secret,
		url.QueryEscape(secret),
		url.PathEscape(secret),
		base64.StdEncoding.EncodeToString([]byte(secret)),
		base64.RawStdEncoding.EncodeToString([]byte(secret)),
		base64.URLEncoding.EncodeToString([]byte(secret)),
		base64.RawURLEncoding.EncodeToString([]byte(secret)),
		hex.EncodeToString([]byte(secret)),
		strconv.Quote(secret),
	}
	// Percent-encoded forms for characters that url.QueryEscape leaves alone
	// or that appear inside userinfo.
	if esc := url.UserPassword("", secret).String(); strings.HasPrefix(esc, ":") {
		forms = append(forms, strings.TrimPrefix(esc, ":"))
	}
	seen := map[string]bool{}
	out := forms[:0]
	for _, f := range forms {
		if len(f) < 8 || seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	return out
}

func round2SensitiveHitCount(fields map[string]string, secrets ...string) int {
	hits := 0
	for _, text := range fields {
		if text == "" {
			continue
		}
		for _, secret := range secrets {
			for _, form := range round2SensitiveForms(secret) {
				if strings.Contains(text, form) {
					hits++
				}
			}
		}
	}
	return hits
}

// round2AssertNoSecrets fails without echoing any captured marker text or
// secret value, so test logs/CI never contain the synthetic sensitive data.
func round2AssertNoSecrets(t *testing.T, label string, text string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		for _, form := range round2SensitiveForms(secret) {
			if strings.Contains(text, form) {
				t.Errorf("%s: sensitive marker leak detected (form class masked)", label)
				return
			}
		}
	}
}

// round2ScanFilesForSecrets walks dir and scans every regular file for the
// raw/encoded forms. It returns the list of relative paths that matched,
// never the matching bytes.
func round2ScanFilesForSecrets(t *testing.T, dir string, secrets ...string) []string {
	t.Helper()
	var leaked []string
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() > 64<<20 {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, secret := range secrets {
			for _, form := range round2SensitiveForms(secret) {
				if bytes.Contains(data, []byte(form)) {
					rel, _ := filepath.Rel(dir, path)
					leaked = append(leaked, rel)
					return nil
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scan files for sensitive markers: %v", err)
	}
	sort.Strings(leaked)
	return leaked
}

// ---------------------------------------------------------------------------
// Independent table manifest used to compare full eight-table contents.
// This deliberately duplicates the contract in the test (not via dbbackup's
// internal tables) so a regression in the production contract cannot make the
// comparison trivially pass.
// ---------------------------------------------------------------------------

type round2Column struct {
	Name string
	Kind string // int, text, bool, ts
}

type round2Table struct {
	Name    string
	Columns []round2Column
	PK      []string
}

var round2TableManifest = []round2Table{
	// Post-20261113035000_oauth_bindings shape: OAuth identities live in
	// OAuthBinding; User no longer has oauthProvider/oauthId.
	{Name: "User", PK: []string{"id"}, Columns: []round2Column{
		{"id", "int"}, {"username", "text"}, {"displayName", "text"}, {"passwordHash", "text"},
		{"role", "text"}, {"status", "text"}, {"email", "text"}, {"defaultChannel", "text"},
		{"accessToken", "text"}, {"mustChangePassword", "bool"}, {"allowSendEmailToOthers", "bool"},
		{"allowSaveMessage", "bool"},
		{"sessionsRevokedAt", "ts"}, {"deletedAt", "ts"}, {"createdAt", "ts"},
	}},
	{Name: "Channel", PK: []string{"id"}, Columns: []round2Column{
		{"id", "int"}, {"ownerId", "int"}, {"name", "text"}, {"type", "text"}, {"description", "text"},
		{"enabled", "bool"}, {"config", "text"}, {"accessToken", "text"}, {"createdAt", "ts"},
	}},
	{Name: "Message", PK: []string{"id"}, Columns: []round2Column{
		{"id", "int"}, {"ownerId", "int"}, {"uuid", "text"}, {"title", "text"}, {"description", "text"},
		{"content", "text"}, {"url", "text"}, {"channelName", "text"}, {"channelType", "text"},
		{"to", "text"}, {"renderMode", "text"}, {"status", "text"}, {"channelId", "int"}, {"createdAt", "ts"},
	}},
	{Name: "MessageDelivery", PK: []string{"id"}, Columns: []round2Column{
		{"id", "int"}, {"messageId", "int"}, {"channelId", "int"}, {"channelName", "text"},
		{"status", "text"}, {"latencyMs", "int"}, {"error", "text"}, {"createdAt", "ts"},
	}},
	{Name: "Webhook", PK: []string{"id"}, Columns: []round2Column{
		{"id", "int"}, {"ownerId", "int"}, {"name", "text"}, {"link", "text"}, {"targetChannel", "text"},
		{"enabled", "bool"}, {"extractRule", "text"}, {"constructRule", "text"}, {"createdAt", "ts"},
	}},
	{Name: "Option", PK: []string{"key"}, Columns: []round2Column{
		{"key", "text"}, {"value", "text"},
	}},
	{Name: "EmailCode", PK: []string{"id"}, Columns: []round2Column{
		{"id", "int"}, {"email", "text"}, {"code", "text"}, {"purpose", "text"}, {"token", "text"},
		{"used", "bool"}, {"expiresAt", "ts"}, {"createdAt", "ts"},
	}},
	{Name: "OAuthBinding", PK: []string{"id"}, Columns: []round2Column{
		{"id", "int"}, {"userId", "int"}, {"provider", "text"}, {"oauthId", "text"}, {"createdAt", "ts"},
	}},
}

type round2DBDump struct {
	Rows        map[string][][]any
	Counts      map[string]int64
	TableDigest map[string]string
	TotalRows   int64
	TotalDigest string
}

func round2QuoteIdent(engine db.Engine, name string) string {
	if engine == db.EngineMySQL {
		return "`" + strings.ReplaceAll(name, "`", "``") + "`"
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func round2ToInt64(raw any) (int64, error) {
	switch v := raw.(type) {
	case int64:
		return v, nil
	case int:
		return int64(v), nil
	case int32:
		return int64(v), nil
	case uint64:
		return int64(v), nil
	case json.Number:
		return v.Int64()
	case []byte:
		n, err := strconv.ParseInt(string(v), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("parse integer bytes: %w", err)
		}
		return n, nil
	case string:
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("parse integer string: %w", err)
		}
		return n, nil
	case float64:
		if v != float64(int64(v)) {
			return 0, errors.New("non-integral float")
		}
		return int64(v), nil
	default:
		return 0, fmt.Errorf("unexpected integer type %T", raw)
	}
}

func round2ToBool(raw any) (bool, error) {
	switch v := raw.(type) {
	case bool:
		return v, nil
	case int64:
		return v != 0, nil
	case []byte:
		return round2ParseBoolText(string(v))
	case string:
		return round2ParseBoolText(v)
	default:
		return false, fmt.Errorf("unexpected boolean type %T", raw)
	}
}

func round2ParseBoolText(s string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "t", "true":
		return true, nil
	case "0", "f", "false":
		return false, nil
	default:
		return false, fmt.Errorf("unexpected boolean text %q", s)
	}
}

func round2ToString(raw any) (string, error) {
	switch v := raw.(type) {
	case string:
		return v, nil
	case []byte:
		return string(v), nil
	default:
		return "", fmt.Errorf("unexpected text type %T", raw)
	}
}

func round2CanonicalValue(col round2Column, raw any) (any, error) {
	if raw == nil {
		return nil, nil
	}
	switch col.Kind {
	case "int":
		n, err := round2ToInt64(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", col.Name, err)
		}
		return n, nil
	case "ts":
		// All DateTime columns are epoch milliseconds in this schema.
		n, err := round2ToInt64(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", col.Name, err)
		}
		return n, nil
	case "bool":
		b, err := round2ToBool(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", col.Name, err)
		}
		return b, nil
	case "text":
		s, err := round2ToString(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", col.Name, err)
		}
		return s, nil
	default:
		return nil, fmt.Errorf("unknown column kind %q", col.Kind)
	}
}

func round2CanonicalRowJSON(row []any) string {
	b, _ := json.Marshal(row)
	return string(b)
}

// round2Dump reads all eight tables through the supplied handle, normalizing
// values by column kind and ordering by the declared primary key.
func round2Dump(ctx context.Context, handle *sql.DB, engine db.Engine) (*round2DBDump, error) {
	dump := &round2DBDump{Rows: map[string][][]any{}, Counts: map[string]int64{}, TableDigest: map[string]string{}}
	totalHash := sha256.New()
	for _, table := range round2TableManifest {
		cols := make([]string, 0, len(table.Columns))
		for _, c := range table.Columns {
			cols = append(cols, round2QuoteIdent(engine, c.Name))
		}
		pks := make([]string, 0, len(table.PK))
		for _, pk := range table.PK {
			pks = append(pks, round2QuoteIdent(engine, pk))
		}
		query := "SELECT " + strings.Join(cols, ", ") + " FROM " + round2QuoteIdent(engine, table.Name) +
			" ORDER BY " + strings.Join(pks, ", ")
		rows, err := handle.QueryContext(ctx, query)
		if err != nil {
			return nil, fmt.Errorf("dump %s: %w", table.Name, err)
		}
		tableHash := sha256.New()
		var tableRows [][]any
		for rows.Next() {
			raw := make([]any, len(table.Columns))
			ptrs := make([]any, len(table.Columns))
			for i := range raw {
				ptrs[i] = &raw[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan %s: %w", table.Name, err)
			}
			canonical := make([]any, len(table.Columns))
			for i, col := range table.Columns {
				val, err := round2CanonicalValue(col, raw[i])
				if err != nil {
					_ = rows.Close()
					return nil, fmt.Errorf("normalize %s: %w", table.Name, err)
				}
				canonical[i] = val
			}
			tableRows = append(tableRows, canonical)
			line := round2CanonicalRowJSON(canonical)
			_, _ = tableHash.Write([]byte(line))
			_, _ = tableHash.Write([]byte("\n"))
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate %s: %w", table.Name, err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("close rows %s: %w", table.Name, err)
		}
		if tableRows == nil {
			tableRows = [][]any{}
		}
		dump.Rows[table.Name] = tableRows
		dump.Counts[table.Name] = int64(len(tableRows))
		dump.TotalRows += int64(len(tableRows))
		sum := hex.EncodeToString(tableHash.Sum(nil))
		dump.TableDigest[table.Name] = sum
		_, _ = fmt.Fprintf(totalHash, "%s|%d|%s\n", table.Name, len(tableRows), sum)
	}
	dump.TotalDigest = hex.EncodeToString(totalHash.Sum(nil))
	return dump, nil
}

func round2DumpSQLitePath(t *testing.T, ctx context.Context, path string) *round2DBDump {
	t.Helper()
	handle, engine, err := db.OpenSourceReadOnly(path)
	if err != nil {
		t.Fatalf("open SQLite fixture read-only: %v", err)
	}
	defer func() {
		if err := handle.Close(); err != nil {
			t.Errorf("close dump handle: %v", err)
		}
	}()
	dump, err := round2Dump(ctx, handle, engine)
	if err != nil {
		t.Fatalf("dump SQLite fixture: %v", err)
	}
	return dump
}

// round2AssertDumpsEqual checks all eight tables row-by-row and value-by-value.
func round2AssertDumpsEqual(t *testing.T, label string, want, got *round2DBDump) {
	t.Helper()
	if want == nil || got == nil {
		t.Fatalf("%s: nil dump", label)
	}
	for _, table := range round2TableManifest {
		expected := want.Rows[table.Name]
		actual := got.Rows[table.Name]
		if len(expected) != len(actual) {
			t.Fatalf("%s: table %s row count mismatch: want %d, got %d", label, table.Name, len(expected), len(actual))
		}
		if want.TableDigest[table.Name] != got.TableDigest[table.Name] {
			for i := range expected {
				if !reflect.DeepEqual(expected[i], actual[i]) {
					// Print a bounded, non-sensitive diagnostic: first differing
					// row index and a short prefix of the differing values.
					t.Fatalf("%s: table %s row %d differs (row digests %s vs %s)",
						label, table.Name, i, shortRowDigest(expected[i]), shortRowDigest(actual[i]))
				}
			}
			t.Fatalf("%s: table %s digest mismatch without a row diff", label, table.Name)
		}
	}
	if want.TotalRows != got.TotalRows || want.TotalDigest != got.TotalDigest {
		t.Fatalf("%s: total mismatch: want rows=%d digest=%s, got rows=%d digest=%s",
			label, want.TotalRows, want.TotalDigest, got.TotalRows, got.TotalDigest)
	}
}

func shortRowDigest(row []any) string {
	b, _ := json.Marshal(row)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:16]
}

// round2FileDigest returns sha256 and size of a file.
func round2FileDigest(t *testing.T, path string) (string, int64) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read file for digest: %v", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), int64(len(data))
}

func round2Exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func round2Glob(t *testing.T, dir, pattern string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, pattern))
	if err != nil {
		t.Fatalf("glob %s: %v", pattern, err)
	}
	sort.Strings(matches)
	return matches
}

func round2ListDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names
}
