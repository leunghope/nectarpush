// Ordered JSON handling for the OAuth2Providers option document.
//
// TD-07: Node normalizes providers with object spreads ({...p, …}), so fields it
// does not know about — `name`, `authorization_url`, anything a previous client
// wrote — survive a read/write round trip, in their original key order. A Go
// struct decode cannot reproduce that: the 13 known fields are re-emitted in
// struct order and everything else is dropped. Since both backends share one
// database (D-1), that silently deletes user data the moment Go writes the row.
//
// The types here keep the document as ordered key/value pairs of raw JSON. The
// *values* of known fields still come from oauth.NormalizeProviders (the
// measured Node defaults), this file only decides which keys exist and in which
// order, mirroring JavaScript's property-enumeration rules:
//
//   - an existing key keeps its position when it is re-assigned;
//   - a new key is appended;
//   - GitHub providers start from GITHUB_PRESET's key order ({...GITHUB_PRESET, ...p});
//   - custom providers keep the stored order and get the missing known keys
//     appended the way the two spreads in normalizeProviders append them
//     (scope, map_username, map_email from the `base` spread, then id … client_id
//     from the `out` spread), followed by discovery_url and icon.
package options

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/oauth"
)

// documentPair is one member of a JSON object: the key and its value as the
// raw JSON text (kept verbatim so unknown values survive untouched).
type documentPair struct {
	key   string
	value json.RawMessage
}

// documentObject is a JSON object that remembers its member order.
type documentObject struct {
	pairs []documentPair
}

// githubOrder is GITHUB_PRESET's literal key order in providers.ts.
var githubOrder = []string{
	"id", "display_name", "enabled", "authorize_url", "token_url",
	"userinfo_url", "client_id", "client_secret", "scope", "map_username",
	"map_email",
}

// customAppendOrder is the order in which normalizeProviders' spreads append
// keys a custom provider did not carry. `base` appends scope/map_username/
// map_email first; `out` then appends whatever is still missing from its own
// literal, which starts with id and ends with the two keys set after the spread.
var customAppendOrder = []string{
	"scope", "map_username", "map_email",
	"id", "display_name", "enabled", "authorize_url", "token_url",
	"userinfo_url", "client_id", "discovery_url", "icon",
}

// parseProviderDocument mirrors parseProvidersJson but keeps member order:
// non-array or malformed JSON yields nothing, non-object entries and entries
// without a string id are dropped. Duplicate keys behave like JSON.parse (last
// value wins, first position kept).
func parseProviderDocument(raw string) []documentObject {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	decoder := json.NewDecoder(strings.NewReader(trimmed))
	token, err := decoder.Token()
	if err != nil {
		return nil
	}
	if delim, ok := token.(json.Delim); !ok || delim != '[' {
		return nil
	}
	out := make([]documentObject, 0, 4)
	for decoder.More() {
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil
		}
		if object, ok := parseDocumentObject(value); ok {
			out = append(out, object)
		}
	}
	if _, err := decoder.Token(); err != nil {
		return nil
	}
	return out
}

// parseDocumentObject decodes one JSON object into ordered pairs and reports
// whether it is a provider-shaped object (an object whose `id` is a string).
func parseDocumentObject(raw []byte) (documentObject, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil {
		return documentObject{}, false
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return documentObject{}, false
	}
	object := documentObject{pairs: make([]documentPair, 0, 14)}
	index := make(map[string]int, 14)
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return documentObject{}, false
		}
		key, ok := keyToken.(string)
		if !ok {
			return documentObject{}, false
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return documentObject{}, false
		}
		if position, seen := index[key]; seen {
			object.pairs[position].value = value
			continue
		}
		index[key] = len(object.pairs)
		object.pairs = append(object.pairs, documentPair{key: key, value: value})
	}
	if _, err := decoder.Token(); err != nil {
		return documentObject{}, false
	}
	value, ok := object.lookup("id")
	if !ok {
		return documentObject{}, false
	}
	var id string
	if err := json.Unmarshal(value, &id); err != nil {
		return documentObject{}, false
	}
	return object, true
}

