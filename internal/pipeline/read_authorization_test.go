package pipeline

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/subjectauth"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type stateAuthority struct {
	domain.ReadAuthority
	state domain.ReadState
	err   error
	calls int
	onRun func()
}

func (a *stateAuthority) ReadState(context.Context, domain.Principal) (domain.ReadState, error) {
	a.calls++
	if a.onRun != nil {
		a.onRun()
	}
	return a.state, a.err
}

func authorizationAt(now *time.Time, expires time.Time, authority domain.ReadAuthority, revision int64) *ReadAuthorization {
	a := NewReadAuthorization(domain.Principal{ID: "principal", TenantID: "tenant"}, expires, authority, domain.AuthorizedScope{TenantID: "tenant", PrincipalID: "principal"}, revision)
	a.Now = func() time.Time { return *now }
	return a
}

func TestReadAuthorizationBoundsEveryDisclosureByTheExactExpiry(t *testing.T) {
	expires := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		name string
		now  time.Time
		zero bool
		want error
	}{
		{"a second before", expires.Add(-time.Second), false, nil},
		{"a nanosecond before", expires.Add(-time.Nanosecond), false, nil},
		{"at expiry", expires, false, ErrCredentialExpired},
		{"after expiry", expires.Add(time.Nanosecond), false, ErrCredentialExpired},
		{"unset expiry", expires.Add(-time.Hour), true, ErrCredentialExpired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := tc.now
			deadline := expires
			if tc.zero {
				deadline = time.Time{}
			}
			authority := &stateAuthority{state: domain.ReadState{Active: true, Revision: 3}}
			err := authorizationAt(&now, deadline, authority, 3).Check(t.Context())
			if tc.want == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tc.want)
			require.Zero(t, authority.calls, "an expired credential reads nothing")
		})
	}
}

func TestReadAuthorizationCredentialCanExpireWhileTheDatabaseAnswers(t *testing.T) {
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	expires := now.Add(time.Second)
	authority := &stateAuthority{state: domain.ReadState{Active: true, Revision: 1}, onRun: func() { now = expires }}
	require.ErrorIs(t, authorizationAt(&now, expires, authority, 1).Check(t.Context()), ErrCredentialExpired)
}

func TestReadAuthorizationClassifiesStateFailures(t *testing.T) {
	now := time.Now()
	expires := now.Add(time.Hour)
	dbErr := errors.New("connection refused")
	for _, tc := range []struct {
		name      string
		authority *stateAuthority
		trust     func() error
		revision  int64
		want      error
	}{
		{"inactive principal", &stateAuthority{state: domain.ReadState{Revision: 5}}, nil, 5, ErrReadAuthorityChanged},
		{"database failure", &stateAuthority{err: dbErr}, nil, 5, ErrAuthorizationUnavailable},
		{"lagging replica", &stateAuthority{state: domain.ReadState{Active: true, Revision: 4}}, nil, 5, ErrAuthorizationUnavailable},
		{"newer revision is acceptable", &stateAuthority{state: domain.ReadState{Active: true, Revision: 6}}, nil, 5, nil},
		{"trust data unavailable", &stateAuthority{state: domain.ReadState{Active: true, Revision: 5}}, func() error { return subjectauth.ErrAuthorityUnavailable }, 5, ErrAuthorizationUnavailable},
		{"signing key no longer trusted", &stateAuthority{state: domain.ReadState{Active: true, Revision: 5}}, func() error { return subjectauth.ErrInvalidCredential }, 5, ErrCredentialExpired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := authorizationAt(&now, expires, tc.authority, tc.revision)
			a.RecheckTrust = tc.trust
			err := a.Check(t.Context())
			if tc.want == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.want)
			}
			if errors.Is(tc.want, ErrAuthorizationUnavailable) && tc.authority.err != nil {
				require.ErrorIs(t, err, dbErr)
			}
		})
	}
}

func TestReadAuthorizationNeverMovesItsRevisionBackward(t *testing.T) {
	now := time.Now()
	authority := &stateAuthority{state: domain.ReadState{Active: true, Revision: 9}}
	a := authorizationAt(&now, now.Add(time.Hour), authority, 5)
	require.NoError(t, a.Check(t.Context()))
	authority.state.Revision = 8
	require.ErrorIs(t, a.Check(t.Context()), ErrAuthorizationUnavailable, "an older read after a newer one is a lagging replica")
	authority.state.Revision = 9
	require.NoError(t, a.Check(t.Context()))
}

