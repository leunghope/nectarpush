package options

// Tests for the options module.
//
// Case names carry a `[go]` suffix. There is no dedicated Node spec for this
// module (it is covered by apps/api/test/contract.e2e.spec.ts plus the OpenAPI
// contract), so the expectations below are the ones measured against the running
// Node build — see docs/qa-evidence/go-migration/t3.9-t3.10-run.txt for the raw
// probe transcripts.
//
// The database is built from internal/db/schema.sql (the authoritative DDL) into
// a throwaway file under t.TempDir(), never /tmp/np-seed.db. The HTTP layer is
// not exercised here: status codes and envelopes are pinned by the parity run
// (scripts/go-parity/cases/options.txt).

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/oauth"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/public"
)

// schemaPath is internal/db/schema.sql relative to this package.
const schemaPath = "../../db/schema.sql"

// testDB applies schema.sql to a fresh file database.
func testDB(t *testing.T) *sql.DB {
	t.Helper()
	ddl, err := os.ReadFile(filepath.Clean(schemaPath))
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	handle, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "options.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	handle.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = handle.Close() })
	if _, err := handle.ExecContext(context.Background(), string(ddl)); err != nil {
		t.Fatalf("apply schema: %v", err)
	}
	return handle
}

// seedOption writes one Option row directly, bypassing the module (some cases
// need a stored value the service itself would reject, e.g. a hand-edited row).
func seedOption(t *testing.T, handle *sql.DB, key, value string) {
	t.Helper()
	_, err := handle.ExecContext(context.Background(),
		`INSERT INTO "Option" ("key","value") VALUES (?,?)`, key, value)
	if err != nil {
		t.Fatalf("seed %s: %v", key, err)
	}
}

// keys returns the item keys in order.
func keys(list List) []string {
	out := make([]string, 0, len(list.Items))
	for _, item := range list.Items {
		out = append(out, item.Key)
	}
	return out
}

// findItem returns the item for key.
func findItem(t *testing.T, list List, key string) Item {
	t.Helper()
	for _, item := range list.Items {
		if item.Key == key {
			return item
		}
	}
	t.Fatalf("item %q not found in %v", key, keys(list))
	return Item{}
}

