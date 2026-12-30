package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	apidb "github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// Exit codes shared by every np operational subcommand:
//
//	0 success
//	1 runtime/data failure (open/connect/export/migration/invalid backup/not committed)
//	2 invalid arguments/configuration or a safety preflight refusal
//	3 import committed but incomplete, or commit state unknown
const (
	exitOK        = 0
	exitFailure   = 1
	exitConfig    = 2
	exitUncertain = 3
)

// newCommandFlagSet returns a FlagSet that never echoes parse errors. The flag
// package includes user-supplied values in some diagnostics, and those values
// may be database URLs carrying credentials.
func newCommandFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

// parseCommandFlags parses args and, on error, prints only a fixed usage hint
// (never the rejected flag/value). It returns false when parsing failed.
func parseCommandFlags(fs *flag.FlagSet, args []string, usage string) bool {
	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(os.Stderr, "%s: invalid command-line arguments\n%s\n", fs.Name(), usage)
		return false
	}
	return true
}

// flagWasSet reports whether name was explicitly supplied on the command line
// (including as --name=). It lets callers distinguish "absent" from "explicitly
// empty", which matters for safety-sensitive database flags.
func flagWasSet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}

// resolveDatabaseConfig implements the documented precedence for commands that
// accept --db plus DATABASE_URL:
//
//   - an explicitly supplied --db (even when empty or whitespace) wins and is
//     validated on its own, so `--db "$UNSET_VAR"` fails instead of silently
//     falling back to DATABASE_URL (which could be a different/production DB);
//   - otherwise DATABASE_URL is used when it is non-empty and non-whitespace;
//   - unset, empty, and whitespace-only values are all rejected. Callers never
//     fall back to the built-in default path.
//
// The returned source is meant for diagnostics only; it never contains the URL.
func resolveDatabaseConfig(fs *flag.FlagSet, flagName, flagValue string) (value string, source string, ok bool) {
	explicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == flagName {
			explicit = true
		}
	})
	if explicit {
		if strings.TrimSpace(flagValue) == "" {
			return "", "--" + flagName, false
		}
		return flagValue, "--" + flagName, true
	}
	if env := os.Getenv("DATABASE_URL"); strings.TrimSpace(env) != "" {
		return env, "DATABASE_URL", true
	}
	return "", "DATABASE_URL", false
}

// safeConfigError renders an invalid configuration without echoing the rejected
// URL or path. SafeDatabaseError maps to a stable category and never wraps the
// underlying error text.
func safeConfigError(err error) error {
	return apidb.SafeDatabaseError(apidb.Engine("database"), "configuration", err)
}

// printSafeDBError writes a credential-free engine/stage/category diagnostic.
func printSafeDBError(command string, engine apidb.Engine, stage string, err error) {
	fmt.Fprintf(os.Stderr, "%s: %v\n", command, apidb.SafeDatabaseError(engine, stage, err))
}

// sqliteLocalPath extracts the persistent SQLite file path for a configuration.
// isSQLite reports whether the configuration selects SQLite. In-memory
// databases are rejected: callers need a real file to inspect, snapshot, or
// require as an existing source.
func sqliteLocalPath(databaseURL string) (path string, isSQLite bool, err error) {
	engine, dsn, err := apidb.ParseDatabaseURL(databaseURL)
	if err != nil {
		return "", false, err
	}
	if engine != apidb.EngineSQLite {
		return "", false, nil
	}
	if dsn == "" || dsn == ":memory:" || strings.Contains(strings.ToLower(dsn), "mode=memory") {
		return "", true, errors.New("in-memory SQLite databases are not supported for this operation")
	}
	if ident, identErr := apidb.DatabaseIdentity(databaseURL); identErr == nil && ident == "sqlite::memory:" {
		return "", true, errors.New("in-memory SQLite databases are not supported for this operation")
	}
	return dsn, true, nil
}

// fileExists reports whether path exists (any type).
func fileExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// inventoryNonEmpty reports whether any of the eight business tables already
// has rows in the target inventory.
func inventoryNonEmpty(inventory map[string]int64) bool {
	for _, count := range inventory {
		if count > 0 {
			return true
		}
	}
	return false
}
