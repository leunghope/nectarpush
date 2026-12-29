package oauth

// Translations of apps/api/test/oauth-bindings.e2e.spec.ts (D-03 OAuth
// multi-bind) plus the controller branches of auth.controller.ts:126-230.
//
// The e2e spec drives the Nest HTTP app with a stubbed fetch; here the same
// flows go through Service directly and the stubbed fetch is an httptest OIDC
// provider. Every case name keeps the original wording with the `[go]` suffix.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// parseURLForTest parses a redirect target, failing the test on garbage.
func parseURLForTest(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return parsed
}

// startState runs the start step and returns the minted state.
func startState(t *testing.T, service *Service, providerID, mode string, userID int64) (location, state string) {
	t.Helper()
	location, err := service.BuildAuthorizeURL(context.Background(), providerID, mode, userID)
	if err != nil {
		t.Fatalf("BuildAuthorizeURL(%s): %v", providerID, err)
	}
	parsed := parseURLForTest(t, location)
	state = parsed.Query().Get("state")
	if state == "" {
		t.Fatalf("no state in %q", location)
	}
	return location, state
}

// loginCallback runs start → callback for the login flow.
func loginCallback(t *testing.T, service *Service, providerID, code string) (CallbackResult, string) {
	t.Helper()
	_, state := startState(t, service, providerID, "login", 0)
	result, err := service.Callback(context.Background(), providerID, code, state)
	if err != nil {
		t.Fatalf("Callback(%s): %v", providerID, err)
	}
	return result, state
}

// bindCallback runs start → callback for the bind flow.
func bindCallback(t *testing.T, service *Service, providerID, code string, userID int64) CallbackResult {
	t.Helper()
	_, state := startState(t, service, providerID, "bind", userID)
	result, err := service.Callback(context.Background(), providerID, code, state)
	if err != nil {
		t.Fatalf("Callback(%s): %v", providerID, err)
	}
	return result
}

// TestListProviders mirrors GET /api/auth/oauth/providers.
func TestListProviders(t *testing.T) {
	t.Run("returns an empty array when nothing is configured [go]", func(t *testing.T) {
		handle := testDB(t)
		service := testService(t, handle, nil)
		providers, err := service.ListProviders(context.Background())
		if err != nil {
			t.Fatalf("ListProviders: %v", err)
		}
		if len(providers) != 0 {
			t.Fatalf("providers = %+v, want none", providers)
		}
	})

	t.Run("lists only enabled providers with a client id [go]", func(t *testing.T) {
		handle := testDB(t)
		service := testService(t, handle, nil)
		configureProviders(t, handle,
			Provider{ID: "p1", DisplayName: "P1", Enabled: true, ClientID: "cid", Icon: "data:image/png;base64,AAA"},
			Provider{ID: "p2", DisplayName: "P2", Enabled: true, ClientID: "cid"},
			Provider{ID: "p3", DisplayName: "P3", Enabled: false, ClientID: "cid"},
			Provider{ID: "p4", DisplayName: "P4", Enabled: true, ClientID: ""},
		)
		providers, err := service.ListProviders(context.Background())
		if err != nil {
			t.Fatalf("ListProviders: %v", err)
		}
		if len(providers) != 2 || providers[0].ID != "p1" || providers[1].ID != "p2" {
			t.Fatalf("providers = %+v", providers)
		}
		if providers[0].Icon == "" {
			t.Fatal("icon missing")
		}
	})

	t.Run("survives a malformed stored value [go]", func(t *testing.T) {
		handle := testDB(t)
		service := testService(t, handle, nil)
		seedOption(t, handle, "OAuth2Providers", "{not json")
		providers, err := service.ListProviders(context.Background())
		if err != nil {
			t.Fatalf("ListProviders: %v", err)
		}
		if len(providers) != 0 {
			t.Fatalf("providers = %+v, want none", providers)
		}
	})
}

