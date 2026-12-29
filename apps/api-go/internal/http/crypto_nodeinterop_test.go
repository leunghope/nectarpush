//go:build nodeinterop

package http

// Interoperability tests for crypto.go against the authoritative Node
// implementation.
//
// The Node side is the compiled artifact apps/api/dist/common/crypto.js
// (CommonJS, requires "node:crypto"); the file is required from a child
// `node -e` process exactly as the task's acceptance command does:
//
//	node -e "const c=require('apps/api/dist/common/crypto.js'); ..."
//
// Values cross the process boundary through environment variables
// (NP_INPUTS is a JSON document) so Chinese text, emoji and newlines need no
// shell quoting. The child process always gets the same ENCRYPTION_KEY /
// SESSION_SECRET as the Go test, overriding whatever the parent shell had.
//
// Every test name starts with TestCrypto so the acceptance command
//   go test -tags=nodeinterop ./internal/http -run 'TestCrypto' -v
// selects the whole file, including the interop cases.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/scrypt"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// ---------------------------------------------------------------------------
// Node child-process helpers
// ---------------------------------------------------------------------------

// Node snippets. Each one prints exactly one JSON document on stdout so the Go
// side can decode it. NP_CRYPTO_MODULE is injected by cryptoRunNode.
const (
	// encrypt every string in NP_INPUTS -> JSON array of ciphertexts.
	npNodeEncryptScript = `
const c = require(process.env.NP_CRYPTO_MODULE);
const inputs = JSON.parse(process.env.NP_INPUTS);
process.stdout.write(JSON.stringify(inputs.map((s) => c.encrypt(s))));
`

	// decrypt every string in NP_INPUTS -> JSON array, null for null results.
	npNodeDecryptScript = `
const c = require(process.env.NP_CRYPTO_MODULE);
const inputs = JSON.parse(process.env.NP_INPUTS);
process.stdout.write(JSON.stringify(inputs.map((s) => c.decrypt(s))));
`

	// NP_MODE=hash   input {password}          -> {hash}
	// NP_MODE=verify input {password, stored}  -> {ok}
	// NP_MODE=scrypt input {password, saltHex} -> {hex, n, r, p}
	npNodePasswordScript = `
const c = require(process.env.NP_CRYPTO_MODULE);
const nodeCrypto = require('node:crypto');
const input = JSON.parse(process.env.NP_INPUTS);
const mode = process.env.NP_MODE;
if (mode === 'hash') {
  process.stdout.write(JSON.stringify({ hash: c.hashPassword(input.password) }));
} else if (mode === 'verify') {
  process.stdout.write(JSON.stringify({ ok: c.verifyPassword(input.password, input.stored) }));
} else if (mode === 'scrypt') {
  const hex = nodeCrypto
    .scryptSync(input.password, Buffer.from(input.saltHex, 'hex'), 64)
    .toString('hex');
  process.stdout.write(JSON.stringify({ hex, n: 16384, r: 8, p: 1 }));
} else {
  throw new Error('unknown NP_MODE ' + mode);
}
`

	// NP_MODE=read  -> {stored, mustChangePassword} for User id 1.
	// NP_MODE=write -> set User id 1 passwordHash to hashPassword(NP_PASSWORD),
	//                  then read it back: {before:{...}, stored}.
	// Node v26.13.0 exposes node:sqlite without a flag (the baseline commands
	// in stage-2.md used --experimental-sqlite for older Node).
	npNodeSQLiteScript = `
const { DatabaseSync } = require('node:sqlite');
const c = require(process.env.NP_CRYPTO_MODULE);
const write = process.env.NP_MODE === 'write';
const db = new DatabaseSync(process.env.NP_DB, write ? {} : { readOnly: true });
try {
  const before = db
    .prepare('select id, username, passwordHash, mustChangePassword from "User" where id = 1')
    .get();
  if (!before) throw new Error('User id=1 not found in ' + process.env.NP_DB);
  if (!write) {
    process.stdout.write(
      JSON.stringify({ stored: before.passwordHash, mustChangePassword: before.mustChangePassword }),
    );
  } else {
    db.prepare('update "User" set passwordHash = ? where id = 1').run(
      c.hashPassword(process.env.NP_PASSWORD),
    );
    const after = db.prepare('select passwordHash from "User" where id = 1').get();
    process.stdout.write(JSON.stringify({ before, stored: after.passwordHash }));
  }
} finally {
  db.close();
}
`
)

