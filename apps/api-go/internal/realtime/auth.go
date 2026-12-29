package realtime

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// DecryptFunc decrypts a stored channel credential. It is the crypto.Decrypt
// shape of apps/api-go/internal/http/crypto.go, injected instead of imported so
// the realtime package stays free of internal/http (which imports this package).
type DecryptFunc func(ciphertext string) (string, error)

// ClientDirectory is the small slice of the generated queries the handshake
// needs. It matches *db.Queries, and being an interface keeps the authenticator
// testable without SQLite.
type ClientDirectory interface {
	GetActiveUserByUsername(ctx context.Context, username string) (db.User, error)
	GetChannelByOwnerAndName(ctx context.Context, arg db.GetChannelByOwnerAndNameParams) (db.Channel, error)
}

// DBAuthenticator resolves /ws/client credentials exactly like
// apps/api/src/realtime/ws-server.ts:61-84:
//
//  1. user = findFirst({username, deletedAt: null, status: 'active'})
//     -> 4401 用户不存在或被禁用;
//  2. channel = findFirst({ownerId: user.id, name: channelName}), must exist and
//     be type === 'client' -> 4403 通道不存在或不是 client 类型;
//  3. channel.config JSON is parsed (a parse failure counts as {}), and
//     config.secret starting with "enc:" is decrypted with the channel
//     credential key; the stored value must be non-empty and equal to the
//     supplied secret -> 4403 连接密钥错误.
//
// Deliberate fidelity choice: Node's decrypt() swallows failures and returns
// null (apps/api/src/common/crypto.ts:36-53), so a corrupt ciphertext is
// indistinguishable from a wrong secret. The Go decrypt returns an error, and
// this code maps it to the empty stored secret rather than to 1011.
type DBAuthenticator struct {
	directory ClientDirectory
	decrypt   DecryptFunc
}

// NewDBAuthenticator builds the production authenticator. decrypt may be nil
// when the deployment never stored an "enc:" credential, in which case any
// encrypted secret is treated as unreadable (i.e. rejected).
func NewDBAuthenticator(directory ClientDirectory, decrypt DecryptFunc) *DBAuthenticator {
	return &DBAuthenticator{directory: directory, decrypt: decrypt}
}

// Authenticate implements ClientAuthenticator.
func (a *DBAuthenticator) Authenticate(ctx context.Context, username, channelName, secret string) (int64, error) {
	user, err := a.directory.GetActiveUserByUsername(ctx, username)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// ws-server.ts:61-64.
			return 0, &WSAuthError{Code: closeCodeUserNotFound, Message: MsgUserNotFound}
		}
		return 0, err
	}

	channel, err := a.directory.GetChannelByOwnerAndName(ctx, db.GetChannelByOwnerAndNameParams{
		OwnerID: user.ID,
		Name:    channelName,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// ws-server.ts:66-71 (row missing).
			return 0, &WSAuthError{Code: closeCodeChannelDenied, Message: MsgChannelNotFound}
		}
		return 0, err
	}
	if channel.Type != "client" {
		// ws-server.ts:66-71 (wrong type).
		return 0, &WSAuthError{Code: closeCodeChannelDenied, Message: MsgChannelNotFound}
	}

	// ws-server.ts:73-84.
	stored := channelSecret(channel.Config, a.decrypt)
	if stored == "" || subtle.ConstantTimeCompare([]byte(stored), []byte(secret)) != 1 {
		return 0, &WSAuthError{Code: closeCodeChannelDenied, Message: MsgBadSecret}
	}
	return user.ID, nil
}

// channelConfig mirrors the shape ws-server.ts reads from channel.config.
type channelConfig struct {
	Secret string `json:"secret"`
}

// channelSecret extracts the stored connection secret. A JSON parse failure is
// treated as an empty config (ws-server.ts:73-76), and a failing decrypt as an
// empty secret (crypto.ts:36-53 returns null).
func channelSecret(raw string, decrypt DecryptFunc) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	var cfg channelConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return ""
	}
	stored := cfg.Secret
	if after, ok := strings.CutPrefix(stored, "enc:"); ok {
		if decrypt == nil {
			return ""
		}
		plaintext, err := decrypt(after)
		if err != nil {
			return ""
		}
		return plaintext
	}
	return stored
}
