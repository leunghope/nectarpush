package ding

// Differential test: the expectations in testdata/node_requests.json were
// produced by running the real Node adapter (not a re-implementation) with
// Date.now frozen at 1700000000123 and globalThis.fetch mocked. Node recorded
// the exact URL and body it would have sent and the result object it returned;
// this test replays the same cases against the Go adapter and requires
// byte-identical requests and identical verdicts.
//
// Regenerate with the harness described in
// docs/qa-evidence/go-migration/t4.2-b-run.txt. The fixture deliberately omits
// invalid-URL cases: the Node harness mocks fetch, so URL parsing (which lives
// inside real fetch) never runs there; those cases are covered by
// TestSendTransportFailures instead.

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
)

const fixtureOrigin = "http://placeholder"

type nodeFixture struct {
	GeneratedBy string     `json:"generatedBy"`
	Cases       []nodeCase `json:"cases"`
}

type nodeCase struct {
	Name string            `json:"name"`
	Cfg  map[string]string `json:"cfg"`
	Msg  struct {
		Title       *string `json:"title"`
		Description *string `json:"description"`
		Content     *string `json:"content"`
		URL         *string `json:"url"`
	} `json:"msg"`
	OverrideTo *string `json:"overrideTo"`
	Reply      struct {
		Status int    `json:"status"`
		Body   string `json:"body"`
	} `json:"reply"`
	Expected struct {
		RequestURL  *string `json:"requestURL"`
		RequestBody *string `json:"requestBody"`
		Success     bool    `json:"success"`
		Message     string  `json:"message"`
		Raw         *string `json:"raw"`
		HasLatency  bool    `json:"hasLatency"`
	} `json:"expected"`
}

func TestMatchesNodeFixtures(t *testing.T) {
	contents, err := os.ReadFile("testdata/node_requests.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var fixture nodeFixture
	if err := json.Unmarshal(contents, &fixture); err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	if fixture.GeneratedBy == "" || len(fixture.Cases) == 0 {
		t.Fatalf("fixture looks empty: %+v", fixture)
	}

	for _, test := range fixture.Cases {
		t.Run(test.Name, func(t *testing.T) {
			config := make(map[string]string, len(test.Cfg))
			for key, value := range test.Cfg {
				config[key] = value
			}

			var takeRequest func() upstreamRequest
			if test.Expected.RequestURL != nil {
				if !strings.HasPrefix(*test.Expected.RequestURL, fixtureOrigin) {
					t.Fatalf("unexpected fixture origin in %q", *test.Expected.RequestURL)
				}
				server, capture := newUpstream(t, test.Reply.Status, test.Reply.Body)
				takeRequest = capture
				if webhook, ok := config[configKeyURL]; ok && strings.HasPrefix(webhook, fixtureOrigin) {
					config[configKeyURL] = server.URL + strings.TrimPrefix(webhook, fixtureOrigin)
				}
			}

			result := senderWithClock().Send(context.Background(), config, channels.Message{
				Title:       test.Msg.Title,
				Description: test.Msg.Description,
				Content:     test.Msg.Content,
				URL:         test.Msg.URL,
			}, channels.SendContext{OverrideTo: test.OverrideTo})

			if takeRequest != nil {
				request := takeRequest()
				wantURI := strings.TrimPrefix(*test.Expected.RequestURL, fixtureOrigin)
				if request.RequestURI != wantURI {
					t.Fatalf("request URI mismatch\n got: %s\nwant: %s", request.RequestURI, wantURI)
				}
				if test.Expected.RequestBody != nil && request.Body != *test.Expected.RequestBody {
					t.Fatalf("request body mismatch\n got: %s\nwant: %s", request.Body, *test.Expected.RequestBody)
				}
			}

			if result.Success != test.Expected.Success {
				t.Fatalf("success = %v, want %v (message %q)", result.Success, test.Expected.Success, result.Message)
			}
			if result.Message != test.Expected.Message {
				t.Fatalf("message = %q, want %q", result.Message, test.Expected.Message)
			}
			if test.Expected.Raw == nil {
				if result.Raw != nil {
					t.Fatalf("raw = %q, want nil", *result.Raw)
				}
			} else if result.Raw == nil || *result.Raw != *test.Expected.Raw {
				t.Fatalf("raw = %v, want %q", result.Raw, *test.Expected.Raw)
			}
			if gotLatency := result.LatencyMS != nil; gotLatency != test.Expected.HasLatency {
				t.Fatalf("latencyMs present = %v, want %v", gotLatency, test.Expected.HasLatency)
			}
		})
	}
}