func cryptoNodeModule(t *testing.T) string {
	t.Helper()
	module, err := filepath.Abs("../../../api/dist/common/crypto.js")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(module); errors.Is(err, os.ErrNotExist) {
		t.Fatal("Node module missing; build apps/api before running interoperability tests")
	} else if err != nil {
		t.Fatal(err)
	}
	return module
}

// cryptoNodeEnv builds a child environment without inherited ENCRYPTION_KEY /
// SESSION_SECRET / NP_* values, then injects the fixed test credentials and
// the provided overrides. Duplicate keys are avoided because execve duplicates
// are platform dependent.
func cryptoNodeEnv(module string, overrides map[string]string) []string {
	managed := map[string]bool{
		"ENCRYPTION_KEY":   true,
		"SESSION_SECRET":   true,
		"NP_CRYPTO_MODULE": true,
		"NP_INPUTS":        true,
		"NP_MODE":          true,
		"NP_PASSWORD":      true,
		"NP_SALT_HEX":      true,
		"NP_DB":            true,
	}
	for key := range overrides {
		managed[key] = true
	}

	env := make([]string, 0, len(os.Environ())+len(overrides)+3)
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if managed[key] {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "NP_CRYPTO_MODULE="+module)
	// Fixed test credentials are injected unless the caller overrides them;
	// an override may be the empty string to exercise the fallback chain.
	if _, ok := overrides["ENCRYPTION_KEY"]; !ok {
		env = append(env, "ENCRYPTION_KEY="+cryptoTestEncryptionKey)
	}
	if _, ok := overrides["SESSION_SECRET"]; !ok {
		env = append(env, "SESSION_SECRET="+cryptoTestSessionSecret)
	}
	for key, value := range overrides {
		env = append(env, key+"="+value)
	}
	return env
}

// cryptoRunNode runs `node -e <script>` with the compiled module path in
// NP_CRYPTO_MODULE and returns stdout. The explicit interop suite requires Node and a successful exit.
func cryptoRunNode(t *testing.T, script string, overrides map[string]string) []byte {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node binary not found: %v", err)
	}
	module := cryptoNodeModule(t)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, node, "-e", script)
	cmd.Env = cryptoNodeEnv(module, overrides)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("node -e failed: %v\n--- stdout ---\n%s\n--- stderr ---\n%s",
			err, stdout.String(), stderr.String())
	}
	if warning := strings.TrimSpace(stderr.String()); warning != "" {
		// e.g. node:sqlite ExperimentalWarning; keep it visible in -v output.
		t.Logf("node stderr: %s", warning)
	}
	return stdout.Bytes()
}

// cryptoJSON must only be used for values that always marshal.
func cryptoJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal node input: %v", err)
	}
	return string(encoded)
}

func cryptoUnmarshal[T any](t *testing.T, raw []byte) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("decode node output %q: %v", string(raw), err)
	}
	return value
}

// cryptoNodeEncrypt returns ciphertexts produced by Node's encrypt().
func cryptoNodeEncrypt(t *testing.T, plaintexts []string) []string {
	t.Helper()
	return cryptoNodeEncryptWith(t, plaintexts, nil)
}

// cryptoNodeEncryptWith encrypts with Node using the caller's env overrides.
func cryptoNodeEncryptWith(t *testing.T, plaintexts []string, overrides map[string]string) []string {
	t.Helper()
	env := map[string]string{"NP_INPUTS": cryptoJSON(t, plaintexts)}
	for key, value := range overrides {
		env[key] = value
	}
	return cryptoUnmarshal[[]string](t, cryptoRunNode(t, npNodeEncryptScript, env))
}

// cryptoNodeDecrypt returns Node decrypt() results; nil elements mean Node
// returned null (undecodable payload).
func cryptoNodeDecrypt(t *testing.T, ciphertexts []string) []*string {
	t.Helper()
	return cryptoNodeDecryptWith(t, ciphertexts, nil)
}

