package http

// Round-2 real-process rate-limit regression (NODE-02).
//
// The baseline Node integration test (apps/api/test/proxy.int.spec.ts, deleted
// with the Node backend) spawned dist/main.js and checked TRUST_PROXY on real
// sockets. These tests do the Go equivalent: they build the current tree's
// cmd/np binary from source, start it on loopback with a fresh temporary
// SQLite database, and drive real HTTP requests through it. They never reuse
// apps/api-go/bin/np and never touch real data or real accounts; the only
// login principal is the synthetic nonexistent user "qa-nobody".
//
// Behaviour pinned here comes from internal/http/rate_limit.go (ported from
// Node rate-limit.ts/main.ts):
//   - TRUST_PROXY is parsed as `getenv("TRUST_PROXY") == "true"` (exact
//     lowercase "true"); every other value and unset behave as false.
//   - When false, ClientIP is the loopback RemoteAddr, so varying
//     X-Forwarded-For values still share one bucket.
//   - /api, /push, /webhook (exact or slash-prefixed) are limited; static/SPA
//     paths are not; /apiary is not.
//   - POST /api/auth/login is the "critical" class: 20 per 20 minutes.
//   - /api default is 300 per 1 minute; /push and /webhook share the "push"
//     class: 60 per 3 minutes.
//   - A limited response is 429 with Retry-After and JSON code RATE_LIMITED.

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const (
	round2RealProcSessionSecret = "round2-real-process-session-secret-0123456789"
	round2RealProcEncryptionKey = "test-encryption-key-32-bytes-long!!"
	round2RealProcBinaryDefault = "/tmp/np2-interop/np"
)

var (
	round2BuildOnce sync.Once
	round2BuiltPath string
	round2BuildErr  error
	round2HTTP      = &http.Client{Timeout: 10 * time.Second}
)

// round2ProcessEnv builds a deterministic environment for the child: ambient
// TRUST_PROXY, DATABASE_URL, secrets, PORT, GOROOT, and any RATE_LIMIT_*
// overrides are removed before extra is applied. In particular an unset
// TRUST_PROXY really is absent from the child environment, distinct from an
// explicit empty value.
func round2ProcessEnv(extra map[string]string) []string {
	removed := map[string]bool{
		"TRUST_PROXY":    true,
		"DATABASE_URL":   true,
		"SESSION_SECRET": true,
		"ENCRYPTION_KEY": true,
		"PORT":           true,
		"GOROOT":         true,
	}
	env := make([]string, 0, len(os.Environ())+len(extra))
	for _, kv := range os.Environ() {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if removed[key] || strings.HasPrefix(key, "RATE_LIMIT_") {
			continue
		}
		env = append(env, kv)
	}
	for key, value := range extra {
		env = append(env, key+"="+value)
	}
	return env
}

// round2BuildServer compiles cmd/np from the current tree once per test
// binary and returns the output path. Default output is /tmp/np2-interop/np;
// NP2_INTEROP_BIN can override it for local experiments.
func round2BuildServer(t *testing.T) string {
	t.Helper()
	round2BuildOnce.Do(func() {
		path := os.Getenv("NP2_INTEROP_BIN")
		if path == "" {
			path = round2RealProcBinaryDefault
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			round2BuildErr = fmt.Errorf("create binary dir: %w", err)
			return
		}
		cmd := exec.Command("go", "build", "-o", path, "./cmd/np")
		cmd.Dir = filepath.Join("..", "..") // apps/api-go (tests run in internal/http)
		cmd.Env = round2ProcessEnv(nil)
		out, err := cmd.CombinedOutput()
		if err != nil {
			round2BuildErr = fmt.Errorf("build current cmd/np: %w\n%s", err, out)
			return
		}
		round2BuiltPath = path
	})
	if round2BuildErr != nil {
		t.Fatalf("%v", round2BuildErr)
	}
	return round2BuiltPath
}

func round2FreeLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve loopback port: %v", err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port
}

type round2Server struct {
	dir     string
	baseURL string
	logPath string
	cmd     *exec.Cmd
	done    chan error
	logFile *os.File
	stopped bool
}