func TestReadAuthorizationReportsCancellationWithoutNamingAnOutcome(t *testing.T) {
	now := time.Now()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	authority := &stateAuthority{state: domain.ReadState{Active: true}}
	require.ErrorIs(t, authorizationAt(&now, now.Add(time.Hour), authority, 0).Check(ctx), context.Canceled)
	require.Zero(t, authority.calls)
	canceling := &stateAuthority{err: context.Canceled}
	ctx, cancel = context.WithCancel(t.Context())
	canceling.onRun = cancel
	require.ErrorIs(t, authorizationAt(&now, now.Add(time.Hour), canceling, 0).Check(ctx), context.Canceled)
}

type scriptedChecks struct {
	err error
}

func (c scriptedChecks) VisibleEvidence(context.Context, []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
	return nil, c.err
}

func (c scriptedChecks) VisibleEvidenceWithPreviews(context.Context, []domain.ScoredChunk, []string) ([]domain.ScoredChunk, map[string]string, error) {
	return nil, nil, c.err
}

func (c scriptedChecks) VisibleDocumentIDs(context.Context, []string) (map[string]struct{}, error) {
	return nil, c.err
}

func (c scriptedChecks) DocumentPreviews(context.Context, []string) (map[string]string, error) {
	return nil, c.err
}

func TestFailClosedChecksTurnStorageFailuresIntoUnavailableAuthority(t *testing.T) {
	dbErr := errors.New("connection refused")
	inner := scriptedChecks{err: dbErr}
	checks := FailClosedChecks(domain.SubjectEvidence{Visibility: inner, Documents: inner, Previews: inner})
	_, err := checks.Visibility.VisibleEvidence(t.Context(), nil)
	require.ErrorIs(t, err, ErrAuthorizationUnavailable)
	require.ErrorIs(t, err, dbErr)
	_, _, err = checks.Visibility.VisibleEvidenceWithPreviews(t.Context(), nil, nil)
	require.ErrorIs(t, err, ErrAuthorizationUnavailable)
	_, err = checks.Documents.VisibleDocumentIDs(t.Context(), nil)
	require.ErrorIs(t, err, ErrAuthorizationUnavailable)
	_, err = checks.Previews.DocumentPreviews(t.Context(), nil)
	require.ErrorIs(t, err, ErrAuthorizationUnavailable)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = checks.Previews.DocumentPreviews(canceled, nil)
	require.NotErrorIs(t, err, ErrAuthorizationUnavailable, "a canceled request is not a failed authority")

	ok := FailClosedChecks(domain.SubjectEvidence{Visibility: scriptedChecks{}, Documents: scriptedChecks{}, Previews: scriptedChecks{}})
	_, err = ok.Visibility.VisibleEvidence(t.Context(), nil)
	require.NoError(t, err)
	observer, isObserver := ok.Visibility.(domain.EvidenceSnapshotObserver)
	require.True(t, isObserver)
	snapshot, err := observer.ObserveEvidenceSnapshot(t.Context())
	require.NoError(t, err)
	require.Empty(t, snapshot, "a store without historical lifetimes has nothing to observe")
}

func TestFailClosedSnapshotObservationPreservesCancellation(t *testing.T) {
	dbErr := errors.New("snapshot unavailable")
	for _, tc := range []struct {
		name     string
		snapshot string
		err      error
	}{
		{name: "success", snapshot: "10:10:"},
		{name: "query failure", err: dbErr},
		{name: "cancellation", err: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inner := snapshotVisibility{observe: func(context.Context) (string, error) {
				return tc.snapshot, tc.err
			}}
			checks := FailClosedChecks(domain.SubjectEvidence{Visibility: inner})
			observer, ok := checks.Visibility.(domain.EvidenceSnapshotObserver)
			require.True(t, ok)
			got, err := observer.ObserveEvidenceSnapshot(t.Context())
			require.Equal(t, tc.snapshot, got)
			require.ErrorIs(t, err, tc.err)
			if errors.Is(tc.err, dbErr) {
				require.ErrorIs(t, err, ErrAuthorizationUnavailable)
			} else {
				require.NotErrorIs(t, err, ErrAuthorizationUnavailable)
			}
		})
	}
}

