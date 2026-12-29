// Handlers for the messages module.
//
// Covers /api/messages/** incl. {id}, {uuid}, resend, retry.
//
// Split out of the former stub file by T2.10 so stage-3 module agents edit
// one file each; bodies and comments are unchanged. T3.3 replaced the ten
// 501 stubs with the real implementations; every response is written through
// the envelope writers at the bottom of this file because the generated typed
// responses omit the `message` key Node always emits.
// Do not edit api/openapi.gen.go by hand.
package http

import (
	"context"
	stdhttp "net/http"

	"github.com/leunghope/nectarpush/apps/api-go/api"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/messages"
)

// ClearAllMessages is DELETE /api/messages (scope=own|all).
func (s *Server) ClearAllMessages(ctx context.Context, request api.ClearAllMessagesRequestObject) (api.ClearAllMessagesResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return messagesUnauthorized(), nil
	}
	var scope *string
	if request.Params.Scope != nil {
		value := string(*request.Params.Scope)
		scope = &value
	}
	message, err := s.messagesService().RemoveAll(ctx, messagesActor(actor), scope)
	if err != nil {
		return messagesFailureOrError[messagesResponse](err)
	}
	return messagesOKMessage(message), nil
}

// ListMessages is GET /api/messages.
func (s *Server) ListMessages(ctx context.Context, request api.ListMessagesRequestObject) (api.ListMessagesResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return messagesUnauthorized(), nil
	}
	query := messages.ListQuery{
		Keyword: request.Params.Keyword,
		Channel: request.Params.Channel,
		Since:   request.Params.Since,
		Until:   request.Params.Until,
	}
	if request.Params.Status != nil {
		status := string(*request.Params.Status)
		query.Status = &status
	}
	if request.Params.Page != nil {
		page := int(*request.Params.Page)
		query.Page = &page
	}
	if request.Params.PageSize != nil {
		pageSize := int(*request.Params.PageSize)
		query.PageSize = &pageSize
	}
	result, err := s.messagesService().List(ctx, actor.ID, query)
	if err != nil {
		return messagesFailureOrError[messagesResponse](err)
	}
	return messagesOK(result), nil
}

// SendMessage is POST /api/messages: 200 even when the delivery failed, with
// success:false and the adapter's error text.
func (s *Server) SendMessage(ctx context.Context, request api.SendMessageRequestObject) (api.SendMessageResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return messagesUnauthorized(), nil
	}
	if request.Body == nil {
		return messagesBadRequest(msgEmptyJSONBody), nil
	}
	outcome, err := s.messagesService().Send(ctx, messagesActor(actor), messages.SendInput{
		Channel:     request.Body.Channel,
		Title:       request.Body.Title,
		Description: request.Body.Description,
		Content:     request.Body.Content,
		URL:         request.Body.Url,
		To:          request.Body.To,
		RenderMode:  renderModeOf(request.Body.RenderMode),
		Async:       request.Body.Async,
	})
	if err != nil {
		return messagesFailureOrError[messagesResponse](err)
	}
	return messagesSendResult(outcome), nil
}

// DeleteMessage is DELETE /api/messages/{id}.
func (s *Server) DeleteMessage(ctx context.Context, request api.DeleteMessageRequestObject) (api.DeleteMessageResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return messagesUnauthorized(), nil
	}
	id, ok := messages.SafeIDFromInt(request.Id)
	if !ok {
		return messagesFailure(messages.NotFound()), nil
	}
	if err := s.messagesService().Remove(ctx, actor.ID, id); err != nil {
		return messagesFailureOrError[messagesResponse](err)
	}
	return messagesOKMessage("消息已删除"), nil
}

// GetMessage is GET /api/messages/{id} for a numeric id.
func (s *Server) GetMessage(ctx context.Context, request api.GetMessageRequestObject) (api.GetMessageResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return messagesUnauthorized(), nil
	}
	id, ok := messages.SafeIDFromInt(request.Id)
	if !ok {
		return messagesFailure(messages.NotFound()), nil
	}
	detail, err := s.messagesService().Detail(ctx, actor.ID, id)
	if err != nil {
		return messagesFailureOrError[messagesResponse](err)
	}
	return messagesOK(detail), nil
}

