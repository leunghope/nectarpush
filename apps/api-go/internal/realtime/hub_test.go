package realtime

// Wire-format and concurrency tests that do not need a socket.
//
// Every expected string below is a transcription of the Node implementation, so
// a failure means the Go frames drifted from what the web console and the
// channel adapters expect.

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"
)

func TestRealtimeClientKeyFormat(t *testing.T) {
	if got, want := ClientKey(42, "my-channel"), "42:my-channel"; got != want {
		t.Fatalf("ClientKey = %q, want %q (client-hub.ts:14-16)", got, want)
	}
}

func TestRealtimeMessageSummaryFrame(t *testing.T) {
	title := "标题 <b>&"
	to := "user@example.com"
	summary := MessageSummary{
		ID:          7,
		UUID:        "uuid-7",
		Title:       &title,
		ChannelName: "tg",
		ChannelType: "telegram",
		To:          &to,
		Status:      "success",
		CreatedAt:   "2026-01-02T03:04:05.000Z",
	}
	frame, err := sseFrame(EventMessageCreated, summary)
	if err != nil {
		t.Fatalf("sseFrame: %v", err)
	}
	// Key order follows the Go struct, which follows summaryOf()
	// (delivery.service.ts:467-478). "<b>&" must stay unescaped: Node's
	// JSON.stringify does not escape HTML (payload.go:marshalJSON).
	want := "event: message.created\n" +
		`data: {"id":7,"uuid":"uuid-7","title":"标题 <b>&","channel_name":"tg","channel_type":"telegram","to":"user@example.com","status":"success","created_at":"2026-01-02T03:04:05.000Z"}` +
		"\n\n"
	if string(frame) != want {
		t.Fatalf("frame mismatch\n got: %q\nwant: %q", frame, want)
	}
}

func TestRealtimeDeliveryViewFrame(t *testing.T) {
	messageID := int64(11)
	channelID := int64(3)
	latency := int64(120)
	deliveryErr := "smtp timeout"
	view := DeliveryView{
		ID:          9,
		MessageID:   &messageID,
		ChannelID:   &channelID,
		ChannelName: "mail",
		Status:      "failed",
		LatencyMS:   &latency,
		Error:       &deliveryErr,
		CreatedAt:   "2026-01-02T03:04:06.000Z",
	}
	frame, err := sseFrame(EventDeliveryUpdated, view)
	if err != nil {
		t.Fatalf("sseFrame: %v", err)
	}
	want := "event: delivery.updated\n" +
		`data: {"id":9,"message_id":11,"channel_id":3,"channel_name":"mail","status":"failed","latency_ms":120,"error":"smtp timeout","created_at":"2026-01-02T03:04:06.000Z"}` +
		"\n\n"
	if string(frame) != want {
		t.Fatalf("frame mismatch\n got: %q\nwant: %q", frame, want)
	}
}

func TestRealtimeNullFieldsStayPresent(t *testing.T) {
	// Node emits title/to as null rather than omitting them: summaryOf() passes
	// row.title directly (delivery.service.ts:470-472).
	frame, err := sseFrame(EventMessageCreated, MessageSummary{ID: 1, UUID: "u", ChannelName: "c", ChannelType: "client", Status: "pending", CreatedAt: "t"})
	if err != nil {
		t.Fatalf("sseFrame: %v", err)
	}
	want := "event: message.created\n" +
		`data: {"id":1,"uuid":"u","title":null,"channel_name":"c","channel_type":"client","to":null,"status":"pending","created_at":"t"}` +
		"\n\n"
	if got := string(frame); len(got) < len(want) || got[:len(want)] != want {
		t.Fatalf("null fields mismatch\n got: %q\nwant prefix: %q", got, want)
	}
}

