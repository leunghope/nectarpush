package ding

import (
	"testing"
)

// The vectors below were produced by Node (v26.13.0) running the same
// expressions as apps/api/src/channels/ding/ding.adapter.ts:53-58:
//
//	node -e 'const c=require("crypto"); const s="SECtest123"; const ts=1700000000123;
//	         console.log(c.createHmac("sha256",s).update(`${ts}\n${s}`).digest("base64"))'
//
// They are the hard oracle for this package: if Go and Node disagree on a
// single byte the upstream rejects the request with errcode 310000 ("sign not
// match"), so the comparison is done on the full signed URL, not just a hash.
func TestSignedURLMatchesNode(t *testing.T) {
	tests := []struct {
		name     string
		webhook  string
		secret   string
		millis   int64
		expected string
	}{
		{
			name:    "existing query string uses ampersand",
			webhook: "https://oapi.dingtalk.com/robot/send?access_token=abc",
			secret:  "SECtest123",
			millis:  1700000000123,
			// Node: encodeURIComponent("evdVqagxBPBx5NCX3x+vYp1Vcj8mjZ96XVUN2WJ7jjc=")
			expected: "https://oapi.dingtalk.com/robot/send?access_token=abc&timestamp=1700000000123&sign=evdVqagxBPBx5NCX3x%2BvYp1Vcj8mjZ96XVUN2WJ7jjc%3D",
		},
		{
			name:     "no query string uses question mark",
			webhook:  "https://oapi.dingtalk.com/robot/send",
			secret:   "s3cr3t+/=",
			millis:   1700000000999,
			expected: "https://oapi.dingtalk.com/robot/send?timestamp=1700000000999&sign=o%2BHE%2FeZ%2FiZ21rgmY41PEiV6xrwWGTKkUoPGwM2dHLAA%3D",
		},
		{
			name:     "empty secret helper output (adapter skips signing entirely)",
			webhook:  "https://example.com/hook",
			secret:   "",
			millis:   1700000000000,
			expected: "https://example.com/hook?timestamp=1700000000000&sign=wQEehkxzIwBWYeCJy%2BICeNfgZqNPmpFiMFDT6Qxm81Y%3D",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if actual := signedURL(test.webhook, test.secret, test.millis); actual != test.expected {
				t.Fatalf("signedURL mismatch\n got: %s\nwant: %s", actual, test.expected)
			}
		})
	}
}

// TestEncodeURIComponentMatchesNode pins the JS semantics the DingTalk signature
// depends on. Go's url.QueryEscape is not a substitute: it escapes !*'() and
// renders a space as '+', so a body signed through it would not verify.
func TestEncodeURIComponentMatchesNode(t *testing.T) {
	tests := []struct{ input, expected string }{
		{"evdVqagxBPBx5NCX3x+vYp1Vcj8mjZ96XVUN2WJ7jjc=", "evdVqagxBPBx5NCX3x%2BvYp1Vcj8mjZ96XVUN2WJ7jjc%3D"},
		{"a b", "a%20b"},
		{"中文", "%E4%B8%AD%E6%96%87"},
		{"+/=", "%2B%2F%3D"},
		{"!*'()~", "!*'()~"},
		{"-._", "-._"},
		{"AZaz09", "AZaz09"},
		{"😀", "%F0%9F%98%80"},
		{"%", "%25"},
		{"#", "%23"},
		{"&", "%26"},
		{"?", "%3F"},
		{"a/b?c=d&e", "a%2Fb%3Fc%3Dd%26e"},
		{"", ""},
	}
	for _, test := range tests {
		if actual := encodeURIComponent(test.input); actual != test.expected {
			t.Errorf("encodeURIComponent(%q) = %q, want %q", test.input, actual, test.expected)
		}
	}
}

// TestFullwidthDigitsAndUnicodeGoThroughUTF8Bytes guards the byte-wise encoder:
// a rune-oriented encoder (range over string) would emit one %XX per rune.
func TestFullwidthDigitsAndUnicodeGoThroughUTF8Bytes(t *testing.T) {
	if actual, expected := encodeURIComponent("１"), "%EF%BC%91"; actual != expected {
		t.Fatalf("encodeURIComponent(\"１\") = %q, want %q", actual, expected)
	}
}
