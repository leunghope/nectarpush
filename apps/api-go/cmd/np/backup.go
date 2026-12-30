package main

// `np backup`, `np restore`, `np migrate-data` are the portable operational
// entry points for SQLite, MySQL and PostgreSQL. Backups contain only the
// eight application tables; the target schema always comes from the embedded
// migrations, so no migration ledger is copied between engines.
//
// Safety properties enforced here (on top of internal/dbbackup validation):
//   - output/config errors never echo database URLs, credentials, or paths;
//   - unset/empty/whitespace database configuration never falls back to the
//     built-in default SQLite path;
//   - sources are opened read-only via db.OpenSourceReadOnly, so a missing
//     SQLite file cannot be created as a side effect;
//   - backups are fully re-parsed (gzip + footer checksum + close) after they
//     are written and before they are published at their final path;
//   - restore validates the whole backup before touching the target, runs a
//     TargetInventory preflight before ApplyMigrations, and only resets a
//     non-empty target after writing a verified v2 pre-restore snapshot;
//   - migrate-data exports to a 0600 spool file under a private temp directory,
//     validates it with Parse, refuses same-source targets before opening them,
//     and only then preflights/migrates/imports into the target;
//   - ImportError states map to the documented exit codes (not_committed -> 1,
//     committed_incomplete / commit_unknown -> 3).

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/dbbackup"
)

// appTableNames mirrors the portable backup contract's eight tables (used only
// for snapshot verification and source-schema probing; dbbackup owns the actual
// export/import list).
var appTableNames = []string{
	"User", "Channel", "Option", "Webhook", "EmailCode", "OAuthBinding", "Message", "MessageDelivery",
}

// Fixed, value-free errors for backup input handling. Parse errors from
// dbbackup can contain values/table names from the (untrusted) backup file, so
// they are deliberately not echoed by the CLI.
var (
	errBackupUnreadable       = errors.New("backup file is not readable")
	errBackupGzipInvalid      = errors.New("backup gzip stream is invalid")
	errBackupFormat           = errors.New("backup format, integrity, or checksum validation failed")
	errBackupClose            = errors.New("backup stream close failed")
	errLegacyManifestRead     = errors.New("legacy manifest file is not readable")
	errLegacyManifestInvalid  = errors.New("legacy manifest validation failed")
	errLegacyManifestMismatch = errors.New("legacy manifest does not match the legacy backup; refusing to import")
)

// Package-level seams used by tests to exercise failure paths that cannot be
// produced with ordinary files (read-back verification failure, import states
// returned after the target was reset). Production behavior is the defaults.
var (
	verifyBackupArchive = func(path string) error {
		_, err := parseBackupFile(path)
		return err
	}
	importBackupArchive = dbbackup.ImportBackup
	importBackupSpool   = dbbackup.Import
)

const dbPreflightTimeout = 10 * time.Second

// missingDatabaseMessage explains an unset/empty database configuration without
// echoing any supplied value.
func missingDatabaseMessage(command, source string) string {
	if source == "--db" {
		return fmt.Sprintf("%s: --db is empty or whitespace; refusing to use the default SQLite path", command)
	}
	return fmt.Sprintf("%s: DATABASE_URL is unset, empty, or whitespace; pass --db or set DATABASE_URL; refusing to use the default SQLite path", command)
}

// printableStage restricts an ImportError stage to a safe single-line token
// before printing it. Stages are contract labels such as
// `mysql_auto_increment:User`; anything unexpected is replaced rather than
// echoed.
func printableStage(stage string) string {
	if stage == "" {
		return "unspecified"
	}
	var b strings.Builder
	for _, r := range stage {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-', r == ':', r == '.':
			b.WriteRune(r)
		default:
			b.WriteRune('?')
		}
		if b.Len() >= 120 {
			return b.String() + "..."
		}
	}
	return b.String()
}

// importFailureExitCode maps internal/dbbackup ImportError states to CLI exit
// codes: a committed-but-incomplete import or an unknown commit outcome is an
// uncertain state (3), while a known non-committed failure is exit 1.
func importFailureExitCode(err error) int {
	var importErr *dbbackup.ImportError
	if errors.As(err, &importErr) {
		switch importErr.State {
		case dbbackup.ImportCommittedIncomplete, dbbackup.ImportCommitUnknown:
			return exitUncertain
		}
	}
	return exitFailure
}

