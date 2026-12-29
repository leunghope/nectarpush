package http

// Session middleware tests (stage 2 / T2.2).
//
// Coverage map, all selected by `go test ./internal/http -run 'TestSession'`:
//
//	TestSessionParseRejects         — expired / tampered / malformed payloads.
//	TestSessionCookieAttributes     — Set-Cookie and clear-Cookie attribute
//	                                  parity with @fastify/cookie.
//	TestSessionGuardedRoutes        — the SessionGuard mounting table used by
//	                                  the D-02 gate (public vs guarded).
//	TestSessionRequireActor         — 401 → 403 USER_DISABLED →
//	                                  403 PASSWORD_CHANGE_REQUIRED order.
//	TestSessionMiddlewareGate       — the end-to-end gate matrix against a
//	                                  migrated SQLite fixture.
//	TestSessionRevokedAt            — sessionsRevokedAt semantics, both sides
//	                                  of the `issuedAt < revokedAt` boundary.
//	TestSessionBearer               — Authorization: Bearer fallback.
//	TestSessionAnonymous            — no 401 from the middleware.
//	TestSessionServerError          — a failing session query renders 500.

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	stdhttp "net/http"
	"net/http/httptest"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

const (
	// sessionInteropSecret is the fixed SESSION_SECRET for the cross-language
	// cases. Distinct from cryptoTestSessionSecret so the two suites cannot
	// accidentally share a signature.
	sessionInteropSecret = "t2.2-session-interop-secret"
	// sessionBearerToken is 32 chars, the length session.ts:38 accepts.
	sessionBearerToken = "0123456789abcdef0123456789abcdef"
)

// ---------------------------------------------------------------------------
// ParseSession rejection table
// ---------------------------------------------------------------------------

func TestSessionParseRejects(t *testing.T) {
	t.Setenv("SESSION_SECRET", sessionInteropSecret)

	const nowMs = int64(1800000000000)

	valid := SignSession(1, nowMs+1) // strictly future
	if _, _, ok := parseSessionAt(valid, nowMs); !ok {
		t.Fatalf("sanity: valid session rejected: %q", valid)
	}

	// exp == now is still valid (crypto.ts:131 uses strict <).
	atExpiry := SignSession(1, nowMs)
	if _, _, ok := parseSessionAt(atExpiry, nowMs); !ok {
		t.Errorf("session with exp == now rejected: %q", atExpiry)
	}
	if _, _, ok := parseSessionAt(atExpiry, nowMs+1); ok {
		t.Errorf("expired session (exp < now) accepted: %q", atExpiry)
	}

	// Hand-built payloads with a *valid* signature isolate the structural
	// checks from the HMAC check.
	signed := func(core string) string { return core + "." + sessionSig(core) }

	tampered := []byte(valid)
	tampered[len(tampered)-1] ^= 'A' ^ 'B' // still base64url, wrong bytes

	cases := []struct {
		name  string
		value string
		now   int64
	}{
		{"empty", "", nowMs},
		{"two segments", "1.1800000000001", nowMs},
		{"four segments", valid + ".extra", nowMs},
		{"tampered signature", string(tampered), nowMs},
		{"signature with padding", strings.TrimSuffix(valid, valid[len(valid)-1:]) + "=" + valid[len(valid)-1:], nowMs},
		{"invalid base64url characters", valid[:len(valid)-1] + "!" + valid[len(valid)-1:], nowMs},
		{"non-numeric user id", signed("abc.1800000000001"), nowMs},
		{"empty user id", signed(".1800000000001"), nowMs},
		{"non-numeric exp", signed("1.not-a-number"), nowMs},
		{"negative exp", signed("1.-5"), nowMs},
		{"expired", valid, nowMs + 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, ok := parseSessionAt(tc.value, tc.now); ok {
				t.Fatalf("accepted %q at now=%d", tc.value, tc.now)
			}
		})
	}

	// Node-shaped numeric strings that Node's Number() would accept are
	// rejected by Go. Such a value can only be hand-crafted (the signature
	// covers the raw text); being stricter is safe and documented in the
	// evidence file.
	for _, core := range []string{"1e3.1800000000001", " 1.1800000000001", "1.1800000000001e0"} {
		if _, _, ok := parseSessionAt(signed(core), nowMs); ok {
			t.Errorf("accepted non-canonical numeric segment %q", core)
		}
	}
}

// ---------------------------------------------------------------------------
// Cookie attributes
// ---------------------------------------------------------------------------

