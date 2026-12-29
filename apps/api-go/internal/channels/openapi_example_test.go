package channels

// Guards against contract drift between docs/openapi.yaml and the Go
// implementation (TD-03 / TD-02 follow-ups in docs/go-migration-exec/TECH-DEBT.md).
//
// Two things are pinned here:
//
//  1. GET /api/channels/types: the `example` payload in docs/openapi.yaml is not
//     covered by apps/api/test/contract.e2e.spec.ts (that spec hits the running
//     Node app, not the YAML text). It drifted once already (email account_id
//     label/required, ding secret required, one_bot description), so every key
//     present in the example is compared against the Node golden capture
//     testdata/channels-types.golden.json. The example is an excerpt — it may
//     omit fields — but it must not lie about the ones it shows.
//
//  2. POST /push/{username} and POST /api/v1/push/{username}: Node's
//     mergedBody() merges the whole query string into the body
//     (apps/api/src/modules/push/push.controller.ts:15), so both POST routes
//     accept the same 12 query fields as GET. They were previously documented
//     with only `token` and `async` (TD-02).
//
// The YAML reader below is a deliberately small block-mapping/sequence subset
// parser: the repo has no YAML dependency on the Go side (and adding one for a
// docs guard is not worth the supply-chain surface), so it understands exactly
// the constructs used by the two blocks under test and fails loudly on anything
// else instead of silently skipping the check.

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
)

const openapiPath = "../../../../docs/openapi.yaml"

// yamlLine is one non-blank, non-comment line of the parsed subset.
type yamlLine struct {
	indent int
	text   string
	num    int // 1-based line number in docs/openapi.yaml, for error messages
}

func loadOpenAPILines(t *testing.T) []yamlLine {
	t.Helper()
	raw, err := os.ReadFile(openapiPath)
	if err != nil {
		t.Fatalf("read %s: %v", openapiPath, err)
	}
	var out []yamlLine
	for i, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		out = append(out, yamlLine{indent: indent, text: strings.TrimRight(line[indent:], " "), num: i + 1})
	}
	return out
}

// blockAt returns the lines of the mapping value that starts at the line whose
// trimmed text equals key and whose indent equals indent, stopping at the first
// following line with an indent <= indent.
func blockAt(t *testing.T, lines []yamlLine, key string, indent int) []yamlLine {
	t.Helper()
	for i, line := range lines {
		if line.indent != indent || line.text != key {
			continue
		}
		var out []yamlLine
		for j := i + 1; j < len(lines) && lines[j].indent > indent; j++ {
			out = append(out, lines[j])
		}
		if len(out) == 0 {
			t.Fatalf("%s: %q at line %d has no nested block", openapiPath, key, line.num)
		}
		return out
	}
	t.Fatalf("%s: block %q at indent %d not found", openapiPath, key, indent)
	return nil
}

// yamlNode parses the block-mapping/sequence subset used by the pinned blocks.
type yamlNode struct {
	lines []yamlLine
	i     int
}

func parseYAMLSubset(t *testing.T, lines []yamlLine) any {
	t.Helper()
	p := &yamlNode{lines: lines}
	v := p.node(lines[0].indent)
	if p.i != len(p.lines) {
		t.Fatalf("%s: unparsed YAML at line %d: %q", openapiPath, p.lines[p.i].num, p.lines[p.i].text)
	}
	return v
}

func (p *yamlNode) node(indent int) any {
	if p.i >= len(p.lines) || p.lines[p.i].indent < indent {
		return nil
	}
	if strings.HasPrefix(p.lines[p.i].text, "-") {
		return p.sequence(p.lines[p.i].indent)
	}
	return p.mapping(p.lines[p.i].indent)
}

func (p *yamlNode) mapping(indent int) map[string]any {
	out := map[string]any{}
	for p.i < len(p.lines) {
		line := p.lines[p.i]
		if line.indent != indent || strings.HasPrefix(line.text, "-") {
			break
		}
		key, rest, ok := splitKey(line.text)
		if !ok {
			panic(fmt.Sprintf("%s: line %d is not a mapping entry: %q", openapiPath, line.num, line.text))
		}
		p.i++
		if rest == "" {
			if p.i < len(p.lines) && p.lines[p.i].indent > indent {
				out[key] = p.node(p.lines[p.i].indent)
			} else {
				out[key] = nil
			}
			continue
		}
		out[key] = parseFlowValue(rest)
	}
	return out
}