func TestRealtimeMessageFrameDefaults(t *testing.T) {
	// client-hub.ts:55-65: absent fields become "", render_mode defaults to
	// markdown.
	payload, err := marshalJSON(newMessageFrame(PushMessage{Title: "hello"}, ""))
	if err != nil {
		t.Fatalf("marshalJSON: %v", err)
	}
	want := `{"type":"message","title":"hello","description":"","content":"","html_content":"","url":"","render_mode":"markdown"}`
	if string(payload) != want {
		t.Fatalf("message frame mismatch\n got: %s\nwant: %s", payload, want)
	}
}

func TestRealtimeWelcomeAndOfflineFrames(t *testing.T) {
	welcome, err := marshalJSON(welcomeFrame{Type: FrameTypeWelcome, Message: WelcomeMessage, Channel: "chan"})
	if err != nil {
		t.Fatalf("marshalJSON: %v", err)
	}
	wantWelcome := `{"type":"welcome","message":"已连接，等待推送","channel":"chan"}`
	if string(welcome) != wantWelcome {
		t.Fatalf("welcome frame\n got: %s\nwant: %s", welcome, wantWelcome)
	}

	offline, err := marshalJSON(offlineFrame{Type: FrameTypeOffline, Message: OfflineMessage})
	if err != nil {
		t.Fatalf("marshalJSON: %v", err)
	}
	wantOffline := `{"type":"offline","message":"已有新客户端连接，本连接将被断开"}`
	if string(offline) != wantOffline {
		t.Fatalf("offline frame\n got: %s\nwant: %s", offline, wantOffline)
	}
}

func TestRealtimeBroadcastIsUserIdScoped(t *testing.T) {
	hub := newHub(0, 4) // heartbeat disabled, small queue
	alice := hub.subscribeSSE(1)
	bob := hub.subscribeSSE(2)
	defer hub.unsubscribeSSE(alice)
	defer hub.unsubscribeSSE(bob)

	if got := hub.SSEClientCount(); got != 2 {
		t.Fatalf("SSEClientCount = %d, want 2", got)
	}

	hub.BroadcastTo(1, EventMessageCreated, map[string]any{"id": 1})

	select {
	case frame := <-alice.out:
		if want := `event: message.created` + "\n" + `data: {"id":1}` + "\n\n"; string(frame) != want {
			t.Fatalf("alice frame = %q, want %q", frame, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("alice did not receive the user-scoped broadcast")
	}
	// sse-hub.ts:36-37: other users must not see the event.
	select {
	case frame := <-bob.out:
		t.Fatalf("bob received a broadcast targeted at user 1: %q", frame)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestRealtimeBroadcastWithoutTargetReachesEveryone(t *testing.T) {
	hub := newHub(0, 4)
	alice := hub.subscribeSSE(1)
	bob := hub.subscribeSSE(2)
	defer hub.unsubscribeSSE(alice)
	defer hub.unsubscribeSSE(bob)

	hub.Broadcast(EventDeliveryUpdated, map[string]any{"id": 5})

	for name, c := range map[string]*sseClient{"alice": alice, "bob": bob} {
		select {
		case <-c.out:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s did not receive the broadcast", name)
		}
	}
}

func TestRealtimeSlowConsumerIsDropped(t *testing.T) {
	// Buffer of one frame: the second event has nowhere to go, so the
	// subscriber is removed instead of blocking the broadcaster
	// (hub.go:DefaultSSEBuffer documents the deliberate deviation from Node's
	// unbounded socket buffer).
	hub := newHub(0, 1)
	slow := hub.subscribeSSE(1)
	defer hub.unsubscribeSSE(slow)

	hub.Broadcast(EventMessageCreated, map[string]any{"n": 1})
	hub.Broadcast(EventMessageCreated, map[string]any{"n": 2})

	if got := hub.SSEClientCount(); got != 0 {
		t.Fatalf("SSEClientCount = %d, want 0 after dropping the slow consumer", got)
	}
	select {
	case <-slow.done:
	default:
		t.Fatal("slow consumer was not stopped")
	}
}

func TestRealtimeUnsubscribeIsIdempotent(t *testing.T) {
	hub := newHub(0, 2)
	c := hub.subscribeSSE(1)
	hub.unsubscribeSSE(c)
	hub.unsubscribeSSE(c) // broadcaster-dropped subscriber also unsubscribes on close
	if got := hub.SSEClientCountFor(1); got != 0 {
		t.Fatalf("SSEClientCountFor(1) = %d, want 0", got)
	}
}

func TestRealtimeHeartbeatFrame(t *testing.T) {
	hub := newHub(0, 2)
	c := hub.subscribeSSE(1)
	defer hub.unsubscribeSSE(c)
	hub.Heartbeat()
	select {
	case frame := <-c.out:
		if string(frame) != ": heartbeat\n\n" {
			t.Fatalf("heartbeat frame = %q, want %q", frame, ": heartbeat\n\n")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no heartbeat frame")
	}
}

// TestRealtimeConcurrentBroadcast exercises the hub from many goroutines at
// once; it is the test the -race run is meant to catch. No assertion beyond "no
// panic, no data race, no deadlock".
func TestRealtimeConcurrentBroadcast(t *testing.T) {
	hub := newHub(0, 16)
	var wg sync.WaitGroup

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Subscribers churn while broadcasters fire.
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(userID int64) {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				default:
				}
				c := hub.subscribeSSE(userID)
				hub.BroadcastTo(userID, EventMessageCreated, map[string]any{"id": userID})
				hub.unsubscribeSSE(c)
			}
		}(int64(i % 3))
	}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				hub.Broadcast(EventDeliveryUpdated, map[string]any{"j": j})
				hub.Heartbeat()
				_ = hub.SSEClientCount()
				_ = hub.ListClientKeys()
			}
		}()
	}

	time.Sleep(200 * time.Millisecond)
	cancel()
	wg.Wait()

	// Every subscriber loop unsubscribed; nothing may be left registered.
	if got := hub.SSEClientCount(); got != 0 {
		t.Fatalf("SSEClientCount = %d after all subscribers left, want 0", got)
	}
}