func (s *round2Server) stop() {
	if s.stopped {
		return
	}
	s.stopped = true
	if s.cmd.Process != nil {
		_ = s.cmd.Process.Signal(syscall.SIGTERM)
	}
	select {
	case err := <-s.done:
		_ = err
	case <-time.After(5 * time.Second):
		_ = s.cmd.Process.Kill()
		err := <-s.done
		_ = err
	}
	if s.logFile != nil {
		_ = s.logFile.Close()
	}
}

func (s *round2Server) logs() string {
	data, err := os.ReadFile(s.logPath)
	if err != nil {
		return fmt.Sprintf("(could not read server log %s: %v)", s.logPath, err)
	}
	if len(data) == 0 {
		return "(empty server log)"
	}
	return string(data)
}

// round2StartServer starts a freshly built cmd/np on loopback with a fresh
// temporary SQLite database and waits for GET /api/health to answer 200.
// Server logs and the temporary database stay under /tmp/np2-interop/ for
// inspection after failures. A non-nil extraEnv entry is passed explicitly; an
// absent TRUST_PROXY key means the variable is unset, while TRUST_PROXY=""
// passes an explicit empty value.
func round2StartServer(t *testing.T, extraEnv map[string]string) *round2Server {
	t.Helper()
	binary := round2BuildServer(t)
	dir, err := os.MkdirTemp("/tmp/np2-interop", "realproc-*")
	if err != nil {
		t.Fatalf("create run dir: %v", err)
	}
	port := round2FreeLoopbackPort(t)
	logPath := filepath.Join(dir, "server.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatalf("create server log: %v", err)
	}
	envExtra := map[string]string{
		"PORT":           strconv.Itoa(port),
		"DATABASE_URL":   "file:" + filepath.Join(dir, "np.db"),
		"SESSION_SECRET": round2RealProcSessionSecret,
		"ENCRYPTION_KEY": round2RealProcEncryptionKey,
	}
	for key, value := range extraEnv {
		envExtra[key] = value
	}
	cmd := exec.Command(binary)
	cmd.Dir = dir
	cmd.Env = round2ProcessEnv(envExtra)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		t.Fatalf("start %s: %v", binary, err)
	}
	srv := &round2Server{
		dir:     dir,
		baseURL: fmt.Sprintf("http://127.0.0.1:%d", port),
		logPath: logPath,
		cmd:     cmd,
		done:    make(chan error, 1),
		logFile: logFile,
	}
	go func() { srv.done <- cmd.Wait() }()
	t.Cleanup(srv.stop)

	healthURL := srv.baseURL + "/api/health"
	deadline := time.Now().Add(20 * time.Second)
	for {
		resp, err := round2HTTP.Get(healthURL)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return srv
			}
		}
		if time.Now().After(deadline) {
			srv.stop()
			t.Fatalf("server at %s did not become healthy (%s)\nlogs:\n%s", srv.baseURL, healthURL, srv.logs())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

type round2Response struct {
	status int
	header http.Header
	body   []byte
}

func round2Request(t *testing.T, method, url string, headers map[string]string, body string) round2Response {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, url, err)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := round2HTTP.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s %s body: %v", method, url, err)
	}
	return round2Response{status: resp.StatusCode, header: resp.Header.Clone(), body: data}
}

// round2Login sends a failed login for the synthetic nonexistent account with
// the caller-selected X-Forwarded-For value. Login returns 401 for a missing
// user without any real credential or database seed, and the request is
// counted against the /api/auth/ "critical" bucket before the handler runs.
func round2Login(t *testing.T, srv *round2Server, forwardedFor string) round2Response {
	t.Helper()
	headers := map[string]string{"Content-Type": "application/json"}
	if forwardedFor != "" {
		headers["X-Forwarded-For"] = forwardedFor
	}
	return round2Request(t, http.MethodPost, srv.baseURL+"/api/auth/login", headers,
		`{"username":"qa-nobody","password":"wrong-password"}`)
}

func round2RequireStatus(t *testing.T, label string, got round2Response, want int) {
	t.Helper()
	if got.status != want {
		t.Fatalf("%s: status = %d, want %d; body=%s", label, got.status, want, got.body)
	}
}

