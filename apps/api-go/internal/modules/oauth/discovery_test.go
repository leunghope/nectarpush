package oauth

// Translations of apps/api/test/oauth-discovery.spec.ts — the URL normaliser
// and the discovery document reader. Case names keep the original wording with
// the `[go]` suffix required by docs/go-migration-exec/stage-3.md §0.12.

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// TestNormalizeDiscoveryURL mirrors the normalizeDiscoveryUrl describe block.
func TestNormalizeDiscoveryURL(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "adds https scheme and the well-known suffix [go]",
			input: "sso.example.com/application/o/nectarpush",
			want:  "https://sso.example.com/application/o/nectarpush/.well-known/openid-configuration",
		},
		{
			name:  "keeps an already-complete discovery url (only trims) [go]",
			input: "  https://sso.example.com/.well-known/openid-configuration ",
			want:  "https://sso.example.com/.well-known/openid-configuration",
		},
		{
			name:  "maps a bare origin to the well-known path [go]",
			input: "https://sso.example.com/",
			want:  "https://sso.example.com/.well-known/openid-configuration",
		},
		{
			name:  "drops a trailing slash before appending [go]",
			input: "https://sso.example.com/application/o/nectarpush/",
			want:  "https://sso.example.com/application/o/nectarpush/.well-known/openid-configuration",
		},
		{
			name:  "drops query and fragment when appending [go]",
			input: "https://sso.example.com/application/o/nectarpush?a=1#frag",
			want:  "https://sso.example.com/application/o/nectarpush/.well-known/openid-configuration",
		},
		{
			name:  "keeps an http scheme [go]",
			input: "http://sso.example.com/app",
			want:  "http://sso.example.com/app/.well-known/openid-configuration",
		},
		{
			name:  "recognises the well-known suffix inside a longer path [go]",
			input: "https://sso.example.com/x/.well-known/openid-configuration/y",
			want:  "https://sso.example.com/x/.well-known/openid-configuration/y",
		},
		// The following cases pin down WHATWG URL behaviour that Node's
		// normalizeDiscoveryUrl inherits and net/url does not do by itself;
		// they were added after a differential run against the compiled
		// Node module (see docs/qa-evidence/go-migration/t3.5-run.txt).
		{
			name:  "collapses a repeated slash before the authority [go]",
			input: "//sso.example.com/app",
			want:  "https://sso.example.com/app/.well-known/openid-configuration",
		},
		{
			name:  "collapses a repeated slash after the scheme [go]",
			input: "HTTPS:////sso.example.com/app",
			want:  "https://sso.example.com/app/.well-known/openid-configuration",
		},
		{
			name:  "lowercases the scheme and the host but not the path [go]",
			input: "HTTP://SSO.Example.COM/App/",
			want:  "http://sso.example.com/App/.well-known/openid-configuration",
		},
		{
			name:  "keeps the userinfo as written while lowercasing the host [go]",
			input: "https://user@SSO.example.com/app",
			want:  "https://user@sso.example.com/app/.well-known/openid-configuration",
		},
		{
			name:  "drops the default https port [go]",
			input: "sso.example.com:443/app",
			want:  "https://sso.example.com/app/.well-known/openid-configuration",
		},
		{
			name:  "drops the default http port [go]",
			input: "http://sso.example.com:80/app",
			want:  "http://sso.example.com/app/.well-known/openid-configuration",
		},
		{
			name:  "keeps a non-default port [go]",
			input: "https://sso.example.com:8443/app",
			want:  "https://sso.example.com:8443/app/.well-known/openid-configuration",
		},
		{
			name:  "keeps an escaped path separator [go]",
			input: "https://sso.example.com/app%2Fslash",
			want:  "https://sso.example.com/app%2Fslash/.well-known/openid-configuration",
		},
		{
			name:  "keeps an ipv6 literal with its brackets [go]",
			input: "https://[::1]:8443/app",
			want:  "https://[::1]:8443/app/.well-known/openid-configuration",
		},
		{
			name:  "percent-encodes a non-ascii path [go]",
			input: "https://sso.example.com/应用/app",
			want:  "https://sso.example.com/%E5%BA%94%E7%94%A8/app/.well-known/openid-configuration",
		},
		{
			name:  "encodes a space in the path [go]",
			input: "https://sso.example.com/app space",
			want:  "https://sso.example.com/app%20space/.well-known/openid-configuration",
		},
		{
			name:  "keeps an empty segment inside the path [go]",
			input: "https://sso.example.com//app",
			want:  "https://sso.example.com//app/.well-known/openid-configuration",
		},
		{
			name:  "keeps query and fragment when the input already has the suffix [go]",
			input: "https://sso.example.com/app/.well-known/openid-configuration?z=1#frag",
			want:  "https://sso.example.com/app/.well-known/openid-configuration?z=1#frag",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := NormalizeDiscoveryURL(testCase.input)
			if err != nil {
				t.Fatalf("NormalizeDiscoveryURL(%q) error: %v", testCase.input, err)
			}
			if got != testCase.want {
				t.Fatalf("NormalizeDiscoveryURL(%q) = %q, want %q", testCase.input, got, testCase.want)
			}
		})
	}
}

