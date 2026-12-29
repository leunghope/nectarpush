package oauth

// Test fixtures for the oauth module.
//
// The database is built from internal/db/schema.sql (the authoritative DDL from
// stage 1 / T1.1) inside t.TempDir(), so the suite is hermetic. The outbound
// OAuth calls go to an httptest server: discovery, token and userinfo are all
// faked locally and the provider config (which carries every endpoint URL) is
// the injection point — nothing here reaches the public internet.

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// schemaPath is internal/db/schema.sql relative to this package.
const schemaPath = "../../db/schema.sql"

// testNow is the timestamp every fixture row uses (Prisma stores DATETIME as
// INTEGER milliseconds).
const testNow int64 = 1_764_000_000_000

// publicBase is the origin the callback redirects back to.
const publicBase = "http://app.test"

// testDB applies schema.sql to a fresh file database.
func testDB(t *testing.T) *sql.DB {
	t.Helper()
	ddl, err := os.ReadFile(filepath.Clean(schemaPath))
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	handle, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "oauth.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	handle.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = handle.Close() })
	if _, err := handle.ExecContext(context.Background(), string(ddl)); err != nil {
		t.Fatalf("apply schema: %v", err)
	}
	if _, err := handle.ExecContext(context.Background(), "PRAGMA foreign_keys=ON"); err != nil {
		t.Fatalf("enable foreign_keys: %v", err)
	}
	return handle
}

// testService builds a Service pinned to testNow with its own state store.
func testService(t *testing.T, handle *sql.DB, fake *fakeOIDC) *Service {
	t.Helper()
	t.Setenv("PUBLIC_BASE_URL", publicBase)
	fixed := time.UnixMilli(testNow)
	service := New(handle).
		WithStates(NewStateStore().WithClock(func() time.Time { return fixed })).
		WithClock(func() time.Time { return fixed })
	if fake != nil {
		service = service.WithHTTPClient(fake.server.Client())
	}
	return service
}

// seedOption writes one Option row.
func seedOption(t *testing.T, handle *sql.DB, key, value string) {
	t.Helper()
	if err := db.New(handle).UpsertOption(context.Background(), db.UpsertOptionParams{Key: key, Value: value}); err != nil {
		t.Fatalf("seed option %s: %v", key, err)
	}
}

// configureProviders stores the provider list the way the options module does.
func configureProviders(t *testing.T, handle *sql.DB, providers ...Provider) {
	t.Helper()
	encoded, err := json.Marshal(providers)
	if err != nil {
		t.Fatalf("encode providers: %v", err)
	}
	seedOption(t, handle, "OAuth2Providers", string(encoded))
}

// seedUser inserts an account and returns its id.
func seedUser(t *testing.T, handle *sql.DB, username, email, status string) int64 {
	t.Helper()
	emailValue := sql.NullString{}
	if email != "" {
		emailValue = sql.NullString{String: email, Valid: true}
	}
	user, err := db.New(handle).CreateUser(context.Background(), db.CreateUserParams{
		Username:               username,
		DisplayName:            username,
		Role:                   "user",
		Email:                  emailValue,
		MustChangePassword:     false,
		AllowSendEmailToOthers: false,
		AllowSaveMessage:       true,
		CreatedAt:              testNow,
	})
	if err != nil {
		t.Fatalf("seed user %s: %v", username, err)
	}
	if status != "" && status != "active" {
		if _, err := db.New(handle).UpdateUserManage(context.Background(), db.UpdateUserManageParams{SetStatus: true,
			Status: status,
			ID:     user.ID,
		}); err != nil {
			t.Fatalf("set status %s: %v", username, err)
		}
		user.Status = status
	}
	return user.ID
}

// countBindings counts the rows for one user.
func countBindings(t *testing.T, handle *sql.DB, userID int64) int {
	t.Helper()
	rows, err := db.New(handle).ListOAuthBindingsByUser(context.Background(), userID)
	if err != nil {
		t.Fatalf("list bindings: %v", err)
	}
	return len(rows)
}

