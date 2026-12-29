package channels

// Tests for the static channel-adapter registry (T3.0).
//
// The registry feeds GET /api/channels/types, which the frontend uses to render
// every channel form. A missing field, a changed label or a reordered entry
// breaks that form silently, so the checks here are deliberately strict:
//
//   - the 16 types and their order are pinned as literals (they must match
//     apps/api/src/channels/registry.ts:23-39),
//   - the whole descriptor payload is deep-compared against a golden file
//     captured from the live Node endpoint
//     (testdata/channels-types.golden.json, see t3.0-run.txt for the command),
//   - the shape invariants (non-empty display name, valid enums, always-present
//     config_schema.fields/guide) are asserted per entry.
//
// TestChannelsContractGo mirrors the Node contract spec
// apps/api/test/contract.e2e.spec.ts:197 ("channels (contract: ...)") with the
// stage-3 §0 `[go]` suffix so the two suites can be diffed by name.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// goldenPath is the Node capture of GET /api/channels/types (200, root session).
const goldenPath = "testdata/channels-types.golden.json"

// nodeOrder is the adapter registration order from
// apps/api/src/channels/registry.ts:23-39. Hard-coded on purpose: computing it
// from the registry would make the test tautological.
var nodeOrder = []string{
	"email",
	"telegram",
	"discord",
	"ding",
	"lark",
	"bark",
	"webhook",
	"client",
	"group",
	"none",
	"test",
	"corp_app",
	"corp",
	"lark_app",
	"one_bot",
	"tencent_alarm",
}

