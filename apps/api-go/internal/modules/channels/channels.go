// Package channels implements the channel-management surface of the Go API
// (T3.4): list/create/detail/update/delete, the one-shot test send and the
// channel-level token rotation.
//
// The reference implementation is NestJS:
//
//	apps/api/src/modules/channels/channels.controller.ts
//	apps/api/src/modules/channels/channels.service.ts
//	apps/api/src/modules/push/channel-test.controller.ts
//	apps/api/src/modules/push/delivery.service.ts (testChannel/testGroupChannel)
//
// This package reproduces the observable behaviour byte for byte: Chinese
// copy, sensitive-field masking, config validation, ownership rules and the
// response payload shapes. Chinese strings are intentionally duplicated from
// the Node source rather than invented.
package channels

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	corechannels "github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// Contract error codes reused by this module. The values are the wire strings
// of docs/openapi.yaml ErrorCode (apps/api/src/common/errors.ts).
const (
	CodeChannelNotFound     = "CHANNEL_NOT_FOUND"
	CodeChannelDisabled     = "CHANNEL_DISABLED"
	CodeChannelNameReserved = "CHANNEL_NAME_RESERVED"
	CodeDuplicateName       = "DUPLICATE_NAME"
	CodeNotFound            = "NOT_FOUND"
	CodeValidationFailed    = "VALIDATION_FAILED"
)

// Error is the module-level business error. It carries the contract code, the
// Chinese message shown to the user and the optional details payload (Zod
// issues array or the adapter's per-field errors object).
type Error struct {
	Code    string
	Message string
	Details any
}

// Error implements error. The text is for logs; Message is the wire value.
func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.Message == "" {
		return e.Code
	}
	return e.Code + ": " + e.Message
}

func newError(code, message string) *Error {
	return &Error{Code: code, Message: message}
}

func newErrorWithDetails(code, message string, details any) *Error {
	return &Error{Code: code, Message: message, Details: details}
}

// Decrypter mirrors internal/modules/push.Decrypter so the HTTP layer can pass
// its AES-256-GCM helper without this package importing internal/http (which
// would create an import cycle).
type Decrypter func(ciphertext string) (string, error)

// Encrypter is the inverse of Decrypter.
type Encrypter func(plaintext string) (string, error)

// Config carries the collaborators the service needs. Zero values are safe:
// missing crypto helpers fall back to identity, a nil Registry behaves like an
// empty adapter map.
type Config struct {
	// Registry is the send-side adapter registry (internal/modules/push builds
	// it). It only contains the adapters implemented so far, which is why the
	// test endpoint reports `不支持的通道类型` for the remaining types.
	Registry corechannels.Registry
	// Decrypt decrypts `enc:`-prefixed config values and the channel access
	// token. internal/http.Decrypt satisfies it in production.
	Decrypt Decrypter
	// Encrypt seals config secrets and the channel access token.
	Encrypt Encrypter
	// PublicBaseURL feeds the webhook self-reference check
	// (process.env.PUBLIC_BASE_URL in the Node adapter).
	PublicBaseURL string
	// Port feeds the webhook self-reference check for bare hostnames
	// (process.env.PORT in the Node adapter). Empty means "3000".
	Port string
}

// Service exposes the channel-management use cases. It is stateless; the HTTP
// layer constructs one per request from its connection pool.
type Service struct {
	db            *sql.DB
	q             db.Querier
	registry      corechannels.Registry
	decrypt       Decrypter
	encrypt       Encrypter
	publicBaseURL string
	port          string
	now           func() time.Time
}

// New builds a Service over database.
func New(database *sql.DB, cfg Config) *Service {
	decrypt := cfg.Decrypt
	if decrypt == nil {
		decrypt = func(s string) (string, error) { return s, nil }
	}
	encrypt := cfg.Encrypt
	if encrypt == nil {
		encrypt = func(s string) (string, error) { return s, nil }
	}
	registry := cfg.Registry
	if registry == nil {
		registry = corechannels.MapRegistry{}
	}
	port := cfg.Port
	if port == "" {
		port = "3000"
	}
	return &Service{
		db:            database,
		q:             db.ForDB(database),
		registry:      registry,
		decrypt:       decrypt,
		encrypt:       encrypt,
		publicBaseURL: cfg.PublicBaseURL,
		port:          port,
		now:           time.Now,
	}
}

// newChannelToken returns a 32-character hex token, matching randomToken(16)
// in apps/api/src/common/crypto.ts.
func newChannelToken() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate channel token: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// isNoRows reports whether err is the sqlc "no row" sentinel.
func isNoRows(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}

// TokenData is the payload of POST /api/channels/{id}/token
// (ChannelTokenData in the contract).
type TokenData struct {
	AccessToken string `json:"access_token"`
}

// AsError unwraps a module business error.
func AsError(err error) (*Error, bool) {
	var target *Error
	if errors.As(err, &target) {
		return target, true
	}
	return nil, false
}

// ChannelNotFound is the shared CHANNEL_NOT_FOUND / 渠道不存在 error.
func ChannelNotFound() *Error {
	return newError(CodeChannelNotFound, "渠道不存在")
}
