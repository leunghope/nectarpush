package http

// Cross-language crypto primitives shared with the Node backend.
//
// The authority is apps/api/src/common/crypto.ts (compiled artifact:
// apps/api/dist/common/crypto.js). Go must interoperate bit-for-bit with data
// already produced by Node: encrypted channel credentials/tokens
// ("iv.tag.ct", three base64 segments) and stored password hashes
// ("saltHex.hashHex").
//
// Verified against the source (see docs/qa-evidence/go-migration/t2.3-run.txt):
//   - master key: scrypt(secret, "nectarpush-encryption-salt", 32) where
//     secret is process.env.ENCRYPTION_KEY || process.env.SESSION_SECRET ||
//     "dev-secret". That "||" is JavaScript's logical OR (first non-empty
//     value), NOT string concatenation.
//   - AES-256-GCM, random 12-byte IV, default 16-byte auth tag, output
//     "<iv_b64>.<tag_b64>.<ct_b64>" with standard (padded) base64.
//   - password: scrypt(password, salt16, 64) with Node's scryptSync defaults
//     N=16384, r=8, p=1.
//
// Node's decrypt() returns null for undecodable payloads; the Go API returns
// an error instead (never panics, never silently succeeds). One known
// behavioural gap: Node cannot decrypt the encryption of the empty string
// because its empty ciphertext segment is falsy and decrypt() short-circuits
// on it; Go round-trips "" correctly. This is documented, not "fixed" on the
// Node side, since Go must not diverge for non-empty values.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"golang.org/x/crypto/scrypt"
)

const (
	// npEncryptionSalt is the literal salt in crypto.ts:masterKey().
	npEncryptionSalt = "nectarpush-encryption-salt"
	// npMasterKeyLen is the AES-256 key length: scryptSync(..., 32).
	npMasterKeyLen = 32
	// npPasswordSaltLen mirrors randomBytes(16) in hashPassword().
	npPasswordSaltLen = 16
	// npPasswordKeyLen mirrors scryptSync(password, salt, 64).
	npPasswordKeyLen = 64
	// npScryptN/R/P mirror Node's scryptSync defaults; scrypt.Key has no
	// defaults, so they must be passed explicitly and must stay in sync.
	npScryptN = 16384
	npScryptR = 8
	npScryptP = 1
	// npGCMNonceLen mirrors randomBytes(12); AES-GCM requires 12 bytes for
	// the Go implementation as well (gcm.Open panics on any other length).
	npGCMNonceLen = 12
	// npGCMTagLen is the default GCM auth tag length on both sides.
	npGCMTagLen = 16
)

// Sentinel errors so callers can branch with errors.Is while still receiving
// context about which part of the payload was rejected.
var (
	// ErrCiphertextMalformed reports a payload that does not have three
	// non-empty base64 segments or whose IV/tag lengths are wrong.
	ErrCiphertextMalformed = errors.New(`crypto: malformed ciphertext, want "iv_b64.tag_b64.ct_b64"`)
	// ErrDecryptFailed reports an authentic decrypt failure: wrong key,
	// tampered tag, or tampered ciphertext.
	ErrDecryptFailed = errors.New("crypto: decrypt failed")
	// ErrPasswordHashMalformed reports a stored hash that is not
	// "saltHex.hashHex" with a 64-byte digest.
	ErrPasswordHashMalformed = errors.New(`crypto: malformed password hash, want "salt_hex.hash_hex"`)
)

// masterKeyEntry caches the derived key per secret, exactly like crypto.ts's
// module-level cachedKey/cachedSecret pair, so repeated Encrypt/Decrypt calls
// do not pay the 16 MiB scrypt cost.
type masterKeyEntry struct {
	mu     sync.Mutex
	secret string
	key    []byte
}

var masterKeyCache masterKeyEntry