// encodePayload serializes v the way internal/http.writeEnvelopeJSON does:
// HTML escaping disabled and no trailing newline. Using the same encoder keeps
// the golden comparison honest about characters such as &, < and >.
func encodePayload(t *testing.T, v any) []byte {
	t.Helper()
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		t.Fatalf("encode payload: %v", err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

func TestChannelTypesCountAndOrder(t *testing.T) {
	list := List()
	if len(list) != 16 {
		t.Fatalf("registry has %d channel types, want 16", len(list))
	}
	if len(nodeOrder) != len(list) {
		t.Fatalf("nodeOrder has %d entries, registry has %d", len(nodeOrder), len(list))
	}
	got := make([]string, 0, len(list))
	seen := make(map[string]bool, len(list))
	for _, d := range list {
		if seen[d.Type] {
			t.Errorf("duplicate channel type %q", d.Type)
		}
		seen[d.Type] = true
		got = append(got, d.Type)
	}
	for i := range nodeOrder {
		if got[i] != nodeOrder[i] {
			t.Errorf("order[%d] = %q, want %q (registry.ts order)", i, got[i], nodeOrder[i])
		}
	}
}

// TestChannelsContractGo mirrors the Node contract test
// "types returns 16 descriptors with form-driving schema" (contract.e2e.spec.ts:198).
func TestChannelsContractGo(t *testing.T) {
	payload := ListTypes()
	t.Run("types returns 16 descriptors with form-driving schema [go]", func(t *testing.T) {
		data := payload
		if data.Total != 16 {
			t.Errorf("total = %d, want 16", data.Total)
		}
		if len(data.Items) != 16 {
			t.Fatalf("items length = %d, want 16", len(data.Items))
		}

		tg := findType(t, data.Items, "telegram")
		if tg.DisplayName != "Telegram" {
			t.Errorf("telegram display_name = %q, want %q", tg.DisplayName, "Telegram")
		}
		if tg.Status != "core" {
			t.Errorf("telegram status = %q, want core", tg.Status)
		}
		if tg.Capabilities.ToMode != "chat" {
			t.Errorf("telegram capabilities.to_mode = %q, want chat", tg.Capabilities.ToMode)
		}
		secretField := findField(t, tg, "secret")
		if !secretField.Secret || secretField.Type != FieldTypePassword {
			t.Errorf("telegram secret field = {secret:%v type:%q}, want {secret:true type:password}",
				secretField.Secret, secretField.Type)
		}

		// one_bot naming (G-01): never one_api.
		if _, ok := Get("one_bot"); !ok {
			t.Error("one_bot type missing")
		}
		if _, ok := Get("one_api"); ok {
			t.Error("one_api type must not exist (G-01: OneBot type is one_bot)")
		}
		if _, ok := Get(TypeEmail); !ok {
			t.Error("email type missing")
		}

		// Stage 13: 5 promoted skeleton channels are core; tencent_alarm stays draft.
		for _, channelType := range []string{"test", "corp_app", "corp", "lark_app", "one_bot"} {
			if d := findType(t, data.Items, channelType); d.Status != StatusCore {
				t.Errorf("%s status = %q, want core", channelType, d.Status)
			}
		}
		if d := findType(t, data.Items, "tencent_alarm"); d.Status != StatusDraft {
			t.Errorf("tencent_alarm status = %q, want draft", d.Status)
		}

		// Stage 13: semantic config fields are exposed to the frontend form.
		requiredField := func(channelType, key string) {
			t.Helper()
			f := findField(t, findType(t, data.Items, channelType), key)
			if !f.Required {
				t.Errorf("%s.%s required = false, want true", channelType, key)
			}
		}
		hasField := func(channelType, key string) {
			t.Helper()
			findField(t, findType(t, data.Items, channelType), key)
		}
		requiredField("test", "template_id")
		hasField("corp_app", "to_user")
		hasField("corp_app", "msg_type")
		hasField("corp", "mentioned")
		hasField("lark_app", "receive_id_type")
		requiredField("lark_app", "receive_id")
		hasField("lark_app", "msg_type")
		hasField("one_bot", "target_type")
	})
}

// TestListTypesMatchesNodeGolden deep-compares the payload against the live Node
// response. It is the check that catches field-level drift the hand-written
// assertions above cannot: a changed Chinese label, a lost `help`, an extra
// null key or a reordered item.
func TestListTypesMatchesNodeGolden(t *testing.T) {
	raw, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read golden %s: %v", goldenPath, err)
	}
	var goldenEnv map[string]any
	if err := json.Unmarshal(raw, &goldenEnv); err != nil {
		t.Fatalf("unmarshal golden envelope: %v", err)
	}
	// The Node envelope is exactly {success,message,data} (envelope.interceptor.ts).
	keys := make([]string, 0, len(goldenEnv))
	for k := range goldenEnv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if got, want := strings.Join(keys, ","), "data,message,success"; got != want {
		t.Errorf("golden envelope keys = %q, want %q", got, want)
	}
	if ok, _ := goldenEnv["success"].(bool); !ok {
		t.Errorf("golden success = %v, want true", goldenEnv["success"])
	}
	// EnvelopeInterceptor emits message:'' for controller returns without an
	// explicit message, and ChannelsController.types() has none.
	if msg, _ := goldenEnv["message"].(string); msg != "" {
		t.Errorf("golden message = %v, want empty string", goldenEnv["message"])
	}

	goPayload := encodePayload(t, ListTypes())
	var goData any
	if err := json.Unmarshal(goPayload, &goData); err != nil {
		t.Fatalf("unmarshal go payload: %v", err)
	}

	if diffs := diffJSON("data", goldenEnv["data"], goData); len(diffs) > 0 {
		for _, d := range diffs {
			t.Errorf("golden mismatch: %s", d)
		}
	}
}

// TestDescriptorInvariants asserts the shape rules the frontend relies on, so a
// future channel addition cannot ship a half-filled descriptor.
func TestDescriptorInvariants(t *testing.T) {
	validStatus := map[string]bool{StatusCore: true, StatusDraft: true}
	validToMode := map[string]bool{
		ToModeRecipient: true, ToModeMention: true, ToModeChat: true, ToModeNone: true,
	}
	validFieldType := map[string]bool{
		FieldTypeString: true, FieldTypePassword: true, FieldTypeNumber: true,
		FieldTypeBoolean: true, FieldTypeSelect: true, FieldTypeMultiselect: true,
		FieldTypeTextarea: true,
	}
	for _, d := range List() {
		if d.Type == "" {
			t.Errorf("descriptor has empty type (display name %q)", d.DisplayName)
		}
		if d.DisplayName == "" {
			t.Errorf("%s: empty display_name", d.Type)
		}
		if !validStatus[d.Status] {
			t.Errorf("%s: status = %q, want core|draft", d.Type, d.Status)
		}
		if !validToMode[d.Capabilities.ToMode] {
			t.Errorf("%s: to_mode = %q, want recipient|@mention|chat|none",
				d.Type, d.Capabilities.ToMode)
		}
		// guide is optional in the contract but present for all 16 today.
		if d.Guide == nil {
			t.Errorf("%s: guide is nil (all current types have a guide)", d.Type)
		} else if d.Guide.Summary == "" {
			t.Errorf("%s: guide.summary is empty", d.Type)
		}
		// config_schema.fields must always serialize as an array (none => []).
		if d.ConfigSchema.Fields == nil {
			t.Errorf("%s: config_schema.fields is nil, want a (possibly empty) array", d.Type)
		}
		for _, f := range d.ConfigSchema.Fields {
			if f.Key == "" || f.Label == "" || f.Type == "" {
				t.Errorf("%s: field %+v has empty key/label/type", d.Type, f)
			}
			if !validFieldType[f.Type] {
				t.Errorf("%s.%s: type = %q, not a contract field type", d.Type, f.Key, f.Type)
			}
			if f.Options != nil && len(f.Options) == 0 {
				t.Errorf("%s.%s: empty options array, want nil or values", d.Type, f.Key)
			}
			if f.OptionsSource != "" && f.OptionsSource != OptionsSourceChannels {
				t.Errorf("%s.%s: options_source = %q, want %q",
					d.Type, f.Key, f.OptionsSource, OptionsSourceChannels)
			}
		}
	}
	// The only adapter without configuration: `none` (persist-only channel).
	if d, ok := Get(TypeNone); !ok {
		t.Error("none type missing")
	} else if len(d.ConfigSchema.Fields) != 0 {
		t.Errorf("none config_schema.fields = %d, want 0", len(d.ConfigSchema.Fields))
	}
	if d, ok := Get(TypeNone); ok && !d.Hidden {
		t.Error("none hidden = false, want true (removed from the new-channel list)")
	}
}

// TestConfigFieldOptionalKeys exercises the null-omission rule that shapes the
// JSON: Node only includes optional field members when they are set, and our
// pointers must therefore carry `omitempty`.
func TestConfigFieldOptionalKeys(t *testing.T) {
	payload := encodePayload(t, findType(t, List(), TypeEmail)) // email
	var email map[string]any
	if err := json.Unmarshal(payload, &email); err != nil {
		t.Fatalf("unmarshal email descriptor: %v", err)
	}
	fields := email["config_schema"].(map[string]any)["fields"].([]any)
	field := fields[0].(map[string]any)
	for _, key := range []string{"key", "label", "type", "required", "secret", "placeholder"} {
		if _, ok := field[key]; !ok {
			t.Errorf("email.account_id missing key %q", key)
		}
	}
	for _, key := range []string{"help", "default", "options", "options_source"} {
		if _, ok := field[key]; ok {
			t.Errorf("email.account_id has key %q, but Node omits unset optional members", key)
		}
	}

	// `none` has no fields; it must serialize as [] rather than null or omitted.
	nonePayload := encodePayload(t, findType(t, List(), TypeNone))
	var none map[string]any
	if err := json.Unmarshal(nonePayload, &none); err != nil {
		t.Fatalf("unmarshal none descriptor: %v", err)
	}
	noneFields, ok := none["config_schema"].(map[string]any)["fields"].([]any)
	if !ok {
		t.Fatalf("none config_schema.fields = %T, want []", none["config_schema"].(map[string]any)["fields"])
	}
	if len(noneFields) != 0 {
		t.Errorf("none config_schema.fields = %d, want 0", len(noneFields))
	}
	if hidden, _ := none["hidden"].(bool); !hidden {
		t.Error("none hidden = false, want true")
	}
}

// TestListReturnsCopy guards the registry against accidental reordering by a
// caller (stage 4 will call List for metadata lookups).
func TestListReturnsCopy(t *testing.T) {
	first := List()
	first[0] = Descriptor{Type: "mutated"}
	if got := List()[0].Type; got != TypeEmail {
		t.Errorf("registry was mutated through the returned slice: first = %q", got)
	}
}

func TestGet(t *testing.T) {
	for _, channelType := range nodeOrder {
		d, ok := Get(channelType)
		if !ok {
			t.Errorf("Get(%q) = not found", channelType)
			continue
		}
		if d.Type != channelType {
			t.Errorf("Get(%q) returned descriptor for %q", channelType, d.Type)
		}
	}
	if _, ok := Get("does_not_exist"); ok {
		t.Error(`Get("does_not_exist") found an entry, want false`)
	}
}

func findType(t *testing.T, items []Descriptor, channelType string) Descriptor {
	t.Helper()
	for _, d := range items {
		if d.Type == channelType {
			return d
		}
	}
	t.Fatalf("channel type %q not found", channelType)
	return Descriptor{}
}

func findField(t *testing.T, d Descriptor, key string) ConfigField {
	t.Helper()
	for _, f := range d.ConfigSchema.Fields {
		if f.Key == key {
			return f
		}
	}
	t.Fatalf("%s: config field %q not found", d.Type, key)
	return ConfigField{}
}

// diffJSON walks two decoded JSON values and reports differing paths in a form
// that names the exact field ("data.items[1].display_name"), because a bare
// DeepEqual failure on a 16-entry payload is unreadable.
func diffJSON(path string, want, got any) []string {
	switch wantValue := want.(type) {
	case map[string]any:
		gotValue, ok := got.(map[string]any)
		if !ok {
			return []string{fmt.Sprintf("%s: type %T != %T", path, want, got)}
		}
		var diffs []string
		for key, wv := range wantValue {
			gv, present := gotValue[key]
			if !present {
				diffs = append(diffs, fmt.Sprintf("%s.%s: missing in Go payload", path, key))
				continue
			}
			diffs = append(diffs, diffJSON(path+"."+key, wv, gv)...)
		}
		for key := range gotValue {
			if _, present := wantValue[key]; !present {
				diffs = append(diffs, fmt.Sprintf("%s.%s: unexpected key in Go payload", path, key))
			}
		}
		return diffs
	case []any:
		gotValue, ok := got.([]any)
		if !ok {
			return []string{fmt.Sprintf("%s: type %T != %T", path, want, got)}
		}
		if len(wantValue) != len(gotValue) {
			return []string{fmt.Sprintf("%s: length %d != %d", path, len(wantValue), len(gotValue))}
		}
		var diffs []string
		for i := range wantValue {
			diffs = append(diffs, diffJSON(fmt.Sprintf("%s[%d]", path, i), wantValue[i], gotValue[i])...)
		}
		return diffs
	default:
		if !reflect.DeepEqual(want, got) {
			return []string{fmt.Sprintf("%s: %v != %v", path, want, got)}
		}
		return nil
	}
}
