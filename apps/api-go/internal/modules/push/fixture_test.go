package push

// Test fixtures shared by the push package tests.
//
// The database is built from internal/db/schema.sql — the authoritative DDL
// (stage 1 / T1.1) — executed into a throwaway file under t.TempDir(). Nothing
// depends on /tmp/np-baseline.db, so the suite is hermetic: no ordering
// assumptions between packages, no state left behind.
//
// Adapters are stubs: this package's job is fan-out, persistence and event
// emission, and every assertion about *what an adapter does* belongs to the
// adapter's own tests (email_test.go). A stub keeps the two concerns apart and
// lets each test pin one outcome per channel.

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sync"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// schemaPath is internal/db/schema.sql relative to this package.
const schemaPath = "../../db/schema.sql"

// testNow is the timestamp every fixture row uses. Prisma stores DATETIME as
// INTEGER milliseconds, and the tests assert on exact values, so pinning it
// keeps the expectations readable.
const testNow int64 = 1_764_000_000_000

// testDB opens the schema in a fresh file database.
func testDB(t *testing.T) *sql.DB {
	t.Helper()
	ddl, err := os.ReadFile(filepath.Clean(schemaPath))
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	handle, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "push.db"))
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

// identityDecrypt stands in for internal/http.Decrypt. The fixtures store the
// plaintext token as its own ciphertext, so the identity function keeps the
// tests independent of the real key.
func identityDecrypt(ciphertext string) (string, error) { return ciphertext, nil }

// userSpec describes a User row. Zero values follow the Prisma defaults.
type userSpec struct {
	username             string
	status               string
	accessToken          *string
	defaultChannel       *string
	allowSendEmailOthers bool
	allowSaveMessage     bool
}

