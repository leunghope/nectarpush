package oauth

// Translations of apps/api/test/providers.spec.ts — provider metadata, secret
// handling, the stored JSON parser, validation and the token-endpoint helpers.
// Case names keep the original wording with the `[go]` suffix.

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
)

// providerFixture is a valid custom provider input for the validator.
func providerFixture(overrides map[string]any) map[string]any {
	base := map[string]any{
		"id":            "authentik",
		"display_name":  "Leunghope SSO",
		"authorize_url": "https://sso.example.com/authorize",
		"token_url":     "https://sso.example.com/token",
		"userinfo_url":  "https://sso.example.com/userinfo",
		"client_id":     "cid",
		"map_username":  "sub",
	}
	for key, value := range overrides {
		if value == nil {
			delete(base, key)
			continue
		}
		base[key] = value
	}
	return base
}

// inputsFrom decodes provider objects into ProviderInput the way the settings
// JSON arrives.
func inputsFrom(t *testing.T, objects ...map[string]any) []ProviderInput {
	t.Helper()
	raw, err := json.Marshal(objects)
	if err != nil {
		t.Fatalf("encode fixtures: %v", err)
	}
	return ParseProvidersJSON(string(raw))
}

// TestMergeProviders mirrors the mergeProviders describe block.
func TestMergeProviders(t *testing.T) {
	existing := []Provider{{
		ID:           "authentik",
		DisplayName:  "Leunghope SSO",
		Enabled:      true,
		AuthorizeURL: "https://sso.example.com/authorize",
		TokenURL:     "https://sso.example.com/token",
		UserinfoURL:  "https://sso.example.com/userinfo",
		ClientID:     "cid",
		ClientSecret: "S3CR3T-old",
		Scope:        defaultScope,
		MapUsername:  "sub",
	}}

	t.Run("keeps the stored secret when the incoming one is blank [go]", func(t *testing.T) {
		incoming := append([]Provider{}, existing...)
		incoming[0].ClientSecret = ""
		merged := MergeProviders(existing, incoming)
		if merged[0].ClientSecret != "S3CR3T-old" {
			t.Fatalf("client_secret = %q", merged[0].ClientSecret)
		}
	})

	t.Run("keeps the stored secret when the incoming one is whitespace [go]", func(t *testing.T) {
		incoming := append([]Provider{}, existing...)
		incoming[0].ClientSecret = "   "
		merged := MergeProviders(existing, incoming)
		if merged[0].ClientSecret != "S3CR3T-old" {
			t.Fatalf("client_secret = %q", merged[0].ClientSecret)
		}
	})

	t.Run("overrides the stored secret with a new value [go]", func(t *testing.T) {
		incoming := append([]Provider{}, existing...)
		incoming[0].ClientSecret = "S3CR3T-new"
		merged := MergeProviders(existing, incoming)
		if merged[0].ClientSecret != "S3CR3T-new" {
			t.Fatalf("client_secret = %q", merged[0].ClientSecret)
		}
	})

	t.Run("keeps a brand-new provider's own secret [go]", func(t *testing.T) {
		incoming := []Provider{{ID: "github", ClientID: "cid", ClientSecret: "gh-secret"}}
		merged := MergeProviders(existing, incoming)
		if len(merged) != 1 || merged[0].ClientSecret != "gh-secret" {
			t.Fatalf("merged = %+v", merged)
		}
	})

	t.Run("drops a provider that is absent from the incoming list [go]", func(t *testing.T) {
		merged := MergeProviders(existing, []Provider{{ID: "github", ClientID: "gh"}})
		if len(merged) != 1 || merged[0].ID != "github" {
			t.Fatalf("merged = %+v", merged)
		}
		if merged[0].ClientSecret != "" {
			t.Fatalf("client_secret leaked across providers: %q", merged[0].ClientSecret)
		}
	})

	t.Run("keeps the stored discovery_url when the key is absent [go]", func(t *testing.T) {
		stored := []Provider{{ID: "authentik", DiscoveryURL: stringPointer("https://sso.example.com/app")}}
		merged := MergeProviders(stored, []Provider{{ID: "authentik"}})
		if merged[0].DiscoveryURL == nil || *merged[0].DiscoveryURL != "https://sso.example.com/app" {
			t.Fatalf("discovery_url = %v", merged[0].DiscoveryURL)
		}
	})

	t.Run("clears the stored discovery_url on an explicit empty value [go]", func(t *testing.T) {
		stored := []Provider{{ID: "authentik", DiscoveryURL: stringPointer("https://sso.example.com/app")}}
		merged := MergeProviders(stored, []Provider{{ID: "authentik", DiscoveryURL: stringPointer("")}})
		if merged[0].DiscoveryURL != nil {
			t.Fatalf("discovery_url = %v, want nil", *merged[0].DiscoveryURL)
		}
	})

	t.Run("replaces the stored discovery_url with a new value [go]", func(t *testing.T) {
		stored := []Provider{{ID: "authentik", DiscoveryURL: stringPointer("https://old.example.com")}}
		merged := MergeProviders(stored, []Provider{{ID: "authentik", DiscoveryURL: stringPointer("https://new.example.com")}})
		if merged[0].DiscoveryURL == nil || *merged[0].DiscoveryURL != "https://new.example.com" {
			t.Fatalf("discovery_url = %v", merged[0].DiscoveryURL)
		}
	})
}