func TestAuthorizedHitsMustAgreeWithTheScope(t *testing.T) {
	scope := &domain.AuthorizedScope{TenantID: "00000000-0000-4000-8000-0000000000a0"}
	hit := func(doc, tenant, revision string) domain.ScoredChunk {
		metadata := map[string]any{}
		if tenant != "" {
			metadata[domain.VectorTenantKey] = tenant
		}
		if revision != "" {
			metadata[domain.VectorRevisionKey] = revision
		}
		return domain.ScoredChunk{Chunk: domain.Chunk{ID: domain.ChunkID(doc + tenant + revision), DocumentID: domain.DocumentID(doc), Metadata: metadata}}
	}
	const doc, other = "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"
	hits := []domain.ScoredChunk{
		hit(doc, scope.TenantID, "inc"), hit(doc, "00000000-0000-4000-8000-0000000000b0", "inc"), hit(doc, scope.TenantID, "stale"),
		hit(other, scope.TenantID, "inc"), hit(doc, "", "inc"), hit(doc, "", ""),
	}
	manifest := hit(doc, scope.TenantID, "")
	manifest.Chunk.RevisionID = "hosted-revision"
	foreignManifest := hit(doc, "another-tenant", "")
	foreignManifest.Chunk.RevisionID = manifest.Chunk.RevisionID
	unlistedManifest := hit(other, scope.TenantID, "")
	unlistedManifest.Chunk.RevisionID = manifest.Chunk.RevisionID
	unlabeledManifest := hit(doc, "", "")
	unlabeledManifest.Chunk.RevisionID = manifest.Chunk.RevisionID
	contradictory := hit(doc, scope.TenantID, "inc")
	contradictory.Chunk.RevisionID = manifest.Chunk.RevisionID
	contradictoryAttempt := hit(doc, scope.TenantID, "")
	contradictoryAttempt.Chunk.RevisionID = manifest.Chunk.RevisionID
	contradictoryAttempt.Chunk.Metadata[domain.VectorAttemptKey] = "attempt"
	// Relation stores carry no membership: only a contradicting tenant label rejects a hit.
	require.Len(t, filterAuthorizedHits(scope, hits), 5)
	scope.Incarnations = map[string]string{doc: "inc"}
	hits = append(hits, manifest, foreignManifest, unlistedManifest, unlabeledManifest, contradictory, contradictoryAttempt)
	kept := filterAuthorizedHits(scope, hits)
	require.Equal(t, []domain.ScoredChunk{hits[0], manifest}, kept)
}

func TestManifestEvidenceUsesPublicationIdentityWithoutAnUntaggedObservation(t *testing.T) {
	const doc = "00000000-0000-4000-8000-000000000001"
	manifest := domain.ScoredChunk{Chunk: domain.Chunk{DocumentID: doc, RevisionID: "hosted-revision"}}
	historical := domain.ScoredChunk{Chunk: domain.Chunk{DocumentID: doc}}
	tagged := domain.ScoredChunk{Chunk: domain.Chunk{DocumentID: doc, Metadata: map[string]any{domain.VectorRevisionKey: "inc"}}}
	contradictory := manifest
	contradictory.Chunk.Metadata = tagged.Chunk.Metadata
	malformed := domain.ScoredChunk{Chunk: domain.Chunk{DocumentID: "invalid-uuid"}}
	const snapshot = "10:11:10"
	qc := QueryContext{untaggedSnapshot: snapshot}
	hits := []domain.ScoredChunk{manifest, historical, tagged, contradictory, malformed}
	historical.ObservedSnapshot = snapshot
	require.Equal(t, []domain.ScoredChunk{manifest, historical, tagged}, qc.matchObservedEvidence(hits))
}

