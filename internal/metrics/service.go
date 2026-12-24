package metrics

import (
	"context"
	"sync/atomic"
)

var durationBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120}

// Service holds the service's fixed metric families.
type Service struct {
	Registry             *Registry
	HTTPRequests         *CounterVec
	HTTPDuration         *HistogramVec
	StageDuration        *HistogramVec
	IngestJobs           *CounterVec
	QueryMode            *CounterVec
	QueryRouteReason     *CounterVec
	IndexVisibility      *CounterVec
	HostedRefill         *CounterVec
	HostedVectorCleanups *CounterVec
	Rerank               *CounterVec
	PGVectorSearch       *CounterVec
	WordSearch           *CounterVec
	CitationSupport      *CounterVec
	Queries              *CounterVec
	ModelCalls           *CounterVec
	ModelTokens          *CounterVec
	IngestLeasesExpired  *CounterVec
	// IngestPaused is the number of servers for which ingestion waits in this process.
	IngestPaused atomic.Int64
}

// NewService creates the fixed metric families. The queue shows the pending jobs
// alone; NewServiceForJobs shows all of it.
func NewService(pending func() float64) *Service {
	zero := func() float64 { return 0 }
	if pending == nil {
		pending = zero
	}
	return newService(pending, zero, zero)
}

func newService(pending, running, oldestAge func() float64) *Service {
	r := NewRegistry()
	r.NewGaugeFunc("quarry_ingest_jobs_pending", "Pending ingestion jobs in the shared database.", pending)
	r.NewGaugeFunc("quarry_ingest_jobs_running", "Running ingestion jobs in the shared database.", running)
	r.NewGaugeFunc("quarry_ingest_oldest_job_age_seconds", "Seconds since the oldest unfinished ingestion job was accepted.", oldestAge)
	service := &Service{
		Registry:             r,
		HTTPRequests:         r.NewCounterVec("quarry_http_requests_total", "HTTP requests.", "route", "code"),
		HTTPDuration:         r.NewHistogramVec("quarry_http_request_duration_seconds", "HTTP request duration in seconds.", durationBuckets, "route"),
		StageDuration:        r.NewHistogramVec("quarry_pipeline_stage_duration_seconds", "Pipeline stage duration in seconds.", durationBuckets, "stage"),
		IngestJobs:           r.NewCounterVec("quarry_ingest_jobs_total", "Applied ingestion job outcomes.", "result"),
		QueryMode:            r.NewCounterVec("quarry_query_mode_total", "Queries by effective retrieval mode.", "mode"),
		QueryRouteReason:     r.NewCounterVec("quarry_query_route_reason_total", "Queries by routing policy, effective retrieval mode and route reason.", "policy", "mode", "reason"),
		IndexVisibility:      r.NewCounterVec("quarry_index_visibility_waits_total", "Index visibility wait outcomes.", "result"),
		HostedRefill:         r.NewCounterVec("quarry_hosted_visibility_refill_total", "Hosted visibility refill outcomes.", "result"),
		HostedVectorCleanups: r.NewCounterVec("quarry_hosted_vector_cleanups_total", "Hosted vector revision cleanup outcomes.", "result"),
		Rerank:               r.NewCounterVec("quarry_rerank_total", "Reranking outcomes.", "result", "cause"),
		PGVectorSearch:       r.NewCounterVec("quarry_pgvector_search_total", "pgvector search outcomes by strategy and status.", "strategy", "status"),
		WordSearch:           r.NewCounterVec("quarry_word_search_total", "Searches for the words of chunks by status.", "status"),
		CitationSupport:      r.NewCounterVec("quarry_citation_support_total", "Answers with citations to assess, by outcome.", "result"),
		Queries:              r.NewCounterVec("quarry_queries_total", "Queries by outcome.", "outcome"),
		ModelCalls:           r.NewCounterVec("quarry_model_calls_total", "Calls to model providers by purpose, configured model and result.", "purpose", "model", "result"),
		ModelTokens:          r.NewCounterVec("quarry_model_tokens_total", "Tokens reported by model providers.", "purpose", "model", "direction"),
		IngestLeasesExpired:  r.NewCounterVec("quarry_ingest_leases_expired_total", "Ingestion jobs taken up again after their lease ended without a result."),
	}
	r.NewGaugeFunc("quarry_ingest_paused_servers", "Servers that are away and that documents wait for in this process.", func() float64 { return float64(service.IngestPaused.Load()) })
	return service
}

// Default collects metrics when no service is supplied in the context.
var Default = NewService(nil)

type serviceKey struct{}

// WithService attaches a collection to pipeline execution.
func WithService(ctx context.Context, s *Service) context.Context {
	return context.WithValue(ctx, serviceKey{}, s)
}

// FromContext returns the attached collection or Default.
func FromContext(ctx context.Context) *Service {
	if s, ok := ctx.Value(serviceKey{}).(*Service); ok && s != nil {
		return s
	}
	return Default
}
