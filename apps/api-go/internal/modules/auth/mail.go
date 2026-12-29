package auth

import (
	"context"
	"time"

	"github.com/wneessen/go-mail"

	"github.com/leunghope/nectarpush/apps/api-go/internal/mailmime"
)

// Mail is one plain-text message, the shape auth.service.ts hands to
// nodemailer: sendMail({from: account, to, subject, text}). The sender is the
// SMTP account, so it is not part of this value.
type Mail struct {
	To      string
	Subject string
	Text    string
}

// Mailer delivers a Mail over the resolved SMTP configuration. Injecting it
// keeps tests off the network: production uses SMTPSender, tests use a fake
// that records messages or returns a simulated transport failure.
type Mailer interface {
	Send(ctx context.Context, cfg SMTPConfig, msg Mail) error
}

// mailTimeout mirrors Nodemailer's connectionTimeout: 10000 in sendEmail.
const mailTimeout = 10 * time.Second

// SMTPSender is the production Mailer. It reproduces the transport Node builds
// in auth.service.ts sendEmail:
//
//	nodemailer.createTransport({host, port, secure: port === 465,
//	  auth: {user: account, pass: token}, connectionTimeout: 10000})
//
// go-mail does not expose connectionTimeout separately, so the timeout applies
// to the whole send — for the verification and reset mails the distinction
// never matters (the bodies are tiny and written in one command).
type SMTPSender struct{}

// Send implements Mailer.
func (SMTPSender) Send(ctx context.Context, cfg SMTPConfig, msg Mail) error {
	// MIME shape comes from mailmime so this send produces the same headers and
	// body encoding as Node's nodemailer transport (see that package's doc): the
	// e2e SMTP catcher — and real mail clients — decode both runtimes' mails alike.
	message := mail.NewMsg(mailmime.MsgOptions()...)
	if err := message.From(cfg.Account); err != nil {
		return err
	}
	if err := message.To(msg.To); err != nil {
		return err
	}
	message.Subject(msg.Subject)
	message.SetBodyString(mail.TypeTextPlain, msg.Text, mailmime.BodyOptions(msg.Text)...)

	opts := []mail.Option{
		mail.WithPort(cfg.Port),
		mail.WithTimeout(mailTimeout),
		mail.WithSMTPAuth(mail.SMTPAuthPlain),
		mail.WithUsername(cfg.Account),
		mail.WithPassword(cfg.Token),
	}
	// Node's `secure: port === 465`: 465 is implicit TLS, every other port
	// starts in plaintext and upgrades via STARTTLS when offered.
	if cfg.Port == 465 {
		opts = append(opts, mail.WithSSL())
	} else {
		opts = append(opts, mail.WithTLSPolicy(mail.TLSOpportunistic))
	}
	client, err := mail.NewClient(cfg.Host, opts...)
	if err != nil {
		return err
	}
	return client.DialAndSendWithContext(ctx, message)
}

// EmailSendFailed keeps SMTP replies out of account-related responses and logs.
const EmailSendFailed = "邮件发送失败：请稍后重试或联系管理员"

func (s *Service) sendEmail(ctx context.Context, settings Settings, to, subject, text string) error {
	smtp, ok := settings.SMTP()
	if !ok {
		return newError(CodeSMTPNotConfigured, msgSMTPNotConfigured)
	}
	if err := s.cfg.Mailer.Send(ctx, smtp, Mail{To: to, Subject: subject, Text: text}); err != nil {
		return newError(CodeSMTPNotConfigured, EmailSendFailed)
	}
	return nil
}
