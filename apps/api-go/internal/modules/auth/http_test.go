// End-to-end tests for the auth module, driven through the real HTTP stack
// (internal/http.NewServer) so the middleware, the response envelope and the
// cookie serialisation are all exercised, not just the business rules.
//
// The package is auth_test rather than auth on purpose: it needs the scrypt
// helpers from internal/http (T2.3), which imports this package — an external
// test package may import it back, a same-package test file may not.
//
// Every case name carries the [go] suffix, as stage 3 requires, and the cases
// mirror apps/api/test/contract.e2e.spec.ts.
package auth_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	apihttp "github.com/leunghope/nectarpush/apps/api-go/internal/http"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/auth"
)

// Node-generated scrypt hashes for the interop case. They were produced by
// apps/api/src/common/crypto.ts hashPassword (scrypt N=16384, r=8, p=1, keyLen
// 64, format saltHex.hashHex):
//
//	const crypto = require('crypto');
//	const salt = crypto.randomBytes(16);
//	salt.toString('hex') + '.' + crypto.scryptSync(password, salt, 64).toString('hex')
//
// The fixed-salt vector uses salt 00112233…eeff so the value is reproducible.
const (
	// nodeHashNodePass42 is hashPassword('NodePass-42') with a random salt.
	nodeHashNodePass42 = "ef5a4d9f91d315d0cf6fc0bde99d6ba1.bc1ec71768f54931504b4c8380657472f9eb341768456efbc8ace181e719affc004553a2332a54cfc83713895ac36d9949d9d0bbbd7d83f8326cafd555d8affb"
	// nodeHashNodePass42Fixed is hashPassword('NodePass-42') with nodeFixedSalt.
	nodeHashNodePass42Fixed = "00112233445566778899aabbccddeeff.a610500488a508d8b35641bca6d3310f250eb91a58067835f48d82faa3e7684dbc017d49ab59d86b71ad01970a38c62966abb09063f97dcc04ae56f104ea6486"
)

// newTestDB opens a fresh SQLite file with the embedded Prisma migrations, the
// same fixture internal/modules/public/public_test.go uses.
func newTestDB(t *testing.T) *sql.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "auth.db")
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

// seedUser writes a user row the way prisma/seed.service.ts does for root.
func seedUser(t *testing.T, handle *sql.DB, params struct {
	username, password, role, email, displayName string
	mustChangePassword                           bool
}) db.User {
	t.Helper()
	queries := db.New(handle)
	passwordHash, err := apihttp.HashPassword(params.password)
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	if params.role == "" {
		params.role = "user"
	}
	if params.displayName == "" {
		params.displayName = params.username
	}
	user, err := queries.CreateUser(context.Background(), db.CreateUserParams{
		Username:               params.username,
		DisplayName:            params.displayName,
		PasswordHash:           sql.NullString{String: passwordHash, Valid: true},
		Role:                   params.role,
		Email:                  sql.NullString{String: params.email, Valid: params.email != ""},
		MustChangePassword:     params.mustChangePassword,
		AllowSendEmailToOthers: params.role == "root",
		AllowSaveMessage:       true,
		CreatedAt:              time.Now().UnixMilli(),
	})
	if err != nil {
		t.Fatalf("create user %q: %v", params.username, err)
	}
	return user
}

// seedRoot mirrors the first-boot seed: root/123456 with mustChangePassword.
func seedRoot(t *testing.T, handle *sql.DB) db.User {
	t.Helper()
	return seedUser(t, handle, struct {
		username, password, role, email, displayName string
		mustChangePassword                           bool
	}{username: "root", password: "123456", role: "root", displayName: "root", mustChangePassword: true})
}

// newAPI builds the production handler over handle. The auth bucket allows 20
// requests per 20 minutes, so the process-wide limiter is reset per test;
// SESSION_SECRET is fixed to keep the signed value deterministic.
func newAPI(t *testing.T, handle *sql.DB) *httptest.Server {
	t.Helper()
	t.Setenv("SESSION_SECRET", "test-session-secret")
	apihttp.ResetRateLimits()
	server := httptest.NewServer(apihttp.NewServer(
		apihttp.Config{Version: "test", DatabaseURL: "test"},
		apihttp.Deps{DB: handle},
	))
	t.Cleanup(server.Close)
	return server
}

// response is one observed HTTP reply.
type response struct {
	status  int
	body    []byte
	headers http.Header
}

// cookies returns the parsed Set-Cookie headers.
func (r response) cookies() []*http.Cookie {
	return (&http.Response{Header: r.headers}).Cookies()
}

// cookie finds a Set-Cookie by name.
func (r response) cookie(t *testing.T, name string) *http.Cookie {
	t.Helper()
	for _, cookie := range r.cookies() {
		if cookie.Name == name {
			return cookie
		}
	}
	t.Fatalf("no %q cookie in %v", name, r.headers.Values("Set-Cookie"))
	return nil
}

// json decodes the body into a generic map.
func (r response) json(t *testing.T) map[string]any {
	t.Helper()
	decoded := map[string]any{}
	if err := json.Unmarshal(r.body, &decoded); err != nil {
		t.Fatalf("decode %s: %v", r.body, err)
	}
	return decoded
}

// text returns the body as a string.
func (r response) text() string { return string(r.body) }

// client issues requests, optionally keeping cookies.
type client struct {
	t      *testing.T
	server *httptest.Server
	http   *http.Client
}

// newClient returns a cookie-keeping client.
func newClient(t *testing.T, server *httptest.Server) *client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookie jar: %v", err)
	}
	return &client{t: t, server: server, http: &http.Client{Jar: jar}}
}

// do sends a JSON request and reads the whole response.
func (c *client) do(method, path, body string) response {
	c.t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	request, err := http.NewRequest(method, c.server.URL+path, reader)
	if err != nil {
		c.t.Fatalf("new request %s %s: %v", method, path, err)
	}
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	reply, err := c.http.Do(request)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = reply.Body.Close() }()
	payload, err := io.ReadAll(reply.Body)
	if err != nil {
		c.t.Fatalf("read body: %v", err)
	}
	return response{status: reply.StatusCode, body: payload, headers: reply.Header}
}

