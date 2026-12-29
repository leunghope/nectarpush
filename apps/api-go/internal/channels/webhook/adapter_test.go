package webhook

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
)

// str returns a pointer to value for the optional Message fields.
func str(value string) *string { return &value }

// newAdapter builds an adapter whose HTTP client is the test client; New()
// itself is exercised separately.
func newAdapter() *adapter { return New().(*adapter) }

type received struct {
	method      string
	contentType string
	body        string
}

// serve starts a server that records the single request it receives and replies
// with status/body. Every expectation of "the request shape" is asserted against
// the captured request, not against the adapter's internals.
func serve(t *testing.T, status int, body string) (*httptest.Server, *received) {
	t.Helper()
	captured := &received{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		captured.method = r.Method
		captured.contentType = r.Header.Get("content-type")
		captured.body = string(payload)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server, captured
}

func TestTypeMatchesRegistryConstant(t *testing.T) {
	if got := newAdapter().Type(); got != channels.TypeWebhook {
		t.Fatalf("Type() = %q, want %q", got, channels.TypeWebhook)
	}
	if got := newAdapter().Type(); got != "webhook" {
		t.Fatalf("Type() = %q, want the wire value \"webhook\"", got)
	}
}

func TestSendMissingURLHasNoLatency(t *testing.T) {
	result := newAdapter().Send(context.Background(), map[string]string{}, channels.Message{}, channels.SendContext{})
	if result.Success {
		t.Fatal("Success = true, want false")
	}
	if result.Message != "缺少请求地址" {
		t.Fatalf("Message = %q, want %q", result.Message, "缺少请求地址")
	}
	// Node returns before withLatency, so latencyMs is undefined rather than 0.
	if result.LatencyMS != nil {
		t.Fatalf("LatencyMS = %d, want nil (missing url returns before withLatency)", *result.LatencyMS)
	}
	if result.Raw != nil {
		t.Fatalf("Raw = %q, want nil", *result.Raw)
	}
}

func TestSendDefaultTemplate(t *testing.T) {
	server, captured := serve(t, http.StatusOK, "ok")
	result := newAdapter().Send(context.Background(), map[string]string{
		"url": server.URL,
	}, channels.Message{
		Title:       str("标题"),
		Description: str("描述"),
	}, channels.SendContext{})

	if !result.Success {
		t.Fatalf("Success = false, Message = %q", result.Message)
	}
	if captured.method != http.MethodPost {
		t.Fatalf("method = %q, want POST", captured.method)
	}
	if captured.contentType != "application/json" {
		t.Fatalf("content-type = %q, want application/json", captured.contentType)
	}
	// The template is sent verbatim: no JSON re-serialisation, spaces preserved.
	if want := `{"text": "标题 描述"}`; captured.body != want {
		t.Fatalf("body = %q, want %q", captured.body, want)
	}
	if result.Raw == nil || *result.Raw != "ok" {
		t.Fatalf("Raw = %v, want \"ok\"", result.Raw)
	}
	if result.Message != "" {
		t.Fatalf("Message = %q, want empty on success", result.Message)
	}
	if result.LatencyMS == nil {
		t.Fatal("LatencyMS = nil, want a measurement wrapped by withLatency")
	}
}

func TestSendFillsAllFiveVariables(t *testing.T) {
	server, captured := serve(t, http.StatusOK, `{"errcode":0}`)
	result := newAdapter().Send(context.Background(), map[string]string{
		"url":   server.URL,
		"other": "$title|$description|$content|$url|$to",
	}, channels.Message{
		Title:       str("T"),
		Description: str("D"),
		Content:     str("C"),
		URL:         str("U"),
	}, channels.SendContext{OverrideTo: str("to1")})

	if !result.Success {
		t.Fatalf("Success = false, Message = %q", result.Message)
	}
	if want := "T|D|C|U|to1"; captured.body != want {
		t.Fatalf("body = %q, want %q", captured.body, want)
	}
}

func TestSendAbsentFieldsSubstituteEmptyString(t *testing.T) {
	server, captured := serve(t, http.StatusOK, "")
	result := newAdapter().Send(context.Background(), map[string]string{
		"url":   server.URL,
		"other": "[$title][$description][$content][$url][$to]",
	}, channels.Message{}, channels.SendContext{})

	if !result.Success {
		t.Fatalf("Success = false, Message = %q", result.Message)
	}
	// `esc(msg.x ?? '')` renders absent fields as the empty string, and empty
	// bodies still count as a successful POST.
	if want := "[][][][][]"; captured.body != want {
		t.Fatalf("body = %q, want %q", captured.body, want)
	}
}

func TestSendEscapesQuotesAndNewlines(t *testing.T) {
	server, captured := serve(t, http.StatusOK, "")
	result := newAdapter().Send(context.Background(), map[string]string{
		"url":   server.URL,
		"other": `{"t":"$title","d":"$description"}`,
	}, channels.Message{
		Title:       str("a\"b"),
		Description: str("x\ny"),
	}, channels.SendContext{})

	if !result.Success {
		t.Fatalf("Success = false, Message = %q", result.Message)
	}
	// esc only escapes `"` and newline -> "\n" two literal characters.
	if want := `{"t":"a\"b","d":"x\ny"}`; captured.body != want {
		t.Fatalf("body = %q, want %q", captured.body, want)
	}
}

func TestSendResubstitutesEarlierValues(t *testing.T) {
	// Node replaces variables in order title, description, content, url, to, so a
	// title that itself looks like "$url" is replaced during the url pass.
	server, captured := serve(t, http.StatusOK, "")
	result := newAdapter().Send(context.Background(), map[string]string{
		"url":   server.URL,
		"other": "$title",
	}, channels.Message{Title: str("$url"), URL: str("U")}, channels.SendContext{})

	if !result.Success {
		t.Fatalf("Success = false, Message = %q", result.Message)
	}
	if captured.body != "U" {
		t.Fatalf("body = %q, want %q (a $url inside the title is substituted again)", captured.body, "U")
	}

	server, captured = serve(t, http.StatusOK, "")
	result = newAdapter().Send(context.Background(), map[string]string{
		"url":   server.URL,
		"other": "$content",
	}, channels.Message{Content: str("$to")}, channels.SendContext{OverrideTo: str("OVER")})
	if !result.Success {
		t.Fatalf("Success = false, Message = %q", result.Message)
	}
	if captured.body != "OVER" {
		t.Fatalf("body = %q, want %q (a $to inside the content is substituted again)", captured.body, "OVER")
	}
}

func TestSendExpandsJSReplacementPatterns(t *testing.T) {
	// Values are replacement *patterns*, not literal text: replaceAll expands
	// $$, $&, $` and $' inside whatever the user's field contains. These golden
	// values were produced with node's String.prototype.replaceAll.
	cases := []struct{ name, title, want string }{
		{"match", "$&", "$title"},
		{"dollar", "$$", "$"},
		{"prefix", "$`", ""},
		{"suffix", "$'", ""},
		{"groups", "$1$2", "$1$2"},
		{"plain brace", "}", "}"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			server, captured := serve(t, http.StatusOK, "")
			result := newAdapter().Send(context.Background(), map[string]string{
				"url":   server.URL,
				"other": "$title",
			}, channels.Message{Title: str(testCase.title)}, channels.SendContext{})
			if !result.Success {
				t.Fatalf("Success = false, Message = %q", result.Message)
			}
			if captured.body != testCase.want {
				t.Fatalf("title %q -> body %q, want %q", testCase.title, captured.body, testCase.want)
			}
		})
	}
}

