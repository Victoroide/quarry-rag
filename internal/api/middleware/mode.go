package middleware

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/tracing"
)

const (
	// gateReadTimeout limits each database read that admits a request. The
	// readiness check gives the same database the same time.
	gateReadTimeout = 5 * time.Second
	// modeFailureLogInterval spaces the lines of one modeFailureLog, because an
	// outage refuses every request for the same cause.
	modeFailureLogInterval = 10 * time.Second
	// storeRetryAfterSeconds is the delay other document store failures announce.
	storeRetryAfterSeconds = "30"
)

// RequireAuthzMode refuses traffic whenever the corpus authorization mode
// recorded in PostgreSQL disagrees with expected or cannot be verified. When the
// mode cannot be read, only expected selects the answer: service mode names the
// document store, and every other value reports unavailable authorization. A read
// that takes longer than gateReadTimeout has failed; next does not inherit that
// limit.
func RequireAuthzMode(expected string, reader domain.CorpusModeReader, next http.HandlerFunc) http.HandlerFunc {
	return RequireAuthzModeWithAudit(expected, reader, nil, next)
}

// RequireAuthzModeWithAudit is RequireAuthzMode for requests that carry a
// verified subject. A credential that expires during the read is refused and
// recorded as such, not as a failure of the database.
func RequireAuthzModeWithAudit(expected string, reader domain.CorpusModeReader, auditor domain.SecurityAuditRecorder, next http.HandlerFunc) http.HandlerFunc {
	// A caller that left ends its own read, so its line must not take the place of
	// the line that names the cause of an outage.
	var failures, departed modeFailureLog
	return func(w http.ResponseWriter, r *http.Request) {
		if expected == "grants" {
			w.Header().Set("Cache-Control", "private, no-store")
		}
		if reader == nil {
			if expected == "grants" {
				subjectUnavailable(w)
				return
			}
			next(w, r)
			return
		}
		readStart := time.Now()
		readCtx, cancel := context.WithTimeout(r.Context(), gateReadTimeout)
		actual, err := reader.CorpusAuthzMode(readCtx)
		if err == nil {
			err = readCtx.Err()
		}
		cancel()
		if err != nil {
			w.Header().Set("Cache-Control", "private, no-store")
			if subject, ok := SubjectFromContext(r.Context()); ok && !subject.ValidAt(time.Now()) {
				recordSubjectAuditWithin(r.Context(), min(subjectAuditTimeout, failedLookupTimeout-time.Since(readStart)), auditor,
					subject.Principal.TenantID, subject.Principal.ID, "deny", "credential_expired")
				subjectUnauthorized(w)
				return
			}
			failureLog := &failures
			if r.Context().Err() != nil {
				failureLog = &departed
			}
			if expected != "service" {
				failureLog.record(tracing.WithRedactIdentifiers(r.Context(), true), err)
				subjectUnavailable(w)
				return
			}
			failureLog.record(r.Context(), err)
			w.Header().Set("Retry-After", storeRetryAfterSeconds)
			writeJSONErr(w, http.StatusServiceUnavailable, "unavailable", "document store unavailable")
			return
		}
		if actual != expected {
			w.Header().Set("Cache-Control", "private, no-store")
			writeJSONErr(w, http.StatusServiceUnavailable, "unavailable", "authorization mode mismatch")
			return
		}
		next(w, r)
	}
}

// modeFailureLog logs at most one failed mode read per interval and counts the
// failures in between.
type modeFailureLog struct {
	mu         sync.Mutex
	next       time.Time
	suppressed int
}

func (l *modeFailureLog) record(ctx context.Context, err error) {
	l.mu.Lock()
	now := time.Now()
	if now.Before(l.next) {
		l.suppressed++
		l.mu.Unlock()
		return
	}
	suppressed := l.suppressed
	l.next, l.suppressed = now.Add(modeFailureLogInterval), 0
	l.mu.Unlock()
	slog.WarnContext(ctx, "read corpus authorization mode", "error", tracing.ErrorForTelemetry(ctx, err), "suppressed", suppressed)
}
