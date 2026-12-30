// Handlers for the webhooks module: /api/webhooks/** and /webhook/{name}.
//
// Split out of the former stub file by T2.10 so stage-3 module agents edit one file
// each. T3.8 replaced the six 501 stubs with the real module wiring and left the
// method signatures untouched.
//
// Do not edit api/openapi.gen.go by hand.
package http

import (
	"context"
	stdhttp "net/http"
	"os"

	"github.com/leunghope/nectarpush/apps/api-go/api"
	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/push"
	webhookmod "github.com/leunghope/nectarpush/apps/api-go/internal/modules/webhooks"
)

// ListWebhooks is GET /api/webhooks: the session user's webhooks, optionally
// filtered by a name substring. The list is never paginated (page_size mirrors
// items.length).
func (s *Server) ListWebhooks(ctx context.Context, request api.ListWebhooksRequestObject) (api.ListWebhooksResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return webhooksUnauthorized(), nil
	}
	keyword := ""
	if request.Params.Keyword != nil {
		keyword = *request.Params.Keyword
	}
	data, err := s.webhooksService().List(ctx, actor.ID, keyword)
	if err != nil {
		return webhooksFailureOrError(err)
	}
	return webhooksOK(data), nil
}

// CreateWebhook is POST /api/webhooks (200, not 201): validates the Zod-shaped
// body, asserts the target channel, rejects duplicate names, then creates the
// row with a freshly generated link.
func (s *Server) CreateWebhook(ctx context.Context, request api.CreateWebhookRequestObject) (api.CreateWebhookResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return webhooksUnauthorized(), nil
	}
	if request.Body == nil {
		return webhooksFailure(webhookmod.ZodBodyRequired()), nil
	}
	body := *request.Body
	extractRule := extractRuleInput(body.ExtractRule)
	if issues := webhookmod.ValidateUpsert(webhookmod.UpsertBody{
		Name:          body.Name,
		TargetChannel: body.TargetChannel,
		ExtractRule:   extractRule,
	}); len(issues) > 0 {
		return webhooksFailure(webhookmod.ZodValidationError(issues)), nil
	}
	view, err := s.webhooksService().Create(ctx, actor.ID, webhookmod.CreateInput{
		Name:          body.Name,
		TargetChannel: body.TargetChannel,
		Enabled:       body.Enabled,
		ExtractRule:   extractRule,
		ConstructRule: constructRuleInput(body.ConstructRule),
	})
	if err != nil {
		return webhooksFailureOrError(err)
	}
	return webhooksOK(view), nil
}

// DeleteWebhook is DELETE /api/webhooks/{id}. Node's controller answers
// `{message:'Webhook 已删除'}`, which the envelope interceptor renders as
// {success,message} WITHOUT a data key — this handler keeps that shape.
func (s *Server) DeleteWebhook(ctx context.Context, request api.DeleteWebhookRequestObject) (api.DeleteWebhookResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return webhooksUnauthorized(), nil
	}
	id := webhookID(request.Id)
	if id == 0 {
		return webhooksFailure(webhookmod.WebhookNotFound()), nil
	}
	if err := s.webhooksService().Remove(ctx, actor.ID, id); err != nil {
		return webhooksFailureOrError(err)
	}
	return webhooksMessage("Webhook 已删除"), nil
}

// GetWebhook is GET /api/webhooks/{id}.
func (s *Server) GetWebhook(ctx context.Context, request api.GetWebhookRequestObject) (api.GetWebhookResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return webhooksUnauthorized(), nil
	}
	id := webhookID(request.Id)
	if id == 0 {
		return webhooksFailure(webhookmod.WebhookNotFound()), nil
	}
	view, err := s.webhooksService().Get(ctx, actor.ID, id)
	if err != nil {
		return webhooksFailureOrError(err)
	}
	return webhooksOK(view), nil
}