// post is a JSON POST.
func (c *client) post(path, body string) response { return c.do(http.MethodPost, path, body) }

// get is a GET without a body.
func (c *client) get(path string) response { return c.do(http.MethodGet, path, "") }

// login posts credentials and returns the reply.
func (c *client) login(username, password string) response {
	c.t.Helper()
	payload, err := json.Marshal(map[string]string{"username": username, "password": password})
	if err != nil {
		c.t.Fatalf("marshal login: %v", err)
	}
	return c.post("/api/auth/login", string(payload))
}

// TestLoginSuccessCookieAttributes [go] mirrors the root-login assertions of
// contract.e2e.spec.ts plus the cookie attribute table of Q-08: path, HttpOnly,
// SameSite=Lax, Max-Age=604800 and no Secure over plain HTTP.
func TestLoginSuccessCookieAttributes(t *testing.T) {
	handle := newTestDB(t)
	root := seedRoot(t, handle)
	server := newAPI(t, handle)
	c := newClient(t, server)

	reply := c.login("root", "123456")
	if reply.status != http.StatusOK {
		t.Fatalf("status = %d, body = %s", reply.status, reply.text())
	}
	body := reply.json(t)
	if body["success"] != true || body["message"] != "" {
		t.Errorf("envelope = %v, want {success:true,message:\"\"}", body)
	}
	data, ok := body["data"].(map[string]any)
	if !ok {
		t.Fatalf("data = %v, want an object", body["data"])
	}
	if data["must_change_password"] != true {
		t.Errorf("data.must_change_password = %v, want true", data["must_change_password"])
	}
	user, ok := data["user"].(map[string]any)
	if !ok {
		t.Fatalf("data.user = %v", data["user"])
	}
	if user["username"] != "root" || user["role"] != "root" || user["status"] != "active" {
		t.Errorf("user = %v", user)
	}
	if user["must_change_password"] != true {
		t.Errorf("user.must_change_password = %v, want true", user["must_change_password"])
	}
	if user["deleted_at"] != nil {
		t.Errorf("user.deleted_at = %v, want nil", user["deleted_at"])
	}
	permissions, ok := user["permissions"].(map[string]any)
	if !ok || permissions["send_email_to_others"] != true || permissions["save_message"] != true {
		t.Errorf("user.permissions = %v", user["permissions"])
	}
	// created_at must render like toISOString: three fractional digits + Z.
	createdAt, _ := user["created_at"].(string)
	if !strings.HasSuffix(createdAt, "Z") || len(createdAt) != len("2006-01-02T15:04:05.000Z") {
		t.Errorf("user.created_at = %q, want an ISO string with milliseconds", createdAt)
	}

	cookie := reply.cookie(t, "np_session")
	if cookie.Path != "/" {
		t.Errorf("cookie Path = %q, want /", cookie.Path)
	}
	if !cookie.HttpOnly {
		t.Error("cookie HttpOnly = false, want true")
	}
	if cookie.SameSite != http.SameSiteLaxMode {
		t.Errorf("cookie SameSite = %v, want Lax", cookie.SameSite)
	}
	if cookie.MaxAge != 604800 {
		t.Errorf("cookie MaxAge = %d, want 604800", cookie.MaxAge)
	}
	if cookie.Secure {
		t.Error("cookie Secure = true, want false over http with no COOKIE_SECURE")
	}
	// The value is <userId>.<expMs>.<sig> and must verify against the secret.
	userID, expMs, ok := apihttp.ParseSession(cookie.Value)
	if !ok {
		t.Fatalf("session cookie did not verify: %q", cookie.Value)
	}
	if userID != root.ID {
		t.Errorf("cookie user id = %d, want %d", userID, root.ID)
	}
	ttl := expMs - time.Now().UnixMilli()
	if ttl < 7*24*3600*1000-60000 || ttl > 7*24*3600*1000 {
		t.Errorf("cookie ttl = %dms, want ~7 days", ttl)
	}
}

// TestCookieSecureVariants [go] is the Q-08 table: COOKIE_SECURE wins when set,
// otherwise PUBLIC_BASE_URL decides.
func TestCookieSecureVariants(t *testing.T) {
	cases := []struct {
		name         string
		cookieSecure string
		publicBase   string
		wantSecure   bool
	}{
		{"default over http", "", "", false},
		{"COOKIE_SECURE=true", "true", "", true},
		{"COOKIE_SECURE=false", "false", "https://example.com", false},
		{"PUBLIC_BASE_URL https", "", "https://example.com", true},
		{"PUBLIC_BASE_URL http", "", "http://example.com", false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			handle := newTestDB(t)
			seedRoot(t, handle)
			t.Setenv("COOKIE_SECURE", testCase.cookieSecure)
			t.Setenv("PUBLIC_BASE_URL", testCase.publicBase)
			server := newAPI(t, handle)
			reply := newClient(t, server).login("root", "123456")
			if reply.status != http.StatusOK {
				t.Fatalf("status = %d, body = %s", reply.status, reply.text())
			}
			if got := reply.cookie(t, "np_session").Secure; got != testCase.wantSecure {
				t.Errorf("Secure = %v, want %v", got, testCase.wantSecure)
			}
		})
	}
}

