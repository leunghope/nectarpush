package push

// Email adapter + D-08 recipient-mode tests.
//
// Node originals: apps/api/test/adapters.spec.ts (the email permission guard
// and the "邮件服务未配置" case) and apps/api/test/push-email.e2e.spec.ts (the
// full D-08 matrix: permission gate, rate-limit bucket, selector semantics,
// default-channel resolution).
//
// SMTP tests use loopback only. A closed port covers connection failure and a
// local ESMTP sink supplies controlled DATA replies for successful sends.

import (
	"bufio"
	"bytes"
	"context"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// TestEmailAdapterPermissionGuard translates adapters.spec.ts.
func TestEmailAdapterPermissionGuard(t *testing.T) {
	newAdapter := func(t *testing.T) *EmailAdapter {
		t.Helper()
		return NewEmailAdapter(db.New(testDB(t)))
	}

	t.Run("refuses to send to another address without the permission [go]", func(t *testing.T) {
		result := newAdapter(t).Send(context.Background(),
			map[string]string{"account_id": "me@example.com"},
			channels.Message{Title: strPtr("t")},
			channels.SendContext{AllowSendEmailToOthers: false, OverrideTo: strPtr("other@example.com")})
		if result.Success {
			t.Fatal("Success = true, want false")
		}
		if !strings.Contains(result.Message, "未允许") {
			t.Errorf("message = %q, want it to mention 未允许", result.Message)
		}
		if result.Message != "管理员未允许向他人邮箱发送邮件" {
			t.Errorf("message = %q, want the exact Node text", result.Message)
		}
	})

	t.Run("sends to the configured address without extra permission [go]", func(t *testing.T) {
		// The guard passes and the next gate (SMTP) rejects: no SMTP options
		// exist in a fresh fixture, exactly like the Node unit test.
		result := newAdapter(t).Send(context.Background(),
			map[string]string{"account_id": "me@example.com"},
			channels.Message{Title: strPtr("t")},
			channels.SendContext{AllowSendEmailToOthers: false})
		if result.Success {
			t.Fatal("Success = true, want false")
		}
		if result.Message != "邮件服务未配置" {
			t.Errorf("message = %q, want 邮件服务未配置", result.Message)
		}
	})

	t.Run("missing account and no override returns 未配置收件邮箱 [go]", func(t *testing.T) {
		result := newAdapter(t).Send(context.Background(),
			map[string]string{},
			channels.Message{},
			channels.SendContext{})
		if result.Success {
			t.Fatal("Success = true, want false")
		}
		if result.Message != "未配置收件邮箱" {
			t.Errorf("message = %q, want 未配置收件邮箱", result.Message)
		}
	})

	t.Run("an override equal to the bound address needs no permission [go]", func(t *testing.T) {
		result := newAdapter(t).Send(context.Background(),
			map[string]string{"account_id": "me@example.com"},
			channels.Message{},
			channels.SendContext{AllowSendEmailToOthers: false, OverrideTo: strPtr("me@example.com")})
		if result.Message == "管理员未允许向他人邮箱发送邮件" {
			t.Error("the bound address must not be treated as somebody else's mailbox")
		}
		if result.Message != "邮件服务未配置" {
			t.Errorf("message = %q, want 邮件服务未配置", result.Message)
		}
	})
}

// TestEmailAdapterSMTPFailure covers the transport error branch. The client
// dials 127.0.0.1:1, which refuses immediately.
func TestEmailAdapterSMTPFailure(t *testing.T) {
	t.Run("transport errors surface as 邮件发送失败 [go]", func(t *testing.T) {
		fix := newFixture(t)
		fix.setOption(t, "SMTPServer", "127.0.0.1")
		fix.setOption(t, "SMTPPort", "1")
		fix.setOption(t, "SMTPAccount", "sender@example.com")
		fix.setOption(t, "SMTPToken", "token")
		adapter := NewEmailAdapter(fix.queries)

		result := adapter.Send(context.Background(),
			map[string]string{"account_id": "me@example.com"},
			channels.Message{Title: strPtr("t"), Description: strPtr("body")},
			channels.SendContext{ChannelName: "mail"})
		if result.Success {
			t.Fatal("Success = true, want false when the dial fails")
		}
		if result.Raw != nil {
			t.Error("failed delivery must not include a success response")
		}
		if !strings.HasPrefix(result.Message, "邮件发送失败：") {
			t.Errorf("message = %q, want the 邮件发送失败： prefix", result.Message)
		}
		if result.LatencyMS == nil {
			t.Error("latencyMs = nil, want a measured value on the failure path too")
		}
	})
}

// TestEmailTemplate covers emailSubject/emailText, the rendering Node performs
// inside email.adapter.ts before handing the message to nodemailer.
func TestEmailTemplate(t *testing.T) {
	t.Run("subject defaults and title override [go]", func(t *testing.T) {
		if got := emailSubject(channels.Message{}); got != emailDefaultSubject {
			t.Errorf("subject = %q, want %q", got, emailDefaultSubject)
		}
		if got := emailSubject(channels.Message{Title: strPtr("hello")}); got != "hello" {
			t.Errorf("subject = %q, want hello", got)
		}
	})

	t.Run("body prefers content over description [go]", func(t *testing.T) {
		got := emailText(channels.Message{
			Description: strPtr("short"),
			Content:     strPtr("long"),
		})
		if got != "long" {
			t.Errorf("text = %q, want the content body", got)
		}
	})

	t.Run("description is used when content is absent [go]", func(t *testing.T) {
		got := emailText(channels.Message{Description: strPtr("short")})
		if got != "short" {
			t.Errorf("text = %q, want short", got)
		}
	})

	t.Run("code mode wraps the body in a fence [go]", func(t *testing.T) {
		got := emailText(channels.Message{
			Content:    strPtr("print(1)"),
			RenderMode: channels.RenderCode,
		})
		if got != "```\nprint(1)\n```" {
			t.Errorf("text = %q, want a fenced code block", got)
		}
	})

	t.Run("empty content is not fenced [go]", func(t *testing.T) {
		got := emailText(channels.Message{RenderMode: channels.RenderCode})
		if got != "" {
			t.Errorf("text = %q, want empty", got)
		}
	})

	t.Run("url is appended after a blank line [go]", func(t *testing.T) {
		got := emailText(channels.Message{
			Content: strPtr("body"),
			URL:     strPtr("https://example.com/a"),
		})
		if got != "body\n\nhttps://example.com/a" {
			t.Errorf("text = %q, want body then a blank line then the url", got)
		}
	})

	t.Run("url alone is not prefixed with a blank line [go]", func(t *testing.T) {
		got := emailText(channels.Message{URL: strPtr("https://example.com/a")})
		if got != "https://example.com/a" {
			t.Errorf("text = %q, want just the url", got)
		}
	})
}

// TestNoneAdapter covers the no-op channel used by the contract tests
// (e2e-none) and by hidden internal channels.
func TestNoneAdapter(t *testing.T) {
	t.Run("none adapter always succeeds without sending [go]", func(t *testing.T) {
		result := NoneAdapter{}.Send(context.Background(), nil, channels.Message{}, channels.SendContext{})
		if !result.Success {
			t.Fatalf("Success = false, want true")
		}
		if result.Message != "已入库（不推送）" {
			t.Errorf("message = %q, want 已入库（不推送）", result.Message)
		}
	})
}

// TestDefaultRegistryIncludesImplementedAdapters pins the two senders this
// package implements in full: email (the real SMTP port) and none (store-only).
// Full 16-type coverage and registration order are guarded one layer up, in
// internal/channels/default_registry_test.go, which owns the registry contract.
func TestDefaultRegistryIncludesImplementedAdapters(t *testing.T) {
	t.Run("registry resolves email and none [go]", func(t *testing.T) {
		registry := DefaultRegistry(db.New(testDB(t)))
		for _, channelType := range []string{channels.TypeEmail, channels.TypeNone} {
			adapter, ok := registry.Get(channelType)
			if !ok {
				t.Fatalf("registry.Get(%q) = missing", channelType)
			}
			if adapter.Type() != channelType {
				t.Errorf("adapter.Type() = %q, want %q", adapter.Type(), channelType)
			}
		}
		// Stage 4 registers the 14 stub types too; a telegram channel now fails
		// with the stub message instead of 不支持的通道类型：telegram
		// (TestPushToStubChannelReportsStubMessage covers that end to end).
		if _, ok := registry.Get(channels.TypeTelegram); !ok {
			t.Error("registry.Get(telegram) = missing, want a stage-4 stub adapter")
		}
	})
}

// TestPushEmailRecipientMode covers D-08 at module level: the recipient override,
// the permission gate that runs BEFORE anything is persisted, and the
// emailToOthers bucket.
func TestPushEmailRecipientMode(t *testing.T) {
	// mailFixture builds a user with one email channel bound to a mailbox.
	mailFixture := func(t *testing.T, allowOthers bool) (*fixture, int64, int64) {
		t.Helper()
		fix := newFixture(t)
		// The real email adapter, not a stub: these cases assert its guards.
		// MapRegistry is shared with the DeliveryService, so registering here
		// is what the delivery core will look up.
		fix.registry[channels.TypeEmail] = NewEmailAdapter(fix.queries)
		owner := insertUserNamed(t, fix.handle, "mail", userSpec{
			username:             "root",
			allowSaveMessage:     true,
			allowSendEmailOthers: allowOthers,
		})
		channelID := insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "mail", channelType: channels.TypeEmail, enabled: true,
			config: `{"account_id":"bound@example.com"}`,
		})
		return fix, owner, channelID
	}

	t.Run("pushing to a foreign mailbox without permission returns FORBIDDEN [go]", func(t *testing.T) {
		fix, _, _ := mailFixture(t, false)
		_, err := fix.service.Push(context.Background(), "root", Params{To: strPtr("other@example.com")})
		mustError(t, err, CodeForbidden, "管理员未允许向他人邮箱发送邮件", 403)
		if count := fix.countMessages(t); count != 0 {
			t.Errorf("messages = %d, want 0: the gate runs before persistence", count)
		}
	})

	t.Run("pushing to the bound mailbox needs no permission [go]", func(t *testing.T) {
		fix, _, _ := mailFixture(t, false)
		result, err := fix.service.Push(context.Background(), "root", Params{To: strPtr("bound@example.com")})
		if err != nil {
			t.Fatalf("Push: %v", err)
		}
		if result.Success {
			t.Error("Success = true, want false (no SMTP in the fixture)")
		}
		if result.Message != "邮件服务未配置" {
			t.Errorf("message = %q, want 邮件服务未配置", result.Message)
		}
		if rows := fix.messages(t); !rows[0].To.Valid || rows[0].To.String != "bound@example.com" {
			t.Errorf("message to = %v, want the recipient override", rows[0].To)
		}
	})

	t.Run("pushing to a foreign mailbox with permission stores the override [go]", func(t *testing.T) {
		fix, _, _ := mailFixture(t, true)
		result, err := fix.service.Push(context.Background(), "root", Params{To: strPtr("other@example.com")})
		if err != nil {
			t.Fatalf("Push: %v", err)
		}
		if result.Message != "邮件服务未配置" {
			t.Errorf("message = %q, want 邮件服务未配置", result.Message)
		}
		rows := fix.messages(t)
		if !rows[0].To.Valid || rows[0].To.String != "other@example.com" {
			t.Errorf("message to = %v, want the foreign recipient", rows[0].To)
		}
		if rows[0].ChannelName != "mail" {
			t.Errorf("channelName = %q, want the channel name, not the address", rows[0].ChannelName)
		}
		if len(fix.limitedUsers) != 1 {
			t.Fatalf("limiter calls = %d, want 1 for a cross-user send", len(fix.limitedUsers))
		}
	})

	t.Run("the bound mailbox does not consume the bucket [go]", func(t *testing.T) {
		fix, owner, _ := mailFixture(t, true)
		if _, err := fix.service.Push(context.Background(), "root", Params{To: strPtr("bound@example.com")}); err != nil {
			t.Fatalf("Push: %v", err)
		}
		if len(fix.limitedUsers) != 0 {
			t.Errorf("limiter calls = %v, want none for the bound mailbox", fix.limitedUsers)
		}
		_ = owner
	})

	t.Run("an exhausted bucket returns RATE_LIMITED [go]", func(t *testing.T) {
		fix, _, _ := mailFixture(t, true)
		fix.limitActive = true
		fix.limitRetryAfter = 180
		_, err := fix.service.Push(context.Background(), "root", Params{To: strPtr("other@example.com")})
		mustError(t, err, CodeRateLimited, "向他人邮箱发信过于频繁，请 180 秒后再试", 429)
		if count := fix.countMessages(t); count != 0 {
			t.Errorf("messages = %d, want 0: the bucket is consumed before persistence", count)
		}
	})

	t.Run("an email-shaped to on a non-email channel stays a selector [go]", func(t *testing.T) {
		// push-email.e2e case 8: the D-08 branch requires an email channel.
		fix := newFixture(t)
		insertUserNamed(t, fix.handle, "none-one", userSpec{username: "root", allowSaveMessage: true})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: 1, name: "none-one", channelType: channels.TypeNone, enabled: true,
		})
		_, err := fix.service.Push(context.Background(), "root", Params{To: strPtr("someone@example.com")})
		mustError(t, err, CodeChannelNotFound, "无效的渠道名称：someone@example.com", 404)
	})

	t.Run("to omitted targets the bound mailbox [go]", func(t *testing.T) {
		fix, _, _ := mailFixture(t, false)
		result, err := fix.service.Push(context.Background(), "root", Params{})
		if err != nil {
			t.Fatalf("Push: %v", err)
		}
		if result.Message != "邮件服务未配置" {
			t.Errorf("message = %q, want 邮件服务未配置", result.Message)
		}
		if rows := fix.messages(t); !rows[0].To.Valid || rows[0].To.String != "mail" {
			t.Errorf("message to = %v, want the channel name when no recipient is given", rows[0].To)
		}
	})
}

