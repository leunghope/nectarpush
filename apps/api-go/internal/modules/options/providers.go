// OAuth2 provider JSON transform for the OAuth2Providers option.
//
// The stored value is a JSON array of provider configs (with client_secret).
// Three Node functions own its lifecycle and are mirrored here:
//
//	normalizeProviders  normalizeProviders in
//	                    apps/api/src/modules/oauth/providers.ts:64
//	mergeProviders      mergeProviders (same file) — blank secret and absent
//	                    discovery_url inherit the stored provider
//	redactProviders     read-side view: client_secret becomes has_secret
//
// plus hydrateDiscovery from apps/api/src/modules/options/options.service.ts:167.
package options

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"

	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/oauth"
)

// providerView is the redacted provider payload. The member order is the one
// Node actually emits (measured against Node, not read off the TS type):
//
//	id, display_name, enabled, authorize_url, token_url, userinfo_url,
//	client_id, scope, map_username, map_email, icon, discovery_url, has_secret
//
// oauth.RedactedProvider cannot be reused: its struct order (icon third,
// discovery_url always optional) and its omitempty tags would drop members Node
// always sends. discovery_url is a plain string here because Node normalizes it
// to "" and every JSON.parse consumer treats both the same; the wire value is
// measured, see docs/qa-evidence/go-migration/t3.9-t3.10-run.txt.

// prepareProviders mirrors the OAuth2Providers branch of OptionsService.set():
// normalize the incoming document, hydrate discovery-only providers, validate,
// merge with the stored value (so a blank client_secret keeps the saved one),
// validate again, then serialize.
func (s *Service) prepareProviders(ctx context.Context, raw string) (string, error) {
	incoming, err := oauth.NormalizeProviders(oauth.ParseProvidersJSON(raw))
	if err != nil {
		return "", fromOAuthError(err)
	}
	hydrated, err := s.hydrateDiscovery(ctx, incoming)
	if err != nil {
		return "", err
	}
	if err := validateProviderModels(hydrated); err != nil {
		return "", err
	}
	current, err := s.Get(ctx, oauthProvidersKey)
	if err != nil {
		return "", err
	}
	existing, err := oauth.NormalizeProviders(oauth.ParseProvidersJSON(current))
	if err != nil {
		return "", fromOAuthError(err)
	}
	merged := oauth.MergeProviders(existing, hydrated)
	if err := validateProviderModels(merged); err != nil {
		return "", err
	}
	// TD-07: the stored document must keep the fields Node keeps. The typed
	// providers above decide the *values*; the ordered documents decide which
	// members exist and in which order (unknown keys survive, like `{...p}`).
	incomingDocuments := alignProviderDocuments(raw, hydrated)
	existingByID := make(map[string]oauth.Provider, len(existing))
	for _, provider := range existing {
		existingByID[provider.ID] = provider
	}
	documents := make([]documentObject, 0, len(merged))
	for index, provider := range merged {
		document := renderProviderDocument(incomingDocuments[index], provider)
		previous, ok := existingByID[provider.ID]
		documents = append(documents, mergeProviderDocument(document, provider, previous, ok))
	}
	return marshalProviderDocument(documents)
}

// hydrateDiscovery mirrors hydrateDiscovery: a custom provider that only
// carries discovery_url gets its three endpoints (and scope/mapping) filled
// from the OIDC document. A failed fetch is a 422, never a silent partial
// write.
func (s *Service) hydrateDiscovery(ctx context.Context, list []oauth.Provider) ([]oauth.Provider, error) {
	out := make([]oauth.Provider, 0, len(list))
	for _, provider := range list {
		discovery := ""
		if provider.DiscoveryURL != nil {
			discovery = strings.TrimSpace(*provider.DiscoveryURL)
		}
		complete := provider.AuthorizeURL != "" && provider.TokenURL != "" && provider.UserinfoURL != ""
		if provider.ID == oauth.GitHubProviderID || discovery == "" || complete {
			out = append(out, provider)
			continue
		}
		document, err := oauth.DiscoverOIDC(ctx, discovery, nil)
		if err != nil {
			label := provider.DisplayName
			if label == "" {
				label = provider.ID
			}
			return nil, newError(CodeValidationFailed,
				"无法从「"+label+"」的发现端点获取配置："+fromOAuthError(err).Message)
		}
		if provider.AuthorizeURL == "" {
			provider.AuthorizeURL = document.AuthorizeURL
		}
		if provider.TokenURL == "" {
			provider.TokenURL = document.TokenURL
		}
		if provider.UserinfoURL == "" {
			provider.UserinfoURL = document.UserinfoURL
		}
		if provider.Scope == "" {
			provider.Scope = document.Scope
		}
		if provider.MapUsername == "" {
			provider.MapUsername = document.MapUsername
		}
		if provider.MapEmail == "" {
			provider.MapEmail = document.MapEmail
		}
		out = append(out, provider)
	}
	return out, nil
}