func TestFilterAuthorizedHitsManifestIncarnation(t *testing.T) {
	doc, other := uuid.NewString(), uuid.NewString()
	claim, otherClaim := uuid.NewString(), uuid.NewString()
	scope := &domain.AuthorizedScope{
		TenantID: uuid.NewString(), Incarnations: map[string]string{doc: claim, other: otherClaim},
	}
	manifest := func(stamp string) domain.ScoredChunk {
		return domain.ScoredChunk{Chunk: domain.Chunk{
			DocumentID: domain.DocumentID(doc), RevisionID: uuid.NewString(), VectorIncarnation: stamp,
			Metadata: map[string]any{domain.VectorTenantKey: scope.TenantID},
		}}
	}
	current, historical := manifest(claim), manifest("")
	mismatched := manifest(otherClaim)
	conflicting := manifest(claim)
	conflicting.Chunk.Metadata[domain.VectorRevisionKey] = claim
	hits := []domain.ScoredChunk{mismatched, historical, current, conflicting}
	require.Equal(t, []domain.ScoredChunk{historical, current}, filterAuthorizedHits(scope, hits))
	// A relational scope defers verification of the stamp to SQL.
	scope.Incarnations = nil
	require.Equal(t, hits, filterAuthorizedHits(scope, hits))
}

func TestFilterAuthorizedHitsStampedRecord(t *testing.T) {
	doc, other, unlisted := uuid.NewString(), uuid.NewString(), uuid.NewString()
	incarnation, otherIncarnation := uuid.NewString(), uuid.NewString()
	scope := &domain.AuthorizedScope{
		TenantID: uuid.NewString(), Incarnations: map[string]string{doc: incarnation, other: otherIncarnation},
	}
	stamped := func(document, stamp string, metadata map[string]any) domain.ScoredChunk {
		labels := map[string]any{domain.VectorTenantKey: scope.TenantID}
		maps.Copy(labels, metadata)
		return domain.ScoredChunk{Chunk: domain.Chunk{DocumentID: domain.DocumentID(document), VectorIncarnation: stamp, Metadata: labels}}
	}
	moved := stamped(doc, incarnation, nil)
	hits := []domain.ScoredChunk{
		stamped(doc, incarnation, map[string]any{domain.VectorTenantKey: uuid.NewString()}),
		stamped(doc, incarnation, map[string]any{domain.VectorTenantKey: ""}),
		stamped(doc, otherIncarnation, nil),
		stamped(doc, uuid.NewString(), nil),
		stamped(doc, "", nil),
		stamped(unlisted, incarnation, nil),
		moved,
		stamped(doc, incarnation, map[string]any{domain.VectorRevisionKey: ""}),
		stamped(doc, incarnation, map[string]any{domain.VectorRevisionKey: otherIncarnation}),
		stamped(doc, incarnation, map[string]any{domain.VectorAttemptKey: "attempt"}),
		stamped(doc, incarnation, map[string]any{domain.VectorAttemptKey: ""}),
	}
	require.Equal(t, []domain.ScoredChunk{moved}, filterAuthorizedHits(scope, hits))
}

func TestStrictEvidenceRechecksManifestRevisionWithinScope(t *testing.T) {
	const doc = "00000000-0000-4000-8000-000000000001"
	now := time.Now()
	authority := &stateAuthority{state: domain.ReadState{Active: true, Revision: 1}}
	auth := authorizationAt(&now, now.Add(time.Hour), authority, 1)
	auth.Scope.Incarnations = map[string]string{doc: "inc"}
	hits := []domain.ScoredChunk{{Chunk: domain.Chunk{
		ID: "chunk", DocumentID: doc, Text: "current text", RevisionID: "hosted-revision",
		Metadata: map[string]any{domain.VectorTenantKey: auth.Scope.TenantID},
	}}}
	active := true
	visibility := currentChunks{check: func(got []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
		require.Equal(t, hits, got)
		if active {
			return got, nil
		}
		return nil, nil
	}}
	qc := QueryContext{Authorization: auth, EvidenceVisibility: visibility, RetrievedChunks: hits}
	require.NoError(t, qc.checkStrictEvidence(t.Context(), hits))
	active = false
	require.ErrorIs(t, qc.checkStrictEvidence(t.Context(), hits), ErrReadAuthorityChanged)
}

func TestVectorFilterCarriesTheAuthorizedScopeOnlyUnderAuthorization(t *testing.T) {
	qc := &QueryContext{Collection: "archive", AllowedDocumentIDs: []string{"doc"}}
	require.Nil(t, qc.vectorFilter().Authorized)
	now := time.Now()
	qc.Authorization = authorizationAt(&now, now.Add(time.Hour), &stateAuthority{}, 0)
	qc.Authorization.Scope.Incarnations = map[string]string{"doc": "inc"}
	filter := qc.vectorFilter()
	require.Equal(t, "tenant", filter.Authorized.TenantID)
	require.Equal(t, map[string]string{"doc": "inc"}, filter.Authorized.Incarnations)
	require.True(t, qc.checksCurrentEvidence(), "authorization alone requires current-evidence checks")
}

