package public

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// newTestDB opens a fresh SQLite file and applies the embedded Prisma
// migrations so ListOptions runs against the real schema — the same fixture
// pattern as internal/http/session_test.go.
func newTestDB(t *testing.T) *sql.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "public.db")
	handle, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	handle.SetMaxOpenConns(1)
	handle.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = handle.Close() })

	if _, err := db.ApplyMigrations(context.Background(), handle); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	return handle
}

// setOptions writes real Option rows through the generated query. An empty
// string is a present row, not a missing key — the two cases Node distinguishes
// with `cache.get(key) ?? default` followed by `|| fallback`.
func setOptions(t *testing.T, handle *sql.DB, values map[string]string) {
	t.Helper()
	queries := db.New(handle)
	for key, value := range values {
		if err := queries.UpsertOption(context.Background(), db.UpsertOptionParams{Key: key, Value: value}); err != nil {
			t.Fatalf("upsert option %q: %v", key, err)
		}
	}
}

// TestTextEndpoints covers the three {content} endpoints. Each one reads a
// single Option key: About, Notice (announcement) and Footer.
func TestTextEndpoints(t *testing.T) {
	cases := []struct {
		name      string
		optionKey string
		call      func(*Service, context.Context) (string, error)
	}{
		{"about", "About", (*Service).About},
		{"announcement", "Notice", (*Service).Announcement},
		{"footer", "Footer", (*Service).Footer},
	}

	for _, testCase := range cases {
		t.Run(testCase.name+"/missing row falls back to empty string", func(t *testing.T) {
			service := New(newTestDB(t))

			got, err := testCase.call(service, context.Background())
			if err != nil {
				t.Fatalf("%s: %v", testCase.name, err)
			}
			if got != "" {
				t.Errorf("%s = %q, want empty string (Node: get(key) || '')", testCase.name, got)
			}
		})

		t.Run(testCase.name+"/returns the stored value verbatim", func(t *testing.T) {
			handle := newTestDB(t)
			const stored = "## 周日晚维护\n<b>请提前保存</b> & 谢谢"
			setOptions(t, handle, map[string]string{testCase.optionKey: stored})
			service := New(handle)

			got, err := testCase.call(service, context.Background())
			if err != nil {
				t.Fatalf("%s: %v", testCase.name, err)
			}
			if got != stored {
				t.Errorf("%s = %q, want %q", testCase.name, got, stored)
			}
		})

		t.Run(testCase.name+"/empty row is still the empty string", func(t *testing.T) {
			handle := newTestDB(t)
			setOptions(t, handle, map[string]string{testCase.optionKey: ""})
			service := New(handle)

			got, err := testCase.call(service, context.Background())
			if err != nil {
				t.Fatalf("%s: %v", testCase.name, err)
			}
			if got != "" {
				t.Errorf("%s = %q, want empty string", testCase.name, got)
			}
		})
	}
}

// TestBranding pins the three branding keys and the two literals Node applies
// after `||` when the row is missing OR empty.
func TestBranding(t *testing.T) {
	t.Run("unset database uses the Node defaults", func(t *testing.T) {
		service := New(newTestDB(t))

		got, err := service.Branding(context.Background())
		if err != nil {
			t.Fatalf("Branding: %v", err)
		}
		want := Branding{SiteName: "蜂鸟推送", SiteNameEn: "NectarPush", Icon: ""}
		if got != want {
			t.Errorf("Branding = %+v, want %+v", got, want)
		}
	})

	t.Run("stored values win, icon is passed through untouched", func(t *testing.T) {
		handle := newTestDB(t)
		const icon = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUg=="
		setOptions(t, handle, map[string]string{
			"SystemName":      "推送中心",
			"SiteEnglishName": "PushHub",
			"SiteIcon":        icon,
		})
		service := New(handle)

		got, err := service.Branding(context.Background())
		if err != nil {
			t.Fatalf("Branding: %v", err)
		}
		want := Branding{SiteName: "推送中心", SiteNameEn: "PushHub", Icon: icon}
		if got != want {
			t.Errorf("Branding = %+v, want %+v", got, want)
		}
	})

	t.Run("empty rows fall back to the literals for names but not icon", func(t *testing.T) {
		handle := newTestDB(t)
		setOptions(t, handle, map[string]string{
			"SystemName":      "",
			"SiteEnglishName": "",
			"SiteIcon":        "",
		})
		service := New(handle)

		got, err := service.Branding(context.Background())
		if err != nil {
			t.Fatalf("Branding: %v", err)
		}
		want := Branding{SiteName: "蜂鸟推送", SiteNameEn: "NectarPush", Icon: ""}
		if got != want {
			t.Errorf("Branding = %+v, want %+v (Node: get(k) || literal)", got, want)
		}
	})
}

