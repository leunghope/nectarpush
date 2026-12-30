package main

import (
	"context"
	"database/sql"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// round2AppliedPendingRE matches the stable CLI status line produced by
// db.MigrationStatus.String(): "applied N, pending M".
var round2AppliedPendingRE = regexp.MustCompile(`applied (\d+), pending (\d+)`)

func round2SQLiteDBPath(ws *round2Workspace, name string) string {
	return filepath.Join(ws.Root, name)
}

// round2MigrationByName returns one embedded migration for the given engine.
func round2MigrationByName(t *testing.T, engine db.Engine, name string) db.Migration {
	t.Helper()
	migrations, err := db.LoadMigrationsFor(engine)
	if err != nil {
		t.Fatalf("load embedded migrations: %v", err)
	}
	for _, migration := range migrations {
		if migration.Name == name {
			return migration
		}
	}
	t.Fatalf("embedded migration %q not found", name)
	return db.Migration{}
}

// round2ExecSQL runs one statement against an existing SQLite database using
// the application's own opener.
func round2ExecSQL(t *testing.T, ctx context.Context, path, query string, args ...any) {
	t.Helper()
	handle, _, err := db.OpenDatabaseWithEngine(path)
	if err != nil {
		t.Fatalf("open sqlite %s: %v", filepath.Base(path), err)
	}
	defer func() {
		if err := handle.Close(); err != nil {
			t.Fatalf("close sqlite: %v", err)
		}
	}()
	if _, err := handle.ExecContext(ctx, query, args...); err != nil {
		t.Fatalf("exec sql: %v", err)
	}
}

func round2QueryInt(t *testing.T, ctx context.Context, path, query string, args ...any) int {
	t.Helper()
	handle, _, err := db.OpenDatabaseWithEngine(path)
	if err != nil {
		t.Fatalf("open sqlite %s: %v", filepath.Base(path), err)
	}
	defer func() {
		if err := handle.Close(); err != nil {
			t.Fatalf("close sqlite: %v", err)
		}
	}()
	var count int
	if err := handle.QueryRowContext(ctx, query, args...).Scan(&count); err != nil {
		t.Fatalf("query count: %v", err)
	}
	return count
}

func round2QueryString(t *testing.T, ctx context.Context, path, query string, args ...any) string {
	t.Helper()
	handle, _, err := db.OpenDatabaseWithEngine(path)
	if err != nil {
		t.Fatalf("open sqlite %s: %v", filepath.Base(path), err)
	}
	defer func() {
		if err := handle.Close(); err != nil {
			t.Fatalf("close sqlite: %v", err)
		}
	}()
	var value sql.NullString
	if err := handle.QueryRowContext(ctx, query, args...).Scan(&value); err != nil {
		t.Fatalf("query value: %v", err)
	}
	return value.String
}

// round2InsertMigrationRecord injects a controlled ledger row directly, which
// is how the negative tests create unknown-version, checksum-drift and
// interrupted states without relying on another package's test helpers.
func round2InsertMigrationRecord(t *testing.T, ctx context.Context, path, id, name, checksum, logs string, finished, rolledBack bool, appliedSteps int) {
	t.Helper()
	var finishedAt, rolledBackAt any
	if finished {
		finishedAt = "2026-12-29 12:00:00"
	}
	if rolledBack {
		rolledBackAt = "2026-12-29 12:00:00"
	}
	var logsValue any
	if logs != "" {
		logsValue = logs
	}
	round2ExecSQL(t, ctx, path,
		`INSERT INTO "_prisma_migrations"
		   ("id", "checksum", "finished_at", "migration_name", "logs", "rolled_back_at", "started_at", "applied_steps_count")
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		id, checksum, finishedAt, name, logsValue, rolledBackAt, "2026-12-29 12:00:00", appliedSteps)
}

func round2ParseStatus(t *testing.T, label, stdout string) (applied, pending int) {
	t.Helper()
	match := round2AppliedPendingRE.FindStringSubmatch(stdout)
	if len(match) != 3 {
		t.Fatalf("%s: stdout does not contain the stable status line: %q", label, stdout)
	}
	applied, err := strconv.Atoi(match[1])
	if err != nil {
		t.Fatalf("%s: parse applied: %v", label, err)
	}
	pending, err = strconv.Atoi(match[2])
	if err != nil {
		t.Fatalf("%s: parse pending: %v", label, err)
	}
	return applied, pending
}

func round2RequireExit(t *testing.T, label string, res round2CLIResult, want int) {
	t.Helper()
	if res.Code != want {
		t.Fatalf("%s: exit=%d want=%d\nstdout:\n%s\nstderr:\n%s", label, res.Code, want, res.Stdout, res.Stderr)
	}
}

func round2RequireNoUnsafeOutput(t *testing.T, label string, res round2CLIResult, forbidden ...string) {
	t.Helper()
	combined := res.Stdout + res.Stderr
	for _, marker := range forbidden {
		if marker != "" && strings.Contains(combined, marker) {
			t.Fatalf("%s: output leaked marker %q:\nstdout:\n%s\nstderr:\n%s", label, marker, res.Stdout, res.Stderr)
		}
	}
}

// round2RequireSafeCategory asserts the CLI refused with exit 1 and the
// documented safe category (never raw driver text, URL or path).
func round2RequireSafeCategory(t *testing.T, label string, res round2CLIResult, category string) {
	t.Helper()
	if res.Code != 1 {
		t.Fatalf("%s: exit=%d want=1\nstdout:\n%s\nstderr:\n%s", label, res.Code, res.Stdout, res.Stderr)
	}
	combined := res.Stdout + res.Stderr
	if !strings.Contains(combined, category) {
		t.Fatalf("%s: expected safe category %q, got:\n%s", label, category, combined)
	}
	if strings.Contains(combined, "://") {
		t.Fatalf("%s: safe category output contains a URL:\n%s", label, combined)
	}
}

func TestRound2MigrateCheckApplyLifecycle(t *testing.T) {
	ws := round2NewWorkspace(t)
	ctx := context.Background()
	dbPath := round2SQLiteDBPath(ws, "migrate-lifecycle.db")

	// 1. Fresh database: --check creates the ledger and reports all migrations
	// pending without applying any.
	fresh := round2RunCLI(t, ws, nil, "migrate", "--check", "--db", dbPath)
	round2RequireExit(t, "fresh check", fresh, 0)
	applied, pending := round2ParseStatus(t, "fresh check", fresh.Stdout)
	if applied != 0 || pending != 3 {
		t.Fatalf("fresh check reported applied=%d pending=%d, want 0/3", applied, pending)
	}
	if got := round2QueryInt(t, ctx, dbPath, `SELECT COUNT(*) FROM "_prisma_migrations"`); got != 0 {
		t.Fatalf("fresh --check must not apply migrations, ledger rows=%d", got)
	}
	round2RequireNoUnsafeOutput(t, "fresh check", fresh, ws.Root, "file:", "://")

	// 2. --apply applies all three migrations and reports the final status.
	appliedRes := round2RunCLI(t, ws, nil, "migrate", "--apply", "--db", dbPath)
	round2RequireExit(t, "apply", appliedRes, 0)
	applied, pending = round2ParseStatus(t, "apply", appliedRes.Stdout)
	if applied != 3 || pending != 0 {
		t.Fatalf("apply reported applied=%d pending=%d, want 3/0", applied, pending)
	}
	if got := round2QueryInt(t, ctx, dbPath, `SELECT COUNT(*) FROM "_prisma_migrations" WHERE "finished_at" IS NOT NULL`); got != 3 {
		t.Fatalf("ledger finished rows=%d, want 3", got)
	}
	if got := round2QueryInt(t, ctx, dbPath, `SELECT COUNT(*) FROM "_prisma_migrations" WHERE "finished_at" IS NULL`); got != 0 {
		t.Fatalf("ledger unfinished rows=%d, want 0", got)
	}
	baseline := round2DumpSQLitePath(t, ctx, dbPath)

	// 3. --check now reports everything applied and exits 0.
	checkAfter := round2RunCLI(t, ws, nil, "migrate", "--check", "--db", dbPath)
	round2RequireExit(t, "check after apply", checkAfter, 0)
	applied, pending = round2ParseStatus(t, "check after apply", checkAfter.Stdout)
	if applied != 3 || pending != 0 {
		t.Fatalf("check after apply reported applied=%d pending=%d, want 3/0", applied, pending)
	}

	// 4. Re-applying is idempotent: no new ledger rows and no schema drift.
	reapply := round2RunCLI(t, ws, nil, "migrate", "--apply", "--db", dbPath)
	round2RequireExit(t, "re-apply", reapply, 0)
	applied, pending = round2ParseStatus(t, "re-apply", reapply.Stdout)
	if applied != 3 || pending != 0 {
		t.Fatalf("re-apply reported applied=%d pending=%d, want 3/0", applied, pending)
	}
	if got := round2QueryInt(t, ctx, dbPath, `SELECT COUNT(*) FROM "_prisma_migrations"`); got != 3 {
		t.Fatalf("ledger rows after re-apply=%d, want 3", got)
	}
	round2AssertDumpsEqual(t, "re-apply leaves schema unchanged", baseline, round2DumpSQLitePath(t, ctx, dbPath))

	// 5. DATABASE_URL supplies the database when --db is omitted.
	viaEnv := round2RunCLI(t, ws, map[string]string{"DATABASE_URL": dbPath}, "migrate", "--check")
	round2RequireExit(t, "check via DATABASE_URL", viaEnv, 0)
	applied, pending = round2ParseStatus(t, "check via DATABASE_URL", viaEnv.Stdout)
	if applied != 3 || pending != 0 {
		t.Fatalf("check via DATABASE_URL reported applied=%d pending=%d, want 3/0", applied, pending)
	}
	round2RequireNoUnsafeOutput(t, "check via DATABASE_URL", viaEnv, ws.Root, "file:", "://")

	// 6. A file: URL naming the same database sees the same ledger.
	fileURL := "file:" + dbPath
	viaFile := round2RunCLI(t, ws, nil, "migrate", "--check", "--db", fileURL)
	round2RequireExit(t, "check via file URL", viaFile, 0)
	applied, pending = round2ParseStatus(t, "check via file URL", viaFile.Stdout)
	if applied != 3 || pending != 0 {
		t.Fatalf("check via file URL reported applied=%d pending=%d, want 3/0", applied, pending)
	}
	round2RequireNoUnsafeOutput(t, "check via file URL", viaFile, ws.Root, "file:", "://")

	// 7. Exactly one mode is required; bad invocations exit 2 and never mutate.
	before := round2DumpSQLitePath(t, ctx, dbPath)
	badInvocations := []struct {
		name string
		args []string
	}{
		{"no mode", []string{"migrate", "--db", dbPath}},
		{"check and apply", []string{"migrate", "--check", "--apply", "--db", dbPath}},
		{"check and recover", []string{"migrate", "--check", "--recover", "20261108152739_init", "--db", dbPath}},
		{"apply and recover", []string{"migrate", "--apply", "--recover", "20261108152739_init", "--db", dbPath}},
		{"recover empty name", []string{"migrate", "--recover", "", "--db", dbPath}},
		{"recover whitespace name", []string{"migrate", "--recover", "   ", "--db", dbPath}},
		{"recover missing value", []string{"migrate", "--recover", "--db", dbPath}},
		{"positional argument", []string{"migrate", "--check", "--db", dbPath, "extra"}},
		{"unknown flag", []string{"migrate", "--check", "--db", dbPath, "--bogus"}},
	}
	for _, tc := range badInvocations {
		res := round2RunCLI(t, ws, nil, tc.args...)
		round2RequireExit(t, tc.name, res, 2)
		if strings.TrimSpace(res.Stderr) == "" {
			t.Fatalf("%s: expected a usage/config error on stderr, stdout=%q", tc.name, res.Stdout)
		}
		round2RequireNoUnsafeOutput(t, tc.name, res, ws.Root, "file:", "://")
	}
	round2AssertDumpsEqual(t, "invalid invocations leave schema unchanged", before, round2DumpSQLitePath(t, ctx, dbPath))
	if got := round2QueryInt(t, ctx, dbPath, `SELECT COUNT(*) FROM "_prisma_migrations"`); got != 3 {
		t.Fatalf("invalid invocations changed ledger rows=%d, want 3", got)
	}

	// 8. Missing database configuration exits 2.
	unconfigured := round2RunCLI(t, ws, map[string]string{"DATABASE_URL": ""}, "migrate", "--check")
	round2RequireExit(t, "missing database configuration", unconfigured, 2)
	if strings.TrimSpace(unconfigured.Stderr) == "" {
		t.Fatal("missing database configuration: expected an error message")
	}
}

func TestRound2MigrateRefusesUnknownVersion(t *testing.T) {
	ws := round2NewWorkspace(t)
	ctx := context.Background()
	dbPath := round2SQLiteDBPath(ws, "migrate-unknown.db")

	applied := round2RunCLI(t, ws, nil, "migrate", "--apply", "--db", dbPath)
	round2RequireExit(t, "apply baseline", applied, 0)
	baseline := round2DumpSQLitePath(t, ctx, dbPath)

	unknownName := "20991231235959_round2_unknown_future"
	round2InsertMigrationRecord(t, ctx, dbPath, "round2-unknown-1", unknownName, strings.Repeat("a", 64), "", true, false, 1)

	check := round2RunCLI(t, ws, nil, "migrate", "--check", "--db", dbPath)
	round2RequireExit(t, "check with unknown version", check, 1)
	round2RequireSafeCategory(t, "check with unknown version", check, "migration history rejected")
	round2RequireNoUnsafeOutput(t, "check with unknown version", check, ws.Root, "file:", "://")

	apply := round2RunCLI(t, ws, nil, "migrate", "--apply", "--db", dbPath)
	round2RequireExit(t, "apply with unknown version", apply, 1)
	round2RequireSafeCategory(t, "apply with unknown version", apply, "migration history rejected")
	round2RequireNoUnsafeOutput(t, "apply with unknown version", apply, ws.Root, "file:", "://")

	// No application rows or ledger entries may be added by the rejected apply.
	round2AssertDumpsEqual(t, "unknown version apply leaves application tables unchanged", baseline, round2DumpSQLitePath(t, ctx, dbPath))
	if got := round2QueryInt(t, ctx, dbPath, `SELECT COUNT(*) FROM "_prisma_migrations"`); got != 4 {
		t.Fatalf("ledger rows after rejected apply=%d, want 4", got)
	}
	if got := round2QueryInt(t, ctx, dbPath, `SELECT COUNT(*) FROM "_prisma_migrations" WHERE "finished_at" IS NULL`); got != 0 {
		t.Fatalf("ledger unfinished rows after rejected apply=%d, want 0", got)
	}

	recoverUnknown := round2RunCLI(t, ws, nil, "migrate", "--recover", unknownName, "--db", dbPath)
	round2RequireExit(t, "recover unknown migration name", recoverUnknown, 1)
	round2RequireSafeCategory(t, "recover unknown migration name", recoverUnknown, "migration recovery rejected")
	round2RequireNoUnsafeOutput(t, "recover unknown migration name", recoverUnknown, ws.Root, "file:", "://")
	if got := round2QueryInt(t, ctx, dbPath, `SELECT COUNT(*) FROM "_prisma_migrations" WHERE "rolled_back_at" IS NOT NULL`); got != 0 {
		t.Fatalf("recover unknown migration name must not mark rows rolled back, got %d", got)
	}
}

func TestRound2MigrateRefusesChecksumDrift(t *testing.T) {
	ws := round2NewWorkspace(t)
	ctx := context.Background()
	dbPath := round2SQLiteDBPath(ws, "migrate-drift.db")

	applied := round2RunCLI(t, ws, nil, "migrate", "--apply", "--db", dbPath)
	round2RequireExit(t, "apply baseline", applied, 0)
	baseline := round2DumpSQLitePath(t, ctx, dbPath)

	// Simulate an embedded migration changing after it was applied: every row
	// keeps its name but one checksum no longer matches the embedded file.
	round2ExecSQL(t, ctx, dbPath,
		`UPDATE "_prisma_migrations" SET "checksum" = ? WHERE "migration_name" = ?`,
		strings.Repeat("0", 64), "20261108152739_init")

	check := round2RunCLI(t, ws, nil, "migrate", "--check", "--db", dbPath)
	round2RequireExit(t, "check with checksum drift", check, 1)
	round2RequireSafeCategory(t, "check with checksum drift", check, "migration history rejected")
	round2RequireNoUnsafeOutput(t, "check with checksum drift", check, ws.Root, "file:", "://")

	apply := round2RunCLI(t, ws, nil, "migrate", "--apply", "--db", dbPath)
	round2RequireExit(t, "apply with checksum drift", apply, 1)
	round2RequireSafeCategory(t, "apply with checksum drift", apply, "migration history rejected")
	round2RequireNoUnsafeOutput(t, "apply with checksum drift", apply, ws.Root, "file:", "://")

	// Drift is a hard refusal: no repair, no new ledger rows, no data change.
	round2AssertDumpsEqual(t, "checksum drift apply leaves application tables unchanged", baseline, round2DumpSQLitePath(t, ctx, dbPath))
	if got := round2QueryInt(t, ctx, dbPath, `SELECT COUNT(*) FROM "_prisma_migrations"`); got != 3 {
		t.Fatalf("ledger rows after drift refusal=%d, want 3", got)
	}
	gotChecksum := round2QueryString(t, ctx, dbPath,
		`SELECT "checksum" FROM "_prisma_migrations" WHERE "migration_name" = ?`, "20261108152739_init")
	if gotChecksum != strings.Repeat("0", 64) {
		t.Fatalf("drift refusal rewrote the recorded checksum: %q", gotChecksum)
	}

	// --recover is not a repair path for an already-applied, drifted migration.
	recoverRes := round2RunCLI(t, ws, nil, "migrate", "--recover", "20261108152739_init", "--db", dbPath)
	round2RequireExit(t, "recover applied drifted migration", recoverRes, 1)
	round2RequireSafeCategory(t, "recover applied drifted migration", recoverRes, "migration recovery rejected")
	round2RequireNoUnsafeOutput(t, "recover applied drifted migration", recoverRes, ws.Root, "file:", "://")
	if got := round2QueryInt(t, ctx, dbPath, `SELECT COUNT(*) FROM "_prisma_migrations" WHERE "rolled_back_at" IS NOT NULL`); got != 0 {
		t.Fatalf("recover applied drifted migration marked %d rows rolled back, want 0", got)
	}
}

func TestRound2MigrateInterruptedAndRecover(t *testing.T) {
	ws := round2NewWorkspace(t)
	ctx := context.Background()
	dbPath := round2SQLiteDBPath(ws, "migrate-interrupted.db")

	// Create the ledger without applying anything, then seed one interrupted
	// first-migration record (transaction rolled back; no tables exist).
	initialCheck := round2RunCLI(t, ws, nil, "migrate", "--check", "--db", dbPath)
	round2RequireExit(t, "initial check", initialCheck, 0)
	first := round2MigrationByName(t, db.EngineSQLite, "20261108152739_init")
	second := round2MigrationByName(t, db.EngineSQLite, "20261113035000_oauth_bindings")

	inProgressLog := `{"state":"in_progress","engine":"sqlite","applied_steps":0,"total_steps":1}`
	round2InsertMigrationRecord(t, ctx, dbPath, "round2-interrupted-1", first.Name, first.Checksum, inProgressLog, false, false, 0)

	// --check and --apply must both report the interrupted record and refuse.
	for _, mode := range []string{"--check", "--apply"} {
		res := round2RunCLI(t, ws, nil, "migrate", mode, "--db", dbPath)
		round2RequireExit(t, "interrupted "+mode, res, 1)
		round2RequireSafeCategory(t, "interrupted "+mode, res, "migration history rejected")
		round2RequireNoUnsafeOutput(t, "interrupted "+mode, res, ws.Root, "file:", "://")
	}
	if got := round2QueryInt(t, ctx, dbPath, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'User'`); got != 0 {
		t.Fatalf("rejected apply created User table (count=%d)", got)
	}
	if got := round2QueryInt(t, ctx, dbPath, `SELECT COUNT(*) FROM "_prisma_migrations"`); got != 1 {
		t.Fatalf("rejected apply added ledger rows: count=%d, want 1", got)
	}

	// Recovering a different migration that has no unfinished row is rejected.
	wrongName := round2RunCLI(t, ws, nil, "migrate", "--recover", second.Name, "--db", dbPath)
	round2RequireExit(t, "recover wrong migration name", wrongName, 1)
	round2RequireSafeCategory(t, "recover wrong migration name", wrongName, "migration recovery rejected")
	round2RequireNoUnsafeOutput(t, "recover wrong migration name", wrongName, ws.Root, "file:", "://")

	// Recovery of the genuinely interrupted migration succeeds and records an
	// auditable rolled-back state while leaving finished_at NULL.
	recovered := round2RunCLI(t, ws, nil, "migrate", "--recover", first.Name, "--db", dbPath)
	round2RequireExit(t, "recover interrupted migration", recovered, 0)
	if !strings.Contains(recovered.Stdout, "interrupted migration marked recoverable") {
		t.Fatalf("recover success: unexpected stdout:\n%s", recovered.Stdout)
	}
	round2RequireNoUnsafeOutput(t, "recover interrupted migration", recovered, ws.Root, "file:", "://")
	if got := round2QueryInt(t, ctx, dbPath,
		`SELECT COUNT(*) FROM "_prisma_migrations" WHERE "migration_name" = ? AND "finished_at" IS NULL AND "rolled_back_at" IS NOT NULL`,
		first.Name); got != 1 {
		t.Fatalf("recovered ledger row not in rolled-back state: count=%d", got)
	}
	logs := round2QueryString(t, ctx, dbPath,
		`SELECT "logs" FROM "_prisma_migrations" WHERE "migration_name" = ?`, first.Name)
	if !strings.Contains(logs, "recovered_rolled_back") || !strings.Contains(logs, "manual recovery verified") {
		t.Fatalf("recover audit log missing structured recovery entry: %q", logs)
	}
	if !strings.Contains(logs, "in_progress") {
		t.Fatalf("recover audit log discarded the original in-progress log: %q", logs)
	}

	// Repeated recovery is refused and does not mutate the ledger.
	before := round2QueryString(t, ctx, dbPath,
		`SELECT "logs" FROM "_prisma_migrations" WHERE "migration_name" = ?`, first.Name)
	secondRecover := round2RunCLI(t, ws, nil, "migrate", "--recover", first.Name, "--db", dbPath)
	round2RequireExit(t, "repeated recover", secondRecover, 1)
	round2RequireSafeCategory(t, "repeated recover", secondRecover, "migration recovery rejected")
	round2RequireNoUnsafeOutput(t, "repeated recover", secondRecover, ws.Root, "file:", "://")
	if after := round2QueryString(t, ctx, dbPath,
		`SELECT "logs" FROM "_prisma_migrations" WHERE "migration_name" = ?`, first.Name); after != before {
		t.Fatalf("repeated recover mutated logs:\nbefore=%q\nafter=%q", before, after)
	}

	// The recovered migration can now be applied; all three end up applied.
	reapply := round2RunCLI(t, ws, nil, "migrate", "--apply", "--db", dbPath)
	round2RequireExit(t, "apply after recover", reapply, 0)
	applied, pending := round2ParseStatus(t, "apply after recover", reapply.Stdout)
	if applied != 3 || pending != 0 {
		t.Fatalf("apply after recover reported applied=%d pending=%d, want 3/0", applied, pending)
	}
	if got := round2QueryInt(t, ctx, dbPath, `SELECT COUNT(*) FROM "_prisma_migrations" WHERE "finished_at" IS NOT NULL`); got != 3 {
		t.Fatalf("ledger finished rows after recovery+apply=%d, want 3", got)
	}
	if got := round2QueryInt(t, ctx, dbPath, `SELECT COUNT(DISTINCT "migration_name") FROM "_prisma_migrations" WHERE "finished_at" IS NOT NULL`); got != 3 {
		t.Fatalf("distinct finished migration names after recovery+apply=%d, want 3", got)
	}
	if got := round2QueryInt(t, ctx, dbPath, `SELECT COUNT(*) FROM "_prisma_migrations" WHERE "finished_at" IS NULL AND "rolled_back_at" IS NULL`); got != 0 {
		t.Fatalf("unfinished ledger rows after recovery+apply=%d, want 0", got)
	}
	if got := round2QueryInt(t, ctx, dbPath, `SELECT COUNT(*) FROM "_prisma_migrations" WHERE "rolled_back_at" IS NOT NULL`); got != 1 {
		t.Fatalf("rolled-back audit rows after recovery+apply=%d, want 1", got)
	}
	if got := round2QueryInt(t, ctx, dbPath, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'User'`); got != 1 {
		t.Fatalf("apply after recover did not create User table (count=%d)", got)
	}

	// Nothing remains to recover once the migration is applied.
	afterApply := round2RunCLI(t, ws, nil, "migrate", "--recover", first.Name, "--db", dbPath)
	round2RequireExit(t, "recover after apply", afterApply, 1)
	round2RequireSafeCategory(t, "recover after apply", afterApply, "migration recovery rejected")
	round2RequireNoUnsafeOutput(t, "recover after apply", afterApply, ws.Root, "file:", "://")
}

func TestRound2MigrateRecoverRefusesUnverifiableInterruptedState(t *testing.T) {
	ws := round2NewWorkspace(t)
	ctx := context.Background()
	dbPath := round2SQLiteDBPath(ws, "migrate-bad-interrupted.db")

	initialCheck := round2RunCLI(t, ws, nil, "migrate", "--check", "--db", dbPath)
	round2RequireExit(t, "initial check", initialCheck, 0)
	first := round2MigrationByName(t, db.EngineSQLite, "20261108152739_init")

	// applied_steps_count=1 contradicts an unfinished SQLite transaction: the
	// recovery preflight must refuse rather than silently marking it rolled back.
	round2InsertMigrationRecord(t, ctx, dbPath, "round2-bad-interrupted-1", first.Name, first.Checksum, "", false, false, 1)

	res := round2RunCLI(t, ws, nil, "migrate", "--recover", first.Name, "--db", dbPath)
	round2RequireExit(t, "recover unverifiable interrupted state", res, 1)
	round2RequireSafeCategory(t, "recover unverifiable interrupted state", res, "migration recovery rejected")
	round2RequireNoUnsafeOutput(t, "recover unverifiable interrupted state", res, ws.Root, "file:", "://")
	if got := round2QueryInt(t, ctx, dbPath,
		`SELECT COUNT(*) FROM "_prisma_migrations" WHERE "rolled_back_at" IS NOT NULL`); got != 0 {
		t.Fatalf("refused recovery marked %d rows rolled back, want 0", got)
	}
	if got := round2QueryInt(t, ctx, dbPath, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'User'`); got != 0 {
		t.Fatalf("refused recovery created application tables (count=%d)", got)
	}
}

// TestRound2MigrateUnsafeDatabaseURLsDoNotCreateState ensures configuration
// refusals never create a SQLite file or otherwise mutate the filesystem.
func TestRound2MigrateUnsafeDatabaseURLsDoNotCreateState(t *testing.T) {
	ws := round2NewWorkspace(t)
	marker := round2RandomMarker("MIGRATEURL")
	before := round2ListDir(t, ws.Root)

	cases := []struct {
		name string
		env  map[string]string
		args []string
	}{
		{"empty DATABASE_URL", map[string]string{"DATABASE_URL": ""}, []string{"migrate", "--check"}},
		{"whitespace DATABASE_URL", map[string]string{"DATABASE_URL": "   "}, []string{"migrate", "--apply"}},
		{"postgres empty host", map[string]string{"DATABASE_URL": "postgres://user:" + marker + "@/"}, []string{"migrate", "--check"}},
		{"postgres keyword style", map[string]string{"DATABASE_URL": "host=127.0.0.1 user=postgres password=" + marker}, []string{"migrate", "--apply"}},
		{"mysql empty host", map[string]string{"DATABASE_URL": "mysql://user:" + marker + "@/"}, []string{"migrate", "--check"}},
		{"unsupported scheme", map[string]string{"DATABASE_URL": "mongodb://user:" + marker + "@localhost/db"}, []string{"migrate", "--apply"}},
		{"sqlite missing path via file URL", map[string]string{"DATABASE_URL": "file:"}, []string{"migrate", "--check"}},
	}
	for _, tc := range cases {
		res := round2RunCLI(t, ws, tc.env, tc.args...)
		round2RequireExit(t, tc.name, res, 2)
		combined := res.Stdout + res.Stderr
		if strings.TrimSpace(combined) == "" {
			t.Fatalf("%s: expected a safe error message", tc.name)
		}
		if strings.Contains(combined, marker) || strings.Contains(combined, "://") {
			t.Fatalf("%s: error leaked URL or credential material:\n%s", tc.name, combined)
		}
	}
	if after := round2ListDir(t, ws.Root); strings.Join(after, "\n") != strings.Join(before, "\n") {
		t.Fatalf("unsafe configuration created files in the working directory:\nbefore=%v\nafter=%v", before, after)
	}
}
