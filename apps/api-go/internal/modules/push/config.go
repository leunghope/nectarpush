package push

import (
	"encoding/json"
	"strings"
)

// Decrypter decrypts one AES-256-GCM ciphertext produced by the Node side. It
// is injected instead of imported: internal/http owns the T2.3 implementation
// (Encrypt/Decrypt in internal/http/crypto.go) and internal/http imports this
// package for the push handlers, so a direct import would be a cycle. The test
// suite injects either an identity function or a real cipher.
type Decrypter func(ciphertext string) (string, error)

// encryptedValuePrefix marks a secret field inside Channel.config, per
// ChannelsService.encryptConfig: secret schema fields are stored as
// `'enc:' + encrypt(v)`.
const encryptedValuePrefix = "enc:"

// DecryptConfig mirrors ChannelsService.decryptConfig
// (apps/api/src/modules/channels/channels.service.ts:24-42):
//
//	try { parsed = JSON.parse(raw) } catch { return {} }
//	keep only string values; values starting with 'enc:' are decrypted and the
//	key is dropped when decryption fails; everything else passes through.
//
// A nil decrypter leaves `enc:` values encrypted-drop, i.e. behaves like a
// failing decrypt — callers that never store secrets are unaffected.
func DecryptConfig(decrypt Decrypter, raw string) map[string]string {
	out := map[string]string{}
	if strings.TrimSpace(raw) == "" {
		return out
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return out
	}
	for key, value := range parsed {
		text, ok := value.(string)
		if !ok {
			continue
		}
		if strings.HasPrefix(text, encryptedValuePrefix) {
			if decrypt == nil {
				continue
			}
			plain, err := decrypt(strings.TrimPrefix(text, encryptedValuePrefix))
			if err != nil || plain == "" {
				continue
			}
			out[key] = plain
			continue
		}
		out[key] = text
	}
	return out
}
