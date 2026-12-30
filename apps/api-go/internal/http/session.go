package http

// Session middleware: np_session cookie parsing, signed-session verification,
// user (Actor) loading, revoked-session rejection and the mustChangePassword
// gate.
//
// Source of truth:
//   - apps/api/src/common/crypto.ts:107-140 (signSession / verifySession /
//     sessionSig)
//   - apps/api/src/common/session.ts:1-66 (SESSION_COOKIE, SESSION_TTL_MS,
//     resolveUserFromRequest, sessionsRevokedAt comparison)
//   - apps/api/src/common/session.guard.ts:29-89 (401/403 order, D-02
//     mustChangePassword allowlist)
//   - apps/api/src/common/cookies.ts (Secure flag)
//   - apps/api/src/modules/auth/auth.controller.ts:78-89,93-98 (setCookie /
//     clearCookie attribute set)
//
// # 判定顺序 (decision order)
//
// 与 Node 的对齐说明写在每一段里；顺序本身是行为契约，改动前先对照源码：
//
//  1. 只对 /api/** 请求解析会话。Node 的 SessionGuard 只挂在 /api 控制器上，
//     /push、/webhook、/ws、静态资源完全不经会话层（T2.9 也不把它们包进本
//     中间件；这里再挡一层是为了 push 热路径不额外查库）。
//  2. 读 cookie np_session → verifySession：先比签名（长度 + 常量时间比较），
//     再判 exp（exp < now 才失效，等于 now 仍有效，照 crypto.ts:131 的严格
//     小于）。任何一步失败都视为“没有会话”，不是错误。
//  3. 没有有效 cookie 时尝试 Authorization: Bearer <32 字符>（session.ts:34-40
//     的 fallback）：逐用户解密 accessToken 比对明文。Bearer 会话没有 exp，
//     因此不参与第 5 步的撤销判定（Node 的 `sessionExp !== null` 条件）。
//  4. 查库装载用户：GetUserForSession（id + deletedAt IS NULL +
//     status='active'）——与 session.ts:43-45 的 findFirst 条件逐项一致。
//     · 查不到（含不存在/已软删/status!='active'）→ 匿名，继续 next；
//       handler 用 RequireActor 得到 401 UNAUTHORIZED（“未登录或会话已过期”）。
//     · 查询报错 → 受守卫路由上 500 INTERNAL_ERROR（Node 未捕获的 Prisma 错误
//       由异常过滤器兜底成 500）；公开路由按匿名继续，因为 Node 的公开控制器
//       根本不解析会话，/api/health 必须仍能报 database=degraded。
//     · 已禁用用户在这里就查不出来，因此 Node session.guard.ts:70-72 的
//       USER_DISABLED 分支在 Node 自身也是不可达的（同一查询过滤了 status）；
//       RequireActor 保留该分支作为防御，不改可见行为。
//  5. sessionsRevokedAt 撤销判定（仅 cookie 会话）：会话签发时间按
//     issuedAt = exp - SESSION_TTL_MS 反推，若 issuedAt < sessionsRevokedAt
//     则失效（node: session.ts:47-53，严格小于）。失效时同样降级为匿名
//       → 1 次 401，不是 403。
//  6. mustChangePassword 门禁（D-02）：mustChangePassword=true 时只放行
//     PATCH /api/me 与 POST /api/auth/logout，其余“受会话守卫的路由”返回
//     403 PASSWORD_CHANGE_REQUIRED（“请先修改密码”）。Node 的守卫按
//     controller 挂载，因此 public/auth/push/webhook 等未挂守卫的路由不受
//     门禁影响；sessionGuarded() 逐条复刻该挂载表（见下方 publicAPIOperations），
//     未列出的路径一律按“需要会话”处理（fail-closed）。
//  7. 通过后把 Actor 放进 request context 并调用 next。
//
// 未认证时本中间件**不发 401**：登录/注册/公开端点必须匿名可达，Node 的
// 401 来自按路由挂载的 SessionGuard（会话存在性）而非全局中间件。各 handler
// 用 RequireActor 复刻该判定，顺序 401 UNAUTHORIZED → 403 USER_DISABLED →
// 403 PASSWORD_CHANGE_REQUIRED。
//
// 时钟与配置：签名密钥、TTL、cookie 的 Secure 取值都按 Node 的读法在调用时
// 直接读环境变量（SESSION_SECRET、COOKIE_SECURE、PUBLIC_BASE_URL），与
// crypto.go 中 masterSecret() 的既有做法一致，因此 Config.SessionSecret 只
// 作为未来显式注入的预留位，不参与这里的判定。

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	stdhttp "net/http"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

