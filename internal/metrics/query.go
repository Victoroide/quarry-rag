package metrics

import (
	"context"
	"net/http"
	"slices"
	"sync/atomic"
)

// Outcomes of a query that are not an error code of the API.
const (
	QueryCompleted = "completed"
	QueryRefused   = "refused"
	QueryCanceled  = "canceled"
)

// queryInternal is the error code of an unexpected failure.
const queryInternal = "internal"

// QueryOutcomes returns every value of the outcome label: the three outcomes
// above and the error codes with which a query can fail.
func QueryOutcomes() []string {
	return []string{
		QueryCompleted, QueryRefused, QueryCanceled,
		"embedding_input_too_long", "embedding_model_limit", "evidence_changed", "forbidden", "input_too_large", queryInternal,
		"model_failed", "model_rejected", "not_found", "overloaded", "pipeline", "synthesis", "timeout",
		"unauthorized", "unavailable", "upstream_throttled",
	}
}

type queryKey struct{}

// Query holds the outcome of one query.
type Query struct{ outcome atomic.Pointer[string] }

// StartQuery attaches a query without an outcome to ctx.
func StartQuery(ctx context.Context) (context.Context, *Query) {
	q := &Query{}
	return context.WithValue(ctx, queryKey{}, q), q
}

// EndQuery notes the outcome of the query in ctx. The first outcome stays, so a
// failure is not replaced by the answer that reports it.
func EndQuery(ctx context.Context, outcome string) {
	if q, ok := ctx.Value(queryKey{}).(*Query); ok {
		q.outcome.CompareAndSwap(nil, &outcome)
	}
}

// CountQuery counts q once. A query without an outcome ended before or outside
// its handler, so the status of the answer decides.
func (s *Service) CountQuery(q *Query, status int) {
	outcome := queryInternal
	switch noted := q.outcome.Load(); {
	case noted != nil:
		if slices.Contains(QueryOutcomes(), *noted) {
			outcome = *noted
		}
	case status >= http.StatusBadRequest && status < http.StatusInternalServerError:
		outcome = QueryRefused
	case status == http.StatusServiceUnavailable:
		outcome = "unavailable"
	}
	s.Queries.WithLabelValues(outcome).Inc()
}
