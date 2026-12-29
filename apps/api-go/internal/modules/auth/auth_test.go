package auth

import (
	"bytes"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// TestStatusForCode pins the status table to the shared one in
// internal/http/errors.go. The module keeps its own copy because it cannot
// import that package (cycle); a drift here would silently change a response
// status, so every code the module can emit is listed.
func TestStatusForCode(t *testing.T) {
	cases := map[string]int{
		CodeValidationFailed:   422,
		CodeUnauthorized:       401,
		CodeForbidden:          403,
		CodeUserDisabled:       403,
		CodeUserNotFound:       404,
		CodeDuplicateName:      422,
		CodeSMTPNotConfigured:  422,
		CodeInternalError:      500,
		CodePasswordChangeReqr: 403,
		"NOT_A_CODE":           500,
	}
	for code, want := range cases {
		if got := StatusForCode(code); got != want {
			t.Errorf("StatusForCode(%q) = %d, want %d", code, got, want)
		}
	}
}

// TestValidationMessages checks the Zod translation: the joined message text,
// the details array and the issue order (schema key order).
func TestValidationMessages(t *testing.T) {
	cases := []struct {
		name        string
		err         error
		wantMessage string
		wantFields  []string
	}{
		{
			name:        "login empty body",
			err:         validateLogin(LoginInput{}),
			wantMessage: "参数校验失败：username Required；password Required",
			wantFields:  []string{"username", "password"},
		},
		{
			name:        "login short password passes min(1)",
			err:         validateLogin(LoginInput{Username: "root", Password: "abc"}),
			wantMessage: "",
			wantFields:  nil,
		},
		{
			name:        "register short password",
			err:         validateRegister(RegisterInput{Username: "root", Password: "short"}),
			wantMessage: "参数校验失败：password String must contain at least 8 character(s)",
			wantFields:  []string{"password"},
		},
		{
			name:        "register long username",
			err:         validateRegister(RegisterInput{Username: "abcdefghijklmn", Password: "12345678"}),
			wantMessage: "参数校验失败：username String must contain at most 12 character(s)",
			wantFields:  []string{"username"},
		},
		{
			name:        "register long display name",
			err:         validateRegister(RegisterInput{Username: "root", Password: "12345678", DisplayName: strPtr("abcdefghijklmnopqrstu")}),
			wantMessage: "参数校验失败：display_name String must contain at most 20 character(s)",
			wantFields:  []string{"display_name"},
		},
		{
			name:        "register invalid email",
			err:         validateRegister(RegisterInput{Username: "root", Password: "12345678", Email: strPtr("nope")}),
			wantMessage: "参数校验失败：email Invalid email",
			wantFields:  []string{"email"},
		},
		{
			name:        "verification invalid email",
			err:         validateEmailOnly("nope"),
			wantMessage: "参数校验失败：email Invalid email",
			wantFields:  []string{"email"},
		},
		{
			name:        "reset confirm short token and password",
			err:         validateResetConfirm(ConfirmResetInput{Email: "a@b.co", Token: "abc", NewPassword: "x", NewPasswordConfirm: "x"}),
			wantMessage: "参数校验失败：token String must contain at least 8 character(s)；new_password String must contain at least 8 character(s)；new_password_confirm String must contain at least 8 character(s)",
			wantFields:  []string{"token", "new_password", "new_password_confirm"},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if testCase.wantMessage == "" {
				if testCase.err != nil {
					t.Fatalf("expected no error, got %v", testCase.err)
				}
				return
			}
			failure, ok := AsError(testCase.err)
			if !ok {
				t.Fatalf("expected a business error, got %v", testCase.err)
			}
			if failure.Code != CodeValidationFailed {
				t.Errorf("code = %q, want %q", failure.Code, CodeValidationFailed)
			}
			if failure.Status != 422 {
				t.Errorf("status = %d, want 422", failure.Status)
			}
			if failure.Message != testCase.wantMessage {
				t.Errorf("message = %q, want %q", failure.Message, testCase.wantMessage)
			}
			if len(failure.Details) != len(testCase.wantFields) {
				t.Fatalf("details = %d, want %d", len(failure.Details), len(testCase.wantFields))
			}
			for i, field := range testCase.wantFields {
				if failure.Details[i].Field != field {
					t.Errorf("details[%d].field = %q, want %q", i, failure.Details[i].Field, field)
				}
			}
		})
	}
}