// loadLegacyManifest reads and strictly validates the operator-supplied
// external manifest for a legacy (v1) restore. Paths, file contents, and
// parser diagnostics are never echoed: they are untrusted input that may
// contain secrets. Any read/format failure is a configuration/safety refusal
// (exit 2) and happens before the target is opened or inspected.
func loadLegacyManifest(path string) (*dbbackup.LegacyManifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errLegacyManifestRead
	}
	manifest, err := dbbackup.ParseLegacyManifest(bytes.NewReader(data))
	if err != nil || manifest == nil {
		return nil, errLegacyManifestInvalid
	}
	return manifest, nil
}

// legacyManifestMatchesBackup checks that the external manifest describes the
// complete v1 backup that was just parsed. v1 has no footer or checksum of its
// own, so the manifest is the only integrity evidence: it must attest the
// exact uncompressed JSONL bytes (via the digest computed by dbbackup.Parse)
// and the row count of all eight tables. Any mismatch means the backup was
// truncated or modified and is refused before a target is opened.
func legacyManifestMatchesBackup(backup *dbbackup.Backup, manifest *dbbackup.LegacyManifest) bool {
	if backup == nil || manifest == nil || !backup.Legacy {
		return false
	}
	if manifest.Format != dbbackup.LegacyManifestFormat {
		return false
	}
	if manifest.SHA256 == "" || backup.LegacySHA256 == "" || manifest.SHA256 != backup.LegacySHA256 {
		return false
	}
	if len(manifest.TableRows) != len(backup.Rows) {
		return false
	}
	for table, count := range manifest.TableRows {
		rows, ok := backup.Rows[table]
		if !ok || count < 0 || count != len(rows) {
			return false
		}
	}
	return true
}

// reportImportFailure prints a credential-free import diagnostic including the
// structured state/stage and a recovery hint appropriate to that state.
func reportImportFailure(command string, engine db.Engine, err error) {
	var importErr *dbbackup.ImportError
	if !errors.As(err, &importErr) {
		printSafeDBError(command, engine, "import", err)
		return
	}
	category := db.SafeDatabaseError(engine, "import failed", err)
	fmt.Fprintf(os.Stderr, "%s: import failed: state=%s stage=%s; category=%s\n",
		command, printableStage(string(importErr.State)), printableStage(importErr.Stage), category)
	switch importErr.State {
	case dbbackup.ImportCommittedIncomplete:
		fmt.Fprintf(os.Stderr, "%s: import committed but a post-commit step failed; the old target data was replaced; reconcile the reported stage before retrying\n", command)
	case dbbackup.ImportCommitUnknown:
		fmt.Fprintf(os.Stderr, "%s: commit outcome is unknown; do not assume rollback or success; verify the target data before retrying\n", command)
	case dbbackup.ImportNotCommitted:
		fmt.Fprintf(os.Stderr, "%s: import did not commit; the transaction was rolled back and old target data was not replaced by the import\n", command)
	}
}

// reportSnapshotRetained reports a retained safety snapshot and a credential-free
// recovery command on failure. The target URL is never printed; recovery uses
// DATABASE_URL from the operator's environment.
func reportSnapshotRetained(command, snapshotPath string) {
	if snapshotPath == "" {
		return
	}
	fmt.Fprintf(os.Stderr, "%s: pre-restore safety snapshot retained: %s\n", command, snapshotPath)
	fmt.Fprintf(os.Stderr, "%s: to recover, run: np restore --in %q --db \"$DATABASE_URL\" --reset\n", command, snapshotPath)
}

// backupRowCountsMatch checks a parsed snapshot against the target inventory
// captured before the restore started.
func backupRowCountsMatch(backup *dbbackup.Backup, expected map[string]int64) bool {
	if backup == nil {
		return false
	}
	for _, table := range appTableNames {
		if got := int64(len(backup.Rows[table])); got != expected[table] {
			return false
		}
	}
	return true
}

