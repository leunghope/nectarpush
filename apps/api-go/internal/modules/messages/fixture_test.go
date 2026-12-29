package messages

// Test fixtures for the messages module.
//
// The database is built from internal/db/schema.sql (the authoritative DDL from
// stage 1 / T1.1) into a throwaway file under t.TempDir(), so the suite is
// hermetic and never touches /tmp/np-seed.db.
//
// Delivery is exercised through stub adapters: the module's job is the HTTP
// contract, ownership and the MessageDelivery row lifecycle it owns during a
// retry. What a real adapter does with a payload belongs to the adapter tests
// (internal/modules/push/email_test.go).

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
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/push"
)

// schemaPath is internal/db/schema.sql relative to this package.
const schemaPath = "../../db/schema.sql"

// testNow is the timestamp every fixture row uses. Prisma stores DATETIME as
// INTEGER milliseconds, so pinning it keeps the expectations readable.
const testNow int64 = 1_764_000_000_000

// testDB applies schema.sql to a fresh file database.
func testDB(t *testing.T) *sql.DB {
	t.Helper()
	ddl, err := os.ReadFile(filepath.Clean(schemaPath))
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	handle, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	handle.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = handle.Close() })
	if _, err := handle.ExecContext(context.Background(), string(ddl)); err != nil {
		t.Fatalf("apply schema: %v", err)
	}
	// Production enables the pragma per connection (internal/db/migrate.go:458).
	// Delete and clear-all rely on ON DELETE CASCADE for the delivery rows.
	if _, err := handle.ExecContext(context.Background(), "PRAGMA foreign_keys=ON"); err != nil {
		t.Fatalf("enable foreign_keys: %v", err)
	}
	return handle
}

// identityDecrypt stands in for internal/http.Decrypt: fixtures store the
// plaintext JSON as its own ciphertext, keeping the tests key-independent.
func identityDecrypt(ciphertext string) (string, error) { return ciphertext, nil }

// stubAdapter is a channels.Adapter with a fixed result that records its calls.
type stubAdapter struct {
	channelType string
	result      channels.Result

	mu       sync.Mutex
	calls    []channels.Message
	contexts []channels.SendContext
}

// Type implements channels.Adapter.
func (s *stubAdapter) Type() string { return s.channelType }

// Send implements channels.Adapter.
func (s *stubAdapter) Send(_ context.Context, _ map[string]string, msg channels.Message, sc channels.SendContext) channels.Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, msg)
	s.contexts = append(s.contexts, sc)
	return s.result
}

// successResult is what a stub returns when it pretends to deliver.
func successResult() channels.Result { return channels.Result{Success: true} }

// recordedEvent is one Broadcaster call.
type recordedEvent struct {
	userID int64
	event  string
	data   any
}

// recorder keeps every emitted event for assertions.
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

// userSpec describes a User row. Zero values follow the Prisma defaults.
type userSpec struct {
	username             string
	role                 string
	status               string
	allowSendEmailOthers bool
	allowSaveMessage     bool
}

// channelSpec describes a Channel row.
type channelSpec struct {
	ownerID     int64
	name        string
	channelType string
	enabled     bool
	config      string
}

// messageSpec describes a Message row written directly by a test (the retry
// fixtures need rows in states the send pipeline cannot produce on demand).
type messageSpec struct {
	ownerID     int64
	uuid        string
	title       *string
	description *string
	content     *string
	url         *string
	channelName string
	channelType string
	to          *string
	renderMode  string
	status      string
	channelID   *int64
	createdAt   int64
}

// deliverySpec describes a MessageDelivery row.
type deliverySpec struct {
	messageID   int64
	channelID   *int64
	channelName string
	status      string
	latencyMS   *int64
	failure     *string
	createdAt   int64
}

// fixture bundles the database, the event recorder and the service under test.
type fixture struct {
	handle   *sql.DB
	queries  *db.Queries
	events   *recorder
	registry channels.MapRegistry
	service  *Service
}

// newFixture builds a service over a fresh database whose registry holds the
// none adapter plus every adapter passed in.
func newFixture(t *testing.T, adapters ...channels.Adapter) *fixture {
	t.Helper()
	handle := testDB(t)
	registry := channels.MapRegistry{channels.TypeNone: push.NoneAdapter{}}
	for _, adapter := range adapters {
		registry[adapter.Type()] = adapter
	}
	fix := &fixture{
		handle:   handle,
		queries:  db.New(handle),
		events:   &recorder{},
		registry: registry,
	}
	fix.service = New(handle, Config{
		Decrypt:  identityDecrypt,
		Registry: registry,
	}).WithBroadcaster(fix.events)
	return fix
}