// cryptoNodeDecryptWith decrypts with Node using the caller's env overrides
// (e.g. an empty ENCRYPTION_KEY to exercise the SESSION_SECRET fallback).
func cryptoNodeDecryptWith(t *testing.T, ciphertexts []string, overrides map[string]string) []*string {
	t.Helper()
	env := map[string]string{"NP_INPUTS": cryptoJSON(t, ciphertexts)}
	for key, value := range overrides {
		env[key] = value
	}
	return cryptoUnmarshal[[]*string](t, cryptoRunNode(t, npNodeDecryptScript, env))
}

func cryptoNodeVerify(t *testing.T, password, stored string) bool {
	t.Helper()
	raw := cryptoRunNode(t, npNodePasswordScript, map[string]string{
		"NP_MODE":   "verify",
		"NP_INPUTS": cryptoJSON(t, map[string]string{"password": password, "stored": stored}),
	})
	return cryptoUnmarshal[struct {
		OK bool `json:"ok"`
	}](t, raw).OK
}

func cryptoNodeHash(t *testing.T, password string) string {
	t.Helper()
	raw := cryptoRunNode(t, npNodePasswordScript, map[string]string{
		"NP_MODE":   "hash",
		"NP_INPUTS": cryptoJSON(t, map[string]string{"password": password}),
	})
	return cryptoUnmarshal[struct {
		Hash string `json:"hash"`
	}](t, raw).Hash
}

func cryptoNodeScryptHex(t *testing.T, password, saltHex string) string {
	t.Helper()
	raw := cryptoRunNode(t, npNodePasswordScript, map[string]string{
		"NP_MODE":   "scrypt",
		"NP_INPUTS": cryptoJSON(t, map[string]string{"password": password, "saltHex": saltHex}),
	})
	return cryptoUnmarshal[struct {
		Hex string `json:"hex"`
	}](t, raw).Hex
}

// cryptoQuoteForLog renders a plaintext compactly: %q for short values and a
// size summary for long ones, so evidence logs stay readable.
func cryptoQuoteForLog(s string) string {
	if len(s) <= 80 {
		return fmt.Sprintf("%q", s)
	}
	return fmt.Sprintf("<%d bytes / %d runes>", len(s), utf8.RuneCountInString(s))
}