// preflightTargetForWrite inspects the target without creating a SQLite file or
// applying any migrations. For SQLite it opens an existing file read-only; for
// remote engines it connects read-only and requires a successful Ping. A missing
// SQLite file is reported as an empty target (exists=false), not as an error.
func preflightTargetForWrite(ctx context.Context, command, databaseURL string, engine db.Engine) (inventory map[string]int64, exists bool, exitCode int) {
	if engine == db.EngineSQLite {
		path, _, err := sqliteLocalPath(databaseURL)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", command, safeConfigError(err))
			return nil, false, exitConfig
		}
		info, statErr := os.Stat(path)
		switch {
		case errors.Is(statErr, os.ErrNotExist):
			return map[string]int64{}, false, exitOK
		case statErr != nil:
			fmt.Fprintf(os.Stderr, "%s: target SQLite database file is not accessible\n", command)
			return nil, false, exitConfig
		case info.IsDir():
			fmt.Fprintf(os.Stderr, "%s: target SQLite database path is not a regular file\n", command)
			return nil, false, exitConfig
		}
	}

	handle, openedEngine, err := db.OpenSourceReadOnly(databaseURL)
	if err != nil {
		printSafeDBError(command, engine, "open target for preflight", err)
		return nil, false, exitFailure
	}
	defer func() { _ = handle.Close() }()

	pingCtx, cancel := context.WithTimeout(ctx, dbPreflightTimeout)
	pingErr := handle.PingContext(pingCtx)
	cancel()
	if pingErr != nil {
		printSafeDBError(command, openedEngine, "target preflight", pingErr)
		if openedEngine == db.EngineSQLite {
			// The file exists but cannot be read as a database: data error.
			return nil, false, exitFailure
		}
		// A remote target that cannot be reached/confirmed is a configuration
		// preflight refusal (the remote database may not exist).
		return nil, false, exitConfig
	}

	inventory, err = dbbackup.TargetInventory(ctx, handle, openedEngine)
	if err != nil {
		printSafeDBError(command, openedEngine, "inspect target", err)
		return nil, false, exitFailure
	}
	if inventory == nil {
		inventory = map[string]int64{}
	}
	return inventory, true, exitOK
}

// uniqueSnapshotPath picks a fresh hidden .pre-restore-*.bak path. SQLite
// snapshots live in the target database's directory; remote snapshots live in
// the OS temp directory. The file contains a gzip-compressed v2 logical backup
// (0600) and is directly restorable with `np restore --in`.
func uniqueSnapshotPath(engine db.Engine, dir string) (string, error) {
	var random [6]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", errors.New("cannot generate snapshot name")
	}
	stamp := time.Now().UTC().Format("20060102T150405Z")
	name := ".pre-restore-" + stamp + "-" + hex.EncodeToString(random[:]) + ".bak"
	if engine != db.EngineSQLite {
		name = ".pre-restore-" + string(engine) + "-" + stamp + "-" + hex.EncodeToString(random[:]) + ".bak"
	}
	return filepath.Join(dir, name), nil
}

// createPreRestoreSnapshot writes a verified v2 logical backup of the target
// before a destructive --reset. It runs in a read-only transaction, writes the
// snapshot with 0600 to a partial file, fsyncs, re-parses it (gzip + checksum +
// close), verifies row counts against the preflight inventory, and only then
// publishes it at its final .bak path. On any failure the partial file is
// removed and no target data has been modified.
func createPreRestoreSnapshot(ctx context.Context, handle *sql.DB, engine db.Engine, databaseURL string, expected map[string]int64) (string, error) {
	var dir string
	if engine == db.EngineSQLite {
		dbPath, isSQLite, err := sqliteLocalPath(databaseURL)
		if err != nil || !isSQLite {
			return "", errors.New("sqlite target path is unavailable for snapshot")
		}
		dir = filepath.Dir(dbPath)
	} else {
		dir = os.TempDir()
	}
	final, err := uniqueSnapshotPath(engine, dir)
	if err != nil {
		return "", err
	}
	partial := final + ".partial"
	file, err := os.OpenFile(partial, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", errors.New("cannot create pre-restore snapshot file")
	}
	committed := false
	defer func() {
		if !committed {
			_ = file.Close()
			_ = os.Remove(partial)
			_ = os.Remove(final)
		}
	}()

	opts := &sql.TxOptions{ReadOnly: true}
	if engine == db.EngineMySQL || engine == db.EnginePostgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := handle.BeginTx(ctx, opts)
	if err != nil {
		return "", err
	}
	gz := gzip.NewWriter(file)
	exportErr := dbbackup.Export(ctx, tx, engine, gz)
	if exportErr == nil {
		exportErr = gz.Close()
	} else {
		_ = gz.Close()
	}
	if rollbackErr := tx.Rollback(); exportErr == nil {
		exportErr = rollbackErr
	}
	if exportErr == nil {
		exportErr = file.Sync()
	}
	if closeErr := file.Close(); exportErr == nil {
		exportErr = closeErr
	}
	if exportErr != nil {
		return "", exportErr
	}

	parsed, err := parseBackupFile(partial)
	if err != nil {
		return "", err
	}
	if !backupRowCountsMatch(parsed, expected) {
		return "", errors.New("pre-restore snapshot row counts do not match target inventory")
	}
	if err := os.Rename(partial, final); err != nil {
		return "", errors.New("cannot publish pre-restore snapshot file")
	}
	committed = true
	return final, nil
}