const (
	// SessionCookieName is SESSION_COOKIE from common/session.ts:4.
	SessionCookieName = "np_session"
	// SessionTTL is SESSION_TTL_MS (7 days) from common/session.ts:5.
	SessionTTL = 7 * 24 * time.Hour
	// sessionTTLMs is the millisecond form used by the signed payload and by
	// the sessionsRevokedAt comparison.
	sessionTTLMs int64 = int64(SessionTTL / time.Millisecond)
	// sessionCookieMaxAge is SESSION_TTL_MS / 1000, the maxAge passed to
	// reply.setCookie (auth.controller.ts:87). Fastify's cookie serializer
	// takes seconds, so the wire header is Max-Age=604800.
	sessionCookieMaxAge = int(SessionTTL / time.Second)
	// devSessionSecret mirrors crypto.ts:sessionSig()'s
	// `process.env.SESSION_SECRET || 'dev-secret'` fallback.
	devSessionSecret = "dev-secret"
	// bearerTokenLen is the fixed token length accepted by session.ts:38
	// (`token.length === 32`).
	bearerTokenLen = 32
)

// Actor is the authenticated user attached to a request. Field set follows
// AuthedUser (common/session.ts:8-19) so stage-3 handlers can render
// /api/me without a second query, plus the encrypted AccessToken that the
// Bearer path needs (stage-2 T2.2 card).
//
// It intentionally carries no business data (channels, messages, …).
type Actor struct {
	ID       int64
	Username string
	// DisplayName is AuthedUser.displayName; /api/me returns it.
	DisplayName string
	// Role is 'user' | 'admin' | 'root' (role checks stay in handlers).
	Role string
	// Status is 'active' | 'disabled'. Disabled users are filtered out by the
	// session query, so this is 'active' for every Actor the middleware
	// produces; keep it for parity with AuthedUser.status.
	Status string
	// Email / DefaultChannel are nullable in the schema.
	Email          sql.NullString
	DefaultChannel sql.NullString
	// AllowSendEmailToOthers / AllowSaveMessage are permission flags consumed
	// by push/message handlers.
	AllowSendEmailToOthers bool
	AllowSaveMessage       bool
	// MustChangePassword drives the D-02 gate.
	MustChangePassword bool
	// AccessToken is the *encrypted* User.accessToken value (never the
	// plaintext bearer token); handlers that rotate/display it must call
	// Decrypt explicitly.
	AccessToken sql.NullString
}

// actorContextKey is the private context key for Actor.
type actorContextKey struct{}

// WithActor returns a copy of ctx carrying actor.
func WithActor(ctx context.Context, actor Actor) context.Context {
	return context.WithValue(ctx, actorContextKey{}, actor)
}

// ActorFrom extracts the Actor stored by SessionMiddleware. The second result
// is false for anonymous requests (no valid session), in which case the zero
// Actor is returned. Handlers that require authentication must use
// RequireActor instead of treating the zero Actor as a user.
func ActorFrom(ctx context.Context) (Actor, bool) {
	if ctx == nil {
		return Actor{}, false
	}
	actor, ok := ctx.Value(actorContextKey{}).(Actor)
	return actor, ok
}

// sessionSecret reproduces crypto.ts:sessionSig()'s key selection:
// `process.env.SESSION_SECRET || 'dev-secret'`.
func sessionSecret() string {
	if secret := os.Getenv("SESSION_SECRET"); secret != "" {
		return secret
	}
	return devSessionSecret
}

