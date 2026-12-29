package http

import (
	"testing"

	stdhttp "net/http"
	"net/http/httptest"
	"net/url"

	"github.com/leunghope/nectarpush/apps/api-go/api"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/push"
)

// These tests pin T5.12: Node's push.controller.ts merges the whole query object
// into the push params (`mergedBody`), so the POST routes must accept every
// query field the GET route accepts even though docs/openapi.yaml only documents
// token/async. They exercise the pure helpers plus the context middleware, so a
// merge regression fails here without needing two backends (parity covers the
// HTTP shape).

func pushTestStringPtr(value string) *string { return &value }

func pushTestBodyAsync(value api.PushRequestBodyAsync) *api.PushRequestBodyAsync {
	return &value
}

func pushTestRenderMode(value api.RenderMode) *api.RenderMode { return &value }

func assertPushStringPtr(t *testing.T, name string, got, want *string) {
	t.Helper()
	switch {
	case got == nil && want == nil:
		return
	case got == nil:
		t.Errorf("%s = nil, want %q", name, *want)
	case want == nil:
		t.Errorf("%s = %q, want nil", name, *got)
	case *got != *want:
		t.Errorf("%s = %q, want %q", name, *got, *want)
	}
}

func assertPushValues(t *testing.T, name string, got, want url.Values) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s = %#v, want %#v", name, got, want)
	}
	for key, wantValues := range want {
		gotValues, ok := got[key]
		if !ok || len(gotValues) != len(wantValues) {
			t.Fatalf("%s[%q] = %#v, want %#v", name, key, gotValues, wantValues)
		}
		for i := range wantValues {
			if gotValues[i] != wantValues[i] {
				t.Fatalf("%s[%q][%d] = %q, want %q", name, key, i, gotValues[i], wantValues[i])
			}
		}
	}
}

// TestWithPushQueryCapturesOnlyPushPostPaths pins the middleware wiring: the raw
// query is recorded for the two POST push operations only, and GET (or any other
// route) keeps behaving as before.
func TestWithPushQueryCapturesOnlyPushPostPaths(t *testing.T) {
	cases := []struct {
		name   string
		method string
		path   string
		want   url.Values
	}{
		{
			name:   "POST /push",
			method: stdhttp.MethodPost,
			path:   "/push/alice?channel=np-none&title=x&token=tok-abc-123",
			want:   url.Values{"channel": {"np-none"}, "title": {"x"}, "token": {"tok-abc-123"}},
		},
		{
			name:   "POST /api/v1/push",
			method: stdhttp.MethodPost,
			path:   "/api/v1/push/alice?to=np-none",
			want:   url.Values{"to": {"np-none"}},
		},
		{
			name:   "GET /push does not use the raw query",
			method: stdhttp.MethodGet,
			path:   "/push/alice?channel=np-none",
			want:   nil,
		},
		{
			name:   "unrelated POST route does not use the raw query",
			method: stdhttp.MethodPost,
			path:   "/api/v1/user/alice?channel=np-none",
			want:   nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(tc.method, tc.path, nil)
			rec := httptest.NewRecorder()
			var ran bool
			var seen url.Values
			handler := withPushQuery(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
				ran = true
				seen = pushQuery(r.Context())
			}))
			handler.ServeHTTP(rec, request)
			if !ran {
				t.Fatal("middleware did not call next")
			}
			if tc.want == nil {
				if seen != nil {
					t.Fatalf("pushQuery = %#v, want nil", seen)
				}
				return
			}
			assertPushValues(t, "pushQuery", seen, tc.want)
		})
	}
}

// TestPushParamsFromPostQueryMapsEveryQueryField is the core T5.12 assertion:
// the same field set pushParamsFromQuery maps for GET is mapped for POST.
func TestPushParamsFromPostQueryMapsEveryQueryField(t *testing.T) {
	query := url.Values{
		"title":       {"q-title"},
		"description": {"q-description"},
		"short":       {"q-short"},
		"content":     {"q-content"},
		"desp":        {"q-desp"},
		"url":         {"https://example.com/a"},
		"channel":     {"np-none"},
		"token":       {"tok-query"},
		"to":          {"@all"},
		"openid":      {"openid-query"},
		"async":       {"true"},
		"render_mode": {"text"},
		"not_a_push":  {"ignored"},
	}
	params := pushParamsFromPostQuery(query, pushTestStringPtr("tok-bound"), pushTestStringPtr("false"), "Bearer bearer-token")

	assertPushStringPtr(t, "Title", params.Title, pushTestStringPtr("q-title"))
	assertPushStringPtr(t, "Description", params.Description, pushTestStringPtr("q-description"))
	assertPushStringPtr(t, "Short", params.Short, pushTestStringPtr("q-short"))
	assertPushStringPtr(t, "Content", params.Content, pushTestStringPtr("q-content"))
	assertPushStringPtr(t, "Desp", params.Desp, pushTestStringPtr("q-desp"))
	assertPushStringPtr(t, "URL", params.URL, pushTestStringPtr("https://example.com/a"))
	assertPushStringPtr(t, "Channel", params.Channel, pushTestStringPtr("np-none"))
	assertPushStringPtr(t, "Token", params.Token, pushTestStringPtr("tok-query"))
	assertPushStringPtr(t, "To", params.To, pushTestStringPtr("@all"))
	assertPushStringPtr(t, "Openid", params.Openid, pushTestStringPtr("openid-query"))
	assertPushStringPtr(t, "Async", params.Async, pushTestStringPtr("true"))
	assertPushStringPtr(t, "RenderMode", params.RenderMode, pushTestStringPtr("text"))
	if params.Bearer != "Bearer bearer-token" {
		t.Errorf("Bearer = %q, want %q", params.Bearer, "Bearer bearer-token")
	}

	// Node's String(v) keeps an empty query value as "" (not undefined), so the
	// key stays present instead of vanishing; the service's truthy() then treats
	// it as absent, which is why the empty pointer is preserved here.
	empty := pushParamsFromPostQuery(url.Values{"title": {""}}, nil, nil, "")
	if empty.Title == nil || *empty.Title != "" {
		t.Fatalf("title for ?title= = %#v, want pointer to empty string", empty.Title)
	}
}