// cryptoTruncateForLog shortens long base64 ciphertexts in logs.
func cryptoTruncateForLog(s string) string {
	const max = 96
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

// ---------------------------------------------------------------------------
// Cross-language tests against apps/api/dist/common/crypto.js
// ---------------------------------------------------------------------------

// TestCryptoInteropEncryptGoToNode: Go encrypts, Node decrypts, plaintexts must
// match exactly (Chinese, emoji, newlines, long text).
func TestCryptoInteropEncryptGoToNode(t *testing.T) {
	cryptoSetTestEnv(t)

	plaintexts := []string{
		"interop 中文 😀🚀",
		"hello, world",
		"多行\n第二行\t制表符",
		"emoji 👨‍👩‍👧‍👦 ZWJ sequence",
		strings.Repeat("长文本-", 500),
	}

	ciphertexts := make([]string, len(plaintexts))
	for i, plaintext := range plaintexts {
		ct, err := Encrypt(plaintext)
		if err != nil {
			t.Fatalf("Go Encrypt(%q): %v", plaintext, err)
		}
		ciphertexts[i] = ct
	}

	decrypted := cryptoNodeDecrypt(t, ciphertexts)
	if len(decrypted) != len(plaintexts) {
		t.Fatalf("Node returned %d results for %d inputs", len(decrypted), len(plaintexts))
	}
	for i, plaintext := range plaintexts {
		if decrypted[i] == nil {
			t.Fatalf("Node decrypt returned null for Go ciphertext %q (plaintext %q)", ciphertexts[i], plaintext)
		}
		if *decrypted[i] != plaintext {
			t.Fatalf("Node decrypt mismatch: got %q, want %q (ciphertext %q)", *decrypted[i], plaintext, ciphertexts[i])
		}
		t.Logf("Go→Node ok: plaintext=%s ciphertext=%s", cryptoQuoteForLog(plaintext), cryptoTruncateForLog(ciphertexts[i]))
	}

	// Known Node limitation, recorded so nobody mistakes it for a Go bug:
	// encrypt("") ends with an empty base64 segment, and decrypt() treats the
	// empty segment as falsy, so Node returns null for its own empty payload.
	// Go round-trips "" correctly (see TestCryptoRoundTrip).
	emptyCiphertext, err := Encrypt("")
	if err != nil {
		t.Fatalf("Go Encrypt(\"\"): %v", err)
	}
	emptyResult := cryptoNodeDecrypt(t, []string{emptyCiphertext})
	if len(emptyResult) != 1 {
		t.Fatalf("Node returned %d results for the empty ciphertext", len(emptyResult))
	}
	if emptyResult[0] != nil {
		t.Fatalf("Node decrypt(Encrypt(\"\")) = %q; expected null (documented Node limitation)", *emptyResult[0])
	}
	t.Logf("Go→Node empty plaintext: Go ciphertext=%s, Node decrypt=null (documented divergence; Node cannot decrypt its own empty payload either)", emptyCiphertext)
}

// TestCryptoInteropEncryptNodeToGo: Node encrypts, Go decrypts, including the
// empty plaintext (Node can emit it; Go can read it) and a tamper case.
func TestCryptoInteropEncryptNodeToGo(t *testing.T) {
	cryptoSetTestEnv(t)

	plaintexts := []string{
		"node 加密 中文 😀",
		"hello from node",
		"tab\tand newline\n",
		"",
	}
	ciphertexts := cryptoNodeEncrypt(t, plaintexts)
	if len(ciphertexts) != len(plaintexts) {
		t.Fatalf("Node returned %d ciphertexts for %d inputs", len(ciphertexts), len(plaintexts))
	}

	for i, plaintext := range plaintexts {
		ct := ciphertexts[i]
		parts := strings.Split(ct, ".")
		if len(parts) != 3 {
			t.Fatalf("Node ciphertext %q has %d segments, want 3", ct, len(parts))
		}
		if iv := cryptoDecodeSegment(t, "iv", parts[0]); len(iv) != 12 {
			t.Fatalf("Node IV is %d bytes, want 12", len(iv))
		}
		if tag := cryptoDecodeSegment(t, "tag", parts[1]); len(tag) != 16 {
			t.Fatalf("Node tag is %d bytes, want 16", len(tag))
		}

		got, err := Decrypt(ct)
		if err != nil {
			t.Fatalf("Go Decrypt(Node ciphertext %q): %v", ct, err)
		}
		if got != plaintext {
			t.Fatalf("Go decrypt mismatch: got %q, want %q (ciphertext %q)", got, plaintext, ct)
		}
		t.Logf("Node→Go ok: plaintext=%s ciphertext=%s", cryptoQuoteForLog(plaintext), cryptoTruncateForLog(ct))
	}

	// A Node ciphertext with a flipped tag byte must fail authentication.
	first := strings.Split(ciphertexts[0], ".")
	tag := cryptoDecodeSegment(t, "tag", first[1])
	tag[0] ^= 0x01
	tampered := first[0] + "." + base64.StdEncoding.EncodeToString(tag) + "." + first[2]
	if _, err := Decrypt(tampered); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("tampered Node ciphertext error = %v, want ErrDecryptFailed", err)
	}
}