// TestAllDefaults covers the empty-database answer: 21 entries, sorted, masked.
func TestAll(t *testing.T) {
	ctx := context.Background()

	t.Run("an empty database renders the 21 defaults sorted by key [go]", func(t *testing.T) {
		service := New(testDB(t), Config{})
		list, err := service.All(ctx)
		if err != nil {
			t.Fatalf("all: %v", err)
		}
		if len(list.Items) != 21 {
			t.Fatalf("items = %d, want 21 (%v)", len(list.Items), keys(list))
		}
		want := []string{
			"About", "EmailVerificationEnabled", "Footer", "HomePageLink",
			"MessagePersistenceEnabled", "MessageRenderEnabled", "Notice",
			"OAuth2Providers", "PasswordLoginEnabled", "RegisterEnabled",
			"SMTPAccount", "SMTPPort", "SMTPServer", "SMTPToken", "ServerAddress",
			"SiteEnglishName", "SiteIcon", "SystemName", "TurnstileCheckEnabled",
			"TurnstileSecretKey", "TurnstileSiteKey",
		}
		got := keys(list)
		if len(got) != len(want) {
			t.Fatalf("keys = %v", got)
		}
		for index := range want {
			if got[index] != want[index] {
				t.Fatalf("keys[%d] = %q, want %q", index, got[index], want[index])
			}
		}

		systemName := findItem(t, list, "SystemName")
		if systemName.Value != "蜂鸟推送" || systemName.Sensitive || !systemName.Configured {
			t.Fatalf("SystemName = %+v", systemName)
		}
		registerEnabled := findItem(t, list, "RegisterEnabled")
		if registerEnabled.Value != "true" || registerEnabled.Sensitive {
			t.Fatalf("RegisterEnabled = %+v", registerEnabled)
		}
		smtpPort := findItem(t, list, "SMTPPort")
		if smtpPort.Value != "465" {
			t.Fatalf("SMTPPort = %+v", smtpPort)
		}
		providers := findItem(t, list, "OAuth2Providers")
		if providers.Value != "[]" || providers.Sensitive || !providers.Configured {
			t.Fatalf("OAuth2Providers = %+v", providers)
		}

		// The wire member order measured against Node: key,value,sensitive,configured.
		encoded, err := json.Marshal(findItem(t, list, "SMTPToken"))
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if string(encoded) != `{"key":"SMTPToken","value":"","sensitive":true,"configured":false}` {
			t.Fatalf("SMTPToken payload = %s", encoded)
		}
	})

	t.Run("sensitive values are masked but report configured [go]", func(t *testing.T) {
		handle := testDB(t)
		seedOption(t, handle, "SMTPToken", "secret-token")
		seedOption(t, handle, "TurnstileSecretKey", "")
		service := New(handle, Config{})
		list, err := service.All(ctx)
		if err != nil {
			t.Fatalf("all: %v", err)
		}
		token := findItem(t, list, "SMTPToken")
		if token.Value != "" || !token.Sensitive || !token.Configured {
			t.Fatalf("SMTPToken = %+v, want masked + configured", token)
		}
		secret := findItem(t, list, "TurnstileSecretKey")
		if secret.Value != "" || !secret.Sensitive || secret.Configured {
			t.Fatalf("TurnstileSecretKey = %+v, want masked + not configured", secret)
		}
		// A `…Enabled` switch is never sensitive, even though "Enabled" contains
		// none of the secret keywords — the rule also protects future keys.
		if findItem(t, list, "EmailVerificationEnabled").Sensitive {
			t.Fatal("EmailVerificationEnabled reported sensitive")
		}
	})

	t.Run("stored values override defaults and unknown keys join the list [go]", func(t *testing.T) {
		handle := testDB(t)
		seedOption(t, handle, "SystemName", "自定义站点")
		seedOption(t, handle, "NoSuchKey", "v1")
		service := New(handle, Config{})
		list, err := service.All(ctx)
		if err != nil {
			t.Fatalf("all: %v", err)
		}
		if len(list.Items) != 22 {
			t.Fatalf("items = %d, want 22", len(list.Items))
		}
		if got := findItem(t, list, "SystemName").Value; got != "自定义站点" {
			t.Fatalf("SystemName = %q", got)
		}
		unknown := findItem(t, list, "NoSuchKey")
		if unknown.Value != "v1" || unknown.Sensitive || !unknown.Configured {
			t.Fatalf("NoSuchKey = %+v", unknown)
		}
		// "NoSuchKey" sorts after "MessageRenderEnabled" and before "Notice".
		got := keys(list)
		index := -1
		for position, key := range got {
			if key == "NoSuchKey" {
				index = position
			}
		}
		if index < 0 || got[index-1] != "MessageRenderEnabled" || got[index+1] != "Notice" {
			t.Fatalf("NoSuchKey position = %d in %v", index, got)
		}
	})
}

// TestOAuth2ProvidersRedaction pins the measured provider view.
func TestOAuth2ProvidersRedaction(t *testing.T) {
	ctx := context.Background()

	t.Run("GET /api/options redacts client_secret into has_secret [go]", func(t *testing.T) {
		handle := testDB(t)
		seedOption(t, handle, "OAuth2Providers",
			`[{"id":"github","client_id":"cid","client_secret":"sec"}]`)
		service := New(handle, Config{})
		list, err := service.All(ctx)
		if err != nil {
			t.Fatalf("all: %v", err)
		}
		item := findItem(t, list, "OAuth2Providers")
		// Measured against Node (`redactProviders(normalizeProviders(...))` in
		// apps/api/dist): discovery_url is appended before icon when the stored
		// provider carries neither key (normalizeProviders sets discovery_url
		// first). The previous expectation put icon first, which only matched
		// Node for rows that already had an icon — see TD-07 in tech-debt-run.txt.
		want := `[{"id":"github","display_name":"GitHub","enabled":true,` +
			`"authorize_url":"https://github.com/login/oauth/authorize",` +
			`"token_url":"https://github.com/login/oauth/access_token",` +
			`"userinfo_url":"https://api.github.com/user",` +
			`"client_id":"cid","scope":"read:user user:email",` +
			`"map_username":"login","map_email":"email",` +
			`"discovery_url":"","icon":"","has_secret":true}]`
		if item.Value != want {
			t.Fatalf("value = %s\nwant    %s", item.Value, want)
		}
		if strings.Contains(item.Value, "client_secret") || strings.Contains(item.Value, `"sec"`) {
			t.Fatal("redacted value leaks the secret")
		}
		if item.Sensitive || !item.Configured {
			t.Fatalf("item = %+v, want sensitive:false configured:true", item)
		}
	})

	t.Run("a provider without a secret reports has_secret:false [go]", func(t *testing.T) {
		handle := testDB(t)
		seedOption(t, handle, "OAuth2Providers", `[{"id":"github","client_id":"cid"}]`)
		service := New(handle, Config{})
		list, err := service.All(ctx)
		if err != nil {
			t.Fatalf("all: %v", err)
		}
		value := findItem(t, list, "OAuth2Providers").Value
		if !strings.HasSuffix(value, `"has_secret":false}]`) {
			t.Fatalf("value = %s", value)
		}
	})

	t.Run("an unparsable stored document still renders an array [go]", func(t *testing.T) {
		handle := testDB(t)
		seedOption(t, handle, "OAuth2Providers", "not-json")
		service := New(handle, Config{})
		list, err := service.All(ctx)
		if err != nil {
			t.Fatalf("all: %v", err)
		}
		if got := findItem(t, list, "OAuth2Providers").Value; got != "[]" {
			t.Fatalf("value = %q, want []", got)
		}
	})
}

