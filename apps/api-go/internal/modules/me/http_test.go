// End-to-end tests for the me module, driven through the real HTTP stack
// (internal/http.NewServer) so the session middleware, the mustChangePassword
// gate, the cookie serialisation and the response envelope are all exercised,
// not just the business rules.
//
// The package is me_test rather than me on purpose: it needs the scrypt and AES
// helpers from internal/http, which imports this package's handlers — an
// external test package may import it back, a same-package test file may not.
//
// Every case name carries the [go] suffix, as stage 3 requires, and the cases
// mirror apps/api/test/contract.e2e.spec.ts plus the me section of
// docs/openapi.yaml.
package me_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	neturl "net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	apihttp "github.com/leunghope/nectarpush/apps/api-go/internal/http"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/me"
)

// newTestDB opens a fresh SQLite file with the embedded Prisma migrations.
func newTestDB(t *testing.T) *sql.DB {
	t.Helper()
	handle, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "me.db"))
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

// userSpec describes one seeded account.
type userSpec struct {
	username, password, role, email, displayName string
	mustChangePassword                           bool
}

// seedUser writes a user row the way prisma/seed.service.ts does.
func seedUser(t *testing.T, handle *sql.DB, spec userSpec) db.User {
	t.Helper()
	passwordHash, err := apihttp.HashPassword(spec.password)
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	if spec.role == "" {
		spec.role = "user"
	}
	if spec.displayName == "" {
		spec.displayName = spec.username
	}
	user, err := db.New(handle).CreateUser(context.Background(), db.CreateUserParams{
		Username:               spec.username,
		DisplayName:            spec.displayName,
		PasswordHash:           sql.NullString{String: passwordHash, Valid: true},
		Role:                   spec.role,
		Email:                  sql.NullString{String: spec.email, Valid: spec.email != ""},
		MustChangePassword:     spec.mustChangePassword,
		AllowSendEmailToOthers: spec.role == "root",
		AllowSaveMessage:       true,
		CreatedAt:              time.Now().UnixMilli(),
	})
	if err != nil {
		t.Fatalf("create user %q: %v", spec.username, err)
	}
	return user
}

// seedRoot mirrors the first-boot seed: root/123456 with mustChangePassword.
func seedRoot(t *testing.T, handle *sql.DB) db.User {
	t.Helper()
	return seedUser(t, handle, userSpec{username: "root", password: "123456", role: "root", mustChangePassword: true})
}

// newAPI builds the production handler over handle.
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

// json decodes the body into a generic map.
func (r response) json(t *testing.T) map[string]any {
	t.Helper()
	decoded := map[string]any{}
	if err := json.Unmarshal(r.body, &decoded); err != nil {
		t.Fatalf("decode %s: %v", r.body, err)
	}
	return decoded
}

// data returns the envelope's data object.
func (r response) data(t *testing.T) map[string]any {
	t.Helper()
	value, ok := r.json(t)["data"].(map[string]any)
	if !ok {
		t.Fatalf("no data object in %s", r.body)
	}
	return value
}

// text returns the body as a string.
func (r response) text() string { return string(r.body) }

// cookie finds a Set-Cookie by name.
func (r response) cookie(t *testing.T, name string) *http.Cookie {
	t.Helper()
	for _, cookie := range (&http.Response{Header: r.headers}).Cookies() {
		if cookie.Name == name {
			return cookie
		}
	}
	t.Fatalf("no %q cookie in %v", name, r.headers.Values("Set-Cookie"))
	return nil
}

// client issues requests, keeping cookies unless told otherwise.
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

// newNoRedirectClient is newClient without automatic redirect following, for the
// 302 assertions (the provider host does not exist in tests).
func newNoRedirectClient(t *testing.T, server *httptest.Server) *client {
	t.Helper()
	c := newClient(t, server)
	c.http.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return c
}

// setSession puts a known session value back into the jar, so a test can keep
// using a cookie the server has since cleared (the forced-change loop logs out
// first, exactly like contract.e2e.spec.ts replays its saved cookie string).
func (c *client) setSession(value string) {
	c.t.Helper()
	url, err := neturl.Parse(c.server.URL)
	if err != nil {
		c.t.Fatalf("parse server url: %v", err)
	}
	c.http.Jar.SetCookies(url, []*http.Cookie{{Name: "np_session", Value: value, Path: "/"}})
}

// do sends a request and reads the whole response.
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

func (c *client) get(path string) response { return c.do(http.MethodGet, path, "") }
func (c *client) post(path, body string) response {
	return c.do(http.MethodPost, path, body)
}
func (c *client) patch(path, body string) response {
	return c.do(http.MethodPatch, path, body)
}
func (c *client) delete(path string) response { return c.do(http.MethodDelete, path, "") }

// login posts credentials and returns the reply.
func (c *client) login(username, password string) response {
	c.t.Helper()
	payload, err := json.Marshal(map[string]string{"username": username, "password": password})
	if err != nil {
		c.t.Fatalf("marshal login: %v", err)
	}
	return c.post("/api/auth/login", string(payload))
}

// mustLogin logs in and fails the test unless it succeeded.
func (c *client) mustLogin(username, password string) response {
	c.t.Helper()
	reply := c.login(username, password)
	if reply.status != http.StatusOK {
		c.t.Fatalf("login %s: status = %d, body = %s", username, reply.status, reply.text())
	}
	return reply
}

