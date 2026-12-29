package channels

// Test fixtures shared by the channels package tests.
//
// The database is built from internal/db/schema.sql — the authoritative DDL
// (stage 1 / T1.1) — executed into a throwaway file under t.TempDir(). Nothing
// depends on /tmp/np-baseline.db, so the suite is hermetic.
//
// Crypto is the identity function: "sealing" returns the plaintext, so the
// stored config still shows the documented 'enc:' prefix (encryptConfig adds it,
// decryptConfig strips it) while the assertions stay readable and independent of
// ENCRYPTION_KEY. That the real AES-GCM round-trip works is internal/http's
// TestEncryptDecrypt, not this package's business.

import (
	"context"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	corechannels "github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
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
	handle, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "channels.db"))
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

// hexDecrypt stands in for internal/http.Decrypt. Test crypto is a hex
// round-trip rather than the identity function so the stored row never contains
// the plaintext: an accidental "sealed" value leaking a secret in clear must
// fail the assertions below, and the identity function would hide that.
func hexDecrypt(ciphertext string) (string, error) {
	raw, err := hex.DecodeString(ciphertext)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// hexEncrypt stands in for internal/http.Encrypt.
func hexEncrypt(plaintext string) (string, error) {
	return hex.EncodeToString([]byte(plaintext)), nil
}

// insertUser writes one User row and returns its id.
func insertUser(t *testing.T, handle *sql.DB, username string) int64 {
	t.Helper()
	result, err := handle.ExecContext(context.Background(), `
		INSERT INTO "User"
			(username, displayName, role, status, mustChangePassword, createdAt)
		VALUES (?, ?, 'user', 'active', 0, ?)`,
		username, username, testNow)
	if err != nil {
		t.Fatalf("insert user %q: %v", username, err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		t.Fatalf("user id: %v", err)
	}
	return id
}

// insertChannel writes one Channel row and returns its id.
func insertChannel(t *testing.T, handle *sql.DB, ownerID int64, name, channelType, config string, enabled bool) int64 {
	t.Helper()
	if config == "" {
		config = "{}"
	}
	result, err := handle.ExecContext(context.Background(), `
		INSERT INTO "Channel" (ownerId, name, type, enabled, config, createdAt)
		VALUES (?, ?, ?, ?, ?, ?)`,
		ownerID, name, channelType, enabled, config, testNow)
	if err != nil {
		t.Fatalf("insert channel %q: %v", name, err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		t.Fatalf("channel id: %v", err)
	}
	return id
}

// stubAdapter is a channels.Adapter with a fixed result.
type stubAdapter struct {
	channelType string
	result      corechannels.Result
	messages    []corechannels.Message
	configs     []map[string]string
	contexts    []corechannels.SendContext
}

// Type implements channels.Adapter.
func (s *stubAdapter) Type() string { return s.channelType }

// Send implements channels.Adapter and records what it received.
func (s *stubAdapter) Send(_ context.Context, cfg map[string]string, msg corechannels.Message, sc corechannels.SendContext) corechannels.Result {
	s.messages = append(s.messages, msg)
	s.configs = append(s.configs, cfg)
	s.contexts = append(s.contexts, sc)
	return s.result
}

// newService builds the service under test. The registry is a stub map so each
// test picks the adapters it needs; nil means "no adapter known", which is how
// the unsupported-type branches of /test are exercised.
func newService(t *testing.T, handle *sql.DB, adapters ...corechannels.Adapter) *Service {
	t.Helper()
	registry := corechannels.MapRegistry{}
	for _, adapter := range adapters {
		registry[adapter.Type()] = adapter
	}
	service := New(handle, Config{
		Registry: registry,
		Decrypt:  hexDecrypt,
		Encrypt:  hexEncrypt,
	})
	service.now = func() time.Time { return time.UnixMilli(testNow) }
	return service
}

// noneAdapter mimics apps/api/src/channels/none/none.adapter.ts: validation
// always passes and sending reports that the message was only persisted.
type noneAdapter struct{}

// Type implements channels.Adapter.
func (noneAdapter) Type() string { return "none" }

// Send implements channels.Adapter.
func (noneAdapter) Send(context.Context, map[string]string, corechannels.Message, corechannels.SendContext) corechannels.Result {
	return corechannels.Result{Success: true, Message: "已入库（不推送）"}
}

// channelRow reads one Channel row straight from the database, so assertions can
// inspect the stored (encrypted) config instead of the masked view.
func channelRow(t *testing.T, handle *sql.DB, id int64) db.Channel {
	t.Helper()
	var out db.Channel
	err := handle.QueryRowContext(context.Background(), `
		SELECT id, ownerId, name, type, description, enabled, config, accessToken, createdAt
		FROM "Channel" WHERE id = ?`, id).
		Scan(&out.ID, &out.OwnerId, &out.Name, &out.Type, &out.Description, &out.Enabled, &out.Config, &out.AccessToken, &out.CreatedAt)
	if err != nil {
		t.Fatalf("read channel %d: %v", id, err)
	}
	return out
}

// fieldError returns the message for key in a validation error's details.
func fieldError(t *testing.T, err error, key string) string {
	t.Helper()
	channelErr, ok := AsError(err)
	if !ok {
		t.Fatalf("expected *Error, got %T (%v)", err, err)
	}
	switch details := channelErr.Details.(type) {
	case map[string]string:
		if message, ok := details[key]; ok {
			return message
		}
	case []FieldError:
		for _, item := range details {
			if item.Key == key {
				return item.Message
			}
		}
	}
	t.Fatalf("no field error for %q in %+v", key, channelErr.Details)
	return ""
}

// expectedCode asserts the error carries the given contract code.
func expectedCode(t *testing.T, err error, code string) {
	t.Helper()
	channelErr, ok := AsError(err)
	if !ok {
		t.Fatalf("expected *Error, got %T (%v)", err, err)
	}
	if channelErr.Code != code {
		t.Fatalf("expected code %s, got %s (%s)", code, channelErr.Code, channelErr.Message)
	}
}