// TestIsZodEmail covers the pattern Zod's z.string().email() uses, including the
// two lookaheads that had to be hoisted for RE2.
func TestIsZodEmail(t *testing.T) {
	valid := []string{"a@b.co", "first.last@example.com", "user+tag@sub.example.org", "o'brien@example.ie"}
	invalid := []string{"", "nope", "@b.co", "a@b", "a@b.c", ".a@b.co", "a..b@b.co", "a@@b.co", "a@b..co"}
	for _, value := range valid {
		if !isZodEmail(value) {
			t.Errorf("isZodEmail(%q) = false, want true", value)
		}
	}
	for _, value := range invalid {
		if isZodEmail(value) {
			t.Errorf("isZodEmail(%q) = true, want false", value)
		}
	}
}

// TestIsoMillis pins the toISOString rendering: three fractional digits even on
// a whole second, and always UTC with a Z suffix.
func TestIsoMillis(t *testing.T) {
	cases := map[int64]string{
		0:             "1970-01-01T00:00:00.000Z",
		1700000000000: "2023-11-14T22:13:20.000Z",
		1700000000123: "2023-11-14T22:13:20.123Z",
		1700000000001: "2023-11-14T22:13:20.001Z",
		-86400000:     "1969-12-31T00:00:00.000Z",
	}
	for ms, want := range cases {
		if got := isoMillis(ms); got != want {
			t.Errorf("isoMillis(%d) = %q, want %q", ms, got, want)
		}
	}
}

// TestToView checks the user view: null email/default_channel, the booleans and
// the ISO timestamps.
func TestToView(t *testing.T) {
	view := toView(db.User{
		ID:                     7,
		Username:               "root",
		DisplayName:            "root",
		Role:                   "root",
		Status:                 "active",
		MustChangePassword:     true,
		AllowSendEmailToOthers: true,
		AllowSaveMessage:       true,
		CreatedAt:              1700000000123,
	})
	if view.ID != 7 || view.Username != "root" || view.Role != "root" || view.Status != "active" {
		t.Fatalf("unexpected view: %+v", view)
	}
	if view.Email != nil {
		t.Errorf("email = %v, want nil (Node: deleted/absent -> null)", *view.Email)
	}
	if view.DefaultChannel != nil {
		t.Errorf("default_channel = %v, want nil", *view.DefaultChannel)
	}
	if view.DeletedAt != nil {
		t.Errorf("deleted_at = %v, want nil", *view.DeletedAt)
	}
	if !view.Permissions.SendEmailToOthers || !view.Permissions.SaveMessage {
		t.Errorf("permissions = %+v, want both true", view.Permissions)
	}
	if !view.MustChangePassword {
		t.Error("must_change_password = false, want true")
	}
	if view.CreatedAt != "2023-11-14T22:13:20.123Z" {
		t.Errorf("created_at = %q", view.CreatedAt)
	}

	email := sql.NullString{String: "a@b.co", Valid: true}
	channel := sql.NullString{String: "email", Valid: true}
	withEmail := toView(db.User{Email: email, DefaultChannel: channel, DeletedAt: sql.NullInt64{Int64: 1700000000000, Valid: true}})
	if withEmail.Email == nil || *withEmail.Email != "a@b.co" {
		t.Errorf("email = %v, want a@b.co", withEmail.Email)
	}
	if withEmail.DefaultChannel == nil || *withEmail.DefaultChannel != "email" {
		t.Errorf("default_channel = %v, want email", withEmail.DefaultChannel)
	}
	if withEmail.DeletedAt == nil || *withEmail.DeletedAt != "2023-11-14T22:13:20.000Z" {
		t.Errorf("deleted_at = %v", withEmail.DeletedAt)
	}
}