// TestUnauthenticatedMeReturns401 [go] mirrors contract.e2e.spec.ts
// "unauthenticated /api/me returns 401 UNAUTHORIZED envelope" for every route
// in the module: the session middleware must reject all ten before the handler
// runs, including the two the forced-change gate exempts.
func TestUnauthenticatedMeReturns401(t *testing.T) {
	handle := newTestDB(t)
	seedRoot(t, handle)
	server := newAPI(t, handle)
	c := newClient(t, server)

	routes := []struct {
		method, path, body string
	}{
		{http.MethodGet, "/api/me", ""},
		{http.MethodPatch, "/api/me", `{"display_name":"x"}`},
		{http.MethodDelete, "/api/me", ""},
		{http.MethodGet, "/api/me/security", ""},
		{http.MethodPost, "/api/me/email/verification", `{"email":"a@b.co"}`},
		{http.MethodGet, "/api/me/oauth/github/start", ""},
		{http.MethodDelete, "/api/me/oauth/github", ""},
		{http.MethodPost, "/api/me/token", ""},
		{http.MethodGet, "/api/me/push", ""},
		{http.MethodPatch, "/api/me/push", `{"default_channel":"x"}`},
	}
	for _, route := range routes {
		reply := c.do(route.method, route.path, route.body)
		if reply.status != http.StatusUnauthorized {
			t.Errorf("%s %s = %d, want 401 (body %s)", route.method, route.path, reply.status, reply.text())
			continue
		}
		body := reply.json(t)
		if body["success"] != false || body["code"] != "UNAUTHORIZED" {
			t.Errorf("%s %s body = %v, want {success:false,code:UNAUTHORIZED}", route.method, route.path, body)
		}
	}
}

// TestForcedPasswordChangeLoop [go] mirrors contract.e2e.spec.ts
// "mustChangePassword session is blocked with 403 PASSWORD_CHANGE_REQUIRED until
// changed (D-02)" — the G3 criterion 5 loop:
//
//	login → 403 on GET /api/me → 403 on /api/channels → logout is 200 →
//	PATCH /api/me changes the password → 200 on GET /api/me **with the same
//	cookie** (the update does not rotate the session) → a fresh login also works.
func TestForcedPasswordChangeLoop(t *testing.T) {
	handle := newTestDB(t)
	rootUser := seedRoot(t, handle)
	server := newAPI(t, handle)
	c := newClient(t, server)

	login := c.mustLogin("root", "123456")
	if data := login.data(t); data["must_change_password"] != true {
		t.Fatalf("must_change_password = %v, want true", data["must_change_password"])
	}
	cookie := login.cookie(t, "np_session")
	if !cookie.HttpOnly {
		t.Errorf("session cookie is not HttpOnly")
	}
	sessionValue := cookie.Value

	// Every guarded route outside the exempt pair is blocked.
	blocked := c.get("/api/me")
	if blocked.status != http.StatusForbidden {
		t.Fatalf("GET /api/me = %d, want 403 (body %s)", blocked.status, blocked.text())
	}
	if code := blocked.json(t)["code"]; code != "PASSWORD_CHANGE_REQUIRED" {
		t.Errorf("GET /api/me code = %v, want PASSWORD_CHANGE_REQUIRED", code)
	}
	if channels := c.get("/api/channels"); channels.json(t)["code"] != "PASSWORD_CHANGE_REQUIRED" {
		t.Errorf("GET /api/channels code = %v, want PASSWORD_CHANGE_REQUIRED", channels.json(t)["code"])
	}
	if logout := c.post("/api/auth/logout", ""); logout.status != http.StatusOK {
		t.Errorf("POST /api/auth/logout = %d, want 200 (exempt route)", logout.status)
	}
	// Logout cleared the jar; put the captured session back so the exempt write
	// is exercised with the very cookie minted before the change.
	c.setSession(sessionValue)

	// The exempt write performs the change.
	change := c.patch("/api/me", `{"old_password":"123456","password":"root-e2e-pass"}`)
	if change.status != http.StatusOK {
		t.Fatalf("PATCH /api/me = %d, want 200 (body %s)", change.status, change.text())
	}
	if data := change.data(t); data["must_change_password"] != false {
		t.Errorf("PATCH must_change_password = %v, want false", data["must_change_password"])
	}
	// T3.7 evidence point: the update neither bumps sessionsRevokedAt nor
	// re-issues the cookie, so the cookie minted before the change keeps
	// working immediately (contract.e2e.spec.ts logs in again out of caution).
	after := c.get("/api/me")
	if after.status != http.StatusOK {
		t.Fatalf("GET /api/me after change = %d, want 200 (body %s)", after.status, after.text())
	}
	// The stored session value is unchanged: no rotate happened.
	if replay := (&http.Response{Header: change.headers}).Cookies(); len(replay) != 0 {
		t.Errorf("PATCH /api/me set cookies %v, want none", replay)
	}
	if userID, _, ok := apihttp.ParseSession(sessionValue); !ok || userID != rootUser.ID {
		t.Errorf("session value %q no longer parses to user %d", sessionValue, rootUser.ID)
	}

	// A fresh login with the new password is not forced to change again.
	fresh := newClient(t, server)
	relogin := fresh.mustLogin("root", "root-e2e-pass")
	if data := relogin.data(t); data["must_change_password"] != false {
		t.Errorf("relogin must_change_password = %v, want false", data["must_change_password"])
	}
	if reply := fresh.get("/api/me"); reply.status != http.StatusOK {
		t.Errorf("GET /api/me after relogin = %d, want 200", reply.status)
	}

	// The old password no longer signs in.
	old := newClient(t, server).login("root", "123456")
	if old.status != http.StatusUnauthorized {
		t.Errorf("login with old password = %d, want 401", old.status)
	}
}