// UpdateWebhook is PATCH /api/webhooks/{id}: partial update. A truthy
// status_only narrows the write to the enabled flag, exactly like
// webhooks.service.update().
func (s *Server) UpdateWebhook(ctx context.Context, request api.UpdateWebhookRequestObject) (api.UpdateWebhookResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return webhooksUnauthorized(), nil
	}
	id := webhookID(request.Id)
	if id == 0 {
		return webhooksFailure(webhookmod.WebhookNotFound()), nil
	}
	if request.Body == nil {
		return webhooksFailure(webhookmod.ZodBodyRequired()), nil
	}
	body := *request.Body

	input := webhookmod.UpdateInput{
		StatusOnly:    body.StatusOnly != nil && *body.StatusOnly,
		Name:          body.Name,
		TargetChannel: body.TargetChannel,
		Enabled:       body.Enabled,
	}
	if body.ExtractRule != nil {
		rule := extractRuleInput(*body.ExtractRule)
		input.ExtractRule = &rule
	}
	if body.ConstructRule != nil {
		rule := constructRuleInput(*body.ConstructRule)
		input.ConstructRule = &rule
	}
	if issues := webhookmod.ValidateUpdate(webhookmod.UpdateBody{
		Name:          body.Name,
		TargetChannel: body.TargetChannel,
		ExtractRule:   input.ExtractRule,
	}); len(issues) > 0 {
		return webhooksFailure(webhookmod.ZodValidationError(issues)), nil
	}

	view, err := s.webhooksService().Update(ctx, actor.ID, id, input)
	if err != nil {
		return webhooksFailureOrError(err)
	}
	return webhooksOK(view), nil
}

// TriggerWebhook is POST /webhook/{name}: the public, session-less trigger.
// `name` is the 32 hex character link. The body is deliberately unvalidated (no
// Zod pipe in Node): any JSON value is accepted and only used as an extraction
// source, so a null or array body is not an error here.
func (s *Server) TriggerWebhook(ctx context.Context, request api.TriggerWebhookRequestObject) (api.TriggerWebhookResponseObject, error) {
	var payload any
	if request.Body != nil {
		payload = map[string]any(*request.Body)
	}
	result, err := s.webhooksService().Trigger(ctx, request.Name, payload)
	if err != nil {
		return webhooksFailureOrError(err)
	}
	// Node's trigger result already carries the {success,message,data} shape and
	// the envelope interceptor returns it unchanged (it has a `success` key), so
	// the envelope is the payload — it must not be wrapped a second time.
	return webhooksResponse{status: stdhttp.StatusOK, body: api.PushResultEnvelope{
		Success: result.Success,
		Message: result.Message,
		Data:    &api.PushResultData{Uuid: result.Data.UUID},
	}}, nil
}

// webhooksService builds the module service for one request. The delivery
// service is the push module's, so target resolution, message persistence, the
// per-channel delivery rows and the SSE broadcasts are shared rather than
// re-implemented; the registry is the same default map the push handlers use.
func (s *Server) webhooksService() *webhookmod.Service {
	return webhookmod.New(s.deps.DB, webhookmod.Config{
		Delivery:      push.NewDelivery(s.deps.DB, push.DefaultRegistry(db.ForDB(s.deps.DB)), Decrypt),
		PublicBaseURL: s.cfg.PublicBaseURL,
		Port:          os.Getenv("PORT"),
	})
}

// webhookID converts the generated id path (a plain int) to the module's
// positive int64. Node's safeId rejects anything below 1 or above
// Number.MAX_SAFE_INTEGER with the endpoint's not-found answer, which the
// handlers render before touching the service.
func webhookID(value api.IdPath) int64 {
	if value < 1 || int64(value) > maxSafeInteger {
		return 0
	}
	return int64(value)
}

// extractRuleInput narrows the generated extract_rule map to the module type.
// A nil map means the key was absent, which the Zod layer reports as Required.
func extractRuleInput(rule api.WebhookExtractRule) map[string]string {
	if rule == nil {
		return nil
	}
	return map[string]string(rule)
}

