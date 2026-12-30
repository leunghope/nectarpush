// Handlers for the public module: GET /api/public/*, /api/health and
// /api/version.
//
// All seven endpoints are login-free and called on SPA first paint, so the
// bodies must match the NestJS runtime. The values come from the Option table
// through internal/modules/public; no handler here reads a secret.
//
// The generated *200JSONResponse types mirror docs/openapi.yaml, whose
// TextContentEnvelope / BrandingEnvelope / TurnstileSiteKeyEnvelope schemas
// have no `message` field. Node always emits {success,message,data}
// (apps/api/src/common/envelope.interceptor.ts:32), so responses are rendered
// through writeEnvelopeJSON — the writer WriteOK delegates to. WriteOK itself
// takes an *http.Request, which the strict-server Visit methods do not receive.
// Do not edit api/openapi.gen.go by hand.
package http

import (
	"context"
	"os"
	"time"

	stdhttp "net/http"

	"github.com/leunghope/nectarpush/apps/api-go/api"
	apidb "github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/public"
)

// publicService adapts the shared connection to the public module service.
// Node's PublicController reaches the same Option rows through OptionsService.
func (s *Server) publicService() *public.Service {
	return public.New(s.deps.DB)
}

// writePublicSuccess renders the runtime success envelope
// {success:true,message:"",data} with the charset-bearing Content-Type Node
// sends. message is the empty string, exactly like EnvelopeInterceptor.
func writePublicSuccess(w stdhttp.ResponseWriter, data any) error {
	return writeEnvelopeJSON(w, stdhttp.StatusOK, successEnvelope{Success: true, Message: "", Data: data})
}

// publicTextResponse renders the shared {content} payload of the three text
// endpoints (contract: TextContentEnvelope). One type implements all three
// Visit methods because the payload is identical.
type publicTextResponse struct {
	data api.TextContentData
}

// VisitGetAboutResponse renders GET /api/public/about.
func (r publicTextResponse) VisitGetAboutResponse(w stdhttp.ResponseWriter) error {
	return writePublicSuccess(w, r.data)
}

// VisitGetAnnouncementResponse renders GET /api/public/announcement.
func (r publicTextResponse) VisitGetAnnouncementResponse(w stdhttp.ResponseWriter) error {
	return writePublicSuccess(w, r.data)
}

// VisitGetFooterResponse renders GET /api/public/footer.
func (r publicTextResponse) VisitGetFooterResponse(w stdhttp.ResponseWriter) error {
	return writePublicSuccess(w, r.data)
}

// publicBrandingResponse implements api.GetBrandingResponseObject.
type publicBrandingResponse struct {
	data api.BrandingData
}

// VisitGetBrandingResponse renders GET /api/public/branding.
func (r publicBrandingResponse) VisitGetBrandingResponse(w stdhttp.ResponseWriter) error {
	return writePublicSuccess(w, r.data)
}

// publicTurnstileResponse implements api.GetTurnstileSiteKeyResponseObject.
type publicTurnstileResponse struct {
	data api.TurnstileSiteKeyData
}

// VisitGetTurnstileSiteKeyResponse renders GET /api/public/turnstile-sitekey.
func (r publicTurnstileResponse) VisitGetTurnstileSiteKeyResponse(w stdhttp.ResponseWriter) error {
	return writePublicSuccess(w, r.data)
}

// Health is implemented in T2.1 because the parity gate needs a real 200 both
// sides: status is always "ok" (liveness), database reflects a SELECT 1 probe.
// T2.6 re-measured the body against Node: {"status","uptime_seconds","database"}
// with database "ok"/"degraded" — no change needed.
func (s *Server) Health(_ context.Context, _ api.HealthRequestObject) (api.HealthResponseObject, error) {
	database := api.HealthDataDatabaseDegraded
	engine := "none"
	if s.deps.DB != nil {
		engine = string(apidb.EngineOf(s.deps.DB))
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := s.deps.DB.PingContext(ctx); err == nil {
			database = api.HealthDataDatabaseOk
		}
	}
	return healthResponse{data: api.HealthData{
		Status:        api.HealthDataStatusOk,
		UptimeSeconds: int(time.Since(s.startedAt) / time.Second),
		Database:      database,
	}, engine: engine}, nil
}

// GetAbout is GET /api/public/about:
// {success:true,message:"",data:{content:"<About option or empty string>"}}.
func (s *Server) GetAbout(ctx context.Context, _ api.GetAboutRequestObject) (api.GetAboutResponseObject, error) {
	content, err := s.publicService().About(ctx)
	if err != nil {
		return nil, err
	}
	return publicTextResponse{data: api.TextContentData{Content: content}}, nil
}

// GetAnnouncement is GET /api/public/announcement (Option key "Notice").
func (s *Server) GetAnnouncement(ctx context.Context, _ api.GetAnnouncementRequestObject) (api.GetAnnouncementResponseObject, error) {
	content, err := s.publicService().Announcement(ctx)
	if err != nil {
		return nil, err
	}
	return publicTextResponse{data: api.TextContentData{Content: content}}, nil
}

// GetFooter is GET /api/public/footer (Option key "Footer").
func (s *Server) GetFooter(ctx context.Context, _ api.GetFooterRequestObject) (api.GetFooterResponseObject, error) {
	content, err := s.publicService().Footer(ctx)
	if err != nil {
		return nil, err
	}
	return publicTextResponse{data: api.TextContentData{Content: content}}, nil
}

// GetBranding is GET /api/public/branding:
// {site_name, site_name_en, icon} with the Node defaults applied.
func (s *Server) GetBranding(ctx context.Context, _ api.GetBrandingRequestObject) (api.GetBrandingResponseObject, error) {
	branding, err := s.publicService().Branding(ctx)
	if err != nil {
		return nil, err
	}
	return publicBrandingResponse{data: api.BrandingData{
		SiteName:   branding.SiteName,
		SiteNameEn: branding.SiteNameEn,
		Icon:       branding.Icon,
	}}, nil
}

// GetTurnstileSiteKey is GET /api/public/turnstile-sitekey:
// {enabled, site_key}. A disabled widget still answers 200 with the object — the
// SPA branches on data.enabled, so returning null/{} would break it.
func (s *Server) GetTurnstileSiteKey(ctx context.Context, _ api.GetTurnstileSiteKeyRequestObject) (api.GetTurnstileSiteKeyResponseObject, error) {
	turnstile, err := s.publicService().Turnstile(ctx)
	if err != nil {
		return nil, err
	}
	return publicTurnstileResponse{data: api.TurnstileSiteKeyData{
		Enabled: turnstile.Enabled,
		SiteKey: turnstile.SiteKey,
	}}, nil
}

// Version is GET /api/version: {"version": currentVersion(), "commit":
// currentCommit()}. Node reads the environment on every request
// (apps/api/src/common/app-version.ts), so the two variables are resolved here
// instead of only at startup: APP_VERSION, then npm_package_version, then the
// value main.go injected as Config.Version; GIT_COMMIT is emitted verbatim or
// as JSON null.
func (s *Server) Version(_ context.Context, _ api.VersionRequestObject) (api.VersionResponseObject, error) {
	version := public.ResolveVersion(
		os.Getenv("APP_VERSION"),
		os.Getenv("npm_package_version"),
		s.cfg.Version,
	)
	return versionResponse{data: api.VersionData{
		Version: version,
		Commit:  public.ResolveCommit(os.Getenv("GIT_COMMIT"), s.cfg.Commit),
	}}, nil
}
