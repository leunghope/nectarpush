// Package users implements the administrator-facing user management surface:
// listing, creating, reading, updating, soft-deleting and restoring accounts,
// the eight manage actions, and OAuth binding inspection/removal.
//
// It is a direct port of apps/api/src/modules/users/users.service.ts. Every
// exported method mirrors one NestJS service method so the HTTP layer stays a
// thin translation of path/query/body into module calls.
package users

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// Error codes used by this module (subset of the 26 shared codes).
const (
	CodeForbidden            = "FORBIDDEN"
	CodeUserNotFound         = "USER_NOT_FOUND"
	CodeDuplicateName        = "DUPLICATE_NAME"
	CodeValidationFailed     = "VALIDATION_FAILED"
	CodeOAuthBindingNotFound = "OAUTH_BINDING_NOT_FOUND"
)

// statusByCode mirrors api/common/errors.ts STATUS_BY_CODE for the codes this
// module raises.
var statusByCode = map[string]int{
	CodeForbidden:            403,
	CodeUserNotFound:         404,
	CodeDuplicateName:        422,
	CodeValidationFailed:     422,
	CodeOAuthBindingNotFound: 404,
}

// Error is a users-module business error carrying the Node error code, the
// Chinese user-facing message and, for validation failures, per-field details.
type Error struct {
	Code    string
	Message string
	Details any
}

// Error implements the error interface.
func (e *Error) Error() string { return e.Message }

// StatusFor returns the HTTP status Node's STATUS_BY_CODE maps code to; unknown
// codes fall back to 400 so a programming mistake surfaces as a client error.
func (e *Error) StatusFor() int {
	if status, ok := statusByCode[e.Code]; ok {
		return status
	}
	return 400
}

// AsError reports whether err is a users-module business error.
func AsError(err error) (*Error, bool) {
	var target *Error
	if errors.As(err, &target) {
		return target, true
	}
	return nil, false
}

func newError(code, message string) *Error {
	return &Error{Code: code, Message: message}
}

// Role ranks used by the permission ladder (ROLE_RANK in Node). Unknown roles
// rank as plain users.
var roleRank = map[string]int{"user": 1, "admin": 2, "root": 3}

func rank(role string) int {
	if value, ok := roleRank[role]; ok {
		return value
	}
	return 1
}

// Messages reproduced verbatim from users.service.ts / users.controller.ts.
const (
	msgForbidden            = "不能操作权限不低于自己的用户"
	msgCannotCreateHigher   = "不能创建权限不低于自己的用户"
	msgDuplicateName        = "用户名已存在"
	msgDuplicateNameDeleted = "用户名已存在（含已删除账号）"
	msgUserNotFound         = "用户不存在"
	msgRootDelete           = "不能删除 root 用户"
	msgRootDisable          = "不能禁用 root 用户"
	msgPromoteNonUser       = "仅普通用户可提升为管理员"
	msgPromoteForbidden     = "无权提升用户"
	msgDemoteNonAdmin       = "仅管理员可降级为普通用户"
	msgUnknownAction        = "未知操作：%s"
	msgOAuthNotFound        = "该用户未绑定此第三方登录"
	msgOAuthNoPassword      = "该用户尚未设置登录密码，解绑后将无法登录，请先重置密码"
	msgInvalidProvider      = "提供方标识无效"
	msgDeletedUser          = "用户已删除"
	msgUnboundPrefix        = "已解绑 "
	msgAdminRequired        = "无权执行该操作"
)

// deletedUsername is the anonymised username Node stores on soft delete
// (`deleted_${id}`); deletedDisplayName is the matching display name
// (`已注销用户${id}`).
func deletedUsername(id int64) string { return fmt.Sprintf("deleted_%d", id) }

func deletedDisplayName(id int64) string { return fmt.Sprintf("已注销用户%d", id) }

// NotFoundError is the USER_NOT_FOUND business error. The HTTP layer uses it
// when a path id is not a positive integer, before any query runs, matching
// Node's ParseIdPipe('USER_NOT_FOUND', '用户不存在').
func NotFoundError() *Error { return newError(CodeUserNotFound, msgUserNotFound) }

// RequireAdmin reproduces @Roles('admin'): any actor whose role rank is below
// admin is rejected with 403 FORBIDDEN '无权执行该操作'. Unknown roles rank as
// plain users and are therefore rejected too.
func RequireAdmin(role string) *Error {
	if rank(role) < rank("admin") {
		return newError(CodeForbidden, msgAdminRequired)
	}
	return nil
}

// assertLowerRole mirrors users.service.ts assertLowerRole: the actor may only
// touch users whose role rank is strictly lower than their own.
func assertLowerRole(actorRole, targetRole string) *Error {
	if rank(targetRole) >= rank(actorRole) {
		return newError(CodeForbidden, msgForbidden)
	}
	return nil
}

// Config carries the collaborators the service needs from the HTTP layer.
type Config struct {
	// HashPassword hashes a plaintext password (scrypt in this port, the same
	// hash Node's auth module reads). Injected because internal/http owns the
	// implementation and modules may not import it.
	HashPassword func(string) (string, error)
	// Now is the injected clock; tests set it for deterministic timestamps.
	Now func() time.Time
}

// Service is the users module bound to one database.
type Service struct {
	db  *sql.DB
	q   db.Querier
	cfg Config
}

// New returns a Service bound to database. A nil database keeps the service
// constructible for tests that only exercise validation.
func New(database *sql.DB, cfg Config) *Service {
	service := &Service{db: database, cfg: cfg}
	if database != nil {
		service.q = db.ForDB(database)
	}
	if service.cfg.Now == nil {
		service.cfg.Now = time.Now
	}
	return service
}

// nowMillis is the clock in the unit the database stores (Unix milliseconds).
func (s *Service) nowMillis() int64 { return s.cfg.Now().UnixMilli() }

// isUniqueViolation detects SQLite's unique-constraint error, which Node
// surfaces as Prisma P2002. modernc.org/sqlite formats failures as
// "constraint failed: UNIQUE constraint failed: User.username (2067)".
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "unique constraint failed") ||
		strings.Contains(lower, "constraint failed: unique")
}

// hashPassword delegates to the injected hasher.
func (s *Service) hashPassword(plain string) (string, error) {
	if s.cfg.HashPassword == nil {
		return plain, nil
	}
	return s.cfg.HashPassword(plain)
}
