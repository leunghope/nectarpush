package http

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/scrypt"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// Synthetic output of the Node implementation at eb982c4. The public text
// below is used for both transformations. No account or live cookie is needed.
func TestNodeCompatibilitySample(t *testing.T) {
	const input = "NectarPush / 兼容样本 / 🐝"
	const issued = 1700000000000
	t.Setenv("SESSION_SECRET", t.Name()+"/cookie")
	t.Setenv("ENCRYPTION_KEY", t.Name()+"/cipher")
	data, err := os.ReadFile("testdata/node-wire.json")
	if err != nil {
		t.Fatal(err)
	}
	var sample struct {
		Ciphertext    string `json:"ciphertext"`
		Verifier      string `json:"verifier"`
		SessionDigest string `json:"sessionDigest"`
	}
	if err := json.Unmarshal(data, &sample); err != nil {
		t.Fatal(err)
	}
	if got, err := Decrypt(sample.Ciphertext); err != nil || got != input {
		t.Fatal("cannot read Node ciphertext")
	}
	if ok, err := VerifyPassword(input, sample.Verifier); err != nil || !ok {
		t.Fatal("cannot read Node verifier")
	}
	const expiry = issued + 60000
	value := SignSession(7, expiry)
	digest := sha256.Sum256([]byte(value))
	if hex.EncodeToString(digest[:]) != sample.SessionDigest {
		t.Fatal("session format differs from Node")
	}
	if uid, exp, ok := parseSessionAt(value, issued); !ok || uid != 7 || exp != expiry {
		t.Fatal("unexpected session identity or lifetime")
	}
	if _, _, ok := parseSessionAt(value, expiry+1); ok {
		t.Fatal("expired session still accepted")
	}
}

const (
	// Fixed test credentials. Node's crypto.ts performs no length validation
	// on ENCRYPTION_KEY (it is only scrypt input), so any non-empty value is
	// fine; the task's suggested values are used verbatim.
	cryptoTestEncryptionKey = "test-encryption-key-32-bytes-long!!"
	cryptoTestSessionSecret = "e2e-session-secret-0123456789abcdef"
)

// cryptoSetTestEnv pins ENCRYPTION_KEY/SESSION_SECRET for the Go side and is
// restored automatically at the end of the test.
func cryptoSetTestEnv(t *testing.T) {
	t.Helper()
	t.Setenv("ENCRYPTION_KEY", cryptoTestEncryptionKey)
	t.Setenv("SESSION_SECRET", cryptoTestSessionSecret)
}

// Local unit tests may run before the Web build. Full verification requires it.
func missingBuildDependency(t *testing.T, reason string) {
	t.Helper()
	if os.Getenv("NP_FULL_VERIFY") == "1" {
		t.Fatal(reason)
	}
	t.Skip(reason)
}

// cryptoDecodeSegment decodes a base64 segment or fails the test.
func cryptoDecodeSegment(t *testing.T, name, segment string) []byte {
	t.Helper()
	decoded, err := base64.StdEncoding.DecodeString(segment)
	if err != nil {
		t.Fatalf("segment %s is not standard base64: %v", name, err)
	}
	return decoded
}

// ---------------------------------------------------------------------------
// Pure-Go tests
// ---------------------------------------------------------------------------