func TestSendTrimsTemplateFallback(t *testing.T) {
	// cfg.other?.trim() || default: a blank template falls back to the default.
	server, captured := serve(t, http.StatusOK, "")
	result := newAdapter().Send(context.Background(), map[string]string{
		"url":   server.URL,
		"other": "   ",
	}, channels.Message{Title: str("T"), Description: str("D")}, channels.SendContext{})

	if !result.Success {
		t.Fatalf("Success = false, Message = %q", result.Message)
	}
	if want := `{"text": "T D"}`; captured.body != want {
		t.Fatalf("body = %q, want the filled default template %q", captured.body, want)
	}

	// A non-blank template keeps its inner text but loses surrounding blanks.
	server, captured = serve(t, http.StatusOK, "")
	result = newAdapter().Send(context.Background(), map[string]string{
		"url":   server.URL,
		"other": "  $title  ",
	}, channels.Message{Title: str("T")}, channels.SendContext{})
	if !result.Success {
		t.Fatalf("Success = false, Message = %q", result.Message)
	}
	if captured.body != "T" {
		t.Fatalf("body = %q, want %q", captured.body, "T")
	}
}

func TestSendNon2xx(t *testing.T) {
	server, _ := serve(t, http.StatusInternalServerError, "boom")
	result := newAdapter().Send(context.Background(), map[string]string{
		"url": server.URL,
	}, channels.Message{Title: str("T")}, channels.SendContext{})

	if result.Success {
		t.Fatal("Success = true, want false for a 500")
	}
	if want := "Webhook 通道返回 500"; result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
	if result.Raw == nil || *result.Raw != "boom" {
		t.Fatalf("Raw = %v, want \"boom\"", result.Raw)
	}
	if result.LatencyMS == nil {
		t.Fatal("LatencyMS = nil, want a measurement")
	}
}