// TestSettingsSMTP checks the applySmtp() derivation: both SMTPServer and
// SMTPAccount must be present, the port defaults to 465 and only a positive
// integer overrides it.
func TestSettingsSMTP(t *testing.T) {
	cases := []struct {
		name   string
		values map[string]string
		wantOK bool
		want   SMTPConfig
	}{
		{"nothing configured", nil, false, SMTPConfig{}},
		{"host only", map[string]string{"SMTPServer": "smtp.example.com"}, false, SMTPConfig{}},
		{"account only", map[string]string{"SMTPAccount": "a@b.co"}, false, SMTPConfig{}},
		{
			name:   "host and account",
			values: map[string]string{"SMTPServer": "smtp.example.com", "SMTPAccount": "a@b.co", "SMTPToken": "secret"},
			wantOK: true,
			want:   SMTPConfig{Host: "smtp.example.com", Port: 465, Account: "a@b.co", Token: "secret"},
		},
		{
			name:   "explicit port",
			values: map[string]string{"SMTPServer": "h", "SMTPAccount": "a", "SMTPPort": "587"},
			wantOK: true,
			want:   SMTPConfig{Host: "h", Port: 587, Account: "a"},
		},
		{
			name:   "non-numeric port falls back to 465",
			values: map[string]string{"SMTPServer": "h", "SMTPAccount": "a", "SMTPPort": "abc"},
			wantOK: true,
			want:   SMTPConfig{Host: "h", Port: 465, Account: "a"},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			values := map[string]string{}
			for key, value := range testCase.values {
				values[key] = value
			}
			settings := Settings{values: values}
			got, ok := settings.SMTP()
			if ok != testCase.wantOK {
				t.Fatalf("ok = %v, want %v", ok, testCase.wantOK)
			}
			if got != testCase.want {
				t.Errorf("got %+v, want %+v", got, testCase.want)
			}
		})
	}
}

// TestSettingsDefaults checks the Option/Default merge: a missing key falls back
// to public.Defaults, and a present empty row wins over the default.
func TestSettingsDefaults(t *testing.T) {
	settings := Settings{values: map[string]string{}}
	if !settings.Bool("RegisterEnabled") {
		t.Error("RegisterEnabled = false, want the DEFAULT_OPTIONS value true")
	}
	if settings.Bool("EmailVerificationEnabled") {
		t.Error("EmailVerificationEnabled = true, want false")
	}
	empty := Settings{values: map[string]string{"RegisterEnabled": ""}}
	if empty.Bool("RegisterEnabled") {
		t.Error("an empty Option row must override the default and read as false")
	}
}

// TestEncodeURIComponent pins JavaScript's escaping, which differs from Go's
// url.QueryEscape for spaces and the !'()* set.
func TestEncodeURIComponent(t *testing.T) {
	cases := map[string]string{
		"a@b.co": "a%40b.co",
		"a b":    "a%20b",
		"a+b":    "a%2Bb",
		"a!'()*": "a!'()*",
		"a/b":    "a%2Fb",
	}
	for input, want := range cases {
		if got := encodeURIComponent(input); got != want {
			t.Errorf("encodeURIComponent(%q) = %q, want %q", input, got, want)
		}
	}
}