// TestTurnstile pins getBool's strict string comparison and the fact that a
// disabled widget still answers with the object, not null.
func TestTurnstile(t *testing.T) {
	cases := []struct {
		name    string
		options map[string]string
		want    Turnstile
	}{
		{
			name: "unset is disabled with an empty key",
			want: Turnstile{Enabled: false, SiteKey: ""},
		},
		{
			name:    "literal true enables and exposes the site key",
			options: map[string]string{"TurnstileCheckEnabled": "true", "TurnstileSiteKey": "0x4AAAAAAA"},
			want:    Turnstile{Enabled: true, SiteKey: "0x4AAAAAAA"},
		},
		{
			name:    "TRUE is not the literal Node compares against",
			options: map[string]string{"TurnstileCheckEnabled": "TRUE", "TurnstileSiteKey": "key"},
			want:    Turnstile{Enabled: false, SiteKey: "key"},
		},
		{
			name:    "one is not true either",
			options: map[string]string{"TurnstileCheckEnabled": "1"},
			want:    Turnstile{Enabled: false, SiteKey: ""},
		},
		{
			name:    "disabled still returns the configured key",
			options: map[string]string{"TurnstileCheckEnabled": "false", "TurnstileSiteKey": "key"},
			want:    Turnstile{Enabled: false, SiteKey: "key"},
		},
		{
			name:    "empty switch row falls back to the false default",
			options: map[string]string{"TurnstileCheckEnabled": "", "TurnstileSiteKey": ""},
			want:    Turnstile{Enabled: false, SiteKey: ""},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			handle := newTestDB(t)
			if len(testCase.options) > 0 {
				setOptions(t, handle, testCase.options)
			}
			service := New(handle)

			got, err := service.Turnstile(context.Background())
			if err != nil {
				t.Fatalf("Turnstile: %v", err)
			}
			if got != testCase.want {
				t.Errorf("Turnstile = %+v, want %+v", got, testCase.want)
			}
		})
	}
}

// TestDefaultsMatchOptionsService pins the DEFAULT_OPTIONS copy: a fresh
// database must answer like a fresh Node install, and the admin module will read
// the same map.
func TestDefaultsMatchOptionsService(t *testing.T) {
	want := map[string]string{
		"SystemName":                "蜂鸟推送",
		"SiteEnglishName":           "NectarPush",
		"SiteIcon":                  "",
		"ServerAddress":             "",
		"RegisterEnabled":           "true",
		"PasswordLoginEnabled":      "true",
		"EmailVerificationEnabled":  "false",
		"MessagePersistenceEnabled": "true",
		"MessageRenderEnabled":      "true",
		"SMTPServer":                "",
		"SMTPAccount":               "",
		"SMTPPort":                  "465",
		"SMTPToken":                 "",
		"OAuth2Providers":           "[]",
		"TurnstileCheckEnabled":     "false",
		"TurnstileSiteKey":          "",
		"TurnstileSecretKey":        "",
		"Notice":                    "",
		"About":                     "",
		"Footer":                    "",
		"HomePageLink":              "",
	}
	if len(Defaults) != len(want) {
		t.Fatalf("Defaults has %d entries, want %d (DEFAULT_OPTIONS)", len(Defaults), len(want))
	}
	for key, value := range want {
		got, ok := Defaults[key]
		if !ok {
			t.Errorf("Defaults is missing %q", key)
			continue
		}
		if got != value {
			t.Errorf("Defaults[%q] = %q, want %q", key, got, value)
		}
	}
}

// TestMissingDatabase makes the nil-DB contract explicit: every endpoint
// reports ErrNoDatabase so the HTTP layer can answer 500 instead of rendering
// placeholder branding.
func TestMissingDatabase(t *testing.T) {
	service := New(nil)
	ctx := context.Background()

	calls := map[string]func() error{
		"About":        func() error { _, err := service.About(ctx); return err },
		"Announcement": func() error { _, err := service.Announcement(ctx); return err },
		"Footer":       func() error { _, err := service.Footer(ctx); return err },
		"Branding":     func() error { _, err := service.Branding(ctx); return err },
		"Turnstile":    func() error { _, err := service.Turnstile(ctx); return err },
	}
	for name, call := range calls {
		if err := call(); !errors.Is(err, ErrNoDatabase) {
			t.Errorf("%s error = %v, want ErrNoDatabase", name, err)
		}
	}
}

// TestClosedDatabase proves a real query failure is NOT reported as
// ErrNoDatabase — the handler must surface it as INTERNAL_ERROR, not as the
// "not configured" case.
func TestClosedDatabase(t *testing.T) {
	handle := newTestDB(t)
	if err := handle.Close(); err != nil {
		t.Fatalf("close fixture db: %v", err)
	}
	service := New(handle)

	_, err := service.Branding(context.Background())
	if err == nil {
		t.Fatal("Branding on a closed pool = nil error, want failure")
	}
	if errors.Is(err, ErrNoDatabase) {
		t.Errorf("error = %v, want the driver error wrapped, not ErrNoDatabase", err)
	}
}