// TestCryptoRoundTrip covers encrypt->decrypt for ASCII, Chinese, emoji,
// multi-line text, long text and the empty string, and checks the on-wire
// shape (three base64 segments, 12-byte IV, 16-byte tag, random IV per call).
func TestCryptoRoundTrip(t *testing.T) {
	cryptoSetTestEnv(t)

	plaintexts := []string{
		"",
		"hello, world",
		"中文测试",
		"emoji 😀🚀🐝 and 中文 mixed",
		"多行\n第二行\t制表符",
		"channel-token-0123456789abcdef",
		strings.Repeat("长文本-", 500),
	}

	for _, want := range plaintexts {
		name := want
		if len(name) > 24 {
			name = name[:24] + "…"
		}
		t.Run(name, func(t *testing.T) {
			ciphertext, err := Encrypt(want)
			if err != nil {
				t.Fatalf("Encrypt(%q): %v", want, err)
			}

			parts := strings.Split(ciphertext, ".")
			if len(parts) != 3 {
				t.Fatalf("ciphertext %q has %d segments, want 3", ciphertext, len(parts))
			}
			iv := cryptoDecodeSegment(t, "iv", parts[0])
			tag := cryptoDecodeSegment(t, "tag", parts[1])
			ct := cryptoDecodeSegment(t, "ct", parts[2])
			if len(iv) != 12 {
				t.Fatalf("iv is %d bytes, want 12", len(iv))
			}
			if len(tag) != 16 {
				t.Fatalf("tag is %d bytes, want 16", len(tag))
			}
			if len(ct) != len(want) {
				t.Fatalf("ciphertext body is %d bytes, want %d (GCM is not stream-preserving?)", len(ct), len(want))
			}

			got, err := Decrypt(ciphertext)
			if err != nil {
				t.Fatalf("Decrypt(%q): %v", ciphertext, err)
			}
			if got != want {
				t.Fatalf("round trip mismatch: got %q, want %q", got, want)
			}

			// Same plaintext must not produce the same ciphertext (random IV).
			again, err := Encrypt(want)
			if err != nil {
				t.Fatalf("Encrypt twice: %v", err)
			}
			if again == ciphertext {
				t.Fatalf("two encryptions of %q are identical; IV is not random", want)
			}
		})
	}
}

// TestCryptoDecryptRejectsMalformed proves invalid input returns errors instead
// of panicking: wrong segment count, invalid base64, wrong IV length, wrong tag
// length, tampered tag and tampered ciphertext.
func TestCryptoDecryptRejectsMalformed(t *testing.T) {
	cryptoSetTestEnv(t)

	valid, err := Encrypt("tamper target 中文")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	parts := strings.Split(valid, ".")
	if len(parts) != 3 {
		t.Fatalf("unexpected ciphertext shape %q", valid)
	}
	iv := cryptoDecodeSegment(t, "iv", parts[0])
	tag := cryptoDecodeSegment(t, "tag", parts[1])
	ct := cryptoDecodeSegment(t, "ct", parts[2])

	flip := func(raw []byte) []byte {
		out := append([]byte(nil), raw...)
		out[0] ^= 0x01
		return out
	}
	encode := func(raw []byte) string { return base64.StdEncoding.EncodeToString(raw) }

	shortIV := encode(iv[:8])
	tamperedTag := encode(flip(tag))
	tamperedCT := encode(flip(ct))

	cases := []struct {
		name     string
		payload  string
		wantSent error // nil means any error
	}{
		{name: "empty string", payload: "", wantSent: ErrCiphertextMalformed},
		{name: "no separators", payload: "not-a-ciphertext", wantSent: ErrCiphertextMalformed},
		{name: "two segments", payload: parts[0] + "." + parts[1], wantSent: ErrCiphertextMalformed},
		{name: "four segments", payload: valid + "." + parts[2], wantSent: ErrCiphertextMalformed},
		{name: "invalid base64", payload: "%%%.@@@.###", wantSent: ErrCiphertextMalformed},
		{name: "iv short", payload: shortIV + "." + parts[1] + "." + parts[2], wantSent: ErrCiphertextMalformed},
		{name: "tag truncated", payload: parts[0] + "." + encode(tag[:8]) + "." + parts[2], wantSent: ErrCiphertextMalformed},
		{name: "tampered tag", payload: parts[0] + "." + tamperedTag + "." + parts[2], wantSent: ErrDecryptFailed},
		{name: "tampered ciphertext", payload: parts[0] + "." + parts[1] + "." + tamperedCT, wantSent: ErrDecryptFailed},
		// The tag segment is 16 bytes, so after swapping it is rejected as a
		// bad IV length before authentication; still an error, never a panic.
		{name: "swapped iv and tag", payload: parts[1] + "." + parts[0] + "." + parts[2], wantSent: ErrCiphertextMalformed},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// A panic here fails the test; the explicit recover turns it into a
			// clear message in case a future edit reintroduces one.
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("Decrypt(%q) panicked: %v", tc.payload, r)
				}
			}()
			got, err := Decrypt(tc.payload)
			if err == nil {
				t.Fatalf("Decrypt(%q) = %q, want error", tc.payload, got)
			}
			if tc.wantSent != nil && !errors.Is(err, tc.wantSent) {
				t.Fatalf("Decrypt(%q) error = %v, want errors.Is(..., %v)", tc.payload, err, tc.wantSent)
			}
		})
	}

	// Unpadded base64 is accepted (Node's Buffer.from(..., "base64") is lenient
	// too); the padded form is what both encoders emit.
	stripped := strings.ReplaceAll(valid, "=", "")
	if got, err := Decrypt(stripped); err != nil || got != "tamper target 中文" {
		t.Fatalf("Decrypt(unpadded %q) = %q, %v; want plaintext, nil", stripped, got, err)
	}
}

