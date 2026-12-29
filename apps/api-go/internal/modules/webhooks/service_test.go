package webhooks

// Endpoint-level tests for the /api/webhooks CRUD (T3.8). Together with
// trigger_test.go these cover the six contract operations and the trigger
// matrix. The Node counterpart is apps/api/test/webhooks.e2e-ish assertions
// inside contract.e2e.spec.ts; case names carry the `[go]` marker.

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	corechannels "github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/push"
)

func TestListWebhooks(t *testing.T) {
	handle := testDB(t)
	service := newTestService(t, handle)
	owner := insertUser(t, handle, "owner", true)
	other := insertUser(t, handle, "other", true)

	t.Run("[go] lists only the owner's webhooks ordered by id with the single-page meta", func(t *testing.T) {
		insertChannel(t, handle, owner, "alpha", "none", true)
		first := insertWebhook(t, handle, owner, "first", strings.Repeat("a", 32), "alpha", true, `{"repo":"repository.full_name"}`, `{"title":"$repo"}`)
		second := insertWebhook(t, handle, owner, "second", strings.Repeat("b", 32), "alpha", true, "", "")
		insertWebhook(t, handle, other, "foreign", strings.Repeat("c", 32), "alpha", true, "", "")

		data, err := service.List(context.Background(), owner, "")
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(data.Items) != 2 {
			t.Fatalf("items = %d, want 2", len(data.Items))
		}
		if data.Items[0].ID != first || data.Items[1].ID != second {
			t.Errorf("items order = %d,%d", data.Items[0].ID, data.Items[1].ID)
		}
		if data.Page != (PageMeta{Page: 1, PageSize: 2, Total: 2, TotalPages: 1}) {
			t.Errorf("page = %+v", data.Page)
		}
		if data.Items[0].CreatedAt != formatTimestamp(testNow) {
			t.Errorf("created_at = %q", data.Items[0].CreatedAt)
		}
	})

	t.Run("[go] renders trigger_url from the ServerAddress option with its trailing slashes trimmed", func(t *testing.T) {
		setOption(t, handle, "ServerAddress", "http://push.example.test//")
		data, err := service.List(context.Background(), owner, "")
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		want := "http://push.example.test/webhook/" + data.Items[0].Link
		if data.Items[0].TriggerURL != want {
			t.Errorf("trigger_url = %q, want %q", data.Items[0].TriggerURL, want)
		}
	})

	t.Run("[go] falls back to PUBLIC_BASE_URL when ServerAddress is unset", func(t *testing.T) {
		if _, err := handle.ExecContext(context.Background(), `DELETE FROM "Option" WHERE "key" = 'ServerAddress'`); err != nil {
			t.Fatalf("clear option: %v", err)
		}
		fallback := New(handle, Config{
			Delivery:      pushDelivery(t, handle),
			PublicBaseURL: "https://fallback.example.test/",
			Port:          "3123",
		})
		data, err := fallback.List(context.Background(), owner, "")
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		want := "https://fallback.example.test/webhook/" + data.Items[0].Link
		if data.Items[0].TriggerURL != want {
			t.Errorf("trigger_url = %q, want %q", data.Items[0].TriggerURL, want)
		}
	})

	t.Run("[go] falls back to http://127.0.0.1:<PORT> when nothing is configured", func(t *testing.T) {
		fallback := New(handle, Config{Delivery: pushDelivery(t, handle), Port: "3123"})
		data, err := fallback.List(context.Background(), owner, "")
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		want := "http://127.0.0.1:3123/webhook/" + data.Items[0].Link
		if data.Items[0].TriggerURL != want {
			t.Errorf("trigger_url = %q, want %q", data.Items[0].TriggerURL, want)
		}
	})

	t.Run("[go] returns an empty list with page_size 1 and zero total_pages", func(t *testing.T) {
		empty := insertUser(t, handle, "empty", true)
		data, err := service.List(context.Background(), empty, "")
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(data.Items) != 0 {
			t.Fatalf("items = %d", len(data.Items))
		}
		if data.Items == nil {
			t.Error("items must render as [] not null")
		}
		if data.Page != (PageMeta{Page: 1, PageSize: 1, Total: 0, TotalPages: 0}) {
			t.Errorf("page = %+v", data.Page)
		}
	})

	t.Run("[go] filters by a name substring", func(t *testing.T) {
		data, err := service.List(context.Background(), owner, "sec")
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(data.Items) != 1 || data.Items[0].Name != "second" {
			t.Fatalf("filtered items = %+v", data.Items)
		}
	})
}