// TestOAuth2ProvidersUnknownFields pins TD-07: fields the provider model does
// not know about survive a read and a write, in the order Node keeps them. Every
// expectation below was produced by running the real Node module
// (apps/api/dist/modules/oauth/providers.js) on the same input — see
// docs/qa-evidence/go-migration/tech-debt-run.txt §5.
func TestOAuth2ProvidersUnknownFields(t *testing.T) {
	ctx := context.Background()

	t.Run("GET /api/options keeps unknown members in place [go]", func(t *testing.T) {
		handle := testDB(t)
		seedOption(t, handle, "OAuth2Providers", `[{"name":"别名",`+
			`"authorization_url":"https://legacy/x","id":"custom1","client_id":"cid",`+
			`"client_secret":"s3cr3t","scope":"openid","map_username":"u","map_email":"e",`+
			`"authorize_url":"https://a.example/auth","token_url":"https://a.example/token",`+
			`"userinfo_url":"https://a.example/ui"}]`)
		service := New(handle, Config{})
		list, err := service.All(ctx)
		if err != nil {
			t.Fatalf("all: %v", err)
		}
		want := `[{"name":"别名","authorization_url":"https://legacy/x","id":"custom1",` +
			`"client_id":"cid","scope":"openid","map_username":"u","map_email":"e",` +
			`"authorize_url":"https://a.example/auth","token_url":"https://a.example/token",` +
			`"userinfo_url":"https://a.example/ui","display_name":"custom1","enabled":true,` +
			`"discovery_url":"","icon":"","has_secret":true}]`
		if got := findItem(t, list, "OAuth2Providers").Value; got != want {
			t.Fatalf("value = %s\nwant    %s", got, want)
		}
	})

	t.Run("set() keeps unknown members of the incoming document [go]", func(t *testing.T) {
		handle := testDB(t)
		seedOption(t, handle, "OAuth2Providers",
			`[{"id":"github","client_id":"old-cid","client_secret":"old-secret","name":"gh-alias"}]`)
		service := New(handle, Config{})
		if err := service.Set(ctx, "OAuth2Providers",
			`[{"id":"github","client_id":"new-cid","client_secret":"",`+
				`"authorization_url":"https://kept"}]`); err != nil {
			t.Fatalf("set: %v", err)
		}
		stored, err := service.Get(ctx, "OAuth2Providers")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		want := `[{"id":"github","display_name":"GitHub","enabled":true,` +
			`"authorize_url":"https://github.com/login/oauth/authorize",` +
			`"token_url":"https://github.com/login/oauth/access_token",` +
			`"userinfo_url":"https://api.github.com/user","client_id":"new-cid",` +
			`"client_secret":"old-secret","scope":"read:user user:email",` +
			`"map_username":"login","map_email":"email",` +
			`"authorization_url":"https://kept","icon":""}]`
		if stored != want {
			t.Fatalf("stored = %s\nwant     %s", stored, want)
		}
	})

	t.Run("a document normalizeProviders rejects is redacted as-is [go]", func(t *testing.T) {
		handle := testDB(t)
		seedOption(t, handle, "OAuth2Providers", `[{"id":"github","client_id":"cid",`+
			`"client_secret":"s","extra":"kept"},{"id":"github","client_id":"cid2"}]`)
		service := New(handle, Config{})
		list, err := service.All(ctx)
		if err != nil {
			t.Fatalf("all: %v", err)
		}
		want := `[{"id":"github","client_id":"cid","extra":"kept","has_secret":true},` +
			`{"id":"github","client_id":"cid2","has_secret":false}]`
		if got := findItem(t, list, "OAuth2Providers").Value; got != want {
			t.Fatalf("value = %s\nwant    %s", got, want)
		}
	})
}

