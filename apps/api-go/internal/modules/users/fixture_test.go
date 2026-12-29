package users

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// schemaPath is the authoritative DDL copied from the Prisma migrations; every
// test run builds a throwaway database from it.
const schemaPath = "../../db/schema.sql"

// testNow is a fixed clock (2025-11-24T16:00:00Z) so assertions on timestamps
// are exact instead of flaky.
const testNow int64 = 1_764_000_000_000

// testDB creates an isolated SQLite database from schema.sql.
func testDB(t *testing.T) *sql.DB {
	t.Helper()
	ddl, err := os.ReadFile(filepath.Clean(schemaPath))
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	handle, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "users.db")+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	handle.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = handle.Close() })
	if _, err := handle.ExecContext(context.Background(), string(ddl)); err != nil {
		t.Fatalf("apply schema: %v", err)
	}
	return handle
}

// newService builds a Service with a fixed clock and an inert hasher.
func newService(t *testing.T, handle *sql.DB) *Service {
	t.Helper()
	return New(handle, Config{
		HashPassword: func(plain string) (string, error) { return "hash:" + plain, nil },
		Now:          func() time.Time { return time.UnixMilli(testNow) },
	})
}

// userSeed describes one inserted User row.
type userSeed struct {
	Username           string
	DisplayName        string
	Role               string
	Status             string
	PasswordHash       *string
	MustChangePassword bool
	DeletedAt          *int64
	CreatedAt          int64
}

// insertUser inserts a row and returns its id.
func insertUser(t *testing.T, handle *sql.DB, seed userSeed) int64 {
	t.Helper()
	if seed.DisplayName == "" {
		seed.DisplayName = seed.Username
	}
	if seed.Role == "" {
		seed.Role = "user"
	}
	if seed.Status == "" {
		seed.Status = "active"
	}
	if seed.CreatedAt == 0 {
		seed.CreatedAt = testNow
	}
	result, err := handle.ExecContext(context.Background(),
		`INSERT INTO "User" ("username","displayName","passwordHash","role","status",
		 "mustChangePassword","allowSendEmailToOthers","allowSaveMessage","deletedAt","createdAt")
		 VALUES (?,?,?,?,?,?,0,1,?,?)`,
		seed.Username, seed.DisplayName, seed.PasswordHash, seed.Role, seed.Status,
		seed.MustChangePassword, seed.DeletedAt, seed.CreatedAt)
	if err != nil {
		t.Fatalf("insert user %q: %v", seed.Username, err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		t.Fatalf("last insert id: %v", err)
	}
	return id
}

// insertOAuthBinding binds one provider account to a user.
func insertOAuthBinding(t *testing.T, handle *sql.DB, userID int64, provider, oauthID string) {
	t.Helper()
	if _, err := handle.ExecContext(context.Background(),
		`INSERT INTO "OAuthBinding" ("userId","provider","oauthId","createdAt") VALUES (?,?,?,?)`,
		userID, provider, oauthID, testNow); err != nil {
		t.Fatalf("insert oauth binding: %v", err)
	}
}

// loadUser re-reads a user row by id.
func loadUser(t *testing.T, handle *sql.DB, id int64) db.User {
	t.Helper()
	row, err := db.New(handle).GetUserByID(context.Background(), id)
	if err != nil {
		t.Fatalf("load user %d: %v", id, err)
	}
	return row
}

// expectedError asserts err is a business error with the wanted code and
// message and returns it.
func expectedError(t *testing.T, err error, code, message string) *Error {
	t.Helper()
	business, ok := AsError(err)
	if !ok {
		t.Fatalf("expected business error %s, got %v", code, err)
	}
	if business.Code != code {
		t.Fatalf("code: got %s want %s (message %q)", business.Code, code, business.Message)
	}
	if message != "" && business.Message != message {
		t.Fatalf("message: got %q want %q", business.Message, message)
	}
	return business
}

// strPtr is a convenience for optional-string inputs.
func strPtr(value string) *string { return &value }

// strNull builds a present nullable text column.
func strNull(value string) sql.NullString { return sql.NullString{String: value, Valid: true} }

// nullInt builds a present nullable integer column.
func nullInt(value int64) sql.NullInt64 { return sql.NullInt64{Int64: value, Valid: true} }
