package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Verification sends the query of a caller who may read only the sampled
// document, so a target that hides a document from its owner does not pass.
func TestVerificationSendsTheOwnersQuery(t *testing.T) {
	owned := newDoc("alpha", "report", "The archive opens at nine on weekdays.", "The reading room closes at noon.")
	open := newDoc("beta", "note", "Nobody was assigned this note.")
	f := newTaggedFixture(t, owned, open)
	tenant := uuid.NewString()
	assignDocTenant(t, f.pg, owned, tenant, uuid.NewString())
	var incarnation string
	require.NoError(t, f.pg.Pool.QueryRow(t.Context(), `SELECT incarnation::text FROM documents WHERE id=$1`, owned.ID).Scan(&incarnation))
	h := newHarness(t, f, "postgres")
	h.attestSource()
	require.Equal(t, true, h.stagePinecone("g2", "quarry-g2", sourceModel, 0)["complete"])

	hosted := pcstore.NewClientForIndex(h.stores.index("quarry-g2"), testConfig(), "")
	opts := defaultOptions()
	opts.Verify, opts.Generation, opts.SampleSize, opts.TopK, opts.ScopeDocuments, opts.MinRecall, opts.MaxP95 = true, "g2", 3, 5, 3, 1, time.Minute
	opts.AcceptUnprovenRecall = true // The fixture is too small for the recall.
	run := func(target vectorReader) verifyReport {
		t.Helper()
		v := &verifier{
			corpus: f.pg, ledger: f.pg, target: target, source: f.legacy, generation: "g2", taggedTarget: true,
			profile: testProfile(sourceModel), sourceProfile: testProfile(sourceModel), opts: opts, now: time.Now,
		}
		rep, err := v.run(t.Context())
		require.NoError(t, err)
		return rep
	}

	var scopes []*domain.AuthorizedScope
	query := func(hidden bool) scriptedReader {
		return scriptedReader{vectorReader: hosted, results: func(vector []float32, filter domain.VectorFilter) []domain.ScoredChunk {
			if filter.Authorized != nil {
				require.Equal(t, []string{owned.ID}, filter.DocumentIDs)
				require.Equal(t, owned.Collection, filter.Collection)
				scopes = append(scopes, filter.Authorized)
				if hidden {
					return nil
				}
			}
			hits, err := hosted.QueryFiltered(t.Context(), vector, opts.TopK, filter)
			require.NoError(t, err)
			return hits
		}}
	}
	rep := run(query(false))
	require.True(t, rep.Passed, "%v", rep.Failures)
	require.Equal(t, 3, rep.Sample.Queries)
	require.Equal(t, 2, rep.Sample.OwnerQueries, "one for each sampled chunk of the assigned document")
	require.Zero(t, rep.Sample.OwnerMisses)
	want := &domain.AuthorizedScope{TenantID: tenant, Incarnations: map[string]string{owned.ID: incarnation}}
	require.Equal(t, []*domain.AuthorizedScope{want, want}, scopes)

	rep = run(query(true))
	require.False(t, rep.Passed)
	require.EqualValues(t, 1, rep.Sample.MeanRecall, "the comparison with the current target does not notice")
	require.Equal(t, 2, rep.Sample.OwnerMisses)
	require.Len(t, rep.Failures, 1)
	require.Contains(t, rep.Failures[0], "2 of 2 queries with the access of the document's tenant found nothing")
}

// A record that queries with an owner's access refuse is a mismatch, also when
// the sample does not include it.
func TestVerificationRejectsARecordThatQueriesRefuse(t *testing.T) {
	doc := newDoc("alpha", "report", "The archive opens at nine on weekdays.")
	f := newTaggedFixture(t, doc)
	h := newHarness(t, f, "postgres")
	h.attestSource()
	h.stagePinecone("g2", "quarry-g2", sourceModel, 0)
	hosted := pcstore.NewClientForIndex(h.stores.index("quarry-g2"), testConfig(), "")
	opts := defaultOptions()
	opts.Verify, opts.Generation, opts.SampleSize, opts.TopK, opts.ScopeDocuments, opts.MinRecall, opts.MaxP95 = true, "g2", 1, 5, 1, 1, time.Minute
	opts.AcceptUnprovenRecall = true // The fixture is too small for the recall.
	for _, tag := range []string{"", domain.VectorRevisionKey, domain.VectorAttemptKey} {
		v := &verifier{
			corpus: f.pg, ledger: f.pg, source: f.legacy, generation: "g2", taggedTarget: true,
			profile: testProfile(sourceModel), sourceProfile: testProfile(sourceModel), opts: opts, now: time.Now,
			target: scriptedReader{vectorReader: hosted, records: func(ids []string) map[string]domain.Chunk {
				got, err := hosted.Fetch(t.Context(), ids)
				require.NoError(t, err)
				for _, chunk := range got {
					if tag != "" {
						chunk.Metadata[tag] = "unexpected"
					}
				}
				return got
			}},
		}
		rep, err := v.run(t.Context())
		require.NoError(t, err)
		require.Equal(t, tag == "", rep.Passed, "%q: %v", tag, rep.Failures)
		require.Equal(t, tag != "", strings.Contains(fmt.Sprint(rep.Failures), "1 records differ from PostgreSQL"), tag)
	}
}