// UpdateMessage is PATCH /api/messages/{id}.
func (s *Server) UpdateMessage(ctx context.Context, request api.UpdateMessageRequestObject) (api.UpdateMessageResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return messagesUnauthorized(), nil
	}
	// The route param is parsed before the body pipe in Nest, so a malformed id
	// answers 404 even when the body is invalid too.
	id, ok := messages.SafeIDFromInt(request.Id)
	if !ok {
		return messagesFailure(messages.NotFound()), nil
	}
	if request.Body == nil {
		return messagesBadRequest(msgEmptyJSONBody), nil
	}
	detail, err := s.messagesService().Update(ctx, actor.ID, id, messages.UpdateInput{
		Title:       request.Body.Title,
		Description: request.Body.Description,
		Content:     request.Body.Content,
		URL:         request.Body.Url,
		RenderMode:  renderModeOf(request.Body.RenderMode),
	})
	if err != nil {
		return messagesFailureOrError[messagesResponse](err)
	}
	return messagesOK(detail), nil
}

// ResendMessage is POST /api/messages/{id}/resend: a NEW message row.
func (s *Server) ResendMessage(ctx context.Context, request api.ResendMessageRequestObject) (api.ResendMessageResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return messagesUnauthorized(), nil
	}
	id, ok := messages.SafeIDFromInt(request.Id)
	if !ok {
		return messagesFailure(messages.NotFound()), nil
	}
	outcome, err := s.messagesService().Resend(ctx, actor.ID, id)
	if err != nil {
		return messagesFailureOrError[messagesResponse](err)
	}
	return messagesSendResult(outcome), nil
}

// RetryMessageDeliveries is POST /api/messages/{id}/retry: failed delivery rows
// re-run in place, returning the full message detail.
func (s *Server) RetryMessageDeliveries(ctx context.Context, request api.RetryMessageDeliveriesRequestObject) (api.RetryMessageDeliveriesResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return messagesUnauthorized(), nil
	}
	id, ok := messages.SafeIDFromInt(request.Id)
	if !ok {
		return messagesFailure(messages.NotFound()), nil
	}
	detail, err := s.messagesService().Retry(ctx, actor.ID, id)
	if err != nil {
		return messagesFailureOrError[messagesResponse](err)
	}
	return messagesOK(detail), nil
}

// GetPublicMessage is GET /api/messages/{uuid}: no session required and the
// body is the trimmed public view.
func (s *Server) GetPublicMessage(ctx context.Context, request api.GetPublicMessageRequestObject) (api.GetPublicMessageResponseObject, error) {
	public, err := s.messagesService().PublicByUUID(ctx, string(request.Uuid))
	if err != nil {
		return messagesFailureOrError[messagesResponse](err)
	}
	return messagesOK(public), nil
}

// GetMessageStatus is GET /api/messages/{uuid}/status: no session required.
func (s *Server) GetMessageStatus(ctx context.Context, request api.GetMessageStatusRequestObject) (api.GetMessageStatusResponseObject, error) {
	status, err := s.messagesService().StatusByUUID(ctx, string(request.Uuid))
	if err != nil {
		return messagesFailureOrError[messagesResponse](err)
	}
	return messagesOK(status), nil
}

// messagesService builds the module service. It shares Decrypt with the push
// module so a channel config encrypted by Node decrypts the same way.
func (s *Server) messagesService() *messages.Service {
	return messages.New(s.deps.DB, messages.Config{Async: s.deps.Async, Decrypt: Decrypt, ConsumeEmailOthers: consumeEmailOthers})
}

// messagesActor narrows the session Actor to the module's input shape.
func messagesActor(actor Actor) messages.Actor {
	return messages.Actor{
		ID:                     actor.ID,
		Username:               actor.Username,
		Role:                   actor.Role,
		AllowSendEmailToOthers: actor.AllowSendEmailToOthers,
		AllowSaveMessage:       actor.AllowSaveMessage,
	}
}

// renderModeOf converts the generated enum pointer to the module's *string.
func renderModeOf(value *api.RenderMode) *string {
	if value == nil {
		return nil
	}
	text := string(*value)
	return &text
}

// messagesResponse renders one messages-module answer. A single type implements
// all ten Visit methods so every handler can share the same envelope writers;
// the generated typed responses are not used because they drop the `message`
// key Node's EnvelopeInterceptor always emits.
type messagesResponse struct {
	status int
	body   any
}

// VisitClearAllMessagesResponse implements api.ClearAllMessagesResponseObject.
func (r messagesResponse) VisitClearAllMessagesResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// VisitListMessagesResponse implements api.ListMessagesResponseObject.
func (r messagesResponse) VisitListMessagesResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// VisitSendMessageResponse implements api.SendMessageResponseObject.
func (r messagesResponse) VisitSendMessageResponse(w stdhttp.ResponseWriter) error { return r.write(w) }