// TestGetMeReturnsUserView [go] mirrors "GET /api/me returns UserView for the
// session holder".
func TestGetMeReturnsUserView(t *testing.T) {
	handle := newTestDB(t)
	root := seedRoot(t, handle)
	server := newAPI(t, handle)
	c := newClient(t, server)
	c.mustLogin("root", "123456")
	if reply := c.patch("/api/me", `{"old_password":"123456","password":"root-e2e-pass"}`); reply.status != http.StatusOK {
		t.Fatalf("change password: %d %s", reply.status, reply.text())
	}

	reply := c.get("/api/me")
	if reply.status != http.StatusOK {
		t.Fatalf("status = %d, body = %s", reply.status, reply.text())
	}
	envelope := reply.json(t)
	if envelope["success"] != true || envelope["message"] != "" {
		t.Errorf("envelope = %v, want {success:true,message:\"\"}", envelope)
	}
	user := reply.data(t)
	if user["id"] != float64(root.ID) {
		t.Errorf("id = %v, want %d", user["id"], root.ID)
	}
	if user["username"] != "root" || user["role"] != "root" || user["status"] != "active" {
		t.Errorf("identity = %v/%v/%v", user["username"], user["role"], user["status"])
	}
	permissions, ok := user["permissions"].(map[string]any)
	if !ok {
		t.Fatalf("permissions = %v", user["permissions"])
	}
	if permissions["send_email_to_others"] != true || permissions["save_message"] != true {
		t.Errorf("permissions = %v, want send_email_to_others+save_message true", permissions)
	}
	if user["must_change_password"] != false {
		t.Errorf("must_change_password = %v, want false", user["must_change_password"])
	}
	if user["deleted_at"] != nil {
		t.Errorf("deleted_at = %v, want null", user["deleted_at"])
	}
	if user["email"] != nil {
		t.Errorf("email = %v, want null", user["email"])
	}
	if user["default_channel"] != nil {
		t.Errorf("default_channel = %v, want null", user["default_channel"])
	}
	// users.toView renders created_at as an ISO-8601 UTC string with millis.
	createdAt, ok := user["created_at"].(string)
	if !ok || !strings.HasSuffix(createdAt, "Z") || len(createdAt) != len("2006-01-02T15:04:05.000Z") {
		t.Errorf("created_at = %v, want ISO millis", user["created_at"])
	}
}

// TestUpdateMeProfileAndEmail [go] covers the PATCH /api/me profile half:
// display name, a new address (which also syncs the email channel) and the
// clearing path, plus the Zod validation texts.
func TestUpdateMeProfileAndEmail(t *testing.T) {
	handle := newTestDB(t)
	root := seedRoot(t, handle)
	server := newAPI(t, handle)
	c := newClient(t, server)
	c.mustLogin("root", "123456")
	c.patch("/api/me", `{"old_password":"123456","password":"root-e2e-pass"}`)

	// Zod errors keep the joined message and the details array. A string that is
	// not a usable address reports the email branch's own text (measured on
	// Node: the union's "Invalid input" only surfaces for non-string values,
	// which the generated binder rejects before validation runs).
	invalid := c.patch("/api/me", `{"email":"not-an-email","username":""}`)
	if invalid.status != 422 {
		t.Fatalf("invalid PATCH = %d, want 422 (body %s)", invalid.status, invalid.text())
	}
	body := invalid.json(t)
	if body["code"] != "VALIDATION_FAILED" {
		t.Errorf("code = %v, want VALIDATION_FAILED", body["code"])
	}
	if message, _ := body["message"].(string); message != "参数校验失败：username String must contain at least 1 character(s)；email Invalid email" {
		t.Errorf("message = %q", message)
	}

	// SMTP is unconfigured in this fixture, so an address change needs no code.
	updated := c.patch("/api/me", `{"display_name":"Root User","email":" Root@Example.COM "}`)
	if updated.status != http.StatusOK {
		t.Fatalf("PATCH /api/me = %d, body = %s", updated.status, updated.text())
	}
	user := updated.data(t)
	if user["display_name"] != "Root User" {
		t.Errorf("display_name = %v", user["display_name"])
	}
	if user["email"] != "root@example.com" {
		t.Errorf("email = %v, want normalized root@example.com", user["email"])
	}
	if user["username"] != "root" {
		t.Errorf("username changed to %v", user["username"])
	}

	// syncEmailChannel created the owner's email channel, enabled, pointing at
	// the new address (ChannelsService.syncEmailChannel).
	channels, err := db.New(handle).ListChannelsByOwner(context.Background(), db.ListChannelsByOwnerParams{OwnerID: root.ID})
	if err != nil {
		t.Fatalf("list channels: %v", err)
	}
	if len(channels) != 1 || channels[0].Type != "email" || channels[0].Name != "email" {
		t.Fatalf("channels = %+v, want one email channel", channels)
	}
	if !channels[0].Enabled || !strings.Contains(channels[0].Config, "root@example.com") {
		t.Errorf("email channel = %+v, want enabled with account_id", channels[0])
	}

	// Clearing the address disables the channel and empties account_id.
	cleared := c.patch("/api/me", `{"email":""}`)
	if cleared.status != http.StatusOK {
		t.Fatalf("clear email = %d, body = %s", cleared.status, cleared.text())
	}
	if cleared.data(t)["email"] != nil {
		t.Errorf("cleared email = %v, want null", cleared.data(t)["email"])
	}
	channels, err = db.New(handle).ListChannelsByOwner(context.Background(), db.ListChannelsByOwnerParams{OwnerID: root.ID})
	if err != nil {
		t.Fatalf("list channels: %v", err)
	}
	if len(channels) != 1 || channels[0].Enabled {
		t.Errorf("channel after clearing = %+v, want disabled", channels)
	}

	// A duplicate username is refused.
	seedUser(t, handle, userSpec{username: "taken", password: "taken-pass"})
	duplicate := c.patch("/api/me", `{"username":"taken"}`)
	if duplicate.status != 422 || duplicate.json(t)["code"] != "DUPLICATE_NAME" {
		t.Errorf("duplicate username = %d %s, want 422 DUPLICATE_NAME", duplicate.status, duplicate.text())
	}

	// A wrong old password is refused and leaves the credential untouched.
	wrong := c.patch("/api/me", `{"old_password":"nope-nope","password":"another-pass"}`)
	if wrong.status != 422 {
		t.Fatalf("wrong old password = %d, want 422 (body %s)", wrong.status, wrong.text())
	}
	if message := wrong.json(t)["message"]; message != "旧密码不正确" {
		t.Errorf("message = %v, want 旧密码不正确", message)
	}
	newClient(t, server).mustLogin("root", "root-e2e-pass")
}