// TestSet covers the write path: dependency gate, provider transform, unknown
// keys.
func TestSet(t *testing.T) {
	ctx := context.Background()

	t.Run("an unknown key is accepted and persisted [go]", func(t *testing.T) {
		service := New(testDB(t), Config{})
		if err := service.Set(ctx, "NoSuchKey", "v1"); err != nil {
			t.Fatalf("set: %v", err)
		}
		value, err := service.Get(ctx, "NoSuchKey")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if value != "v1" {
			t.Fatalf("value = %q", value)
		}
	})

	t.Run("a stored value is updated in place [go]", func(t *testing.T) {
		service := New(testDB(t), Config{})
		if err := service.Set(ctx, "SystemName", "第一次"); err != nil {
			t.Fatalf("first set: %v", err)
		}
		if err := service.Set(ctx, "SystemName", "第二次"); err != nil {
			t.Fatalf("second set: %v", err)
		}
		value, err := service.Get(ctx, "SystemName")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if value != "第二次" {
			t.Fatalf("value = %q", value)
		}
	})

	t.Run("enabling email verification without SMTP is 422 DEPENDENCY_MISSING [go]", func(t *testing.T) {
		service := New(testDB(t), Config{})
		err := service.Set(ctx, "EmailVerificationEnabled", "true")
		business, ok := AsError(err)
		if !ok {
			t.Fatalf("error = %v, want a module business error", err)
		}
		if business.Code != CodeDependencyMissing {
			t.Fatalf("code = %q, want %q", business.Code, CodeDependencyMissing)
		}
		if business.Message != "开启邮箱验证前需先配置 SMTP 发信服务" {
			t.Fatalf("message = %q", business.Message)
		}
		// Nothing was stored.
		value, err := service.Get(ctx, "EmailVerificationEnabled")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if value != "false" {
			t.Fatalf("value = %q, want the default false", value)
		}
	})

	t.Run("enabling email verification with SMTP configured succeeds [go]", func(t *testing.T) {
		service := New(testDB(t), Config{})
		if err := service.Set(ctx, "SMTPServer", "smtp.example.com"); err != nil {
			t.Fatalf("smtp host: %v", err)
		}
		if err := service.Set(ctx, "SMTPAccount", "root@example.com"); err != nil {
			t.Fatalf("smtp account: %v", err)
		}
		if err := service.Set(ctx, "EmailVerificationEnabled", "true"); err != nil {
			t.Fatalf("enable: %v", err)
		}
		value, err := service.Get(ctx, "EmailVerificationEnabled")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if value != "true" {
			t.Fatalf("value = %q", value)
		}
	})

	t.Run("enabling Turnstile without keys is 422 DEPENDENCY_MISSING [go]", func(t *testing.T) {
		service := New(testDB(t), Config{})
		err := service.Set(ctx, "TurnstileCheckEnabled", "true")
		business, ok := AsError(err)
		if !ok || business.Code != CodeDependencyMissing {
			t.Fatalf("error = %v", err)
		}
		if business.Message != "开启 Turnstile 前需先填写 SiteKey 与 SecretKey" {
			t.Fatalf("message = %q", business.Message)
		}
		// Only one of the two keys is not enough.
		if err := service.Set(ctx, "TurnstileSiteKey", "site-key"); err != nil {
			t.Fatalf("site key: %v", err)
		}
		if err := service.Set(ctx, "TurnstileCheckEnabled", "true"); err == nil {
			t.Fatal("expected DEPENDENCY_MISSING while SecretKey is empty")
		}
		if err := service.Set(ctx, "TurnstileSecretKey", "secret-key"); err != nil {
			t.Fatalf("secret key: %v", err)
		}
		if err := service.Set(ctx, "TurnstileCheckEnabled", "true"); err != nil {
			t.Fatalf("enable: %v", err)
		}
	})

	t.Run("a non-true value never runs the dependency gate [go]", func(t *testing.T) {
		service := New(testDB(t), Config{})
		if err := service.Set(ctx, "EmailVerificationEnabled", "false"); err != nil {
			t.Fatalf("set false: %v", err)
		}
		if err := service.Set(ctx, "EmailVerificationEnabled", "TRUE"); err != nil {
			t.Fatalf("set TRUE: %v", err)
		}
	})

	t.Run("OAuth2Providers is normalized, merged and validated before the write [go]", func(t *testing.T) {
		service := New(testDB(t), Config{})
		if err := service.Set(ctx, "OAuth2Providers",
			`[{"id":"github","client_id":"cid","client_secret":"sec"}]`); err != nil {
			t.Fatalf("set github: %v", err)
		}
		stored, err := service.Get(ctx, "OAuth2Providers")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		providers := oauth.ParseProvidersJSON(stored)
		if len(providers) != 1 {
			t.Fatalf("providers = %d", len(providers))
		}
		normalized, err := oauth.NormalizeProviders(providers)
		if err != nil {
			t.Fatalf("normalize: %v", err)
		}
		if normalized[0].ClientSecret != "sec" {
			t.Fatalf("stored secret = %q, want the plaintext kept server-side", normalized[0].ClientSecret)
		}
		if normalized[0].DisplayName != "GitHub" {
			t.Fatalf("display_name = %q, want the preset", normalized[0].DisplayName)
		}

		// A second write without a secret keeps the stored one (merge rule).
		if err := service.Set(ctx, "OAuth2Providers",
			`[{"id":"github","client_id":"cid2"}]`); err != nil {
			t.Fatalf("set second: %v", err)
		}
		stored, err = service.Get(ctx, "OAuth2Providers")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		normalized, err = oauth.NormalizeProviders(oauth.ParseProvidersJSON(stored))
		if err != nil {
			t.Fatalf("normalize: %v", err)
		}
		if normalized[0].ClientID != "cid2" {
			t.Fatalf("client_id = %q", normalized[0].ClientID)
		}
		if normalized[0].ClientSecret != "sec" {
			t.Fatalf("client_secret = %q, want the inherited value", normalized[0].ClientSecret)
		}
	})

	t.Run("an invalid OAuth2Providers document clears the list [go]", func(t *testing.T) {
		service := New(testDB(t), Config{})
		if err := service.Set(ctx, "OAuth2Providers",
			`[{"id":"github","client_id":"cid"}]`); err != nil {
			t.Fatalf("set: %v", err)
		}
		if err := service.Set(ctx, "OAuth2Providers", "not-json"); err != nil {
			t.Fatalf("set invalid: %v", err)
		}
		stored, err := service.Get(ctx, "OAuth2Providers")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if stored != "[]" {
			t.Fatalf("stored = %q, want []", stored)
		}
	})

	t.Run("a custom provider without endpoints is 422 VALIDATION_FAILED [go]", func(t *testing.T) {
		service := New(testDB(t), Config{})
		err := service.Set(ctx, "OAuth2Providers",
			`[{"id":"custom","client_id":"cid"}]`)
		business, ok := AsError(err)
		if !ok {
			t.Fatalf("error = %v", err)
		}
		if business.Code != CodeValidationFailed {
			t.Fatalf("code = %q", business.Code)
		}
		if business.Message != "参数校验失败：OAuth2 提供方配置无效：custom 需要填写发现端点或三个端点地址" {
			t.Fatalf("message = %q", business.Message)
		}
	})
}

