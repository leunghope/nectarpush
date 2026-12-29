// Handlers for the auth module: POST /api/auth/{register,login,logout,
// verification,reset-request,reset-confirm}.
//
// This file is the HTTP translation only. Every rule — the option flags, the
// order of the checks, the Chinese messages, the status codes — lives in
// internal/modules/auth, which is a line-by-line port of auth.controller.ts and
// auth.service.ts. Wiring follows handlers_push.go:
//
//   - the scrypt helpers are injected from this package (T2.3 owns them; the
//     module cannot import internal/http back without an import cycle)
//   - the session cookie is written by SetSessionCookie / ClearSessionCookie
//     from session.go, so the attributes stay defined in exactly one place
//   - responses are rendered through writeEnvelopeJSON, never through the
//     generated *200JSONResponse types: those set "application/json" without
//     the charset Node sends, and Login200JSONResponse's header map cannot
//     express the cookie's attributes
//   - error rendering cannot return an error either: the strict server's
//     responseError turns any returned error into 500 INTERNAL_ERROR
//     (router.go), so business failures are written directly here
//
// Ratelimiting (/api/auth/* is the 20-per-20-minute bucket) and the
// mustChangePassword gate are middleware concerns (T2.2/T2.4); nothing in this
// file repeats them.
//
// Do not edit api/openapi.gen.go by hand.
package http

import (
	"context"
	"log/slog"
	"time"

	stdhttp "net/http"

	"github.com/leunghope/nectarpush/apps/api-go/api"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/auth"
)

// authLogger receives sanitized warnings without upstream response text.
type authLogger struct{}

// Warn implements auth.Logger.
func (authLogger) Warn(msg string) {
	slog.Warn(msg, "module", "auth")
}

// authService builds the module service for one request. Like pushService it is
// cheap and keeps the handler stateless.
func (s *Server) authService() *auth.Service {
	return auth.New(s.deps.DB, auth.Config{
		HashPassword:   HashPassword,
		VerifyPassword: VerifyPassword,
		Logger:         authLogger{},
	})
}

// authFailureResponse renders a business failure as
// {success:false,message,code[,details]} with Node's status. One type serves all
// six endpoints because the failure shape does not depend on the operation.
type authFailureResponse struct {
	err error
}

// writeAuthFailure is the shared failure renderer.
//
// auth.Error carries the code/status/message the module derived; the *APIError
// is rebuilt here so the envelope (and the default-message fallback) come from
// errors.go. Anything that is not a business error is handed to WriteError as
// well, which logs it and answers 500 INTERNAL_ERROR "服务器内部错误" — the same
// net the Nest exception filter casts.
func writeAuthFailure(w stdhttp.ResponseWriter, err error) error {
	business, ok := auth.AsError(err)
	if !ok {
		WriteError(w, nil, err)
		return nil
	}
	apiErr := &APIError{
		Code:    ErrorCode(business.Code),
		Message: business.Message,
		Status:  business.Status,
	}
	if len(business.Details) > 0 {
		apiErr.Details = business.Details
	}
	WriteError(w, nil, apiErr)
	return nil
}

// VisitLoginResponse renders POST /api/auth/login failures.
func (r authFailureResponse) VisitLoginResponse(w stdhttp.ResponseWriter) error {
	return writeAuthFailure(w, r.err)
}

// VisitLogoutResponse renders POST /api/auth/logout failures.
func (r authFailureResponse) VisitLogoutResponse(w stdhttp.ResponseWriter) error {
	return writeAuthFailure(w, r.err)
}

// VisitRegisterResponse renders POST /api/auth/register failures.
func (r authFailureResponse) VisitRegisterResponse(w stdhttp.ResponseWriter) error {
	return writeAuthFailure(w, r.err)
}

// VisitSendVerificationCodeResponse renders POST /api/auth/verification failures.
func (r authFailureResponse) VisitSendVerificationCodeResponse(w stdhttp.ResponseWriter) error {
	return writeAuthFailure(w, r.err)
}

// VisitRequestPasswordResetResponse renders POST /api/auth/reset-request failures.
func (r authFailureResponse) VisitRequestPasswordResetResponse(w stdhttp.ResponseWriter) error {
	return writeAuthFailure(w, r.err)
}

// VisitConfirmPasswordResetResponse renders POST /api/auth/reset-confirm failures.
func (r authFailureResponse) VisitConfirmPasswordResetResponse(w stdhttp.ResponseWriter) error {
	return writeAuthFailure(w, r.err)
}

// authMessageResponse renders the message-only envelope
// {success:true,message} — no `data` key.
//
// EnvelopeInterceptor wraps a handler result whose sole own key is a string
// message exactly that way, which is what register/logout/verification/
// reset-request/reset-confirm all return. It cannot be expressed with
// successEnvelope (Data always marshals, even as null) and the generated
// SuccessEnvelope type carries no message field at all.
type authMessageResponse struct {
	message string
}

// authMessageBody is the wire shape of {success:true,message}.
type authMessageBody struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// VisitRegisterResponse renders POST /api/auth/register (`注册成功`).
func (r authMessageResponse) VisitRegisterResponse(w stdhttp.ResponseWriter) error {
	return writeEnvelopeJSON(w, stdhttp.StatusOK, authMessageBody{Success: true, Message: r.message})
}

// VisitSendVerificationCodeResponse renders POST /api/auth/verification
// (`验证码已发送`).
func (r authMessageResponse) VisitSendVerificationCodeResponse(w stdhttp.ResponseWriter) error {
	return writeEnvelopeJSON(w, stdhttp.StatusOK, authMessageBody{Success: true, Message: r.message})
}