// TestVerificationCode checks the six-digit range and padding.
func TestVerificationCode(t *testing.T) {
	// A zero-filled reader maps to 100000; the modulo keeps the value in range.
	service := New(nil, Config{Rand: bytes.NewReader(make([]byte, 64))})
	code, err := service.verificationCode()
	if err != nil {
		t.Fatalf("verificationCode: %v", err)
	}
	if len(code) != 6 || code != "100000" {
		t.Errorf("code = %q, want 100000", code)
	}

	// Every other byte pattern must still land in [100000, 999999] and keep six
	// digits; the modulo is what guarantees it without rejection sampling.
	for pattern := 0; pattern < 32; pattern++ {
		service = New(nil, Config{Rand: bytes.NewReader(bytes.Repeat([]byte{byte(pattern * 8)}, 8))})
		code, err = service.verificationCode()
		if err != nil {
			t.Fatalf("verificationCode: %v", err)
		}
		if len(code) != 6 {
			t.Fatalf("code = %q, want six characters", code)
		}
		numeric := 0
		for _, digit := range code {
			if digit < '0' || digit > '9' {
				t.Fatalf("code = %q, want digits only", code)
			}
			numeric = numeric*10 + int(digit-'0')
		}
		if numeric < 100000 || numeric > 999999 {
			t.Fatalf("code = %q, want 100000..999999", code)
		}
	}
}

// TestRandomHex checks randomToken(8): 16 lowercase hex characters.
func TestRandomHex(t *testing.T) {
	service := New(nil, Config{Rand: bytes.NewReader(bytes.Repeat([]byte{0xab}, 8))})
	token, err := service.randomHex(8)
	if err != nil {
		t.Fatalf("randomHex: %v", err)
	}
	if token != "abababababababab" {
		t.Errorf("token = %q, want 16 hex characters", token)
	}
}

// TestErrorMessage checks the error text used in logs.
func TestErrorMessage(t *testing.T) {
	err := newError(CodeUnauthorized, msgInvalidCredentials)
	if err.Error() != "UNAUTHORIZED: 用户名或密码错误" {
		t.Errorf("Error() = %q", err.Error())
	}
	if _, ok := AsError(err); !ok {
		t.Error("AsError did not recognise the business error")
	}
	if _, ok := AsError(nil); ok {
		t.Error("AsError(nil) = true")
	}
}

// TestEmailChannelConfig checks the JSON shape written for a new email channel
// (JSON.stringify({account_id: email}) with no spaces).
func TestEmailChannelConfig(t *testing.T) {
	if got := emailChannelConfig("a@b.co"); got != `{"account_id":"a@b.co"}` {
		t.Errorf("emailChannelConfig = %s", got)
	}
	merged := mergeChannelAccountID(`{"account_id":"old@b.co","extra":true}`, "new@b.co")
	if merged != `{"account_id":"new@b.co","extra":true}` {
		t.Errorf("mergeChannelAccountID = %s", merged)
	}
	if got := mergeChannelAccountID("not json", "x@y.co"); got != `{"account_id":"x@y.co"}` {
		t.Errorf("mergeChannelAccountID(bad json) = %s", got)
	}
}

// TestNowDefaults guards the injected-clock contract: New fills Now so callers
// never have to.
func TestNowDefaults(t *testing.T) {
	service := New(nil, Config{})
	before := time.Now().Add(-time.Second)
	now := service.now()
	if now.Before(before) {
		t.Errorf("now() = %v, want roughly now", now)
	}
	if service.nowMillis() != now.UnixMilli() {
		t.Errorf("nowMillis() disagrees with now()")
	}
}

// TestVerificationTTL pins the two lifetimes against the Node literals.
func TestVerificationTTL(t *testing.T) {
	if verificationCodeTTL != 10*time.Minute {
		t.Errorf("verificationCodeTTL = %v, want 10m", verificationCodeTTL)
	}
	if resetTokenTTL != 30*time.Minute {
		t.Errorf("resetTokenTTL = %v, want 30m", resetTokenTTL)
	}
	if !strings.Contains(msgInvalidResetToken, "重置链接") {
		t.Errorf("msgInvalidResetToken = %q", msgInvalidResetToken)
	}
}

// strPtr is the pointer helper the table above needs.
func strPtr(value string) *string {
	return &value
}