func TestSessionCookieAttributes(t *testing.T) {
	t.Setenv("SESSION_SECRET", sessionInteropSecret)

	issued := time.UnixMilli(1800000000000)

	parseSetCookie := func(t *testing.T, header stdhttp.Header) *stdhttp.Cookie {
		t.Helper()
		// http.Response.Cookies parses every Set-Cookie header, exactly like a
		// client would; comparing raw strings would depend on attribute order.
		cookies := (&stdhttp.Response{Header: header}).Cookies()
		if len(cookies) != 1 {
			t.Fatalf("got %d Set-Cookie headers, want 1: %v", len(cookies), header.Values("Set-Cookie"))
		}
		return cookies[0]
	}

	t.Run("set cookie defaults", func(t *testing.T) {
		t.Setenv("COOKIE_SECURE", "")
		t.Setenv("PUBLIC_BASE_URL", "")

		rec := httptest.NewRecorder()
		SetSessionCookie(rec, Actor{ID: 42}, issued)
		t.Logf("Set-Cookie: %s", rec.Header().Get("Set-Cookie"))
		cookie := parseSetCookie(t, rec.Header())

		if SessionCookieName != "np_session" {
			t.Errorf("SessionCookieName = %q, want np_session", SessionCookieName)
		}
		if cookie.Name != SessionCookieName {
			t.Errorf("name = %q, want %q", cookie.Name, SessionCookieName)
		}
		id, exp, ok := ParseSession(cookie.Value)
		if !ok || id != 42 {
			t.Fatalf("cookie value not parseable as user 42: %q (ok=%v id=%d)", cookie.Value, ok, id)
		}
		if want := issued.Add(SessionTTL).UnixMilli(); exp != want {
			t.Errorf("exp = %d, want %d (7 days)", exp, want)
		}
		if cookie.Path != "/" {
			t.Errorf("path = %q, want /", cookie.Path)
		}
		if !cookie.HttpOnly {
			t.Error("HttpOnly is false, want true")
		}
		if cookie.Secure {
			t.Error("Secure is true with COOKIE_SECURE/PUBLIC_BASE_URL unset, want false (local HTTP)")
		}
		if cookie.MaxAge != 604800 {
			t.Errorf("maxAge = %d, want 604800", cookie.MaxAge)
		}
		if cookie.SameSite != stdhttp.SameSiteLaxMode {
			t.Errorf("sameSite = %v, want Lax", cookie.SameSite)
		}
	})

	t.Run("secure follows env", func(t *testing.T) {
		cases := []struct {
			name          string
			cookieSecure  string
			publicBaseURL string
			want          bool
		}{
			{"explicit true", "true", "", true},
			{"explicit true beats http base", "true", "http://localhost:3000", true},
			{"explicit false beats https base", "false", "https://np.example.com", false},
			{"https base implies secure", "", "https://np.example.com", true},
			{"https base is case/space insensitive", "", "  HTTPS://NP.EXAMPLE.COM/ ", true},
			{"http base stays insecure", "", "http://localhost:3000", false},
			// cookies.ts:10-14 treats any non-empty non-"true" value as false;
			// there is no "auto" branch in the Node source.
			{"auto is not a keyword", "auto", "https://np.example.com", false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("COOKIE_SECURE", tc.cookieSecure)
				t.Setenv("PUBLIC_BASE_URL", tc.publicBaseURL)
				rec := httptest.NewRecorder()
				SetSessionCookie(rec, Actor{ID: 1}, issued)
				if got := parseSetCookie(t, rec.Header()).Secure; got != tc.want {
					t.Fatalf("Secure = %v, want %v (COOKIE_SECURE=%q PUBLIC_BASE_URL=%q)",
						got, tc.want, tc.cookieSecure, tc.publicBaseURL)
				}
			})
		}
	})

	t.Run("clear cookie", func(t *testing.T) {
		t.Setenv("COOKIE_SECURE", "true")
		rec := httptest.NewRecorder()
		ClearSessionCookie(rec)
		t.Logf("Set-Cookie (clear): %s", rec.Header().Get("Set-Cookie"))
		cookie := parseSetCookie(t, rec.Header())

		if cookie.Name != SessionCookieName {
			t.Errorf("name = %q, want np_session", cookie.Name)
		}
		if cookie.Value != "" {
			t.Errorf("value = %q, want empty", cookie.Value)
		}
		if cookie.Path != "/" {
			t.Errorf("path = %q, want /", cookie.Path)
		}
		if cookie.MaxAge >= 0 {
			t.Errorf("maxAge = %d, want negative (Max-Age=0 on the wire)", cookie.MaxAge)
		}
		if !cookie.Expires.Equal(time.Unix(0, 0)) {
			t.Errorf("expires = %v, want Unix epoch", cookie.Expires)
		}
		if cookie.Secure != true {
			t.Error("Secure = false, want true (COOKIE_SECURE=true)")
		}
		// @fastify/cookie's clearCookie does not set HttpOnly; neither do we.
		if cookie.HttpOnly {
			t.Error("HttpOnly = true on clear cookie, want false (Node parity)")
		}
	})
}