// validateProviderModels reuses the oauth module's validator. It takes
// []ProviderInput, so the normalized providers are round-tripped through their
// own JSON form — the same shape Node validates — instead of duplicating the
// ~80-line rule set.
func validateProviderModels(list []oauth.Provider) error {
	if len(list) == 0 {
		return nil
	}
	raw, err := marshalJSON(list)
	if err != nil {
		return err
	}
	if err := oauth.ValidateProviders(oauth.ParseProvidersJSON(raw)); err != nil {
		return fromOAuthError(err)
	}
	return nil
}

// redactProvidersJSON renders the GET /api/options value for OAuth2Providers.
//
// TD-07: keys the provider model does not own are preserved, in their stored
// order, because Node spreads the parsed object (`{ ...rest, has_secret }`) and
// both backends share one database.
func redactProvidersJSON(raw string) string {
	providers, err := oauth.NormalizeProviders(oauth.ParseProvidersJSON(raw))
	if err != nil {
		// Node: `catch { providers = parseProvidersJson(rawValue) }` — redact the
		// parsed objects as-is (no defaults), which is what the ordered parser
		// below reproduces.
		return redactRawProvidersJSON(raw)
	}
	documents := alignProviderDocuments(raw, providers)
	redacted := make([]documentObject, 0, len(providers))
	for index, provider := range providers {
		// all() normalizes first, then redacts: the normalized order is what the
		// wire value carries, and redaction only swaps client_secret for has_secret.
		normalized := renderProviderDocument(documents[index], provider)
		redacted = append(redacted, redactProviderDocument(normalized, provider))
	}
	encoded, err := marshalProviderDocument(redacted)
	if err != nil {
		return "[]"
	}
	return encoded
}

// redactRawProvidersJSON is the read-side fallback for a stored document that
// normalizeProviders rejects (duplicate github entries): drop client_secret,
// append has_secret, keep every other member exactly as stored.
func redactRawProvidersJSON(raw string) string {
	documents := parseProviderDocument(raw)
	redacted := make([]documentObject, 0, len(documents))
	for _, document := range documents {
		out := documentObject{pairs: make([]documentPair, 0, len(document.pairs)+1)}
		hasSecret := false
		emitted := false
		for _, pair := range document.pairs {
			switch pair.key {
			case "client_secret":
				var value string
				if err := json.Unmarshal(pair.value, &value); err == nil {
					hasSecret = strings.TrimSpace(value) != ""
				}
			case "has_secret":
				encoded, err := marshalJSON(hasSecret)
				if err != nil {
					encoded = "false"
				}
				out.pairs = append(out.pairs, documentPair{key: pair.key, value: json.RawMessage(encoded)})
				emitted = true
			default:
				out.pairs = append(out.pairs, pair)
			}
		}
		if !emitted {
			encoded, err := marshalJSON(hasSecret)
			if err != nil {
				encoded = "false"
			}
			out.pairs = append(out.pairs, documentPair{key: "has_secret", value: json.RawMessage(encoded)})
		}
		redacted = append(redacted, out)
	}
	encoded, err := marshalProviderDocument(redacted)
	if err != nil {
		return "[]"
	}
	return encoded
}

// marshalJSON mirrors JSON.stringify: no HTML escaping (Node leaves <, > and &
// alone) and no trailing newline. encoding/json escapes those by default, and
// it also escapes U+2028/U+2029 unconditionally — the latter is a documented
// deviation that cannot occur for provider configs.
func marshalJSON(value any) (string, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return "", err
	}
	return strings.TrimRight(buffer.String(), "\n"), nil
}

// serverBase mirrors common/http-base.ts serverBase():
// (PUBLIC_BASE_URL || `http://127.0.0.1:${PORT || 3000}`), trailing slashes
// stripped. publicBase() only reaches it when PUBLIC_BASE_URL is not a usable
// http(s) URL, but Node still prefers a non-empty PUBLIC_BASE_URL verbatim, so
// the caller passes it in.
func serverBase(publicBaseURL string) string {
	if publicBaseURL != "" {
		return normalizeBase(publicBaseURL)
	}
	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = "3000"
	}
	return "http://127.0.0.1:" + port
}