// lookup returns the value of key.
func (o documentObject) lookup(key string) (json.RawMessage, bool) {
	for _, pair := range o.pairs {
		if pair.key == key {
			return pair.value, true
		}
	}
	return nil, false
}

// has reports whether key is present.
func (o documentObject) has(key string) bool {
	_, ok := o.lookup(key)
	return ok
}

// withValue sets key to value, keeping its position when it exists and
// appending it otherwise — the behaviour of `obj[key] = value` in JS.
func (o *documentObject) withValue(key string, value json.RawMessage) {
	for index := range o.pairs {
		if o.pairs[index].key == key {
			o.pairs[index].value = value
			return
		}
	}
	o.pairs = append(o.pairs, documentPair{key: key, value: value})
}

// deleteKey removes key if present (JS `delete obj[key]`).
func (o *documentObject) deleteKey(key string) {
	for index := range o.pairs {
		if o.pairs[index].key == key {
			o.pairs = append(o.pairs[:index], o.pairs[index+1:]...)
			return
		}
	}
}

// knownValue renders the normalized value of one known provider field. It
// returns false for keys the provider model does not own, so callers leave those
// values untouched.
func knownValue(key string, provider oauth.Provider) (json.RawMessage, bool) {
	var value any
	switch key {
	case "id":
		value = provider.ID
	case "display_name":
		value = provider.DisplayName
	case "enabled":
		value = provider.Enabled
	case "authorize_url":
		value = provider.AuthorizeURL
	case "token_url":
		value = provider.TokenURL
	case "userinfo_url":
		value = provider.UserinfoURL
	case "client_id":
		value = provider.ClientID
	case "client_secret":
		value = provider.ClientSecret
	case "scope":
		value = provider.Scope
	case "map_username":
		value = provider.MapUsername
	case "map_email":
		value = provider.MapEmail
	case "icon":
		value = provider.Icon
	case "discovery_url":
		value = discoveryValue(provider)
	default:
		return nil, false
	}
	encoded, err := marshalJSON(value)
	if err != nil {
		return nil, false
	}
	return json.RawMessage(encoded), true
}

// discoveryValue mirrors the normalized `discovery_url`, which providers.ts
// always materializes as a string ("" when the key was absent).
func discoveryValue(provider oauth.Provider) string {
	if provider.DiscoveryURL == nil {
		return ""
	}
	return *provider.DiscoveryURL
}

// renderProviderDocument rebuilds one provider object the way
// normalizeProviders + JSON.stringify would: known fields carry their
// normalized values, unknown fields keep their stored value and position.
func renderProviderDocument(document documentObject, provider oauth.Provider) documentObject {
	out := documentObject{pairs: make([]documentPair, 0, len(document.pairs)+2)}
	github := provider.ID == oauth.GitHubProviderID
	appended := make(map[string]bool, len(githubOrder)+2)
	appendKnown := func(key string) {
		if appended[key] {
			return
		}
		value, known := knownValue(key, provider)
		if !known || out.has(key) {
			return
		}
		out.pairs = append(out.pairs, documentPair{key: key, value: value})
		appended[key] = true
	}

	if github {
		// base = {...GITHUB_PRESET, ...p}: the preset fixes the leading order.
		for _, key := range githubOrder {
			appendKnown(key)
		}
	}
	for _, pair := range document.pairs {
		if github && appended[pair.key] {
			continue // already emitted in preset order
		}
		if value, known := knownValue(pair.key, provider); known {
			out.pairs = append(out.pairs, documentPair{key: pair.key, value: value})
			continue
		}
		out.pairs = append(out.pairs, pair)
	}
	if github {
		appendKnown("discovery_url")
		appendKnown("icon")
		return out
	}
	for _, key := range customAppendOrder {
		appendKnown(key)
	}
	return out
}