// ---------------------------------------------------------------------------
// Guard mounting table (which routes the D-02 gate applies to)
// ---------------------------------------------------------------------------

func TestSessionGuardedRoutes(t *testing.T) {
	const uuid = "0123456789abcdef0123456789abcdef"

	cases := []struct {
		method string
		path   string
		want   bool
		why    string
	}{
		{stdhttp.MethodGet, "/api/messages", true, "messages controller is guarded"},
		{stdhttp.MethodPost, "/api/messages", true, "messages controller is guarded"},
		{stdhttp.MethodGet, "/api/me", true, "me controller is guarded"},
		{stdhttp.MethodPatch, "/api/me", true, "guarded (but allowed by D-02)"},
		{stdhttp.MethodGet, "/api/users", true, "users controller is guarded"},
		{stdhttp.MethodGet, "/api/options", true, "options controller is guarded"},
		{stdhttp.MethodGet, "/api/channels", true, "channels controller is guarded"},
		{stdhttp.MethodGet, "/api/webhooks", true, "webhooks api controller is guarded"},
		{stdhttp.MethodGet, "/api/unknown", true, "unknown /api path fails closed"},

		{stdhttp.MethodGet, "/api/health", false, "public controller"},
		{stdhttp.MethodGet, "/api/version", false, "public controller"},
		{stdhttp.MethodGet, "/api/public/branding", false, "public controller"},
		{stdhttp.MethodGet, "/api/public/announcement", false, "public controller"},
		{stdhttp.MethodPost, "/api/auth/login", false, "auth controller has no guard"},
		{stdhttp.MethodPost, "/api/auth/register", false, "auth controller has no guard"},
		{stdhttp.MethodPost, "/api/auth/logout", false, "auth controller has no guard"},
		{stdhttp.MethodPost, "/api/auth/reset-confirm", false, "auth controller has no guard"},
		{stdhttp.MethodGet, "/api/auth/oauth/github/start", false, "oauth start is public"},
		{stdhttp.MethodGet, "/api/auth/oauth/github/callback", false, "oauth callback is public"},
		{stdhttp.MethodGet, "/api/messages/" + uuid, false, "32-hex uuid is public"},
		{stdhttp.MethodGet, "/api/messages/123/status", true, "numeric id status is guarded"},
		{stdhttp.MethodGet, "/api/messages/" + uuid + "/status", false, "32-hex uuid status is public"},
		{stdhttp.MethodPost, "/api/messages/" + uuid, true, "non-GET is guarded"},

		{stdhttp.MethodPost, "/push/alice", false, "push path is outside /api"},
		{stdhttp.MethodPost, "/api/v1/push/alice", false, "push api alias has no guard"},
		{stdhttp.MethodPost, "/webhook/hook", false, "webhook trigger path has no guard"},
		{stdhttp.MethodGet, "/assets/app.js", false, "static assets never see the guard"},
	}
	for _, tc := range cases {
		if got := sessionGuarded(tc.method, tc.path); got != tc.want {
			t.Errorf("sessionGuarded(%s %s) = %v, want %v (%s)",
				tc.method, tc.path, got, tc.want, tc.why)
		}
	}
}

// ---------------------------------------------------------------------------
// RequireActor order
// ---------------------------------------------------------------------------

