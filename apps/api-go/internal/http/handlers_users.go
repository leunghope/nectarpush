// Handlers for the users module.
//
// Covers /api/users/** incl. restore, manage, oauth bindings.
//
// Split out of the former stub file by T2.10 so stage-3 module agents edit
// one file each. T3.6 replaced the nine 501 stubs with the port of
// apps/api/src/modules/users. Do not edit api/openapi.gen.go by hand.
package http

import (
	"context"
	stdhttp "net/http"
	"strconv"

	"github.com/leunghope/nectarpush/apps/api-go/api"
	usersmod "github.com/leunghope/nectarpush/apps/api-go/internal/modules/users"
)

// usersService builds the users module for one request, mirroring the NestJS
// dependency injection of UsersService (bcrypt is injected because modules may
// not import this package).
func (s *Server) usersService() *usersmod.Service {
	return usersmod.New(s.deps.DB, usersmod.Config{HashPassword: HashPassword})
}

// ListUsers is GET /api/users: keyword search + pagination + optional
// soft-deleted rows. Node defaults page_size to 10 for this endpoint.
func (s *Server) ListUsers(ctx context.Context, request api.ListUsersRequestObject) (api.ListUsersResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return usersUnauthorized(), nil
	}
	if forbidden := usersmod.RequireAdmin(actor.Role); forbidden != nil {
		return usersFailure(forbidden), nil
	}
	page, pageSize, err := usersPageParams(request.Params.Page, request.Params.PageSize)
	if err != nil {
		return usersFailureOrError(err)
	}
	keyword := ""
	if request.Params.Keyword != nil {
		keyword = *request.Params.Keyword
	}
	includeDeleted := request.Params.IncludeDeleted != nil && *request.Params.IncludeDeleted
	result, err := s.usersService().List(ctx, keyword, page, pageSize, includeDeleted)
	if err != nil {
		return usersFailureOrError(err)
	}
	return usersOK(result), nil
}

// CreateUser is POST /api/users.
func (s *Server) CreateUser(ctx context.Context, request api.CreateUserRequestObject) (api.CreateUserResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return usersUnauthorized(), nil
	}
	if forbidden := usersmod.RequireAdmin(actor.Role); forbidden != nil {
		return usersFailure(forbidden), nil
	}
	if request.Body == nil {
		return usersFailure(usersmod.ZodBodyRequired()), nil
	}
	input := usersmod.CreateInput{
		Username:    request.Body.Username,
		Password:    request.Body.Password,
		DisplayName: request.Body.DisplayName,
	}
	if request.Body.Role != nil {
		role := string(*request.Body.Role)
		input.Role = &role
	}
	if issues := usersmod.ValidateCreate(input); len(issues) > 0 {
		return usersFailure(usersmod.ZodValidationError(issues)), nil
	}
	created, err := s.usersService().Create(ctx, actor.Role, input)
	if err != nil {
		return usersFailureOrError(err)
	}
	return usersOK(created), nil
}

// GetUser is GET /api/users/{id}.
func (s *Server) GetUser(ctx context.Context, request api.GetUserRequestObject) (api.GetUserResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return usersUnauthorized(), nil
	}
	if forbidden := usersmod.RequireAdmin(actor.Role); forbidden != nil {
		return usersFailure(forbidden), nil
	}
	id := usersID(request.Id)
	if id == 0 {
		return usersFailure(usersmod.NotFoundError()), nil
	}
	view, err := s.usersService().Get(ctx, actor.Role, id)
	if err != nil {
		return usersFailureOrError(err)
	}
	return usersOK(view), nil
}

// UpdateUser is PATCH /api/users/{id}.
func (s *Server) UpdateUser(ctx context.Context, request api.UpdateUserRequestObject) (api.UpdateUserResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return usersUnauthorized(), nil
	}
	if forbidden := usersmod.RequireAdmin(actor.Role); forbidden != nil {
		return usersFailure(forbidden), nil
	}
	id := usersID(request.Id)
	if id == 0 {
		return usersFailure(usersmod.NotFoundError()), nil
	}
	// Node pipes PATCH bodies through UpdateSchema unconditionally, so an absent
	// body is "(body) Required" even though every field is optional.
	if request.Body == nil {
		return usersFailure(usersmod.ZodBodyRequired()), nil
	}
	input := usersmod.UpdateInput{
		Username:    request.Body.Username,
		DisplayName: request.Body.DisplayName,
		Password:    request.Body.Password,
	}
	if issues := usersmod.ValidateUpdate(input); len(issues) > 0 {
		return usersFailure(usersmod.ZodValidationError(issues)), nil
	}
	updated, err := s.usersService().Update(ctx, actor.Role, id, input)
	if err != nil {
		return usersFailureOrError(err)
	}
	return usersOK(updated), nil
}

