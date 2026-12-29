package http

import (
	"encoding/json"
	"io"
	stdhttp "net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestEnvelopeWriteOK pins the success envelope measured on Node:
// {"success":true,"message":"","data":...} — data is always present, null when
// the handler passes nil (apps/api/src/common/envelope.interceptor.ts:14).
func TestEnvelopeWriteOK(t *testing.T) {
	recorder := httptest.NewRecorder()
	WriteOK(recorder, httptest.NewRequest("GET", "/api/version", nil), "", nil)

	if got, want := recorder.Code, 200; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if got, want := recorder.Header().Get("Content-Type"), "application/json; charset=utf-8"; got != want {
		t.Errorf("Content-Type = %q, want %q", got, want)
	}

	body := recorder.Body.Bytes()
	t.Logf("WriteOK(empty) → %s", body)

	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("response is not valid JSON: %v (%s)", err, body)
	}
	if got, want := sortedKeys(decoded), []string{"data", "message", "success"}; !equalStrings(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
	if got, want := decoded["success"], any(true); got != want {
		t.Errorf("success = %v, want true", got)
	}
	if got, want := decoded["message"], any(""); got != want {
		t.Errorf("message = %v, want empty string", got)
	}
	value, present := decoded["data"]
	if !present {
		t.Error("data must be present even when nil")
	}
	if value != nil {
		t.Errorf("data = %v, want null", value)
	}
}

// TestEnvelopeWriteOKData checks that a payload is nested under data and that
// the message field is carried through (a few endpoints return text).
func TestEnvelopeWriteOKData(t *testing.T) {
	payload := map[string]any{"mode": "not_configured", "version": "0.1.0"}
	recorder := httptest.NewRecorder()
	WriteOK(recorder, httptest.NewRequest("GET", "/api/health", nil), "服务正常", payload)

	var decoded struct {
		Success bool           `json:"success"`
		Message string         `json:"message"`
		Data    map[string]any `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("decode: %v (%s)", err, recorder.Body.String())
	}
	if !decoded.Success {
		t.Error("success = false, want true")
	}
	if decoded.Message != "服务正常" {
		t.Errorf("message = %q, want 服务正常", decoded.Message)
	}
	if decoded.Data["mode"] != "not_configured" || decoded.Data["version"] != "0.1.0" {
		t.Errorf("data = %v, want the payload", decoded.Data)
	}
}

// TestEnvelopeWriteEnvelopeOKStatus checks the explicit-status variant used for
// create endpoints (201).
func TestEnvelopeWriteEnvelopeOKStatus(t *testing.T) {
	recorder := httptest.NewRecorder()
	WriteEnvelopeOK(recorder, nil, 201, "创建成功", map[string]any{"id": 7})

	if got, want := recorder.Code, 201; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if recorder.Header().Get("Content-Type") != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q, want application/json; charset=utf-8", recorder.Header().Get("Content-Type"))
	}
}

// TestEnvelopeFieldSet asserts the struct's JSON tags and omitempty behaviour:
// success is always emitted, data is omitted when empty, and no Go field name
// ever leaks onto the wire.
func TestEnvelopeFieldSet(t *testing.T) {
	tests := []struct {
		name string
		in   Envelope
		want []string
	}{
		{"success only", Envelope{Success: true, Message: "ok"}, []string{"message", "success"}},
		{"failure without data", Envelope{Success: false, Message: "boom"}, []string{"message", "success"}},
		{"with data", Envelope{Success: true, Message: "ok", Data: []string{"a"}}, []string{"data", "message", "success"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := json.Marshal(tc.in)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			var decoded map[string]any
			if unmarshalErr := json.Unmarshal(encoded, &decoded); unmarshalErr != nil {
				t.Fatalf("unmarshal: %v", unmarshalErr)
			}
			if got := sortedKeys(decoded); !equalStrings(got, tc.want) {
				t.Errorf("keys = %v, want %v", got, tc.want)
			}
			for _, leak := range []string{"Success", "Message", "Data"} {
				if _, present := decoded[leak]; present {
					t.Errorf("Go field name %q leaked onto the wire: %s", leak, encoded)
				}
			}
		})
	}
}

// TestEnvelopePage pins the paginated payload shape and the total_pages
// derivation used by Node (Math.ceil(total/page_size), 0 when total is 0).
func TestEnvelopePage(t *testing.T) {
	type row struct {
		ID int `json:"id"`
	}

	empty := NewPage([]row{}, 1, 20, 0)
	encoded, err := json.Marshal(empty)
	if err != nil {
		t.Fatalf("marshal empty page: %v", err)
	}
	t.Logf("NewPage(empty) → %s", encoded)

	var decoded struct {
		Items []row `json:"items"`
		Page  struct {
			Page       int `json:"page"`
			PageSize   int `json:"page_size"`
			Total      int `json:"total"`
			TotalPages int `json:"total_pages"`
		} `json:"page"`
	}
	if unmarshalErr := json.Unmarshal(encoded, &decoded); unmarshalErr != nil {
		t.Fatalf("unmarshal: %v", unmarshalErr)
	}
	if decoded.Items == nil {
		t.Error("items must render as [] rather than null")
	}
	if decoded.Page.Page != 1 || decoded.Page.PageSize != 20 || decoded.Page.Total != 0 || decoded.Page.TotalPages != 0 {
		t.Errorf("page = %+v, want {1 20 0 0}", decoded.Page)
	}

	// Total 45 at page_size 20 → 3 pages; 40 → 2 (exact multiple).
	cases := []struct{ total, pageSize, want int }{
		{45, 20, 3},
		{40, 20, 2},
		{1, 20, 1},
		{0, 20, 0},
		{5, 0, 0}, // defensive: never divide by zero
	}
	for _, tc := range cases {
		if got := totalPages(tc.total, tc.pageSize); got != tc.want {
			t.Errorf("totalPages(%d,%d) = %d, want %d", tc.total, tc.pageSize, got, tc.want)
		}
	}
}

// TestValidateDecodeJSON covers every body-framing branch measured on the Node
// service. The expected messages are the literal Node responses, so a diff here
// means a wire-format regression.
func TestValidateDecodeJSON(t *testing.T) {
	type credentials struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}

	tests := []struct {
		name        string
		contentType string
		body        string
		wantErr     bool
		wantStatus  int
		wantCode    ErrorCode
		wantMessage string
		wantDetails int
	}{
		{
			name:        "json empty body is a 400 with Fastify text",
			contentType: "application/json",
			body:        "",
			wantErr:     true,
			wantStatus:  400,
			wantCode:    CodeValidationFailed,
			wantMessage: "Body cannot be empty when content-type is set to 'application/json'",
		},
		{
			name:        "json invalid body is a 400 with Fastify text",
			contentType: "application/json",
			body:        "{bad",
			wantErr:     true,
			wantStatus:  400,
			wantCode:    CodeValidationFailed,
			wantMessage: "Body is not valid JSON but content-type is set to 'application/json'",
		},
		{
			name:        "json trailing garbage is a 400",
			contentType: "application/json",
			body:        `{"username":"root"} trailing`,
			wantErr:     true,
			wantStatus:  400,
			wantCode:    CodeValidationFailed,
			wantMessage: "Body is not valid JSON but content-type is set to 'application/json'",
		},
		{
			name:        "json whitespace-only body is a 400",
			contentType: "application/json",
			body:        "   ",
			wantErr:     true,
			wantStatus:  400,
			wantCode:    CodeValidationFailed,
			wantMessage: "Body is not valid JSON but content-type is set to 'application/json'",
		},
		{
			name:        "json object decodes and strips unknown fields",
			contentType: "application/json; charset=utf-8",
			body:        `{"username":"root","password":"123456","bogus":1,"nested":{"a":1}}`,
		},
		{
			name:        "json null is not an object",
			contentType: "application/json",
			body:        `null`,
			wantErr:     true,
			wantStatus:  422,
			wantCode:    CodeValidationFailed,
			wantMessage: "参数校验失败：(body) Expected object, received null",
			wantDetails: 1,
		},
		{
			name:        "json array is not an object",
			contentType: "application/json",
			body:        `[]`,
			wantErr:     true,
			wantStatus:  422,
			wantCode:    CodeValidationFailed,
			wantMessage: "参数校验失败：(body) Expected object, received array",
			wantDetails: 1,
		},
		{
			name:        "json string is not an object",
			contentType: "application/json",
			body:        `"hello"`,
			wantErr:     true,
			wantStatus:  422,
			wantCode:    CodeValidationFailed,
			wantMessage: "参数校验失败：(body) Expected object, received string",
			wantDetails: 1,
		},
		{
			name:        "json number is not an object",
			contentType: "application/json",
			body:        `42`,
			wantErr:     true,
			wantStatus:  422,
			wantCode:    CodeValidationFailed,
			wantMessage: "参数校验失败：(body) Expected object, received number",
			wantDetails: 1,
		},
		{
			name:        "json boolean is not an object",
			contentType: "application/json",
			body:        `true`,
			wantErr:     true,
			wantStatus:  422,
			wantCode:    CodeValidationFailed,
			wantMessage: "参数校验失败：(body) Expected object, received boolean",
			wantDetails: 1,
		},
		{
			name:        "text/plain arrives as a string",
			contentType: "text/plain",
			body:        `{"username":"root"}`,
			wantErr:     true,
			wantStatus:  422,
			wantCode:    CodeValidationFailed,
			wantMessage: "参数校验失败：(body) Expected object, received string",
			wantDetails: 1,
		},
		{
			name:        "unregistered media type is a 415",
			contentType: "application/xml",
			body:        `<login/>`,
			wantErr:     true,
			wantStatus:  415,
			wantCode:    CodeInternalError,
			wantMessage: "Unsupported Media Type",
		},
		{
			name:        "vendor json is not registered",
			contentType: "application/vnd.api+json",
			body:        `{}`,
			wantErr:     true,
			wantStatus:  415,
			wantCode:    CodeInternalError,
			wantMessage: "Unsupported Media Type",
		},
		{
			name:        "missing content-type and empty body is Required",
			contentType: "",
			body:        "",
			wantErr:     true,
			wantStatus:  422,
			wantCode:    CodeValidationFailed,
			wantMessage: "参数校验失败：(body) Required",
			wantDetails: 1,
		},
		{
			name:        "missing content-type with body is a 415",
			contentType: "",
			body:        `{"username":"root"}`,
			wantErr:     true,
			wantStatus:  415,
			wantCode:    CodeInternalError,
			wantMessage: "Unsupported Media Type",
		},
		{
			name:        "form body decodes into the payload",
			contentType: "application/x-www-form-urlencoded",
			body:        "username=root&password=123456",
		},
		{
			name:        "empty form body decodes to an empty object",
			contentType: "application/x-www-form-urlencoded",
			body:        "",
		},
		{
			name:        "text/html is not registered",
			contentType: "text/html",
			body:        "hello",
			wantErr:     true,
			wantStatus:  415,
			wantCode:    CodeInternalError,
			wantMessage: "Unsupported Media Type",
		},
		{
			name:        "text/csv is not registered",
			contentType: "text/csv",
			body:        "a,b",
			wantErr:     true,
			wantStatus:  415,
			wantCode:    CodeInternalError,
			wantMessage: "Unsupported Media Type",
		},
		{
			name:        "field type mismatch is a 422 with field details",
			contentType: "application/json",
			body:        `{"username":123}`,
			wantErr:     true,
			wantStatus:  422,
			wantCode:    CodeValidationFailed,
			wantMessage: "参数校验失败：username Expected string, received number",
			wantDetails: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var body *strings.Reader
			if tc.body != "" {
				body = strings.NewReader(tc.body)
			} else {
				body = strings.NewReader("")
			}
			request := httptest.NewRequest("POST", "/api/auth/login", body)
			if tc.contentType != "" {
				request.Header.Set("Content-Type", tc.contentType)
			} else {
				request.Header.Del("Content-Type")
			}

			var dst credentials
			err := DecodeJSON(request, &dst)

			if !tc.wantErr {
				if err != nil {
					t.Fatalf("DecodeJSON returned %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatal("DecodeJSON returned nil, want an *APIError")
			}

			apiErr, ok := AsAPIError(err)
			if !ok {
				t.Fatalf("error is %T, want *APIError so WriteError renders the envelope", err)
			}
			if got := apiErr.HTTPStatus(); got != tc.wantStatus {
				t.Errorf("status = %d, want %d", got, tc.wantStatus)
			}
			if apiErr.Code != tc.wantCode {
				t.Errorf("code = %s, want %s", apiErr.Code, tc.wantCode)
			}
			if apiErr.Message != tc.wantMessage {
				t.Errorf("message = %q, want %q", apiErr.Message, tc.wantMessage)
			}
			if tc.wantDetails > 0 {
				issues, okIssues := apiErr.Details.([]FieldIssue)
				if !okIssues {
					t.Fatalf("details is %T, want []FieldIssue", apiErr.Details)
				}
				if len(issues) != tc.wantDetails {
					t.Errorf("details length = %d, want %d", len(issues), tc.wantDetails)
				}
			}
		})
	}
}

// TestValidateDecodeJSONBodyLimit checks the 1 MiB Fastify limit: 413 with
// INTERNAL_ERROR (Node keeps its default code because the status is not 400).
func TestValidateDecodeJSONBodyLimit(t *testing.T) {
	oversized := strings.Repeat("a", maxBodyBytes+1)
	request := httptest.NewRequest("POST", "/api/auth/login", strings.NewReader(oversized))
	request.Header.Set("Content-Type", "application/json")

	err := DecodeJSON(request, &map[string]any{})
	apiErr, ok := AsAPIError(err)
	if !ok {
		t.Fatalf("error = %v, want *APIError", err)
	}
	if got, want := apiErr.HTTPStatus(), 413; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if got, want := apiErr.Code, CodeInternalError; got != want {
		t.Errorf("code = %s, want %s", got, want)
	}
	if got, want := apiErr.Message, "Request body is too large"; got != want {
		t.Errorf("message = %q, want %q", got, want)
	}
}

// TestValidatePathID covers ParseIdPipe parity: digits only, >= 1, <= 2^53-1,
// and 404/NOT_FOUND (not 422) for anything malformed.
func TestValidatePathID(t *testing.T) {
	tests := []struct {
		name      string
		value     string
		set       bool
		wantID    int64
		wantErr   bool
		wantCode  ErrorCode
		wantInMsg string
	}{
		{name: "valid id", value: "42", set: true, wantID: 42},
		{name: "leading zeros are digits", value: "007", set: true, wantID: 7},
		{name: "max safe integer", value: "9007199254740991", set: true, wantID: 9007199254740991},
		{name: "non numeric", value: "abc", set: true, wantErr: true, wantCode: CodeNotFound, wantInMsg: "资源不存在"},
		{name: "zero", value: "0", set: true, wantErr: true, wantCode: CodeNotFound, wantInMsg: "资源不存在"},
		{name: "negative", value: "-1", set: true, wantErr: true, wantCode: CodeNotFound, wantInMsg: "资源不存在"},
		{name: "above max safe integer", value: "9007199254740992", set: true, wantErr: true, wantCode: CodeNotFound, wantInMsg: "资源不存在"},
		{name: "float", value: "1.5", set: true, wantErr: true, wantCode: CodeNotFound, wantInMsg: "资源不存在"},
		{name: "missing param", value: "", set: false, wantErr: true, wantCode: CodeNotFound, wantInMsg: "资源不存在"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest("GET", "/api/messages/1", nil)
			if tc.set {
				request.SetPathValue("id", tc.value)
			}

			id, err := PathID(request, "id")
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("PathID returned %v, want nil", err)
				}
				if id != tc.wantID {
					t.Errorf("id = %d, want %d", id, tc.wantID)
				}
				return
			}
			if err == nil {
				t.Fatalf("PathID = %d, want an error", id)
			}
			apiErr, ok := AsAPIError(err)
			if !ok {
				t.Fatalf("error is %T, want *APIError", err)
			}
			if got, want := apiErr.HTTPStatus(), 404; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
			if apiErr.Code != tc.wantCode {
				t.Errorf("code = %s, want %s", apiErr.Code, tc.wantCode)
			}
			if !strings.Contains(apiErr.Message, tc.wantInMsg) {
				t.Errorf("message = %q, want it to contain %q", apiErr.Message, tc.wantInMsg)
			}
		})
	}
}

// TestValidatePathIDAs covers the per-resource code/message variants that the
// Node controllers pass to ParseIdPipe.
func TestValidatePathIDAs(t *testing.T) {
	request := httptest.NewRequest("GET", "/api/users/abc", nil)
	request.SetPathValue("id", "abc")

	_, err := PathIDAs(request, "id", CodeUserNotFound, "")
	apiErr, ok := AsAPIError(err)
	if !ok {
		t.Fatalf("error = %v, want *APIError", err)
	}
	if got, want := apiErr.Code, CodeUserNotFound; got != want {
		t.Errorf("code = %s, want %s", got, want)
	}
	if got, want := apiErr.HTTPStatus(), 404; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if got, want := apiErr.Message, "用户不存在"; got != want {
		t.Errorf("message = %q, want %q", got, want)
	}

	_, err = PathIDAs(request, "id", CodeNotFound, "消息不存在")
	apiErr, ok = AsAPIError(err)
	if !ok {
		t.Fatalf("error = %v, want *APIError", err)
	}
	if got, want := apiErr.Message, "消息不存在"; got != want {
		t.Errorf("message = %q, want %q", got, want)
	}
}

// TestValidatePagination covers parsePageParam/parsePageSizeParam parity,
// including the "no clamping" rule: out-of-range values error out.
func TestValidatePagination(t *testing.T) {
	if got, err := ParsePage(""); err != nil || got != 1 {
		t.Errorf("ParsePage(empty) = (%d, %v), want (1, nil)", got, err)
	}
	if got, err := ParsePage("3"); err != nil || got != 3 {
		t.Errorf("ParsePage(3) = (%d, %v), want (3, nil)", got, err)
	}
	for _, raw := range []string{"0", "-1", "abc", "1.5", "9007199254740992"} {
		_, err := ParsePage(raw)
		apiErr, ok := AsAPIError(err)
		if !ok {
			t.Fatalf("ParsePage(%q) error = %v, want *APIError", raw, err)
		}
		if !strings.Contains(apiErr.Message, "参数校验失败：page 必须是大于 0 的整数") {
			t.Errorf("ParsePage(%q) message = %q", raw, apiErr.Message)
		}
		if got, want := apiErr.HTTPStatus(), 422; got != want {
			t.Errorf("ParsePage(%q) status = %d, want %d", raw, got, want)
		}
	}

	if got, err := ParsePageSize("", 20); err != nil || got != 20 {
		t.Errorf("ParsePageSize(empty) = (%d, %v), want (20, nil)", got, err)
	}
	if got, err := ParsePageSize("", 0); err != nil || got != 20 {
		t.Errorf("ParsePageSize(empty, 0) = (%d, %v), want the 20 default", got, err)
	}
	if got, err := ParsePageSize("100", 20); err != nil || got != 100 {
		t.Errorf("ParsePageSize(100) = (%d, %v), want (100, nil)", got, err)
	}
	for _, raw := range []string{"0", "101", "abc"} {
		_, err := ParsePageSize(raw, 20)
		apiErr, ok := AsAPIError(err)
		if !ok {
			t.Fatalf("ParsePageSize(%q) error = %v, want *APIError", raw, err)
		}
		if !strings.Contains(apiErr.Message, "参数校验失败：page_size 必须是 1 到 100 之间的整数") {
			t.Errorf("ParsePageSize(%q) message = %q", raw, apiErr.Message)
		}
	}

	// PageParams reads both parameters with Node's defaults.
	request := httptest.NewRequest("GET", "/api/messages?page=2&page_size=50", nil)
	if page, pageSize, err := PageParams(request); err != nil || page != 2 || pageSize != 50 {
		t.Errorf("PageParams = (%d, %d, %v), want (2, 50, nil)", page, pageSize, err)
	}
	request = httptest.NewRequest("GET", "/api/messages", nil)
	if page, pageSize, err := PageParams(request); err != nil || page != 1 || pageSize != 20 {
		t.Errorf("PageParams(default) = (%d, %d, %v), want (1, 20, nil)", page, pageSize, err)
	}
	request = httptest.NewRequest("GET", "/api/messages?page=0", nil)
	if _, _, err := PageParams(request); err == nil {
		t.Error("PageParams(page=0) must return an error")
	}
}

// TestValidateDateParam covers parseDateParam parity, including the field name
// appearing in the Chinese message.
func TestValidateDateParam(t *testing.T) {
	if value, present, err := ParseDateParam("", "since"); err != nil || present || value != "" {
		t.Errorf("ParseDateParam(empty) = (%q, %v, %v), want (\"\", false, nil)", value, present, err)
	}
	for _, raw := range []string{"2024-01-02T03:04:05Z", "2024-01-02T03:04:05+08:00", "2024-01-02", "2024-01-02 15:04:05"} {
		value, present, err := ParseDateParam(raw, "since")
		if err != nil || !present || value != raw {
			t.Errorf("ParseDateParam(%q) = (%q, %v, %v), want the raw value", raw, value, present, err)
		}
	}
	for _, field := range []string{"since", "until"} {
		_, _, err := ParseDateParam("notadate", field)
		apiErr, ok := AsAPIError(err)
		if !ok {
			t.Fatalf("ParseDateParam(notadate, %s) error = %v, want *APIError", field, err)
		}
		want := "参数校验失败：" + field + " 不是有效的时间"
		if apiErr.Message != want {
			t.Errorf("message = %q, want %q", apiErr.Message, want)
		}
		if got, wantStatus := apiErr.HTTPStatus(), 422; got != wantStatus {
			t.Errorf("status = %d, want %d", got, wantStatus)
		}
	}
}

// TestEnvelopeLiveServer exercises the writers through a real net/http round
// trip (not just httptest.ResponseRecorder) so the evidence file can show the
// bytes clients actually receive: status line, Content-Type with charset, and
// the exact JSON body. It also demonstrates the intended stage-3 handler shape:
// DecodeJSON → NewValidationError → WriteError.
func TestEnvelopeLiveServer(t *testing.T) {
	mux := stdhttp.NewServeMux()
	mux.HandleFunc("POST /api/auth/login", func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		var body struct {
			Username string `json:"username"`
		}
		if err := DecodeJSON(r, &body); err != nil {
			WriteError(w, r, err)
			return
		}
		if body.Username == "" {
			WriteError(w, r, NewValidationError(FieldIssue{Field: "username", Message: "Required"}))
			return
		}
		WriteOK(w, r, "", map[string]any{"ok": true})
	})

	server := httptest.NewServer(mux)
	defer server.Close()

	tests := []struct {
		name        string
		contentType string
		body        string
		wantStatus  int
		wantCode    ErrorCode
		wantMessage string
	}{
		{
			name:        "empty json body",
			contentType: "application/json",
			wantStatus:  400,
			wantCode:    CodeValidationFailed,
			wantMessage: "Body cannot be empty when content-type is set to 'application/json'",
		},
		{
			name:        "missing required field",
			contentType: "application/json",
			body:        `{}`,
			wantStatus:  422,
			wantCode:    CodeValidationFailed,
			wantMessage: "参数校验失败：username Required",
		},
		{
			name:        "text body",
			contentType: "text/plain",
			body:        "hello",
			wantStatus:  422,
			wantCode:    CodeValidationFailed,
			wantMessage: "参数校验失败：(body) Expected object, received string",
		},
		{
			name:        "unsupported media type",
			contentType: "application/xml",
			body:        "<login/>",
			wantStatus:  415,
			wantCode:    CodeInternalError,
			wantMessage: "Unsupported Media Type",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			request, err := stdhttp.NewRequest("POST", server.URL+"/api/auth/login", strings.NewReader(tc.body))
			if err != nil {
				t.Fatalf("new request: %v", err)
			}
			request.Header.Set("Content-Type", tc.contentType)

			response, err := server.Client().Do(request)
			if err != nil {
				t.Fatalf("do request: %v", err)
			}
			defer func() { _ = response.Body.Close() }()

			raw := make([]byte, 0, 256)
			buf := make([]byte, 256)
			for {
				n, readErr := response.Body.Read(buf)
				raw = append(raw, buf[:n]...)
				if readErr != nil {
					break
				}
			}

			if got, want := response.StatusCode, tc.wantStatus; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
			if got, want := response.Header.Get("Content-Type"), "application/json; charset=utf-8"; got != want {
				t.Errorf("Content-Type = %q, want %q", got, want)
			}
			t.Logf("HTTP %d %s", response.StatusCode, string(raw))

			var decoded map[string]any
			if unmarshalErr := json.Unmarshal(raw, &decoded); unmarshalErr != nil {
				t.Fatalf("body is not JSON: %v (%s)", unmarshalErr, raw)
			}
			if got, want := decoded["success"], any(false); got != want {
				t.Errorf("success = %v, want false", got)
			}
			if got, want := decoded["code"], any(string(tc.wantCode)); got != want {
				t.Errorf("code = %v, want %s", got, tc.wantCode)
			}
			if got, want := decoded["message"], any(tc.wantMessage); got != want {
				t.Errorf("message = %v, want %q", got, tc.wantMessage)
			}
		})
	}

	// Happy path: the success envelope keeps data and an empty message.
	request, err := stdhttp.NewRequest("POST", server.URL+"/api/auth/login", strings.NewReader(`{"username":"root"}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	successBody, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	t.Logf("HTTP %d %s", response.StatusCode, string(successBody))
	if got, want := response.StatusCode, 200; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if got, want := string(successBody), "{\"success\":true,\"message\":\"\",\"data\":{\"ok\":true}}"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
	if len(successBody) > 0 && successBody[len(successBody)-1] == '\n' {
		t.Errorf("body ends with a newline; Node writes JSON.stringify output without one")
	}
}

// TestEnvelopeNoTrailingNewline pins the exact byte shape of both envelopes.
// Node writes res.send(JSON.stringify(body)), which appends no newline, while
// json.Encoder.Encode always does — T2.7 acceptance measured Node's 404 body at
// 64 bytes and Go's at 65. The nodeBytes values below were measured with curl
// against apps/api/dist/main.js on :3199 (curl -w '%{size_download}'); the
// marshal-then-trim path in writeEnvelopeJSON is what keeps them equal.
func TestEnvelopeNoTrailingNewline(t *testing.T) {
	tests := []struct {
		name       string
		write      func(*httptest.ResponseRecorder, *stdhttp.Request)
		wantStatus int
		wantBody   string
		nodeBytes  int // measured on Node; 0 when Node has no equivalent response
	}{
		{
			name: "error not found",
			write: func(w *httptest.ResponseRecorder, r *stdhttp.Request) {
				WriteError(w, r, NewAPIError(CodeNotFound, ""))
			},
			wantStatus: 404,
			wantBody:   `{"success":false,"message":"资源不存在","code":"NOT_FOUND"}`,
			nodeBytes:  64,
		},
		{
			name: "error unsupported media type",
			write: func(w *httptest.ResponseRecorder, r *stdhttp.Request) {
				WriteError(w, r, unsupportedMediaTypeError())
			},
			wantStatus: 415,
			wantBody:   `{"success":false,"message":"Unsupported Media Type","code":"INTERNAL_ERROR"}`,
			nodeBytes:  76,
		},
		{
			name: "error body too large",
			write: func(w *httptest.ResponseRecorder, r *stdhttp.Request) {
				WriteError(w, r, bodyTooLargeError())
			},
			wantStatus: 413,
			wantBody:   `{"success":false,"message":"Request body is too large","code":"INTERNAL_ERROR"}`,
			nodeBytes:  79,
		},
		{
			name: "error empty json body",
			write: func(w *httptest.ResponseRecorder, r *stdhttp.Request) {
				WriteError(w, r, emptyJSONBodyError())
			},
			wantStatus: 400,
			wantBody:   `{"success":false,"message":"Body cannot be empty when content-type is set to 'application/json'","code":"VALIDATION_FAILED"}`,
			nodeBytes:  124,
		},
		{
			name: "success envelope",
			write: func(w *httptest.ResponseRecorder, r *stdhttp.Request) {
				WriteOK(w, r, "", map[string]bool{"ok": true})
			},
			wantStatus: 200,
			wantBody:   `{"success":true,"message":"","data":{"ok":true}}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			tc.write(recorder, httptest.NewRequest("GET", "/api/does-not-exist", nil))
			body := recorder.Body.Bytes()

			if got, want := recorder.Code, tc.wantStatus; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
			if got, want := string(body), tc.wantBody; got != want {
				t.Errorf("body = %q, want %q", got, want)
			}
			if len(body) != len(tc.wantBody) {
				t.Errorf("len(body) = %d, want %d", len(body), len(tc.wantBody))
			}
			if tc.nodeBytes != 0 && len(body) != tc.nodeBytes {
				t.Errorf("len(body) = %d bytes, Node measured %d bytes", len(body), tc.nodeBytes)
			}
			if len(body) > 0 && body[len(body)-1] == '\n' {
				t.Errorf("body ends with a newline (last byte %q); Node emits none", body[len(body)-1])
			}
			if got, want := recorder.Header().Get("Content-Type"), contentTypeEnvelope; got != want {
				t.Errorf("Content-Type = %q, want %q", got, want)
			}
			t.Logf("%d %d bytes %s", recorder.Code, len(body), body)
		})
	}
}

// TestEnvelopeNoHTMLEscaping pins the escaping rule: Node serializes with
// JSON.stringify, which leaves <, > and & untouched, while encoding/json's
// default escaper rewrites them to \u003c/\u003e/\u0026. writeEnvelopeJSON sets
// SetEscapeHTML(false); this test fails if a future refactor drops that call.
// Expected literal was produced by `node -e 'JSON.stringify({...})'`.
func TestEnvelopeNoHTMLEscaping(t *testing.T) {
	recorder := httptest.NewRecorder()
	WriteOK(recorder, httptest.NewRequest("GET", "/api/version", nil), "<script>&\"q\"", map[string]string{"s": "a<b>c&d"})

	want := `{"success":true,"message":"<script>&\"q\"","data":{"s":"a<b>c&d"}}`
	if got := recorder.Body.String(); got != want {
		t.Errorf("body = %q, want %q (Node JSON.stringify output)", got, want)
	}
	if strings.Contains(recorder.Body.String(), `\u003c`) || strings.Contains(recorder.Body.String(), `\u0026`) {
		t.Errorf("body contains HTML escapes; Node does not escape <, > or &")
	}
	t.Logf("%d bytes %s", recorder.Body.Len(), recorder.Body.String())
}