// TestCryptoMasterKeyEnvPrecedence pins the secret-selection rule from
// crypto.ts: ENCRYPTION_KEY || SESSION_SECRET || "dev-secret" is JavaScript's
// logical OR choice, not concatenation. This is the single most important
// interop detail and the task brief's "ENCRYPTION_KEY || SESSION_SECRET ||
// 'dev-secret'" wording is easy to misread as concatenation.
func TestCryptoMasterKeyEnvPrecedence(t *testing.T) {
	derive := func(secret string) []byte {
		t.Helper()
		key, err := scrypt.Key([]byte(secret), []byte(npEncryptionSalt), npScryptN, npScryptR, npScryptP, npMasterKeyLen)
		if err != nil {
			t.Fatalf("reference scrypt for %q: %v", secret, err)
		}
		return key
	}

	cases := []struct {
		name       string
		encryptKey string
		sessionKey string
		wantSecret string
	}{
		{name: "both set: ENCRYPTION_KEY wins", encryptKey: cryptoTestEncryptionKey, sessionKey: cryptoTestSessionSecret, wantSecret: cryptoTestEncryptionKey},
		{name: "ENCRYPTION_KEY empty: SESSION_SECRET used", encryptKey: "", sessionKey: cryptoTestSessionSecret, wantSecret: cryptoTestSessionSecret},
		{name: "both empty: dev-secret fallback", encryptKey: "", sessionKey: "", wantSecret: "dev-secret"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ENCRYPTION_KEY", tc.encryptKey)
			t.Setenv("SESSION_SECRET", tc.sessionKey)

			got, err := MasterKey()
			if err != nil {
				t.Fatalf("MasterKey: %v", err)
			}
			if len(got) != 32 {
				t.Fatalf("master key is %d bytes, want 32", len(got))
			}
			want := derive(tc.wantSecret)
			if !bytes.Equal(got, want) {
				t.Fatalf("master key does not match scrypt(%q, %q, 32); the secret selection must be first-non-empty, not concatenation",
					tc.wantSecret, npEncryptionSalt)
			}

			// The returned slice is a copy; mutating it must not poison the cache.
			got[0] ^= 0xff
			again, err := MasterKey()
			if err != nil {
				t.Fatalf("MasterKey second call: %v", err)
			}
			if !bytes.Equal(again, want) {
				t.Fatalf("mutating the returned key changed the cached key")
			}
		})
	}

	t.Run("changing the secret invalidates the cached key", func(t *testing.T) {
		t.Setenv("ENCRYPTION_KEY", "first-secret")
		t.Setenv("SESSION_SECRET", "")
		firstCiphertext, err := Encrypt("cache probe")
		if err != nil {
			t.Fatalf("Encrypt with first key: %v", err)
		}

		t.Setenv("ENCRYPTION_KEY", "second-secret")
		if got, err := Decrypt(firstCiphertext); err == nil {
			t.Fatalf("Decrypt with rotated key returned %q, want an error", got)
		}
		secondCiphertext, err := Encrypt("cache probe")
		if err != nil {
			t.Fatalf("Encrypt with second key: %v", err)
		}
		if got, err := Decrypt(secondCiphertext); err != nil || got != "cache probe" {
			t.Fatalf("round trip after rotation = %q, %v", got, err)
		}
		if firstCiphertext == secondCiphertext {
			t.Fatalf("rotating the secret did not change the ciphertext")
		}
	})
}