// TestTokenIssueAndReset [go] mirrors "POST /api/me/token issues a 32-hex token
// and masks it afterwards" and adds the rotation evidence: the stored
// ciphertext changes, so the previous token stops matching immediately.
func TestTokenIssueAndReset(t *testing.T) {
	handle := newTestDB(t)
	root := seedRoot(t, handle)
	server := newAPI(t, handle)
	c := newClient(t, server)
	c.mustLogin("root", "123456")
	c.patch("/api/me", `{"old_password":"123456","password":"root-e2e-pass"}`)

	// No token yet: the settings page reports null.
	initial := c.get("/api/me/push")
	if initial.status != http.StatusOK {
		t.Fatalf("GET /api/me/push = %d, body = %s", initial.status, initial.text())
	}
	if initial.data(t)["token_masked"] != nil {
		t.Errorf("token_masked before issue = %v, want null", initial.data(t)["token_masked"])
	}

	first := c.post("/api/me/token", "")
	if first.status != http.StatusOK {
		t.Fatalf("POST /api/me/token = %d, body = %s", first.status, first.text())
	}
	tokenOne, _ := first.data(t)["token"].(string)
	if len(tokenOne) != 32 || strings.Trim(tokenOne, "0123456789abcdef") != "" {
		t.Fatalf("token = %q, want 32 hex characters", tokenOne)
	}
	storedOne := readAccessToken(t, handle, root.ID)

	// The plaintext is only ever returned here; the stored value is ciphertext
	// that decrypts back to it.
	plainOne, err := apihttp.Decrypt(storedOne)
	if err != nil || plainOne != tokenOne {
		t.Fatalf("stored token = %q (err %v), want ciphertext of %q", storedOne, err, tokenOne)
	}

	settings := c.get("/api/me/push").data(t)
	masked, _ := settings["token_masked"].(string)
	if masked != tokenOne[:4]+"••••"+tokenOne[29:] {
		t.Errorf("token_masked = %q, want %q", masked, tokenOne[:4]+"••••"+tokenOne[29:])
	}

	second := c.post("/api/me/token", "")
	if second.status != http.StatusOK {
		t.Fatalf("second POST /api/me/token = %d, body = %s", second.status, second.text())
	}
	tokenTwo, _ := second.data(t)["token"].(string)
	if tokenTwo == tokenOne {
		t.Fatalf("second token equals the first (%q)", tokenTwo)
	}
	storedTwo := readAccessToken(t, handle, root.ID)
	if storedTwo == storedOne {
		t.Fatalf("stored ciphertext did not change on reset")
	}
	plainTwo, err := apihttp.Decrypt(storedTwo)
	if err != nil || plainTwo != tokenTwo {
		t.Fatalf("stored token after reset = %q (err %v), want ciphertext of %q", storedTwo, err, tokenTwo)
	}
	// The old token can no longer be resolved: only one ciphertext is stored and
	// it decrypts to the new plaintext.
	if plainTwo == tokenOne {
		t.Errorf("stored token still resolves to the previous token")
	}

	// GET /api/me/push keeps working and reports the new mask.
	after := c.get("/api/me/push").data(t)
	if after["token_masked"] != tokenTwo[:4]+"••••"+tokenTwo[29:] {
		t.Errorf("token_masked after reset = %v", after["token_masked"])
	}
}