// sessionSig computes base64url(HMAC-SHA256(SESSION_SECRET, core)) — the
// digest('base64url') of crypto.ts:139-145.
func sessionSig(core string) string {
	mac := hmac.New(sha256.New, []byte(sessionSecret()))
	_, _ = mac.Write([]byte(core))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// SignSession signs the session payload "<userID>.<expMs>".
//
// expMs is an absolute Unix-millisecond instant, unlike Node's
// signSession(userId, ttlMs) helper which derives it from Date.now()+ttl.
// SignSessionFor provides that Node-shaped call for the login handler; this
// primitive exists because the stage-2 card and the tests need to pin exp.
// The resulting value is byte-identical to Node's for the same userID/expMs
// (verified in TestSessionNodeInterop).
func SignSession(userID int64, expMs int64) string {
	core := strconv.FormatInt(userID, 10) + "." + strconv.FormatInt(expMs, 10)
	return core + "." + sessionSig(core)
}

// SignSessionFor is Node's signSession(userId, ttlMs): it returns the cookie
// value for a session that expires ttl from now, together with the absolute
// expMs it encoded (useful for logging/revocation bookkeeping).
func SignSessionFor(userID int64, ttl time.Duration) (value string, expMs int64) {
	expMs = time.Now().Add(ttl).UnixMilli()
	return SignSession(userID, expMs), expMs
}

// ParseSession verifies a cookie value produced by SignSession (or by Node's
// signSession) and returns the user id and absolute expiry.
//
// Faithful to crypto.ts:115-140:
//   - exactly three dot-separated segments;
//   - signature checked before expiry, compared in constant time on equal
//     length (Node compares lengths then timingSafeEqual);
//   - exp strictly less than now is rejected (exp == now still valid);
//   - the user-id segment must be a base-10 integer.
//
// Go is deliberately stricter than Node for the numeric segments: Node's
// Number() also accepts forms like "1e3" or " 1"; those can only occur in
// hand-crafted values (the signature covers the raw text, so a valid session
// never carries them). Any rejection here is therefore behaviourally safe.
func ParseSession(value string) (userID int64, expMs int64, ok bool) {
	return parseSessionAt(value, time.Now().UnixMilli())
}

// parseSessionAt is ParseSession with an injectable clock (tests).
func parseSessionAt(value string, nowMs int64) (userID int64, expMs int64, ok bool) {
	parts := strings.Split(value, ".")
	if len(parts) != 3 {
		return 0, 0, false
	}
	core := parts[0] + "." + parts[1]
	expected := sessionSig(core)
	if len(parts[2]) != len(expected) || !hmac.Equal([]byte(parts[2]), []byte(expected)) {
		return 0, 0, false
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || exp < nowMs {
		return 0, 0, false
	}
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return 0, 0, false
	}
	return id, exp, true
}

// sessionCookieSecure transcribes cookies.ts:10-14:
//
//	COOKIE_SECURE=true|false  → authoritative (any other non-empty value means
//	                            false, exactly like `explicit === 'true'`)
//	otherwise                 → PUBLIC_BASE_URL starts with https:// after
//	                            trim + lowercase.
func sessionCookieSecure() bool {
	if explicit := os.Getenv("COOKIE_SECURE"); explicit != "" {
		return explicit == "true"
	}
	base := strings.ToLower(strings.TrimSpace(os.Getenv("PUBLIC_BASE_URL")))
	return strings.HasPrefix(base, "https://")
}

// SetSessionCookie writes the login cookie exactly as auth.controller.ts:82-88
// does: path=/, httpOnly, sameSite=lax, secure=sessionCookieSecure(),
// maxAge=604800, value=SignSession(id, now+TTL).
func SetSessionCookie(w stdhttp.ResponseWriter, actor Actor, now time.Time) {
	expMs := now.Add(SessionTTL).UnixMilli()
	stdhttp.SetCookie(w, &stdhttp.Cookie{
		Name:     SessionCookieName,
		Value:    SignSession(actor.ID, expMs),
		Path:     "/",
		HttpOnly: true,
		Secure:   sessionCookieSecure(),
		SameSite: stdhttp.SameSiteLaxMode,
		MaxAge:   sessionCookieMaxAge,
	})
}

// ClearSessionCookie mirrors auth.controller.ts:96:
// `res.clearCookie(SESSION_COOKIE, { path: '/', secure: sessionCookieSecure() })`.
//
// Fastify's clearCookie (node_modules/@fastify/cookie/index.js:48-56) merges
// {expires: new Date(0), maxAge: 0} and keeps fastify's default sameSite=lax;
// it does NOT add HttpOnly (the logout call passes only path+secure), so the
// Go cookie omits it too. Go serialises MaxAge -1 as "Max-Age=0" and
// time.Unix(0,0) as "Expires=Thu, 01 Jan 1970 00:00:00 GMT" — the same
// attribute set, in a different order (irrelevant to parsers).
func ClearSessionCookie(w stdhttp.ResponseWriter) {
	stdhttp.SetCookie(w, &stdhttp.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     "/",
		Secure:   sessionCookieSecure(),
		SameSite: stdhttp.SameSiteLaxMode,
		MaxAge:   -1,
		Expires:  time.Unix(0, 0).UTC(),
	})
}

