package middleware

import (
	"net/http"
	"strconv"
	"time"

	"github.com/Victoroide/quarry-rag/internal/metrics"
)

// queryRoute is the route whose requests also count as queries.
const queryRoute = "POST /query"

// Metrics records requests by their matched route pattern after dispatch.
func Metrics(next http.Handler, service *metrics.Service) http.Handler {
	if service == nil {
		service = metrics.Default
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rw := &responseWriter{ResponseWriter: w, statusCode: http.StatusOK}
		ctx, query := metrics.StartQuery(metrics.WithService(r.Context(), service))
		r = r.WithContext(ctx)
		next.ServeHTTP(rw, r)
		route := r.Pattern
		if route == "" {
			route = "unmatched"
		}
		if route == queryRoute {
			service.CountQuery(query, rw.statusCode)
		}
		service.HTTPRequests.WithLabelValues(route, strconv.Itoa(rw.statusCode)).Inc()
		service.HTTPDuration.WithLabelValues(route).Observe(time.Since(start).Seconds())
	})
}
