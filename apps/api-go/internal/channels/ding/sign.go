package ding

// URL signing, ported byte-for-byte from
// apps/api/src/channels/ding/ding.adapter.ts:53-58:
//
//	private signedUrl(url: string, secret: string): string {
//	  const ts = Date.now();
//	  const sign = createHmac('sha256', secret).update(`${ts}\n${secret}`).digest('base64');
//	  const sep = url.includes('?') ? '&' : '?';
//	  return `${url}${sep}timestamp=${ts}&sign=${encodeURIComponent(sign)}`;
//	}
//
// Three details decide whether the upstream accepts the request:
//
//   - the HMAC *key* is the secret and the signed *message* is "<ts>\n<secret>"
//     (the natural reading — secret as key — is correct for DingTalk, but the
//     opposite holds for Lark; see ../lark/sign.go),
//   - ts is Date.now(), i.e. milliseconds,
//   - the base64 digest is percent-encoded with JavaScript's
//     encodeURIComponent, which is NOT Go's url.QueryEscape: JS leaves
//     !'()*-._~ alone, Go escapes !*'(); and JS renders a space as %20 while
//     QueryEscape renders it as +. The signature alphabet is
//     [A-Za-z0-9+/=], where both encoders agree, but the helper below copies
//     the JS rule exactly so this never becomes a silent divergence when the
//     input changes. TestEncodeURIComponentMatchesNode pins it against Node
//     output.

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"strconv"
	"strings"
)

// signedURL returns the webhook URL with timestamp/sign appended, exactly the
// string Node hands to fetch.
func signedURL(webhookURL, secret string, timestampMillis int64) string {
	timestamp := strconv.FormatInt(timestampMillis, 10)
	mac := hmac.New(sha256.New, []byte(secret))
	// Node hashes the literal "<ts>\n<secret>", where <ts> is the decimal form.
	mac.Write([]byte(timestamp + "\n" + secret))
	sign := base64.StdEncoding.EncodeToString(mac.Sum(nil))

	separator := "?"
	if strings.Contains(webhookURL, "?") {
		separator = "&"
	}
	return webhookURL + separator + "timestamp=" + timestamp + "&sign=" + encodeURIComponent(sign)
}

// encodeURIComponent reproduces JavaScript's encodeURIComponent: everything
// except A-Za-z0-9 and -_.!~*'() is percent-encoded from its UTF-8 bytes, with
// uppercase hex digits.
func encodeURIComponent(value string) string {
	const unreserved = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_.!~*'()"
	const hex = "0123456789ABCDEF"

	var encoded strings.Builder
	encoded.Grow(len(value))
	for i := 0; i < len(value); i++ {
		b := value[i]
		if strings.IndexByte(unreserved, b) >= 0 {
			encoded.WriteByte(b)
			continue
		}
		encoded.WriteByte('%')
		encoded.WriteByte(hex[b>>4])
		encoded.WriteByte(hex[b&0x0f])
	}
	return encoded.String()
}