// insertUser writes one User row and returns its id.
func (f *fixture) insertUser(t *testing.T, spec userSpec) int64 {
	t.Helper()
	role := spec.role
	if role == "" {
		role = "user"
	}
	status := spec.status
	if status == "" {
		status = "active"
	}
	result, err := f.handle.ExecContext(context.Background(), `
		INSERT INTO "User"
			(username, displayName, role, status, mustChangePassword,
			 allowSendEmailToOthers, allowSaveMessage, createdAt)
		VALUES (?, ?, ?, ?, 0, ?, ?, ?)`,
		spec.username, spec.username, role, status,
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

// insertChannel writes one Channel row and returns its id.
func (f *fixture) insertChannel(t *testing.T, spec channelSpec) int64 {
	t.Helper()
	config := spec.config
	if config == "" {
		config = "{}"
	}
	result, err := f.handle.ExecContext(context.Background(), `
		INSERT INTO "Channel"
			(ownerId, name, type, enabled, config, createdAt)
		VALUES (?, ?, ?, ?, ?, ?)`,
		spec.ownerID, spec.name, spec.channelType, spec.enabled, config, testNow)
	if err != nil {
		t.Fatalf("insert channel %q: %v", spec.name, err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		t.Fatalf("channel id: %v", err)
	}
	return id
}

// insertMessage writes one Message row and returns its id.
func (f *fixture) insertMessage(t *testing.T, spec messageSpec) int64 {
	t.Helper()
	renderMode := spec.renderMode
	if renderMode == "" {
		renderMode = channels.RenderMarkdown
	}
	status := spec.status
	if status == "" {
		status = "pending"
	}
	createdAt := spec.createdAt
	if createdAt == 0 {
		createdAt = testNow
	}
	result, err := f.handle.ExecContext(context.Background(), `
		INSERT INTO "Message"
			(ownerId, uuid, title, description, content, url, channelName,
			 channelType, "to", renderMode, status, channelId, createdAt)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		spec.ownerID, spec.uuid, nullable(spec.title), nullable(spec.description),
		nullable(spec.content), nullable(spec.url), spec.channelName, spec.channelType,
		nullable(spec.to), renderMode, status, nullableID(spec.channelID), createdAt)
	if err != nil {
		t.Fatalf("insert message %q: %v", spec.uuid, err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		t.Fatalf("message id: %v", err)
	}
	return id
}

// insertDelivery writes one MessageDelivery row and returns its id.
func (f *fixture) insertDelivery(t *testing.T, spec deliverySpec) int64 {
	t.Helper()
	status := spec.status
	if status == "" {
		status = "pending"
	}
	createdAt := spec.createdAt
	if createdAt == 0 {
		createdAt = testNow
	}
	result, err := f.handle.ExecContext(context.Background(), `
		INSERT INTO "MessageDelivery"
			(messageId, channelId, channelName, status, latencyMs, error, createdAt)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		spec.messageID, nullableID(spec.channelID), spec.channelName, status,
		nullableID(spec.latencyMS), nullable(spec.failure), createdAt)
	if err != nil {
		t.Fatalf("insert delivery: %v", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		t.Fatalf("delivery id: %v", err)
	}
	return id
}

// countMessages returns the number of Message rows.
func (f *fixture) countMessages(t *testing.T) int {
	t.Helper()
	var count int
	if err := f.handle.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM "Message"`).Scan(&count); err != nil {
		t.Fatalf("count messages: %v", err)
	}
	return count
}

// countDeliveries returns the number of MessageDelivery rows.
func (f *fixture) countDeliveries(t *testing.T) int {
	t.Helper()
	var count int
	if err := f.handle.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM "MessageDelivery"`).Scan(&count); err != nil {
		t.Fatalf("count deliveries: %v", err)
	}
	return count
}

// deliveryRow loads one MessageDelivery row.
func (f *fixture) deliveryRow(t *testing.T, id int64) db.MessageDelivery {
	t.Helper()
	rows, err := f.handle.QueryContext(context.Background(), `
		SELECT id, messageId, channelId, channelName, status, latencyMs, error, createdAt
		FROM "MessageDelivery" WHERE id = ?`, id)
	if err != nil {
		t.Fatalf("load delivery %d: %v", id, err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		t.Fatalf("delivery %d not found", id)
	}
	var row db.MessageDelivery
	if err := rows.Scan(&row.ID, &row.MessageId, &row.ChannelId, &row.ChannelName,
		&row.Status, &row.LatencyMs, &row.Error, &row.CreatedAt); err != nil {
		t.Fatalf("scan delivery %d: %v", id, err)
	}
	return row
}

// messageRow loads one Message row.
func (f *fixture) messageRow(t *testing.T, id int64) db.Message {
	t.Helper()
	var row db.Message
	err := f.handle.QueryRowContext(context.Background(), `
		SELECT id, ownerId, uuid, title, description, content, url, channelName,
		       channelType, "to", renderMode, status, channelId, createdAt
		FROM "Message" WHERE id = ?`, id).Scan(
		&row.ID, &row.OwnerId, &row.Uuid, &row.Title, &row.Description, &row.Content,
		&row.Url, &row.ChannelName, &row.ChannelType, &row.To, &row.RenderMode,
		&row.Status, &row.ChannelId, &row.CreatedAt)
	if err != nil {
		t.Fatalf("load message %d: %v", id, err)
	}
	return row
}

// strPtr is a convenience for the *string params.
func strPtr(value string) *string { return &value }

// intPtr is a convenience for the *int64 params.
func intPtr(value int64) *int64 { return &value }

// intPtrNarrow narrows an int64 pointer for the *int view fields.
func intPtrNarrow(value int64) *int {
	narrow := int(value)
	return &narrow
}

// nullable converts a *string into the driver's NULL-able value.
func nullable(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

// nullableID converts a *int64 into the driver's NULL-able value.
func nullableID(value *int64) any {
	if value == nil {
		return nil
	}
	return *value
}

// mustError asserts the call failed with the expected code, message and status.
func mustError(t *testing.T, err error, code, message string, status int) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected %s error, got nil", code)
	}
	business, ok := AsError(err)
	if !ok {
		t.Fatalf("expected *messages.Error, got %T: %v", err, err)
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