// VisitRequestPasswordResetResponse renders POST /api/auth/reset-request
// (`若邮箱已注册，重置邮件已发送`).
func (r authMessageResponse) VisitRequestPasswordResetResponse(w stdhttp.ResponseWriter) error {
	return writeEnvelopeJSON(w, stdhttp.StatusOK, authMessageBody{Success: true, Message: r.message})
}

// VisitConfirmPasswordResetResponse renders POST /api/auth/reset-confirm
// (`密码已重置`).
func (r authMessageResponse) VisitConfirmPasswordResetResponse(w stdhttp.ResponseWriter) error {
	return writeEnvelopeJSON(w, stdhttp.StatusOK, authMessageBody{Success: true, Message: r.message})
}

// authLogoutResponse clears the session cookie and answers {message:'已登出'}.
// The clearer has to run before the body is written (headers first).
type authLogoutResponse struct {
	message string
}

// VisitLogoutResponse renders POST /api/auth/logout.
func (r authLogoutResponse) VisitLogoutResponse(w stdhttp.ResponseWriter) error {
	ClearSessionCookie(w)
	return writeEnvelopeJSON(w, stdhttp.StatusOK, authMessageBody{Success: true, Message: r.message})
}

// authLoginResponse renders POST /api/auth/login: the Set-Cookie header plus
// {success:true,message:"",data:{user,must_change_password}}.
type authLoginResponse struct {
	result auth.LoginResult
	// userID is the id the session is signed for. Node signs
	// `user.id` from a second lookup after the service call; the module returns
	// the row it authenticated, which is the same id for a single request.
	userID int64
}

// VisitLoginResponse renders the success case.
func (r authLoginResponse) VisitLoginResponse(w stdhttp.ResponseWriter) error {
	SetSessionCookie(w, Actor{ID: r.userID}, time.Now())
	return writeEnvelopeJSON(w, stdhttp.StatusOK, successEnvelope{
		Success: true,
		Message: "",
		Data:    r.result,
	})
}

// Login is POST /api/auth/login.
func (s *Server) Login(ctx context.Context, request api.LoginRequestObject) (api.LoginResponseObject, error) {
	if request.Body == nil {
		return authFailureResponse{err: requiredBodyError()}, nil
	}
	result, user, err := s.authService().Login(ctx, auth.LoginInput{
		Username: request.Body.Username,
		Password: request.Body.Password,
	})
	if err != nil {
		return authFailureResponse{err: err}, nil
	}
	return authLoginResponse{result: result, userID: user.ID}, nil
}

// Logout is POST /api/auth/logout.
//
// The route needs no session: Node's handler never reads the request, it only
// clears the cookie and replies. That is also why an anonymous logout is a 200
// rather than a 401.
func (s *Server) Logout(_ context.Context, _ api.LogoutRequestObject) (api.LogoutResponseObject, error) {
	return authLogoutResponse{message: s.authService().Logout()}, nil
}

// Register is POST /api/auth/register.
func (s *Server) Register(ctx context.Context, request api.RegisterRequestObject) (api.RegisterResponseObject, error) {
	if request.Body == nil {
		return authFailureResponse{err: requiredBodyError()}, nil
	}
	_, err := s.authService().Register(ctx, auth.RegisterInput{
		Username:         request.Body.Username,
		Password:         request.Body.Password,
		DisplayName:      request.Body.DisplayName,
		Email:            request.Body.Email,
		VerificationCode: request.Body.VerificationCode,
		TurnstileToken:   request.Body.TurnstileToken,
	})
	if err != nil {
		return authFailureResponse{err: err}, nil
	}
	return authMessageResponse{message: auth.MessageRegistered}, nil
}

// SendVerificationCode is POST /api/auth/verification.
func (s *Server) SendVerificationCode(ctx context.Context, request api.SendVerificationCodeRequestObject) (api.SendVerificationCodeResponseObject, error) {
	if request.Body == nil {
		return authFailureResponse{err: requiredBodyError()}, nil
	}
	if err := s.authService().SendVerificationCode(ctx, request.Body.Email, request.Body.TurnstileToken); err != nil {
		return authFailureResponse{err: err}, nil
	}
	return authMessageResponse{message: auth.MessageVerificationSent}, nil
}

// RequestPasswordReset is POST /api/auth/reset-request.
func (s *Server) RequestPasswordReset(ctx context.Context, request api.RequestPasswordResetRequestObject) (api.RequestPasswordResetResponseObject, error) {
	if request.Body == nil {
		return authFailureResponse{err: requiredBodyError()}, nil
	}
	if err := s.authService().RequestPasswordReset(ctx, request.Body.Email, request.Body.TurnstileToken); err != nil {
		return authFailureResponse{err: err}, nil
	}
	return authMessageResponse{message: auth.MessageResetRequested}, nil
}

// ConfirmPasswordReset is POST /api/auth/reset-confirm.
func (s *Server) ConfirmPasswordReset(ctx context.Context, request api.ConfirmPasswordResetRequestObject) (api.ConfirmPasswordResetResponseObject, error) {
	if request.Body == nil {
		return authFailureResponse{err: requiredBodyError()}, nil
	}
	err := s.authService().ConfirmPasswordReset(ctx, auth.ConfirmResetInput{
		Email:              request.Body.Email,
		Token:              request.Body.Token,
		NewPassword:        request.Body.NewPassword,
		NewPasswordConfirm: request.Body.NewPasswordConfirm,
	})
	if err != nil {
		return authFailureResponse{err: err}, nil
	}
	return authMessageResponse{message: auth.MessagePasswordReset}, nil
}