func TestEvidenceScopeCheckBoundsAResponseWithoutEvidence(t *testing.T) {
	now := time.Now()
	authority := &stateAuthority{state: domain.ReadState{Active: true, Revision: 1}}
	qc := &QueryContext{Authorization: authorizationAt(&now, now.Add(time.Hour), authority, 1)}
	require.NoError(t, qc.CheckEvidenceScope(t.Context()))
	require.Equal(t, 1, authority.calls, "a no-evidence response still checks the principal")
	authority.state.Active = false
	require.ErrorIs(t, qc.CheckEvidenceScope(t.Context()), ErrReadAuthorityChanged)

	service := &QueryContext{}
	require.NoError(t, service.CheckEvidenceScope(t.Context()))
	require.Equal(t, 2, authority.calls, "service mode reads no authority")
}

func TestAuthorizedEvidenceFailuresNameTheirConsequence(t *testing.T) {
	now := time.Now()
	qc := &QueryContext{Authorization: authorizationAt(&now, now.Add(time.Hour), &stateAuthority{}, 0)}
	dbErr := errors.New("boom")
	require.ErrorIs(t, qc.authorizeEvidenceError(t.Context(), ErrEvidenceScopeChanged), ErrReadAuthorityChanged)
	require.ErrorIs(t, qc.authorizeEvidenceError(t.Context(), errExcerptNotRetrieved), ErrReadAuthorityChanged,
		"a verified principal gets the same denial for every failed evidence check")
	require.ErrorIs(t, qc.authorizeEvidenceError(t.Context(), dbErr), ErrAuthorizationUnavailable)
	require.ErrorIs(t, qc.authorizeEvidenceError(t.Context(), context.DeadlineExceeded), context.DeadlineExceeded)
	require.NoError(t, qc.authorizeEvidenceError(t.Context(), nil))
	service := &QueryContext{}
	require.ErrorIs(t, service.authorizeEvidenceError(t.Context(), ErrEvidenceScopeChanged), ErrEvidenceScopeChanged,
		"service mode keeps its existing error")
}

// A synthesis excerpt that was never retrieved is not a document that changed,
// so the service does not ask the caller to retry. A document that changed is.
func TestSynthesisEvidenceNamesWhatWentWrong(t *testing.T) {
	retrieved := domain.ScoredChunk{Chunk: domain.Chunk{ID: "a", DocumentID: "doc", Text: "Alpha."}}
	stranger := domain.ScoredChunk{Chunk: domain.Chunk{ID: "b", DocumentID: "doc", Text: "Beta."}}
	changed := retrieved
	changed.Chunk.Text = "Alpha, edited."
	qc := &QueryContext{
		RetrievedChunks: []domain.ScoredChunk{retrieved},
		EvidenceVisibility: currentChunks{check: func([]domain.ScoredChunk) ([]domain.ScoredChunk, error) {
			return []domain.ScoredChunk{changed}, nil
		}},
	}
	err := qc.checkSynthesisEvidence(t.Context(), []domain.ScoredChunk{stranger})
	require.ErrorIs(t, err, errExcerptNotRetrieved)
	require.NotErrorIs(t, err, ErrEvidenceScopeChanged)
	require.ErrorIs(t, qc.checkSynthesisEvidence(t.Context(), []domain.ScoredChunk{retrieved}), ErrEvidenceScopeChanged)

	qc.AllowedDocumentIDs = []string{"another"}
	for name, err := range map[string]error{
		"release": qc.CheckEvidenceScope(t.Context()), "synthesis": qc.checkSynthesisEvidence(t.Context(), []domain.ScoredChunk{retrieved}),
	} {
		require.ErrorIs(t, err, errEvidenceOutsideScope, name)
		require.NotErrorIs(t, err, ErrEvidenceScopeChanged, name)
		verified := &QueryContext{Authorization: &ReadAuthorization{}}
		require.ErrorIs(t, verified.authorizeEvidenceError(t.Context(), err), ErrReadAuthorityChanged, name)
	}
}