// constructRuleInput narrows the generated construct_rule object. The request
// type is a value struct, so an absent object and `{}` are indistinguishable;
// both are accepted (the web UI legitimately sends `{}` when every template
// field is blank).
func constructRuleInput(rule api.WebhookConstructRule) webhookmod.ConstructRule {
	return webhookmod.ConstructRule{
		Title:       rule.Title,
		Description: rule.Description,
		Content:     rule.Content,
		URL:         rule.Url,
	}
}

// webhooksResponse renders one webhooks-module answer. A single type implements
// all six Visit methods so every handler shares the envelope writers; the
// generated typed responses would drop the `message` key Node always emits.
type webhooksResponse struct {
	status int
	body   any
}

// VisitListWebhooksResponse implements api.ListWebhooksResponseObject.
func (r webhooksResponse) VisitListWebhooksResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// VisitCreateWebhookResponse implements api.CreateWebhookResponseObject.
func (r webhooksResponse) VisitCreateWebhookResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// VisitDeleteWebhookResponse implements api.DeleteWebhookResponseObject.
func (r webhooksResponse) VisitDeleteWebhookResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// VisitGetWebhookResponse implements api.GetWebhookResponseObject.
func (r webhooksResponse) VisitGetWebhookResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// VisitUpdateWebhookResponse implements api.UpdateWebhookResponseObject.
func (r webhooksResponse) VisitUpdateWebhookResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// VisitTriggerWebhookResponse implements api.TriggerWebhookResponseObject.
func (r webhooksResponse) VisitTriggerWebhookResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// write emits status + body through the shared envelope writer (charset-bearing
// Content-Type, no trailing newline, HTML characters unescaped).
func (r webhooksResponse) write(w stdhttp.ResponseWriter) error {
	return writeEnvelopeJSON(w, r.status, r.body)
}

// webhooksOK renders a 200 success envelope carrying a data block.
func webhooksOK(data any) webhooksResponse {
	return webhooksResponse{status: stdhttp.StatusOK, body: successEnvelope{Success: true, Message: "", Data: data}}
}

// webhooksMessageBody is the message-only success envelope: Node's
// EnvelopeInterceptor answers a `{message}` result with `{success,message}` and
// no data key at all.
type webhooksMessageBody struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// webhooksMessage renders a 200 success envelope that only carries a message.
func webhooksMessage(message string) webhooksResponse {
	return webhooksResponse{status: stdhttp.StatusOK, body: webhooksMessageBody{Success: true, Message: message}}
}

// webhooksErrorBody is the failure envelope with the optional details payload
// (Zod issues array). details is omitted when empty, so plain business errors
// render exactly like errorEnvelope.
type webhooksErrorBody struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Code    string `json:"code"`
	Details any    `json:"details,omitempty"`
}

// webhooksFailure renders a business error with its code-derived status.
func webhooksFailure(err *webhookmod.Error) webhooksResponse {
	status := StatusFor(ErrorCode(err.Code))
	message := err.Message
	if message == "" {
		message = DefaultMessage(ErrorCode(err.Code))
	}
	return webhooksResponse{status: status, body: webhooksErrorBody{
		Success: false,
		Message: message,
		Code:    err.Code,
		Details: err.Details,
	}}
}

// webhooksUnauthorized renders the 401 session guard answer. The middleware
// normally emits it before the handler; this keeps the guard explicit.
func webhooksUnauthorized() webhooksResponse {
	return webhooksResponse{status: stdhttp.StatusUnauthorized, body: errorEnvelope{
		Success: false,
		Message: DefaultMessage(CodeUnauthorized),
		Code:    string(CodeUnauthorized),
	}}
}

// webhooksFailureOrError maps a module error to its envelope. A non-business
// error is returned unchanged so the router turns it into the standard
// 500 INTERNAL_ERROR, exactly like Node's catch-all filter.
func webhooksFailureOrError(err error) (webhooksResponse, error) {
	if business, ok := webhookmod.AsError(err); ok {
		return webhooksFailure(business), nil
	}
	return webhooksResponse{}, err
}
