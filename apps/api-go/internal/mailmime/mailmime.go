// Package mailmime reproduces the MIME decisions nodemailer (6.10.1) makes for
// a plain-text message, so the Go backend emits the same Content-Transfer-Encoding
// and charset tokens as the Node implementation it replaces.
//
// Node sends every auth/channel mail through
//
//	nodemailer.createTransport(...).sendMail({from, to, subject, text})
//
// and Nodemailer's MimeNode#getTransferEncoding then picks the body encoding from
// the body text itself: plain 7-bit text stays untouched, everything else is
// quoted-printable or base64 depending on which character class dominates. go-mail
// defaults to quoted-printable for every body, which is what made the Go mails
// differ from the Node ones (see docs/qa-evidence/go-migration/t5.11-mail-parity-run.txt).
package mailmime

import (
	"strings"

	"github.com/wneessen/go-mail"
)

// bodyCharset is the charset token Nodemailer writes on text/plain parts
// ("text/plain; charset=utf-8"). go-mail's CharsetUTF8 is upper-case, so the body
// part carries this lower-case value while headers keep CharsetUTF8 — matching
// Nodemailer in both places (it writes charset=utf-8 on the part and =?UTF-8?...?=
// on encoded words).
const bodyCharset = mail.Charset("utf-8")

// MsgOptions are the message-level options both senders apply. Encoding is fixed
// to base64 because go-mail derives the header word encoder from it: nodemailer
// base64-encodes Chinese-dominant header text like "蜂鸟推送验证码", and only
// latin-dominant headers get Q — the dominant case in this codebase is B.
//
// WithNoDefaultUserAgent drops the "User-Agent: go-mail ..." / "X-Mailer:
// go-mail ..." pair go-mail adds by default; nodemailer sends neither header.
func MsgOptions() []mail.MsgOption {
	return []mail.MsgOption{
		mail.WithEncoding(mail.EncodingB64),
		mail.WithCharset(mail.CharsetUTF8),
		mail.WithNoDefaultUserAgent(),
	}
}

// BodyOptions returns the part options for a text/plain body. The part charset is
// the lower-case token Nodemailer emits, and the part encoding is chosen by
// EncodingFor so the wire body matches the Node body.
func BodyOptions(text string) []mail.PartOption {
	return []mail.PartOption{
		mail.WithPartCharset(bodyCharset),
		mail.WithPartEncoding(EncodingFor(text)),
	}
}

// EncodingFor returns the go-mail encoding that mirrors
// MimeNode#getTransferEncoding for a text/plain body:
//
//	if isPlainText(text) && !hasLongerLines(text, 76) -> 7bit
//	else if nonLatin < latin                           -> quoted-printable
//	else                                               -> base64
//
// Node's 7bit branch is mapped to go-mail's NoEncoding ("8bit"): go-mail has no
// 7bit writer — EncodingUSASCII falls through msgwriter's default branch and
// quoted-printable-encodes the body while still labelling it 7bit, which would
// corrupt '=' characters. 8bit is the identity encoding as well, so the body
// bytes are those Node sends; only the CTE token differs (7bit vs 8bit).
func EncodingFor(text string) mail.Encoding {
	if isPlainText(text) && !hasLongerLines(text, 76) {
		return mail.NoEncoding
	}
	if nonLatinLen(text) < latinLen(text) {
		return mail.EncodingQP
	}
	return mail.EncodingB64
}

// isPlainText mirrors mimeFuncs.isPlainText: false when the text carries control
// characters (tab/newline/CR excluded) or any non-ASCII rune.
func isPlainText(text string) bool {
	for _, r := range text {
		switch {
		case r == '\t' || r == '\n' || r == '\r':
			continue
		case r < 0x20: // \x00-\x1f minus the three above
			return false
		case r > 0x7f: // \u0080-\uFFFF (DEL is allowed by nodemailer's regex)
			return false
		}
	}
	return true
}

// hasLongerLines mirrors mimeFuncs.hasLongerLines(str, length): true when any
// line exceeds the limit. Strings over 128KiB count as "yes" in Nodemailer so it
// never regex-scans huge bodies; the byte-length test is the same cutoff here
// because the check is only reached for plain ASCII text.
func hasLongerLines(text string, limit int) bool {
	if len(text) > 128*1024 {
		return true
	}
	for _, line := range strings.Split(text, "\n") {
		if len(line) > limit {
			return true
		}
	}
	return false
}

// nonLatinLen mirrors the [\x00-\x08\x0B\x0C\x0E-\x1F\u0080-\uFFFF] counter in
// MimeNode#_getTextEncoding.
func nonLatinLen(text string) int {
	count := 0
	for _, r := range text {
		switch {
		case r >= 0x80:
			count++
		case r < 0x20:
			switch r {
			case '\t', '\n', '\r':
				// allowed characters, not counted
			default:
				count++
			}
		}
	}
	return count
}

// latinLen mirrors _getTextEncoding's /[a-z]/gi counter.
func latinLen(text string) int {
	count := 0
	for _, r := range text {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			count++
		}
	}
	return count
}