func TestSessionRequireActor(t *testing.T) {
	base := func() Actor {
		return Actor{ID: 1, Username: "u", Role: "user", Status: "active"}
	}
	req := func(method, path string, actor *Actor) *stdhttp.Request {
		r := httptest.NewRequest(method, path, nil)
		if actor != nil {
			r = r.WithContext(WithActor(r.Context(), *actor))
		}
		return r
	}

	t.Run("anonymous is 401", func(t *testing.T) {
		_, err := RequireActor(req(stdhttp.MethodGet, "/api/messages", nil))
		if err == nil || err.Code != CodeUnauthorized || err.HTTPStatus() != 401 {
			t.Fatalf("got %v, want 401 UNAUTHORIZED", err)
		}
		if err.Message != "未登录或会话已过期" {
			t.Errorf("message = %q, want Node text", err.Message)
		}
	})

	t.Run("disabled is 403 USER_DISABLED", func(t *testing.T) {
		actor := base()
		actor.Status = "disabled"
		_, err := RequireActor(req(stdhttp.MethodGet, "/api/messages", &actor))
		if err == nil || err.Code != CodeUserDisabled || err.HTTPStatus() != 403 {
			t.Fatalf("got %v, want 403 USER_DISABLED", err)
		}
	})

	t.Run("must change password blocks business routes", func(t *testing.T) {
		actor := base()
		actor.MustChangePassword = true
		_, err := RequireActor(req(stdhttp.MethodGet, "/api/messages", &actor))
		if err == nil || err.Code != CodePasswordChangeRequired || err.HTTPStatus() != 403 {
			t.Fatalf("got %v, want 403 PASSWORD_CHANGE_REQUIRED", err)
		}
		if err.Message != "请先修改密码" {
			t.Errorf("message = %q, want Node text", err.Message)
		}
	})

	t.Run("must change password allows the two exceptions", func(t *testing.T) {
		actor := base()
		actor.MustChangePassword = true
		if _, err := RequireActor(req(stdhttp.MethodPatch, "/api/me", &actor)); err != nil {
			t.Errorf("PATCH /api/me = %v, want nil", err)
		}
		if _, err := RequireActor(req(stdhttp.MethodPost, "/api/auth/logout", &actor)); err != nil {
			t.Errorf("POST /api/auth/logout = %v, want nil", err)
		}
		if _, err := RequireActor(req(stdhttp.MethodGet, "/api/me", &actor)); err == nil {
			t.Error("GET /api/me allowed, want 403 PASSWORD_CHANGE_REQUIRED")
		}
	})

	t.Run("active user passes", func(t *testing.T) {
		actor := base()
		if _, err := RequireActor(req(stdhttp.MethodGet, "/api/messages", &actor)); err != nil {
			t.Fatalf("active user rejected: %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// Fixture helpers
// ---------------------------------------------------------------------------

// sessionTestDB opens a fresh SQLite file and applies the embedded Prisma
// migrations, so the generated queries run against the real schema.
func sessionTestDB(t *testing.T) *sql.DB {
	t.Helper()
	return sessionTestDBAt(t, filepath.Join(t.TempDir(), "session.db"))
}

func sessionTestDBAt(t *testing.T, path string) *sql.DB {
	t.Helper()
	handle, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	handle.SetMaxOpenConns(1)
	handle.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = handle.Close() })

	if _, err := db.ApplyMigrations(context.Background(), handle); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	return handle
}

// sessionNewUser inserts a user through the generated CreateUser query.
func sessionNewUser(t *testing.T, handle *sql.DB, username string, mustChange bool) db.User {
	t.Helper()
	user, err := db.New(handle).CreateUser(context.Background(), db.CreateUserParams{
		Username:           username,
		DisplayName:        strings.ToUpper(username[:1]) + username[1:],
		PasswordHash:       sql.NullString{String: "hash", Valid: true},
		Role:               "user",
		Email:              sql.NullString{String: username + "@example.com", Valid: true},
		MustChangePassword: mustChange,
		AllowSaveMessage:   true,
		CreatedAt:          time.Now().UnixMilli(),
	})
	if err != nil {
		t.Fatalf("create user %s: %v", username, err)
	}
	return user
}

// sessionExec runs a fixture UPDATE (columns CreateUser cannot set).
func sessionExec(t *testing.T, handle *sql.DB, stmt string, args ...any) {
	t.Helper()
	if _, err := handle.Exec(stmt, args...); err != nil {
		t.Fatalf("fixture exec %q: %v", stmt, err)
	}
}

// sessionResult is what the wrapped handler observed.
type sessionResult struct {
	status    int
	body      string
	actor     Actor
	hasActor  bool
	reachNext bool
}

// sessionRun sends one request through SessionMiddleware with a recording
// handler. cookie/bearer may be empty.
func sessionRun(t *testing.T, s *Server, method, path string, cookie *stdhttp.Cookie, bearer string) sessionResult {
	t.Helper()
	res := sessionResult{status: 200}
	next := stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		res.reachNext = true
		if actor, ok := ActorFrom(r.Context()); ok {
			res.actor, res.hasActor = actor, true
		}
		w.WriteHeader(stdhttp.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	})

	req := httptest.NewRequest(method, path, nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	s.SessionMiddleware(next).ServeHTTP(rec, req)

	res.status = rec.Code
	res.body = rec.Body.String()
	return res
}

func sessionCookieValue(t *testing.T, userID int64, expMs int64) *stdhttp.Cookie {
	t.Helper()
	return &stdhttp.Cookie{Name: SessionCookieName, Value: SignSession(userID, expMs)}
}

// sessionErrorBody decodes the failure body written by WriteError into the
// package's errorEnvelope shape.
func sessionErrorBody(t *testing.T, body string) errorEnvelope {
	t.Helper()
	var envelope errorEnvelope
	if err := json.Unmarshal([]byte(body), &envelope); err != nil {
		t.Fatalf("decode error body %q: %v", body, err)
	}
	if envelope.Success {
		t.Fatalf("error body has success=true: %q", body)
	}
	return envelope
}

// ---------------------------------------------------------------------------
// Middleware gate matrix
// ---------------------------------------------------------------------------

func TestSessionMiddlewareGate(t *testing.T) {
	t.Setenv("SESSION_SECRET", sessionInteropSecret)
	t.Setenv("ENCRYPTION_KEY", sessionInteropSecret)
	t.Setenv("COOKIE_SECURE", "")

	handle := sessionTestDB(t)
	s := &Server{deps: Deps{DB: handle}}

	normal := sessionNewUser(t, handle, "normal", false)
	mustChange := sessionNewUser(t, handle, "mustchange", true)

	expMs := time.Now().Add(SessionTTL).UnixMilli()
	mustChangeCookie := sessionCookieValue(t, mustChange.ID, expMs)
	normalCookie := sessionCookieValue(t, normal.ID, expMs)

	// The header row of the evidence matrix.
	t.Log("gate matrix: route | mustChangePassword=true | expected | result")

	type gateCase struct {
		name       string
		method     string
		path       string
		cookie     *stdhttp.Cookie
		wantStatus int
		wantCode   string // "" → handler ran (200, no error envelope)
		wantActor  bool
	}
	cases := []gateCase{
		{"PATCH /api/me allowed", stdhttp.MethodPatch, "/api/me", mustChangeCookie, 200, "", true},
		{"POST /api/auth/logout allowed", stdhttp.MethodPost, "/api/auth/logout", mustChangeCookie, 200, "", true},
		{"GET /api/messages blocked", stdhttp.MethodGet, "/api/messages", mustChangeCookie, 403, "PASSWORD_CHANGE_REQUIRED", false},
		{"POST /api/messages blocked", stdhttp.MethodPost, "/api/messages", mustChangeCookie, 403, "PASSWORD_CHANGE_REQUIRED", false},
		{"GET /api/me blocked", stdhttp.MethodGet, "/api/me", mustChangeCookie, 403, "PASSWORD_CHANGE_REQUIRED", false},
		{"GET /api/users blocked", stdhttp.MethodGet, "/api/users", mustChangeCookie, 403, "PASSWORD_CHANGE_REQUIRED", false},
		{"PATCH /api/me/ blocked (strict path)", stdhttp.MethodPatch, "/api/me/", mustChangeCookie, 403, "PASSWORD_CHANGE_REQUIRED", false},
		{"GET /api/public/branding exempt", stdhttp.MethodGet, "/api/public/branding", mustChangeCookie, 200, "", true},
		{"GET /api/health exempt", stdhttp.MethodGet, "/api/health", mustChangeCookie, 200, "", true},
		{"POST /api/auth/login exempt", stdhttp.MethodPost, "/api/auth/login", mustChangeCookie, 200, "", true},
		{"GET /api/messages/{uuid} exempt", stdhttp.MethodGet, "/api/messages/0123456789abcdef0123456789abcdef", mustChangeCookie, 200, "", true},
		{"normal user GET /api/messages", stdhttp.MethodGet, "/api/messages", normalCookie, 200, "", true},
		{"anonymous GET /api/messages reaches handler", stdhttp.MethodGet, "/api/messages", nil, 200, "", false},
		{"anonymous PATCH /api/me reaches handler", stdhttp.MethodPatch, "/api/me", nil, 200, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := sessionRun(t, s, tc.method, tc.path, tc.cookie, "")
			if res.status != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", res.status, tc.wantStatus, res.body)
			}
			if tc.wantCode != "" {
				envelope := sessionErrorBody(t, res.body)
				if envelope.Code != tc.wantCode {
					t.Fatalf("code = %q, want %q; body=%s", envelope.Code, tc.wantCode, res.body)
				}
				if res.reachNext {
					t.Fatal("handler ran despite the gate")
				}
			} else if !res.reachNext {
				t.Fatalf("handler did not run, status=%d body=%s", res.status, res.body)
			}
			if res.hasActor != tc.wantActor {
				t.Fatalf("hasActor = %v, want %v", res.hasActor, tc.wantActor)
			}
			t.Logf("  %-40s %-6s %-28s -> %d %s", tc.name, tc.method, tc.path, res.status, tc.wantCode)
		})
	}

	t.Run("anonymous + RequireActor is 401", func(t *testing.T) {
		// Handlers (not the middleware) turn an anonymous request into 401.
		req := httptest.NewRequest(stdhttp.MethodGet, "/api/messages", nil)
		actor, apiErr := RequireActor(req)
		if actor.ID != 0 {
			t.Errorf("actor = %+v, want zero", actor)
		}
		if apiErr == nil || apiErr.HTTPStatus() != 401 || apiErr.Code != CodeUnauthorized {
			t.Fatalf("got %v, want 401 UNAUTHORIZED", apiErr)
		}
	})
}

// ---------------------------------------------------------------------------
// sessionsRevokedAt
// ---------------------------------------------------------------------------

func TestSessionRevokedAt(t *testing.T) {
	t.Setenv("SESSION_SECRET", sessionInteropSecret)
	t.Setenv("COOKIE_SECURE", "")

	handle := sessionTestDB(t)
	s := &Server{deps: Deps{DB: handle}}

	// issuedAt is derived from exp exactly as session.ts:47-53 does:
	// sessionExp - SESSION_TTL_MS < revokedAt → invalid.
	expMs := time.Now().Add(SessionTTL).UnixMilli()
	issuedAt := expMs - sessionTTLMs

	type case_ struct {
		name       string
		revokedAt  int64
		wantValid  bool
		wantReason string
	}
	cases := []case_{
		{"revokedAt one ms after issuedAt", issuedAt + 1, false, "session issued before revocation"},
		{"revokedAt far after issuedAt", issuedAt + 60_000, false, "session issued before revocation"},
		{"revokedAt equal to issuedAt", issuedAt, true, "boundary is strict <, equal stays valid"},
		{"revokedAt one ms before issuedAt", issuedAt - 1, true, "session issued after revocation"},
		{"revokedAt far in the past", issuedAt - 86_400_000, true, "session issued after revocation"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			user := sessionNewUser(t, handle, "revoked"+string(rune('a'+i)), false)
			sessionExec(t, handle,
				`UPDATE "User" SET "sessionsRevokedAt" = ? WHERE "id" = ?`, tc.revokedAt, user.ID)

			res := sessionRun(t, s, stdhttp.MethodGet, "/api/messages", sessionCookieValue(t, user.ID, expMs), "")
			if res.status != 200 {
				t.Fatalf("status = %d, want 200 (middleware must not 401); body=%s", res.status, res.body)
			}
			if res.hasActor != tc.wantValid {
				t.Fatalf("hasActor = %v, want %v (%s)", res.hasActor, tc.wantValid, tc.wantReason)
			}
			if tc.wantValid && res.actor.ID != user.ID {
				t.Errorf("actor.ID = %d, want %d", res.actor.ID, user.ID)
			}
			t.Logf("  revokedAt=%d issuedAt=%d → authenticated=%v (%s)",
				tc.revokedAt, issuedAt, res.hasActor, tc.wantReason)
		})
	}

	t.Run("Bearer has no exp and skips revocation", func(t *testing.T) {
		user := sessionNewUser(t, handle, "bearerrevoked", false)
		// Revocation in the future, but the Bearer path must ignore it because
		// Node only applies the check when sessionExp !== null.
		sessionExec(t, handle,
			`UPDATE "User" SET "sessionsRevokedAt" = ?, "accessToken" = ? WHERE "id" = ?`,
			time.Now().Add(time.Hour).UnixMilli(), sessionEncryptToken(t, sessionBearerToken), user.ID)

		res := sessionRun(t, s, stdhttp.MethodGet, "/api/messages", nil, sessionBearerToken)
		if !res.hasActor || res.actor.ID != user.ID {
			t.Fatalf("Bearer session rejected: hasActor=%v actor=%+v", res.hasActor, res.actor)
		}
	})
}