// passwordChangeRoute is isPasswordChangeRoute (session.guard.ts:84-89): the
// only two routes a mustChangePassword session may still call.
//
// The Node helper receives FastifyRequest.url and strips the query string;
// Go's r.URL.Path is already query-free, so the comparison is on the plain
// path. Trailing slashes are NOT accepted, matching the Node exact compare.
func passwordChangeRoute(method, path string) bool {
	if method == stdhttp.MethodPatch && path == "/api/me" {
		return true
	}
	if method == stdhttp.MethodPost && path == "/api/auth/logout" {
		return true
	}
	return false
}

// publicAPIOperations lists the method+path pairs whose Node controller does
// NOT carry @UseGuards(SessionGuard). They are exempt from the D-02 gate
// because the gate lives inside the guard, not in a global middleware.
//
// Authority (apps/api/src, verified 2026-11):
//   - modules/auth/auth.controller.ts:54 — class has no guard; register,
//     login, logout, verification, reset-request/reset-confirm, oauth
//     providers/start/callback are public.
//   - modules/public/public.controller.ts:8 — no guard: health, version,
//     public/*.
//   - modules/push/push.controller.ts:45 — no guard: /push/:username,
//     /api/v1/push/:username.
//   - modules/webhooks/webhooks.controller.ts:98 — /webhook/:name has no guard
//     (not under /api, so sessionGuarded already returns false).
//   - modules/messages/messages.controller.ts:129,180 — GET /api/messages/:uuid
//     and GET /api/messages/:uuid/status are public for 32-char hex uuids; the
//     numeric-id branch re-checks the session inside the handler
//     (requireSessionUser), so regexes below keep numeric ids guarded.
//
// Everything else under /api/ (including unknown paths) is treated as
// session-guarded: the gate fails closed, mirroring what a missed
// @UseGuards would do in Node.
var publicAPIOperations = map[string]struct{}{
	"GET /api/health":                   {},
	"GET /api/version":                  {},
	"GET /api/public/about":             {},
	"GET /api/public/announcement":      {},
	"GET /api/public/branding":          {},
	"GET /api/public/footer":            {},
	"GET /api/public/turnstile-sitekey": {},
	"POST /api/auth/register":           {},
	"POST /api/auth/login":              {},
	"POST /api/auth/logout":             {},
	"POST /api/auth/verification":       {},
	"POST /api/auth/reset-request":      {},
	"POST /api/auth/reset-confirm":      {},
	"GET /api/auth/oauth/providers":     {},
}

