package main

// `np migrate` — Prisma-compatible migration runner (stage 1 / T1.3).
//
// Usage:
//
//	np migrate --check [--db <path>]
//	np migrate --apply [--db <path>]
//
// --db overrides the database path; otherwise DATABASE_URL is used, falling
// back to the production default file:/data/nectarpush.db.
//
// Output contract: one `applied N, pending M` line per status report.
// --apply prints the status before applying and once again with the final
// result. --check is read-only apart from creating the bookkeeping table when
// it is absent; it exits 0 when the status is reportable and non-zero on real
// errors (checksum mismatch, unfinished migration, unreadable database), so a
// broken history is never silently reported as healthy. --apply exits non-zero
// when anything fails.

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

func runMigrate(args []string) int {
	flags := flag.NewFlagSet("np migrate", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)

	check := flags.Bool("check", false, "report applied/pending migrations only")
	apply := flags.Bool("apply", false, "apply pending migrations")
	dbFlag := flags.String("db", "", "database path (overrides DATABASE_URL; default "+db.DefaultDatabaseURL+")")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "migrate: unexpected arguments: %v\n", flags.Args())
		return 2
	}
	if *check == *apply {
		fmt.Fprintln(os.Stderr, "migrate: specify exactly one of --check or --apply")
		return 2
	}

	databaseURL := *dbFlag
	if databaseURL == "" {
		databaseURL = os.Getenv("DATABASE_URL")
	}

	handle, err := db.OpenDatabase(databaseURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "migrate: %v\n", err)
		return 1
	}
	defer func() { _ = handle.Close() }()

	ctx := context.Background()
	if *check {
		status, err := db.InspectMigrations(ctx, handle)
		if err != nil {
			fmt.Fprintf(os.Stderr, "migrate: %v\n", err)
			return 1
		}
		fmt.Println(status.String())
		return 0
	}

	status, err := db.InspectMigrations(ctx, handle)
	if err != nil {
		fmt.Fprintf(os.Stderr, "migrate: %v\n", err)
		return 1
	}
	fmt.Println(status.String())

	finalStatus, err := db.ApplyMigrations(ctx, handle)
	if err != nil {
		fmt.Fprintf(os.Stderr, "migrate: %v\n", err)
		return 1
	}
	fmt.Println(finalStatus.String())
	return 0
}
