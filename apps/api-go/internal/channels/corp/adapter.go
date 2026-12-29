// Package corp is the WeCom (企业微信) group-robot channel adapter.
//
// Node counterpart: apps/api/src/channels/corp/corp.adapter.ts (CorpAdapter).
// This channel is a plain inbound webhook: no access token, no retry. The only
// interesting behaviour is the markdown/text downgrade — WeCom markdown cannot
// @ anyone, so a non-empty `mentioned` list switches the whole message to a text
// payload carrying `mentioned_list`.
package corp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/channelutil"
)

// requestTimeout mirrors httpPostJson's default timeoutMs of 10_000.
const requestTimeout = 10 * time.Second

// rawLimit / messageLimit mirror the two slice() calls in corp.adapter.ts:55-56.
const (
	rawLimit     = 500
	messageLimit = 200
)

// configField mirrors the subset of ConfigField that missingConfigMessage reads.
type configField struct {
	key      string
	label    string
	required bool
}

// configSchema mirrors CorpAdapter.configSchema (corp.adapter.ts:20-31).
// `mentioned` is optional, so only `url` can be reported missing.
var configSchema = []configField{
	{key: "url", label: "Webhook 地址", required: true},
	{key: "mentioned", label: "@ 成员", required: false},
}

// adapter is the stateless group-robot sender.
type adapter struct {
	client *http.Client
}

// New returns the corp adapter.
func New() channels.Adapter { return &adapter{client: &http.Client{}} }

// Type implements channels.Adapter.
func (adapter) Type() string { return channels.TypeCorp }

// Send implements channels.Adapter, following CorpAdapter.send:
//
//	missing config -> 缺少 Webhook 地址，请在通道设置中补全 (no latency)
//	mentioned?     -> msgtype=text + mentioned_list : msgtype=markdown
//	errcode === 0  -> success with raw (first 500 units of the response body)
func (a *adapter) Send(ctx context.Context, cfg map[string]string, msg channels.Message, sc channels.SendContext) channels.Result {
	if missing := missingConfigMessage(cfg); missing != "" {
		return channels.Result{Success: false, Message: missing}
	}

	text := channelutil.RenderText(msg)
	mentioned := strings.TrimSpace(cfg["mentioned"])
	mentionedList := splitMentions(mentioned)
	// WeCom markdown cannot mention anyone: with a mention list we downgrade to
	// text + mentioned_list.
	var body string
	if len(mentionedList) > 0 {
		body = textPayload(text, mentionedList)
	} else {
		body = markdownPayload(text)
	}

	return channelutil.WithLatency(func() channels.Result {
		reply := a.post(ctx, cfg["url"], body)
		if reply.err != nil {
			return channels.Result{Success: false, Message: "企业微信群机器人发送失败：" + fetchErrorText(reply.err)}
		}
		// `const errcode = r.json?.errcode`: a body that is not a JSON object, or
		// that omits errcode, yields undefined and therefore the failure branch.
		if errcode, ok := reply.errcode(); ok && errcode == 0 {
			raw := channelutil.JsSlice(reply.body, rawLimit)
			return channels.Result{Success: true, Raw: &raw}
		}
		raw := channelutil.JsSlice(reply.body, rawLimit)
		return channels.Result{
			Success: false,
			Message: "企业微信群机器人返回错误：" + channelutil.JsSlice(reply.body, messageLimit),
			Raw:     &raw,
		}
	})
}

// splitMentions mirrors
// `mentioned.split('|').map(s => s.trim()).filter(Boolean)`.
func splitMentions(mentioned string) []string {
	if mentioned == "" {
		return nil
	}
	parts := strings.Split(mentioned, "|")
	list := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			list = append(list, trimmed)
		}
	}
	return list
}

// textPayload is `{ msgtype: 'text', text: { content, mentioned_list } }` with
// Node's key insertion order preserved.
func textPayload(text string, mentionedList []string) string {
	var builder strings.Builder
	builder.Grow(len(text) + 64)
	builder.WriteString(`{"msgtype":"text","text":{"content":`)
	builder.WriteString(channelutil.JsQuote(text))
	builder.WriteString(`,"mentioned_list":[`)
	for index, mention := range mentionedList {
		if index > 0 {
			builder.WriteByte(',')
		}
		builder.WriteString(channelutil.JsQuote(mention))
	}
	builder.WriteString(`]}}`)
	return builder.String()
}

// markdownPayload is `{ msgtype: 'markdown', markdown: { content } }`.
func markdownPayload(text string) string {
	return `{"msgtype":"markdown","markdown":{"content":` + channelutil.JsQuote(text) + `}}`
}

// jSONReply is the subset of httpPostJson's result this adapter reads.
type jSONReply struct {
	status int
	body   string
	parsed any
	err    error
}

// errcode implements `(r.json as {errcode?: number})?.errcode` under JS strict
// comparison: only a JSON number equal to 0 counts. `"0"`, 0.5, null, absent and
// a non-object body all report ok=false.
func (r jSONReply) errcode() (float64, bool) {
	object, ok := r.parsed.(map[string]any)
	if !ok {
		return 0, false
	}
	number, ok := object["errcode"].(float64)
	if !ok {
		return 0, false
	}
	return number, true
}

// post mirrors httpPostJson: POST JSON, read the body as text, parse it as JSON
// but never fail on a non-JSON body (Node's helper swallows the parse error and
// reports json=null).
func (a *adapter) post(ctx context.Context, target, body string) jSONReply {
	parsed, err := url.Parse(target)
	if err != nil || !parsed.IsAbs() {
		return jSONReply{err: urlParseError{target: target}}
	}

	requestCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	request, err := http.NewRequestWithContext(requestCtx, http.MethodPost, target, strings.NewReader(body))
	if err != nil {
		return jSONReply{err: urlParseError{target: target}}
	}
	request.Header.Set("content-type", "application/json")

	client := a.client
	if client == nil {
		client = &http.Client{}
	}
	response, err := client.Do(request)
	if err != nil {
		return jSONReply{err: err}
	}
	defer func() { _ = response.Body.Close() }()

	payload, err := io.ReadAll(response.Body)
	if err != nil {
		return jSONReply{err: err}
	}
	reply := jSONReply{status: response.StatusCode, body: string(payload)}
	var decoded any
	if err := json.Unmarshal(payload, &decoded); err == nil {
		reply.parsed = decoded
	}
	return reply
}

// missingConfigMessage mirrors missingConfigMessage() in adapter.base.ts:54-58.
func missingConfigMessage(cfg map[string]string) string {
	missing := make([]string, 0, len(configSchema))
	for _, schemaField := range configSchema {
		if schemaField.required && strings.TrimSpace(cfg[schemaField.key]) == "" {
			missing = append(missing, schemaField.label)
		}
	}
	if len(missing) == 0 {
		return ""
	}
	return "缺少 " + strings.Join(missing, "、") + "，请在通道设置中补全"
}

// urlParseError is a URL that fetch() refuses before issuing a request.
type urlParseError struct{ target string }

// Error renders Node's TypeError text.
func (e urlParseError) Error() string { return "Failed to parse URL from " + e.target }

// fetchErrorText renders a transport error the way Node's fetch reports it, as
// the adapter embeds e.message in the user-visible failure text.
func fetchErrorText(err error) string {
	var parseError urlParseError
	if errors.As(err, &parseError) {
		return parseError.Error()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "The operation was aborted due to timeout"
	}
	var netError net.Error
	if errors.As(err, &netError) && netError.Timeout() {
		return "The operation was aborted due to timeout"
	}
	return "fetch failed"
}
