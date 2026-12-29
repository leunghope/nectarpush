//go:build nodeinterop

package http

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Node interop
// ---------------------------------------------------------------------------

// TestSessionNodeInterop proves the Go and Node session formats are mutually
// verifiable with a fixed SESSION_SECRET:
//
//  1. Go signs → Node verifySession accepts, same userId/exp.
//  2. Node signs → Go ParseSession accepts, same userId/exp.
//  3. A different secret on the Node side rejects the Go value (the key is the
//     only shared input; nothing is scrypt-derived).
//  4. Both sides fall back to 'dev-secret' when SESSION_SECRET is unset/empty
//     (the `||` in crypto.ts:110-113, not string concatenation).
//  5. Node signs an already-expired session → Go rejects it.
func TestSessionNodeInterop(t *testing.T) {
	t.Setenv("SESSION_SECRET", sessionInteropSecret)

	const (
		userID = int64(42)
		expMs  = int64(1800000000000) // 2027-01-15T08:00:00Z, safely in the future
	)

	t.Run("Go sign -> Node verify", func(t *testing.T) {
		value := SignSession(userID, expMs)
		if got := strings.Split(value, "."); len(got) != 3 {
			t.Fatalf("SignSession produced %d segments, want 3: %q", len(got), value)
		}

		script := `
const c = require(process.env.NP_CRYPTO_MODULE);
const input = JSON.parse(process.env.NP_INPUTS);
process.stdout.write(JSON.stringify(c.verifySession(input.value)));
`
		raw := cryptoRunNode(t, script, map[string]string{
			"NP_INPUTS":      cryptoJSON(t, map[string]string{"value": value}),
			"SESSION_SECRET": sessionInteropSecret,
		})
		t.Logf("Go signed: %s", value)
		t.Logf("Node verifySession: %s", raw)
		var got *struct {
			UserID int64   `json:"userId"`
			Exp    float64 `json:"exp"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("decode node verify output %q: %v", raw, err)
		}
		if got == nil {
			t.Fatalf("Node verifySession rejected Go signature %q", value)
		}
		if got.UserID != userID {
			t.Errorf("userId = %d, want %d", got.UserID, userID)
		}
		if int64(got.Exp) != expMs {
			t.Errorf("exp = %.0f, want %d", got.Exp, expMs)
		}
	})

	t.Run("Node sign -> Go parse", func(t *testing.T) {
		script := `
const c = require(process.env.NP_CRYPTO_MODULE);
const value = c.signSession(7, 604800000);
process.stdout.write(JSON.stringify({value, verified: c.verifySession(value)}));
`
		raw := cryptoRunNode(t, script, map[string]string{
			"SESSION_SECRET": sessionInteropSecret,
		})
		var out struct {
			Value    string `json:"value"`
			Verified *struct {
				UserID int64   `json:"userId"`
				Exp    float64 `json:"exp"`
			} `json:"verified"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode node sign output %q: %v", raw, err)
		}
		if out.Verified == nil {
			t.Fatal("Node could not verify its own signature")
		}
		id, exp, ok := ParseSession(out.Value)
		if !ok {
			t.Fatalf("ParseSession rejected Node value %q", out.Value)
		}
		if id != out.Verified.UserID {
			t.Errorf("userID = %d, want %d", id, out.Verified.UserID)
		}
		if exp != int64(out.Verified.Exp) {
			t.Errorf("exp = %d, want %.0f", exp, out.Verified.Exp)
		}
		if exp <= time.Now().UnixMilli() {
			t.Errorf("exp %d is not in the future", exp)
		}
		t.Logf("Node signed: %s", out.Value)
		t.Logf("Go ParseSession: userID=%d expMs=%d ok=%v", id, exp, ok)
	})

	t.Run("different secret rejects", func(t *testing.T) {
		value := SignSession(userID, expMs)
		script := `
const c = require(process.env.NP_CRYPTO_MODULE);
const input = JSON.parse(process.env.NP_INPUTS);
process.stdout.write(JSON.stringify({verified: c.verifySession(input.value)}));
`
		raw := cryptoRunNode(t, script, map[string]string{
			"NP_INPUTS":      cryptoJSON(t, map[string]string{"value": value}),
			"SESSION_SECRET": "another-secret",
		})
		var out struct {
			Verified any `json:"verified"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode node output %q: %v", raw, err)
		}
		if out.Verified != nil {
			t.Fatalf("Node accepted a signature made with a different SESSION_SECRET: %v", out.Verified)
		}
	})

	t.Run("dev-secret fallback both sides", func(t *testing.T) {
		t.Setenv("SESSION_SECRET", "") // runtime reads the env at call time
		value := SignSession(9, expMs)

		script := `
const c = require(process.env.NP_CRYPTO_MODULE);
const input = JSON.parse(process.env.NP_INPUTS);
process.stdout.write(JSON.stringify({verified: c.verifySession(input.value)}));
`
		raw := cryptoRunNode(t, script, map[string]string{
			"NP_INPUTS":      cryptoJSON(t, map[string]string{"value": value}),
			"SESSION_SECRET": "", // Node's `|| 'dev-secret'` applies too
		})
		var out struct {
			Verified *struct {
				UserID int64 `json:"userId"`
			} `json:"verified"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode node output %q: %v", raw, err)
		}
		if out.Verified == nil || out.Verified.UserID != 9 {
			t.Fatalf("dev-secret fallback mismatch, node verified=%+v", out.Verified)
		}
	})

	t.Run("Node expired value rejected by Go", func(t *testing.T) {
		script := `
const c = require(process.env.NP_CRYPTO_MODULE);
process.stdout.write(JSON.stringify({value: c.signSession(7, -1000)}));
`
		raw := cryptoRunNode(t, script, map[string]string{
			"SESSION_SECRET": sessionInteropSecret,
		})
		var out struct {
			Value string `json:"value"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode node output %q: %v", raw, err)
		}
		if _, _, ok := ParseSession(out.Value); ok {
			t.Fatalf("ParseSession accepted an expired Node session %q", out.Value)
		}
	})
}