// TestCryptoPasswordRoundTrip covers HashPassword -> VerifyPassword, the stored
// format ("salt_hex.hash_hex", 16-byte salt, 64-byte digest), salt randomness
// and wrong-password rejection.
func TestCryptoPasswordRoundTrip(t *testing.T) {
	cryptoSetTestEnv(t)

	passwords := []string{"p@ss中文😀", "123456", "a", ""}
	for _, password := range passwords {
		hash, err := HashPassword(password)
		if err != nil {
			t.Fatalf("HashPassword(%q): %v", password, err)
		}
		saltHex, hashHex, ok := strings.Cut(hash, ".")
		if !ok {
			t.Fatalf("hash %q has no '.' separator", hash)
		}
		if len(saltHex) != 32 {
			t.Fatalf("salt segment %q is %d hex chars, want 32 (16 bytes)", saltHex, len(saltHex))
		}
		if len(hashHex) != 128 {
			t.Fatalf("digest segment is %d hex chars, want 128 (64 bytes)", len(hashHex))
		}
		salt, err := hex.DecodeString(saltHex)
		if err != nil || len(salt) != 16 {
			t.Fatalf("salt %q is not 16 bytes of hex: %v", saltHex, err)
		}

		valid, err := VerifyPassword(password, hash)
		if err != nil {
			t.Fatalf("VerifyPassword(correct password): %v", err)
		}
		if !valid {
			t.Fatalf("VerifyPassword(%q, own hash) = false", password)
		}

		wrong, err := VerifyPassword(password+"-wrong", hash)
		if err != nil {
			t.Fatalf("VerifyPassword(wrong password): %v", err)
		}
		if wrong {
			t.Fatalf("VerifyPassword accepted a wrong password for %q", password)
		}

		// Random salt: the same password hashes differently but still verifies.
		second, err := HashPassword(password)
		if err != nil {
			t.Fatalf("second HashPassword: %v", err)
		}
		if firstSalt, _, _ := strings.Cut(hash, "."); firstSalt == strings.SplitN(second, ".", 2)[0] {
			t.Fatalf("two hashes of %q share a salt; salt is not random", password)
		}
		okAgain, err := VerifyPassword(password, second)
		if err != nil || !okAgain {
			t.Fatalf("VerifyPassword against second hash = %v, %v", okAgain, err)
		}
	}
}

// TestCryptoVerifyPasswordMalformed pins malformed-input behaviour: errors, not
// panics, and not silent success.
func TestCryptoVerifyPasswordMalformed(t *testing.T) {
	valid, err := HashPassword("x")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}

	cases := []struct {
		name   string
		stored string
	}{
		{name: "empty", stored: ""},
		{name: "no separator", stored: "deadbeef"},
		{name: "empty hash segment", stored: "deadbeef."},
		{name: "empty salt segment", stored: ".deadbeef"},
		{name: "non-hex salt", stored: "zz.yy"},
		{name: "non-hex hash", stored: "00.zz"},
		{name: "digest too short", stored: "00112233445566778899aabbccddeeff.0011"},
		{name: "too many segments", stored: valid + ".extra"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ok, err := VerifyPassword("x", tc.stored)
			if err == nil {
				t.Fatalf("VerifyPassword(%q) = %v, nil; want an error", tc.stored, ok)
			}
			if ok {
				t.Fatalf("VerifyPassword(%q) reported success on a malformed hash", tc.stored)
			}
			if !errors.Is(err, ErrPasswordHashMalformed) {
				t.Fatalf("error = %v, want ErrPasswordHashMalformed", err)
			}
		})
	}
}

// Reopen an independently migrated SQLite database before checking the
// credentials, so this test also exercises startup idempotency without Node.
func TestCredentialsSurviveDatabaseReopen(t *testing.T) {
	cryptoSetTestEnv(t)
	path := filepath.Join(t.TempDir(), "reopen.db")
	ctx := t.Context()
	first := sessionTestDBAt(t, path)
	if err := db.SeedRoot(ctx, first, HashPassword); err != nil {
		t.Fatal(err)
	}
	before, err := db.New(first).GetRootUser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second := sessionTestDBAt(t, path)
	if err := db.SeedRoot(ctx, second, HashPassword); err != nil {
		t.Fatal(err)
	}
	after, err := db.New(second).GetRootUser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if before.ID != after.ID || !after.MustChangePassword || !after.PasswordHash.Valid || before.PasswordHash != after.PasswordHash {
		t.Fatal("root credentials or forced password change lost on restart")
	}
	for _, input := range []string{db.SeedRootPassword, db.SeedRootPassword + "!"} {
		ok, err := VerifyPassword(input, after.PasswordHash.String)
		if err != nil || ok != (input == db.SeedRootPassword) {
			t.Fatal("unexpected password verification after restart")
		}
	}
}
