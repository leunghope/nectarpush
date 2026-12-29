package lark

import (
	"testing"
)

// The vectors were produced by Node (v26.13.0) with the same expressions as
// apps/api/src/channels/lark/lark.adapter.ts:37-42:
//
//	node -e 'const c=require("crypto"); const secret="lark-secret"; const ts=1700000000;
//	         console.log(c.createHmac("sha256",`${ts}\n${secret}`).update("").digest("base64"))'
//
// Note the key/message split: Lark uses "<ts>\n<secret>" as the HMAC KEY and
// signs the empty string, i.e. the opposite of DingTalk. Getting that backwards
// produces a well-formed signature the upstream rejects (19021 "sign match
// fail"), which is why the full base64 string is pinned here and in the
// adapter's end-to-end body test.
func TestSignatureMatchesNode(t *testing.T) {
	tests := []struct {
		name     string
		secret   string
		seconds  int64
		expected string
	}{
		{
			name:     "reference vector",
			secret:   "lark-secret",
			seconds:  1700000000,
			expected: "3K5KZdokND8ZKOA4MeLzCyzrEdEQGLkyTnklgWvOFGY=",
		},
		{
			name:     "secret with base64 punctuation",
			secret:   "s3cr3t+/=",
			seconds:  1700000001,
			expected: "eV62JsVIkLO55EIM+p1wcfOTqcMznvk0nWUdAzEmo30=",
		},
		{
			// Same secret and instant as the DingTalk vector, deliberately: the
			// two algorithms share inputs here but must not share outputs.
			name:     "same inputs as ding produce a different signature",
			secret:   "SECtest123",
			seconds:  1700000000123,
			expected: "BNYCLPm7YTrHHkgcpZberVSGuLMme8y6YFyOhsc2frA=",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if actual := signature(test.secret, test.seconds); actual != test.expected {
				t.Fatalf("signature mismatch\n got: %s\nwant: %s", actual, test.expected)
			}
		})
	}
}

// TestSignatureIsNotDingTalk guards against a copy-paste port from the ding
// package: with secret "SECtest123" at t=1700000000123 the DingTalk scheme
// yields "evdVqagx..." while Lark yields "BNYCLPm...".
func TestSignatureIsNotDingTalk(t *testing.T) {
	const dingStyle = "evdVqagxBPBx5NCX3x+vYp1Vcj8mjZ96XVUN2WJ7jjc="
	if signature("SECtest123", 1700000000123) == dingStyle {
		t.Fatal("lark signature equals the dingtalk signature; the key/message split is swapped")
	}
}
