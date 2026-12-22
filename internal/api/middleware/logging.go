// Package middleware provides HTTP middleware for logging and recovery.
package middleware

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// Escaping in a log line can expand each byte sixfold.
const (
	maxLoggedMethodBytes = 32
	maxLoggedPathBytes   = 512
)

// Logging wraps an http.Handler and logs each request's method, path,
// status code, bytes written, duration, and remote address. A long method or
// path is cut.
func Logging(next http.Handler) http.Handler {
	return loggingHandler(next, false)
}

// LoggingWithRouteTemplates wraps an http.Handler and logs the matched route
// template (or "unmatched") in place of the raw request path so path
// identifiers never reach ordinary access logs.
func LoggingWithRouteTemplates(next http.Handler) http.Handler {
	return loggingHandler(next, true)
}

func loggingHandler(next http.Handler, routeTemplates bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rw := &responseWriter{ResponseWriter: w, statusCode: http.StatusOK}
		next.ServeHTTP(rw, r)
		path := r.URL.Path
		if routeTemplates {
			path = routeTemplate(r.Pattern)
		}
		slog.InfoContext(r.Context(), "http request", "method", logged(r.Method, maxLoggedMethodBytes), "path", logged(path, maxLoggedPathBytes), "status", rw.statusCode, "bytes", rw.bytes, "duration_ms", float64(time.Since(start))/float64(time.Millisecond), "remote_addr", r.RemoteAddr)
	})
}

// logged returns value, or its start and its size if it has more than limit bytes.
func logged(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	end := limit
	for end > limit-utf8.UTFMax+1 && !utf8.RuneStart(value[end]) {
		end--
	}
	return fmt.Sprintf("%s...[%d bytes]", value[:end], len(value))
}

func routeTemplate(pattern string) string {
	if pattern == "" {
		return "unmatched"
	}
	if _, path, ok := strings.Cut(pattern, " "); ok && path != "" {
		return path
	}
	return pattern
}

type responseWriter struct {
	http.ResponseWriter
	statusCode int
	written    bool
	bytes      int
}

func (rw *responseWriter) WriteHeader(code int) {
	if rw.written {
		return
	}
	rw.written = true
	rw.statusCode = code
	rw.ResponseWriter.WriteHeader(code)
}

func (rw *responseWriter) Write(p []byte) (int, error) {
	if !rw.written {
		rw.WriteHeader(http.StatusOK)
	}
	n, err := rw.ResponseWriter.Write(p)
	rw.bytes += n
	return n, err
}

// Written reports whether response headers have been sent.
func (rw *responseWriter) Written() bool { return rw.written }

func (rw *responseWriter) Unwrap() http.ResponseWriter { return rw.ResponseWriter }
