package main

import (
	"bytes"
	"context"
	"maps"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

const (
	currentIncarnation  = "00000000-0000-4000-8000-0000000000b1"
	replacedIncarnation = "00000000-0000-4000-8000-0000000000b2"
	publishedAttempt    = "00000000-0000-4000-8000-0000000000c1"
	earlierAttempt      = "00000000-0000-4000-8000-0000000000c2"
	activeManifest      = "00000000-0000-4000-8000-0000000000d1"
	otherManifest       = "00000000-0000-4000-8000-0000000000d2"
)

// addEveryKind stores one vector of storedID for each kind of tags. The first two are
// those that queries use.
func addEveryKind(idx *recheckIndex) {
	for _, vector := range []struct {
		id   string
		tags map[string]string
	}{
		{"published", map[string]string{domain.VectorRevisionKey: currentIncarnation, domain.VectorAttemptKey: publishedAttempt}},
		{"active manifest", map[string]string{"revision_id": activeManifest}},
		{"no tags", nil},
		{"stamp only", map[string]string{domain.VectorIncarnationKey: replacedIncarnation}},
		{"other manifest", map[string]string{"revision_id": otherManifest}},
		{"stamped manifest", map[string]string{"revision_id": otherManifest, domain.VectorIncarnationKey: replacedIncarnation}},
		{"earlier attempt", map[string]string{domain.VectorRevisionKey: currentIncarnation, domain.VectorAttemptKey: earlierAttempt}},
		{"no attempt", map[string]string{domain.VectorRevisionKey: currentIncarnation}},
		{"attempt only", map[string]string{domain.VectorAttemptKey: earlierAttempt}},
		{"replaced", map[string]string{domain.VectorRevisionKey: replacedIncarnation, domain.VectorAttemptKey: earlierAttempt}},
		{"replaced, no attempt", map[string]string{domain.VectorRevisionKey: replacedIncarnation}},
		{"empty revision", map[string]string{domain.VectorRevisionKey: "", domain.VectorAttemptKey: earlierAttempt}},
		{"invalid revision", map[string]string{domain.VectorRevisionKey: "unknown", domain.VectorAttemptKey: earlierAttempt}},
		{"zero revision", map[string]string{domain.VectorRevisionKey: "00000000-0000-0000-0000-000000000000"}},
		{"current revision in capitals", map[string]string{domain.VectorRevisionKey: strings.ToUpper(currentIncarnation)}},
	} {
		tags := map[string]string{"doc_id": storedID}
		maps.Copy(tags, vector.tags)
		idx.add(vector.id, tags)
	}
}

func TestReconcileSelectsVectorsOfAReplacedDocument(t *testing.T) {
	pg := completedAttempt(t, currentIncarnation, publishedAttempt)
	lookup := func(ctx context.Context, ids []string) (map[string]documentState, error) {
		return lookupDocuments(ctx, pg, ids)
	}
	every := &recheckIndex{}
	addEveryKind(every)
	replaced := []string{"replaced", "replaced, no attempt"}
	const usual = `UPDATE documents SET status = 'completed', scoped_vectors = TRUE, vector_attempt = '` + publishedAttempt + `', vector_mutation_pending = FALSE`
	for _, tc := range []struct {
		name, change string
		want         []string
	}{
		{"completed", ``, append([]string{"earlier attempt"}, replaced...)},
		{"completed without tagged vectors", `UPDATE documents SET scoped_vectors = FALSE, vector_attempt = NULL`, replaced},
		{"completed with an unknown attempt", `UPDATE documents SET vector_attempt = NULL`, replaced},
		{"pending vector change", `UPDATE documents SET vector_mutation_pending = TRUE`, nil},
		{"processing", `UPDATE documents SET status = 'processing'`, nil},
		{"deleting", `UPDATE documents SET status = 'deleting'`, nil},
		{"failed", `UPDATE documents SET status = 'failed'`, vectorIDs(every.refs)},
		{"completed with a job", `INSERT INTO ingest_jobs(document_id) SELECT id FROM documents`, nil},
		{"failed with a job", `UPDATE documents SET status = 'failed'`, nil},
		{"completed with an active manifest", `WITH ended AS (DELETE FROM ingest_jobs), manifest AS (
			INSERT INTO hosted_vector_manifests(revision_id, document_id, incarnation, attempt, id_prefix, vector_ids, chunk_ids, state)
			SELECT '` + activeManifest + `', id, incarnation, 1, 'prefix', ARRAY['active manifest'], ARRAY[]::uuid[], 'active' FROM documents)
			INSERT INTO hosted_vector_revisions(document_id, incarnation, active_revision_id)
			SELECT id, incarnation, '` + activeManifest + `' FROM documents`,
			append([]string{"other manifest", "stamped manifest", "earlier attempt"}, replaced...)},
	} {
		// The cases run in order, because a job and a manifest stay for the next one.
		t.Run(tc.name, func(t *testing.T) {
			_, err := pg.Pool.Exec(t.Context(), usual)
			require.NoError(t, err)
			_, err = pg.Pool.Exec(t.Context(), tc.change)
			require.NoError(t, err)
			idx := &recheckIndex{}
			addEveryKind(idx)
			result, err := reconcile(t.Context(), idx, nil, idx.deleteNamespace, lookup, withoutPause, options{Limit: 100, Page: 10}, &bytes.Buffer{})
			require.NoError(t, err)
			require.Equal(t, len(tc.want), result.OrphanVectors)
			require.Empty(t, idx.deleted)
			_, err = reconcile(t.Context(), idx, nil, idx.deleteNamespace, lookup, withoutPause, options{Apply: true, Limit: 100, Page: 10}, &bytes.Buffer{})
			require.NoError(t, err)
			require.Equal(t, tc.want, idx.deleted)
		})
	}
}

// A replaced vector gets the same check directly before its deletion as every other one.
func TestReconcileChecksReplacedVectorsBeforeDeletingThem(t *testing.T) {
	completed := documentState{Status: "completed", PublishedIncarnation: currentIncarnation}
	for name, later := range map[string]documentState{
		"unchanged":             completed,
		"job":                   {Status: "completed", HasJob: true, PublishedIncarnation: currentIncarnation},
		"pending vector change": {Status: "completed"},
		"same incarnation":      {Status: "completed", PublishedIncarnation: replacedIncarnation},
	} {
		t.Run(name, func(t *testing.T) {
			state, paused := completed, false
			idx := &recheckIndex{}
			idx.add("replaced", map[string]string{"doc_id": storedID, domain.VectorRevisionKey: replacedIncarnation, domain.VectorAttemptKey: earlierAttempt})
			idx.onDelete = func() { require.True(t, paused, "uploads must wait during the deletion") }
			lookup := func(context.Context, []string) (map[string]documentState, error) {
				return map[string]documentState{storedID: state}, nil
			}
			pause := func(ctx context.Context, work func(context.Context) error) error {
				state, paused = later, true
				defer func() { paused = false }()
				return work(ctx)
			}
			result, err := reconcile(t.Context(), idx, nil, idx.deleteNamespace, lookup, pause, options{Apply: true, Limit: 10, Page: 10}, &bytes.Buffer{})
			require.NoError(t, err)
			require.Equal(t, 1, result.OrphanVectors)
			if name == "unchanged" {
				require.Equal(t, []string{"replaced"}, idx.deleted)
				require.Zero(t, result.SkippedVectors)
			} else {
				require.Empty(t, idx.deleted)
				require.Equal(t, 1, result.SkippedVectors)
			}
		})
	}
}