func runBackup(args []string) int {
	flags := newCommandFlagSet("np backup")
	dbFlag := flags.String("db", "", "database URL (overrides DATABASE_URL; required when DATABASE_URL is unset/empty)")
	outFlag := flags.String("out", "", "output file (.jsonl or .jsonl.gz); must not already exist")
	const usage = "usage: np backup --out <file> [--db <database URL>]"
	if !parseCommandFlags(flags, args, usage) {
		return exitConfig
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "backup: unexpected positional arguments")
		return exitConfig
	}
	out := *outFlag
	if strings.TrimSpace(out) == "" {
		fmt.Fprintln(os.Stderr, usage)
		return exitConfig
	}
	databaseURL, source, ok := resolveDatabaseConfig(flags, "db", *dbFlag)
	if !ok {
		fmt.Fprintln(os.Stderr, missingDatabaseMessage("backup", source))
		return exitConfig
	}
	engine, _, err := db.ParseDatabaseURL(databaseURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "backup: %v\n", safeConfigError(err))
		return exitConfig
	}

	// Source existence is checked before any output is created. A missing
	// SQLite source must never be created by a backup attempt.
	if engine == db.EngineSQLite {
		path, _, err := sqliteLocalPath(databaseURL)
		if err != nil {
			fmt.Fprintf(os.Stderr, "backup: %v\n", safeConfigError(err))
			return exitConfig
		}
		info, statErr := os.Stat(path)
		switch {
		case errors.Is(statErr, os.ErrNotExist):
			fmt.Fprintln(os.Stderr, "backup: source SQLite database file does not exist; refusing to create it")
			return exitConfig
		case statErr != nil:
			fmt.Fprintln(os.Stderr, "backup: source SQLite database file is not accessible")
			return exitConfig
		case info.IsDir():
			fmt.Fprintln(os.Stderr, "backup: source SQLite database path is not a regular file")
			return exitConfig
		}
	}

	handle, openedEngine, err := db.OpenSourceReadOnly(databaseURL)
	if err != nil {
		printSafeDBError("backup", engine, "open source", err)
		return exitFailure
	}
	engine = openedEngine
	defer func() { _ = handle.Close() }()

	ctx := context.Background()
	pingCtx, cancel := context.WithTimeout(ctx, dbPreflightTimeout)
	pingErr := handle.PingContext(pingCtx)
	cancel()
	if pingErr != nil {
		printSafeDBError("backup", engine, "source preflight", pingErr)
		return exitFailure
	}

	if exists, statErr := fileExists(out); statErr != nil {
		fmt.Fprintln(os.Stderr, "backup: cannot inspect output path")
		return exitFailure
	} else if exists {
		fmt.Fprintln(os.Stderr, "backup: output already exists; refusing to overwrite")
		return exitFailure
	}
	if dir := filepath.Dir(out); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			fmt.Fprintln(os.Stderr, "backup: cannot create output directory")
			return exitFailure
		}
	}
	tmp := out + ".partial"
	file, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, "backup: cannot create output file (unwritable directory or stale .partial file)")
		return exitFailure
	}
	published := false
	defer func() {
		if !published {
			_ = file.Close()
			_ = os.Remove(tmp)
		}
	}()

	opts := &sql.TxOptions{ReadOnly: true}
	if engine == db.EngineMySQL || engine == db.EnginePostgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := handle.BeginTx(ctx, opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "backup: %v\n", db.SafeDatabaseError(engine, "snapshot", err))
		return exitFailure
	}
	gz := gzip.NewWriter(file)
	exportErr := dbbackup.Export(ctx, tx, engine, gz)
	if exportErr == nil {
		exportErr = gz.Close()
	} else {
		_ = gz.Close()
	}
	if rollbackErr := tx.Rollback(); exportErr == nil {
		exportErr = rollbackErr
	}
	if exportErr == nil {
		exportErr = file.Sync()
	}
	if closeErr := file.Close(); exportErr == nil {
		exportErr = closeErr
	}
	if exportErr != nil {
		fmt.Fprintf(os.Stderr, "backup: %v\n", db.SafeDatabaseError(engine, "backup export", exportErr))
		return exitFailure
	}

	// Read the written file back through gzip + Parse (full checksum/footer and
	// close validation) before publishing it. A corrupt backup is never
	// published at the requested output path.
	if err := verifyBackupArchive(tmp); err != nil {
		fmt.Fprintf(os.Stderr, "backup: written backup failed verification: %v\n", err)
		return exitFailure
	}

	// Publish without clobbering a file that appeared concurrently.
	if exists, statErr := fileExists(out); statErr != nil || exists {
		fmt.Fprintln(os.Stderr, "backup: output already exists; refusing to overwrite")
		return exitFailure
	}
	if err := os.Rename(tmp, out); err != nil {
		fmt.Fprintln(os.Stderr, "backup: cannot publish output file")
		return exitFailure
	}
	published = true
	sum, err := sha256File(out)
	if err != nil {
		fmt.Fprintln(os.Stderr, "backup: cannot compute checksum of published output")
		return exitFailure
	}
	// Never echo the output path: operators may place credentials or other
	// sensitive values in filenames, and R-01.1 treats paths passed on the
	// command line as potential secrets. The sha256 line is the stable output.
	fmt.Printf("backup written\nsha256: %s\n", sum)
	return exitOK
}