// TestGetProvider mirrors AuthService.getProvider.
func TestGetProvider(t *testing.T) {
	t.Run("reports a provider that is not configured [go]", func(t *testing.T) {
		handle := testDB(t)
		service := testService(t, handle, nil)
		_, err := service.GetProvider(context.Background(), "nope")
		assertErrorCode(t, err, CodeOAuthProviderNotConfig, "OAuth Provider nope 未配置")
	})

	t.Run("reports a disabled provider [go]", func(t *testing.T) {
		handle := testDB(t)
		service := testService(t, handle, nil)
		configureProviders(t, handle, Provider{ID: "pd", Enabled: false, ClientID: "cid", AuthorizeURL: "https://x/a", TokenURL: "https://x/t", UserinfoURL: "https://x/u"})
		_, err := service.GetProvider(context.Background(), "pd")
		assertErrorCode(t, err, CodeOAuthProviderNotConfig, "OAuth Provider pd 已停用")
	})

	t.Run("reports incomplete endpoints for a custom provider [go]", func(t *testing.T) {
		handle := testDB(t)
		service := testService(t, handle, nil)
		configureProviders(t, handle, Provider{ID: "pd", Enabled: true, ClientID: "cid", AuthorizeURL: "https://x/a", TokenURL: "https://x/t"})
		_, err := service.GetProvider(context.Background(), "pd")
		assertErrorCode(t, err, CodeOAuthProviderNotConfig, "OAuth Provider pd 端点未配置完整")
	})

	t.Run("accepts a github provider without explicit endpoints [go]", func(t *testing.T) {
		handle := testDB(t)
		service := testService(t, handle, nil)
		configureProviders(t, handle, Provider{ID: "github", Enabled: true, ClientID: "cid", AuthorizeURL: GitHubPreset().AuthorizeURL, TokenURL: GitHubPreset().TokenURL, UserinfoURL: GitHubPreset().UserinfoURL})
		provider, err := service.GetProvider(context.Background(), "github")
		if err != nil {
			t.Fatalf("GetProvider: %v", err)
		}
		if provider.ID != "github" {
			t.Fatalf("provider = %+v", provider)
		}
	})
}

// TestStart mirrors the oauthStart controller action.
func TestStart(t *testing.T) {
	t.Run("redirects to the provider with the Node parameter order [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		configureProviders(t, handle, fake.providerFor("pd"))
		location, state := startState(t, service, "pd", "login", 0)
		parsed := parseURLForTest(t, location)
		if parsed.Scheme+"://"+parsed.Host+parsed.Path != fake.server.URL+"/pd/authorize" {
			t.Fatalf("location = %q", location)
		}
		if parsed.Query().Get("client_id") != "cid" {
			t.Fatalf("client_id = %q", parsed.Query().Get("client_id"))
		}
		if parsed.Query().Get("redirect_uri") != publicBase+"/api/auth/oauth/pd/callback" {
			t.Fatalf("redirect_uri = %q", parsed.Query().Get("redirect_uri"))
		}
		if parsed.Query().Get("response_type") != "code" {
			t.Fatalf("response_type = %q", parsed.Query().Get("response_type"))
		}
		if parsed.Query().Get("scope") != defaultScope {
			t.Fatalf("scope = %q", parsed.Query().Get("scope"))
		}
		if len(state) != 24 {
			t.Fatalf("state = %q (want 24 hex chars)", state)
		}
	})

	t.Run("fails with OAUTH_PROVIDER_NOT_CONFIGURED for an unknown provider [go]", func(t *testing.T) {
		handle := testDB(t)
		service := testService(t, handle, nil)
		_, err := service.BuildAuthorizeURL(context.Background(), "nope", "login", 0)
		assertErrorCode(t, err, CodeOAuthProviderNotConfig, "OAuth Provider nope 未配置")
	})

	t.Run("keeps the stored state single-use [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		configureProviders(t, handle, fake.providerFor("pd"))
		_, state := startState(t, service, "pd", "login", 0)
		if _, ok := service.states.Consume(state); !ok {
			t.Fatal("first consume failed")
		}
		if _, ok := service.states.Consume(state); ok {
			t.Fatal("state was reusable")
		}
		_ = handle
	})
}

