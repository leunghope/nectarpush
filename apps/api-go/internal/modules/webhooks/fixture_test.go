package webhooks

// Fixtures shared by the webhooks package tests.
//
// The database is built from internal/db/schema.sql — the authoritative DDL
// (stage 1 / T1.1) — executed into a throwaway file under t.TempDir(). Nothing
// depends on /tmp/np-baseline.db or any other shared fixture, so the suite is
// hermetic.
//
// The trigger tests do NOT stub the delivery layer with an interface fake: they
// build the real push.DeliveryService over a stub channel adapter, so the
// reuse of push's target resolution, persistence and delivery rows is exercised
// rather than assumed.

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	corechannels "github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/push"
)

// schemaPath is internal/db/schema.sql relative to this package.
const schemaPath = "../../db/schema.sql"

// testNow is the timestamp every fixture row is created with, in the same
// millisecond form Prisma writes. Pinning it keeps created_at assertions exact.
const testNow int64 = 1_764_000_000_000

// testDB applies schema.sql to a fresh file database.
func testDB(t *testing.T) *sql.DB {
	t.Helper()
	ddl, err := os.ReadFile(filepath.Clean(schemaPath))
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	handle, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "webhooks.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	handle.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = handle.Close() })
	if _, err := handle.ExecContext(context.Background(), string(ddl)); err != nil {
		t.Fatalf("apply schema: %v", err)
	}
	return handle
}

// insertUser writes one active User row and returns its id.
func insertUser(t *testing.T, handle *sql.DB, username string, allowSaveMessage bool) int64 {
	t.Helper()
	result, err := handle.ExecContext(context.Background(), `
		INSERT INTO "User"
			(username, displayName, role, status, mustChangePassword,
			 allowSendEmailToOthers, allowSaveMessage, createdAt)
		VALUES (?, ?, 'user', 'active', 0, 0, ?, ?)`,
		username, username, allowSaveMessage, testNow)
	if err != nil {
		t.Fatalf("insert user %q: %v", username, err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		t.Fatalf("user id: %v", err)
	}
	return id
}

// softDeleteUser marks a user deleted, which the trigger treats as USER_NOT_FOUND
// (the owner lookup filters deletedAt IS NULL).
func softDeleteUser(t *testing.T, handle *sql.DB, id int64) {
	t.Helper()
	if _, err := handle.ExecContext(context.Background(), `UPDATE "User" SET deletedAt = ? WHERE id = ?`, testNow, id); err != nil {
		t.Fatalf("soft delete user %d: %v", id, err)
	}
}

// insertChannel writes one Channel row and returns its id.
func insertChannel(t *testing.T, handle *sql.DB, ownerID int64, name, channelType string, enabled bool) int64 {
	t.Helper()
	result, err := handle.ExecContext(context.Background(), `
		INSERT INTO "Channel" (ownerId, name, type, enabled, config, createdAt)
		VALUES (?, ?, ?, ?, '{}', ?)`,
		ownerID, name, channelType, enabled, testNow)
	if err != nil {
		t.Fatalf("insert channel %q: %v", name, err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		t.Fatalf("channel id: %v", err)
	}
	return id
}

// setChannelToken stores an encrypted-looking access token on a channel. The
// trigger must NOT enforce it (the token gate belongs to the push service), so
// tests assert the webhook still fires.
func setChannelToken(t *testing.T, handle *sql.DB, id int64, token string) {
	t.Helper()
	if _, err := handle.ExecContext(context.Background(), `UPDATE "Channel" SET accessToken = ? WHERE id = ?`, token, id); err != nil {
		t.Fatalf("set channel token %d: %v", id, err)
	}
}

// insertWebhook writes one Webhook row and returns its id.
func insertWebhook(t *testing.T, handle *sql.DB, ownerID int64, name, link, targetChannel string, enabled bool, extractRule, constructRule string) int64 {
	t.Helper()
	if extractRule == "" {
		extractRule = "{}"
	}
	if constructRule == "" {
		constructRule = "{}"
	}
	result, err := handle.ExecContext(context.Background(), `
		INSERT INTO "Webhook"
			(ownerId, name, link, targetChannel, enabled, extractRule, constructRule, createdAt)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		ownerID, name, link, targetChannel, enabled, extractRule, constructRule, testNow)
	if err != nil {
		t.Fatalf("insert webhook %q: %v", name, err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		t.Fatalf("webhook id: %v", err)
	}
	return id
}

// setOption writes one Option row (MessagePersistenceEnabled, ServerAddress).
func setOption(t *testing.T, handle *sql.DB, key, value string) {
	t.Helper()
	if _, err := handle.ExecContext(context.Background(), `
		INSERT INTO "Option" ("key", "value") VALUES (?, ?)
		ON CONFLICT("key") DO UPDATE SET "value" = excluded."value"`, key, value); err != nil {
		t.Fatalf("set option %q: %v", key, err)
	}
}

// stubAdapter is a channels.Adapter with a fixed result that records what the
// delivery layer handed it.
type stubAdapter struct {
	channelType string
	result      corechannels.Result
	messages    []corechannels.Message
	configs     []map[string]string
	contexts    []corechannels.SendContext
}

// Type implements channels.Adapter.
func (s *stubAdapter) Type() string { return s.channelType }

// Send implements channels.Adapter.
func (s *stubAdapter) Send(_ context.Context, cfg map[string]string, msg corechannels.Message, sc corechannels.SendContext) corechannels.Result {
	s.messages = append(s.messages, msg)
	s.configs = append(s.configs, cfg)
	s.contexts = append(s.contexts, sc)
	return s.result
}

// newTestService builds the service under test with the real push delivery
// layer over the given adapters.
func newTestService(t *testing.T, handle *sql.DB, adapters ...corechannels.Adapter) *Service {
	t.Helper()
	registry := corechannels.MapRegistry{}
	for _, adapter := range adapters {
		registry[adapter.Type()] = adapter
	}
	service := New(handle, Config{
		Delivery: push.NewDelivery(handle, registry, func(ciphertext string) (string, error) {
			return ciphertext, nil
		}),
		Port: "3000",
	})
	service.now = func() int64 { return testNow }
	return service
}

// expectedCode asserts the error carries the given contract code.
func expectedCode(t *testing.T, err error, code string) {
	t.Helper()
	business, ok := AsError(err)
	if !ok {
		t.Fatalf("expected *Error, got %T (%v)", err, err)
	}
	if business.Code != code {
		t.Fatalf("expected code %s, got %s (%s)", code, business.Code, business.Message)
	}
}

// countRows returns the number of rows in table, for persistence assertions.
func countRows(t *testing.T, handle *sql.DB, table string) int {
	t.Helper()
	var total int
	if err := handle.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM "`+table+`"`).Scan(&total); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return total
}