func runRestore(args []string) int {
	flags := newCommandFlagSet("np restore")
	dbFlag := flags.String("db", "", "target database URL (overrides DATABASE_URL; required when DATABASE_URL is unset/empty)")
	inFlag := flags.String("in", "", "backup file (.jsonl or .jsonl.gz)")
	reset := flags.Bool("reset", false, "clear application tables after verifying the target is intentional")
	allowLegacy := flags.Bool("allow-legacy", false, "allow a legacy (v1) backup only into an empty target; cannot be combined with --reset")
	legacyManifest := flags.String("legacy-manifest", "", "trusted external manifest (JSON) attesting the complete v1 backup; required with --allow-legacy")
	const usage = "usage: np restore --in <backup> [--db <database URL>] [--reset] [--allow-legacy --legacy-manifest <file>]"
	if !parseCommandFlags(flags, args, usage) {
		return exitConfig
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "restore: unexpected positional arguments")
		return exitConfig
	}
	if strings.TrimSpace(*inFlag) == "" {
		fmt.Fprintln(os.Stderr, usage)
		return exitConfig
	}
	if *allowLegacy && *reset {
		fmt.Fprintln(os.Stderr, "restore: --allow-legacy cannot be combined with --reset")
		return exitConfig
	}
	manifestSet := flagWasSet(flags, "legacy-manifest")
	if manifestSet && !*allowLegacy {
		fmt.Fprintln(os.Stderr, "restore: --legacy-manifest requires --allow-legacy")
		return exitConfig
	}
	if *allowLegacy && strings.TrimSpace(*legacyManifest) == "" {
		fmt.Fprintln(os.Stderr, "restore: --allow-legacy requires --legacy-manifest <file>")
		return exitConfig
	}
	databaseURL, source, ok := resolveDatabaseConfig(flags, "db", *dbFlag)
	if !ok {
		fmt.Fprintln(os.Stderr, missingDatabaseMessage("restore", source))
		return exitConfig
	}
	engine, _, err := db.ParseDatabaseURL(databaseURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "restore: %v\n", safeConfigError(err))
		return exitConfig
	}
	var manifest *dbbackup.LegacyManifest
	if *allowLegacy {
		loaded, loadErr := loadLegacyManifest(*legacyManifest)
		if loadErr != nil {
			fmt.Fprintf(os.Stderr, "restore: %v\n", loadErr)
			return exitConfig
		}
		manifest = loaded
	}

	// Validate the complete backup before opening or migrating the target.
	// An invalid input must never create a SQLite file or an empty database.
	backup, err := parseBackupFile(*inFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "restore: invalid backup: %v\n", err)
		return exitFailure
	}
	if backup.Legacy && !*allowLegacy {
		fmt.Fprintln(os.Stderr, "restore: legacy (v1) backup refused; pass --allow-legacy with a matching --legacy-manifest <file> to import it only into an empty target without --reset")
		return exitConfig
	}
	if backup.Legacy && *allowLegacy && !legacyManifestMatchesBackup(backup, manifest) {
		fmt.Fprintf(os.Stderr, "restore: %v\n", errLegacyManifestMismatch)
		return exitConfig
	}

	ctx := context.Background()
	inventory, _, code := preflightTargetForWrite(ctx, "restore", databaseURL, engine)
	if code != exitOK {
		return code
	}
	nonEmpty := inventoryNonEmpty(inventory)
	if backup.Legacy && nonEmpty {
		fmt.Fprintln(os.Stderr, "restore: --allow-legacy requires an empty target; target already contains application data")
		return exitConfig
	}
	if nonEmpty && !*reset {
		fmt.Fprintln(os.Stderr, "restore: target is not empty; pass --reset to replace application data")
		return exitConfig
	}

	// All validation/preflight checks passed: only now open the target for
	// writing (this may create a missing SQLite file).
	handle, openedEngine, err := db.OpenDatabaseWithEngine(databaseURL)
	if err != nil {
		printSafeDBError("restore", engine, "open target", err)
		return exitFailure
	}
	engine = openedEngine
	defer func() { _ = handle.Close() }()

	var snapshotPath string
	if nonEmpty && *reset {
		snapshotPath, err = createPreRestoreSnapshot(ctx, handle, engine, databaseURL, inventory)
		if err != nil {
			fmt.Fprintf(os.Stderr, "restore: failed to create pre-restore safety snapshot: %v\n", db.SafeDatabaseError(engine, "pre-restore snapshot", err))
			return exitFailure
		}
	}

	if _, err := db.ApplyMigrations(ctx, handle); err != nil {
		printSafeDBError("restore", engine, "migrate target", err)
		reportSnapshotRetained("restore", snapshotPath)
		return exitFailure
	}
	importOpts := dbbackup.Options{Reset: *reset, AllowLegacy: *allowLegacy}
	if backup.Legacy {
		importOpts.LegacyManifest = manifest
	}
	if err := importBackupArchive(ctx, handle, engine, backup, importOpts); err != nil {
		reportImportFailure("restore", engine, err)
		reportSnapshotRetained("restore", snapshotPath)
		return importFailureExitCode(err)
	}

	// Success: the v2 snapshot is no longer needed. On failure above it is
	// deliberately retained and reported so the old target can be recovered.
	if snapshotPath != "" {
		if rmErr := os.Remove(snapshotPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "restore: warning: could not remove pre-restore safety snapshot: %s\n", snapshotPath)
		}
	}
	fmt.Println("restore completed")
	return exitOK
}