// oidcServer serves a discovery document at the well-known path.
func oidcServer(t *testing.T, document string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != oauth.WellKnownPath {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
			return
		}
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(document))
	}))
	t.Cleanup(server.Close)
	return server
}

// TestDiscover covers POST /api/options/oauth2/discover's service entry point.
func TestDiscover(t *testing.T) {
	ctx := context.Background()

	t.Run("a discovery document is mapped to the provider fields [go]", func(t *testing.T) {
		server := oidcServer(t, `{
			"issuer": "https://idp.example.com",
			"authorization_endpoint": "https://idp.example.com/oauth2/authorize",
			"token_endpoint": "https://idp.example.com/oauth2/token",
			"userinfo_endpoint": "https://idp.example.com/oauth2/userinfo",
			"scopes_supported": ["openid", "email", "profile", "groups"]
		}`)
		service := New(testDB(t), Config{})
		result, err := service.Discover(ctx, server.URL)
		if err != nil {
			t.Fatalf("discover: %v", err)
		}
		if result.Issuer == nil || *result.Issuer != "https://idp.example.com" {
			t.Fatalf("issuer = %v", result.Issuer)
		}
		if result.AuthorizeURL != "https://idp.example.com/oauth2/authorize" {
			t.Fatalf("authorize_url = %q", result.AuthorizeURL)
		}
		if result.Scope != "openid profile email" {
			t.Fatalf("scope = %q", result.Scope)
		}
		if result.MapUsername != "sub" || result.MapEmail != "email" {
			t.Fatalf("mapping = %q/%q", result.MapUsername, result.MapEmail)
		}
		if len(result.Warnings) != 0 || result.Warnings == nil {
			t.Fatalf("warnings = %v, want []", result.Warnings)
		}
		if result.ScopesSupported == nil || len(result.ScopesSupported) != 4 {
			t.Fatalf("scopes_supported = %v", result.ScopesSupported)
		}
		// Member order measured against Node.
		encoded, err := json.Marshal(result)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		want := `{"issuer":"https://idp.example.com",` +
			`"authorize_url":"https://idp.example.com/oauth2/authorize",` +
			`"token_url":"https://idp.example.com/oauth2/token",` +
			`"userinfo_url":"https://idp.example.com/oauth2/userinfo",` +
			`"scope":"openid profile email","map_username":"sub","map_email":"email",` +
			`"scopes_supported":["openid","email","profile","groups"],"warnings":[]}`
		if string(encoded) != want {
			t.Fatalf("payload = %s\nwant      %s", encoded, want)
		}
	})

	t.Run("a document without userinfo warns and stays usable [go]", func(t *testing.T) {
		server := oidcServer(t, `{
			"authorization_endpoint": "https://idp.example.com/authorize",
			"token_endpoint": "https://idp.example.com/token",
			"scopes_supported": ["custom"]
		}`)
		service := New(testDB(t), Config{})
		result, err := service.Discover(ctx, server.URL)
		if err != nil {
			t.Fatalf("discover: %v", err)
		}
		if result.Issuer != nil {
			t.Fatalf("issuer = %v, want nil", *result.Issuer)
		}
		if result.UserinfoURL != "" {
			t.Fatalf("userinfo_url = %q", result.UserinfoURL)
		}
		if result.Scope != "custom" {
			t.Fatalf("scope = %q", result.Scope)
		}
		if len(result.Warnings) != 1 || result.Warnings[0] != "发现文档未提供 userinfo_endpoint，请手动填写用户信息端点" {
			t.Fatalf("warnings = %v", result.Warnings)
		}
	})

	t.Run("an unreachable discovery endpoint is OAUTH_DISCOVERY_FAILED [go]", func(t *testing.T) {
		server := oidcServer(t, "{}")
		url := server.URL
		server.Close()
		service := New(testDB(t), Config{})
		_, err := service.Discover(ctx, url)
		business, ok := AsError(err)
		if !ok {
			t.Fatalf("error = %v", err)
		}
		if business.Code != "OAUTH_DISCOVERY_FAILED" {
			t.Fatalf("code = %q", business.Code)
		}
		if !strings.HasPrefix(business.Message, "无法访问发现端点：") {
			t.Fatalf("message = %q", business.Message)
		}
	})

	t.Run("a non-http scheme is 422 VALIDATION_FAILED [go]", func(t *testing.T) {
		service := New(testDB(t), Config{})
		_, err := service.Discover(ctx, "ftp://example.com/x")
		business, ok := AsError(err)
		if !ok || business.Code != CodeValidationFailed {
			t.Fatalf("error = %v", err)
		}
		if business.Message != "发现端点仅支持 http/https" {
			t.Fatalf("message = %q", business.Message)
		}
	})
}