// TestLoginFailures [go] checks that a wrong password and an unknown username
// are indistinguishable: same status, same code, same message.
func TestLoginFailures(t *testing.T) {
	handle := newTestDB(t)
	seedUser(t, handle, struct {
		username, password, role, email, displayName string
		mustChangePassword                           bool
	}{username: "alice", password: "alice-pass-1"})
	server := newAPI(t, handle)

	cases := []struct {
		name     string
		username string
		password string
	}{
		{"wrong password", "alice", "not-the-password"},
		{"unknown user", "nobody", "whatever-1"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			reply := newClient(t, server).login(testCase.username, testCase.password)
			if reply.status != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401 (body %s)", reply.status, reply.text())
			}
			body := reply.json(t)
			if body["code"] != "UNAUTHORIZED" {
				t.Errorf("code = %v, want UNAUTHORIZED", body["code"])
			}
			if body["message"] != "用户名或密码错误" {
				t.Errorf("message = %v", body["message"])
			}
			if _, present := body["data"]; present {
				t.Errorf("failure envelope must not carry data: %v", body)
			}
			if len(reply.headers.Values("Set-Cookie")) != 0 {
				t.Errorf("failed login set a cookie: %v", reply.headers.Values("Set-Cookie"))
			}
		})
	}
}

// TestLoginValidation [go] covers the Zod branch: the login schema is
// min(1).max(20) on the password, so a short password reaches the service and
// fails there, while an empty one is a 422.
func TestLoginValidation(t *testing.T) {
	handle := newTestDB(t)
	seedRoot(t, handle)
	server := newAPI(t, handle)

	t.Run("empty body is 422", func(t *testing.T) {
		reply := newClient(t, server).post("/api/auth/login", `{}`)
		if reply.status != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422 (body %s)", reply.status, reply.text())
		}
		body := reply.json(t)
		if body["code"] != "VALIDATION_FAILED" {
			t.Errorf("code = %v", body["code"])
		}
		if body["message"] != "参数校验失败：username Required；password Required" {
			t.Errorf("message = %v", body["message"])
		}
		details, ok := body["details"].([]any)
		if !ok || len(details) != 2 {
			t.Fatalf("details = %v", body["details"])
		}
	})

	t.Run("short password is a 401 not a 422", func(t *testing.T) {
		reply := newClient(t, server).login("root", "abc")
		if reply.status != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401 (body %s)", reply.status, reply.text())
		}
	})

	// The upper bound is enforced by Zod before the service runs, so a 21
	// character password is a 422 rather than a 401.
	t.Run("password over 20 characters is 422", func(t *testing.T) {
		reply := newClient(t, server).login("root", strings.Repeat("x", 21))
		if reply.status != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422 (body %s)", reply.status, reply.text())
		}
		body := reply.json(t)
		if body["code"] != "VALIDATION_FAILED" {
			t.Errorf("code = %v", body["code"])
		}
		if body["message"] != "参数校验失败：password String must contain at most 20 character(s)" {
			t.Errorf("message = %v", body["message"])
		}
	})
}

// TestLoginDisabledUser [go] checks the order: the password is verified first,
// so a disabled account still answers 401 for a wrong password.
func TestLoginDisabledUser(t *testing.T) {
	handle := newTestDB(t)
	user := seedUser(t, handle, struct {
		username, password, role, email, displayName string
		mustChangePassword                           bool
	}{username: "bob", password: "bob-pass-123"})
	if _, err := db.New(handle).UpdateUserManage(context.Background(), db.UpdateUserManageParams{SetStatus: true, Status: "disabled", ID: user.ID}); err != nil {
		t.Fatalf("disable user: %v", err)
	}
	server := newAPI(t, handle)

	wrong := newClient(t, server).login("bob", "nope-nope-1")
	if wrong.status != http.StatusUnauthorized || wrong.json(t)["code"] != "UNAUTHORIZED" {
		t.Fatalf("wrong password on a disabled account = %d %s", wrong.status, wrong.text())
	}

	right := newClient(t, server).login("bob", "bob-pass-123")
	if right.status != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body %s)", right.status, right.text())
	}
	body := right.json(t)
	if body["code"] != "USER_DISABLED" || body["message"] != "用户已被封禁" {
		t.Errorf("body = %v", body)
	}
}

// TestLoginFlagDisabled [go] checks PasswordLoginEnabled.
func TestLoginFlagDisabled(t *testing.T) {
	handle := newTestDB(t)
	seedRoot(t, handle)
	if err := db.New(handle).UpsertOption(context.Background(), db.UpsertOptionParams{Key: "PasswordLoginEnabled", Value: "false"}); err != nil {
		t.Fatalf("upsert option: %v", err)
	}
	server := newAPI(t, handle)
	reply := newClient(t, server).login("root", "123456")
	if reply.status != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body %s)", reply.status, reply.text())
	}
	body := reply.json(t)
	if body["code"] != "FORBIDDEN" || body["message"] != "管理员已关闭密码登录" {
		t.Errorf("body = %v", body)
	}
}