// redactProviderDocument mirrors redactProviders' destructuring:
// `const { client_secret, ...rest } = p; return { ...rest, has_secret }`.
// A stored has_secret key keeps its position (the spread `...rest` puts it
// there and the final assignment only overwrites the value); otherwise
// has_secret is appended.
func redactProviderDocument(document documentObject, provider oauth.Provider) documentObject {
	encoded, err := marshalJSON(strings.TrimSpace(provider.ClientSecret) != "")
	if err != nil {
		encoded = "false"
	}
	hasSecret := json.RawMessage(encoded)
	out := documentObject{pairs: make([]documentPair, 0, len(document.pairs)+1)}
	emitted := false
	for _, pair := range document.pairs {
		switch pair.key {
		case "client_secret":
			continue
		case "has_secret":
			out.pairs = append(out.pairs, documentPair{key: pair.key, value: hasSecret})
			emitted = true
		default:
			out.pairs = append(out.pairs, pair)
		}
	}
	if !emitted {
		out.pairs = append(out.pairs, documentPair{key: "has_secret", value: hasSecret})
	}
	return out
}

// documentFromProvider renders a provider in the measured wire order. It is the
// fallback when the raw document cannot be aligned with the typed providers
// (duplicate `id`s after JSON.parse semantics, for example).
func documentFromProvider(provider oauth.Provider) documentObject {
	out := documentObject{pairs: make([]documentPair, 0, 13)}
	for _, key := range []string{
		"id", "display_name", "enabled", "authorize_url", "token_url",
		"userinfo_url", "client_id", "scope", "map_username", "map_email",
		"icon", "discovery_url",
	} {
		if value, known := knownValue(key, provider); known {
			out.pairs = append(out.pairs, documentPair{key: key, value: value})
		}
	}
	return out
}

// mergeProviderDocument applies mergeProviders' property updates to one already
// normalized incoming document (`{...p, client_secret: secret}` followed by the
// discovery_url assignment/deletion).
func mergeProviderDocument(incoming documentObject, provider, existing oauth.Provider, hasExisting bool) documentObject {
	secret := provider.ClientSecret
	if strings.TrimSpace(secret) == "" && hasExisting {
		secret = existing.ClientSecret
	}
	encodedSecret, err := marshalJSON(secret)
	if err != nil {
		encodedSecret = `""`
	}
	incoming.withValue("client_secret", json.RawMessage(encodedSecret))
	discovery := discoveryValue(provider)
	if discovery == "" {
		// `else delete merged.discovery_url`
		incoming.deleteKey("discovery_url")
		return incoming
	}
	encodedDiscovery, err := marshalJSON(discovery)
	if err != nil {
		return incoming
	}
	incoming.withValue("discovery_url", json.RawMessage(encodedDiscovery))
	return incoming
}

// marshalProviderDocument serializes ordered provider objects the way
// JSON.stringify does (compact, no HTML escaping, no trailing newline).
func marshalProviderDocument(documents []documentObject) (string, error) {
	var buffer bytes.Buffer
	buffer.WriteByte('[')
	for index, document := range documents {
		if index > 0 {
			buffer.WriteByte(',')
		}
		buffer.WriteByte('{')
		for position, pair := range document.pairs {
			if position > 0 {
				buffer.WriteByte(',')
			}
			encoded, err := marshalJSON(pair.key)
			if err != nil {
				return "", err
			}
			buffer.WriteString(encoded)
			buffer.WriteByte(':')
			buffer.Write(pair.value)
		}
		buffer.WriteByte('}')
	}
	buffer.WriteByte(']')
	return buffer.String(), nil
}

// alignProviderDocuments pairs the ordered documents with the normalized
// providers. parseProvidersJson and parseProviderDocument filter identically, so
// the slices line up; a mismatch means the raw text held something the ordered
// parser treats differently (duplicate keys), in which case the typed order is
// used so behaviour stays predictable.
func alignProviderDocuments(raw string, providers []oauth.Provider) []documentObject {
	documents := parseProviderDocument(raw)
	if len(documents) == len(providers) {
		return documents
	}
	documents = make([]documentObject, 0, len(providers))
	for _, provider := range providers {
		documents = append(documents, documentFromProvider(provider))
	}
	return documents
}