// TestHydrateDiscovery covers the set() branch that fills endpoints from the
// discovery document.
func TestHydrateDiscovery(t *testing.T) {
	ctx := context.Background()

	t.Run("a discovery-only custom provider is hydrated before the write [go]", func(t *testing.T) {
		server := oidcServer(t, `{
			"issuer": "https://idp.example.com",
			"authorization_endpoint": "https://idp.example.com/authorize",
			"token_endpoint": "https://idp.example.com/token",
			"userinfo_endpoint": "https://idp.example.com/userinfo",
			"scopes_supported": ["openid", "profile"]
		}`)
		service := New(testDB(t), Config{})
		raw := `[{"id":"custom","display_name":"自建 IdP","client_id":"cid","discovery_url":"` + server.URL + `"}]`
		if err := service.Set(ctx, "OAuth2Providers", raw); err != nil {
			t.Fatalf("set: %v", err)
		}
		stored, err := service.Get(ctx, "OAuth2Providers")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		providers, err := oauth.NormalizeProviders(oauth.ParseProvidersJSON(stored))
		if err != nil {
			t.Fatalf("normalize: %v", err)
		}
		if len(providers) != 1 {
			t.Fatalf("providers = %d", len(providers))
		}
		provider := providers[0]
		if provider.AuthorizeURL != "https://idp.example.com/authorize" ||
			provider.TokenURL != "https://idp.example.com/token" ||
			provider.UserinfoURL != "https://idp.example.com/userinfo" {
			t.Fatalf("provider = %+v, want the three endpoints filled", provider)
		}
		// normalizeProviders already filled the custom-provider default, so the
		// hydration step leaves it alone (Node's `p.scope || doc.scope`):
		// measured "openid profile email", not the document's two scopes.
		if provider.Scope != "openid profile email" {
			t.Fatalf("scope = %q", provider.Scope)
		}
	})

	t.Run("a failing discovery is a 422 and stores nothing [go]", func(t *testing.T) {
		server := oidcServer(t, "{}")
		url := server.URL
		server.Close()
		service := New(testDB(t), Config{})
		err := service.Set(ctx, "OAuth2Providers",
			`[{"id":"custom","display_name":"自建 IdP","client_id":"cid","discovery_url":"`+url+`"}]`)
		business, ok := AsError(err)
		if !ok {
			t.Fatalf("error = %v", err)
		}
		if business.Code != CodeValidationFailed {
			t.Fatalf("code = %q", business.Code)
		}
		if !strings.HasPrefix(business.Message, "无法从「自建 IdP」的发现端点获取配置：") {
			t.Fatalf("message = %q", business.Message)
		}
		stored, err := service.Get(ctx, "OAuth2Providers")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if stored != "[]" {
			t.Fatalf("stored = %q, want the default []", stored)
		}
	})
}