// TestPushEmailToOthersBucketKey documents the limiter key the handler injects.
func TestPushEmailToOthersBucketKey(t *testing.T) {
	t.Run("the bucket is keyed by the sender user id [go]", func(t *testing.T) {
		fix := newFixture(t)
		fix.registry[channels.TypeEmail] = NewEmailAdapter(fix.queries)
		owner := insertUserNamed(t, fix.handle, "mail", userSpec{
			username: "root", allowSaveMessage: true, allowSendEmailOthers: true,
		})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "mail", channelType: channels.TypeEmail, enabled: true,
			config: `{"account_id":"bound@example.com"}`,
		})
		if _, err := fix.service.Push(context.Background(), "root", Params{To: strPtr("other@example.com")}); err != nil {
			t.Fatalf("Push: %v", err)
		}
		if len(fix.limitedUsers) != 1 || fix.limitedUsers[0] != owner {
			t.Errorf("limiter users = %v, want [%s]", fix.limitedUsers, strconv.FormatInt(owner, 10))
		}
	})
}

// TestEmailMessageMIME pins the wire shape of an email-channel message against
// the one Node's nodemailer transport produces for the same input
// (apps/api/src/channels/email/email.adapter.ts → sendMail({from, to, subject,
// text})). The Node body for Chinese-dominant text is base64 with
// "Content-Type: text/plain; charset=utf-8"; go-mail's default (quoted-printable)
// broke e2e mail decoding, so this guards the mailmime wiring in newEmailMessage.
func TestEmailMessageMIME(t *testing.T) {
	smtp := SMTP{Account: "qa@example.com"}
	msg := channels.Message{
		Title:   strPtr("蜂鸟推送消息"),
		Content: strPtr("你的验证码是 234851，10 分钟内有效。"),
	}

	rendered, err := newEmailMessage(smtp, "user@example.com", msg)
	if err != nil {
		t.Fatalf("newEmailMessage: %v", err)
	}
	var buf bytes.Buffer
	if _, err := rendered.WriteTo(&buf); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	raw := buf.String()

	for _, want := range []string{
		"Content-Transfer-Encoding: base64\r\n",
		"Content-Type: text/plain; charset=utf-8\r\n",
		"MIME-Version: 1.0\r\n",
		"From: <qa@example.com>\r\n",
		"To: <user@example.com>\r\n",
		"Subject: =?UTF-8?b?6JyC6bif5o6o6YCB5raI5oGv?=\r\n",
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("rendered message missing %q\n---\n%s", want, raw)
		}
	}
	for _, unwanted := range []string{"Content-Transfer-Encoding: quoted-printable", "User-Agent:", "X-Mailer:"} {
		if strings.Contains(raw, unwanted) {
			t.Errorf("rendered message still contains %q\n---\n%s", unwanted, raw)
		}
	}
}