// TestMustChangePasswordGate [go] walks the first-login flow: the 403 gate on
// guarded routes, the two allowed routes, and that logout clears the cookie.
func TestMustChangePasswordGate(t *testing.T) {
	handle := newTestDB(t)
	seedRoot(t, handle)
	server := newAPI(t, handle)

	t.Run("anonymous is 401", func(t *testing.T) {
		reply := newClient(t, server).get("/api/me")
		if reply.status != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401 (body %s)", reply.status, reply.text())
		}
		if reply.json(t)["code"] != "UNAUTHORIZED" {
			t.Errorf("body = %s", reply.text())
		}
	})

	c := newClient(t, server)
	if reply := c.login("root", "123456"); reply.status != http.StatusOK {
		t.Fatalf("login = %d %s", reply.status, reply.text())
	}
	t.Run("guarded route is 403 PASSWORD_CHANGE_REQUIRED", func(t *testing.T) {
		reply := c.get("/api/me")
		if reply.status != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (body %s)", reply.status, reply.text())
		}
		body := reply.json(t)
		if body["code"] != "PASSWORD_CHANGE_REQUIRED" || body["message"] != "请先修改密码" {
			t.Errorf("body = %v", body)
		}
	})

	t.Run("logout is allowed and clears the cookie", func(t *testing.T) {
		reply := c.post("/api/auth/logout", "")
		if reply.status != http.StatusOK {
			t.Fatalf("status = %d (body %s)", reply.status, reply.text())
		}
		if got := reply.text(); got != `{"success":true,"message":"已登出"}` {
			t.Errorf("body = %s", got)
		}
		// net/http parses Max-Age=0 as MaxAge -1, which is its "delete the
		// cookie now" value; assert the wire form as well, because Fastify
		// serialises maxAge:0 as Max-Age=0 and the two must match byte for byte.
		raw := strings.Join(reply.headers.Values("Set-Cookie"), "\n")
		for _, want := range []string{"np_session=", "Max-Age=0", "Expires=Thu, 01 Jan 1970 00:00:00 GMT", "Path=/", "SameSite=Lax"} {
			if !strings.Contains(raw, want) {
				t.Errorf("Set-Cookie missed %q: %s", want, raw)
			}
		}
		if strings.Contains(raw, "HttpOnly") {
			t.Errorf("clear-cookie must not set HttpOnly (Fastify clearCookie omits it): %s", raw)
		}
		cookie := reply.cookie(t, "np_session")
		if cookie.Value != "" {
			t.Errorf("cookie value = %q, want empty", cookie.Value)
		}
		if cookie.MaxAge != -1 {
			t.Errorf("cookie MaxAge = %d, want -1 (parsed from Max-Age=0)", cookie.MaxAge)
		}
		if !cookie.Expires.Equal(time.Unix(0, 0)) {
			t.Errorf("cookie Expires = %v, want 1970-01-01", cookie.Expires)
		}
		if cookie.HttpOnly {
			t.Error("clear-cookie must not set HttpOnly (Fastify clearCookie omits it)")
		}
		if cookie.Path != "/" {
			t.Errorf("cookie Path = %q", cookie.Path)
		}
	})

	t.Run("cookie is dead after logout", func(t *testing.T) {
		reply := c.get("/api/me")
		if reply.status != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401 (body %s)", reply.status, reply.text())
		}
	})
}

// TestRegister [go] covers the register assertions of the contract test plus the
// duplicate branches.
func TestRegister(t *testing.T) {
	handle := newTestDB(t)
	server := newAPI(t, handle)

	reply := newClient(t, server).post("/api/auth/register", `{"username":"e2euser","password":"e2e-pass-42","display_name":"E2E"}`)
	if reply.status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", reply.status, reply.text())
	}
	if got := reply.text(); got != `{"success":true,"message":"注册成功"}` {
		t.Errorf("body = %s", got)
	}
	if len(reply.headers.Values("Set-Cookie")) != 0 {
		t.Errorf("register must not set a session cookie")
	}

	// The new account can log in immediately and is not forced to change its
	// password (only the seeded root is).
	login := newClient(t, server).login("e2euser", "e2e-pass-42")
	if login.status != http.StatusOK {
		t.Fatalf("login = %d %s", login.status, login.text())
	}
	data := login.json(t)["data"].(map[string]any)
	if data["must_change_password"] != false {
		t.Errorf("must_change_password = %v, want false", data["must_change_password"])
	}
	// display_name defaults to the username and the row keeps the DB defaults.
	user := data["user"].(map[string]any)
	if user["display_name"] != "E2E" || user["role"] != "user" || user["status"] != "active" {
		t.Errorf("user = %v", user)
	}
	if permissions := user["permissions"].(map[string]any); permissions["save_message"] != true || permissions["send_email_to_others"] != false {
		t.Errorf("permissions = %v", permissions)
	}

	t.Run("duplicate username is 422 DUPLICATE_NAME", func(t *testing.T) {
		again := newClient(t, server).post("/api/auth/register", `{"username":"e2euser","password":"another-pass-1"}`)
		if again.status != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422 (body %s)", again.status, again.text())
		}
		body := again.json(t)
		if body["code"] != "DUPLICATE_NAME" || body["message"] != "用户名已存在" {
			t.Errorf("body = %v", body)
		}
	})

	t.Run("short password is 422 VALIDATION_FAILED", func(t *testing.T) {
		short := newClient(t, server).post("/api/auth/register", `{"username":"shorty","password":"short"}`)
		if short.status != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d (body %s)", short.status, short.text())
		}
		body := short.json(t)
		if body["code"] != "VALIDATION_FAILED" {
			t.Errorf("code = %v", body["code"])
		}
		if body["message"] != "参数校验失败：password String must contain at least 8 character(s)" {
			t.Errorf("message = %v", body["message"])
		}
	})
}

// TestRegisterEmail [go] checks the email branches with EmailVerificationEnabled
// off: the address is stored, a duplicate address is refused and an email
// channel is created (channels.service.ts ensureEmailChannel).
func TestRegisterEmail(t *testing.T) {
	handle := newTestDB(t)
	server := newAPI(t, handle)

	reply := newClient(t, server).post("/api/auth/register", `{"username":"mailer","password":"mailer-pass-1","email":"mailer@example.com"}`)
	if reply.status != http.StatusOK {
		t.Fatalf("status = %d (body %s)", reply.status, reply.text())
	}
	queries := db.New(handle)
	user, err := queries.GetUserByEmail(context.Background(), "mailer@example.com")
	if err != nil {
		t.Fatalf("user not stored with the email: %v", err)
	}
	channel, err := queries.GetChannelByOwnerAndType(context.Background(), db.GetChannelByOwnerAndTypeParams{OwnerID: user.ID, Type: "email"})
	if err != nil {
		t.Fatalf("email channel not created: %v", err)
	}
	if channel.Name != "email" || !channel.Enabled {
		t.Errorf("channel = %+v, want name email and enabled", channel)
	}
	if channel.Config != `{"account_id":"mailer@example.com"}` {
		t.Errorf("channel config = %s", channel.Config)
	}

	duplicate := newClient(t, server).post("/api/auth/register", `{"username":"mailer2","password":"mailer-pass-2","email":"mailer@example.com"}`)
	if duplicate.status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d (body %s)", duplicate.status, duplicate.text())
	}
	body := duplicate.json(t)
	if body["code"] != "DUPLICATE_NAME" || body["message"] != "邮箱已被绑定" {
		t.Errorf("body = %v", body)
	}
}