// sessionEncryptToken encrypts with the package's Encrypt (ENCRYPTION_KEY is
// pinned by the calling test).
func sessionEncryptToken(t *testing.T, token string) string {
	t.Helper()
	ciphertext, err := Encrypt(token)
	if err != nil {
		t.Fatalf("Encrypt(%q): %v", token, err)
	}
	return ciphertext
}

// ---------------------------------------------------------------------------
// Anonymous and Bearer paths
// ---------------------------------------------------------------------------

func TestSessionBearer(t *testing.T) {
	t.Setenv("SESSION_SECRET", sessionInteropSecret)
	t.Setenv("ENCRYPTION_KEY", sessionInteropSecret)

	handle := sessionTestDB(t)
	s := &Server{deps: Deps{DB: handle}}

	user := sessionNewUser(t, handle, "bearer", false)
	sessionExec(t, handle,
		`UPDATE "User" SET "accessToken" = ? WHERE "id" = ?`, sessionEncryptToken(t, sessionBearerToken), user.ID)

	t.Run("valid token authenticates", func(t *testing.T) {
		res := sessionRun(t, s, stdhttp.MethodGet, "/api/messages", nil, sessionBearerToken)
		if !res.hasActor || res.actor.ID != user.ID {
			t.Fatalf("Bearer rejected: hasActor=%v actor=%+v", res.hasActor, res.actor)
		}
		if res.actor.AccessToken.String == "" {
			t.Error("Actor.AccessToken is empty, want the stored ciphertext")
		}
	})

	t.Run("wrong token is anonymous", func(t *testing.T) {
		res := sessionRun(t, s, stdhttp.MethodGet, "/api/messages", nil, "ffffffffffffffffffffffffffffffff")
		if res.hasActor {
			t.Fatalf("wrong Bearer token authenticated as %+v", res.actor)
		}
	})

	t.Run("wrong length is ignored", func(t *testing.T) {
		res := sessionRun(t, s, stdhttp.MethodGet, "/api/messages", nil, strings.Repeat("a", 31))
		if res.hasActor {
			t.Fatalf("31-char Bearer token authenticated as %+v", res.actor)
		}
	})

	t.Run("cookie wins over Bearer", func(t *testing.T) {
		other := sessionNewUser(t, handle, "cookieuser", false)
		expMs := time.Now().Add(SessionTTL).UnixMilli()
		res := sessionRun(t, s, stdhttp.MethodGet, "/api/messages",
			sessionCookieValue(t, other.ID, expMs), sessionBearerToken)
		if !res.hasActor || res.actor.ID != other.ID {
			t.Fatalf("actor = %+v, want cookie user %d", res.actor, other.ID)
		}
	})

	t.Run("mustChangePassword gates Bearer sessions too", func(t *testing.T) {
		gated := sessionNewUser(t, handle, "bearergated", true)
		token := "fedcba9876543210fedcba9876543210"
		sessionExec(t, handle,
			`UPDATE "User" SET "accessToken" = ? WHERE "id" = ?`, sessionEncryptToken(t, token), gated.ID)

		res := sessionRun(t, s, stdhttp.MethodGet, "/api/messages", nil, token)
		if res.status != 403 {
			t.Fatalf("status = %d, want 403; body=%s", res.status, res.body)
		}
		if envelope := sessionErrorBody(t, res.body); envelope.Code != string(CodePasswordChangeRequired) {
			t.Fatalf("code = %q, want PASSWORD_CHANGE_REQUIRED", envelope.Code)
		}
	})
}