// VisitDeleteMessageResponse implements api.DeleteMessageResponseObject.
func (r messagesResponse) VisitDeleteMessageResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// VisitGetMessageResponse implements api.GetMessageResponseObject.
func (r messagesResponse) VisitGetMessageResponse(w stdhttp.ResponseWriter) error { return r.write(w) }

// VisitUpdateMessageResponse implements api.UpdateMessageResponseObject.
func (r messagesResponse) VisitUpdateMessageResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// VisitResendMessageResponse implements api.ResendMessageResponseObject.
func (r messagesResponse) VisitResendMessageResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// VisitRetryMessageDeliveriesResponse implements api.RetryMessageDeliveriesResponseObject.
func (r messagesResponse) VisitRetryMessageDeliveriesResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// VisitGetPublicMessageResponse implements api.GetPublicMessageResponseObject.
func (r messagesResponse) VisitGetPublicMessageResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// VisitGetMessageStatusResponse implements api.GetMessageStatusResponseObject.
func (r messagesResponse) VisitGetMessageStatusResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// write emits status + body with the shared envelope writer (charset-bearing
// Content-Type, no trailing newline, HTML characters unescaped).
func (r messagesResponse) write(w stdhttp.ResponseWriter) error {
	return writeEnvelopeJSON(w, r.status, r.body)
}

// messagesOK renders a 200 success envelope carrying a data block.
func messagesOK(data any) messagesResponse {
	return messagesResponse{status: stdhttp.StatusOK, body: successEnvelope{Success: true, Message: "", Data: data}}
}

// messagesMessageBody is the message-only success envelope. Node's
// EnvelopeInterceptor (apps/api/src/common/envelope.interceptor.ts:24-29)
// answers a `{message}` handler result with `{success,message}` and NO data key
// at all, so the shared successEnvelope (whose Data has no omitempty) cannot be
// used here: it would render `"data":null`.
type messagesMessageBody struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// messagesOKMessage renders a 200 success envelope that only carries a message
// (Node's EnvelopeInterceptor drops the data block for `{message}` results).
func messagesOKMessage(message string) messagesResponse {
	return messagesResponse{status: stdhttp.StatusOK, body: messagesMessageBody{Success: true, Message: message}}
}

// messagesSendResult renders the send/resend envelope: success mirrors the
// aggregate delivery status, so a failed delivery is still HTTP 200.
func messagesSendResult(outcome messages.SendOutcome) messagesResponse {
	return messagesResponse{status: stdhttp.StatusOK, body: successEnvelope{
		Success: outcome.Status != "failed",
		Message: outcome.Message,
		Data:    messages.SendResult{UUID: outcome.UUID, Status: outcome.Status},
	}}
}

// messagesErrorBody is the failure envelope. It mirrors errorEnvelope plus the
// optional details array that Node's ZodValidationPipe attaches to schema
// failures (`{field,message}` per issue); details is omitted when empty, so the
// non-schema errors render exactly like the shared errorEnvelope.
type messagesErrorBody struct {
	Success bool                  `json:"success"`
	Message string                `json:"message"`
	Code    string                `json:"code"`
	Details []messages.FieldIssue `json:"details,omitempty"`
}

// messagesFailure renders a business error with its code-derived status.
func messagesFailure(err *messages.Error) messagesResponse {
	return messagesResponse{status: err.Status, body: messagesErrorBody{
		Success: false,
		Message: err.Message,
		Code:    err.Code,
		Details: err.Details,
	}}
}

// messagesUnauthorized renders the 401 session guard answer. The middleware
// normally emits it before the handler; this keeps the guard explicit.
func messagesUnauthorized() messagesResponse {
	return messagesResponse{status: stdhttp.StatusUnauthorized, body: errorEnvelope{
		Success: false,
		Message: DefaultMessage(CodeUnauthorized),
		Code:    string(CodeUnauthorized),
	}}
}

// messagesBadRequest renders a 400 body-binding failure (empty JSON body).
func messagesBadRequest(message string) messagesResponse {
	return messagesResponse{status: stdhttp.StatusBadRequest, body: errorEnvelope{
		Success: false,
		Message: message,
		Code:    string(CodeValidationFailed),
	}}
}

// messagesFailureOrError maps a module error to its envelope. A non-business
// error is returned unchanged so the router turns it into the standard
// 500 INTERNAL_ERROR, exactly like Node's catch-all filter.
func messagesFailureOrError[T any](err error) (T, error) {
	var zero T
	if business, ok := messages.AsError(err); ok {
		response := messagesFailure(business)
		if typed, ok := any(response).(T); ok {
			return typed, nil
		}
		return zero, err
	}
	return zero, err
}