// startTestSMTPServer accepts one message and replies when DATA is complete.
func startTestSMTPServer(t *testing.T, dataReply string) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen smtp: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		if err := conn.SetDeadline(time.Now().Add(emailSendTimeout)); err != nil {
			return
		}
		_, _ = conn.Write([]byte("220 localhost ESMTP test\r\n"))
		scanner := bufio.NewScanner(conn)
		inData := false
		for scanner.Scan() {
			line := scanner.Text()
			if inData {
				if line == "." {
					inData = false
					_, _ = conn.Write([]byte(dataReply))
				}
				continue
			}
			command, _, _ := strings.Cut(line, " ")
			switch command {
			case "EHLO", "HELO":
				_, _ = conn.Write([]byte("250-localhost\r\n250 AUTH PLAIN\r\n"))
			case "AUTH":
				_, _ = conn.Write([]byte("235 2.7.0 Authentication successful\r\n"))
			case "MAIL", "RCPT", "RSET", "NOOP":
				_, _ = conn.Write([]byte("250 OK\r\n"))
			case "DATA":
				inData = true
				_, _ = conn.Write([]byte("354 End data with <CR><LF>.<CR><LF>\r\n"))
			case "QUIT":
				_, _ = conn.Write([]byte("221 2.0.0 Bye\r\n"))
				return
			default:
				_, _ = conn.Write([]byte("500 Unexpected command\r\n"))
			}
		}
	}()

	return ln.Addr().(*net.TCPAddr).Port
}