// DeleteUser is DELETE /api/users/{id}: soft delete + anonymisation. The
// service returns {deleted:id} in Node, but the controller discards it and the
// envelope interceptor renders a message-only body.
func (s *Server) DeleteUser(ctx context.Context, request api.DeleteUserRequestObject) (api.DeleteUserResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return usersUnauthorized(), nil
	}
	if forbidden := usersmod.RequireAdmin(actor.Role); forbidden != nil {
		return usersFailure(forbidden), nil
	}
	id := usersID(request.Id)
	if id == 0 {
		return usersFailure(usersmod.NotFoundError()), nil
	}
	if err := s.usersService().Remove(ctx, actor.Role, id); err != nil {
		return usersFailureOrError(err)
	}
	return usersMessage("用户已删除"), nil
}

// RestoreUser is POST /api/users/{id}/restore. The body is optional
// (z.preprocess(raw => raw ?? {}, RestoreSchema)), so a missing body means
// "keep the stored anonymised username".
func (s *Server) RestoreUser(ctx context.Context, request api.RestoreUserRequestObject) (api.RestoreUserResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return usersUnauthorized(), nil
	}
	if forbidden := usersmod.RequireAdmin(actor.Role); forbidden != nil {
		return usersFailure(forbidden), nil
	}
	id := usersID(request.Id)
	if id == 0 {
		return usersFailure(usersmod.NotFoundError()), nil
	}
	input := usersmod.RestoreInput{}
	if request.Body != nil {
		input.Username = request.Body.Username
	}
	if issues := usersmod.ValidateRestore(input); len(issues) > 0 {
		return usersFailure(usersmod.ZodValidationError(issues)), nil
	}
	restored, err := s.usersService().Restore(ctx, actor.Role, id, input)
	if err != nil {
		return usersFailureOrError(err)
	}
	return usersOK(restored), nil
}

// ManageUser is POST /api/users/{id}/manage: the eight administrative actions.
func (s *Server) ManageUser(ctx context.Context, request api.ManageUserRequestObject) (api.ManageUserResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return usersUnauthorized(), nil
	}
	if forbidden := usersmod.RequireAdmin(actor.Role); forbidden != nil {
		return usersFailure(forbidden), nil
	}
	id := usersID(request.Id)
	if id == 0 {
		return usersFailure(usersmod.NotFoundError()), nil
	}
	if request.Body == nil {
		return usersFailure(usersmod.ZodBodyRequired()), nil
	}
	action := string(request.Body.Action)
	if issues := usersmod.ValidateManage(action); len(issues) > 0 {
		return usersFailure(usersmod.ZodValidationError(issues)), nil
	}
	updated, err := s.usersService().Manage(ctx, actor.Role, actor.ID, id, action)
	if err != nil {
		return usersFailureOrError(err)
	}
	return usersOK(updated), nil
}

// ListUserOAuthBindings is GET /api/users/{id}/oauth.
func (s *Server) ListUserOAuthBindings(ctx context.Context, request api.ListUserOAuthBindingsRequestObject) (api.ListUserOAuthBindingsResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return usersUnauthorized(), nil
	}
	if forbidden := usersmod.RequireAdmin(actor.Role); forbidden != nil {
		return usersFailure(forbidden), nil
	}
	id := usersID(request.Id)
	if id == 0 {
		return usersFailure(usersmod.NotFoundError()), nil
	}
	list, err := s.usersService().ListOAuth(ctx, actor.Role, id)
	if err != nil {
		return usersFailureOrError(err)
	}
	return usersOK(list), nil
}

// DeleteUserOAuthBinding is DELETE /api/users/{id}/oauth/{provider}.
func (s *Server) DeleteUserOAuthBinding(ctx context.Context, request api.DeleteUserOAuthBindingRequestObject) (api.DeleteUserOAuthBindingResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return usersUnauthorized(), nil
	}
	if forbidden := usersmod.RequireAdmin(actor.Role); forbidden != nil {
		return usersFailure(forbidden), nil
	}
	// Node's pipe order is id first (404), then the provider check (422).
	id := usersID(request.Id)
	if id == 0 {
		return usersFailure(usersmod.NotFoundError()), nil
	}
	provider := string(request.Provider)
	if invalid := usersmod.ValidateProvider(provider); invalid != nil {
		return usersFailure(invalid), nil
	}
	message, err := s.usersService().RemoveOAuth(ctx, actor.Role, id, provider)
	if err != nil {
		return usersFailureOrError(err)
	}
	return usersMessage(message), nil
}

// usersResponse renders one users-module answer. A single type implements all
// nine Visit methods so every handler shares the same envelope writers; the
// generated typed responses drop the `message` key Node always emits.
type usersResponse struct {
	status int
	body   any
}

// VisitListUsersResponse implements api.ListUsersResponseObject.
func (r usersResponse) VisitListUsersResponse(w stdhttp.ResponseWriter) error { return r.write(w) }

// VisitCreateUserResponse implements api.CreateUserResponseObject.
func (r usersResponse) VisitCreateUserResponse(w stdhttp.ResponseWriter) error { return r.write(w) }

// VisitGetUserResponse implements api.GetUserResponseObject.
func (r usersResponse) VisitGetUserResponse(w stdhttp.ResponseWriter) error { return r.write(w) }

// VisitUpdateUserResponse implements api.UpdateUserResponseObject.
func (r usersResponse) VisitUpdateUserResponse(w stdhttp.ResponseWriter) error { return r.write(w) }