// TestCryptoInteropPasswordHash covers both directions of password hashing plus
// a byte-identity check of scrypt with Node's scryptSync defaults.
func TestCryptoInteropPasswordHash(t *testing.T) {
	cryptoSetTestEnv(t)

	// Direction 1: Node hashes -> Go verifies.
	nodeHash := cryptoNodeHash(t, "123456")
	if len(nodeHash) == 0 {
		t.Fatal("Node hashPassword returned an empty value")
	}
	ok, err := VerifyPassword("123456", nodeHash)
	if err != nil {
		t.Fatalf("Go VerifyPassword(Node hash): %v", err)
	}
	if !ok {
		t.Fatalf("Go rejected Node's hash of 123456: %q", nodeHash)
	}
	bad, err := VerifyPassword("1234567", nodeHash)
	if err != nil || bad {
		t.Fatalf("Go accepted a wrong password against Node hash: %v, %v", bad, err)
	}
	t.Logf("Node→Go password ok: node hash=%s… Go VerifyPassword(123456)=true", nodeHash[:32])

	// Direction 2: Go hashes -> Node verifies.
	goHash, err := HashPassword("Go 密码 😀")
	if err != nil {
		t.Fatalf("Go HashPassword: %v", err)
	}
	if !cryptoNodeVerify(t, "Go 密码 😀", goHash) {
		t.Fatalf("Node verifyPassword rejected Go's hash %q", goHash)
	}
	if cryptoNodeVerify(t, "wrong password", goHash) {
		t.Fatalf("Node verifyPassword accepted a wrong password against Go's hash")
	}
	t.Logf("Go→Node password ok: Go hash=%s… Node verifyPassword=true", goHash[:32])

	// Byte identity: given the same salt and password, Go's scrypt.Key and
	// Node's scryptSync must produce identical 64-byte digests. This proves the
	// N/r/p/keyLen parameters match exactly, independently of hash storage.
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		t.Fatalf("random salt: %v", err)
	}
	saltHex := hex.EncodeToString(salt)
	password := "byte-identity 中文 😀 123456"

	goDigest, err := scrypt.Key([]byte(password), salt, npScryptN, npScryptR, npScryptP, npPasswordKeyLen)
	if err != nil {
		t.Fatalf("Go scrypt: %v", err)
	}
	nodeDigestHex := cryptoNodeScryptHex(t, password, saltHex)
	if nodeDigestHex != hex.EncodeToString(goDigest) {
		t.Fatalf("scrypt byte mismatch\ngo  = %s\nnode= %s", hex.EncodeToString(goDigest), nodeDigestHex)
	}
	t.Logf("scrypt byte identity ok: salt=%s digest=%s…", saltHex, nodeDigestHex[:32])
}

// TestCryptoInteropBaselineDatabase checks both directions on the same
// migrated, test-owned SQLite file. No deployed user data is involved.
func TestCryptoInteropBaselineDatabase(t *testing.T) {
	cryptoSetTestEnv(t)
	path := filepath.Join(t.TempDir(), "interop.db")
	handle := sessionTestDBAt(t, path)
	ctx := t.Context()
	if err := db.SeedRoot(ctx, handle, HashPassword); err != nil {
		t.Fatal(err)
	}
	queries := db.New(handle)
	root, err := queries.GetRootUser(ctx)
	if err != nil {
		t.Fatal(err)
	}

	type storedRow struct {
		Stored             string `json:"stored"`
		MustChangePassword int    `json:"mustChangePassword"`
	}
	row := cryptoUnmarshal[storedRow](t, cryptoRunNode(t, npNodeSQLiteScript, map[string]string{
		"NP_DB": path, "NP_MODE": "read",
	}))
	if !root.PasswordHash.Valid || row.Stored != root.PasswordHash.String || row.MustChangePassword != 1 {
		t.Fatal("Node did not read the seeded Go row")
	}
	checkBoth := func(stored, password string) {
		t.Helper()
		salt, digest, ok := strings.Cut(stored, ".")
		if !ok || len(salt) != 32 || len(digest) != 128 {
			t.Fatal("unexpected password hash format")
		}
		for _, part := range []string{salt, digest} {
			if _, err := hex.DecodeString(part); err != nil {
				t.Fatal("invalid hex in stored hash")
			}
		}
		for _, input := range []string{password, password + "!"} {
			want := input == password
			goOK, err := VerifyPassword(input, stored)
			if err != nil || goOK != want || cryptoNodeVerify(t, input, stored) != want {
				t.Fatalf("password verification mismatch (want %t): %v", want, err)
			}
		}
	}
	checkBoth(row.Stored, db.SeedRootPassword)

	type writeResult struct {
		Before struct {
			PasswordHash string `json:"passwordHash"`
		} `json:"before"`
		Stored string `json:"stored"`
	}
	changed := db.SeedRootPassword + "-rotated"
	written := cryptoUnmarshal[writeResult](t, cryptoRunNode(t, npNodeSQLiteScript, map[string]string{
		"NP_DB": path, "NP_MODE": "write", "NP_PASSWORD": changed,
	}))
	updated, err := queries.GetRootUser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if written.Before.PasswordHash != row.Stored || !updated.PasswordHash.Valid ||
		updated.PasswordHash.String != written.Stored || written.Stored == row.Stored {
		t.Fatal("Go did not read the updated Node row")
	}
	checkBoth(updated.PasswordHash.String, changed)
}

// ---------------------------------------------------------------------------
// Cross-language master-key fallback
// ---------------------------------------------------------------------------