// probeApplicationSchema runs a read-only zero-row query against each of the
// eight application tables so a source without a usable NectarPush schema is
// rejected before any target is opened. Engine errors are returned to the
// caller, which maps them to a fixed credential-free message.
func probeApplicationSchema(ctx context.Context, handle *sql.DB, engine db.Engine) error {
	for _, table := range appTableNames {
		rows, err := handle.QueryContext(ctx, "SELECT 1 FROM "+quoteSQLIdentifier(engine, table)+" WHERE 1=0")
		if err != nil {
			return err
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	return nil
}

func quoteSQLIdentifier(engine db.Engine, identifier string) string {
	if engine == db.EngineMySQL {
		return "`" + strings.ReplaceAll(identifier, "`", "``") + "`"
	}
	return `"` + strings.ReplaceAll(identifier, `"`, `""`) + `"`
}

func runMigrateData(args []string) int {
	flags := newCommandFlagSet("np migrate-data")
	fromFlag := flags.String("from", "", "source database URL (SQLite path/file, mysql://, postgres://)")
	toFlag := flags.String("to", "", "target database URL (empty, or non-empty with --reset)")
	reset := flags.Bool("reset", false, "clear application tables in an otherwise non-empty target")
	const usage = "usage: np migrate-data --from <source URL> --to <target URL> [--reset]"
	if !parseCommandFlags(flags, args, usage) {
		return exitConfig
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "migrate-data: unexpected positional arguments")
		return exitConfig
	}
	if strings.TrimSpace(*fromFlag) == "" || strings.TrimSpace(*toFlag) == "" {
		fmt.Fprintln(os.Stderr, "migrate-data: --from and --to are required and must be non-empty")
		return exitConfig
	}
	fromURL, toURL := *fromFlag, *toFlag

	fromEngine, _, err := db.ParseDatabaseURL(fromURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "migrate-data: source configuration: %v\n", safeConfigError(err))
		return exitConfig
	}
	toEngine, _, err := db.ParseDatabaseURL(toURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "migrate-data: target configuration: %v\n", safeConfigError(err))
		return exitConfig
	}

	ctx := context.Background()

	// 1) Source existence preflight: never create a missing SQLite source file.
	if fromEngine == db.EngineSQLite {
		path, _, err := sqliteLocalPath(fromURL)
		if err != nil {
			fmt.Fprintf(os.Stderr, "migrate-data: source configuration: %v\n", safeConfigError(err))
			return exitConfig
		}
		info, statErr := os.Stat(path)
		switch {
		case errors.Is(statErr, os.ErrNotExist):
			fmt.Fprintln(os.Stderr, "migrate-data: source SQLite database file does not exist; refusing to run")
			return exitConfig
		case statErr != nil:
			fmt.Fprintln(os.Stderr, "migrate-data: source SQLite database file is not accessible")
			return exitConfig
		case info.IsDir():
			fmt.Fprintln(os.Stderr, "migrate-data: source SQLite database path is not a regular file")
			return exitConfig
		}
	}
	source, openedSourceEngine, err := db.OpenSourceReadOnly(fromURL)
	if err != nil {
		printSafeDBError("migrate-data", fromEngine, "open source", err)
		return exitFailure
	}
	fromEngine = openedSourceEngine
	sourceClosed := false
	defer func() {
		if !sourceClosed {
			_ = source.Close()
		}
	}()

	pingCtx, cancel := context.WithTimeout(ctx, dbPreflightTimeout)
	pingErr := source.PingContext(pingCtx)
	cancel()
	if pingErr != nil {
		printSafeDBError("migrate-data", fromEngine, "source preflight", pingErr)
		return exitFailure
	}
	if err := probeApplicationSchema(ctx, source, fromEngine); err != nil {
		printSafeDBError("migrate-data", fromEngine, "source preflight", err)
		return exitFailure
	}

	// 2) Export the complete source to a 0600 spool file inside a private
	// temporary directory, then validate the written spool with Parse. Target
	// and source identities are not touched yet, and the source is opened
	// read-only throughout.
	spoolDir, err := os.MkdirTemp("", "np-migrate-data-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, "migrate-data: cannot create temporary spool directory")
		return exitFailure
	}
	defer func() { _ = os.RemoveAll(spoolDir) }()
	spoolPath := filepath.Join(spoolDir, "source.jsonl")
	spool, err := os.OpenFile(spoolPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, "migrate-data: cannot create temporary spool file")
		return exitFailure
	}
	spoolClosed := false
	defer func() {
		if !spoolClosed {
			_ = spool.Close()
		}
	}()

	opts := &sql.TxOptions{ReadOnly: true}
	if fromEngine == db.EngineMySQL || fromEngine == db.EnginePostgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := source.BeginTx(ctx, opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "migrate-data: source export failed: %v\n", db.SafeDatabaseError(fromEngine, "source export", err))
		return exitFailure
	}
	exportErr := dbbackup.Export(ctx, tx, fromEngine, spool)
	if rollbackErr := tx.Rollback(); exportErr == nil {
		exportErr = rollbackErr
	}
	if exportErr == nil {
		exportErr = spool.Sync()
	}
	if closeErr := spool.Close(); exportErr == nil {
		exportErr = closeErr
	}
	spoolClosed = true
	if exportErr != nil {
		fmt.Fprintf(os.Stderr, "migrate-data: source export failed: %v\n", db.SafeDatabaseError(fromEngine, "source export", exportErr))
		return exitFailure
	}
	// Release the source before any target work.
	_ = source.Close()
	sourceClosed = true

	if _, err := parseBackupFile(spoolPath); err != nil {
		fmt.Fprintf(os.Stderr, "migrate-data: exported data failed validation: %v\n", err)
		return exitFailure
	}

	// 3) Identity comparison BEFORE opening/creating the target. SQLite
	// hardlinks/symlinks and remote alias/default-port/credential variants are
	// normalized by db.DatabaseIdentity.
	sourceIdentity, err := db.DatabaseIdentity(fromURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "migrate-data: source configuration: %v\n", safeConfigError(err))
		return exitConfig
	}
	targetIdentity, err := db.DatabaseIdentity(toURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "migrate-data: target configuration: %v\n", safeConfigError(err))
		return exitConfig
	}
	if sourceIdentity == targetIdentity {
		fmt.Fprintln(os.Stderr, "migrate-data: source and target refer to the same database; refusing to run")
		return exitConfig
	}

	// 4) Target preflight before any schema/data change: a missing SQLite target
	// is an empty target; an existing/remote target is inspected read-only.
	inventory, _, code := preflightTargetForWrite(ctx, "migrate-data", toURL, toEngine)
	if code != exitOK {
		return code
	}
	nonEmpty := inventoryNonEmpty(inventory)
	if nonEmpty && !*reset {
		fmt.Fprintln(os.Stderr, "migrate-data: target is not empty; pass --reset to replace application data")
		return exitConfig
	}

	// Only now open the target for writing. A non-empty target with --reset gets
	// a verified v2 safety snapshot before migrations/import; it is removed on
	// success and retained (with recovery instructions) on failure.
	target, openedTargetEngine, err := db.OpenDatabaseWithEngine(toURL)
	if err != nil {
		printSafeDBError("migrate-data", toEngine, "open target", err)
		return exitFailure
	}
	toEngine = openedTargetEngine
	defer func() { _ = target.Close() }()

	var snapshotPath string
	if nonEmpty && *reset {
		snapshotPath, err = createPreRestoreSnapshot(ctx, target, toEngine, toURL, inventory)
		if err != nil {
			fmt.Fprintf(os.Stderr, "migrate-data: failed to create target safety snapshot: %v\n", db.SafeDatabaseError(toEngine, "pre-restore snapshot", err))
			return exitFailure
		}
	}

	if _, err := db.ApplyMigrations(ctx, target); err != nil {
		printSafeDBError("migrate-data", toEngine, "migrate target", err)
		reportSnapshotRetained("migrate-data", snapshotPath)
		return exitFailure
	}

	// 6) Import the validated spool into the migrated target. dbbackup.Import
	// re-validates while reading and reports ImportError state/stage.
	spoolReader, err := os.Open(spoolPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "migrate-data: cannot reopen temporary spool file")
		reportSnapshotRetained("migrate-data", snapshotPath)
		return exitFailure
	}
	importErr := importBackupSpool(ctx, target, toEngine, spoolReader, dbbackup.Options{Reset: *reset})
	_ = spoolReader.Close()
	if importErr != nil {
		reportImportFailure("migrate-data", toEngine, importErr)
		reportSnapshotRetained("migrate-data", snapshotPath)
		return importFailureExitCode(importErr)
	}

	// 7) Success: spool is removed by defer; snapshot is removed only now.
	if snapshotPath != "" {
		if rmErr := os.Remove(snapshotPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "migrate-data: warning: could not remove target safety snapshot: %s\n", snapshotPath)
		}
	}
	fmt.Println("data migration completed")
	return exitOK
}

