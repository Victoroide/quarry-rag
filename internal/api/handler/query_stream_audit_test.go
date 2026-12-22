package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

const evidenceQuery = `{"query":"What do the archive documents say?","mode":"global","answer_mode":"evidence"}`

// auditPair is the outcome and reason of one audit record.
type auditPair struct{ outcome, reason string }

var allowed = auditPair{"allow", "authorized"}

func (a *auditMock) pairs() []auditPair {
	a.mu.Lock()
	defer a.mu.Unlock()
	pairs := make([]auditPair, 0, len(a.events))
	for _, event := range a.events {
		pairs = append(pairs, auditPair{event.Outcome, event.Reason})
	}
	return pairs
}

// requireStreamEnd checks that a started stream ends with one error event.
func requireStreamEnd(t *testing.T, rec *httptest.ResponseRecorder, kind, message string) {
	t.Helper()
	require.Equal(t, http.StatusOK, rec.Code)
	events := recordedEvents(t, rec.Body.String())
	require.Len(t, events, 2, rec.Body.String())
	require.Equal(t, "context", events[0].name)
	require.Equal(t, "error", events[1].name)
	require.JSONEq(t, `"`+kind+`"`, string(events[1].data["error"]))
	require.JSONEq(t, `"`+message+`"`, string(events[1].data["message"]))
}

// An evidence stream checks the principal's state before the context frame and
// before the done frame.
func TestQueryStreamRecordsARefusalOnce(t *testing.T) {
	for _, tc := range []struct {
		name, kind, message string
		refuse              func(*grantWorld)
		audit               auditPair
	}{
		{"grant removed", forbiddenKind, forbiddenMessage, func(w *grantWorld) { w.revoke(userA1, docShared) }, auditPair{"deny", "scope_changed"}},
		{"principal disabled", forbiddenKind, forbiddenMessage, func(w *grantWorld) { w.disable(userA1) }, auditPair{"deny", "scope_changed"}},
		{"authorization data unavailable", "unavailable", "authorization unavailable", func(w *grantWorld) { w.stateErr = errDatabase }, auditPair{"error", "authorization_unavailable"}},
	} {
		for frame, name := range []string{"context", "done"} {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				audit := &auditMock{}
				rig := newGrantRigWith(t, domain.GrantScopeRelation, nil, nil, nil, WithQueryAudit(audit))
				rig.w.onCheck = func(kind string, n int) {
					if kind == "state" && n == frame+1 {
						tc.refuse(rig.w)
					}
				}
				rec := rig.serve(t, userA1, evidenceQuery, acceptSSE)
				if name == "done" {
					requireStreamEnd(t, rec, tc.kind, tc.message)
				} else {
					requireErrorBody(t, rec.Body.String(), tc.kind, tc.message)
				}
				require.Equal(t, []auditPair{allowed, tc.audit}, audit.pairs())
			})
		}
	}
}
