package db_test

// Tests for the first-boot root seed (stage 5 / T5.9).
//
// The fixture is a real, freshly migrated empty database — the exact state a
// first `np` start on an empty volume sees — so the assertions also cover the
// schema defaults the seed relies on (status='active', NULL email/accessToken,
// INTEGER-millisecond createdAt). The hasher passed in is
// internal/http.HashPassword, i.e. the same scrypt implementation main wires
// in: a stub would not prove the seeded hash is one the login handler accepts.

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	apihttp "github.com/leunghope/nectarpush/apps/api-go/internal/http"
)

func TestSeedRootCreatesDefaultRoot(t *testing.T) {
	ctx := context.Background()
	handle, queries := newSeedEmptyDB(t)

	before := time.Now().UnixMilli()
	check(t, "SeedRoot", db.SeedRoot(ctx, handle, apihttp.HashPassword))
	after := time.Now().UnixMilli()

	root, err := queries.GetRootUser(ctx)
	check(t, "GetRootUser", err)

	// Node's create() data: root/root + default password + both flags on.
	eq(t, "root.ID", root.ID, int64(1))
	eq(t, "root.Username", root.Username, "root")
	eq(t, "root.DisplayName", root.DisplayName, "root")
	eq(t, "root.Role", root.Role, "root")
	// Columns Node leaves to the schema defaults.
	eq(t, "root.Status", root.Status, "active")
	eq(t, "root.Email.Valid", root.Email.Valid, false)
	eq(t, "root.AccessToken.Valid", root.AccessToken.Valid, false)
	eq(t, "root.SessionsRevokedAt.Valid", root.SessionsRevokedAt.Valid, false)
	eq(t, "root.DeletedAt.Valid", root.DeletedAt.Valid, false)
	// Explicitly written columns.
	eq(t, "root.MustChangePassword", root.MustChangePassword, true)
	eq(t, "root.AllowSendEmailToOthers", root.AllowSendEmailToOthers, true)
	eq(t, "root.AllowSaveMessage", root.AllowSaveMessage, true)

	// The stored hash must be Node's "<salt_hex>.<hash_hex>" format and must
	// verify against the documented default password.
	eq(t, "root.PasswordHash.Valid", root.PasswordHash.Valid, true)
	ok, err := apihttp.VerifyPassword(db.SeedRootPassword, root.PasswordHash.String)
	check(t, "VerifyPassword(default)", err)
	eq(t, "VerifyPassword(default)", ok, true)
	ok, err = apihttp.VerifyPassword("not-the-default", root.PasswordHash.String)
	check(t, "VerifyPassword(wrong)", err)
	eq(t, "VerifyPassword(wrong)", ok, false)

	// createdAt is Unix milliseconds, not the schema's text CURRENT_TIMESTAMP
	// default: typeof() catches a regression the int64 scan could mask.
	if root.CreatedAt < before || root.CreatedAt > after {
		t.Fatalf("root.CreatedAt = %d, want within [%d, %d]", root.CreatedAt, before, after)
	}
	var storedKind string
	check(t, `typeof("createdAt")`, handle.QueryRowContext(ctx,
		`SELECT typeof("createdAt") FROM "User" WHERE "id" = ?`, root.ID).Scan(&storedKind))
	eq(t, `typeof("createdAt")`, storedKind, "integer")

	eq(t, "user count", countSeedUsers(t, queries), int64(1))
}

func TestSeedRootIsIdempotentOnRestart(t *testing.T) {
	ctx := context.Background()
	handle, queries := newSeedEmptyDB(t)

	check(t, "first SeedRoot", db.SeedRoot(ctx, handle, apihttp.HashPassword))
	first, err := queries.GetRootUser(ctx)
	check(t, "GetRootUser after first seed", err)

	// A second start must be a no-op: same row id, untouched hash (re-hashing
	// would silently reset a root password the operator already changed), and
	// no duplicate row.
	check(t, "second SeedRoot", db.SeedRoot(ctx, handle, apihttp.HashPassword))
	second, err := queries.GetRootUser(ctx)
	check(t, "GetRootUser after second seed", err)

	eq(t, "root.ID", second.ID, first.ID)
	eq(t, "root.CreatedAt", second.CreatedAt, first.CreatedAt)
	eq(t, "root.PasswordHash", second.PasswordHash.String, first.PasswordHash.String)
	eq(t, "user count", countSeedUsers(t, queries), int64(1))
}