// TestCryptoInteropMasterKeyFallback proves the secret selection rule is the
// same on both sides. crypto.ts computes
//
//	const secret = process.env.ENCRYPTION_KEY || process.env.SESSION_SECRET || 'dev-secret'
//
// which is a JavaScript logical-OR chain (first non-empty value), NOT string
// concatenation. Some migration notes render it as "ENCRYPTION_KEY ||
// SESSION_SECRET || 'dev-secret'" and read it as a join; a Go port written
// that way would derive a completely different master key and silently fail to
// read every existing encrypted channel credential. These cases pin the rule.
func TestCryptoInteropMasterKeyFallback(t *testing.T) {
	cases := []struct {
		name          string
		encryptionKey string
		sessionSecret string
	}{
		{name: "empty ENCRYPTION_KEY falls back to SESSION_SECRET", encryptionKey: "", sessionSecret: "fallback-session-secret-中文-0123456789"},
		{name: "both empty falls back to dev-secret", encryptionKey: "", sessionSecret: ""},
	}

	// Case 1: ENCRYPTION_KEY empty, SESSION_SECRET set.
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ENCRYPTION_KEY", tc.encryptionKey)
			t.Setenv("SESSION_SECRET", tc.sessionSecret)
			overrides := map[string]string{
				"ENCRYPTION_KEY": tc.encryptionKey,
				"SESSION_SECRET": tc.sessionSecret,
			}

			expectedKey := tc.encryptionKey
			if expectedKey == "" {
				expectedKey = tc.sessionSecret
			}
			if expectedKey == "" {
				expectedKey = "dev-secret"
			}
			wantKey, err := scrypt.Key([]byte(expectedKey), []byte(npEncryptionSalt), npScryptN, npScryptR, npScryptP, npMasterKeyLen)
			if err != nil {
				t.Fatalf("scrypt expectation: %v", err)
			}
			gotKey, err := MasterKey()
			if err != nil {
				t.Fatalf("MasterKey(): %v", err)
			}
			if !bytes.Equal(gotKey, wantKey) {
				t.Fatalf("MasterKey() does not match scrypt(%q, salt) fallback expectation", expectedKey)
			}

			plaintext := "fallback interop 中文 😀 " + tc.name
			ciphertext, err := Encrypt(plaintext)
			if err != nil {
				t.Fatalf("Go Encrypt: %v", err)
			}
			decrypted := cryptoNodeDecryptWith(t, []string{ciphertext}, overrides)
			if decrypted[0] == nil {
				t.Fatalf("Node could not decrypt Go ciphertext under the same secret chain (ciphertext=%s)", cryptoTruncateForLog(ciphertext))
			}
			if *decrypted[0] != plaintext {
				t.Fatalf("Node plaintext = %q, want %q", *decrypted[0], plaintext)
			}

			nodeCiphertexts := cryptoNodeEncryptWith(t, []string{plaintext}, overrides)
			roundTripped, err := Decrypt(nodeCiphertexts[0])
			if err != nil {
				t.Fatalf("Go Decrypt(Node ciphertext): %v", err)
			}
			if roundTripped != plaintext {
				t.Fatalf("Go plaintext = %q, want %q", roundTripped, plaintext)
			}
			t.Logf("secret chain %q: Go<->Node ciphertext interop ok (ciphertext=%s)",
				expectedKey, cryptoTruncateForLog(ciphertext))
		})
	}

	// Case 2: mismatched secrets must never interoperate. This is a negative
	// control: it fails loudly if the key chain accidentally degrades to a
	// constant (e.g. if Go ignored the environment entirely).
	t.Run("mismatched secrets do not decrypt", func(t *testing.T) {
		t.Setenv("ENCRYPTION_KEY", "go-side-only-key")
		t.Setenv("SESSION_SECRET", "")
		ciphertext, err := Encrypt("must not cross keys")
		if err != nil {
			t.Fatalf("Go Encrypt: %v", err)
		}
		decrypted := cryptoNodeDecryptWith(t, []string{ciphertext}, map[string]string{
			"ENCRYPTION_KEY": "node-side-only-key",
			"SESSION_SECRET": "",
		})
		if decrypted[0] != nil {
			t.Fatalf("Node decrypted a ciphertext from a different master key: %q", *decrypted[0])
		}
		t.Logf("negative control ok: Node returned null for Go ciphertext under a different ENCRYPTION_KEY")
	})
}
