package main

// `np migrate` — Prisma-compatible migration runner (stage 1 / T1.3).
//
// Usage:
//
//	np migrate --check [--db <url>]
//	np migrate --apply [--db <url>]
//	np migrate --recover <name> [--db <url>]
//
// Configuration precedence: an explicit --db (non-empty) overrides
// DATABASE_URL. When --db is absent, DATABASE_URL is used. Unset, empty, and
// whitespace-only values are rejected: the command never falls back to a
// built-in default database path. SQLite paths/file: URLs and mysql://,
// postgres:// or postgresql:// URLs are accepted.
//
// Output contract: `--check` prints one `applied N, pending M` line; `--apply`
// prints the final status once, after holding the migration lock. The command
// does not inspect the database before taking that lock: on an empty remote
// database, a concurrent unlocked inspect could race to create the bookkeeping
// table before the migrator's database-level mutex is held.
// --check is read-only apart from creating the bookkeeping table when it is
// absent; it exits 0 when the status is reportable and non-zero on real errors
// (checksum mismatch, unfinished migration, unreadable database), so a broken
// history is never silently reported as healthy. --apply exits non-zero when
// anything fails.
//
// `--recover <name>` is the explicit manual-recovery entry point for an
// interrupted migration on SQLite, MySQL or PostgreSQL: it only marks the named
// unfinished record as retryable after an operator has reviewed the
// partially-applied DDL/state. It never executes DDL, and is mutually exclusive
// with --check and --apply. A missing name, a non-interrupted record, an
// unknown migration, or a state mismatch is rejected with a safe error and a
// non-zero exit code.
//
// Safety: positional arguments and flag values are never echoed (they may
// contain database URLs with credentials), and raw driver/configuration errors
// are reported only through SafeDatabaseError's engine/stage/category form.

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

func runMigrate(args []string) int {
	flags := newCommandFlagSet("np migrate")

	check := flags.Bool("check", false, "report applied/pending migrations only")
	apply := flags.Bool("apply", false, "apply pending migrations")
	recoverName := flags.String("recover", "", "recover an interrupted migration by exact name (SQLite, MySQL, PostgreSQL; does not run DDL)")
	dbFlag := flags.String("db", "", "database URL (overrides DATABASE_URL; required when DATABASE_URL is unset/empty)")
	const usage = "usage: np migrate (--check | --apply | --recover <name>) [--db <url>]"
	if !parseCommandFlags(flags, args, usage) {
		return exitConfig
	}
	if flags.NArg() != 0 {
		// Never echo positional arguments: they may contain URLs with secrets.
		fmt.Fprintln(os.Stderr, "migrate: unexpected positional arguments (pass the database with --db)")
		return exitConfig
	}

	recoverSet := flagWasSet(flags, "recover")
	modes := 0
	if *check {
		modes++
	}
	if *apply {
		modes++
	}
	if recoverSet {
		modes++
	}
	if modes != 1 {
		fmt.Fprintln(os.Stderr, "migrate: specify exactly one of --check, --apply, or --recover <name>")
		return exitConfig
	}
	if recoverSet && strings.TrimSpace(*recoverName) == "" {
		fmt.Fprintln(os.Stderr, "migrate: --recover requires a migration name")
		return exitConfig
	}

	databaseURL, source, ok := resolveDatabaseConfig(flags, "db", *dbFlag)
	if !ok {
		fmt.Fprintln(os.Stderr, missingDatabaseMessage("migrate", source))
		return exitConfig
	}

	engine, _, err := db.ParseDatabaseURL(databaseURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "migrate: %v\n", safeConfigError(err))
		return exitConfig
	}
	handle, openedEngine, err := db.OpenDatabaseWithEngine(databaseURL)
	if err != nil {
		printSafeDBError("migrate", engine, "open database", err)
		return exitFailure
	}
	engine = openedEngine
	defer func() { _ = handle.Close() }()

	ctx := context.Background()
	if recoverSet {
		if err := db.RecoverInterruptedMigration(ctx, handle, strings.TrimSpace(*recoverName)); err != nil {
			printSafeDBError("migrate", engine, "recover migration", err)
			return exitFailure
		}
		// Do not echo the supplied migration name; the fixed message is enough
		// for operational logs and keeps arbitrary input out of output.
		_, _ = fmt.Fprintln(os.Stdout, "interrupted migration marked recoverable; review partial DDL, then re-run np migrate --apply")
		return exitOK
	}

	if *check {
		status, err := db.InspectMigrations(ctx, handle)
		if err != nil {
			printSafeDBError("migrate", engine, "inspect migrations", err)
			return exitFailure
		}
		fmt.Println(status.String())
		return exitOK
	}

	finalStatus, err := db.ApplyMigrations(ctx, handle)
	if err != nil {
		printSafeDBError("migrate", engine, "apply migrations", err)
		return exitFailure
	}
	fmt.Println(finalStatus.String())
	return exitOK
}