// fakeOIDC serves a minimal OIDC provider: one discovery document plus token
// and userinfo endpoints whose responses each test can override.
type fakeOIDC struct {
	server *httptest.Server

	mu             sync.Mutex
	discoveryCode  int
	discoveryBody  string
	tokenCode      int
	tokenBody      string
	userinfoCode   int
	userinfoBody   string
	tokenRequests  []string
	userinfoTokens []string
}

// defaultDiscoveryDoc is the document shape of oauth-discovery.spec.ts, with
// endpoints pointed at the fake server.
const defaultDiscoveryDoc = `{
  "issuer": "https://sso.example.com/application/o/nectarpush/",
  "authorization_endpoint": "%[1]s/pd/authorize",
  "token_endpoint": "%[1]s/pd/token",
  "userinfo_endpoint": "%[1]s/pd/userinfo",
  "scopes_supported": ["openid", "email", "profile", "offline_access"]
}`

// newFakeOIDC starts the fake provider and registers cleanup.
func newFakeOIDC(t *testing.T) *fakeOIDC {
	t.Helper()
	fake := &fakeOIDC{
		discoveryCode: http.StatusOK,
		tokenCode:     http.StatusOK,
		tokenBody:     `{"access_token":"tok-1","token_type":"bearer"}`,
		userinfoCode:  http.StatusOK,
		userinfoBody:  `{"sub":"pd-new","email":"pd@example.com"}`,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, WellKnownPath):
			body := fake.discoveryBody
			if body == "" {
				body = strings.ReplaceAll(defaultDiscoveryDoc, "%[1]s", fake.server.URL)
			}
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(fake.discoveryCode)
			_, _ = w.Write([]byte(body))
		case strings.HasSuffix(r.URL.Path, "/token"):
			body, _ := io.ReadAll(r.Body)
			fake.tokenRequests = append(fake.tokenRequests, string(body))
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(fake.tokenCode)
			_, _ = w.Write([]byte(fake.tokenBody))
		case strings.HasSuffix(r.URL.Path, "/userinfo"):
			fake.userinfoTokens = append(fake.userinfoTokens, r.Header.Get("authorization"))
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(fake.userinfoCode)
			_, _ = w.Write([]byte(fake.userinfoBody))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	fake.server = httptest.NewServer(mux)
	t.Cleanup(fake.server.Close)
	return fake
}

// setDiscovery overrides the discovery response.
func (f *fakeOIDC) setDiscovery(status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.discoveryCode, f.discoveryBody = status, body
}

// setToken overrides the token response.
func (f *fakeOIDC) setToken(status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokenCode, f.tokenBody = status, body
}

// setUserinfo overrides the userinfo response.
func (f *fakeOIDC) setUserinfo(status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.userinfoCode, f.userinfoBody = status, body
}

// providerFor builds a provider whose endpoints live on the fake server.
func (f *fakeOIDC) providerFor(id string) Provider {
	return Provider{
		ID:           id,
		DisplayName:  strings.ToUpper(id),
		Enabled:      true,
		AuthorizeURL: f.server.URL + "/" + id + "/authorize",
		TokenURL:     f.server.URL + "/" + id + "/token",
		UserinfoURL:  f.server.URL + "/" + id + "/userinfo",
		ClientID:     "cid",
		ClientSecret: "secret",
		Scope:        defaultScope,
		MapUsername:  "sub",
		MapEmail:     "email",
	}
}

// discoveryURL is the injectable discovery base for the fake provider.
func (f *fakeOIDC) discoveryURL() string { return f.server.URL }

// lastTokenRequest returns the last token request body.
func (f *fakeOIDC) lastTokenRequest() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.tokenRequests) == 0 {
		return ""
	}
	return f.tokenRequests[len(f.tokenRequests)-1]
}