func openBackupReader(path string) (io.ReadCloser, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, errBackupUnreadable
	}
	buffered := bufio.NewReader(file)
	magic, err := buffered.Peek(2)
	if err != nil && !errors.Is(err, io.EOF) {
		_ = file.Close()
		return nil, errBackupUnreadable
	}
	if len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err := gzip.NewReader(buffered)
		if err != nil {
			_ = file.Close()
			return nil, errBackupGzipInvalid
		}
		return &backupFileReader{gzip: gz, file: file}, nil
	}
	// Return the buffer that performed Peek, not the underlying file: Peek may
	// have consumed the first bytes from file into buffered.
	return &backupPlainReader{reader: buffered, file: file}, nil
}

type backupPlainReader struct {
	reader *bufio.Reader
	file   *os.File
}

func (r *backupPlainReader) Read(p []byte) (int, error) { return r.reader.Read(p) }
func (r *backupPlainReader) Close() error               { return r.file.Close() }

// parseBackupStream validates one already-open backup stream and always closes
// it. Parse errors (format, truncation, gzip corruption, checksum mismatch) are
// collapsed to errBackupFormat so untrusted backup values never reach output; a
// Close failure is reported separately as errBackupClose.
func parseBackupStream(reader io.ReadCloser) (*dbbackup.Backup, error) {
	backup, parseErr := dbbackup.Parse(reader)
	closeErr := reader.Close()
	if parseErr != nil {
		return nil, errBackupFormat
	}
	if closeErr != nil {
		return nil, errBackupClose
	}
	return backup, nil
}

// parseBackupFile performs a full, side-effect-free validation of the backup
// before any target database is opened. It also checks gzip/reader close errors.
func parseBackupFile(path string) (*dbbackup.Backup, error) {
	reader, err := openBackupReader(path)
	if err != nil {
		return nil, err
	}
	return parseBackupStream(reader)
}

type backupFileReader struct {
	gzip *gzip.Reader
	file *os.File
}

func (r *backupFileReader) Read(p []byte) (int, error) { return r.gzip.Read(p) }
func (r *backupFileReader) Close() error {
	gzErr := r.gzip.Close()
	fileErr := r.file.Close()
	if gzErr != nil {
		return gzErr
	}
	return fileErr
}

func sha256File(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