// TestNormalizeDiscoveryURLRejects mirrors the validation branch of the spec.
func TestNormalizeDiscoveryURLRejects(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		message string
	}{
		{name: "rejects a blank value [go]", input: "  ", message: "请输入发现端点地址"},
		{name: "rejects a non-http scheme [go]", input: "ftp://sso.example.com", message: "发现端点仅支持 http/https"},
		{name: "rejects a value without a host [go]", input: "https://", message: "发现端点地址格式不正确"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := NormalizeDiscoveryURL(testCase.input)
			if err == nil {
				t.Fatalf("NormalizeDiscoveryURL(%q) = nil error", testCase.input)
			}
			code, ok := CodeOf(err)
			if !ok || code != CodeValidationFailed {
				t.Fatalf("error code = %q (ok=%v), want %s", code, ok, CodeValidationFailed)
			}
			if err.Error() != testCase.message {
				t.Fatalf("message = %q, want %q", err.Error(), testCase.message)
			}
		})
	}
}

// TestDiscoverOIDC mirrors the discoverOidc describe block against the fake
// provider (the spec injected fetchImpl; here the httptest client is injected).
func TestDiscoverOIDC(t *testing.T) {
	t.Run("maps the discovery document onto the form defaults [go]", func(t *testing.T) {
		fake := newFakeOIDC(t)
		result, err := DiscoverOIDC(context.Background(), fake.discoveryURL(), fake.server.Client())
		if err != nil {
			t.Fatalf("DiscoverOIDC error: %v", err)
		}
		if result.AuthorizeURL != fake.server.URL+"/pd/authorize" {
			t.Fatalf("authorize_url = %q", result.AuthorizeURL)
		}
		if result.TokenURL != fake.server.URL+"/pd/token" {
			t.Fatalf("token_url = %q", result.TokenURL)
		}
		if result.UserinfoURL != fake.server.URL+"/pd/userinfo" {
			t.Fatalf("userinfo_url = %q", result.UserinfoURL)
		}
		if result.Scope != "openid profile email" {
			t.Fatalf("scope = %q", result.Scope)
		}
		if result.MapUsername != "sub" || result.MapEmail != "email" {
			t.Fatalf("mapping = %q/%q", result.MapUsername, result.MapEmail)
		}
		if len(result.Warnings) != 0 {
			t.Fatalf("warnings = %v, want none", result.Warnings)
		}
		if result.Issuer == nil || *result.Issuer != "https://sso.example.com/application/o/nectarpush/" {
			t.Fatalf("issuer = %v", result.Issuer)
		}
		if !containsString(result.ScopesSupported, "offline_access") {
			t.Fatalf("scopes_supported = %v", result.ScopesSupported)
		}
	})

	t.Run("warns when userinfo_endpoint is missing [go]", func(t *testing.T) {
		fake := newFakeOIDC(t)
		fake.setDiscovery(http.StatusOK, `{
			"issuer": "https://sso.example.com/",
			"authorization_endpoint": "https://sso.example.com/authorize",
			"token_endpoint": "https://sso.example.com/token"
		}`)
		result, err := DiscoverOIDC(context.Background(), fake.discoveryURL(), fake.server.Client())
		if err != nil {
			t.Fatalf("DiscoverOIDC error: %v", err)
		}
		if result.UserinfoURL != "" {
			t.Fatalf("userinfo_url = %q, want empty", result.UserinfoURL)
		}
		if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "userinfo_endpoint") {
			t.Fatalf("warnings = %v", result.Warnings)
		}
	})

	t.Run("falls back to the first three advertised scopes [go]", func(t *testing.T) {
		fake := newFakeOIDC(t)
		fake.setDiscovery(http.StatusOK, `{
			"authorization_endpoint": "https://sso.example.com/authorize",
			"token_endpoint": "https://sso.example.com/token",
			"userinfo_endpoint": "https://sso.example.com/userinfo",
			"scopes_supported": ["custom-a", "custom-b", "custom-c", "custom-d"]
		}`)
		result, err := DiscoverOIDC(context.Background(), fake.discoveryURL(), fake.server.Client())
		if err != nil {
			t.Fatalf("DiscoverOIDC error: %v", err)
		}
		if result.Scope != "custom-a custom-b custom-c" {
			t.Fatalf("scope = %q", result.Scope)
		}
		if result.Issuer != nil {
			t.Fatalf("issuer = %v, want nil", result.Issuer)
		}
	})

	t.Run("reports a non-2xx response as OAUTH_DISCOVERY_FAILED [go]", func(t *testing.T) {
		fake := newFakeOIDC(t)
		fake.setDiscovery(http.StatusNotFound, "not found")
		_, err := DiscoverOIDC(context.Background(), fake.discoveryURL(), fake.server.Client())
		assertErrorCode(t, err, CodeOAuthDiscoveryFailed, "发现端点返回 HTTP 404")
	})

	t.Run("reports a non-JSON body as OAUTH_DISCOVERY_FAILED [go]", func(t *testing.T) {
		fake := newFakeOIDC(t)
		fake.setDiscovery(http.StatusOK, "<html>login</html>")
		_, err := DiscoverOIDC(context.Background(), fake.discoveryURL(), fake.server.Client())
		assertErrorCode(t, err, CodeOAuthDiscoveryFailed, "发现端点返回的不是合法的 JSON 对象")
	})

	t.Run("rejects a JSON array [go]", func(t *testing.T) {
		fake := newFakeOIDC(t)
		fake.setDiscovery(http.StatusOK, "[]")
		_, err := DiscoverOIDC(context.Background(), fake.discoveryURL(), fake.server.Client())
		assertErrorCode(t, err, CodeOAuthDiscoveryFailed, "发现端点返回的不是合法的 JSON 对象")
	})

	t.Run("requires authorization_endpoint [go]", func(t *testing.T) {
		fake := newFakeOIDC(t)
		fake.setDiscovery(http.StatusOK, `{"token_endpoint":"https://sso.example.com/token"}`)
		_, err := DiscoverOIDC(context.Background(), fake.discoveryURL(), fake.server.Client())
		assertErrorCode(t, err, CodeOAuthDiscoveryFailed, "发现文档缺少 authorization_endpoint")
	})

	t.Run("requires token_endpoint [go]", func(t *testing.T) {
		fake := newFakeOIDC(t)
		fake.setDiscovery(http.StatusOK, `{"authorization_endpoint":"https://sso.example.com/authorize"}`)
		_, err := DiscoverOIDC(context.Background(), fake.discoveryURL(), fake.server.Client())
		assertErrorCode(t, err, CodeOAuthDiscoveryFailed, "发现文档缺少 token_endpoint")
	})

	t.Run("rejects a non-http authorization_endpoint [go]", func(t *testing.T) {
		fake := newFakeOIDC(t)
		fake.setDiscovery(http.StatusOK, `{
			"authorization_endpoint": "javascript:alert(1)",
			"token_endpoint": "https://sso.example.com/token"
		}`)
		_, err := DiscoverOIDC(context.Background(), fake.discoveryURL(), fake.server.Client())
		assertErrorCode(t, err, CodeOAuthDiscoveryFailed, "发现文档缺少 authorization_endpoint")
	})

	t.Run("stops on an oversized document [go]", func(t *testing.T) {
		fake := newFakeOIDC(t)
		padding := strings.Repeat("x", MaxDiscoveryBytes+16)
		fake.setDiscovery(http.StatusOK, `{"padding":"`+padding+`"}`)
		_, err := DiscoverOIDC(context.Background(), fake.discoveryURL(), fake.server.Client())
		assertErrorCode(t, err, CodeOAuthDiscoveryFailed, "发现文档过大，已停止解析")
	})

	t.Run("reports an unreachable endpoint as OAUTH_DISCOVERY_FAILED [go]", func(t *testing.T) {
		fake := newFakeOIDC(t)
		unreachable := fake.server.URL
		fake.server.Close()
		_, err := DiscoverOIDC(context.Background(), unreachable, fake.server.Client())
		if err == nil {
			t.Fatal("expected an error for a closed server")
		}
		code, ok := CodeOf(err)
		if !ok || code != CodeOAuthDiscoveryFailed {
			t.Fatalf("error code = %q (ok=%v), want %s", code, ok, CodeOAuthDiscoveryFailed)
		}
		if !strings.HasPrefix(err.Error(), "无法访问发现端点：") {
			t.Fatalf("message = %q", err.Error())
		}
	})
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// assertErrorCode fails unless err carries the expected code and message.
func assertErrorCode(t *testing.T, err error, wantCode, wantMessage string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %q", wantMessage)
	}
	code, ok := CodeOf(err)
	if !ok || code != wantCode {
		t.Fatalf("error code = %q (ok=%v), want %s (message %q)", code, ok, wantCode, err.Error())
	}
	if err.Error() != wantMessage {
		t.Fatalf("message = %q, want %q", err.Error(), wantMessage)
	}
}