func round2RequireRateLimited(t *testing.T, label string, got round2Response, windowSeconds int) {
	t.Helper()
	if got.status != http.StatusTooManyRequests {
		t.Fatalf("%s: status = %d, want 429; body=%s", label, got.status, got.body)
	}
	retryAfter := strings.TrimSpace(got.header.Get("Retry-After"))
	if retryAfter == "" {
		t.Fatalf("%s: missing Retry-After header; headers=%v", label, got.header)
	}
	seconds, err := strconv.Atoi(retryAfter)
	if err != nil || seconds < 1 || seconds > windowSeconds {
		t.Fatalf("%s: Retry-After = %q, want integer in [1,%d]", label, retryAfter, windowSeconds)
	}
	var body struct {
		Success bool   `json:"success"`
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(got.body, &body); err != nil {
		t.Fatalf("%s: decode 429 body %q: %v", label, got.body, err)
	}
	if body.Success || body.Code != "RATE_LIMITED" {
		t.Fatalf("%s: body = %+v, want success=false code=RATE_LIMITED", label, body)
	}
}

func round2RequireNotRateLimited(t *testing.T, label string, got round2Response) {
	t.Helper()
	if got.status == http.StatusTooManyRequests {
		t.Fatalf("%s: unexpectedly limited (429): body=%s", label, got.body)
	}
	if strings.Contains(string(got.body), "RATE_LIMITED") {
		t.Fatalf("%s: unexpectedly returned RATE_LIMITED: body=%s", label, got.body)
	}
}

// TestRound2RateLimitRealProcessTrustProxyUnsetSharesBucket mirrors the first
// baseline Node case: TRUST_PROXY unset, 20 failed logins with different
// X-Forwarded-For values are all 401 and share the loopback bucket; the 21st
// is 429 with Retry-After and RATE_LIMITED.
func TestRound2RateLimitRealProcessTrustProxyUnsetSharesBucket(t *testing.T) {
	srv := round2StartServer(t, nil) // TRUST_PROXY is absent from the child env
	for i := 1; i <= 20; i++ {
		label := fmt.Sprintf("unset TRUST_PROXY failed login #%d (XFF 203.0.113.%d)", i, i)
		res := round2Login(t, srv, fmt.Sprintf("203.0.113.%d", i))
		round2RequireNotRateLimited(t, label, res)
		round2RequireStatus(t, label, res, http.StatusUnauthorized)
	}
	limited := round2Login(t, srv, "203.0.113.21")
	round2RequireRateLimited(t, "unset TRUST_PROXY 21st failed login", limited, 20*60)
}

// TestRound2RateLimitRealProcessTrustProxyTrueBucketsByForwardedIP mirrors the
// second baseline Node case: explicit TRUST_PROXY=true keys buckets by the
// forwarded client IP. Two clients each get 20 failed logins without
// interfering; each one's 21st attempt is 429; a third fresh client IP is
// still 401, proving buckets are per forwarded IP rather than global.
func TestRound2RateLimitRealProcessTrustProxyTrueBucketsByForwardedIP(t *testing.T) {
	srv := round2StartServer(t, map[string]string{"TRUST_PROXY": "true"})
	const clientA = "203.0.113.10"
	const clientB = "203.0.113.11"
	const clientC = "203.0.113.12"

	for i := 1; i <= 20; i++ {
		labelA := fmt.Sprintf("TRUST_PROXY=true client A failed login #%d", i)
		resA := round2Login(t, srv, clientA)
		round2RequireNotRateLimited(t, labelA, resA)
		round2RequireStatus(t, labelA, resA, http.StatusUnauthorized)

		labelB := fmt.Sprintf("TRUST_PROXY=true client B failed login #%d", i)
		resB := round2Login(t, srv, clientB)
		round2RequireNotRateLimited(t, labelB, resB)
		round2RequireStatus(t, labelB, resB, http.StatusUnauthorized)
	}

	round2RequireRateLimited(t, "TRUST_PROXY=true client A 21st failed login", round2Login(t, srv, clientA), 20*60)
	round2RequireRateLimited(t, "TRUST_PROXY=true client B 21st failed login", round2Login(t, srv, clientB), 20*60)

	fresh := round2Login(t, srv, clientC)
	round2RequireNotRateLimited(t, "TRUST_PROXY=true fresh client C failed login", fresh)
	round2RequireStatus(t, "TRUST_PROXY=true fresh client C failed login", fresh, http.StatusUnauthorized)
}

// TestRound2RateLimitRealProcessNonTrueTrustProxyValuesShareBucket verifies
// the exact parsing rule (`TRUST_PROXY == "true"` only). Values such as "1",
// "TRUE", "True", "false", empty, " true", and "yes" must all behave like
// false: varying X-Forwarded-For still shares the loopback bucket and the 21st
// failed login is limited. The unset case is covered separately above.
func TestRound2RateLimitRealProcessNonTrueTrustProxyValuesShareBucket(t *testing.T) {
	values := []struct {
		name  string
		value string
	}{
		{"numeric-one", "1"},
		{"upper-TRUE", "TRUE"},
		{"title-True", "True"},
		{"lower-false", "false"},
		{"empty-string", ""},
		{"leading-space-true", " true"},
		{"yes", "yes"},
	}
	for _, tc := range values {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			srv := round2StartServer(t, map[string]string{"TRUST_PROXY": tc.value})
			for i := 1; i <= 20; i++ {
				label := fmt.Sprintf("TRUST_PROXY=%q failed login #%d (XFF 192.0.2.%d)", tc.value, i, i)
				res := round2Login(t, srv, fmt.Sprintf("192.0.2.%d", i))
				round2RequireNotRateLimited(t, label, res)
				round2RequireStatus(t, label, res, http.StatusUnauthorized)
			}
			limited := round2Login(t, srv, "192.0.2.21")
			round2RequireRateLimited(t, fmt.Sprintf("TRUST_PROXY=%q 21st failed login", tc.value), limited, 20*60)
		})
	}
}