func (p *yamlNode) sequence(indent int) []any {
	var out []any
	for p.i < len(p.lines) {
		line := p.lines[p.i]
		if line.indent != indent || !strings.HasPrefix(line.text, "-") {
			break
		}
		item := strings.TrimSpace(strings.TrimPrefix(line.text, "-"))
		p.i++
		if item == "" {
			if p.i < len(p.lines) && p.lines[p.i].indent > indent {
				out = append(out, p.node(p.lines[p.i].indent))
			} else {
				out = append(out, nil)
			}
			continue
		}
		key, rest, isMap := splitKey(item)
		if !isMap {
			out = append(out, parseFlowValue(item))
			continue
		}
		// A mapping whose first key sits on the dash line; the remaining keys
		// are indented two spaces past the dash.
		m := map[string]any{}
		childIndent := indent + 2
		if rest == "" {
			if p.i < len(p.lines) && p.lines[p.i].indent > indent {
				m[key] = p.node(p.lines[p.i].indent)
			} else {
				m[key] = nil
			}
		} else {
			m[key] = parseFlowValue(rest)
		}
		for p.i < len(p.lines) && p.lines[p.i].indent == childIndent && !strings.HasPrefix(p.lines[p.i].text, "-") {
			line := p.lines[p.i]
			k, r, ok := splitKey(line.text)
			if !ok {
				panic(fmt.Sprintf("%s: line %d is not a mapping entry: %q", openapiPath, line.num, line.text))
			}
			p.i++
			if r == "" {
				if p.i < len(p.lines) && p.lines[p.i].indent > childIndent {
					m[k] = p.node(p.lines[p.i].indent)
				} else {
					m[k] = nil
				}
				continue
			}
			m[k] = parseFlowValue(r)
		}
		out = append(out, m)
	}
	return out
}

// splitKey splits "key: value" into key and value, ignoring colons inside
// quotes or flow collections. It reports false when the text is not a mapping
// entry (used by sequences of scalars such as "- 3").
func splitKey(s string) (string, string, bool) {
	depth := 0
	quote := byte(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == '{' || c == '[':
			depth++
		case c == '}' || c == ']':
			depth--
		case c == ':' && depth == 0:
			if i == len(s)-1 {
				return strings.TrimSpace(s[:i]), "", true
			}
			if s[i+1] == ' ' {
				return strings.TrimSpace(s[:i]), strings.TrimSpace(s[i+1:]), true
			}
		}
	}
	return "", "", false
}

func parseFlowValue(s string) any {
	s = strings.TrimSpace(s)
	switch {
	case s == "":
		return nil
	case s[0] == '{':
		m, rest, ok := parseFlowMap(s)
		if !ok || strings.TrimSpace(rest) != "" {
			panic(fmt.Sprintf("%s: cannot parse flow mapping: %q", openapiPath, s))
		}
		return m
	case s[0] == '[':
		list, rest, ok := parseFlowList(s)
		if !ok || strings.TrimSpace(rest) != "" {
			panic(fmt.Sprintf("%s: cannot parse flow sequence: %q", openapiPath, s))
		}
		return list
	case s[0] == '\'' || s[0] == '"':
		v, rest, ok := parseQuoted(s)
		if !ok || strings.TrimSpace(rest) != "" {
			panic(fmt.Sprintf("%s: unterminated quoted scalar: %q", openapiPath, s))
		}
		return v
	case s == "true":
		return true
	case s == "false":
		return false
	case s == "null" || s == "~":
		return nil
	}
	if isInteger(s) {
		var n int64
		for _, c := range s {
			n = n*10 + int64(c-'0')
		}
		return n
	}
	return s
}

func isInteger(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func parseQuoted(s string) (string, string, bool) {
	quote := s[0]
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		c := s[i]
		if quote == '\'' {
			if c == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					b.WriteByte('\'')
					i++
					continue
				}
				return b.String(), s[i+1:], true
			}
			b.WriteByte(c)
			continue
		}
		if c == '\\' && i+1 < len(s) {
			i++
			switch s[i] {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			default:
				b.WriteByte(s[i])
			}
			continue
		}
		if c == '"' {
			return b.String(), s[i+1:], true
		}
		b.WriteByte(c)
	}
	return "", "", false
}