// TestRegisterDisabled [go] checks RegisterEnabled.
func TestRegisterDisabled(t *testing.T) {
	handle := newTestDB(t)
	if err := db.New(handle).UpsertOption(context.Background(), db.UpsertOptionParams{Key: "RegisterEnabled", Value: "false"}); err != nil {
		t.Fatalf("upsert option: %v", err)
	}
	server := newAPI(t, handle)
	reply := newClient(t, server).post("/api/auth/register", `{"username":"nobody","password":"nobody-pass-1"}`)
	if reply.status != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body %s)", reply.status, reply.text())
	}
	body := reply.json(t)
	if body["code"] != "FORBIDDEN" || body["message"] != "管理员已关闭注册" {
		t.Errorf("body = %v", body)
	}
}

// TestRegisterRequiresVerification [go] checks the EmailVerificationEnabled
// branches: the flag off answers 403, the flag on demands an email and a code.
func TestRegisterRequiresVerification(t *testing.T) {
	handle := newTestDB(t)

	t.Run("flag off", func(t *testing.T) {
		server := newAPI(t, handle)
		reply := newClient(t, server).post("/api/auth/verification", `{"email":"a@example.com"}`)
		if reply.status != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (body %s)", reply.status, reply.text())
		}
		body := reply.json(t)
		if body["code"] != "FORBIDDEN" || body["message"] != "管理员未开启邮箱验证" {
			t.Errorf("body = %v", body)
		}
	})

	t.Run("flag on without smtp", func(t *testing.T) {
		if err := db.New(handle).UpsertOption(context.Background(), db.UpsertOptionParams{Key: "EmailVerificationEnabled", Value: "true"}); err != nil {
			t.Fatalf("upsert option: %v", err)
		}
		server := newAPI(t, handle)
		reply := newClient(t, server).post("/api/auth/verification", `{"email":"a@example.com"}`)
		if reply.status != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422 (body %s)", reply.status, reply.text())
		}
		body := reply.json(t)
		if body["code"] != "SMTP_NOT_CONFIGURED" || body["message"] != "邮件服务未配置" {
			t.Errorf("body = %v", body)
		}
		// The code row is written before the mail is attempted, so it exists
		// even though the send failed (Node does the same).
		if _, err := db.New(handle).GetLatestEmailCode(context.Background(), db.GetLatestEmailCodeParams{Email: "a@example.com", Purpose: "register"}); err != nil {
			t.Errorf("verification code row missing: %v", err)
		}
	})

	t.Run("register with the flag on requires an email", func(t *testing.T) {
		server := newAPI(t, handle)
		reply := newClient(t, server).post("/api/auth/register", `{"username":"noemail","password":"noemail-pass-1"}`)
		if reply.status != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d (body %s)", reply.status, reply.text())
		}
		body := reply.json(t)
		if body["code"] != "VALIDATION_FAILED" || body["message"] != "开启邮箱验证后必须填写邮箱" {
			t.Errorf("body = %v", body)
		}
	})

	t.Run("register with the flag on requires a code", func(t *testing.T) {
		server := newAPI(t, handle)
		reply := newClient(t, server).post("/api/auth/register", `{"username":"nocode","password":"nocode-pass-1","email":"code@example.com"}`)
		if reply.status != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d (body %s)", reply.status, reply.text())
		}
		body := reply.json(t)
		if body["code"] != "VALIDATION_FAILED" || body["message"] != "请填写邮箱验证码" {
			t.Errorf("body = %v", body)
		}
	})
}