// TestPublicBase covers the three precedence levels of
// GET /api/options/oauth2/callback.
func TestPublicBase(t *testing.T) {
	ctx := context.Background()

	t.Run("ServerAddress wins and loses its trailing slash [go]", func(t *testing.T) {
		handle := testDB(t)
		seedOption(t, handle, "ServerAddress", "https://push.example.com/")
		service := New(handle, Config{PublicBaseURL: "https://env.example.com"})
		base, err := service.PublicBase(ctx)
		if err != nil {
			t.Fatalf("public base: %v", err)
		}
		if base.BaseURL != "https://push.example.com" || base.Source != "server_address" {
			t.Fatalf("base = %+v", base)
		}
	})

	t.Run("PUBLIC_BASE_URL is the second level [go]", func(t *testing.T) {
		handle := testDB(t)
		seedOption(t, handle, "ServerAddress", "not a url")
		service := New(handle, Config{PublicBaseURL: "https://env.example.com/"})
		base, err := service.PublicBase(ctx)
		if err != nil {
			t.Fatalf("public base: %v", err)
		}
		if base.BaseURL != "https://env.example.com" || base.Source != "public_base_url" {
			t.Fatalf("base = %+v", base)
		}
	})

	t.Run("without either the fallback is the local listen address [go]", func(t *testing.T) {
		t.Setenv("PORT", "4321")
		service := New(testDB(t), Config{})
		base, err := service.PublicBase(ctx)
		if err != nil {
			t.Fatalf("public base: %v", err)
		}
		if base.BaseURL != "http://127.0.0.1:4321" || base.Source != "fallback" {
			t.Fatalf("base = %+v", base)
		}
	})

	t.Run("the payload order is base_url then source [go]", func(t *testing.T) {
		encoded, err := json.Marshal(Base{BaseURL: "https://push.example.com", Source: "server_address"})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if string(encoded) != `{"base_url":"https://push.example.com","source":"server_address"}` {
			t.Fatalf("payload = %s", encoded)
		}
	})
}

