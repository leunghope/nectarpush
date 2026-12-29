package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// TurnstileVerifier checks a Cloudflare Turnstile token. The service only calls
// it when the TurnstileCheckEnabled option is true, and only after the caller
// supplied a non-empty token — exactly the checkTurnstile order in
// auth.service.ts.
type TurnstileVerifier interface {
	// Verify reports whether token is a valid response for secret.
	Verify(ctx context.Context, secret, token string) (bool, error)
}

// turnstileEndpoint is the siteverify URL from the Node source.
const turnstileEndpoint = "https://challenges.cloudflare.com/turnstile/v0/siteverify"

// turnstileTimeout mirrors AbortSignal.timeout(10000).
const turnstileTimeout = 10 * time.Second

// HTTPTurnstile is the production TurnstileVerifier.
type HTTPTurnstile struct {
	// Endpoint overrides the siteverify URL; empty means turnstileEndpoint.
	// Tests point it at an httptest server.
	Endpoint string
	// Client overrides the HTTP client; nil means turnstileTimeout per call.
	Client *http.Client
}

// turnstileResponse is the subset of the siteverify reply Node reads.
type turnstileResponse struct {
	Success bool `json:"success"`
}

// Verify implements TurnstileVerifier by POSTing a form-encoded
// {secret, response} pair, as the Node source does.
func (v HTTPTurnstile) Verify(ctx context.Context, secret, token string) (bool, error) {
	endpoint := v.Endpoint
	if endpoint == "" {
		endpoint = turnstileEndpoint
	}
	form := url.Values{}
	form.Set("secret", secret)
	form.Set("response", token)

	requestCtx, cancel := context.WithTimeout(ctx, turnstileTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return false, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	client := v.Client
	if client == nil {
		client = &http.Client{}
	}
	response, err := client.Do(request)
	if err != nil {
		return false, err
	}
	defer func() { _ = response.Body.Close() }()

	var decoded turnstileResponse
	if err := json.NewDecoder(response.Body).Decode(&decoded); err != nil {
		return false, err
	}
	return decoded.Success, nil
}

// checkTurnstile is auth.service.ts checkTurnstile:
//
//	if (!getBool('TurnstileCheckEnabled')) return;
//	if (!token) throw new ApiError('VALIDATION_FAILED', '请完成人机验证');
//	... POST siteverify ...
//	if (!json.success) throw new ApiError('VALIDATION_FAILED', '人机验证失败，请重试');
//	catch -> ApiError('VALIDATION_FAILED', '人机验证失败，请重试')
//
// An empty token and a rejected token carry different messages but the same code
// and status.
func (s *Service) checkTurnstile(ctx context.Context, settings Settings, token *string) error {
	if !settings.Bool("TurnstileCheckEnabled") {
		return nil
	}
	if token == nil || *token == "" {
		return newError(CodeValidationFailed, msgTurnstileRequired)
	}
	ok, err := s.cfg.Turnstile.Verify(ctx, settings.Get("TurnstileSecretKey"), *token)
	if err != nil || !ok {
		return newError(CodeValidationFailed, msgTurnstileFailed)
	}
	return nil
}
