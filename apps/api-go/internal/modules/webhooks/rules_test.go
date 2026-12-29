package webhooks

// Translation of apps/api/test/webhook-rules.spec.ts. Case names keep the Node
// sentence and carry the `[go]` marker required by the migration evidence.
//
// The payload is decoded from JSON (not a Go literal) on purpose: the trigger
// receives whatever encoding/json produced, so numbers are float64 and objects
// are map[string]any. Testing a Go literal would hide formatting differences in
// stringifyLeaf.

import (
	"encoding/json"
	"testing"
)

// rulesPayload mirrors the `payload` const of the Node spec.
func rulesPayload(t *testing.T) any {
	t.Helper()
	const raw = `{
		"action": "opened",
		"repository": {
			"full_name": "example-user/nectarpush",
			"stargazers_count": 42,
			"owner": {"login": "example-user"},
			"topics": ["push", "webhook"],
			"private": false
		},
		"items": [{"name": "first"}, {"name": "second"}],
		"nil": null,
		"empty": ""
	}`
	var payload any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	return payload
}

func TestReadJSONPath(t *testing.T) {
	payload := rulesPayload(t)

	t.Run("[go] reads nested dotted paths with and without the $ prefix", func(t *testing.T) {
		if got := ReadJSONPath(payload, "repository.full_name"); got != "example-user/nectarpush" {
			t.Errorf("repository.full_name = %q", got)
		}
		if got := ReadJSONPath(payload, "$.repository.full_name"); got != "example-user/nectarpush" {
			t.Errorf("$.repository.full_name = %q", got)
		}
	})

	t.Run("[go] returns the whole payload for $", func(t *testing.T) {
		encoded := ReadJSONPath(payload, "$")
		var decoded any
		if err := json.Unmarshal([]byte(encoded), &decoded); err != nil {
			t.Fatalf("decode $ result: %v", err)
		}
		original, ok := payload.(map[string]any)
		if !ok {
			t.Fatalf("payload is %T", payload)
		}
		if len(decoded.(map[string]any)) != len(original) {
			t.Errorf("$ returned %d keys, want %d", len(decoded.(map[string]any)), len(original))
		}
	})

	t.Run("[go] supports array indexes in both styles", func(t *testing.T) {
		if got := ReadJSONPath(payload, "$.items[1].name"); got != "second" {
			t.Errorf("$.items[1].name = %q", got)
		}
		if got := ReadJSONPath(payload, "items.0.name"); got != "first" {
			t.Errorf("items.0.name = %q", got)
		}
	})

	t.Run("[go] serialises boolean and nested object leaves", func(t *testing.T) {
		if got := ReadJSONPath(payload, "repository.private"); got != "false" {
			t.Errorf("repository.private = %q", got)
		}
		encoded := ReadJSONPath(payload, "repository.owner")
		var decoded map[string]any
		if err := json.Unmarshal([]byte(encoded), &decoded); err != nil {
			t.Fatalf("decode owner: %v", err)
		}
		if decoded["login"] != "example-user" {
			t.Errorf("repository.owner = %v", decoded)
		}
	})

	t.Run("[go] returns empty for missing segments, null and out-of-range indexes", func(t *testing.T) {
		cases := []string{"repository.missing", "nil", "items.5.name", "repository.full_name.nope"}
		for _, path := range cases {
			if got := ReadJSONPath(payload, path); got != "" {
				t.Errorf("%s = %q, want empty", path, got)
			}
		}
	})

	t.Run("[go] keeps an empty string leaf as empty", func(t *testing.T) {
		if got := ReadJSONPath(payload, "empty"); got != "" {
			t.Errorf("empty = %q", got)
		}
	})

	t.Run("[go] tolerates weird input without throwing", func(t *testing.T) {
		if got := ReadJSONPath(nil, "a.b"); got != "" {
			t.Errorf("nil payload = %q", got)
		}
		if got := ReadJSONPath("text", "a"); got != "" {
			t.Errorf("string payload = %q", got)
		}
		whole := ReadJSONPath(payload, "   ")
		var decoded any
		if err := json.Unmarshal([]byte(whole), &decoded); err != nil {
			t.Fatalf("whitespace path did not return the payload JSON: %v", err)
		}
	})

	t.Run("[go] stringifies integral numbers without a fractional part", func(t *testing.T) {
		if got := ReadJSONPath(payload, "repository.stargazers_count"); got != "42" {
			t.Errorf("stargazers_count = %q", got)
		}
	})
}

