package auth_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/leunghope/nectarpush/apps/api-go/internal/realtime"
)

// Exercise the production routes, SQLite-backed auth and the real event hub
// together. A mock authenticator would miss broken wiring between these layers.
func signedInClient(t *testing.T, server *httptest.Server, username string) *client {
	t.Helper()
	c := newClient(t, server)
	if r := c.post("/api/auth/register", fmt.Sprintf(`{"username":%q,"password":"transport-42"}`, username)); r.status != http.StatusOK {
		t.Fatalf("register: %d", r.status)
	}
	if r := c.login(username, "transport-42"); r.status != http.StatusOK {
		t.Fatalf("login: %d", r.status)
	}
	return c
}

func TestClientSocketDelivery(t *testing.T) {
	server := newAPI(t, newTestDB(t))
	c := signedInClient(t, server, "wsowner")
	for _, body := range []string{
		`{"name":"live","type":"client","config":{"secret":"local-ws-only"}}`,
		`{"name":"idle","type":"client","config":{"secret":"local-ws-only"}}`,
		`{"name":"store","type":"none"}`,
	} {
		if r := c.post("/api/channels", body); r.status != http.StatusOK {
			t.Fatalf("channel create: %d", r.status)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	dial := func(query string) *websocket.Conn {
		t.Helper()
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws/client?"+query, nil)
		if err != nil {
			t.Fatal("client handshake failed")
		}
		t.Cleanup(func() { _ = conn.CloseNow() })
		return conn
	}
	frame := func(conn *websocket.Conn, kind string) map[string]any {
		t.Helper()
		typ, b, err := conn.Read(ctx)
		var got map[string]any
		if err != nil || typ != websocket.MessageText || json.Unmarshal(b, &got) != nil || got["type"] != kind {
			t.Fatalf("expected %s frame: %v", kind, err)
		}
		return got
	}
	closed := func(conn *websocket.Conn, want websocket.StatusCode) {
		t.Helper()
		_, _, err := conn.Read(ctx)
		if got := websocket.CloseStatus(err); got != want {
			t.Fatalf("close status %d, want %d", got, want)
		}
	}
	closed(dial(""), 4401)
	closed(dial("username=absent&channel=live&secret=local-ws-only"), 4401)
	closed(dial("username=wsowner&channel=store&secret=local-ws-only"), 4403)
	closed(dial("username=wsowner&channel=live&secret=wrong"), 4403)
	idle := c.post("/api/messages", `{"channel":"idle","title":"offline"}`)
	if idle.status != http.StatusOK || idle.json(t)["success"] != false || !strings.Contains(idle.text(), "客户端未连接") {
		t.Fatal("missing disconnected client failure")
	}
	connect := func() *websocket.Conn {
		conn := dial("username=wsowner&channel=live&secret=local-ws-only")
		if frame(conn, "welcome")["channel"] != "live" {
			t.Fatal("wrong welcome channel")
		}
		return conn
	}
	first := connect()
	second := connect()
	if !strings.Contains(fmt.Sprint(frame(first, "offline")["message"]), "新客户端") {
		t.Fatal("missing replacement notice")
	}
	closed(first, 4000)
	sent := c.post("/api/messages", `{"channel":"live","title":"交接","description":"摘要","content":"正文","url":"https://example.com/local","render_mode":"markdown"}`)
	if sent.status != http.StatusOK || sent.json(t)["success"] != true {
		t.Fatal("send after replacement failed")
	}
	got := frame(second, "message")
	for key, want := range map[string]string{"title": "交接", "description": "摘要", "content": "正文", "html_content": "", "url": "https://example.com/local", "render_mode": "markdown"} {
		if got[key] != want {
			t.Errorf("%s mismatch: got %v, want %q", key, got[key], want)
		}
	}
}

func TestSessionEventIsolation(t *testing.T) {
	server := newAPI(t, newTestDB(t))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	open := func(c *client) *bufio.Scanner {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/events", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("subscribe status: %d", resp.StatusCode)
		}
		return bufio.NewScanner(resp.Body)
	}
	alice := signedInClient(t, server, "alice")
	bob := signedInClient(t, server, "bob")
	a, b := open(alice), open(bob)
	for _, c := range []*client{alice, bob} {
		if r := c.post("/api/channels", `{"name":"local","type":"none"}`); r.status != http.StatusOK {
			t.Fatal("create local channel")
		}
	}
	send := func(c *client, title string) {
		r := c.post("/api/messages", fmt.Sprintf(`{"channel":"local","title":%q}`, title))
		if r.status != http.StatusOK || r.json(t)["success"] != true {
			t.Fatal("send local message")
		}
	}
	send(alice, "alice-only")
	send(bob, "bob-only")
	// Queue a barrier behind both completed deliveries. Even a client with no
	// events must read through it; a quiet timeout cannot prove isolation.
	realtime.Default().Broadcast("test.end", struct{}{})
	check := func(s *bufio.Scanner, want string) {
		t.Helper()
		var event string
		var connected, created, delivered bool
		var messageID int64
		for s.Scan() {
			line := s.Text()
			if strings.HasPrefix(line, "event: ") {
				event = strings.TrimPrefix(line, "event: ")
				continue
			}
			data, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			switch event {
			case "connected":
				connected = true
			case "message.created":
				var m realtime.MessageSummary
				if json.Unmarshal([]byte(data), &m) != nil || m.Title == nil || *m.Title != want || created || m.ID <= 0 {
					t.Fatal("wrong owner or duplicate message event")
				}
				messageID = m.ID
				created = true
			case "delivery.updated":
				var d realtime.DeliveryView
				if json.Unmarshal([]byte(data), &d) != nil || d.MessageID == nil || *d.MessageID != messageID || !created {
					t.Fatal("cross-session delivery event")
				}
				if d.Status == "success" {
					delivered = true
				}
			case "test.end":
				if !connected || !created || !delivered {
					t.Fatalf("missing events: connected=%t created=%t delivered=%t", connected, created, delivered)
				}
				return
			}
		}
		t.Fatalf("event stream ended before barrier: %v", s.Err())
	}
	check(a, "alice-only")
	check(b, "bob-only")
}

func TestPublicHTTPContract(t *testing.T) {
	t.Setenv("APP_VERSION", "")
	t.Setenv("npm_package_version", "")
	t.Setenv("GIT_COMMIT", "")
	c := newClient(t, newAPI(t, newTestDB(t)))
	for _, route := range []string{"/api/update/check", "/api/me"} {
		if r := c.get(route); r.status != 401 || r.json(t)["code"] != "UNAUTHORIZED" {
			t.Fatalf("%s: missing session gate", route)
		}
	}
	data := func(path string) map[string]any {
		t.Helper()
		r := c.get("/api/" + path)
		body := r.json(t)
		value, ok := body["data"].(map[string]any)
		if r.status != 200 || !ok || body["success"] != true {
			t.Fatalf("%s: invalid envelope", path)
		}
		return value
	}
	health := data("health")
	if _, ok := health["uptime_seconds"].(float64); !ok || health["database"] != "ok" || health["status"] != "ok" {
		t.Error("unexpected healthy database response")
	}
	version := data("version")
	if commit, ok := version["commit"]; !ok || commit != nil || version["version"] != "test" {
		t.Error("version lost fallback or null commit")
	}
	brand := data("public/branding")
	for _, k := range []string{"site_name", "site_name_en", "icon"} {
		if _, ok := brand[k].(string); !ok {
			t.Errorf("missing branding field %s", k)
		}
	}
	for _, k := range []string{"about", "announcement", "footer"} {
		if _, ok := data("public/" + k)["content"].(string); !ok {
			t.Errorf("missing %s content", k)
		}
	}
}

func TestHTTPValidationContract(t *testing.T) {
	handle := newTestDB(t)
	seedUser(t, handle, struct {
		username, password, role, email, displayName string
		mustChangePassword                           bool
	}{username: "owner", password: "local-pass", role: "root"})
	c := newClient(t, newAPI(t, handle))
	if c.login("owner", "local-pass").status != 200 {
		t.Fatal("owner login failed")
	}
	if r := c.post("/api/channels", `{"name":"local","type":"none"}`); r.status != 200 {
		t.Fatal("create channel failed")
	}
	const huge = "9223372036854775808"
	for _, tc := range []struct{ method, path, body, code string }{
		{"PATCH", "channels/" + huge, "{}", "CHANNEL_NOT_FOUND"},
		{"POST", "channels/" + huge + "/test", "", "CHANNEL_NOT_FOUND"},
		{"DELETE", "channels/" + huge, "", "CHANNEL_NOT_FOUND"},
		{"GET", "channels/" + huge, "", "CHANNEL_NOT_FOUND"},
		{"GET", "messages/204988590768121178658861755872051200", "", "NOT_FOUND"},
		{"GET", "users/" + huge, "", "USER_NOT_FOUND"},
		{"GET", "webhooks/" + huge, "", "WEBHOOK_NOT_FOUND"},
	} {
		r := c.do(tc.method, "/api/"+tc.path, tc.body)
		if r.status != 404 || r.json(t)["code"] != tc.code {
			t.Errorf("%s %s: %d %s", tc.method, tc.path, r.status, r.text())
		}
	}
	for _, q := range []string{"messages?page_size=abc", "messages?page=abc", "messages?page=0", "messages?page_size=101", "messages?until=not-a-date", "messages?since=0677-13-45T99:99:99Z", "users?page_size=abc", "users?page_size=101", "users?page=-1628"} {
		r := c.get("/api/" + q)
		if r.status != 422 || r.json(t)["code"] != "VALIDATION_FAILED" {
			t.Errorf("%s: status=%d", q, r.status)
		}
	}
	if r := c.do("PATCH", "/api/channels/1", "{bad json"); r.status != 400 || r.json(t)["code"] != "VALIDATION_FAILED" || !strings.Contains(r.text(), "JSON") {
		t.Error("wrong malformed JSON envelope")
	}
	if r := c.do("PATCH", "/api/channels/1", `{"description":"still editable"}`); r.status != 200 {
		t.Fatal("valid edit failed")
	}
	if r := c.post("/api/auth/register", `{"username":"tempuser","password":"local-pass"}`); r.status != 200 {
		t.Fatal("create user")
	}
	var id int64
	if err := handle.QueryRowContext(t.Context(), "SELECT id FROM User WHERE username='tempuser'").Scan(&id); err != nil {
		t.Fatal(err)
	}
	if r := c.do("DELETE", fmt.Sprintf("/api/users/%d", id), ""); r.status != 200 {
		t.Fatal("soft delete")
	}
	for _, path := range []string{"/api/users", "/api/auth/register"} {
		r := c.post(path, fmt.Sprintf(`{"username":"deleted_%d","password":"local-pass"}`, id))
		if r.status != 422 || r.json(t)["code"] != "DUPLICATE_NAME" {
			t.Errorf("%s: reserved name returned %d", path, r.status)
		}
	}
}

func TestSessionGateBeforeParameterBinding(t *testing.T) {
	handle := newTestDB(t)
	seedRoot(t, handle)
	c := newClient(t, newAPI(t, handle))
	check := func(status int, code string) {
		t.Helper()
		for _, path := range []string{"/api/channels/9223372036854775808", "/api/messages?page=abc", "/api/users?page_size=abc"} {
			r := c.get(path)
			if r.status != status || r.json(t)["code"] != code {
				t.Errorf("guard priority at %s: %d, want %d", path, r.status, status)
			}
		}
	}
	check(401, "UNAUTHORIZED")
	if c.login("root", "123456").status != 200 {
		t.Fatal("initial login failed")
	}
	check(403, "PASSWORD_CHANGE_REQUIRED")
}
