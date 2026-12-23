package api

import (
	"net/http"

	"github.com/Victoroide/quarry-rag/internal/api/middleware"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
)

// serviceTokens returns the tokens that callers may present in X-Service-Token.
func serviceTokens(cfg *config.Config) []string {
	if len(cfg.ServiceTokens) == 0 && cfg.ServiceToken != "" {
		return []string{cfg.ServiceToken}
	}
	return cfg.ServiceTokens
}

func corpusModeReader(store domain.ChunkStore) domain.CorpusModeReader {
	reader, _ := store.(domain.CorpusModeReader)
	return reader
}

// dataGate returns the check that every request for documents passes: the
// service token, the authorization mode of the corpus and, in grants mode, the
// subject credential.
func dataGate(deps *RouterDeps, tokens []string) func(http.HandlerFunc) http.HandlerFunc {
	modeReader := corpusModeReader(deps.ChunkStore)
	return func(next http.HandlerFunc) http.HandlerFunc {
		if deps.Config.AuthzMode == config.AuthzModeGrants {
			return middleware.RequireSubjectWithAudit(tokens, deps.SubjectVerifier, deps.SubjectResolver, deps.AuditRecorder,
				middleware.RequireAuthzModeWithAudit(config.AuthzModeGrants, modeReader, deps.AuditRecorder, next))
		}
		return middleware.RequireServiceTokens(tokens, middleware.RequireAuthzMode(config.AuthzModeService, modeReader, next))
	}
}

// observe adds the response deadline, request ID, metrics, trace, access log and
// panic recovery that every request to the service gets.
func observe(deps *RouterDeps, mux *http.ServeMux) http.Handler {
	grantsMode := deps.Config.AuthzMode == config.AuthzModeGrants
	logged := middleware.Logging(middleware.Recovery(mux))
	if grantsMode {
		logged = middleware.LoggingWithRouteTemplates(middleware.Recovery(mux))
	}
	return middleware.ResponseDeadline(middleware.RequestID(middleware.Metrics(middleware.TracingWithRedaction(logged, deps.Config.Tracing.CaptureContent, grantsMode), deps.Metrics)))
}
