package push

import (
	"context"
	"strings"
	"time"

	"github.com/wneessen/go-mail"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/channelutil"
	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/mailmime"
)

// EmailAdapter is the Go port of apps/api/src/channels/email/email.adapter.ts.
//
// It is registered here (internal/modules/push) rather than next to the static
// metadata in internal/channels/registry.go because stage 4 has not attached
// senders yet; when it does, this type can move without changing the delivery
// core, which only ever sees channels.Adapter.
type EmailAdapter struct {
	queries *db.Queries
}

// NewEmailAdapter returns the email sender. It keeps the query handle instead of
// a cached SMTP snapshot because OptionsService.applySmtp() runs on every
// options write, so Node always sends with the current configuration; loading
// the four SMTP keys per send reproduces that without an invalidation hook.
func NewEmailAdapter(queries *db.Queries) *EmailAdapter {
	return &EmailAdapter{queries: queries}
}

// Type implements channels.Adapter.
func (a *EmailAdapter) Type() string { return channels.TypeEmail }

// Email configuration keys, from the adapter's configSchema in Node.
const emailConfigAccountID = "account_id"

// emailDefaultSubject mirrors `msg.title || 'NectarPush 消息'`.
const emailDefaultSubject = "NectarPush 消息"

// emailSendTimeout mirrors Nodemailer's connectionTimeout: 10000.
const emailSendTimeout = 10 * time.Second

// emailRawLimit includes SMTP status prefixes and line breaks, in UTF-16 units.
const emailRawLimit = 500

// Send implements channels.Adapter: exactly the Node order of checks —
// recipient resolution, cross-user permission, SMTP presence, then the hand-off
// to the transport. Every failure path returns the same Chinese text Node does,
// because that text is what lands in MessageDelivery.error and in the push
// response's `message` field.
func (a *EmailAdapter) Send(ctx context.Context, cfg map[string]string, msg channels.Message, sc channels.SendContext) channels.Result {
	to := ""
	if sc.OverrideTo != nil {
		to = strings.TrimSpace(*sc.OverrideTo)
	}
	if to == "" {
		to = cfg[emailConfigAccountID]
	}
	if to == "" {
		return channels.Result{Success: false, Message: "未配置收件邮箱"}
	}

	// D-08: a recipient that differs from the channel's bound mailbox is a
	// cross-user send and needs the administrator's permission.
	if to != cfg[emailConfigAccountID] && !sc.AllowSendEmailToOthers {
		return channels.Result{Success: false, Message: "管理员未允许向他人邮箱发送邮件"}
	}

	smtp, ok := a.smtp(ctx)
	if !ok {
		return channels.Result{Success: false, Message: "邮件服务未配置"}
	}

	started := time.Now()
	message, err := newEmailMessage(smtp, to, msg)
	if err != nil {
		return channels.Result{Success: false, Message: "邮件发送失败：" + err.Error(), LatencyMS: elapsedMS(started)}
	}

	client, err := newMailClient(smtp)
	if err != nil {
		return channels.Result{Success: false, Message: "邮件发送失败：" + err.Error(), LatencyMS: elapsedMS(started)}
	}
	if err := client.DialAndSendWithContext(ctx, message); err != nil {
		return channels.Result{Success: false, Message: "邮件发送失败：" + err.Error(), LatencyMS: elapsedMS(started)}
	}
	return channels.Result{
		Success:   true,
		LatencyMS: elapsedMS(started),
		Raw:       formatEmailRawResponse(message.ServerResponse()),
	}
}

// formatEmailRawResponse runs only after DATA succeeds. go-mail strips the
// status code even when the server sends "250 " without any response text.
// Keep UTF-8 text readable and drop a character that would straddle the limit.
func formatEmailRawResponse(serverResp string) *string {
	var reply strings.Builder
	for {
		line, rest, more := strings.Cut(serverResp, "\n")
		if !more {
			reply.WriteString("250 ")
			reply.WriteString(line)
			break
		}
		reply.WriteString("250-")
		reply.WriteString(line)
		reply.WriteByte('\n')
		serverResp = rest
	}
	raw := channelutil.JsSlice(reply.String(), emailRawLimit)
	return &raw
}

// newEmailMessage builds the message the Node adapter hands to
// transport.sendMail({from: account, to, subject, text}):
//
//	subject = msg.title || 'NectarPush 消息'
//	text    = msg.content ?? msg.description ?? '' (+ fenced code mode, + url)
//
// The MIME shape comes from mailmime, which reproduces Nodemailer's
// Content-Transfer-Encoding decision, so a delivered message is byte-comparable
// across the two runtimes.
func newEmailMessage(smtp SMTP, to string, msg channels.Message) (*mail.Msg, error) {
	text := emailText(msg)
	message := mail.NewMsg(mailmime.MsgOptions()...)
	if err := message.From(smtp.Account); err != nil {
		return nil, err
	}
	if err := message.To(to); err != nil {
		return nil, err
	}
	message.Subject(emailSubject(msg))
	message.SetBodyString(mail.TypeTextPlain, text, mailmime.BodyOptions(text)...)
	return message, nil
}

// smtp resolves the transport settings, treating a missing host/account pair as
// "not configured" (the Node adapter checks `!smtp?.host` before sending).
func (a *EmailAdapter) smtp(ctx context.Context) (SMTP, bool) {
	if a.queries == nil {
		return SMTP{}, false
	}
	options, err := LoadOptions(ctx, a.queries)
	if err != nil {
		return SMTP{}, false
	}
	return options.SMTP()
}

// newMailClient builds the transport. Node uses
// `secure: port === 465`, so 465 means implicit TLS and everything else starts
// in plaintext and upgrades via STARTTLS when the server offers it — the same
// split as go-mail's WithSSL() versus the opportunistic TLS policy.
func newMailClient(smtp SMTP) (*mail.Client, error) {
	opts := []mail.Option{
		mail.WithPort(smtp.Port),
		mail.WithTimeout(emailSendTimeout),
		mail.WithSMTPAuth(mail.SMTPAuthPlain),
		mail.WithUsername(smtp.Account),
		mail.WithPassword(smtp.Token),
	}
	if smtp.Port == 465 {
		opts = append(opts, mail.WithSSL())
	} else {
		opts = append(opts, mail.WithTLSPolicy(mail.TLSOpportunistic))
	}
	return mail.NewClient(smtp.Host, opts...)
}

// emailSubject mirrors `msg.title || 'NectarPush 消息'`.
func emailSubject(msg channels.Message) string {
	if msg.Title != nil && *msg.Title != "" {
		return *msg.Title
	}
	return emailDefaultSubject
}

// emailText mirrors the adapter body construction:
//
//	text = msg.content ?? msg.description ?? ''
//	code mode wraps it in a fenced block
//	the url is appended on its own paragraph
//
// The url never reaches the body through the template because Node builds the
// plain-text body here, not in a template engine; keeping the same shape is what
// makes a failed/successful send look identical across runtimes.
func emailText(msg channels.Message) string {
	text := msg.Body()
	mode := msg.RenderMode
	if mode == "" {
		mode = channels.RenderMarkdown
	}
	if mode == channels.RenderCode && text != "" {
		text = "```\n" + text + "\n```"
	}
	if msg.URL != nil && *msg.URL != "" {
		if text != "" {
			text += "\n\n"
		}
		text += *msg.URL
	}
	return text
}

// elapsedMS returns the milliseconds since started, as the adapter's own
// latency measurement (Node's withLatency helper).
func elapsedMS(started time.Time) *int64 {
	ms := time.Since(started).Milliseconds()
	return &ms
}