func TestSendNon2xxKeepsEmptyRaw(t *testing.T) {
	server, _ := serve(t, http.StatusBadGateway, "")
	result := newAdapter().Send(context.Background(), map[string]string{
		"url": server.URL,
	}, channels.Message{}, channels.SendContext{})

	if result.Success {
		t.Fatal("Success = true, want false")
	}
	if want := "Webhook 通道返回 502"; result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
	// On the failure branch Node always sets raw (possibly ""), unlike the
	// success branch which falls back to "(status)".
	if result.Raw == nil || *result.Raw != "" {
		t.Fatalf("Raw = %v, want a pointer to the empty string", result.Raw)
	}
}

func TestSendEmptySuccessBodyUsesStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	result := newAdapter().Send(context.Background(), map[string]string{
		"url": server.URL,
	}, channels.Message{}, channels.SendContext{})

	if !result.Success {
		t.Fatalf("Success = false, Message = %q", result.Message)
	}
	if result.Raw == nil || *result.Raw != "(204)" {
		t.Fatalf("Raw = %v, want \"(204)\"", result.Raw)
	}
}

func TestSendTruncatesRawTo500UTF16Units(t *testing.T) {
	cases := []struct {
		name string
		body string
		want int // runes expected after the cut
	}{
		{"ascii", strings.Repeat("x", 600), 500},
		{"chinese", strings.Repeat("汉", 600), 500},
		// Each emoji is two UTF-16 code units, so 500 units fit 250 emoji; a
		// byte-based truncation would return 166 and a rune-based one 300.
		{"emoji", strings.Repeat("😀", 300), 250},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			server, _ := serve(t, http.StatusOK, testCase.body)
			result := newAdapter().Send(context.Background(), map[string]string{
				"url": server.URL,
			}, channels.Message{}, channels.SendContext{})
			if !result.Success {
				t.Fatalf("Success = false, Message = %q", result.Message)
			}
			if result.Raw == nil {
				t.Fatal("Raw = nil")
			}
			if got := len([]rune(*result.Raw)); got != testCase.want {
				t.Fatalf("raw runes = %d, want %d", got, testCase.want)
			}
			if units := len(utf16Units(*result.Raw)); units > 500 {
				t.Fatalf("raw UTF-16 units = %d, want <= 500", units)
			}
		})
	}
}

// utf16Units is a test-only view of a string as UTF-16 code units.
func utf16Units(value string) []uint16 {
	return utf16.Encode([]rune(value))
}

func TestSendTransportError(t *testing.T) {
	// A closed listener makes the dial fail, which Node surfaces as
	// TypeError("fetch failed").
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := server.URL
	server.Close()

	result := newAdapter().Send(context.Background(), map[string]string{"url": url}, channels.Message{}, channels.SendContext{})

	if result.Success {
		t.Fatal("Success = true, want false")
	}
	if want := "Webhook 通道发送失败：fetch failed"; result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
	if result.Raw != nil {
		t.Fatalf("Raw = %v, want nil on a transport error", result.Raw)
	}
	if result.LatencyMS == nil {
		t.Fatal("LatencyMS = nil, want a measurement")
	}
}

func TestSendTimeoutError(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(func() {
		close(release)
		server.Close()
	})

	// requestTimeout itself is 10s; a client-side deadline keeps the test fast and
	// exercises the same net.Error.Timeout() path the real AbortSignal produces.
	custom := &adapter{client: &http.Client{Timeout: 50 * time.Millisecond}}
	result := custom.Send(context.Background(), map[string]string{"url": server.URL}, channels.Message{}, channels.SendContext{})

	if result.Success {
		t.Fatal("Success = true, want false")
	}
	if want := "Webhook 通道发送失败：The operation was aborted due to timeout"; result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
}

func TestSendUnparseableURL(t *testing.T) {
	result := newAdapter().Send(context.Background(), map[string]string{
		"url": "not a url",
	}, channels.Message{}, channels.SendContext{})

	if result.Success {
		t.Fatal("Success = true, want false")
	}
	if want := "Webhook 通道发送失败：Failed to parse URL from not a url"; result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
}

func TestSendCancelledContext(t *testing.T) {
	server, _ := serve(t, http.StatusOK, "ok")
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	result := newAdapter().Send(cancelled, map[string]string{"url": server.URL}, channels.Message{}, channels.SendContext{})
	if result.Success {
		t.Fatal("Success = true, want false")
	}
	// A user-visible failure text, not a Go-specific "context canceled".
	if want := "Webhook 通道发送失败：fetch failed"; result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
}