var (
	// oauthProviderAction matches GET /api/auth/oauth/:provider/(start|callback)
	// (auth.controller.ts:137,148).
	oauthProviderAction = regexp.MustCompile(`^/api/auth/oauth/[^/]+/(?:start|callback)$`)
	// publicMessageUUID matches the 32-char lowercase-hex uuid branch of
	// GET /api/messages/:uuid (messages.controller.ts:130) and the public
	// status endpoint below it.
	publicMessageUUID = regexp.MustCompile(`^/api/messages/[0-9a-f]{32}$`)
	// publicMessageStatus matches GET /api/messages/:uuid/status.
	publicMessageStatus = regexp.MustCompile(`^/api/messages/[0-9a-f]{32}/status$`)
)

// sessionGuarded reports whether Node's SessionGuard would run for this
// method+path, and therefore whether the mustChangePassword gate applies.
//
// Rules, outermost first: anything outside /api/ is unguarded (push, webhook,
// ws, static); the explicit public table above; the three parameterised public
// shapes; everything else is guarded.
func sessionGuarded(method, path string) bool {
	if !strings.HasPrefix(path, "/api/") {
		return false
	}
	if _, public := publicAPIOperations[method+" "+path]; public {
		return false
	}
	switch {
	case method == stdhttp.MethodGet && oauthProviderAction.MatchString(path):
		return false
	case method == stdhttp.MethodGet && publicMessageUUID.MatchString(path):
		return false
	case method == stdhttp.MethodGet && publicMessageStatus.MatchString(path):
		return false
	case method == stdhttp.MethodPost && strings.HasPrefix(path, "/api/v1/push/"):
		// push.controller.ts:69 — POST /api/v1/push/:username is the API-shaped
		// alias of /push/:username and carries no session guard.
		return false
	}
	return true
}

// RequireActor is the handler-side counterpart of requireSessionUser
// (session.guard.ts:62-77). Handlers that need authentication call it and pass
// the returned *APIError to WriteError when non-nil.
//
// Order (do not reorder — it is the 401/403 contract):
//  1. no actor               → 401 UNAUTHORIZED   "未登录或会话已过期"
//  2. status == "disabled"   → 403 USER_DISABLED  "用户已被封禁"
//     (defensive: the session query already filters status='active', exactly
//     like Node's findFirst, so this branch is unreachable in both stacks)
//  3. mustChangePassword and the route is not one of the two D-02 exceptions
//     → 403 PASSWORD_CHANGE_REQUIRED "请先修改密码"
func RequireActor(r *stdhttp.Request) (Actor, *APIError) {
	actor, ok := ActorFrom(r.Context())
	if !ok {
		return Actor{}, NewAPIError(CodeUnauthorized, "")
	}
	if actor.Status == "disabled" {
		return Actor{}, NewAPIError(CodeUserDisabled, "")
	}
	if actor.MustChangePassword && !passwordChangeRoute(r.Method, r.URL.Path) {
		return Actor{}, NewAPIError(CodePasswordChangeRequired, "")
	}
	return actor, nil
}

// SessionMiddleware resolves the np_session / Bearer session and stores the
// Actor in the request context. It never answers 401 by itself (login and
// public endpoints are anonymous); authenticated handlers use RequireActor.
// The only response it writes on its own is the D-02 403 for a
// mustChangePassword session on a guarded route, and 500 when the session
// lookup fails.
func (s *Server) SessionMiddleware(next stdhttp.Handler) stdhttp.Handler {
	return stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			// Node never runs the session guard outside /api/**; skipping the
			// DB round-trip keeps /push and /webhook at Node's cost profile.
			next.ServeHTTP(w, r)
			return
		}

		actor, err := s.resolveActor(r)
		if err != nil {
			if !sessionGuarded(r.Method, r.URL.Path) {
				// Node's public controllers never resolve a session, so a
				// database failure there must not mask their response (most
				// importantly /api/health, which has to keep reporting
				// database=degraded instead of turning into a 500). Treat the
				// failed lookup as "no session" and continue anonymously.
				slog.Error("resolve optional session", "method", r.Method)
				next.ServeHTTP(w, r)
				return
			}
			WriteError(w, r, err)
			return
		}
		if actor.ID == 0 {
			// Anonymous: no 401 here, see the file header.
			next.ServeHTTP(w, r)
			return
		}

		if actor.MustChangePassword && sessionGuarded(r.Method, r.URL.Path) &&
			!passwordChangeRoute(r.Method, r.URL.Path) {
			WriteError(w, r, NewAPIError(CodePasswordChangeRequired, ""))
			return
		}

		next.ServeHTTP(w, r.WithContext(WithActor(r.Context(), actor)))
	})
}