// masterSecret reproduces crypto.ts:masterKey()'s secret selection:
//
//	process.env.ENCRYPTION_KEY || process.env.SESSION_SECRET || "dev-secret"
//
// JavaScript's || treats the empty string as absent, so an empty
// ENCRYPTION_KEY falls through to SESSION_SECRET and then to "dev-secret".
func masterSecret() string {
	if v := os.Getenv("ENCRYPTION_KEY"); v != "" {
		return v
	}
	if v := os.Getenv("SESSION_SECRET"); v != "" {
		return v
	}
	return "dev-secret"
}

// MasterKey derives the 32-byte AES-256 key from ENCRYPTION_KEY (preferred),
// SESSION_SECRET, or the shared "dev-secret" fallback, using the same scrypt
// salt and parameters as Node's masterKey().
//
// The returned slice is a copy: callers may mutate it without poisoning the
// cache. The key is never logged.
func MasterKey() ([]byte, error) {
	secret := masterSecret()

	masterKeyCache.mu.Lock()
	defer masterKeyCache.mu.Unlock()

	if masterKeyCache.key != nil && masterKeyCache.secret == secret {
		return append([]byte(nil), masterKeyCache.key...), nil
	}

	key, err := scrypt.Key([]byte(secret), []byte(npEncryptionSalt), npScryptN, npScryptR, npScryptP, npMasterKeyLen)
	if err != nil {
		return nil, fmt.Errorf("crypto: derive master key: %w", err)
	}
	masterKeyCache.secret = secret
	masterKeyCache.key = key
	return append([]byte(nil), key...), nil
}

// Encrypt encrypts plaintext with AES-256-GCM and returns
// "<iv_b64>.<tag_b64>.<ct_b64>", the exact format Node's encrypt() emits.
// An empty plaintext is valid and yields "<iv>.<tag>." (empty final segment),
// matching Node's output bytes.
func Encrypt(plaintext string) (string, error) {
	aead, err := newGCM()
	if err != nil {
		return "", err
	}
	if aead.NonceSize() != npGCMNonceLen || aead.Overhead() != npGCMTagLen {
		// Defensive: Go's GCM defaults are 12/16; fail loudly if that ever
		// changes rather than emitting data Node cannot read.
		return "", fmt.Errorf("crypto: unexpected gcm parameters (nonce=%d tag=%d)", aead.NonceSize(), aead.Overhead())
	}

	iv := make([]byte, npGCMNonceLen)
	if _, err := io.ReadFull(rand.Reader, iv); err != nil {
		return "", fmt.Errorf("crypto: generate iv: %w", err)
	}

	// Seal appends the 16-byte tag to the ciphertext; Node's format keeps
	// them separate, so split at the tag boundary.
	sealed := aead.Seal(nil, iv, []byte(plaintext), nil)
	ctLen := len(sealed) - npGCMTagLen

	return base64.StdEncoding.EncodeToString(iv) + "." +
		base64.StdEncoding.EncodeToString(sealed[ctLen:]) + "." +
		base64.StdEncoding.EncodeToString(sealed[:ctLen]), nil
}

// Decrypt reverses Encrypt and accepts any payload produced by Node's
// encrypt(). Malformed payloads (wrong segment count, invalid base64, wrong
// IV or tag length) return ErrCiphertextMalformed; a well-formed payload that
// fails authentication (tampered tag/data, wrong master key) returns
// ErrDecryptFailed. It never panics.
func Decrypt(ciphertext string) (string, error) {
	parts := strings.Split(ciphertext, ".")
	if len(parts) != 3 {
		return "", fmt.Errorf("%w: got %d dot-separated segments", ErrCiphertextMalformed, len(parts))
	}

	iv, err := decodeBase64Segment("iv", parts[0])
	if err != nil {
		return "", err
	}
	tag, err := decodeBase64Segment("tag", parts[1])
	if err != nil {
		return "", err
	}
	data, err := decodeBase64Segment("ciphertext", parts[2])
	if err != nil {
		return "", err
	}

	if len(iv) != npGCMNonceLen {
		return "", fmt.Errorf("%w: iv is %d bytes, want %d", ErrCiphertextMalformed, len(iv), npGCMNonceLen)
	}
	if len(tag) != npGCMTagLen {
		return "", fmt.Errorf("%w: auth tag is %d bytes, want %d", ErrCiphertextMalformed, len(tag), npGCMTagLen)
	}

	aead, err := newGCM()
	if err != nil {
		return "", err
	}

	// cipher.AEAD.Open expects ciphertext||tag in one slice.
	payload := make([]byte, 0, len(data)+len(tag))
	payload = append(payload, data...)
	payload = append(payload, tag...)

	plain, err := aead.Open(nil, iv, payload, nil)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrDecryptFailed, err)
	}
	return string(plain), nil
}