// TestRedactProviders mirrors the redactProviders describe block.
func TestRedactProviders(t *testing.T) {
	t.Run("removes client_secret and reports has_secret [go]", func(t *testing.T) {
		redacted := RedactProviders([]Provider{{ID: "authentik", ClientID: "cid", ClientSecret: "S3CR3T-value"}})
		encoded, err := json.Marshal(redacted)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if strings.Contains(string(encoded), "S3CR3T") {
			t.Fatalf("redacted payload still contains the secret: %s", encoded)
		}
		if !redacted[0].HasSecret {
			t.Fatal("has_secret = false, want true")
		}
	})

	t.Run("reports has_secret false for blank secrets [go]", func(t *testing.T) {
		for _, secret := range []string{"", "   "} {
			redacted := RedactProviders([]Provider{{ID: "authentik", ClientSecret: secret}})
			if redacted[0].HasSecret {
				t.Fatalf("has_secret = true for %q", secret)
			}
		}
	})
}

// TestParseProvidersJSON mirrors the parseProvidersJson describe block.
func TestParseProvidersJSON(t *testing.T) {
	t.Run("returns nothing for invalid JSON [go]", func(t *testing.T) {
		if got := ParseProvidersJSON("{not json"); len(got) != 0 {
			t.Fatalf("got %d providers", len(got))
		}
	})

	t.Run("returns nothing for non-array documents [go]", func(t *testing.T) {
		for _, raw := range []string{`{"a":1}`, "null", "42", ""} {
			if got := ParseProvidersJSON(raw); len(got) != 0 {
				t.Fatalf("ParseProvidersJSON(%q) = %d providers", raw, len(got))
			}
		}
	})

	t.Run("drops entries without a string id [go]", func(t *testing.T) {
		got := ParseProvidersJSON(`[{"id":"a"},{"id":2},{"display_name":"x"},null]`)
		if len(got) != 1 || got[0].ID != "a" {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("keeps a legacy plaintext secret [go]", func(t *testing.T) {
		got := ParseProvidersJSON(`[{"id":"a","client_secret":"plain"}]`)
		if len(got) != 1 || rawString(got[0].ClientSecret) != "plain" {
			t.Fatalf("got %+v", got)
		}
	})
}

// TestValidateProviders mirrors the validateProviders describe block.
func TestValidateProviders(t *testing.T) {
	t.Run("accepts a valid provider [go]", func(t *testing.T) {
		if err := ValidateProviders(inputsFrom(t, providerFixture(nil))); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("accepts a github provider without endpoints [go]", func(t *testing.T) {
		if err := ValidateProviders(inputsFrom(t, map[string]any{"id": "github", "client_id": "cid", "map_username": "login"})); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("requires id [go]", func(t *testing.T) {
		err := ValidateProviders(inputsFrom(t, providerFixture(map[string]any{"id": " "})))
		assertValidationError(t, err, "缺少 id")
	})

	t.Run("rejects duplicate ids [go]", func(t *testing.T) {
		err := ValidateProviders(inputsFrom(t, providerFixture(nil), providerFixture(nil)))
		assertValidationError(t, err, "id 重复")
	})

	t.Run("rejects a non-http authorize_url [go]", func(t *testing.T) {
		err := ValidateProviders(inputsFrom(t, providerFixture(map[string]any{"authorize_url": "javascript:x"})))
		assertValidationError(t, err, "authorize_url 不是合法 URL")
	})

	t.Run("rejects an invalid token_url [go]", func(t *testing.T) {
		err := ValidateProviders(inputsFrom(t, providerFixture(map[string]any{"token_url": "not a url"})))
		assertValidationError(t, err, "token_url 不是合法 URL")
	})

	t.Run("requires client_id [go]", func(t *testing.T) {
		err := ValidateProviders(inputsFrom(t, providerFixture(map[string]any{"client_id": "  "})))
		assertValidationError(t, err, "client_id 不能为空")
	})

	t.Run("requires map_username [go]", func(t *testing.T) {
		err := ValidateProviders(inputsFrom(t, providerFixture(map[string]any{"map_username": ""})))
		assertValidationError(t, err, "map_username 不能为空")
	})

	t.Run("rejects a provider with neither endpoints nor discovery [go]", func(t *testing.T) {
		err := ValidateProviders(inputsFrom(t, providerFixture(map[string]any{
			"authorize_url": nil,
			"token_url":     nil,
			"userinfo_url":  nil,
		})))
		assertValidationError(t, err, "需要填写发现端点或三个端点地址")
	})

	t.Run("accepts discovery only [go]", func(t *testing.T) {
		err := ValidateProviders(inputsFrom(t, providerFixture(map[string]any{
			"authorize_url": nil,
			"token_url":     nil,
			"userinfo_url":  nil,
			"discovery_url": "https://sso.example.com/app",
		})))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("rejects a non-http discovery_url [go]", func(t *testing.T) {
		err := ValidateProviders(inputsFrom(t, providerFixture(map[string]any{"discovery_url": "ftp://sso.example.com"})))
		assertValidationError(t, err, "discovery_url 不是合法 URL")
	})

	t.Run("rejects more than twenty providers [go]", func(t *testing.T) {
		list := make([]ProviderInput, 0, MaxProviders+1)
		for index := 0; index <= MaxProviders; index++ {
			list = append(list, ProviderInput{ID: "p" + string(rune('a'+index))})
		}
		err := ValidateProviders(list)
		assertValidationError(t, err, "OAuth2 提供方最多 20 个")
	})
}

// TestNormalizeProviders mirrors the normalizeProviders behaviour the runtime
// depends on (preset fill-in, defaults, trimming).
func TestNormalizeProviders(t *testing.T) {
	t.Run("fills github endpoints from the preset [go]", func(t *testing.T) {
		providers, err := NormalizeProviders(inputsFrom(t, map[string]any{"id": "github", "client_id": "gh"}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		preset := GitHubPreset()
		provider := providers[0]
		if provider.AuthorizeURL != preset.AuthorizeURL || provider.TokenURL != preset.TokenURL || provider.UserinfoURL != preset.UserinfoURL {
			t.Fatalf("endpoints = %+v", provider)
		}
		if provider.DisplayName != "GitHub" || provider.Scope != defaultGitHubScope || provider.MapUsername != "login" || provider.MapEmail != "email" {
			t.Fatalf("defaults = %+v", provider)
		}
	})

	t.Run("defaults a custom provider to OIDC values [go]", func(t *testing.T) {
		providers, err := NormalizeProviders(inputsFrom(t, map[string]any{"id": " authentik ", "client_id": "cid"}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		provider := providers[0]
		if provider.ID != "authentik" {
			t.Fatalf("id = %q", provider.ID)
		}
		if provider.DisplayName != "authentik" {
			t.Fatalf("display_name = %q", provider.DisplayName)
		}
		if provider.Scope != defaultScope || provider.MapUsername != defaultOAuthUsernamePath || provider.MapEmail != "" {
			t.Fatalf("defaults = %+v", provider)
		}
		if !provider.Enabled {
			t.Fatal("enabled = false, want true")
		}
		if provider.DiscoveryURL == nil || *provider.DiscoveryURL != "" {
			t.Fatalf("discovery_url = %v, want empty", provider.DiscoveryURL)
		}
	})

	t.Run("honours explicit false for enabled [go]", func(t *testing.T) {
		providers, err := NormalizeProviders(inputsFrom(t, map[string]any{"id": "authentik", "client_id": "cid", "enabled": false}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if providers[0].Enabled {
			t.Fatal("enabled = true, want false")
		}
	})

	t.Run("rejects two github providers [go]", func(t *testing.T) {
		_, err := NormalizeProviders(inputsFrom(t, map[string]any{"id": "github"}, map[string]any{"id": "github"}))
		if err == nil || err.Error() != "参数校验失败：GitHub 提供方只能添加一次" {
			t.Fatalf("error = %v", err)
		}
	})
}

// TestBuildTokenRequestBody mirrors the buildTokenRequestBody describe block.
func TestBuildTokenRequestBody(t *testing.T) {
	provider := Provider{ID: "github", ClientID: "cid", ClientSecret: "sec"}
	redirectURI := "http://app.test/api/auth/oauth/github/callback"

	t.Run("uses the form content type [go]", func(t *testing.T) {
		if TokenRequestContentType != "application/x-www-form-urlencoded" {
			t.Fatalf("content type = %q", TokenRequestContentType)
		}
	})

	t.Run("encodes client_id, client_secret, code and grant_type [go]", func(t *testing.T) {
		body := BuildTokenRequestBody(provider, "CODE", "")
		values := parseFormForTest(t, body)
		if values.Get("client_id") != "cid" || values.Get("client_secret") != "sec" {
			t.Fatalf("credentials = %q", body)
		}
		if values.Get("code") != "CODE" || values.Get("grant_type") != "authorization_code" {
			t.Fatalf("grant = %q", body)
		}
	})

	t.Run("includes redirect_uri when supplied [go]", func(t *testing.T) {
		body := BuildTokenRequestBody(provider, "CODE", redirectURI)
		if parseFormForTest(t, body).Get("redirect_uri") != redirectURI {
			t.Fatalf("body = %q", body)
		}
	})

	t.Run("omits redirect_uri when not supplied [go]", func(t *testing.T) {
		body := BuildTokenRequestBody(provider, "CODE", "")
		if strings.Contains(body, "redirect_uri") {
			t.Fatalf("body = %q", body)
		}
	})

	t.Run("keeps the Node parameter order [go]", func(t *testing.T) {
		body := BuildTokenRequestBody(provider, "CODE", redirectURI)
		want := "client_id=cid&client_secret=sec&code=CODE&grant_type=authorization_code&redirect_uri=" + encodeFormComponent(redirectURI)
		if body != want {
			t.Fatalf("body = %q, want %q", body, want)
		}
	})
}

// TestParseTokenResponse mirrors the parseTokenResponse describe block.
func TestParseTokenResponse(t *testing.T) {
	t.Run("parses a JSON token response [go]", func(t *testing.T) {
		token := ParseTokenResponse(`{"access_token":"tok1","token_type":"bearer"}`)
		if token["access_token"] != "tok1" {
			t.Fatalf("token = %+v", token)
		}
	})

	t.Run("parses a form-urlencoded token response [go]", func(t *testing.T) {
		token := ParseTokenResponse("access_token=tok2&token_type=bearer&scope=read")
		if token["access_token"] != "tok2" {
			t.Fatalf("token = %+v", token)
		}
	})

	t.Run("returns an empty map for an empty body [go]", func(t *testing.T) {
		if token := ParseTokenResponse(""); len(token) != 0 {
			t.Fatalf("token = %+v", token)
		}
	})

	t.Run("returns no access_token for an HTML body [go]", func(t *testing.T) {
		token := ParseTokenResponse("<html>oops</html>")
		if _, ok := token["access_token"]; ok {
			t.Fatalf("token = %+v", token)
		}
	})
}

func stringPointer(value string) *string { return &value }

// parseFormForTest decodes an application/x-www-form-urlencoded body.
func parseFormForTest(t *testing.T, body string) url.Values {
	t.Helper()
	values, err := url.ParseQuery(body)
	if err != nil {
		t.Fatalf("parse form %q: %v", body, err)
	}
	return values
}

// assertValidationError fails unless err is VALIDATION_FAILED with a message
// containing want.
func assertValidationError(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected a validation error containing %q", want)
	}
	code, ok := CodeOf(err)
	if !ok || code != CodeValidationFailed {
		t.Fatalf("error code = %q (ok=%v), want %s", code, ok, CodeValidationFailed)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("message = %q, want it to contain %q", err.Error(), want)
	}
	if !strings.HasPrefix(err.Error(), validateFailurePrefix) {
		t.Fatalf("message = %q, want the shared prefix", err.Error())
	}
}