// TestOAuthLogin mirrors the login half of oauth-bindings.e2e.spec.ts.
func TestOAuthLogin(t *testing.T) {
	t.Run("provisions an account on first login [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		configureProviders(t, handle, fake.providerFor("pd"))

		result, _ := loginCallback(t, service, "pd", "TESTCODE")
		if result.Location != "http://app.test/?oauth=ok" {
			t.Fatalf("location = %q", result.Location)
		}
		if !result.SetSession || result.User == nil {
			t.Fatalf("result = %+v, want a session", result)
		}
		if result.User.Username != "pd_pdnew" || result.User.DisplayName != "pd_pdnew" {
			t.Fatalf("username = %q", result.User.Username)
		}
		if !result.User.Email.Valid || result.User.Email.String != "pd@example.com" {
			t.Fatalf("email = %+v", result.User.Email)
		}
		if result.User.MustChangePassword {
			t.Fatal("mustChangePassword = true for an OAuth account")
		}
		if countBindings(t, handle, result.User.ID) != 1 {
			t.Fatalf("bindings = %d, want 1", countBindings(t, handle, result.User.ID))
		}
		channel, err := db.New(handle).GetChannelByOwnerAndType(context.Background(), db.GetChannelByOwnerAndTypeParams{OwnerID: result.User.ID, Type: "email"})
		if err != nil {
			t.Fatalf("email channel: %v", err)
		}
		if channel.Config != `{"account_id":"pd@example.com"}` || !channel.Enabled {
			t.Fatalf("channel = %+v", channel)
		}
	})

	t.Run("reuses the existing binding on the second login [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		configureProviders(t, handle, fake.providerFor("pd"))

		first, _ := loginCallback(t, service, "pd", "TESTCODE")
		second, _ := loginCallback(t, service, "pd", "TESTCODE")
		if first.User == nil || second.User == nil || first.User.ID != second.User.ID {
			t.Fatalf("users = %+v / %+v", first.User, second.User)
		}
		if countBindings(t, handle, first.User.ID) != 1 {
			t.Fatalf("bindings = %d, want 1", countBindings(t, handle, first.User.ID))
		}
	})

	t.Run("binds a second provider to the same account [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		configureProviders(t, handle, fake.providerFor("pa"), fake.providerFor("pb"), fake.providerFor("pc"))
		fake.setUserinfo(http.StatusOK, `{"sub":"alice","email":"alice@example.com"}`)
		result, _ := loginCallback(t, service, "pa", "CODE")
		if result.User == nil {
			t.Fatalf("result = %+v", result)
		}
		bindPa := bindCallback(t, service, "pb", "CODE", result.User.ID)
		if bindPa.Location != "http://app.test/me?oauth_bound=pb" {
			t.Fatalf("location = %q", bindPa.Location)
		}
		if countBindings(t, handle, result.User.ID) != 2 {
			t.Fatalf("bindings = %d, want 2", countBindings(t, handle, result.User.ID))
		}
	})

	t.Run("reports a disabled registration switch [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		configureProviders(t, handle, fake.providerFor("pd"))
		seedOption(t, handle, "RegisterEnabled", "false")

		result, _ := loginCallback(t, service, "pd", "CODE")
		if result.Location != "http://app.test/login?oauth_error=register_disabled" {
			t.Fatalf("location = %q", result.Location)
		}
		if result.SetSession {
			t.Fatal("session minted despite the closed registration switch")
		}
		var count int
		if err := handle.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM "User"`).Scan(&count); err != nil {
			t.Fatalf("count users: %v", err)
		}
		if count != 0 {
			t.Fatalf("users = %d, want 0", count)
		}
	})

	t.Run("refuses an email that belongs to another account [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		configureProviders(t, handle, fake.providerFor("pd"))
		seedUser(t, handle, "taken", "pd@example.com", "active")

		result, _ := loginCallback(t, service, "pd", "CODE")
		if result.Location != "http://app.test/login?oauth_error=oauth_failed" {
			t.Fatalf("location = %q", result.Location)
		}
		if strings.Contains(result.Location, "oauth=ok") || result.SetSession {
			t.Fatalf("result = %+v, want a failure", result)
		}
	})

	t.Run("refuses a disabled account [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		configureProviders(t, handle, fake.providerFor("pd"))
		userID := seedUser(t, handle, "blocked", "pd@example.com", "disabled")
		if _, err := db.New(handle).CreateOAuthBinding(context.Background(), db.CreateOAuthBindingParams{
			UserID: userID, Provider: "pd", OauthID: "pd-new", CreatedAt: testNow,
		}); err != nil {
			t.Fatalf("seed binding: %v", err)
		}

		result, _ := loginCallback(t, service, "pd", "CODE")
		if result.Location != "http://app.test/login?oauth_error=user_disabled" {
			t.Fatalf("location = %q", result.Location)
		}
	})

	t.Run("cleans an orphan binding and re-provisions [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		configureProviders(t, handle, fake.providerFor("pd"))
		userID := seedUser(t, handle, "gone", "", "active")
		if _, err := db.New(handle).CreateOAuthBinding(context.Background(), db.CreateOAuthBindingParams{
			UserID: userID, Provider: "pd", OauthID: "pd-new", CreatedAt: testNow,
		}); err != nil {
			t.Fatalf("seed binding: %v", err)
		}
		if _, err := handle.ExecContext(context.Background(), `UPDATE "User" SET "deletedAt" = ? WHERE "id" = ?`, testNow, userID); err != nil {
			t.Fatalf("soft delete: %v", err)
		}

		result, _ := loginCallback(t, service, "pd", "CODE")
		if result.User == nil || result.User.ID == userID {
			t.Fatalf("user = %+v, want a new account", result.User)
		}
		if result.User.Username != "pd_pdnew" {
			t.Fatalf("username = %q", result.User.Username)
		}
	})

	t.Run("suffixes the username when it is taken [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		configureProviders(t, handle, fake.providerFor("pd"))
		seedUser(t, handle, "pd_pdnew", "", "active")

		result, _ := loginCallback(t, service, "pd", "CODE")
		if result.User == nil || result.User.Username != "pd_pdnew0" {
			t.Fatalf("username = %v", result.User)
		}
	})

	t.Run("sanitises and truncates the username [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		provider := fake.providerFor("abcdefgh")
		configureProviders(t, handle, provider)
		fake.setUserinfo(http.StatusOK, `{"sub":"1234567890"}`)

		result, _ := loginCallback(t, service, "abcdefgh", "CODE")
		if result.User == nil || result.User.Username != "abcdefgh_123" {
			t.Fatalf("username = %v", result.User)
		}
	})

	t.Run("skips the email channel when no email is mapped [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		configureProviders(t, handle, fake.providerFor("pd"))
		fake.setUserinfo(http.StatusOK, `{"sub":"no-mail"}`)

		result, _ := loginCallback(t, service, "pd", "CODE")
		if result.User == nil {
			t.Fatalf("result = %+v", result)
		}
		if _, err := db.New(handle).GetChannelByOwnerAndType(context.Background(), db.GetChannelByOwnerAndTypeParams{OwnerID: result.User.ID, Type: "email"}); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("email channel error = %v, want no rows", err)
		}
	})

	t.Run("maps a DUPLICATE_NAME fallback onto oauth_failed [go]", func(t *testing.T) {
		// A soft-deleted account owns both the username and the email, so the
		// username pre-check cannot see it and the unique index fires.
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		configureProviders(t, handle, fake.providerFor("pd"))
		userID := seedUser(t, handle, "pd_pdnew", "pd@example.com", "active")
		if _, err := handle.ExecContext(context.Background(), `UPDATE "User" SET "deletedAt" = ? WHERE "id" = ?`, testNow, userID); err != nil {
			t.Fatalf("soft delete: %v", err)
		}

		result, _ := loginCallback(t, service, "pd", "CODE")
		if result.Location != "http://app.test/login?oauth_error=oauth_failed" {
			t.Fatalf("location = %q", result.Location)
		}
	})
}

// TestOAuthBind mirrors the bind half of oauth-bindings.e2e.spec.ts.
func TestOAuthBind(t *testing.T) {
	t.Run("binds an identity to the signed-in account [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		configureProviders(t, handle, fake.providerFor("pd"))
		userID := seedUser(t, handle, "alice", "", "active")

		result := bindCallback(t, service, "pd", "CODE", userID)
		if result.Location != "http://app.test/me?oauth_bound=pd" {
			t.Fatalf("location = %q", result.Location)
		}
		if countBindings(t, handle, userID) != 1 {
			t.Fatalf("bindings = %d, want 1", countBindings(t, handle, userID))
		}
	})

	t.Run("is idempotent for the same account [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		configureProviders(t, handle, fake.providerFor("pd"))
		userID := seedUser(t, handle, "alice", "", "active")

		bindCallback(t, service, "pd", "CODE", userID)
		result := bindCallback(t, service, "pd", "CODE", userID)
		if result.Location != "http://app.test/me?oauth_bound=pd" {
			t.Fatalf("location = %q", result.Location)
		}
		if countBindings(t, handle, userID) != 1 {
			t.Fatalf("bindings = %d, want 1", countBindings(t, handle, userID))
		}
	})

	t.Run("refuses an identity owned by another account [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		configureProviders(t, handle, fake.providerFor("pc"))
		alice := seedUser(t, handle, "alice", "", "active")
		bob := seedUser(t, handle, "bob", "", "active")
		if _, err := db.New(handle).CreateOAuthBinding(context.Background(), db.CreateOAuthBindingParams{
			UserID: alice, Provider: "pc", OauthID: "pd-new", CreatedAt: testNow,
		}); err != nil {
			t.Fatalf("seed binding: %v", err)
		}

		result := bindCallback(t, service, "pc", "CODE", bob)
		if result.Location != "http://app.test/me?oauth_error=already_bound" {
			t.Fatalf("location = %q", result.Location)
		}
		if countBindings(t, handle, bob) != 0 {
			t.Fatalf("bob bindings = %d, want 0", countBindings(t, handle, bob))
		}
		if countBindings(t, handle, alice) != 1 {
			t.Fatalf("alice bindings = %d, want 1", countBindings(t, handle, alice))
		}
	})

	t.Run("releases the identity after unbinding [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		configureProviders(t, handle, fake.providerFor("pe"))
		alice := seedUser(t, handle, "alice", "", "active")
		bob := seedUser(t, handle, "bob", "", "active")
		binding, err := db.New(handle).CreateOAuthBinding(context.Background(), db.CreateOAuthBindingParams{
			UserID: alice, Provider: "pe", OauthID: "pd-new", CreatedAt: testNow,
		})
		if err != nil {
			t.Fatalf("seed binding: %v", err)
		}
		// DELETE /api/me/oauth/:provider (T3.7) deletes by row id.
		if err := db.New(handle).DeleteOAuthBinding(context.Background(), binding.ID); err != nil {
			t.Fatalf("unbind: %v", err)
		}

		result := bindCallback(t, service, "pe", "CODE", bob)
		if result.Location != "http://app.test/me?oauth_bound=pe" {
			t.Fatalf("location = %q", result.Location)
		}
		if countBindings(t, handle, bob) != 1 {
			t.Fatalf("bob bindings = %d, want 1", countBindings(t, handle, bob))
		}
	})

	t.Run("refuses an identity bound to a soft-deleted account? no — reclaims it [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		configureProviders(t, handle, fake.providerFor("pf"))
		ghost := seedUser(t, handle, "ghost", "", "active")
		bob := seedUser(t, handle, "bob", "", "active")
		if _, err := db.New(handle).CreateOAuthBinding(context.Background(), db.CreateOAuthBindingParams{
			UserID: ghost, Provider: "pf", OauthID: "pd-new", CreatedAt: testNow,
		}); err != nil {
			t.Fatalf("seed binding: %v", err)
		}
		if _, err := handle.ExecContext(context.Background(), `UPDATE "User" SET "deletedAt" = ? WHERE "id" = ?`, testNow, ghost); err != nil {
			t.Fatalf("soft delete: %v", err)
		}

		result := bindCallback(t, service, "pf", "CODE", bob)
		if result.Location != "http://app.test/me?oauth_bound=pf" {
			t.Fatalf("location = %q", result.Location)
		}
		if countBindings(t, handle, bob) != 1 {
			t.Fatalf("bob bindings = %d, want 1", countBindings(t, handle, bob))
		}
	})

	t.Run("reports a missing account [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		configureProviders(t, handle, fake.providerFor("pd"))

		result := bindCallback(t, service, "pd", "CODE", 424242)
		if result.Location != "http://app.test/me?oauth_error=user_not_found" {
			t.Fatalf("location = %q", result.Location)
		}
	})

	t.Run("rejects a bind state without a user id [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		configureProviders(t, handle, fake.providerFor("pd"))
		state, err := randomToken(12)
		if err != nil {
			t.Fatalf("state: %v", err)
		}
		service.states.Put(state, StatePayload{ExpiresAt: testNow + 1, Mode: "bind"})

		result, err := service.Callback(context.Background(), "pd", "CODE", state)
		if err != nil {
			t.Fatalf("Callback: %v", err)
		}
		if result.Location != "http://app.test/me?oauth_error=state_mismatch" {
			t.Fatalf("location = %q", result.Location)
		}
	})
}

// TestCallbackState covers the state machine branches of the callback.
func TestCallbackState(t *testing.T) {
	t.Run("rejects a callback without state [go]", func(t *testing.T) {
		handle := testDB(t)
		service := testService(t, handle, nil)
		result, err := service.Callback(context.Background(), "pd", "CODE", "")
		if err != nil {
			t.Fatalf("Callback: %v", err)
		}
		if result.Location != "http://app.test/login?oauth_error=state_mismatch" {
			t.Fatalf("location = %q", result.Location)
		}
	})

	t.Run("rejects an unknown state [go]", func(t *testing.T) {
		handle := testDB(t)
		service := testService(t, handle, nil)
		result, err := service.Callback(context.Background(), "pd", "CODE", "deadbeef")
		if err != nil {
			t.Fatalf("Callback: %v", err)
		}
		if result.Location != "http://app.test/login?oauth_error=state_mismatch" {
			t.Fatalf("location = %q", result.Location)
		}
	})

	t.Run("rejects a reused state [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		configureProviders(t, handle, fake.providerFor("pd"))
		_, state := startState(t, service, "pd", "login", 0)

		if _, err := service.Callback(context.Background(), "pd", "CODE", state); err != nil {
			t.Fatalf("first callback: %v", err)
		}
		result, err := service.Callback(context.Background(), "pd", "CODE", state)
		if err != nil {
			t.Fatalf("second callback: %v", err)
		}
		if result.Location != "http://app.test/login?oauth_error=state_mismatch" {
			t.Fatalf("location = %q", result.Location)
		}
	})

	t.Run("rejects an expired state [go]", func(t *testing.T) {
		handle := testDB(t)
		service := testService(t, handle, nil)
		state, err := randomToken(12)
		if err != nil {
			t.Fatalf("state: %v", err)
		}
		service.states.Put(state, StatePayload{ExpiresAt: testNow - 1, Mode: "login"})

		result, err := service.Callback(context.Background(), "pd", "CODE", state)
		if err != nil {
			t.Fatalf("Callback: %v", err)
		}
		if result.Location != "http://app.test/login?oauth_error=state_mismatch" {
			t.Fatalf("location = %q", result.Location)
		}
	})

	t.Run("reports a missing code as missing_code [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		configureProviders(t, handle, fake.providerFor("pd"))
		_, state := startState(t, service, "pd", "login", 0)

		result, err := service.Callback(context.Background(), "pd", "", state)
		if err != nil {
			t.Fatalf("Callback: %v", err)
		}
		if result.Location != "http://app.test/login?oauth_error=missing_code" {
			t.Fatalf("location = %q", result.Location)
		}
	})

	t.Run("reports an unconfigured provider as provider_not_configured [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		configureProviders(t, handle, fake.providerFor("pd"))
		_, state := startState(t, service, "pd", "login", 0)

		result, err := service.Callback(context.Background(), "nope", "CODE", state)
		if err != nil {
			t.Fatalf("Callback: %v", err)
		}
		if result.Location != "http://app.test/login?oauth_error=provider_not_configured" {
			t.Fatalf("location = %q", result.Location)
		}
	})
}

// TestFetchIdentity covers AuthService.fetchIdentity.
func TestFetchIdentity(t *testing.T) {
	t.Run("posts a form-encoded token request with the redirect uri [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		provider := fake.providerFor("pd")

		if _, err := service.FetchIdentity(context.Background(), provider, "CODE", "http://app.test/cb"); err != nil {
			t.Fatalf("FetchIdentity: %v", err)
		}
		body := fake.lastTokenRequest()
		values := parseFormForTest(t, body)
		if values.Get("client_id") != "cid" || values.Get("client_secret") != "secret" {
			t.Fatalf("token body = %q", body)
		}
		if values.Get("redirect_uri") != "http://app.test/cb" || values.Get("grant_type") != "authorization_code" {
			t.Fatalf("token body = %q", body)
		}
	})

	t.Run("accepts a form-urlencoded token response [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		fake.setToken(http.StatusOK, "access_token=tok2&token_type=bearer&scope=read")

		who, err := service.FetchIdentity(context.Background(), fake.providerFor("pd"), "CODE", "")
		if err != nil {
			t.Fatalf("FetchIdentity: %v", err)
		}
		if who.oauthID != "pd-new" {
			t.Fatalf("identity = %+v", who)
		}
	})

	t.Run("reports a missing access_token [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		fake.setToken(http.StatusUnauthorized, `{"error":"invalid_grant"}`)

		_, err := service.FetchIdentity(context.Background(), fake.providerFor("pd"), "CODE", "")
		assertErrorCode(t, err, CodeUnauthorized, "OAuth 授权失败：未获取到 access_token")
		if ErrorSlug(err) != "unauthorized" {
			t.Fatalf("slug = %q", ErrorSlug(err))
		}
	})

	t.Run("reports a missing mapped username field [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		fake.setUserinfo(http.StatusOK, `{"email":"x@example.com"}`)

		_, err := service.FetchIdentity(context.Background(), fake.providerFor("pd"), "CODE", "")
		assertErrorCode(t, err, CodeUnauthorized, "OAuth 用户信息缺少字段 sub")
	})

	t.Run("tolerates a non-JSON userinfo body [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)
		fake.setUserinfo(http.StatusOK, "<html>nope</html>")

		_, err := service.FetchIdentity(context.Background(), fake.providerFor("pd"), "CODE", "")
		assertErrorCode(t, err, CodeUnauthorized, "OAuth 用户信息缺少字段 sub")
	})

	t.Run("sends the bearer token to userinfo [go]", func(t *testing.T) {
		handle := testDB(t)
		fake := newFakeOIDC(t)
		service := testService(t, handle, fake)

		if _, err := service.FetchIdentity(context.Background(), fake.providerFor("pd"), "CODE", ""); err != nil {
			t.Fatalf("FetchIdentity: %v", err)
		}
		fake.mu.Lock()
		defer fake.mu.Unlock()
		if len(fake.userinfoTokens) != 1 || fake.userinfoTokens[0] != "Bearer tok-1" {
			t.Fatalf("authorization = %v", fake.userinfoTokens)
		}
	})
}

// TestUsernameBase covers the username derivation rules.
func TestUsernameBase(t *testing.T) {
	cases := []struct{ in, want string }{
		{"pd_pd-new", "pd_pdnew"},
		{"abcdefgh_1234567890", "abcdefgh_123"},
		{"github_42", "github_42"},
		{"!!!", ""},
	}
	for _, testCase := range cases {
		if got := usernameBase(testCase.in); got != testCase.want {
			t.Fatalf("usernameBase(%q) = %q, want %q", testCase.in, got, testCase.want)
		}
	}
}

// TestMergeAccountID covers the channel config merge of ensureEmailChannel.
func TestMergeAccountID(t *testing.T) {
	cases := []struct{ config, email, want string }{
		{`{}`, "a@example.com", `{"account_id":"a@example.com"}`},
		{`{"account_id":"old@example.com","other":"x"}`, "new@example.com", `{"account_id":"new@example.com","other":"x"}`},
		{`{"other":"x"}`, "a@example.com", `{"other":"x","account_id":"a@example.com"}`},
		{`not json`, "a@example.com", `{"account_id":"a@example.com"}`},
	}
	for _, testCase := range cases {
		if got := mergeAccountID(testCase.config, testCase.email); got != testCase.want {
			t.Fatalf("mergeAccountID(%q, %q) = %q, want %q", testCase.config, testCase.email, got, testCase.want)
		}
	}
}

// TestUniqueViolation covers the real SQLite error text, so the branch that
// maps a lost race onto a documented code is exercised against the driver we
// actually ship instead of a guess.
func TestUniqueViolation(t *testing.T) {
	handle := testDB(t)
	queries := db.New(handle)
	userID := seedUser(t, handle, "racer", "", "active")
	params := db.CreateOAuthBindingParams{UserID: userID, Provider: "pd", OauthID: "race", CreatedAt: testNow}
	if _, err := queries.CreateOAuthBinding(context.Background(), params); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	_, err := queries.CreateOAuthBinding(context.Background(), params)
	if err == nil {
		t.Fatal("duplicate binding insert succeeded")
	}
	t.Logf("sqlite unique violation text: %v", err)
	if !isUniqueViolation(err) {
		t.Fatalf("isUniqueViolation(%v) = false", err)
	}
	if isUniqueViolation(errors.New("some other failure")) {
		t.Fatal("isUniqueViolation matched an unrelated error")
	}

	other := seedUser(t, handle, "racer2", "", "active")
	_, emailErr := queries.CreateUser(context.Background(), db.CreateUserParams{
		Username: "racer2", DisplayName: "racer2", Role: "user",
		Email:     sql.NullString{String: "racer2@example.com", Valid: true},
		CreatedAt: testNow,
	})
	_ = other
	if emailErr == nil || !isUniqueViolation(emailErr) {
		t.Fatalf("username unique violation not detected: %v", emailErr)
	}
}

// TestPublicBase covers the ServerAddress / PUBLIC_BASE_URL / fallback order.
func TestPublicBase(t *testing.T) {
	t.Run("prefers the stored ServerAddress [go]", func(t *testing.T) {
		handle := testDB(t)
		service := testService(t, handle, nil)
		seedOption(t, handle, "ServerAddress", "https://np.example.com/")
		settings, err := service.LoadSettings(context.Background())
		if err != nil {
			t.Fatalf("LoadSettings: %v", err)
		}
		if base := PublicBase(settings); base != "https://np.example.com" {
			t.Fatalf("public base = %q", base)
		}
	})

	t.Run("falls back to PUBLIC_BASE_URL [go]", func(t *testing.T) {
		handle := testDB(t)
		service := testService(t, handle, nil)
		settings, err := service.LoadSettings(context.Background())
		if err != nil {
			t.Fatalf("LoadSettings: %v", err)
		}
		if base := PublicBase(settings); base != publicBase {
			t.Fatalf("public base = %q", base)
		}
	})

	t.Run("builds the callback url from the provider id [go]", func(t *testing.T) {
		handle := testDB(t)
		service := testService(t, handle, nil)
		callback, err := service.CallbackURL(context.Background(), "pd")
		if err != nil {
			t.Fatalf("CallbackURL: %v", err)
		}
		if callback != publicBase+"/api/auth/oauth/pd/callback" {
			t.Fatalf("callback = %q", callback)
		}
	})
}

// TestErrorSlug covers oauthErrorSlug's mapping table.
func TestErrorSlug(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{NewError(CodeOAuthAlreadyBound, "x"), "already_bound"},
		{NewError(CodeUserDisabled, "x"), "user_disabled"},
		{NewError(CodeUserNotFound, "x"), "user_not_found"},
		{NewError(CodeOAuthProviderNotConfig, "x"), "provider_not_configured"},
		{NewError(CodeForbidden, "x"), "register_disabled"},
		{NewError(CodeUnauthorized, "x"), "unauthorized"},
		{NewError(CodeValidationFailed, "x"), "oauth_failed"},
		{NewError(CodeDuplicateName, "x"), "oauth_failed"},
		{NewError("access_denied", "x"), "access_denied"},
		{errors.New("boom"), "oauth_failed"},
	}
	for _, testCase := range cases {
		if got := ErrorSlug(testCase.err); got != testCase.want {
			t.Fatalf("ErrorSlug(%v) = %q, want %q", testCase.err, got, testCase.want)
		}
	}
}

// TestParseOrderedObject keeps the channel config helper honest.
func TestParseOrderedObject(t *testing.T) {
	pairs := parseOrderedObject(`{"b":1,"a":{"nested":true}}`)
	if len(pairs) != 2 || pairs[0].key != "b" || pairs[1].key != "a" {
		t.Fatalf("pairs = %+v", pairs)
	}
	if parsed := parseOrderedObject(`[1,2]`); parsed != nil {
		t.Fatalf("array parsed as object: %+v", parsed)
	}
}

// TestJSONNumberString keeps jsString's numeric formatting pinned.
func TestJSONNumberString(t *testing.T) {
	var decoded map[string]any
	if err := json.Unmarshal([]byte(`{"id":1234567890123,"flag":true}`), &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got := jsString(decoded["id"]); got != "1234567890123" {
		t.Fatalf("jsString(number) = %q", got)
	}
	if got := jsString(decoded["flag"]); got != "true" {
		t.Fatalf("jsString(bool) = %q", got)
	}
	if got := jsString(map[string]any{"a": 1}); got != "" {
		t.Fatalf("jsString(object) = %q, want the documented empty fallback", got)
	}
}