func TestExtractVars(t *testing.T) {
	payload := rulesPayload(t)

	t.Run("[go] maps every configured key to its resolved value", func(t *testing.T) {
		vars := ExtractVars(payload, map[string]string{
			"repo":  "repository.full_name",
			"stars": "$.repository.stargazers_count",
			"owner": "repository.owner.login",
		})
		want := map[string]string{
			"repo":  "example-user/nectarpush",
			"stars": "42",
			"owner": "example-user",
		}
		for key, value := range want {
			if vars[key] != value {
				t.Errorf("vars[%q] = %q, want %q", key, vars[key], value)
			}
		}
		if len(vars) != len(want) {
			t.Errorf("vars has %d keys, want %d", len(vars), len(want))
		}
	})
}

func TestConstructMessage(t *testing.T) {
	t.Run("[go] fills $key templates", func(t *testing.T) {
		title := "⭐ 新 Star：$repo"
		content := "来自 $owner，共 $stars 星"
		message := ConstructMessage(ConstructRule{Title: &title, Content: &content}, map[string]string{
			"repo": "nectarpush", "owner": "example-user", "stars": "42",
		})
		if message.Title == nil || *message.Title != "⭐ 新 Star：nectarpush" {
			t.Errorf("title = %v", message.Title)
		}
		if message.Content == nil || *message.Content != "来自 example-user，共 42 星" {
			t.Errorf("content = %v", message.Content)
		}
		if message.RenderMode != "markdown" {
			t.Errorf("renderMode = %q", message.RenderMode)
		}
	})

	t.Run("[go] also accepts legacy {{ key }} templates", func(t *testing.T) {
		title := "{{ title }}"
		content := "x {{content}} y"
		message := ConstructMessage(ConstructRule{Title: &title, Content: &content}, map[string]string{
			"title": "T", "content": "C",
		})
		if message.Title == nil || *message.Title != "T" {
			t.Errorf("title = %v", message.Title)
		}
		if message.Content == nil || *message.Content != "x C y" {
			t.Errorf("content = %v", message.Content)
		}
	})

	t.Run("[go] replaces unknown variables with an empty string", func(t *testing.T) {
		title := "$missing"
		content := "{{ nope }}"
		message := ConstructMessage(ConstructRule{Title: &title, Content: &content}, map[string]string{})
		if message.Title == nil || *message.Title != "" {
			t.Errorf("title = %v", message.Title)
		}
		if message.Content == nil || *message.Content != "" {
			t.Errorf("content = %v", message.Content)
		}
	})

	t.Run("[go] leaves omitted fields undefined", func(t *testing.T) {
		title := "only"
		message := ConstructMessage(ConstructRule{Title: &title}, map[string]string{})
		if message.Description != nil {
			t.Errorf("description = %v, want nil", message.Description)
		}
		if message.URL != nil {
			t.Errorf("url = %v, want nil", message.URL)
		}
	})

	t.Run("[go] does not rescan substituted values", func(t *testing.T) {
		title := "$a"
		message := ConstructMessage(ConstructRule{Title: &title}, map[string]string{"a": "$b", "b": "nested"})
		if message.Title == nil || *message.Title != "$b" {
			t.Errorf("title = %v, want literal $b (JS replace does not rescan)", message.Title)
		}
	})
}