// TestSeedRootSkipsWhenRootRoleHasAnotherUsername pins Node's guard: it looks
// for role='root', not username='root', so a renamed root account must not be
// shadowed by a fresh root/123456 row.
func TestSeedRootSkipsWhenRootRoleHasAnotherUsername(t *testing.T) {
	ctx := context.Background()
	handle, queries := newSeedEmptyDB(t)

	existing, err := queries.CreateUser(ctx, db.CreateUserParams{
		Username:               "admin",
		DisplayName:            "admin",
		PasswordHash:           sql.NullString{String: "deadbeef.cafebabe", Valid: true},
		Role:                   "root",
		MustChangePassword:     false,
		AllowSendEmailToOthers: true,
		AllowSaveMessage:       true,
		CreatedAt:              time.Now().UnixMilli(),
	})
	check(t, "CreateUser(admin, role=root)", err)

	hashed := false
	hasher := func(string) (string, error) {
		hashed = true
		return "", errors.New("hasher must not run when a root-role user exists")
	}
	check(t, "SeedRoot", db.SeedRoot(ctx, handle, hasher))
	eq(t, "hasher called", hashed, false)

	eq(t, "user count", countSeedUsers(t, queries), int64(1))
	_, err = queries.GetUserByUsername(ctx, db.SeedRootUsername)
	wantNoRows(t, `GetUserByUsername("root")`, err)

	reloaded, err := queries.GetUserByID(ctx, existing.ID)
	check(t, "GetUserByID(admin)", err)
	eq(t, "admin.PasswordHash", reloaded.PasswordHash.String, "deadbeef.cafebabe")
}

// TestSeedRootSkipsSoftDeletedRoot mirrors Prisma once more: findFirst has no
// deletedAt filter, so a soft-deleted root still counts as "a root exists".
func TestSeedRootSkipsSoftDeletedRoot(t *testing.T) {
	ctx := context.Background()
	handle, queries := newSeedEmptyDB(t)

	deleted, err := queries.CreateUser(ctx, db.CreateUserParams{
		Username:               "root",
		DisplayName:            "root",
		PasswordHash:           sql.NullString{String: "deadbeef.cafebabe", Valid: true},
		Role:                   "root",
		MustChangePassword:     true,
		AllowSendEmailToOthers: true,
		AllowSaveMessage:       true,
		CreatedAt:              time.Now().UnixMilli(),
	})
	check(t, "CreateUser(root)", err)
	check(t, "SoftDeleteUser(root)", queries.SoftDeleteUser(ctx, db.SoftDeleteUserParams{
		Username:    "deleted_1",
		DisplayName: "已注销用户1",
		DeletedAt:   time.Now().UnixMilli(),
		ID:          deleted.ID,
	}))

	check(t, "SeedRoot", db.SeedRoot(ctx, handle, apihttp.HashPassword))
	eq(t, "user count (including deleted)", countSeedUsers(t, queries), int64(1))
}

// TestSeedRootLogDoesNotLeakDefaultPassword pins R-01.1: the bootstrap log line
// must not contain the default password in plaintext, while the account itself
// still keeps the documented default credential and mustChangePassword=true so
// the first login is forced to change it.
func TestSeedRootLogDoesNotLeakDefaultPassword(t *testing.T) {
	ctx := context.Background()
	handle, queries := newSeedEmptyDB(t)

	var buffer bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buffer, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	check(t, "SeedRoot", db.SeedRoot(ctx, handle, apihttp.HashPassword))

	logged := buffer.String()
	if !strings.Contains(logged, "首次启动") || !strings.Contains(logged, "首登强制改密") {
		t.Fatalf("seed log line missing bootstrap/must-change notice: %q", logged)
	}
	if strings.Contains(logged, db.SeedRootPassword) || strings.Contains(logged, "123456") {
		t.Fatalf("seed log leaked the default password: %q", logged)
	}

	root, err := queries.GetRootUser(ctx)
	check(t, "GetRootUser", err)
	eq(t, "root.MustChangePassword", root.MustChangePassword, true)
	ok, err := apihttp.VerifyPassword(db.SeedRootPassword, root.PasswordHash.String)
	check(t, "VerifyPassword(default)", err)
	eq(t, "VerifyPassword(default)", ok, true)
}

// newSeedEmptyDB returns a database initialised by the real embedded migrations
// — an empty volume on first start — plus its generated queries handle.
func newSeedEmptyDB(t *testing.T) (*sql.DB, *db.Queries) {
	t.Helper()
	handle, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "seed.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	handle.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = handle.Close() })

	if _, err := db.ApplyMigrations(context.Background(), handle); err != nil {
		t.Fatalf("ApplyMigrations: %v", err)
	}
	return handle, db.New(handle)
}

func countSeedUsers(t *testing.T, queries *db.Queries) int64 {
	t.Helper()
	count, err := queries.CountUsers(context.Background(), db.CountUsersParams{
		IncludeDeleted: true,
		Keyword:        "",
	})
	check(t, "CountUsers", err)
	return count
}