// parseFlowMap parses "{k: v, k2: [a, b]}" (values may be scalars, quoted
// strings or nested flow collections) and returns the unconsumed remainder.
func parseFlowMap(s string) (map[string]any, string, bool) {
	if len(s) == 0 || s[0] != '{' {
		return nil, s, false
	}
	out := map[string]any{}
	i := 1
	for {
		for i < len(s) && (s[i] == ' ' || s[i] == ',') {
			i++
		}
		if i >= len(s) {
			return nil, s, false
		}
		if s[i] == '}' {
			return out, s[i+1:], true
		}
		keyStart := i
		quote := byte(0)
		for i < len(s) {
			c := s[i]
			if quote != 0 {
				if c == quote {
					quote = 0
				}
				i++
				continue
			}
			if c == '\'' || c == '"' {
				quote = c
				i++
				continue
			}
			if c == ':' {
				break
			}
			i++
		}
		if i >= len(s) {
			return nil, s, false
		}
		key := strings.TrimSpace(s[keyStart:i])
		if len(key) >= 2 && (key[0] == '\'' || key[0] == '"') {
			key = key[1 : len(key)-1]
		}
		i++ // skip ':'
		for i < len(s) && s[i] == ' ' {
			i++
		}
		valStart := i
		depth := 0
		quote = 0
		for i < len(s) {
			c := s[i]
			if quote != 0 {
				if c == quote {
					quote = 0
				}
				i++
				continue
			}
			switch c {
			case '\'', '"':
				quote = c
			case '{', '[':
				depth++
			case '}', ']':
				if depth == 0 {
					goto valueDone
				}
				depth--
			case ',':
				if depth == 0 {
					goto valueDone
				}
			}
			i++
		}
	valueDone:
		out[key] = parseFlowValue(s[valStart:i])
	}
}

func parseFlowList(s string) ([]any, string, bool) {
	if len(s) == 0 || s[0] != '[' {
		return nil, s, false
	}
	var out []any
	i := 1
	for {
		for i < len(s) && (s[i] == ' ' || s[i] == ',') {
			i++
		}
		if i >= len(s) {
			return nil, s, false
		}
		if s[i] == ']' {
			return out, s[i+1:], true
		}
		start := i
		depth := 0
		quote := byte(0)
		for i < len(s) {
			c := s[i]
			if quote != 0 {
				if c == quote {
					quote = 0
				}
				i++
				continue
			}
			switch c {
			case '\'', '"':
				quote = c
			case '{', '[':
				depth++
			case '}', ']':
				if depth == 0 {
					goto itemDone
				}
				depth--
			case ',':
				if depth == 0 {
					goto itemDone
				}
			}
			i++
		}
	itemDone:
		out = append(out, parseFlowValue(strings.TrimSpace(s[start:i])))
	}
}

// TestOpenAPIChannelsTypesExampleMatchesGolden pins the doc example against the
// Node golden (apps/api-go/internal/channels/testdata/channels-types.golden.json).
func TestOpenAPIChannelsTypesExampleMatchesGolden(t *testing.T) {
	lines := loadOpenAPILines(t)
	pathBlock := blockAt(t, lines, "/api/channels/types:", 2)
	exampleLines := blockAt(t, pathBlock, "example:", 14)
	parsed := parseYAMLSubset(t, exampleLines)
	root, ok := parsed.(map[string]any)
	if !ok {
		t.Fatalf("example block parsed as %T, want mapping", parsed)
	}

	goldenRaw, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read %s: %v", goldenPath, err)
	}
	var golden struct {
		Success bool `json:"success"`
		Data    struct {
			Total int              `json:"total"`
			Items []map[string]any `json:"items"`
		} `json:"data"`
	}
	dec := json.NewDecoder(strings.NewReader(string(goldenRaw)))
	dec.UseNumber()
	var generic map[string]any
	if err := dec.Decode(&generic); err != nil {
		t.Fatalf("decode golden: %v", err)
	}
	if err := json.Unmarshal(goldenRaw, &golden); err != nil {
		t.Fatalf("decode golden: %v", err)
	}

	if got := root["success"]; got != true {
		t.Errorf("example.success = %v, want true", got)
	}
	data, ok := root["data"].(map[string]any)
	if !ok {
		t.Fatalf("example.data parsed as %T, want mapping", root["data"])
	}
	total, ok := data["total"].(int64)
	if !ok || int(total) != golden.Data.Total {
		t.Errorf("example.data.total = %v, want %d", data["total"], golden.Data.Total)
	}
	if len(golden.Data.Items) != golden.Data.Total {
		t.Fatalf("golden total %d != %d items", golden.Data.Total, len(golden.Data.Items))
	}

	items, ok := data["items"].([]any)
	if !ok || len(items) == 0 {
		t.Fatalf("example.data.items parsed as %T, want non-empty sequence", data["items"])
	}

	goldenByType := map[string]map[string]any{}
	for _, item := range golden.Data.Items {
		typ, _ := item["type"].(string)
		goldenByType[typ] = item
	}

	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("example item parsed as %T, want mapping", raw)
		}
		typ, _ := item["type"].(string)
		if typ == "" {
			t.Fatalf("example item without type: %v", item)
		}
		reference, ok := goldenByType[typ]
		if !ok {
			t.Errorf("example documents channel type %q that the golden response does not contain", typ)
			continue
		}
		for _, key := range []string{"display_name", "status", "hidden", "capabilities"} {
			want, present := reference[key]
			if !present {
				t.Fatalf("golden item %q has no %q", typ, key)
			}
			if got, present := item[key]; !present {
				t.Errorf("example item %q is missing %q (golden: %v)", typ, key, want)
			} else if !equalJSONValue(got, want) {
				t.Errorf("example item %q %s = %v, want %v (from golden)", typ, key, got, want)
			}
		}

		// config_schema.fields is an excerpt: every documented field and every
		// documented key must match the implementation, extra golden keys are
		// allowed (the example intentionally stays short).
		schema, ok := item["config_schema"].(map[string]any)
		if !ok {
			continue
		}
		fields, ok := schema["fields"].([]any)
		if !ok {
			continue
		}
		goldenFields := map[string]map[string]any{}
		if ref, ok := reference["config_schema"].(map[string]any); ok {
			if refFields, ok := ref["fields"].([]any); ok {
				for _, f := range refFields {
					if fm, ok := f.(map[string]any); ok {
						if k, _ := fm["key"].(string); k != "" {
							goldenFields[k] = fm
						}
					}
				}
			}
		}
		for _, rawField := range fields {
			field, ok := rawField.(map[string]any)
			if !ok {
				t.Fatalf("example field parsed as %T, want mapping", rawField)
			}
			key, _ := field["key"].(string)
			if key == "" {
				t.Fatalf("example item %q has a config field without key: %v", typ, field)
			}
			goldenField, ok := goldenFields[key]
			if !ok {
				t.Errorf("example item %q documents config field %q that the golden response does not contain", typ, key)
				continue
			}
			for name, got := range field {
				want, present := goldenField[name]
				if !present {
					t.Errorf("example item %q field %q has %q=%v but the golden response has no such key", typ, key, name, got)
					continue
				}
				if !equalJSONValue(got, want) {
					t.Errorf("example item %q field %q %s = %v, want %v (from golden)", typ, key, name, got, want)
				}
			}
		}
	}
}