func TestSessionAnonymous(t *testing.T) {
	t.Setenv("SESSION_SECRET", sessionInteropSecret)

	handle := sessionTestDB(t)
	s := &Server{deps: Deps{DB: handle}}

	t.Run("no cookie no header", func(t *testing.T) {
		res := sessionRun(t, s, stdhttp.MethodGet, "/api/messages", nil, "")
		if res.status != 200 || res.hasActor || !res.reachNext {
			t.Fatalf("status=%d hasActor=%v reached=%v, want 200/false/true", res.status, res.hasActor, res.reachNext)
		}
	})

	t.Run("garbage cookie", func(t *testing.T) {
		res := sessionRun(t, s, stdhttp.MethodGet, "/api/messages",
			&stdhttp.Cookie{Name: SessionCookieName, Value: "garbage"}, "")
		if res.status != 200 || res.hasActor {
			t.Fatalf("status=%d hasActor=%v, want anonymous", res.status, res.hasActor)
		}
	})

	t.Run("expired cookie", func(t *testing.T) {
		user := sessionNewUser(t, handle, "expired", false)
		expMs := time.Now().Add(-time.Minute).UnixMilli()
		res := sessionRun(t, s, stdhttp.MethodGet, "/api/messages", sessionCookieValue(t, user.ID, expMs), "")
		if res.status != 200 || res.hasActor {
			t.Fatalf("status=%d hasActor=%v, want anonymous", res.status, res.hasActor)
		}
	})

	t.Run("unknown user", func(t *testing.T) {
		expMs := time.Now().Add(SessionTTL).UnixMilli()
		res := sessionRun(t, s, stdhttp.MethodGet, "/api/messages", sessionCookieValue(t, 999999, expMs), "")
		if res.status != 200 || res.hasActor {
			t.Fatalf("status=%d hasActor=%v, want anonymous", res.status, res.hasActor)
		}
	})

	t.Run("disabled user", func(t *testing.T) {
		// Node's findFirst filters status='active', so a disabled user is
		// indistinguishable from an unknown session → 401 at the handler.
		user := sessionNewUser(t, handle, "disabled", false)
		sessionExec(t, handle, `UPDATE "User" SET "status" = 'disabled' WHERE "id" = ?`, user.ID)
		expMs := time.Now().Add(SessionTTL).UnixMilli()
		res := sessionRun(t, s, stdhttp.MethodGet, "/api/messages", sessionCookieValue(t, user.ID, expMs), "")
		if res.status != 200 || res.hasActor {
			t.Fatalf("disabled user status=%d hasActor=%v, want anonymous", res.status, res.hasActor)
		}
	})

	t.Run("soft-deleted user", func(t *testing.T) {
		user := sessionNewUser(t, handle, "deleted", false)
		sessionExec(t, handle, `UPDATE "User" SET "deletedAt" = ? WHERE "id" = ?`, time.Now().UnixMilli(), user.ID)
		expMs := time.Now().Add(SessionTTL).UnixMilli()
		res := sessionRun(t, s, stdhttp.MethodGet, "/api/messages", sessionCookieValue(t, user.ID, expMs), "")
		if res.status != 200 || res.hasActor {
			t.Fatalf("deleted user status=%d hasActor=%v, want anonymous", res.status, res.hasActor)
		}
	})

	t.Run("non-api path skipped entirely", func(t *testing.T) {
		user := sessionNewUser(t, handle, "pushuser", false)
		expMs := time.Now().Add(SessionTTL).UnixMilli()
		res := sessionRun(t, s, stdhttp.MethodPost, "/push/pushuser", sessionCookieValue(t, user.ID, expMs), "")
		if res.status != 200 || res.hasActor {
			t.Fatalf("status=%d hasActor=%v, want no session work on /push", res.status, res.hasActor)
		}
	})
}