// TestPasswordResetFlow [go] is the D-06 walk: request a reset, read the token
// from the EmailCode table, confirm it, then check that the old credential and
// the old cookie are dead and the token cannot be replayed.
func TestPasswordResetFlow(t *testing.T) {
	handle := newTestDB(t)
	user := seedUser(t, handle, struct {
		username, password, role, email, displayName string
		mustChangePassword                           bool
	}{username: "carol", password: "carol-pass-1", email: "carol@example.com", mustChangePassword: true})
	server := newAPI(t, handle)
	queries := db.New(handle)

	// A session obtained before the reset must be revoked by it.
	old := newClient(t, server)
	if reply := old.login("carol", "carol-pass-1"); reply.status != http.StatusOK {
		t.Fatalf("login = %d %s", reply.status, reply.text())
	}

	t.Run("known and unknown addresses answer identically", func(t *testing.T) {
		known := newClient(t, server).post("/api/auth/reset-request", `{"email":"carol@example.com"}`)
		unknown := newClient(t, server).post("/api/auth/reset-request", `{"email":"nobody@example.com"}`)
		if known.status != http.StatusOK || unknown.status != http.StatusOK {
			t.Fatalf("status = %d / %d", known.status, unknown.status)
		}
		if known.text() != unknown.text() {
			t.Errorf("bodies differ: known = %s, unknown = %s", known.text(), unknown.text())
		}
		if known.text() != `{"success":true,"message":"若邮箱已注册，重置邮件已发送"}` {
			t.Errorf("body = %s", known.text())
		}
		// No row for an unknown address.
		if _, err := queries.GetLatestEmailCode(context.Background(), db.GetLatestEmailCodeParams{Email: "nobody@example.com", Purpose: "reset"}); err == nil {
			t.Error("a reset row was written for an unknown address")
		}
	})

	row, err := queries.GetLatestEmailCode(context.Background(), db.GetLatestEmailCodeParams{Email: "carol@example.com", Purpose: "reset"})
	if err != nil {
		t.Fatalf("reset token row missing: %v", err)
	}
	if !row.Token.Valid || len(row.Token.String) != 16 {
		t.Fatalf("token = %v, want 16 hex characters", row.Token)
	}
	if row.Code != "" {
		t.Errorf("reset row code = %q, want empty", row.Code)
	}
	if ttl := row.ExpiresAt - time.Now().UnixMilli(); ttl < 29*60*1000 || ttl > 30*60*1000 {
		t.Errorf("reset token ttl = %dms, want ~30 minutes", ttl)
	}

	t.Run("mismatched confirmation is 422", func(t *testing.T) {
		payload := `{"email":"carol@example.com","token":"` + row.Token.String + `","new_password":"carol-pass-2","new_password_confirm":"carol-pass-3"}`
		reply := newClient(t, server).post("/api/auth/reset-confirm", payload)
		if reply.status != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d (body %s)", reply.status, reply.text())
		}
		body := reply.json(t)
		if body["code"] != "VALIDATION_FAILED" || body["message"] != "两次输入的新密码不一致" {
			t.Errorf("body = %v", body)
		}
	})

	t.Run("confirm resets the password", func(t *testing.T) {
		payload := `{"email":"carol@example.com","token":"` + row.Token.String + `","new_password":"carol-pass-2","new_password_confirm":"carol-pass-2"}`
		reply := newClient(t, server).post("/api/auth/reset-confirm", payload)
		if reply.status != http.StatusOK {
			t.Fatalf("status = %d (body %s)", reply.status, reply.text())
		}
		if got := reply.text(); got != `{"success":true,"message":"密码已重置"}` {
			t.Errorf("body = %s", got)
		}
		if bytes.Contains(reply.body, []byte("carol-pass-2")) {
			t.Error("the response echoed the new password")
		}
	})

	t.Run("the token cannot be replayed", func(t *testing.T) {
		payload := `{"email":"carol@example.com","token":"` + row.Token.String + `","new_password":"carol-pass-3","new_password_confirm":"carol-pass-3"}`
		reply := newClient(t, server).post("/api/auth/reset-confirm", payload)
		if reply.status != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d (body %s)", reply.status, reply.text())
		}
		body := reply.json(t)
		if body["code"] != "VALIDATION_FAILED" || body["message"] != "重置链接无效或已过期" {
			t.Errorf("body = %v", body)
		}
	})

	t.Run("the old cookie is revoked", func(t *testing.T) {
		reply := old.get("/api/me")
		if reply.status != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401 (body %s)", reply.status, reply.text())
		}
	})

	t.Run("the old password no longer works", func(t *testing.T) {
		reply := newClient(t, server).login("carol", "carol-pass-1")
		if reply.status != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401 (body %s)", reply.status, reply.text())
		}
	})

	t.Run("the new password works and clears must_change_password", func(t *testing.T) {
		reply := newClient(t, server).login("carol", "carol-pass-2")
		if reply.status != http.StatusOK {
			t.Fatalf("status = %d (body %s)", reply.status, reply.text())
		}
		data := reply.json(t)["data"].(map[string]any)
		if data["must_change_password"] != false {
			t.Errorf("must_change_password = %v, want false", data["must_change_password"])
		}
		after, err := queries.GetUserByID(context.Background(), user.ID)
		if err != nil {
			t.Fatalf("reload user: %v", err)
		}
		if after.MustChangePassword {
			t.Error("mustChangePassword = true in the database, want false")
		}
		if !after.SessionsRevokedAt.Valid {
			t.Error("sessionsRevokedAt was not written")
		}
	})
}

// TestScryptInterop [go] is the cross-language password proof: a hash produced
// by the Node crypto.ts implementation authenticates through the Go service, and
// the Go helpers accept each other's output.
func TestScryptInterop(t *testing.T) {
	t.Run("Go verifies a Node hash", func(t *testing.T) {
		ok, err := apihttp.VerifyPassword("NodePass-42", nodeHashNodePass42)
		if err != nil || !ok {
			t.Fatalf("VerifyPassword(Node hash) = %v, %v; want true", ok, err)
		}
		if ok, err := apihttp.VerifyPassword("NodePass-42", nodeHashNodePass42Fixed); err != nil || !ok {
			t.Fatalf("VerifyPassword(fixed-salt Node hash) = %v, %v; want true", ok, err)
		}
		if ok, _ := apihttp.VerifyPassword("wrong-password", nodeHashNodePass42); ok {
			t.Error("a wrong password verified against the Node hash")
		}
	})

	t.Run("a Node-hashed account can log in", func(t *testing.T) {
		handle := newTestDB(t)
		// Insert the Node hash directly, bypassing HashPassword.
		if _, err := db.New(handle).CreateUser(context.Background(), db.CreateUserParams{
			Username:               "nodeuser",
			DisplayName:            "nodeuser",
			PasswordHash:           sql.NullString{String: nodeHashNodePass42, Valid: true},
			Role:                   "user",
			MustChangePassword:     false,
			AllowSendEmailToOthers: false,
			AllowSaveMessage:       true,
			CreatedAt:              time.Now().UnixMilli(),
		}); err != nil {
			t.Fatalf("create user: %v", err)
		}
		server := newAPI(t, handle)
		reply := newClient(t, server).login("nodeuser", "NodePass-42")
		if reply.status != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %s)", reply.status, reply.text())
		}
	})

	t.Run("Go hashes carry the saltHex.hashHex shape Node can read", func(t *testing.T) {
		hashed, err := apihttp.HashPassword("round-trip-pass")
		if err != nil {
			t.Fatalf("HashPassword: %v", err)
		}
		parts := strings.Split(hashed, ".")
		if len(parts) != 2 || len(parts[0]) != 32 || len(parts[1]) != 128 {
			t.Fatalf("hash = %q, want 32 hex salt + '.' + 128 hex key", hashed)
		}
		if ok, err := apihttp.VerifyPassword("round-trip-pass", hashed); err != nil || !ok {
			t.Fatalf("VerifyPassword = %v, %v", ok, err)
		}
	})
}

