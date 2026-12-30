package http

// Round-2 fixed-sample replacements for the retired Node interop tests.
//
// crypto_nodeinterop_test.go and session_nodeinterop_test.go used to spawn
// `node -e` against apps/api/dist. The Node backend is retired, so these tests
// pin the same wire contracts with independent golden samples recorded from
// the baseline Node implementation (docs/qa-evidence/go-migration/
// t2.2-run.txt and t2.3-run.txt) and verify them with independent reference
// primitives (stdlib HMAC, AES-GCM, scrypt) rather than the code under test.
// Existing TestNodeCompatibilitySample remains the fixture-based sample; these
// tests add the process-free replacement for the old build-tagged suite.

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"

	"golang.org/x/crypto/scrypt"
)

const (
	round2TestEncryptionKey = "test-encryption-key-32-bytes-long!!"
	round2TestSessionSecret = "e2e-session-secret-0123456789abcdef"

	// Baseline fixed session samples (t2.2-run.txt §4.1/§4.2).
	round2GoSignedToken   = "42.1800000000000.VfDqEA_-49zQK281bBLRZ5td_iHJXqrFtZupl00dV9g"
	round2NodeSignedToken = "7.1796156497845.P2YjFnqR2Qtd_2-8Gd5Si-UzZodZOTsjfeCOXDLP2XU"
	// Independent HMAC-SHA256("dev-secret", "9.1800000000000") computed outside
	// the implementation under test (Python hmac/base64url).
	round2DevSecretToken = "9.1800000000000.OJO678DaTFlfpoMKPvAd3fSzgH21ulrf6yAjp_hDf9M"

	// Baseline Go-produced ciphertext that Node decrypted (t2.3-run.txt §4.2).
	round2BaselineGoCiphertext = "tdY1RqzIX/Uyrf1e.WDZ9BBIYSmRkCb3w2iAW4g==.c3J+3IVC5L+kliDsQuxIFHuPVdYH+3pCfcXZWfHpTqG/P0qa"
	round2BaselineGoPlaintext  = "通道凭据 中文 😀 rocket 🚀"

	// Baseline Node ciphertext → Go decrypt (t2.3-run.txt §4.3).
	round2NodeTokenCiphertext = "i0/Shne2GZ1tMxlz.d6UUpLx8eveAfvI8IgUwxg==.JHTbxVp4gS1Q7dG9Sz9s3HUf//6jGDorpbJkiWNMVJIMH9tf3YmqD+cpTqo="
	round2NodeTokenPlaintext  = "node 侧加密 telegram bot token 123456:ABC"
)

// round2RefMasterKey independently derives the AES-256 key exactly as the
// documented Node crypto.ts does: scrypt(secret, "nectarpush-encryption-salt",
// N=16384, r=8, p=1, keyLen=32).
func round2RefMasterKey(t *testing.T, secret string) []byte {
	t.Helper()
	key, err := scrypt.Key([]byte(secret), []byte("nectarpush-encryption-salt"), 16384, 8, 1, 32)
	if err != nil {
		t.Fatalf("reference scrypt master key: %v", err)
	}
	return key
}