// HashPassword derives a password hash in Node's stored format
// "<salt_hex>.<hash_hex>": random 16-byte salt, scrypt(password, salt, 64)
// with N=16384, r=8, p=1. Both sides accept UTF-8 passwords unchanged.
func HashPassword(password string) (string, error) {
	salt := make([]byte, npPasswordSaltLen)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return "", fmt.Errorf("crypto: generate password salt: %w", err)
	}
	hash, err := scrypt.Key([]byte(password), salt, npScryptN, npScryptR, npScryptP, npPasswordKeyLen)
	if err != nil {
		return "", fmt.Errorf("crypto: derive password hash: %w", err)
	}
	return hex.EncodeToString(salt) + "." + hex.EncodeToString(hash), nil
}

// VerifyPassword reports whether password matches a stored
// "salt_hex.hash_hex" value produced by either Node's hashPassword() or
// HashPassword(). Comparison is constant-time.
//
// A wrong password returns (false, nil); a malformed stored value returns
// (false, ErrPasswordHashMalformed) with context. Node's verifyPassword()
// returns false for malformed input instead of distinguishing the two cases;
// callers that need Node's exact boolean can treat any error as false.
func VerifyPassword(password, stored string) (bool, error) {
	saltHex, hashHex, ok := strings.Cut(stored, ".")
	if !ok {
		return false, fmt.Errorf("%w: no '.' separator", ErrPasswordHashMalformed)
	}
	if saltHex == "" || hashHex == "" {
		return false, fmt.Errorf("%w: empty salt or hash segment", ErrPasswordHashMalformed)
	}

	salt, err := hex.DecodeString(saltHex)
	if err != nil {
		return false, fmt.Errorf("%w: salt is not hex: %v", ErrPasswordHashMalformed, err)
	}
	expected, err := hex.DecodeString(hashHex)
	if err != nil {
		return false, fmt.Errorf("%w: hash is not hex: %v", ErrPasswordHashMalformed, err)
	}
	if len(expected) != npPasswordKeyLen {
		return false, fmt.Errorf("%w: hash is %d bytes, want %d", ErrPasswordHashMalformed, len(expected), npPasswordKeyLen)
	}

	actual, err := scrypt.Key([]byte(password), salt, npScryptN, npScryptR, npScryptP, npPasswordKeyLen)
	if err != nil {
		return false, fmt.Errorf("crypto: derive password hash: %w", err)
	}
	return subtle.ConstantTimeCompare(expected, actual) == 1, nil
}

// newGCM builds the AES-256-GCM AEAD from the current master key.
func newGCM() (cipher.AEAD, error) {
	key, err := MasterKey()
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("crypto: new aes-256 cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("crypto: new gcm: %w", err)
	}
	return aead, nil
}

// decodeBase64Segment decodes standard base64, tolerating a missing pad
// (Node's Buffer.from(x, "base64") accepts unpadded input too). An empty
// segment is valid: it is the empty plaintext/ciphertext case.
func decodeBase64Segment(name, segment string) ([]byte, error) {
	if segment == "" {
		return []byte{}, nil
	}
	if b, err := base64.StdEncoding.DecodeString(segment); err == nil {
		return b, nil
	}
	b, err := base64.RawStdEncoding.DecodeString(segment)
	if err != nil {
		return nil, fmt.Errorf("%w: %s is not valid base64: %v", ErrCiphertextMalformed, name, err)
	}
	return b, nil
}
