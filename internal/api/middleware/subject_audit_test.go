package middleware

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/logctx"
	"github.com/stretchr/testify/require"
)

func TestSubjectGateReportsLostDenialRecords(t *testing.T) {
	const (
		serviceToken = "service-secret"
		documentID   = "8f1d45e9-1111-4444-8888-abcdef123456"
		query        = "private-question"
	)
	bearer := rand.Text()
	principal := domain.Principal{ID: "principal-7", TenantID: "tenant-7"}
	secrets := []string{serviceToken, bearer, documentID, query, principal.ID, principal.TenantID}
	lost := fmt.Errorf("insert %v failed", secrets)

	t.Run("response and one warning", func(t *testing.T) {
		do := func(auditErr error) *httptest.ResponseRecorder {
			gate := RequireSubjectWithAudit([]string{serviceToken}, nil, nil,
				auditRecorderFunc(func(context.Context, domain.SecurityAuditEvent) error { return auditErr }),
				func(http.ResponseWriter, *http.Request) { t.Error("a request passed the gate") })
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/documents/"+documentID+"?q="+query, http.NoBody)
			req.Header.Set("X-Service-Token", serviceToken)
			req.Header.Set("Authorization", "Bearer "+bearer)
			rec := httptest.NewRecorder()
			gate(rec, req)
			return rec
		}
		logs := captureLog(t)
		recorded := do(nil)
		require.Empty(t, logEntries(t, logs), "a stored record needs no warning")
		unrecorded := do(lost)
		require.Equal(t, recorded.Code, unrecorded.Code)
		require.Equal(t, recorded.Header(), unrecorded.Header())
		require.Equal(t, recorded.Body.String(), unrecorded.Body.String())
		require.Equal(t, http.StatusServiceUnavailable, unrecorded.Code)
		require.JSONEq(t, authzUnavailableBody, unrecorded.Body.String())
		require.Len(t, logEntries(t, logs), 1)
	})

	t.Run("fields", func(t *testing.T) {
		logs := captureLog(t)
		recordSubjectAudit(logctx.WithRequestID(t.Context(), "request-7"),
			auditRecorderFunc(func(context.Context, domain.SecurityAuditEvent) error { return lost }),
			principal.TenantID, principal.ID, "deny", "credential_expired")
		for _, secret := range secrets {
			require.NotContains(t, logs.String(), secret)
		}
		entries := logEntries(t, logs)
		require.Len(t, entries, 1)
		delete(entries[0], "time")
		require.Equal(t, map[string]any{
			"level": "WARN", "msg": "record security audit event", "request_id": "request-7",
			"action": "subject_auth", "outcome": "deny", "reason": "credential_expired", "error": "operation failed",
		}, entries[0])
	})
}

func TestSubjectGateRecordsDenialsOfDepartedCallers(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var recorded []domain.SecurityAuditEvent
	auditor := auditRecorderFunc(func(ctx context.Context, event domain.SecurityAuditEvent) error {
		recorded = append(recorded, event)
		return ctx.Err()
	})
	logs := captureLog(t)
	recordSubjectAudit(ctx, auditor, "tenant-7", "principal-7", "deny", "credential_expired")
	require.Equal(t, []domain.SecurityAuditEvent{{
		TenantID: "tenant-7", PrincipalID: "principal-7",
		Action: "subject_auth", Outcome: "deny", Reason: "credential_expired",
	}}, recorded)
	require.Empty(t, logEntries(t, logs), "a caller that left must not end the audit write")
}