// TestRound2RateLimitRealProcessStaticExcludedAndAPIDefaultLimit uses
// TRUST_PROXY=true so the synthetic client IP's default bucket is independent
// of the readiness probe on loopback. 305 static/SPA requests (including
// /apiary, which must not match /api) are not counted; then /api/health under
// the same forwarded IP succeeds exactly 300 times and is limited on request
// 301 with Retry-After <= 60 and RATE_LIMITED.
func TestRound2RateLimitRealProcessStaticExcludedAndAPIDefaultLimit(t *testing.T) {
	srv := round2StartServer(t, map[string]string{"TRUST_PROXY": "true"})
	const clientIP = "198.51.100.77"
	headers := map[string]string{"X-Forwarded-For": clientIP}
	staticPaths := []string{"/", "/messages", "/apiary", "/settings/other"}

	for i := 0; i < 305; i++ {
		path := staticPaths[i%len(staticPaths)]
		res := round2Request(t, http.MethodGet, srv.baseURL+path, headers, "")
		if res.status != http.StatusOK {
			t.Fatalf("static/SPA request #%d GET %s: status = %d, want 200; body=%s", i+1, path, res.status, res.body)
		}
	}

	for i := 1; i <= 300; i++ {
		res := round2Request(t, http.MethodGet, srv.baseURL+"/api/health", headers, "")
		if res.status != http.StatusOK {
			t.Fatalf("GET /api/health #%d after 305 static requests: status = %d, want 200; body=%s", i, res.status, res.body)
		}
	}
	limited := round2Request(t, http.MethodGet, srv.baseURL+"/api/health", headers, "")
	round2RequireRateLimited(t, "GET /api/health #301 for same forwarded IP", limited, 60)
}

// TestRound2RateLimitRealProcessPushAndWebhookBuckets verifies the remaining
// scoped routes: /push/{username} and /webhook/{name} each allow 60 requests
// per client bucket and return 429 with Retry-After and RATE_LIMITED on the
// 61st. Each subtest uses its own server process so the shared "push" class
// does not leak between routes. Requests are synthetic and target
// nonexistent names; handler responses are not asserted beyond "not 429".
func TestRound2RateLimitRealProcessPushAndWebhookBuckets(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
	}{
		{name: "push", path: "/push/qa-round2-nonexistent"},
		{name: "webhook", path: "/webhook/qa-round2-nonexistent"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			srv := round2StartServer(t, nil)
			headers := map[string]string{"Content-Type": "application/json"}
			for i := 1; i <= 60; i++ {
				res := round2Request(t, http.MethodPost, srv.baseURL+tc.path, headers, `{}`)
				round2RequireNotRateLimited(t, fmt.Sprintf("%s request #%d", tc.path, i), res)
			}
			limited := round2Request(t, http.MethodPost, srv.baseURL+tc.path, headers, `{}`)
			round2RequireRateLimited(t, tc.path+" request #61", limited, 3*60)
		})
	}
}
