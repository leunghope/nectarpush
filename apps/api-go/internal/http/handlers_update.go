// Handlers for the update module.
//
// Covers /api/update/**.
//
// Split out of the former stub file by T2.10 so stage-3 module agents edit
// one file each. T3.10 replaced the 501 stub with the port of
// apps/api/src/modules/update. Do not edit api/openapi.gen.go by hand.
package http

import (
	"context"
	stdhttp "net/http"
	"os"
	"strings"

	"github.com/leunghope/nectarpush/apps/api-go/api"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/public"
	updatemod "github.com/leunghope/nectarpush/apps/api-go/internal/modules/update"
)

// updateService builds the update checker for one request. The service reads
// its environment on every call, like update.service.ts's upstreamUrl()/
// tagsUrl() helpers do, so tests and operators can change UPDATE_CHECK_URL
// without a restart. The result cache lives in the module (process-wide), which
// is what keeps a per-request Service from losing it.
func (s *Server) updateService() *updatemod.Service {
	rawUpstream := os.Getenv("UPDATE_CHECK_URL")
	return updatemod.New(updatemod.Config{
		CurrentVersion: public.ResolveVersion(s.cfg.Version, "", "0.2.0"),
		ReleaseURL:     strings.TrimSpace(rawUpstream),
		// Node gates the 404 → tag-list fallback on the *raw* env value, so a
		// whitespace-only UPDATE_CHECK_URL still disables it.
		TagsFallback: rawUpstream == "",
		Token:        os.Getenv("GITHUB_TOKEN"),
	})
}

// updateResponse renders GET /api/update/check.
type updateResponse struct {
	status int
	body   any
}

func (r updateResponse) VisitCheckUpdateResponse(w stdhttp.ResponseWriter) error {
	return writeEnvelopeJSON(w, r.status, r.body)
}

// updateOK renders a 200 success envelope carrying the check result.
func updateOK(data any) updateResponse {
	return updateResponse{status: stdhttp.StatusOK, body: successEnvelope{Success: true, Message: "", Data: data}}
}

// updateErrorBody is the failure envelope. The update check never carries
// details, but the field keeps every module's failure shape identical.
type updateErrorBody struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Code    string `json:"code"`
	Details any    `json:"details,omitempty"`
}

// updateFailure renders a module business error with its code-derived status
// (UPDATE_CHECK_FAILED → 502).
func updateFailure(err *updatemod.Error) updateResponse {
	status := StatusFor(ErrorCode(err.Code))
	message := err.Message
	if message == "" {
		message = DefaultMessage(ErrorCode(err.Code))
	}
	return updateResponse{status: status, body: updateErrorBody{
		Success: false,
		Message: message,
		Code:    err.Code,
	}}
}

// updateUnauthorized renders the 401 session guard answer.
func updateUnauthorized() updateResponse {
	return updateResponse{status: stdhttp.StatusUnauthorized, body: errorEnvelope{
		Success: false,
		Message: DefaultMessage(CodeUnauthorized),
		Code:    string(CodeUnauthorized),
	}}
}

// updateFailureOrError maps a module error to its envelope; unexpected errors
// bubble up to the router's 500 INTERNAL_ERROR.
func updateFailureOrError(err error) (updateResponse, error) {
	if business, ok := updatemod.AsError(err); ok {
		return updateFailure(business), nil
	}
	return updateResponse{}, err
}

// CheckUpdate is GET /api/update/check?force=…: cached for 10 minutes unless
// force is true. Node treats force as `force === 'true' || force === '1'`;
// generated query binding already maps both spellings to true.
func (s *Server) CheckUpdate(ctx context.Context, request api.CheckUpdateRequestObject) (api.CheckUpdateResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return updateUnauthorized(), nil
	}
	if forbidden := updatemod.RequireRoot(actor.Role); forbidden != nil {
		return updateFailure(forbidden), nil
	}
	force := request.Params.Force != nil && *request.Params.Force
	result, err := s.updateService().Check(ctx, force)
	if err != nil {
		return updateFailureOrError(err)
	}
	return updateOK(result), nil
}
