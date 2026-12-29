package realtime

// Handshake authentication tests for DBAuthenticator: the four documented
// rejection paths of apps/api/src/realtime/ws-server.ts:57-84, driven through a
// fake directory so no database is required.

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/coder/websocket"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

type fakeDirectory struct {
	user    db.User
	userErr error

	channel    db.Channel
	channelErr error

	gotChannelParams db.GetChannelByOwnerAndNameParams
}

func (f *fakeDirectory) GetActiveUserByUsername(_ context.Context, username string) (db.User, error) {
	if f.userErr != nil {
		return db.User{}, f.userErr
	}
	if f.user.Username != username {
		return db.User{}, sql.ErrNoRows
	}
	return f.user, nil
}

func (f *fakeDirectory) GetChannelByOwnerAndName(_ context.Context, arg db.GetChannelByOwnerAndNameParams) (db.Channel, error) {
	f.gotChannelParams = arg
	if f.channelErr != nil {
		return db.Channel{}, f.channelErr
	}
	return f.channel, nil
}

func requireWSAuthError(t *testing.T, err error, code websocket.StatusCode, message string) {
	t.Helper()
	var rejected *WSAuthError
	if !errors.As(err, &rejected) {
		t.Fatalf("error = %v, want *WSAuthError", err)
	}
	if rejected.Code != code {
		t.Fatalf("close code = %d, want %d", rejected.Code, code)
	}
	if rejected.Message != message {
		t.Fatalf("close message = %q, want %q", rejected.Message, message)
	}
}

func TestRealtimeAuthenticatorHandshake(t *testing.T) {
	dir := &fakeDirectory{
		user:    db.User{ID: 42, Username: "alice", Status: "active"},
		channel: db.Channel{ID: 7, OwnerId: 42, Name: "my-chan", Type: "client", Config: `{"secret":"s3cret"}`},
	}
	auth := NewDBAuthenticator(dir, nil)

	userID, err := auth.Authenticate(context.Background(), "alice", "my-chan", "s3cret")
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if userID != 42 {
		t.Fatalf("userID = %d, want 42", userID)
	}
	// The channel lookup is scoped to the resolved owner (ws-server.ts:66-68).
	if dir.gotChannelParams.OwnerID != 42 || dir.gotChannelParams.Name != "my-chan" {
		t.Fatalf("channel lookup = %+v, want owner 42 / name my-chan", dir.gotChannelParams)
	}
}

func TestRealtimeAuthenticatorUnknownUser(t *testing.T) {
	dir := &fakeDirectory{user: db.User{ID: 42, Username: "alice"}}
	_, err := NewDBAuthenticator(dir, nil).Authenticate(context.Background(), "bob", "my-chan", "s")
	requireWSAuthError(t, err, closeCodeUserNotFound, MsgUserNotFound)
}

func TestRealtimeAuthenticatorDisabledUserTreatedAsMissing(t *testing.T) {
	// The query filters status = 'active' (ws-server.ts:61-64), so a disabled
	// account surfaces as ErrNoRows.
	dir := &fakeDirectory{userErr: sql.ErrNoRows}
	_, err := NewDBAuthenticator(dir, nil).Authenticate(context.Background(), "alice", "my-chan", "s")
	requireWSAuthError(t, err, closeCodeUserNotFound, MsgUserNotFound)
}

func TestRealtimeAuthenticatorMissingChannel(t *testing.T) {
	dir := &fakeDirectory{
		user:       db.User{ID: 42, Username: "alice"},
		channelErr: sql.ErrNoRows,
	}
	_, err := NewDBAuthenticator(dir, nil).Authenticate(context.Background(), "alice", "my-chan", "s")
	requireWSAuthError(t, err, closeCodeChannelDenied, MsgChannelNotFound)
}

func TestRealtimeAuthenticatorWrongChannelType(t *testing.T) {
	for _, channelType := range []string{"telegram", "webhook", ""} {
		dir := &fakeDirectory{
			user:    db.User{ID: 42, Username: "alice"},
			channel: db.Channel{ID: 7, OwnerId: 42, Name: "my-chan", Type: channelType, Config: `{"secret":"s3cret"}`},
		}
		_, err := NewDBAuthenticator(dir, nil).Authenticate(context.Background(), "alice", "my-chan", "s3cret")
		requireWSAuthError(t, err, closeCodeChannelDenied, MsgChannelNotFound)
	}
}

func TestRealtimeAuthenticatorBadSecret(t *testing.T) {
	dir := &fakeDirectory{
		user:    db.User{ID: 42, Username: "alice"},
		channel: db.Channel{ID: 7, OwnerId: 42, Name: "my-chan", Type: "client", Config: `{"secret":"s3cret"}`},
	}
	auth := NewDBAuthenticator(dir, nil)
	for _, secret := range []string{"", "wrong", "s3cret "} {
		_, err := auth.Authenticate(context.Background(), "alice", "my-chan", secret)
		requireWSAuthError(t, err, closeCodeChannelDenied, MsgBadSecret)
	}
}

func TestRealtimeAuthenticatorEmptyStoredSecret(t *testing.T) {
	// No secret configured, or a config document without one: the stored value
	// is empty and never matches (ws-server.ts:77-84).
	for _, config := range []string{"", "{}", `{"secret":""}`, "not json"} {
		dir := &fakeDirectory{
			user:    db.User{ID: 42, Username: "alice"},
			channel: db.Channel{ID: 7, OwnerId: 42, Name: "my-chan", Type: "client", Config: config},
		}
		_, err := NewDBAuthenticator(dir, nil).Authenticate(context.Background(), "alice", "my-chan", "")
		requireWSAuthError(t, err, closeCodeChannelDenied, MsgBadSecret)
	}
}

func TestRealtimeAuthenticatorEncryptedSecret(t *testing.T) {
	dir := &fakeDirectory{
		user:    db.User{ID: 42, Username: "alice"},
		channel: db.Channel{ID: 7, OwnerId: 42, Name: "my-chan", Type: "client", Config: `{"secret":"enc:ZmFrZQ=="}`},
	}
	decrypt := func(ciphertext string) (string, error) {
		if ciphertext != "ZmFrZQ==" {
			t.Fatalf("decrypt got %q, want the part after enc:", ciphertext)
		}
		return "plain-secret", nil
	}
	if _, err := NewDBAuthenticator(dir, decrypt).Authenticate(context.Background(), "alice", "my-chan", "plain-secret"); err != nil {
		t.Fatalf("Authenticate with encrypted secret: %v", err)
	}

	// A corrupt ciphertext is the same observable outcome as a wrong secret:
	// Node's decrypt() returns null (crypto.ts:36-53).
	failing := func(string) (string, error) { return "", errors.New("bad ciphertext") }
	_, err := NewDBAuthenticator(dir, failing).Authenticate(context.Background(), "alice", "my-chan", "plain-secret")
	requireWSAuthError(t, err, closeCodeChannelDenied, MsgBadSecret)
}

func TestRealtimeAuthenticatorDatabaseFailureIsInternal(t *testing.T) {
	// A real database error is not a credential rejection: it must not be
	// reported as 4401/4403.
	dir := &fakeDirectory{userErr: errors.New("disk I/O error")}
	_, err := NewDBAuthenticator(dir, nil).Authenticate(context.Background(), "alice", "my-chan", "s")
	if err == nil {
		t.Fatal("Authenticate = nil, want the database error")
	}
	var rejected *WSAuthError
	if errors.As(err, &rejected) {
		t.Fatalf("database failure mapped to a close rejection: %+v", rejected)
	}
}