// TestPushParamsFromPostQueryKeepsContractBoundFallback covers direct handler
// calls (tests, or a request that somehow bypassed withPushQuery): the generated
// contract fields still apply, and undeclared fields stay nil.
func TestPushParamsFromPostQueryKeepsContractBoundFallback(t *testing.T) {
	params := pushParamsFromPostQuery(nil, pushTestStringPtr("tok-bound"), pushTestStringPtr("true"), "Bearer x")

	assertPushStringPtr(t, "Token", params.Token, pushTestStringPtr("tok-bound"))
	assertPushStringPtr(t, "Async", params.Async, pushTestStringPtr("true"))
	for name, got := range map[string]*string{
		"Title":       params.Title,
		"Description": params.Description,
		"Short":       params.Short,
		"Content":     params.Content,
		"Desp":        params.Desp,
		"URL":         params.URL,
		"Channel":     params.Channel,
		"To":          params.To,
		"Openid":      params.Openid,
		"RenderMode":  params.RenderMode,
	} {
		if got != nil {
			t.Errorf("%s = %q, want nil without a raw query", name, *got)
		}
	}
}

// TestPushParamsWithBodyOverridesQueryPerKey pins body > query, key by key,
// including an explicit empty body value (Node keeps "" when the body says so).
func TestPushParamsWithBodyOverridesQueryPerKey(t *testing.T) {
	query := url.Values{
		"title":       {"q-title"},
		"description": {"q-description"},
		"short":       {"q-short"},
		"channel":     {"np-none"},
		"token":       {"tok-query"},
		"async":       {"false"},
		"render_mode": {"markdown"},
	}
	params := pushParamsFromPostQuery(query, nil, nil, "")
	body := &api.PushRequestBody{
		Title:       pushTestStringPtr("b-title"),
		Description: pushTestStringPtr(""),
		Channel:     pushTestStringPtr("off"),
		Async:       pushTestBodyAsync("true"),
		RenderMode:  pushTestRenderMode("raw"),
	}
	params = pushParamsWithBody(params, body)

	assertPushStringPtr(t, "Title", params.Title, pushTestStringPtr("b-title"))
	assertPushStringPtr(t, "Description", params.Description, pushTestStringPtr(""))
	assertPushStringPtr(t, "Channel", params.Channel, pushTestStringPtr("off"))
	assertPushStringPtr(t, "Async", params.Async, pushTestStringPtr("true"))
	assertPushStringPtr(t, "RenderMode", params.RenderMode, pushTestStringPtr("raw"))
	// Untouched keys keep the query value: Node's spread only replaces the keys
	// present in the body object.
	assertPushStringPtr(t, "Token", params.Token, pushTestStringPtr("tok-query"))
	assertPushStringPtr(t, "Short", params.Short, pushTestStringPtr("q-short"))

	// Body keys absent from the query win too (they are not "additive" merges).
	bodyOnly := pushParamsWithBody(push.Params{}, &api.PushRequestBody{Title: pushTestStringPtr("only-body")})
	assertPushStringPtr(t, "Title (body only)", bodyOnly.Title, pushTestStringPtr("only-body"))
}

// TestPushParamsFromPostQueryKeepsAliasFieldsSeparate documents that the POST
// merge, like Node's spread, keeps description/short and content/desp side by
// side; the nullish alias fallback stays in internal/modules/push (pick()).
func TestPushParamsFromPostQueryKeepsAliasFieldsSeparate(t *testing.T) {
	query := url.Values{
		"description": {"q-description"},
		"short":       {"q-short"},
		"content":     {"q-content"},
		"desp":        {"q-desp"},
	}
	params := pushParamsFromPostQuery(query, nil, nil, "")
	assertPushStringPtr(t, "Description", params.Description, pushTestStringPtr("q-description"))
	assertPushStringPtr(t, "Short", params.Short, pushTestStringPtr("q-short"))
	assertPushStringPtr(t, "Content", params.Content, pushTestStringPtr("q-content"))
	assertPushStringPtr(t, "Desp", params.Desp, pushTestStringPtr("q-desp"))

	// A body description replaces only description; short survives so the
	// module's `description ?? short` fallback is unaffected by the merge.
	params = pushParamsWithBody(params, &api.PushRequestBody{Description: pushTestStringPtr("b-description")})
	assertPushStringPtr(t, "Description after body", params.Description, pushTestStringPtr("b-description"))
	assertPushStringPtr(t, "Short after body", params.Short, pushTestStringPtr("q-short"))
}

// TestPushQueryValueTakesFirstRepeatedValue records the deliberate choice for a
// repeated key: Node's @Query() would produce an array and the service would
// fail, so Go takes the first value.
func TestPushQueryValueTakesFirstRepeatedValue(t *testing.T) {
	params := pushParamsFromPostQuery(url.Values{"title": {"first", "second"}}, nil, nil, "")
	assertPushStringPtr(t, "Title", params.Title, pushTestStringPtr("first"))
}