// TestValidationMessages pins the Zod copy the pipe emits.
func TestValidationMessages(t *testing.T) {
	t.Run("PATCH body messages mirror the Zod schema [go]", func(t *testing.T) {
		issues := ValidateUpdateBody("", "")
		if len(issues) != 2 || issues[0].Field != "key" || issues[1].Field != "value" {
			t.Fatalf("issues = %+v", issues)
		}
		err := ValidationError(issues...)
		if err.Code != CodeValidationFailed {
			t.Fatalf("code = %q", err.Code)
		}
		want := "参数校验失败：key Required；value Required"
		if err.Message != want {
			t.Fatalf("message = %q, want %q", err.Message, want)
		}
		if _, ok := err.Details.([]Issue); !ok {
			t.Fatalf("details = %T, want []Issue", err.Details)
		}

		issues = ValidateUpdateBody(strings.Repeat("k", 65), "v")
		if len(issues) != 1 || issues[0].Message != "String must contain at most 64 character(s)" {
			t.Fatalf("issues = %+v", issues)
		}
		if len(ValidateUpdateBody(strings.Repeat("k", 64), "")) != 0 {
			t.Fatal("64-character key rejected")
		}
		if len(ValidateUpdateBody("Notice", "")) != 0 {
			t.Fatal("clearing a value to \"\" must be allowed")
		}
	})

	t.Run("the discover url messages mirror the Zod schema [go]", func(t *testing.T) {
		issues := ValidateDiscoverURL("")
		if len(issues) != 1 || issues[0].Message != "Required" {
			t.Fatalf("issues = %+v", issues)
		}
		issues = ValidateDiscoverURL(strings.Repeat("u", 2049))
		if len(issues) != 1 || issues[0].Message != "String must contain at most 2048 character(s)" {
			t.Fatalf("issues = %+v", issues)
		}
		if len(ValidateDiscoverURL(strings.Repeat("u", 2048))) != 0 {
			t.Fatal("2048-character url rejected")
		}
	})

	t.Run("string length counts UTF-16 code units [go]", func(t *testing.T) {
		cases := map[string]int{
			"abc":  3,
			"蜂鸟推送": 4,
			"🐦":    2, // an astral character is a surrogate pair in JS
			"a🐦b":  4,
			"":     0,
		}
		for input, want := range cases {
			if got := jsStringLength(input); got != want {
				t.Fatalf("jsStringLength(%q) = %d, want %d", input, got, want)
			}
		}
	})
}

// TestRequireRoot pins the @Roles('root') gate.
func TestRequireRoot(t *testing.T) {
	t.Run("root passes, every other role is FORBIDDEN [go]", func(t *testing.T) {
		if err := RequireRoot("root"); err != nil {
			t.Fatalf("root rejected: %v", err)
		}
		for _, role := range []string{"admin", "user", "", "ROOT"} {
			err := RequireRoot(role)
			business, ok := AsError(err)
			if !ok {
				t.Fatalf("role %q: error = %v", role, err)
			}
			if business.Code != CodeForbidden || business.Message != "无权执行该操作" {
				t.Fatalf("role %q: error = %+v", role, business)
			}
		}
	})
}

// TestDefaultsParity guards the assumption the whole list rendering rests on:
// the defaults the Go module reads are the Node DEFAULTS_OPTIONS set.
func TestDefaultsParity(t *testing.T) {
	t.Run("public.Defaults carries the 21 Node default keys [go]", func(t *testing.T) {
		if len(public.Defaults) != 21 {
			t.Fatalf("defaults = %d", len(public.Defaults))
		}
		for _, key := range []string{
			"SystemName", "SiteEnglishName", "SiteIcon", "ServerAddress",
			"RegisterEnabled", "PasswordLoginEnabled", "EmailVerificationEnabled",
			"MessagePersistenceEnabled", "MessageRenderEnabled", "SMTPServer",
			"SMTPAccount", "SMTPPort", "SMTPToken", "OAuth2Providers",
			"TurnstileCheckEnabled", "TurnstileSiteKey", "TurnstileSecretKey",
			"Notice", "About", "Footer", "HomePageLink",
		} {
			if _, ok := public.Defaults[key]; !ok {
				t.Fatalf("missing default %q", key)
			}
		}
	})
}
