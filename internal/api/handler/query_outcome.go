package handler

import (
	"context"
	"errors"
	"net/http"

	"github.com/Victoroide/quarry-rag/internal/metrics"
)

// noteQueryFailure notes the outcome of a query that failed while it was handled:
// the error code of its answer, or canceled when the caller did not wait for one.
func noteQueryFailure(r *http.Request, status int, code string, writeErr error) {
	if status == 0 || writeErr != nil || errors.Is(r.Context().Err(), context.Canceled) {
		code = metrics.QueryCanceled
	}
	metrics.EndQuery(r.Context(), code)
}

// noteQueryAnswer notes the outcome of a query that did not run: refused for a
// mistake of the caller, or the error code of a service that cannot run it.
func noteQueryAnswer(ctx context.Context, status int, code string) {
	if status < http.StatusInternalServerError {
		code = metrics.QueryRefused
	}
	metrics.EndQuery(ctx, code)
}