// ---------------------------------------------------------------------------
// Server-side failure
// ---------------------------------------------------------------------------

func TestSessionServerError(t *testing.T) {
	t.Setenv("SESSION_SECRET", sessionInteropSecret)

	handle := sessionTestDB(t)
	user := sessionNewUser(t, handle, "broken", false)
	expMs := time.Now().Add(SessionTTL).UnixMilli()
	cookie := sessionCookieValue(t, user.ID, expMs)

	// Close the pool: GetUserForSession fails. A guarded route must answer 500
	// INTERNAL_ERROR (Node would let the Prisma error reach the exception
	// filter); a public route must fall through anonymously because Node's
	// public controllers never resolve a session at all (health stays able to
	// report database=degraded).
	if err := handle.Close(); err != nil {
		t.Fatalf("close fixture db: %v", err)
	}
	s := &Server{deps: Deps{DB: handle}}

	t.Run("guarded route is 500", func(t *testing.T) {
		res := sessionRun(t, s, stdhttp.MethodGet, "/api/messages", cookie, "")
		if res.status != 500 {
			t.Fatalf("status = %d, want 500; body=%s", res.status, res.body)
		}
		if envelope := sessionErrorBody(t, res.body); envelope.Code != string(CodeInternalError) {
			t.Fatalf("code = %q, want INTERNAL_ERROR", envelope.Code)
		}
	})

	t.Run("public route degrades to anonymous", func(t *testing.T) {
		for _, path := range []string{"/api/health", "/api/version", "/api/public/branding"} {
			res := sessionRun(t, s, stdhttp.MethodGet, path, cookie, "")
			if res.status != 200 || res.hasActor || !res.reachNext {
				t.Fatalf("%s: status=%d hasActor=%v reached=%v, want 200/anonymous", path, res.status, res.hasActor, res.reachNext)
			}
		}
	})
}