// TestVerifySessionCookie [go] checks the value shape the handler writes:
// <userId>.<expMs>.<sig> with a 43-character base64url signature.
func TestVerifySessionCookie(t *testing.T) {
	handle := newTestDB(t)
	root := seedRoot(t, handle)
	server := newAPI(t, handle)
	reply := newClient(t, server).login("root", "123456")
	value := reply.cookie(t, "np_session").Value

	parts := strings.Split(value, ".")
	if len(parts) != 3 {
		t.Fatalf("cookie = %q, want three dot-separated segments", value)
	}
	if parts[0] != "1" && parts[0] != jsonNumber(root.ID) {
		t.Errorf("segment 0 = %q, want the user id", parts[0])
	}
	if len(parts[2]) != 43 {
		t.Errorf("signature length = %d, want 43 base64url characters", len(parts[2]))
	}
	if strings.ContainsAny(parts[2], "+/=") {
		t.Errorf("signature = %q, want base64url without padding", parts[2])
	}
}

// jsonNumber renders an int64 without importing strconv at each call site.
func jsonNumber(value int64) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

// TestAuthServiceSendsVerificationCode [go] exercises the mailer seam with a fake
// sender: the code row and the message body must match Node's text.
func TestAuthServiceSendsVerificationCode(t *testing.T) {
	handle := newTestDB(t)
	if err := db.New(handle).UpsertOption(context.Background(), db.UpsertOptionParams{Key: "EmailVerificationEnabled", Value: "true"}); err != nil {
		t.Fatalf("upsert option: %v", err)
	}
	if err := db.New(handle).UpsertOption(context.Background(), db.UpsertOptionParams{Key: "SMTPServer", Value: "smtp.example.com"}); err != nil {
		t.Fatalf("upsert option: %v", err)
	}
	if err := db.New(handle).UpsertOption(context.Background(), db.UpsertOptionParams{Key: "SMTPAccount", Value: "noreply@example.com"}); err != nil {
		t.Fatalf("upsert option: %v", err)
	}

	recorder := &recordingMailer{}
	service := auth.New(handle, auth.Config{
		HashPassword:   apihttp.HashPassword,
		VerifyPassword: apihttp.VerifyPassword,
		Mailer:         recorder,
	})
	if err := service.SendVerificationCode(context.Background(), "a@example.com", nil); err != nil {
		t.Fatalf("SendVerificationCode: %v", err)
	}
	if len(recorder.sent) != 1 {
		t.Fatalf("sent %d mails, want 1", len(recorder.sent))
	}
	mail := recorder.sent[0]
	if mail.To != "a@example.com" || mail.Subject != "蜂鸟推送验证码" {
		t.Errorf("mail = %+v", mail)
	}
	row, err := db.New(handle).GetLatestEmailCode(context.Background(), db.GetLatestEmailCodeParams{Email: "a@example.com", Purpose: "register"})
	if err != nil {
		t.Fatalf("code row missing: %v", err)
	}
	if len(row.Code) != 6 {
		t.Errorf("code = %q, want six digits", row.Code)
	}
	if want := "你的验证码是 " + row.Code + "，10 分钟内有效。"; mail.Text != want {
		t.Errorf("text = %q, want %q", mail.Text, want)
	}
	recorder.err = io.ErrUnexpectedEOF
	err = service.SendVerificationCode(t.Context(), "b@example.com", nil)
	if failure, ok := auth.AsError(err); !ok || failure.Code != "SMTP_NOT_CONFIGURED" || failure.Message != "邮件发送失败：请稍后重试或联系管理员" {
		t.Fatalf("unexpected delivery failure: %v", err)
	}
}

// TestAuthServiceTurnstile [go] checks the captcha gate: required token, then a
// rejected token, both 422 VALIDATION_FAILED with different messages.
func TestAuthServiceTurnstile(t *testing.T) {
	handle := newTestDB(t)
	// The captcha gate runs before the EmailVerificationEnabled check
	// (auth.service.ts sendVerificationCode), so the flag has to be on for the
	// accepted-token branch to reach the mailer; the SMTP rows keep that path
	// from failing with SMTP_NOT_CONFIGURED.
	options := []db.UpsertOptionParams{
		{Key: "TurnstileCheckEnabled", Value: "true"},
		{Key: "EmailVerificationEnabled", Value: "true"},
		{Key: "SMTPServer", Value: "smtp.example.com"},
		{Key: "SMTPAccount", Value: "noreply@example.com"},
	}
	for _, option := range options {
		if err := db.New(handle).UpsertOption(context.Background(), option); err != nil {
			t.Fatalf("upsert option %s: %v", option.Key, err)
		}
	}
	verifier := &fakeTurnstile{accept: false}
	service := auth.New(handle, auth.Config{
		HashPassword:   apihttp.HashPassword,
		VerifyPassword: apihttp.VerifyPassword,
		Mailer:         &recordingMailer{},
		Turnstile:      verifier,
	})

	err := service.SendVerificationCode(context.Background(), "a@example.com", nil)
	failure, ok := auth.AsError(err)
	if !ok || failure.Message != "请完成人机验证" {
		t.Fatalf("err = %v, want 请完成人机验证", err)
	}

	token := "some-token"
	err = service.SendVerificationCode(context.Background(), "a@example.com", &token)
	failure, ok = auth.AsError(err)
	if !ok || failure.Message != "人机验证失败，请重试" {
		t.Fatalf("err = %v, want 人机验证失败，请重试", err)
	}
	if failure.Status != http.StatusUnprocessableEntity {
		t.Errorf("status = %d, want 422", failure.Status)
	}

	verifier.accept = true
	if err := service.SendVerificationCode(context.Background(), "a@example.com", &token); err != nil {
		t.Fatalf("accepted token still failed: %v", err)
	}
}

// recordingMailer captures the messages the service hands to the transport.
type recordingMailer struct {
	sent []auth.Mail
	err  error
}

// Send implements auth.Mailer.
func (m *recordingMailer) Send(_ context.Context, _ auth.SMTPConfig, mail auth.Mail) error {
	m.sent = append(m.sent, mail)
	return m.err
}

// fakeTurnstile is an injectable captcha verifier.
type fakeTurnstile struct {
	accept bool
}