func TestRealtimeAuthenticatorJSONConfigShape(t *testing.T) {
	// The config column is a JSON object (ws-server.ts:73-84); a broken document
	// counts as {} and therefore as a wrong secret.
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"plain secret", `{"secret":"s3cret"}`, "s3cret"},
		{"empty config", ``, ""},
		{"broken json", `{not json`, ""},
		{"no secret key", `{"other":1}`, ""},
		{"encrypted without decryptor", `{"secret":"enc:abc"}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := channelSecret(tc.raw, nil); got != tc.want {
				t.Fatalf("channelSecret(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestRealtimeEncryptedSecretUsesDecrypt(t *testing.T) {
	var seen string
	decrypt := func(ciphertext string) (string, error) {
		seen = ciphertext
		return "plain", nil
	}
	if got := channelSecret(`{"secret":"enc:cipher"}`, decrypt); got != "plain" {
		t.Fatalf("channelSecret = %q, want %q", got, "plain")
	}
	if seen != "cipher" {
		t.Fatalf("decrypt received %q, want the part after the enc: prefix", seen)
	}

	failingDecrypt := func(string) (string, error) { return "", context.DeadlineExceeded }
	if got := channelSecret(`{"secret":"enc:cipher"}`, failingDecrypt); got != "" {
		t.Fatalf("channelSecret with failing decrypt = %q, want empty (crypto.ts:36-53 returns null)", got)
	}
}

func TestRealtimeJSONStringifyCompatibility(t *testing.T) {
	// Go's encoder escapes <, > and & by default; JSON.stringify does not.
	payload, err := marshalJSON(map[string]string{"html": "<p>a & b</p>"})
	if err != nil {
		t.Fatalf("marshalJSON: %v", err)
	}
	var decoded map[string]string
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("payload is not valid JSON: %v", err)
	}
	if decoded["html"] != "<p>a & b</p>" {
		t.Fatalf("round trip = %q, want the original string", decoded["html"])
	}
	if want := `{"html":"<p>a & b</p>"}`; string(payload) != want {
		t.Fatalf("payload = %s, want %s", payload, want)
	}
}