func TestCreateWebhook(t *testing.T) {
	handle := testDB(t)
	service := newTestService(t, handle)
	owner := insertUser(t, handle, "owner", true)
	insertChannel(t, handle, owner, "alpha", "none", true)

	t.Run("[go] creates a webhook with a 32 hex link, enabled default and echoed rules", func(t *testing.T) {
		view, err := service.Create(context.Background(), owner, CreateInput{
			Name:          "ci",
			TargetChannel: "alpha",
			ExtractRule:   map[string]string{"repo": "repository.full_name", "who": "sender.login"},
			ConstructRule: ConstructRule{
				Title:       stringPointer("CI: $repo"),
				Description: stringPointer("by $who"),
			},
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if len(view.Link) != 32 || strings.Trim(view.Link, "0123456789abcdef") != "" {
			t.Errorf("link = %q, want 32 hex characters", view.Link)
		}
		if !view.Enabled {
			t.Error("enabled default must be true")
		}
		if view.Name != "ci" || view.TargetChannel != "alpha" {
			t.Errorf("view = %+v", view)
		}
		if view.ExtractRule["repo"] != "repository.full_name" || view.ExtractRule["who"] != "sender.login" {
			t.Errorf("extract_rule = %v", view.ExtractRule)
		}
		if view.ConstructRule["title"] != "CI: $repo" || view.ConstructRule["description"] != "by $who" {
			t.Errorf("construct_rule = %v", view.ConstructRule)
		}
		if view.CreatedAt != formatTimestamp(testNow) {
			t.Errorf("created_at = %q", view.CreatedAt)
		}
	})

	t.Run("[go] stores construct_rule {} when every template field is blank", func(t *testing.T) {
		view, err := service.Create(context.Background(), owner, CreateInput{
			Name:          "blank",
			TargetChannel: "alpha",
			ExtractRule:   map[string]string{},
			ConstructRule: ConstructRule{},
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if len(view.ConstructRule) != 0 {
			t.Errorf("construct_rule = %v, want {}", view.ConstructRule)
		}
		if view.ExtractRule == nil || len(view.ExtractRule) != 0 {
			t.Errorf("extract_rule = %v, want {}", view.ExtractRule)
		}
	})

	t.Run("[go] honours enabled false", func(t *testing.T) {
		disabled := false
		view, err := service.Create(context.Background(), owner, CreateInput{
			Name:          "off",
			TargetChannel: "alpha",
			Enabled:       &disabled,
			ExtractRule:   map[string]string{},
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if view.Enabled {
			t.Error("enabled = true, want false")
		}
	})

	t.Run("[go] rejects an unknown target channel before the duplicate name check", func(t *testing.T) {
		_, err := service.Create(context.Background(), owner, CreateInput{
			Name:          "ci", // already taken
			TargetChannel: "ghost",
			ExtractRule:   map[string]string{},
		})
		expectedCode(t, err, CodeChannelNotFound)
		business, _ := AsError(err)
		if business.Message != "无效的渠道名称：ghost" {
			t.Errorf("message = %q", business.Message)
		}
	})

	t.Run("[go] rejects a duplicate name for the same owner and allows it for another", func(t *testing.T) {
		_, err := service.Create(context.Background(), owner, CreateInput{
			Name:          "ci",
			TargetChannel: "alpha",
			ExtractRule:   map[string]string{},
		})
		expectedCode(t, err, CodeDuplicateName)
		business, _ := AsError(err)
		if business.Message != "名称已存在" {
			t.Errorf("message = %q", business.Message)
		}

		other := insertUser(t, handle, "other", true)
		insertChannel(t, handle, other, "alpha", "none", true)
		if _, err := service.Create(context.Background(), other, CreateInput{
			Name:          "ci",
			TargetChannel: "alpha",
			ExtractRule:   map[string]string{},
		}); err != nil {
			t.Fatalf("same name for another owner must be allowed: %v", err)
		}
	})
}

func TestGetWebhook(t *testing.T) {
	handle := testDB(t)
	service := newTestService(t, handle)
	owner := insertUser(t, handle, "owner", true)
	other := insertUser(t, handle, "other", true)
	insertChannel(t, handle, owner, "alpha", "none", true)
	id := insertWebhook(t, handle, owner, "ci", strings.Repeat("d", 32), "alpha", true, `{"repo":"repository.full_name"}`, `{"title":"$repo"}`)

	t.Run("[go] returns the webhook view for its owner", func(t *testing.T) {
		view, err := service.Get(context.Background(), owner, id)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if view.ID != id || view.Name != "ci" || view.Link != strings.Repeat("d", 32) {
			t.Errorf("view = %+v", view)
		}
	})

	t.Run("[go] reports another owner's webhook as not found", func(t *testing.T) {
		_, err := service.Get(context.Background(), other, id)
		expectedCode(t, err, CodeWebhookNotFound)
	})

	t.Run("[go] reports an unknown id as not found", func(t *testing.T) {
		_, err := service.Get(context.Background(), owner, 9999)
		expectedCode(t, err, CodeWebhookNotFound)
	})
}

func TestUpdateWebhook(t *testing.T) {
	handle := testDB(t)
	service := newTestService(t, handle)
	owner := insertUser(t, handle, "owner", true)
	insertChannel(t, handle, owner, "alpha", "none", true)
	insertChannel(t, handle, owner, "beta", "none", true)
	id := insertWebhook(t, handle, owner, "ci", strings.Repeat("e", 32), "alpha", true, `{"a":"b"}`, `{"title":"t"}`)
	insertWebhook(t, handle, owner, "taken", strings.Repeat("f", 32), "alpha", true, "", "")

	t.Run("[go] applies only the fields present in the body", func(t *testing.T) {
		name := "ci-renamed"
		view, err := service.Update(context.Background(), owner, id, UpdateInput{Name: &name})
		if err != nil {
			t.Fatalf("Update: %v", err)
		}
		if view.Name != "ci-renamed" {
			t.Errorf("name = %q", view.Name)
		}
		if view.TargetChannel != "alpha" || !view.Enabled {
			t.Errorf("untouched fields changed: %+v", view)
		}
		if view.ExtractRule["a"] != "b" || view.ConstructRule["title"] != "t" {
			t.Errorf("rules changed: %v / %v", view.ExtractRule, view.ConstructRule)
		}
	})

	t.Run("[go] rewrites extract_rule and construct_rule when present", func(t *testing.T) {
		rule := map[string]string{"repo": "repository.full_name"}
		construct := ConstructRule{Content: stringPointer("body $repo")}
		view, err := service.Update(context.Background(), owner, id, UpdateInput{ExtractRule: &rule, ConstructRule: &construct})
		if err != nil {
			t.Fatalf("Update: %v", err)
		}
		if view.ExtractRule["repo"] != "repository.full_name" || len(view.ExtractRule) != 1 {
			t.Errorf("extract_rule = %v", view.ExtractRule)
		}
		if view.ConstructRule["content"] != "body $repo" || len(view.ConstructRule) != 1 {
			t.Errorf("construct_rule = %v", view.ConstructRule)
		}
	})

	t.Run("[go] asserts a new target channel", func(t *testing.T) {
		target := "beta"
		view, err := service.Update(context.Background(), owner, id, UpdateInput{TargetChannel: &target})
		if err != nil {
			t.Fatalf("Update: %v", err)
		}
		if view.TargetChannel != "beta" {
			t.Errorf("target_channel = %q", view.TargetChannel)
		}

		missing := "ghost"
		_, err = service.Update(context.Background(), owner, id, UpdateInput{TargetChannel: &missing})
		expectedCode(t, err, CodeChannelNotFound)
	})

	t.Run("[go] rejects renaming onto an existing name", func(t *testing.T) {
		taken := "taken"
		_, err := service.Update(context.Background(), owner, id, UpdateInput{Name: &taken})
		expectedCode(t, err, CodeDuplicateName)
	})

	t.Run("[go] accepts renaming to the current name without a duplicate error", func(t *testing.T) {
		same := "ci-renamed"
		if _, err := service.Update(context.Background(), owner, id, UpdateInput{Name: &same}); err != nil {
			t.Fatalf("Update to the same name: %v", err)
		}
	})

	t.Run("[go] status_only writes the enabled flag and ignores everything else", func(t *testing.T) {
		disabled := false
		name := "should-not-apply"
		view, err := service.Update(context.Background(), owner, id, UpdateInput{
			StatusOnly: true,
			Enabled:    &disabled,
			Name:       &name,
		})
		if err != nil {
			t.Fatalf("Update: %v", err)
		}
		if view.Enabled {
			t.Error("enabled = true, want false")
		}
		if view.Name != "ci-renamed" {
			t.Errorf("name = %q, status_only must not rename", view.Name)
		}
	})

	t.Run("[go] status_only keeps the current flag when enabled is absent", func(t *testing.T) {
		view, err := service.Update(context.Background(), owner, id, UpdateInput{StatusOnly: true})
		if err != nil {
			t.Fatalf("Update: %v", err)
		}
		if view.Enabled {
			t.Error("enabled = true, want the stored false")
		}
	})

	t.Run("[go] reports an unknown id as not found", func(t *testing.T) {
		_, err := service.Update(context.Background(), owner, 9999, UpdateInput{})
		expectedCode(t, err, CodeWebhookNotFound)
	})

	t.Run("[go] reports another owner's webhook as not found", func(t *testing.T) {
		other := insertUser(t, handle, "other", true)
		_, err := service.Update(context.Background(), other, id, UpdateInput{})
		expectedCode(t, err, CodeWebhookNotFound)
	})
}

func TestRemoveWebhook(t *testing.T) {
	handle := testDB(t)
	service := newTestService(t, handle)
	owner := insertUser(t, handle, "owner", true)
	other := insertUser(t, handle, "other", true)
	insertChannel(t, handle, owner, "alpha", "none", true)
	id := insertWebhook(t, handle, owner, "ci", strings.Repeat("a1", 16), "alpha", true, "", "")

	t.Run("[go] deletes the row for its owner", func(t *testing.T) {
		if got := countRows(t, handle, "Webhook"); got != 1 {
			t.Fatalf("webhooks before = %d", got)
		}
		if err := service.Remove(context.Background(), owner, id); err != nil {
			t.Fatalf("Remove: %v", err)
		}
		if got := countRows(t, handle, "Webhook"); got != 0 {
			t.Errorf("webhooks after = %d", got)
		}
	})

	t.Run("[go] reports a second delete as not found", func(t *testing.T) {
		expectedCode(t, service.Remove(context.Background(), owner, id), CodeWebhookNotFound)
	})

	t.Run("[go] refuses to delete another owner's webhook", func(t *testing.T) {
		fresh := insertWebhook(t, handle, owner, "ci2", strings.Repeat("a2", 16), "alpha", true, "", "")
		expectedCode(t, service.Remove(context.Background(), other, fresh), CodeWebhookNotFound)
		if got := countRows(t, handle, "Webhook"); got != 1 {
			t.Errorf("row was deleted by a foreign owner: %d", got)
		}
	})
}

func TestValidateUpsert(t *testing.T) {
	t.Run("[go] requires name, target_channel and extract_rule", func(t *testing.T) {
		issues := ValidateUpsert(UpsertBody{})
		want := map[string]string{
			"name":           zodRequired,
			"target_channel": zodRequired,
			"extract_rule":   zodRequired,
		}
		if len(issues) != len(want) {
			t.Fatalf("issues = %+v", issues)
		}
		for _, issue := range issues {
			if want[issue.Field] != issue.Message {
				t.Errorf("issue %q = %q, want %q", issue.Field, issue.Message, want[issue.Field])
			}
		}
	})

	t.Run("[go] accepts an empty extract_rule object", func(t *testing.T) {
		issues := ValidateUpsert(UpsertBody{Name: "n", TargetChannel: "c", ExtractRule: map[string]string{}})
		if len(issues) != 0 {
			t.Errorf("issues = %+v", issues)
		}
	})

	t.Run("[go] bounds name and target_channel at 20 characters", func(t *testing.T) {
		long := strings.Repeat("x", 21)
		issues := ValidateUpsert(UpsertBody{Name: long, TargetChannel: long, ExtractRule: map[string]string{}})
		if len(issues) != 2 {
			t.Fatalf("issues = %+v", issues)
		}
		want := "String must contain at most 20 character(s)"
		for _, issue := range issues {
			if issue.Message != want {
				t.Errorf("issue %q = %q, want %q", issue.Field, issue.Message, want)
			}
		}
	})

	t.Run("[go] bounds each extract_rule value at 500 characters", func(t *testing.T) {
		issues := ValidateUpsert(UpsertBody{
			Name:          "n",
			TargetChannel: "c",
			ExtractRule:   map[string]string{"ok": "$.a", "tooLong": strings.Repeat("y", 501)},
		})
		if len(issues) != 1 {
			t.Fatalf("issues = %+v", issues)
		}
		if issues[0].Field != "extract_rule.tooLong" {
			t.Errorf("field = %q", issues[0].Field)
		}
		if issues[0].Message != "String must contain at most 500 character(s)" {
			t.Errorf("message = %q", issues[0].Message)
		}
	})

	t.Run("[go] renders the Zod envelope text and details", func(t *testing.T) {
		envelope := ZodValidationError([]Issue{{Field: "name", Message: zodRequired}, {Field: "target_channel", Message: zodRequired}})
		if envelope.Code != CodeValidationFailed {
			t.Errorf("code = %q", envelope.Code)
		}
		want := "参数校验失败：name Required；target_channel Required"
		if envelope.Message != want {
			t.Errorf("message = %q, want %q", envelope.Message, want)
		}
		if body := ZodBodyRequired(); body.Message != "参数校验失败：(body) Required" {
			t.Errorf("body required = %q", body.Message)
		}
	})
}

func TestValidateUpdate(t *testing.T) {
	t.Run("[go] skips absent fields entirely", func(t *testing.T) {
		if issues := ValidateUpdate(UpdateBody{}); len(issues) != 0 {
			t.Errorf("issues = %+v", issues)
		}
	})

	t.Run("[go] rejects a present but empty name with the min(1) message", func(t *testing.T) {
		empty := ""
		issues := ValidateUpdate(UpdateBody{Name: &empty})
		if len(issues) != 1 || issues[0].Message != zodStringTooShort {
			t.Fatalf("issues = %+v", issues)
		}
	})

	t.Run("[go] bounds a present name at 20 characters", func(t *testing.T) {
		long := strings.Repeat("z", 21)
		issues := ValidateUpdate(UpdateBody{Name: &long})
		if len(issues) != 1 || issues[0].Message != "String must contain at most 20 character(s)" {
			t.Fatalf("issues = %+v", issues)
		}
	})
}

// stringPointer is a test helper for the optional template fields.
func stringPointer(value string) *string {
	return &value
}

// pushDelivery builds the real delivery service without adapters, for the
// trigger_url tests that never send anything.
func pushDelivery(t *testing.T, handle *sql.DB) Delivery {
	t.Helper()
	return push.NewDelivery(handle, corechannels.MapRegistry{}, func(ciphertext string) (string, error) {
		return ciphertext, nil
	})
}