// insertUser writes one User row and returns its id.
func insertUser(t *testing.T, handle *sql.DB, spec userSpec) int64 {
	t.Helper()
	status := spec.status
	if status == "" {
		status = "active"
	}
	result, err := handle.ExecContext(context.Background(), `
		INSERT INTO "User"
			(username, displayName, role, status, accessToken, defaultChannel,
			 mustChangePassword, allowSendEmailToOthers, allowSaveMessage, createdAt)
		VALUES (?, ?, 'user', ?, ?, ?, 0, ?, ?, ?)`,
		spec.username, spec.username, status, spec.accessToken, spec.defaultChannel,
		spec.allowSendEmailOthers, spec.allowSaveMessage, testNow)
	if err != nil {
		t.Fatalf("insert user %q: %v", spec.username, err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		t.Fatalf("user id: %v", err)
	}
	return id
}

// insertUserNamed inserts a user whose default channel is channelName. Most
// pushes in these tests omit `channel`, so the user profile decides where the
// message goes — that is also the Node default-resolution path (push-email case
// "default channel resolution").
func insertUserNamed(t *testing.T, handle *sql.DB, channelName string, spec userSpec) int64 {
	t.Helper()
	spec.defaultChannel = strPtr(channelName)
	return insertUser(t, handle, spec)
}

// channelSpec describes a Channel row.
type channelSpec struct {
	ownerID     int64
	name        string
	channelType string
	enabled     bool
	config      string
	accessToken *string
}

// insertChannel writes one Channel row and returns its id.
func insertChannel(t *testing.T, handle *sql.DB, spec channelSpec) int64 {
	t.Helper()
	config := spec.config
	if config == "" {
		config = "{}"
	}
	result, err := handle.ExecContext(context.Background(), `
		INSERT INTO "Channel"
			(ownerId, name, type, enabled, config, accessToken, createdAt)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		spec.ownerID, spec.name, spec.channelType, spec.enabled, config, spec.accessToken, testNow)
	if err != nil {
		t.Fatalf("insert channel %q: %v", spec.name, err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		t.Fatalf("channel id: %v", err)
	}
	return id
}

// recordedEvent is one BroadcastTo call.
type recordedEvent struct {
	userID int64
	event  string
	data   any
}

// recorder is a Broadcaster that keeps every event for assertions.
type recorder struct {
	mu     sync.Mutex
	events []recordedEvent
}

// BroadcastTo implements Broadcaster.
func (r *recorder) BroadcastTo(userID int64, event string, data any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, recordedEvent{userID: userID, event: event, data: data})
}

// of returns the payloads of every event with the given name, in order.
func (r *recorder) of(event string) []any {
	r.mu.Lock()
	defer r.mu.Unlock()
	var payloads []any
	for _, recorded := range r.events {
		if recorded.event == event {
			payloads = append(payloads, recorded.data)
		}
	}
	return payloads
}

// stubAdapter is a channels.Adapter with a fixed result.
type stubAdapter struct {
	channelType string
	result      channels.Result

	mu    sync.Mutex
	calls []channels.Message
	// configs keeps the decrypted config each Send received.
	configs []map[string]string
	// contexts keeps the SendContext each Send received.
	contexts []channels.SendContext
}

// Type implements channels.Adapter.
func (s *stubAdapter) Type() string { return s.channelType }

// Send implements channels.Adapter.
func (s *stubAdapter) Send(_ context.Context, cfg map[string]string, msg channels.Message, sc channels.SendContext) channels.Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, msg)
	s.configs = append(s.configs, cfg)
	s.contexts = append(s.contexts, sc)
	return s.result
}

// callCount returns how many times Send ran.
func (s *stubAdapter) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

// successResult is the result a stub returns when it pretends to deliver.
func successResult() channels.Result { return channels.Result{Success: true} }

// failureResult is the result a stub returns when delivery fails.
func failureResult(message string) channels.Result {
	return channels.Result{Success: false, Message: message}
}

// fixture bundles the database, the event recorder and the service under test.
type fixture struct {
	handle   *sql.DB
	queries  *db.Queries
	events   *recorder
	registry channels.MapRegistry
	service  *Service
	// limiters records the user ids that hit the email-to-others bucket.
	limitedUsers []int64
	// limitRetryAfter is what the injected limiter reports when limited.
	limitRetryAfter int
	// limitActive turns the injected limiter on.
	limitActive bool
}

// newFixture builds a service over a fresh database with a stub adapter per
// channel type passed in.
func newFixture(t *testing.T, adapters ...channels.Adapter) *fixture {
	t.Helper()
	handle := testDB(t)
	registry := channels.MapRegistry{channels.TypeNone: NoneAdapter{}}
	for _, adapter := range adapters {
		registry[adapter.Type()] = adapter
	}
	fix := &fixture{
		handle:   handle,
		queries:  db.New(handle),
		events:   &recorder{},
		registry: registry,
	}
	delivery := NewDelivery(handle, registry, identityDecrypt).WithBroadcaster(fix.events)
	fix.service = New(handle, Config{
		Decrypt:  identityDecrypt,
		Registry: registry,
		ConsumeEmailOthers: func(userID int64) (int, bool) {
			// Record every consumption, so a test can tell "bucket not touched"
			// from "bucket touched but not exhausted".
			fix.limitedUsers = append(fix.limitedUsers, userID)
			if !fix.limitActive {
				return 0, false
			}
			return fix.limitRetryAfter, true
		},
	}).WithDelivery(delivery)
	return fix
}

// delivery exposes the configured delivery core.
func (f *fixture) delivery() *DeliveryService { return f.service.Delivery() }

// messages returns every Message row, oldest first.
//
// Raw SQL rather than the generated ListMessages, whose filters would need a
// dozen zero-value params to express "no filter".
func (f *fixture) messages(t *testing.T) []db.Message {
	t.Helper()
	rows, err := f.handle.QueryContext(context.Background(), `
		SELECT id, ownerId, uuid, title, description, content, url, channelName,
		       channelType, "to", renderMode, status, channelId, createdAt
		FROM "Message" ORDER BY id ASC`)
	if err != nil {
		t.Fatalf("select messages: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []db.Message
	for rows.Next() {
		var row db.Message
		if err := rows.Scan(&row.ID, &row.OwnerId, &row.Uuid, &row.Title, &row.Description,
			&row.Content, &row.Url, &row.ChannelName, &row.ChannelType, &row.To,
			&row.RenderMode, &row.Status, &row.ChannelId, &row.CreatedAt); err != nil {
			t.Fatalf("scan message: %v", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate messages: %v", err)
	}
	return out
}

// deliveries returns the MessageDelivery rows of one message.
func (f *fixture) deliveries(t *testing.T, messageID int64) []db.MessageDelivery {
	t.Helper()
	rows, err := f.queries.ListDeliveriesByMessageID(context.Background(), messageID)
	if err != nil {
		t.Fatalf("ListDeliveriesByMessageID: %v", err)
	}
	return rows
}

// countMessages returns the number of Message rows in the database.
func (f *fixture) countMessages(t *testing.T) int {
	t.Helper()
	var count int
	if err := f.handle.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM "Message"`).Scan(&count); err != nil {
		t.Fatalf("count messages: %v", err)
	}
	return count
}

// setOption upserts one Option row.
func (f *fixture) setOption(t *testing.T, key, value string) {
	t.Helper()
	if err := f.queries.UpsertOption(context.Background(), db.UpsertOptionParams{Key: key, Value: value}); err != nil {
		t.Fatalf("UpsertOption %q: %v", key, err)
	}
}

// strPtr is a convenience for the *string params.
func strPtr(value string) *string { return &value }

// mustError asserts the call failed with the expected code, message and status.
func mustError(t *testing.T, err error, code, message string, status int) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected %s error, got nil", code)
	}
	business, ok := AsError(err)
	if !ok {
		t.Fatalf("expected *push.Error, got %T: %v", err, err)
	}
	if business.Code != code {
		t.Errorf("code = %q, want %q", business.Code, code)
	}
	if message != "" && business.Message != message {
		t.Errorf("message = %q, want %q", business.Message, message)
	}
	if business.Status != status {
		t.Errorf("status = %d, want %d", business.Status, status)
	}
}