// resolveActor reproduces resolveUserFromRequest (session.ts:21-66). A zero
// Actor with a nil error means "anonymous"; a non-nil error is a server-side
// failure that must surface as 500.
func (s *Server) resolveActor(r *stdhttp.Request) (Actor, error) {
	userID, expMs, cookieSession := int64(0), int64(0), false

	if cookie, err := r.Cookie(SessionCookieName); err == nil {
		if id, exp, ok := ParseSession(cookie.Value); ok {
			userID, expMs, cookieSession = id, exp, true
		}
	}

	if !cookieSession {
		token := bearerToken(r)
		if token == "" {
			return Actor{}, nil
		}
		if s.deps.DB == nil {
			return Actor{}, nil
		}
		id, err := s.findUserByGlobalToken(r.Context(), token)
		if err != nil {
			return Actor{}, err
		}
		if id == 0 {
			return Actor{}, nil
		}
		userID = id
	}

	if s.deps.DB == nil {
		// No database configured (DATABASE_URL unset): no session can be
		// resolved, matching a deployment where Prisma is unreachable.
		return Actor{}, nil
	}

	user, err := db.ForDB(s.deps.DB).GetUserForSession(r.Context(), userID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Actor{}, nil
		}
		slog.Error("load session user", "user_id", userID)
		return Actor{}, NewAPIError(CodeInternalError, "")
	}

	// session.ts:47-53 — sessionExp is the cookie's exp, and the issue time is
	// derived as exp - SESSION_TTL_MS; a revokedAt strictly after it kills the
	// session. Bearer sessions have no exp and skip this check (Node's
	// `sessionExp !== null` guard).
	if cookieSession && user.SessionsRevokedAt.Valid &&
		expMs-sessionTTLMs < user.SessionsRevokedAt.Int64 {
		return Actor{}, nil
	}

	return Actor{
		ID:                     user.ID,
		Username:               user.Username,
		DisplayName:            user.DisplayName,
		Role:                   user.Role,
		Status:                 user.Status,
		Email:                  user.Email,
		DefaultChannel:         user.DefaultChannel,
		AllowSendEmailToOthers: user.AllowSendEmailToOthers,
		AllowSaveMessage:       user.AllowSaveMessage,
		MustChangePassword:     user.MustChangePassword,
		AccessToken:            user.AccessToken,
	}, nil
}

// bearerToken extracts the 32-char global token from Authorization, or "".
func bearerToken(r *stdhttp.Request) string {
	header := r.Header.Get("Authorization")
	if !strings.HasPrefix(header, "Bearer ") {
		return ""
	}
	token := strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
	if len(token) != bearerTokenLen {
		return ""
	}
	return token
}

// findUserByGlobalToken reproduces session.ts:68-83: list users that still
// have an accessToken, decrypt each stored value and compare with the
// presented token. Returns 0 when nothing matches.
//
// The Node code decrypts every row too (the user table is small); the
// comparison is constant-time here as a free hardening over `===`.
func (s *Server) findUserByGlobalToken(ctx context.Context, token string) (int64, error) {
	rows, err := db.ForDB(s.deps.DB).ListUsersWithAccessToken(ctx)
	if err != nil {
		slog.Error("list users with access token")
		return 0, NewAPIError(CodeInternalError, "")
	}
	presented := []byte(token)
	for _, row := range rows {
		if !row.AccessToken.Valid || row.AccessToken.String == "" {
			continue
		}
		plain, err := Decrypt(row.AccessToken.String)
		if err != nil {
			// Node's decrypt() returns null for undecodable values and the row
			// is skipped; same here.
			continue
		}
		if subtle.ConstantTimeCompare([]byte(plain), presented) == 1 {
			return row.ID, nil
		}
	}
	return 0, nil
}