// readAccessToken returns the stored accessToken of a user.
func readAccessToken(t *testing.T, handle *sql.DB, userID int64) string {
	t.Helper()
	user, err := db.New(handle).GetUserByID(context.Background(), userID)
	if err != nil {
		t.Fatalf("read user %d: %v", userID, err)
	}
	if !user.AccessToken.Valid {
		t.Fatalf("user %d has no access token", userID)
	}
	return user.AccessToken.String
}

// TestPushSettingsAndDefaultChannel [go] covers GET/PATCH /api/me/push: the
// endpoint and curl example shape, a valid default channel, and the cross-user
// 404 (a channel name that belongs to somebody else is not selectable).
func TestPushSettingsAndDefaultChannel(t *testing.T) {
	handle := newTestDB(t)
	root := seedRoot(t, handle)
	other := seedUser(t, handle, userSpec{username: "other", password: "other-pass"})
	server := newAPI(t, handle)

	queries := db.New(handle)
	ctx := context.Background()
	if _, err := queries.CreateChannel(ctx, db.CreateChannelParams{
		OwnerID: root.ID, Name: "my-bark", Type: "bark", Enabled: true,
		Config: "{}", CreatedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("create own channel: %v", err)
	}
	if _, err := queries.CreateChannel(ctx, db.CreateChannelParams{
		OwnerID: other.ID, Name: "foreign-bark", Type: "bark", Enabled: true,
		Config: "{}", CreatedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("create foreign channel: %v", err)
	}

	c := newClient(t, server)
	c.mustLogin("root", "123456")
	c.patch("/api/me", `{"old_password":"123456","password":"root-e2e-pass"}`)

	settings := c.get("/api/me/push")
	if settings.status != http.StatusOK {
		t.Fatalf("GET /api/me/push = %d, body = %s", settings.status, settings.text())
	}
	data := settings.data(t)
	if data["username"] != "root" {
		t.Errorf("username = %v", data["username"])
	}
	endpoint, _ := data["push_endpoint"].(string)
	if !strings.HasSuffix(endpoint, "/push/root") {
		t.Errorf("push_endpoint = %q, want suffix /push/root", endpoint)
	}
	examples, ok := data["examples"].(map[string]any)
	if !ok {
		t.Fatalf("examples = %v", data["examples"])
	}
	curl, _ := examples["curl"].(string)
	if !strings.Contains(curl, "curl -X POST '"+endpoint+"'") || !strings.Contains(curl, "<你的令牌>") {
		t.Errorf("examples.curl = %q", curl)
	}
	if data["default_channel"] != nil {
		t.Errorf("default_channel = %v, want null", data["default_channel"])
	}

	// A channel owned by the caller is selectable.
	selected := c.patch("/api/me/push", `{"default_channel":"my-bark"}`)
	if selected.status != http.StatusOK {
		t.Fatalf("PATCH /api/me/push = %d, body = %s", selected.status, selected.text())
	}
	if selected.data(t)["default_channel"] != "my-bark" {
		t.Errorf("default_channel = %v, want my-bark", selected.data(t)["default_channel"])
	}

	// Somebody else's channel name is a 404, not a 403: the lookup is scoped to
	// the owner, so it behaves exactly like a name that does not exist.
	foreign := c.patch("/api/me/push", `{"default_channel":"foreign-bark"}`)
	if foreign.status != http.StatusNotFound {
		t.Fatalf("foreign channel = %d, want 404 (body %s)", foreign.status, foreign.text())
	}
	body := foreign.json(t)
	if body["code"] != "CHANNEL_NOT_FOUND" || body["message"] != "无效的渠道名称：foreign-bark" {
		t.Errorf("foreign channel body = %v", body)
	}
	if settings := c.get("/api/me/push").data(t); settings["default_channel"] != "my-bark" {
		t.Errorf("default_channel after rejection = %v, want my-bark unchanged", settings["default_channel"])
	}

	// An empty name clears the selection (Node stores "" and reads it back).
	cleared := c.patch("/api/me/push", `{"default_channel":""}`)
	if cleared.status != http.StatusOK {
		t.Fatalf("clear default channel = %d, body = %s", cleared.status, cleared.text())
	}
	// A missing key is `body.default_channel ?? null`, i.e. also a clear.
	omitted := c.patch("/api/me/push", `{}`)
	if omitted.status != http.StatusOK {
		t.Fatalf("omit default channel = %d, body = %s", omitted.status, omitted.text())
	}
	if omitted.data(t)["default_channel"] != nil {
		t.Errorf("default_channel after clear = %v, want null", omitted.data(t)["default_channel"])
	}

	// Over-long name is a Zod 422.
	tooLong := c.patch("/api/me/push", `{"default_channel":"123456789012345678901"}`)
	if tooLong.status != 422 || !strings.Contains(tooLong.json(t)["message"].(string), "String must contain at most 20 character(s)") {
		t.Errorf("too long name = %d %s", tooLong.status, tooLong.text())
	}
}

// TestSecurityOverview [go] covers GET /api/me/security: the three flags, the
// bindings array and the provider list, with and without a configured provider.
func TestSecurityOverview(t *testing.T) {
	handle := newTestDB(t)
	root := seedRoot(t, handle)
	server := newAPI(t, handle)
	ctx := context.Background()
	queries := db.New(handle)
	if _, err := queries.CreateOAuthBinding(ctx, db.CreateOAuthBindingParams{
		UserID: root.ID, Provider: "github", OauthID: "gh-42", CreatedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("create binding: %v", err)
	}

	c := newClient(t, server)
	c.mustLogin("root", "123456")
	c.patch("/api/me", `{"old_password":"123456","password":"root-e2e-pass"}`)

	reply := c.get("/api/me/security")
	if reply.status != http.StatusOK {
		t.Fatalf("GET /api/me/security = %d, body = %s", reply.status, reply.text())
	}
	data := reply.data(t)
	if data["has_password"] != true {
		t.Errorf("has_password = %v, want true", data["has_password"])
	}
	if data["email_verification_enabled"] != false {
		t.Errorf("email_verification_enabled = %v, want false by default", data["email_verification_enabled"])
	}
	if data["email_change_requires_code"] != false {
		t.Errorf("email_change_requires_code = %v, want false without SMTP", data["email_change_requires_code"])
	}
	oauth, ok := data["oauth"].(map[string]any)
	if !ok {
		t.Fatalf("oauth = %v", data["oauth"])
	}
	bindings, ok := oauth["bindings"].([]any)
	if !ok || len(bindings) != 1 {
		t.Fatalf("bindings = %v, want one entry", oauth["bindings"])
	}
	binding, _ := bindings[0].(map[string]any)
	// No provider is configured, so the display name falls back to the id.
	if binding["provider"] != "github" || binding["display_name"] != "github" || binding["oauth_id"] != "gh-42" {
		t.Errorf("binding = %v", binding)
	}
	if providers, ok := oauth["providers"].([]any); !ok || len(providers) != 0 {
		t.Errorf("providers = %v, want []", oauth["providers"])
	}
}

// TestEmailVerificationWithoutSMTP [go] mirrors requestEmailChange's SMTP-absent
// branch: the call succeeds with sent=false instead of a 422, so the web app can
// save an address it cannot verify.
func TestEmailVerificationWithoutSMTP(t *testing.T) {
	handle := newTestDB(t)
	seedRoot(t, handle)
	server := newAPI(t, handle)
	c := newClient(t, server)
	c.mustLogin("root", "123456")
	c.patch("/api/me", `{"old_password":"123456","password":"root-e2e-pass"}`)

	// The current address is unknown (null), so any valid address is a change.
	reply := c.post("/api/me/email/verification", `{"email":"New@Example.com"}`)
	if reply.status != http.StatusOK {
		t.Fatalf("POST /api/me/email/verification = %d, body = %s", reply.status, reply.text())
	}
	data := reply.data(t)
	if data["sent"] != false || data["required"] != false {
		t.Errorf("result = %v, want sent=false required=false", data)
	}
	if data["message"] != "SMTP 未配置，暂时无法发送验证码；邮箱可保存，但无法用于找回密码" {
		t.Errorf("message = %v", data["message"])
	}

	// Same address as the stored one is a no-op message.
	c.patch("/api/me", `{"email":"new@example.com"}`)
	unchanged := c.post("/api/me/email/verification", `{"email":"new@example.com"}`)
	if unchanged.status != http.StatusOK || unchanged.data(t)["message"] != "邮箱未变化，无需验证" {
		t.Errorf("unchanged = %d %v", unchanged.status, unchanged.text())
	}

	// A bad address is a Zod 422 with the plain-email message.
	invalid := c.post("/api/me/email/verification", `{"email":"nope"}`)
	if invalid.status != 422 {
		t.Fatalf("invalid email = %d, want 422 (body %s)", invalid.status, invalid.text())
	}
	if message := invalid.json(t)["message"]; message != "参数校验失败：email Invalid email" {
		t.Errorf("message = %v", message)
	}

	// An address owned by another account is a 422 duplicate.
	seedUser(t, handle, userSpec{username: "owner", password: "owner-pass", email: "taken@example.com"})
	duplicate := c.post("/api/me/email/verification", `{"email":"taken@example.com"}`)
	if duplicate.status != 422 || duplicate.json(t)["code"] != "DUPLICATE_NAME" {
		t.Errorf("duplicate email = %d %s", duplicate.status, duplicate.text())
	}
}

// TestOAuthBindStartAndUnbind [go] covers GET /api/me/oauth/{provider}/start
// (302 with an empty body for a configured provider, 403 otherwise) and
// DELETE /api/me/oauth/{provider}.
func TestOAuthBindStartAndUnbind(t *testing.T) {
	handle := newTestDB(t)
	root := seedRoot(t, handle)
	server := newAPI(t, handle)
	ctx := context.Background()
	queries := db.New(handle)
	if err := queries.UpsertOption(ctx, db.UpsertOptionParams{
		Key:   "OAuth2Providers",
		Value: `[{"id":"testoidc","display_name":"Test OIDC","enabled":true,"client_id":"cid","client_secret":"secret","authorize_url":"https://idp.example.com/authorize","token_url":"https://idp.example.com/token","userinfo_url":"https://idp.example.com/userinfo"}]`,
	}); err != nil {
		t.Fatalf("seed provider: %v", err)
	}
	if _, err := queries.CreateOAuthBinding(ctx, db.CreateOAuthBindingParams{
		UserID: root.ID, Provider: "testoidc", OauthID: "sub-1", CreatedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("create binding: %v", err)
	}

	c := newNoRedirectClient(t, server)
	c.mustLogin("root", "123456")
	c.patch("/api/me", `{"old_password":"123456","password":"root-e2e-pass"}`)

	// A configured provider answers 302; the Location is rebuilt from the
	// option on every call because the state is freshly minted.
	start := c.get("/api/me/oauth/testoidc/start")
	if start.status != http.StatusFound {
		t.Fatalf("start = %d, want 302 (body %s)", start.status, start.text())
	}
	location := start.headers.Get("Location")
	if !strings.HasPrefix(location, "https://idp.example.com/authorize?") ||
		!strings.Contains(location, "client_id=cid") ||
		!strings.Contains(location, "response_type=code") {
		t.Errorf("Location = %q", location)
	}

	// An unknown provider is the shared OAUTH_PROVIDER_NOT_CONFIGURED 403.
	missing := c.get("/api/me/oauth/nope/start")
	if missing.status != http.StatusForbidden {
		t.Fatalf("unknown provider = %d, want 403 (body %s)", missing.status, missing.text())
	}
	if missing.json(t)["code"] != "OAUTH_PROVIDER_NOT_CONFIGURED" {
		t.Errorf("code = %v", missing.json(t)["code"])
	}

	// Unbinding an existing binding answers with the message-only envelope.
	unbound := c.delete("/api/me/oauth/testoidc")
	if unbound.status != http.StatusOK {
		t.Fatalf("unbind = %d, body = %s", unbound.status, unbound.text())
	}
	body := unbound.json(t)
	if body["success"] != true || body["message"] != "已解绑第三方账号" {
		t.Errorf("body = %v", body)
	}
	if _, ok := body["data"]; ok {
		t.Errorf("body carries a data key, want message-only envelope: %v", body)
	}
	// A second unbind has nothing left to remove.
	again := c.delete("/api/me/oauth/testoidc")
	if again.status != 422 || again.json(t)["message"] != "当前未绑定该第三方账号" {
		t.Errorf("second unbind = %d %s", again.status, again.text())
	}
}

// TestUnbindRequiresPassword [go] covers the lockout guard: an OAuth-only
// account may not drop its only way in.
func TestUnbindRequiresPassword(t *testing.T) {
	handle := newTestDB(t)
	server := newAPI(t, handle)
	ctx := context.Background()
	queries := db.New(handle)
	oauthOnly, err := queries.CreateUser(ctx, db.CreateUserParams{
		Username:               "oauthonly",
		DisplayName:            "OAuth Only",
		Role:                   "user",
		AllowSendEmailToOthers: false,
		AllowSaveMessage:       true,
		CreatedAt:              time.Now().UnixMilli(),
	})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	if _, err := queries.CreateOAuthBinding(ctx, db.CreateOAuthBindingParams{
		UserID: oauthOnly.ID, Provider: "github", OauthID: "gh-7", CreatedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("create binding: %v", err)
	}
	// Log the account in the way the OAuth callback does: a signed session.
	sessionValue := apihttp.SignSession(oauthOnly.ID, time.Now().Add(apihttp.SessionTTL).UnixMilli())

	request, err := http.NewRequest(http.MethodDelete, server.URL+"/api/me/oauth/github", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	request.AddCookie(&http.Cookie{Name: "np_session", Value: sessionValue})
	reply, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("unbind: %v", err)
	}
	defer func() { _ = reply.Body.Close() }()
	payload, err := io.ReadAll(reply.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if reply.StatusCode != 422 {
		t.Fatalf("status = %d, want 422 (body %s)", reply.StatusCode, payload)
	}
	if !bytes.Contains(payload, []byte("请先设置登录密码后再解绑")) {
		t.Errorf("body = %s", payload)
	}
}

// TestDeleteAccount [go] covers DELETE /api/me: the message-only envelope, the
// cleared cookie, the anonymised row, the dropped relations and the loss of
// access.
func TestDeleteAccount(t *testing.T) {
	handle := newTestDB(t)
	server := newAPI(t, handle)
	user := seedUser(t, handle, userSpec{username: "leaving", password: "leaving-pass", email: "leaving@example.com"})
	other := seedUser(t, handle, userSpec{username: "stayer", password: "stayer-pass"})
	ctx := context.Background()
	queries := db.New(handle)
	channel, err := queries.CreateChannel(ctx, db.CreateChannelParams{
		OwnerID: user.ID, Name: "mine", Type: "bark", Enabled: true,
		Config: "{}", CreatedAt: time.Now().UnixMilli(),
	})
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	if _, err := queries.CreateWebhook(ctx, db.CreateWebhookParams{
		OwnerID: user.ID, Name: "hook", Link: "https://example.com/hook",
		TargetChannel: "mine", Enabled: true, CreatedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("create webhook: %v", err)
	}
	if _, err := queries.CreateOAuthBinding(ctx, db.CreateOAuthBindingParams{
		UserID: user.ID, Provider: "github", OauthID: "gh-1", CreatedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("create binding: %v", err)
	}
	// A channel of somebody else must survive the deletion.
	if _, err := queries.CreateChannel(ctx, db.CreateChannelParams{
		OwnerID: other.ID, Name: "theirs", Type: "bark", Enabled: true,
		Config: "{}", CreatedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("create other channel: %v", err)
	}

	c := newClient(t, server)
	c.mustLogin("leaving", "leaving-pass")

	deleted := c.delete("/api/me")
	if deleted.status != http.StatusOK {
		t.Fatalf("DELETE /api/me = %d, body = %s", deleted.status, deleted.text())
	}
	body := deleted.json(t)
	if body["success"] != true || body["message"] != "账号已注销" {
		t.Errorf("body = %v", body)
	}
	if _, ok := body["data"]; ok {
		t.Errorf("body carries a data key, want message-only envelope: %v", body)
	}
	// The session cookie is cleared in the same answer.
	cleared := deleted.cookie(t, "np_session")
	if cleared.Value != "" || cleared.MaxAge >= 0 {
		t.Errorf("cookie = %+v, want cleared (empty value, negative MaxAge)", cleared)
	}

	// The session is dead immediately, and the old credentials are gone.
	if reply := c.get("/api/me"); reply.status != http.StatusUnauthorized {
		t.Errorf("GET /api/me after delete = %d, want 401", reply.status)
	}
	if reply := newClient(t, server).login("leaving", "leaving-pass"); reply.status != http.StatusUnauthorized {
		t.Errorf("login after delete = %d, want 401", reply.status)
	}

	// The row is soft-deleted and anonymised.
	row, err := queries.GetUserByID(ctx, user.ID)
	if err != nil {
		t.Fatalf("read user: %v", err)
	}
	if row.Username != "deleted_"+itoa(user.ID) {
		t.Errorf("username = %q, want deleted_<id>", row.Username)
	}
	if row.DisplayName != "已注销用户"+itoa(user.ID) {
		t.Errorf("display_name = %q", row.DisplayName)
	}
	if row.Status != "disabled" {
		t.Errorf("status = %q, want disabled", row.Status)
	}
	if !row.DeletedAt.Valid || row.DeletedAt.Int64 == 0 {
		t.Errorf("deletedAt = %v, want a timestamp", row.DeletedAt)
	}
	if row.Email.Valid || row.PasswordHash.Valid || row.AccessToken.Valid {
		t.Errorf("row still carries email/hash/token: %+v", row)
	}

	// Relations are gone; the other account's channel survives.
	channels, err := queries.ListChannelsByOwner(ctx, db.ListChannelsByOwnerParams{OwnerID: user.ID})
	if err != nil {
		t.Fatalf("list channels: %v", err)
	}
	if len(channels) != 0 {
		t.Errorf("channels after delete = %+v, want none", channels)
	}
	webhooks, err := queries.ListWebhooksByOwner(ctx, db.ListWebhooksByOwnerParams{OwnerID: user.ID})
	if err != nil {
		t.Fatalf("list webhooks: %v", err)
	}
	if len(webhooks) != 0 {
		t.Errorf("webhooks after delete = %+v, want none", webhooks)
	}
	bindings, err := queries.ListOAuthBindingsByUser(ctx, user.ID)
	if err != nil {
		t.Fatalf("list bindings: %v", err)
	}
	if len(bindings) != 0 {
		t.Errorf("bindings after delete = %+v, want none", bindings)
	}
	others, err := queries.ListChannelsByOwner(ctx, db.ListChannelsByOwnerParams{OwnerID: other.ID})
	if err != nil {
		t.Fatalf("list other channels: %v", err)
	}
	if len(others) != 1 {
		t.Errorf("other account channels = %+v, want 1 untouched", others)
	}
	// The deleted account's channel id must not have cascaded into the survivor.
	if others[0].ID == channel.ID {
		t.Errorf("channel id reuse: %d", channel.ID)
	}
}

// TestDeleteAccountRefusesRoot [go] mirrors me.service.ts: the instance owner
// cannot delete itself.
func TestDeleteAccountRefusesRoot(t *testing.T) {
	handle := newTestDB(t)
	seedRoot(t, handle)
	server := newAPI(t, handle)
	c := newClient(t, server)
	c.mustLogin("root", "123456")
	c.patch("/api/me", `{"old_password":"123456","password":"root-e2e-pass"}`)

	reply := c.delete("/api/me")
	if reply.status != http.StatusForbidden {
		t.Fatalf("DELETE /api/me as root = %d, want 403 (body %s)", reply.status, reply.text())
	}
	body := reply.json(t)
	if body["code"] != "FORBIDDEN" || body["message"] != "root 用户不能注销，请先转移所有权" {
		t.Errorf("body = %v", body)
	}
	// The account is still usable.
	if after := c.get("/api/me"); after.status != http.StatusOK {
		t.Errorf("GET /api/me after refused delete = %d, want 200", after.status)
	}
}

// itoa formats an int64 without importing strconv at every call site.
func itoa(value int64) string {
	return strings.TrimSuffix(strings.TrimSpace(jsonNumber(value)), ".0")
}

// jsonNumber renders value the way encoding/json renders an integer.
func jsonNumber(value int64) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return string(encoded)
}

// ensure the me package is referenced from the external test package's view.
var _ = me.MessageAccountDeleted