// VisitDeleteUserResponse implements api.DeleteUserResponseObject.
func (r usersResponse) VisitDeleteUserResponse(w stdhttp.ResponseWriter) error { return r.write(w) }

// VisitRestoreUserResponse implements api.RestoreUserResponseObject.
func (r usersResponse) VisitRestoreUserResponse(w stdhttp.ResponseWriter) error { return r.write(w) }

// VisitManageUserResponse implements api.ManageUserResponseObject.
func (r usersResponse) VisitManageUserResponse(w stdhttp.ResponseWriter) error { return r.write(w) }

// VisitListUserOAuthBindingsResponse implements api.ListUserOAuthBindingsResponseObject.
func (r usersResponse) VisitListUserOAuthBindingsResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// VisitDeleteUserOAuthBindingResponse implements api.DeleteUserOAuthBindingResponseObject.
func (r usersResponse) VisitDeleteUserOAuthBindingResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// write emits status + body through the shared envelope writer.
func (r usersResponse) write(w stdhttp.ResponseWriter) error {
	return writeEnvelopeJSON(w, r.status, r.body)
}

// usersOK renders a 200 success envelope carrying a data block
// (`{success:true,message:"",data}`).
func usersOK(data any) usersResponse {
	return usersResponse{status: stdhttp.StatusOK, body: successEnvelope{Success: true, Message: "", Data: data}}
}

// usersMessageBody is the message-only success envelope: Node's
// EnvelopeInterceptor answers a `{message}` result with `{success,message}` and
// no data key at all.
type usersMessageBody struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// usersMessage renders a 200 success envelope that only carries a message.
func usersMessage(message string) usersResponse {
	return usersResponse{status: stdhttp.StatusOK, body: usersMessageBody{Success: true, Message: message}}
}

// usersErrorBody is the failure envelope with the optional details payload
// (Zod issues array). details is omitted when empty.
type usersErrorBody struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Code    string `json:"code"`
	Details any    `json:"details,omitempty"`
}

// usersFailure renders a module business error with its code-derived status.
func usersFailure(err *usersmod.Error) usersResponse {
	status := StatusFor(ErrorCode(err.Code))
	message := err.Message
	if message == "" {
		message = DefaultMessage(ErrorCode(err.Code))
	}
	return usersResponse{status: status, body: usersErrorBody{
		Success: false,
		Message: message,
		Code:    err.Code,
		Details: err.Details,
	}}
}

// usersHTTPFailure renders an error raised by this package's own validators
// (the page/page_size messages live in validate.go).
func usersHTTPFailure(err *APIError) usersResponse {
	status := err.Status
	if status == 0 {
		status = StatusFor(err.Code)
	}
	message := err.Message
	if message == "" {
		message = DefaultMessage(err.Code)
	}
	return usersResponse{status: status, body: usersErrorBody{
		Success: false,
		Message: message,
		Code:    string(err.Code),
		Details: err.Details,
	}}
}

// usersUnauthorized renders the 401 session guard answer. The middleware
// normally emits it before the handler; this keeps the guard explicit.
func usersUnauthorized() usersResponse {
	return usersResponse{status: stdhttp.StatusUnauthorized, body: errorEnvelope{
		Success: false,
		Message: DefaultMessage(CodeUnauthorized),
		Code:    string(CodeUnauthorized),
	}}
}

// usersFailureOrError maps a module or validator error to its envelope. A
// non-business error is returned unchanged so the router turns it into the
// standard 500 INTERNAL_ERROR, exactly like Node's catch-all filter.
func usersFailureOrError(err error) (usersResponse, error) {
	if business, ok := usersmod.AsError(err); ok {
		return usersFailure(business), nil
	}
	if invalid, ok := AsAPIError(err); ok {
		return usersHTTPFailure(invalid), nil
	}
	return usersResponse{}, err
}

// usersID converts the generated IdPath into a positive database id; 0 means
// "not a valid id" and must answer USER_NOT_FOUND 404 like Node's ParseIdPipe.
func usersID(value api.IdPath) int64 {
	if value < 1 {
		return 0
	}
	return int64(value)
}

// usersPageParams re-runs the canonical page validators on the already-decoded
// query values. The generated binder has parsed them into ints, so they are
// re-rendered as strings only to reuse parsePageParam/parsePageSizeParam: range
// errors must produce Node's exact VALIDATION_FAILED text (the binder only
// rejects non-numeric input, and does so as a 400 — a documented deviation).
// The users endpoint overrides the default page size to 10.
func usersPageParams(page, pageSize *int) (int, int, error) {
	pageRaw := ""
	if page != nil {
		pageRaw = strconv.Itoa(*page)
	}
	parsedPage, err := ParsePage(pageRaw)
	if err != nil {
		return 0, 0, err
	}
	sizeRaw := ""
	if pageSize != nil {
		sizeRaw = strconv.Itoa(*pageSize)
	}
	parsedSize, err := ParsePageSize(sizeRaw, 10)
	if err != nil {
		return 0, 0, err
	}
	return parsedPage, parsedSize, nil
}