func TestEmailAdapterSuccessRaw(t *testing.T) {
	for _, tc := range []struct{ name, reply, want string }{
		{"empty text", "250 \r\n", "250 "},
		{"single line", "250 2.0.0 OK queued\r\n", "250 2.0.0 OK queued"},
		{"multiple lines", "250-2.0.0 OK\r\n250 queued as 123\r\n", "250-2.0.0 OK\n250 queued as 123"},
		{"UTF-8 text", "250 成功🎉\r\n", "250 成功🎉"},
		{"long reply", "250 " + strings.Repeat("a", 497) + "\r\n", "250 " + strings.Repeat("a", 496)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			port := startTestSMTPServer(t, tc.reply)
			fix := newFixture(t)
			fix.setOption(t, "SMTPServer", "127.0.0.1")
			fix.setOption(t, "SMTPPort", strconv.Itoa(port))
			fix.setOption(t, "SMTPAccount", "sender@example.com")
			fix.setOption(t, "SMTPToken", "token")
			adapter := NewEmailAdapter(fix.queries)
			result := adapter.Send(t.Context(),
				map[string]string{"account_id": "me@example.com"},
				channels.Message{Title: strPtr("t"), Description: strPtr("body")},
				channels.SendContext{ChannelName: "mail"})
			if !result.Success {
				t.Fatalf("send failed: %s", result.Message)
			}
			if result.LatencyMS == nil {
				t.Error("missing latency")
			}
			if result.Raw == nil {
				t.Fatal("missing SMTP reply")
			}
			if *result.Raw != tc.want {
				t.Errorf("Raw = %q, want %q", *result.Raw, tc.want)
			}
		})
	}
}

func TestFormatEmailRawResponse(t *testing.T) {
	// "250 " consumes four units. Leave two units for a complete emoji or
	// one for the split case, where the Go channel policy drops the emoji.
	fits := strings.Repeat("a", 494)
	splits := strings.Repeat("a", 495)
	for _, tc := range []struct{ name, text, want string }{
		{"emoji fits exactly", fits + "🎉🎉extra", "250 " + fits + "🎉"},
		{"emoji crosses limit", splits + "🎉extra", "250 " + splits},
		{"multiline limit", "a\nb\n" + strings.Repeat("界", 485), "250-a\n250-b\n250 " + strings.Repeat("界", 484)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := formatEmailRawResponse(tc.text)
			if got == nil {
				t.Fatal("missing formatted response")
			}
			if *got != tc.want {
				t.Errorf("Raw = %q, want %q", *got, tc.want)
			}
		})
	}
}