// Verify implements auth.TurnstileVerifier.
func (f *fakeTurnstile) Verify(_ context.Context, _, _ string) (bool, error) {
	return f.accept, nil
}

func TestPasswordResetRollbackAndSingleUse(t *testing.T) {
	ctx := t.Context()
	handle := newTestDB(t)
	const email = "reset@example.com"
	seedUser(t, handle, struct {
		username, password, role, email, displayName string
		mustChangePassword                           bool
	}{username: "reset", password: "before-reset", email: email})
	service := auth.New(handle, auth.Config{HashPassword: apihttp.HashPassword})
	if err := service.RequestPasswordReset(ctx, email, nil); err != nil {
		t.Fatal(err)
	}
	row, err := db.New(handle).GetLatestEmailCode(ctx, db.GetLatestEmailCodeParams{Email: email, Purpose: "reset"})
	if err != nil {
		t.Fatal(err)
	}
	input := auth.ConfirmResetInput{Email: email, Token: row.Token.String, NewPassword: "after-reset", NewPasswordConfirm: "after-reset"}
	if _, err := handle.ExecContext(ctx, "CREATE TRIGGER fail_reset BEFORE UPDATE OF passwordHash ON User BEGIN SELECT RAISE(ABORT,'injected'); END"); err != nil {
		t.Fatal(err)
	}
	if err := service.ConfirmPasswordReset(ctx, input); err == nil || !strings.Contains(err.Error(), "injected") {
		t.Fatalf("expected injected update failure, got %v", err)
	}
	if _, err := handle.ExecContext(ctx, "DROP TRIGGER fail_reset"); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- service.ConfirmPasswordReset(ctx, input) }()
	}
	successes := 0
	for range 2 {
		err := <-results
		if err == nil {
			successes++
			continue
		}
		if failure, ok := auth.AsError(err); !ok || failure.Code != auth.CodeValidationFailed {
			t.Fatalf("unexpected reset error: %v", err)
		}
	}
	if successes != 1 {
		t.Fatalf("successful resets after rollback = %d, want 1", successes)
	}
}

// Verify the real token, guard, HTTP limiter and adapter wiring without SMTP.
func TestEmailQuotaAcrossRoutes(t *testing.T) {
	handle := newTestDB(t)
	server := newAPI(t, handle)
	first := signedInClient(t, server, "firstmail")
	second := signedInClient(t, server, "secondmail")
	for _, c := range []*client{first, second} {
		ch := c.post("/api/channels", `{"name":"mail","type":"email","config":{"account_id":"bound@example.com"}}`)
		if ch.status != 200 {
			t.Fatalf("create email: %d", ch.status)
		}
		var created struct{ Data struct{ ID int64 } }
		if json.Unmarshal(ch.body, &created) != nil || created.Data.ID == 0 {
			t.Fatal("missing channel ID")
		}
		probe := c.post(fmt.Sprintf("/api/channels/%d/test", created.Data.ID), `{"to":"other@example.com"}`)
		var result struct {
			Data struct {
				Success *bool
				Message string
			}
		}
		if probe.status != 200 || json.Unmarshal(probe.body, &result) != nil || result.Data.Success == nil || *result.Data.Success || result.Data.Message != "管理员未允许向他人邮箱发送邮件" {
			t.Fatal("adapter did not return the channel-test denial")
		}
	}
	const foreign = `{"channel":"mail","to":"other@example.com","title":"local only"}`
	if r := first.post("/push/firstmail", foreign); r.status != 403 || r.json(t)["code"] != "FORBIDDEN" {
		t.Fatal("expected pre-delivery permission denial")
	}
	var count int
	if err := handle.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM Message").Scan(&count); err != nil || count != 0 {
		t.Fatalf("rejected push persisted: count=%d err=%v", count, err)
	}
	if _, err := handle.ExecContext(t.Context(), "UPDATE User SET allowSendEmailToOthers=1 WHERE username IN ('firstmail','secondmail')"); err != nil {
		t.Fatal(err)
	}
	checkAdapter := func(r response) {
		t.Helper()
		if r.status != 200 || r.json(t)["message"] != "邮件服务未配置" {
			t.Fatalf("expected unconfigured local SMTP adapter, status %d", r.status)
		}
	}
	for range 10 {
		checkAdapter(first.post("/push/firstmail", foreign))
	}
	for _, route := range []string{"/push/firstmail", "/api/messages"} {
		if r := first.post(route, foreign); r.status != 429 || r.json(t)["code"] != "RATE_LIMITED" {
			t.Fatalf("quota not shared at %s: %d", route, r.status)
		}
	}
	checkAdapter(first.post("/push/firstmail", `{"channel":"mail","to":"bound@example.com","title":"own"}`))
	checkAdapter(second.post("/push/secondmail", foreign))
	if err := handle.QueryRowContext(t.Context(), `SELECT count(*) FROM Message WHERE "to"='other@example.com'`).Scan(&count); err != nil || count != 11 {
		t.Fatalf("recorded external targets=%d, want 11; err=%v", count, err)
	}
}

func TestConcurrentEmailCodeClaim(t *testing.T) {
	ctx := t.Context()
	q := db.New(newTestDB(t))
	now := time.Now()
	input := db.CreateEmailCodeParams{Email: "local@example.com", Purpose: "change_email", Code: "456789", CreatedAt: now.UnixMilli(), ExpiresAt: now.Add(time.Minute).UnixMilli()}
	if _, err := q.CreateEmailCode(ctx, input); err != nil {
		t.Fatal(err)
	}
	type result struct {
		claimed bool
		err     error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for range 2 {
		go func() {
			<-start
			ok, err := auth.ClaimEmailCode(ctx, q, input.Email, input.Code, input.Purpose, now.UnixMilli)
			results <- result{ok, err}
		}()
	}
	close(start)
	a, b := <-results, <-results
	if a.err != nil || b.err != nil || a.claimed == b.claimed {
		t.Fatalf("want one claim and one rejection, got %+v and %+v", a, b)
	}
}