// equalJSONValue compares a value parsed by the YAML subset reader with a value
// decoded from JSON (which uses json.Number for numbers when UseNumber is set).
func equalJSONValue(a, b any) bool {
	return reflect.DeepEqual(normalizeJSONValue(a), normalizeJSONValue(b))
}

func normalizeJSONValue(v any) any {
	switch typed := v.(type) {
	case json.Number:
		if n, err := typed.Int64(); err == nil {
			return n
		}
		return typed.String()
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, item := range typed {
			out[k] = normalizeJSONValue(item)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = normalizeJSONValue(item)
		}
		return out
	default:
		return v
	}
}

var pushQueryParam = regexp.MustCompile(`^- \{ name: ([a-z_]+),`)

// TestOpenAPIPushPostQueryFieldsMatchGet pins TD-02: both POST push routes must
// declare exactly the query fields that GET declares, because Node merges the
// whole query string into the body for every method.
func TestOpenAPIPushPostQueryFieldsMatchGet(t *testing.T) {
	lines := loadOpenAPILines(t)

	wantFields := []string{
		"title", "description", "short", "content", "desp", "url",
		"channel", "token", "to", "openid", "async", "render_mode",
	}
	sort.Strings(wantFields)

	// /api/v1/push/{username} is a POST-only alias, so the GET set of
	// /push/{username} is the reference both POST routes must match.
	getFields := queryFieldsFor(t, lines, "/push/{username}:", "get")
	if !reflect.DeepEqual(getFields, wantFields) {
		t.Fatalf("/push/{username}: GET query fields = %v, want %v", getFields, wantFields)
	}

	cases := []struct {
		path string
		verb string
	}{
		{"/push/{username}:", "post"},
		{"/api/v1/push/{username}:", "post"},
	}
	for _, c := range cases {
		fields := queryFieldsFor(t, lines, c.path, c.verb)
		if len(fields) == 0 {
			t.Fatalf("%s: %s declares no query parameters (TD-02 regression)", c.path, c.verb)
		}
		if !reflect.DeepEqual(fields, getFields) {
			t.Errorf("%s: %s query fields = %v, want the GET set %v (Node merges the whole query into the body)", c.path, c.verb, fields, getFields)
		}
	}
}

// queryFieldsFor returns the sorted `name:` values of the inline flow-map
// parameters declared under one method of one path.
func queryFieldsFor(t *testing.T, lines []yamlLine, path, verb string) []string {
	t.Helper()
	block := blockAt(t, lines, path, 2)
	var fields []string
	current := ""
	for _, line := range block {
		if line.indent == 4 && strings.HasSuffix(line.text, ":") {
			current = strings.TrimSuffix(line.text, ":")
			continue
		}
		if current != verb {
			continue
		}
		if match := pushQueryParam.FindStringSubmatch(line.text); match != nil {
			fields = append(fields, match[1])
		}
	}
	sort.Strings(fields)
	return fields
}