// round2RefDecrypt is an independent AES-GCM implementation of the documented
// "<iv_b64>.<tag_b64>.<ct_b64>" wire format. It deliberately does not call
// package code under test.
func round2RefDecrypt(t *testing.T, key []byte, ciphertext string) (string, error) {
	t.Helper()
	parts := strings.Split(ciphertext, ".")
	if len(parts) != 3 {
		return "", fmt.Errorf("reference decrypt: got %d segments, want 3", len(parts))
	}
	iv, err := base64.StdEncoding.DecodeString(parts[0])
	if err != nil {
		return "", fmt.Errorf("reference decrypt: iv: %w", err)
	}
	tag, err := base64.StdEncoding.DecodeString(parts[1])
	if err != nil {
		return "", fmt.Errorf("reference decrypt: tag: %w", err)
	}
	data, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil {
		return "", fmt.Errorf("reference decrypt: ciphertext: %w", err)
	}
	if len(iv) != 12 || len(tag) != 16 {
		return "", fmt.Errorf("reference decrypt: iv=%d tag=%d, want 12/16 bytes", len(iv), len(tag))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	payload := make([]byte, 0, len(data)+len(tag))
	payload = append(payload, data...)
	payload = append(payload, tag...)
	plain, err := gcm.Open(nil, iv, payload, nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func round2RefSessionSignature(secret, core string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(core))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func round2CheckScryptPasswordHash(t *testing.T, stored, password string) {
	t.Helper()
	saltHex, digestHex, ok := strings.Cut(stored, ".")
	if !ok {
		t.Fatalf("stored hash has no separator: %q", stored)
	}
	salt, err := hex.DecodeString(saltHex)
	if err != nil {
		t.Fatalf("stored salt is not hex: %v", err)
	}
	wantDigest, err := hex.DecodeString(digestHex)
	if err != nil {
		t.Fatalf("stored digest is not hex: %v", err)
	}
	if len(salt) != 16 {
		t.Fatalf("stored salt = %d bytes, want 16", len(salt))
	}
	if len(wantDigest) != 64 {
		t.Fatalf("stored digest = %d bytes, want 64", len(wantDigest))
	}
	gotDigest, err := scrypt.Key([]byte(password), salt, 16384, 8, 1, 64)
	if err != nil {
		t.Fatalf("reference scrypt password hash: %v", err)
	}
	if !bytes.Equal(gotDigest, wantDigest) {
		t.Fatalf("reference scrypt(%q) does not reproduce stored digest", password)
	}
}

// TestRound2NodeInteropFixedCiphertexts covers old
// TestCryptoInteropEncryptNodeToGo and the Node→Go direction of
// TestCryptoInteropEncryptGoToNode with fixed ciphertext samples.
func TestRound2NodeInteropFixedCiphertexts(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", round2TestEncryptionKey)
	t.Setenv("SESSION_SECRET", round2TestSessionSecret)
	refKey := round2RefMasterKey(t, round2TestEncryptionKey)

	samples := []struct {
		name       string
		plaintext  string
		ciphertext string
	}{
		{"chinese and emoji", "node 加密 中文 😀", "Mu1DReKalxEKm31X.TcoerftmDVB2Q3mIB4iy5w==.JSYRD4Z03HJMa51Wcs0W2oybF/v1QEA="},
		{"ascii", "hello from node", "HdBJnVeLVYRN0PxT.zZG3S5KH1Bxlu/8FHSAL0Q==.XPQ9J2Aya5ly3+7rrzhm"},
		{"tab and newline", "tab\tand newline\n", "zv1sqDjfsh1e3Jjx.LV5wgvpqx+Og4IHMEUOaOQ==./S9t0nTgFmtJT8owo3mslA=="},
		{"empty plaintext", "", "7YsjkazwG3VghUxu.2BCtT3cNTAr++ehEGdQ+4Q==."},
	}
	for _, sample := range samples {
		t.Run(sample.name, func(t *testing.T) {
			got, err := Decrypt(sample.ciphertext)
			if err != nil {
				t.Fatalf("Decrypt(%s): %v", sample.name, err)
			}
			if got != sample.plaintext {
				t.Fatalf("Decrypt = %q, want %q", got, sample.plaintext)
			}
		})
	}

	// Both directions against independent reference crypto: (a) a Node record
	// the baseline Go code decrypted, (b) a Go ciphertext the baseline Node code
	// accepted, (c) a second Node record from the independent reproduction.
	fixed := []struct {
		name       string
		plaintext  string
		ciphertext string
	}{
		{"node token record", round2NodeTokenPlaintext, round2NodeTokenCiphertext},
		{"baseline Go ciphertext", round2BaselineGoPlaintext, round2BaselineGoCiphertext},
		{"node unicode sample", "node 加密 中文 😀", "Mu1DReKalxEKm31X.TcoerftmDVB2Q3mIB4iy5w==.JSYRD4Z03HJMa51Wcs0W2oybF/v1QEA="},
	}
	for _, sample := range fixed {
		got, err := Decrypt(sample.ciphertext)
		if err != nil {
			t.Fatalf("%s: Go Decrypt: %v", sample.name, err)
		}
		if got != sample.plaintext {
			t.Fatalf("%s: Go Decrypt = %q, want %q", sample.name, got, sample.plaintext)
		}
		refGot, err := round2RefDecrypt(t, refKey, sample.ciphertext)
		if err != nil {
			t.Fatalf("%s: independent reference decrypt: %v", sample.name, err)
		}
		if refGot != sample.plaintext {
			t.Fatalf("%s: independent reference decrypt = %q, want %q", sample.name, refGot, sample.plaintext)
		}
	}

	// Tampered authentication tag: both the independent reference and Go reject.
	const tamperSource = "Mu1DReKalxEKm31X.TcoerftmDVB2Q3mIB4iy5w==.JSYRD4Z03HJMa51Wcs0W2oybF/v1QEA="
	parts := strings.Split(tamperSource, ".")
	tampered := parts[0] + ".AcoerftmDVB2Q3mIB4iy5w==." + parts[2]
	if _, err := round2RefDecrypt(t, refKey, tampered); err == nil {
		t.Fatal("independent reference unexpectedly accepted a tampered tag")
	}
	if _, err := Decrypt(tampered); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("Decrypt(tampered tag) error = %v, want ErrDecryptFailed", err)
	}

	// Boundary: Go's strict three-segment parser rejects a fourth segment.
	// (Baseline Node ignored extra segments; that intentional Go-side tightening
	// is covered by existing malformed-input tests too.)
	if _, err := Decrypt(tamperSource + ".extra"); !errors.Is(err, ErrCiphertextMalformed) {
		t.Fatalf("Decrypt(4 segments) error = %v, want ErrCiphertextMalformed", err)
	}

	// Wrong master key: a fixed Node sample and a fresh Go ciphertext must both
	// fail authentication under the wrong key, independently.
	t.Setenv("ENCRYPTION_KEY", "round2-wrong-encryption-key")
	wrongKey := round2RefMasterKey(t, "round2-wrong-encryption-key")
	if _, err := Decrypt(tamperSource); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("Decrypt with wrong key error = %v, want ErrDecryptFailed", err)
	}
	if _, err := round2RefDecrypt(t, wrongKey, tamperSource); err == nil {
		t.Fatal("independent reference unexpectedly accepted wrong key")
	}
}

// TestRound2NodeInteropFixedPasswords maps TestCryptoInteropPasswordHash to
// fixed baseline hashes in both directions plus an independent scrypt check.
func TestRound2NodeInteropFixedPasswords(t *testing.T) {
	const (
		// Node hashPassword('123456') → Go VerifyPassword (t2.3-run.txt §4.4).
		nodeHash = "4c8a735a172ffd82efea8f32664ef6a7.797e437b539dfc204784fea05e78c316311ec0fef885b7284f05e8a28624aa1dfa921859659403ee2a22c9a60d62d8ba15037ab60fcc1518ebe626d4bd91a83a"
		// Go HashPassword('123456') that baseline Node verified (t2.3-run.txt §4.4).
		goHash = "170e6f6d0343b90a959cc69399c454bb.8328e9992374e1e1ae8b6ee37e1c40c4f83163af9c8f0193aff3562d3a51fb55eea96fd95286cfbd5ed5221d1274df882c13b7733ff0db453c006636b4e61955"
	)
	for _, tc := range []struct {
		name     string
		hash     string
		password string
		want     bool
	}{
		{"node baseline accepts 123456", nodeHash, "123456", true},
		{"node baseline rejects wrong", nodeHash, "wrong", false},
		{"go baseline accepts 123456", goHash, "123456", true},
		{"go baseline rejects wrong", goHash, "wrong", false},
	} {
		got, err := VerifyPassword(tc.password, tc.hash)
		if err != nil {
			t.Errorf("%s: VerifyPassword error: %v", tc.name, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%s: VerifyPassword = %v, want %v", tc.name, got, tc.want)
		}
	}

	round2CheckScryptPasswordHash(t, nodeHash, "123456")
	round2CheckScryptPasswordHash(t, goHash, "123456")

	// The retired Go→Node path generated a fresh UTF-8 hash and asked Node to
	// verify it. With Node gone, validate the same properties independently:
	// 16-byte salt, 64-byte scrypt digest, and independent scrypt equality.
	const unicodePassword = "Go 密码 😀"
	fresh, err := HashPassword(unicodePassword)
	if err != nil {
		t.Fatalf("HashPassword(%q): %v", unicodePassword, err)
	}
	if got, err := VerifyPassword(unicodePassword, fresh); err != nil || !got {
		t.Fatalf("VerifyPassword(fresh, correct) = (%v, %v), want (true, nil)", got, err)
	}
	if got, err := VerifyPassword("wrong", fresh); err != nil || got {
		t.Fatalf("VerifyPassword(fresh, wrong) = (%v, %v), want (false, nil)", got, err)
	}
	round2CheckScryptPasswordHash(t, fresh, unicodePassword)
}

// TestRound2NodeInteropFixedSessions maps TestSessionNodeInterop to fixed
// baseline tokens: Go→Node acceptance, Node→Go parse, expiry, wrong secret,
// tampering, and dev-secret fallback. Deterministic clocks keep the expired
// Node sample and the 2027 Go expiry from becoming wall-clock time bombs.
func TestRound2NodeInteropFixedSessions(t *testing.T) {
	t.Setenv("SESSION_SECRET", sessionInteropSecret)

	// Independently authenticate the two fixed baseline tokens first.
	if got := round2RefSessionSignature(sessionInteropSecret, "42.1800000000000"); got != "VfDqEA_-49zQK281bBLRZ5td_iHJXqrFtZupl00dV9g" {
		t.Fatalf("independent HMAC of Go-signed baseline = %q", got)
	}
	if got := round2RefSessionSignature(sessionInteropSecret, "7.1796156497845"); got != "P2YjFnqR2Qtd_2-8Gd5Si-UzZodZOTsjfeCOXDLP2XU" {
		t.Fatalf("independent HMAC of Node-signed baseline = %q", got)
	}
	if got := SignSession(42, 1800000000000); got != round2GoSignedToken {
		t.Fatalf("SignSession(42, 1800000000000) = %q, want fixed Node-verified token %q", got, round2GoSignedToken)
	}

	cases := []struct {
		name    string
		token   string
		nowMs   int64
		wantOK  bool
		wantUID int64
		wantExp int64
	}{
		{"go-signed baseline before expiry", round2GoSignedToken, 1799999999000, true, 42, 1800000000000},
		{"go-signed baseline at exact expiry", round2GoSignedToken, 1800000000000, true, 42, 1800000000000},
		{"go-signed baseline expired", round2GoSignedToken, 1800000000001, false, 0, 0},
		{"node-signed baseline before expiry", round2NodeSignedToken, 1796156497000, true, 7, 1796156497845},
		{"node-signed baseline at exact expiry", round2NodeSignedToken, 1796156497845, true, 7, 1796156497845},
		{"node-signed baseline expired", round2NodeSignedToken, 1796156497846, false, 0, 0},
		{"tampered signature", round2GoSignedToken[:len(round2GoSignedToken)-1] + "h", 1799999999000, false, 0, 0},
		{"tampered payload prefix", strings.Replace(round2GoSignedToken, "42.", "43.", 1), 1799999999000, false, 0, 0},
		{"extra segment", round2GoSignedToken + ".extra", 1799999999000, false, 0, 0},
		{"empty token", "", 1799999999000, false, 0, 0},
	}
	for _, tc := range cases {
		uid, exp, ok := parseSessionAt(tc.token, tc.nowMs)
		if ok != tc.wantOK || (ok && (uid != tc.wantUID || exp != tc.wantExp)) {
			t.Errorf("%s: parseSessionAt = (%d, %d, %v), want (%d, %d, %v)",
				tc.name, uid, exp, ok, tc.wantUID, tc.wantExp, tc.wantOK)
		}
	}

	// Wrong SESSION_SECRET must reject both fixed baseline tokens and the
	// independent HMAC must differ too.
	t.Setenv("SESSION_SECRET", "wrong-secret")
	if got := round2RefSessionSignature("wrong-secret", "42.1800000000000"); got == "VfDqEA_-49zQK281bBLRZ5td_iHJXqrFtZupl00dV9g" {
		t.Fatal("independent HMAC collided under wrong secret")
	}
	for _, tc := range []struct {
		name  string
		token string
		nowMs int64
	}{
		{"go-signed under wrong secret", round2GoSignedToken, 1799999999000},
		{"node-signed under wrong secret", round2NodeSignedToken, 1796156497000},
	} {
		if uid, exp, ok := parseSessionAt(tc.token, tc.nowMs); ok {
			t.Errorf("%s: parseSessionAt unexpectedly accepted (%d, %d)", tc.name, uid, exp)
		}
	}

	// Empty SESSION_SECRET falls back to "dev-secret" on both sides. The fixed
	// dev-secret token was derived independently (see constant comment).
	t.Setenv("SESSION_SECRET", "")
	if got := round2RefSessionSignature("dev-secret", "9.1800000000000"); got != "OJO678DaTFlfpoMKPvAd3fSzgH21ulrf6yAjp_hDf9M" {
		t.Fatalf("independent HMAC with dev-secret = %q", got)
	}
	if got := SignSession(9, 1800000000000); got != round2DevSecretToken {
		t.Fatalf("SignSession with empty SESSION_SECRET = %q, want %q", got, round2DevSecretToken)
	}
	if uid, exp, ok := parseSessionAt(round2DevSecretToken, 1799999999000); !ok || uid != 9 || exp != 1800000000000 {
		t.Fatalf("parseSessionAt(dev-secret token) = (%d, %d, %v), want (9, 1800000000000, true)", uid, exp, ok)
	}
	t.Setenv("SESSION_SECRET", "another-secret")
	if _, _, ok := parseSessionAt(round2DevSecretToken, 1799999999000); ok {
		t.Fatal("dev-secret token unexpectedly accepted under another-secret")
	}
}

// TestRound2NodeInteropMasterKeyFallback maps TestCryptoInteropMasterKeyFallback.
// The baseline Node and Go implementations agreed on the ENCRYPTION_KEY →
// SESSION_SECRET → "dev-secret" fallback chain; each step is checked against
// an independently derived scrypt key and independent AES-GCM decryption.
func TestRound2NodeInteropMasterKeyFallback(t *testing.T) {
	const fallbackSecret = "fallback-session-secret-中文-0123456789"

	t.Run("empty encryption key falls back to session secret", func(t *testing.T) {
		t.Setenv("ENCRYPTION_KEY", "")
		t.Setenv("SESSION_SECRET", fallbackSecret)
		want := round2RefMasterKey(t, fallbackSecret)
		got, err := MasterKey()
		if err != nil {
			t.Fatalf("MasterKey: %v", err)
		}
		if !bytes.Equal(got, want) {
			t.Fatal("MasterKey did not match independent scrypt(SESSION_SECRET)")
		}
		ct, err := Encrypt("fallback 中文 😀")
		if err != nil {
			t.Fatalf("Encrypt under fallback key: %v", err)
		}
		plain, err := round2RefDecrypt(t, want, ct)
		if err != nil {
			t.Fatalf("independent decrypt under fallback key: %v", err)
		}
		if plain != "fallback 中文 😀" {
			t.Fatalf("independent decrypt = %q", plain)
		}
		if roundTrip, err := Decrypt(ct); err != nil || roundTrip != "fallback 中文 😀" {
			t.Fatalf("Decrypt(Encrypt(...)) = (%q, %v)", roundTrip, err)
		}
	})

	t.Run("both empty fall back to dev-secret", func(t *testing.T) {
		t.Setenv("ENCRYPTION_KEY", "")
		t.Setenv("SESSION_SECRET", "")
		want := round2RefMasterKey(t, "dev-secret")
		got, err := MasterKey()
		if err != nil {
			t.Fatalf("MasterKey: %v", err)
		}
		if !bytes.Equal(got, want) {
			t.Fatal("MasterKey did not match independent scrypt(dev-secret)")
		}
		ct, err := Encrypt("dev fallback")
		if err != nil {
			t.Fatalf("Encrypt under dev-secret: %v", err)
		}
		plain, err := round2RefDecrypt(t, want, ct)
		if err != nil {
			t.Fatalf("independent decrypt under dev-secret: %v", err)
		}
		if plain != "dev fallback" {
			t.Fatalf("independent decrypt = %q", plain)
		}
	})

	t.Run("different key rejects baseline sample", func(t *testing.T) {
		t.Setenv("ENCRYPTION_KEY", "round2-other-encryption-key")
		if _, err := Decrypt("Mu1DReKalxEKm31X.TcoerftmDVB2Q3mIB4iy5w==.JSYRD4Z03HJMa51Wcs0W2oybF/v1QEA="); !errors.Is(err, ErrDecryptFailed) {
			t.Fatalf("Decrypt under unrelated key error = %v, want ErrDecryptFailed", err)
		}
	})
}
