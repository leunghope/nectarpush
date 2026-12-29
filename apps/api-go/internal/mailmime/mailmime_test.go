package mailmime

import (
	"strings"
	"testing"

	"github.com/wneessen/go-mail"
)

// TestEncodingFor pins the decisions MimeNode#getTransferEncoding makes for the
// bodies this repository actually sends (apps/api src/modules/auth/auth.service.ts
// and src/channels/email/email.adapter.ts). The verification-body case is the
// regression that broke the J6/J7/13d Playwright journeys: go-mail used
// quoted-printable where Nodemailer uses base64, and the e2e SMTP catcher decodes
// QP byte-wise, so the code was unreadable.
func TestEncodingFor(t *testing.T) {
	cases := []struct {
		name string
		text string
		want mail.Encoding
	}{
		{
			// Nodemailer output captured in t5.11-mail-raw-node.txt:
			// Content-Transfer-Encoding: base64
			name: "verification body (Chinese + digits)",
			text: "你的验证码是 234851，10 分钟内有效。",
			want: mail.EncodingB64,
		},
		{
			name: "reset body (URL is latin, text is Chinese)",
			text: "请点击下面的链接重置密码：\n\nhttp://127.0.0.1:3100/reset?token=abc123\n\n链接 30 分钟内有效。",
			want: mail.EncodingB64,
		},
		{
			name: "short ASCII body stays unencoded (Node: 7bit)",
			text: "Build finished successfully.\n",
			want: mail.NoEncoding,
		},
		{
			name: "ASCII body with an over-long line (Node: quoted-printable)",
			text: "log: " + strings.Repeat("x", 80) + "\n",
			want: mail.EncodingQP,
		},
		{
			name: "latin-dominant text with a few non-ASCII runes (Node: quoted-printable)",
			text: "Grüße aus Berlin — the deploy is done, have a nice day",
			want: mail.EncodingQP,
		},
		{
			name: "latin/non-latin tie goes to base64, as Node compares nonLatin < latin",
			text: "ab 消息",
			want: mail.EncodingB64,
		},
		{
			name: "control characters force an encoding even in ASCII text",
			text: "bell:\a done",
			want: mail.EncodingQP,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := EncodingFor(tc.text); got != tc.want {
				t.Errorf("EncodingFor(%q) = %q, want %q", tc.text, got, tc.want)
			}
		})
	}
}

// TestBodyOptions pins the wire tokens: the part charset must stay lower-case
// like Nodemailer's "text/plain; charset=utf-8".
func TestBodyOptions(t *testing.T) {
	opts := BodyOptions("hello")
	if len(opts) != 2 {
		t.Fatalf("BodyOptions returned %d options, want 2", len(opts))
	}
	part := &mail.Part{}
	for _, opt := range opts {
		opt(part)
	}
	if got := part.GetCharset().String(); got != "utf-8" {
		t.Errorf("part charset = %q, want %q", got, "utf-8")
	}
	if got := part.GetEncoding().String(); got != string(mail.NoEncoding) {
		t.Errorf("part encoding = %q, want %q", got, mail.NoEncoding)
	}
}

// TestMsgOptions pins the message-level encoder inputs: base64 drives the B
// encoded-word form Nodemailer uses for Chinese subjects.
func TestMsgOptions(t *testing.T) {
	msg := mail.NewMsg(MsgOptions()...)
	if got := msg.Encoding(); got != string(mail.EncodingB64) {
		t.Errorf("message encoding = %q, want %q", got, mail.EncodingB64)
	}
	if got := msg.Charset(); got != string(mail.CharsetUTF8) {
		t.Errorf("message charset = %q, want %q", got, mail.CharsetUTF8)
	}
}
