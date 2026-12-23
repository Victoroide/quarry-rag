package handler

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api/middleware"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/subjectauth"
)

// trustRefusal is the answer and the audit reason of a request that its
// credential can no longer carry. As an error it passes through the writer
// operation of a deletion.
type trustRefusal struct {
	status  int
	errCode string
	message string
	reason  string
}

func (r *trustRefusal) Error() string { return "subject trust: " + r.reason }

// checkTrust confirms that the subject's credential has not expired and that its
// signing key is still trusted, and returns nil when both are so. It can wait for
// a trust change, so the expiry is read afterwards, and callers must not hold a
// pooled database connection.
func checkTrust(subject middleware.VerifiedSubject, now func() time.Time) *trustRefusal {
	var err error
	if subject.RecheckTrust != nil {
		err = subject.RecheckTrust()
	}
	switch {
	case !subject.ValidAt(now()):
		return &trustRefusal{http.StatusUnauthorized, "unauthorized", "invalid or missing credentials", "credential_expired"}
	case err == nil:
		return nil
	case errors.Is(err, subjectauth.ErrAuthorityUnavailable):
		return &trustRefusal{http.StatusServiceUnavailable, "unavailable", "authorization unavailable", "trust_check_unavailable"}
	default:
		return &trustRefusal{http.StatusUnauthorized, "unauthorized", "invalid or missing credentials", "trust_check_failed"}
	}
}

// refuse records the refusal once and writes its answer.
func (r *trustRefusal) refuse(ctx context.Context, w http.ResponseWriter, audit domain.SecurityAuditRecorder, subject *middleware.VerifiedSubject, action, docID, incarnation string) {
	recordSecurityAuditBestEffort(ctx, audit, subject, nil, action, statusAuditOutcome(r.status), r.reason, docID, incarnation)
	writeJSONError(ctx, w, r.status, r.errCode, r.message)
}
