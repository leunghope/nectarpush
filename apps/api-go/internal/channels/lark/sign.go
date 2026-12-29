package lark

// Request signing, ported from apps/api/src/channels/lark/lark.adapter.ts:37-42:
//
//	if (cfg.secret) {
//	  const ts = Math.floor(Date.now() / 1000).toString();
//	  const sign = createHmac('sha256', `${ts}\n${cfg.secret}`).update('').digest('base64');
//	  body.timestamp = ts;
//	  body.sign = sign;
//	}
//
// Two things make this the trap of the phase — it reads like the DingTalk code
// but is its mirror image:
//
//	DingTalk: key = secret          message = "<ts>\n<secret>"   ts in milliseconds
//	Lark:     key = "<ts>\n<secret>" message = ""                ts in seconds, a string
//
// Because the timestamp is part of the HMAC *key*, any locale/culture
// formatting of the number changes the signature; it must be the plain decimal
// string (strconv.FormatInt). Unlike DingTalk the signature is not a query
// parameter — it goes into the JSON body, so no percent-encoding applies.
//
// TestSignatureMatchesNode pins the output against a vector produced by running
// the real Node adapter with Date.now() frozen.

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"strconv"
)

// signature returns base64(HMAC-SHA256(key = "<ts>\n<secret>", message = "")).
func signature(secret string, timestampSeconds int64) string {
	timestamp := strconv.FormatInt(timestampSeconds, 10)
	mac := hmac.New(sha256.New, []byte(timestamp+"\n"+secret))
	// Node signs the empty string: createHmac(...).update('').
	mac.Write(nil)
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}
