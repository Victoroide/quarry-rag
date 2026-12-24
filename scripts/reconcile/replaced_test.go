package main

import (
	"bytes"
	"context"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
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
		return lookupDocuments(ctx, pg, ids, true)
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
		{"running vector change", `UPDATE documents SET vector_mutation_pending = TRUE, vector_mutation_until = clock_timestamp() + interval '1 minute'`, nil},
		{"interrupted vector change", `UPDATE documents SET vector_mutation_pending = TRUE, vector_mutation_until = clock_timestamp()`,
			append([]string{"earlier attempt"}, replaced...)},
		{"processing", `UPDATE documents SET status = 'processing'`, nil},
		{"processing after an interrupted request", `UPDATE documents SET status = 'processing', vector_mutation_pending = TRUE, vector_mutation_until = clock_timestamp()`, nil},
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

// TestReconcileWaitsForAPublication holds back the commit of a vector change until its claim has ended. The vectors of
// the change look abandoned until then, and they are the published ones afterwards.
func TestReconcileWaitsForAPublication(t *testing.T) {
	pg := completedAttempt(t, currentIncarnation, publishedAttempt)
	ctx := t.Context()
	const next = "00000000-0000-4000-8000-0000000000e1"
	_, err := pg.Pool.Exec(ctx, `UPDATE documents SET vector_mutation_pending = TRUE, vector_mutation_claim = '`+next+`', vector_mutation_until = clock_timestamp()`)
	require.NoError(t, err)
	change, err := pg.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = change.Rollback(context.WithoutCancel(ctx)) }()
	_, err = change.Exec(ctx, `UPDATE documents SET vector_attempt = '`+next+`', vector_mutation_until = clock_timestamp() + interval '1 minute'`)
	require.NoError(t, err)

	idx := &recheckIndex{}
	idx.add("new", map[string]string{"doc_id": storedID, domain.VectorRevisionKey: currentIncarnation, domain.VectorAttemptKey: next})
	opts := options{Apply: true, Limit: 100, Page: 10}
	done := make(chan error, 1)
	go func() {
		_, runErr := reconcile(ctx, idx, nil, idx.deleteNamespace, lookupFor(pg, opts), withoutPause, opts, &bytes.Buffer{})
		done <- runErr
	}()
	require.Eventually(t, func() bool {
		var waiting bool
		queryErr := pg.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting)
		return waiting || queryErr != nil || len(done) > 0
	}, 4*time.Second, 5*time.Millisecond)
	require.NoError(t, change.Commit(ctx))
	require.NoError(t, <-done)
	require.Empty(t, idx.deleted, "the vectors are the published ones")
}

// TestLookupNeedsOneConnection reads with the smallest pool, in which a read inside of another one waits for itself.
func TestLookupNeedsOneConnection(t *testing.T) {
	pg := completedAttempt(t, currentIncarnation, publishedAttempt)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	lookup := func(settle bool) map[string]documentState {
		one, err := pgstore.NewClient(ctx, pg.Pool.Config().ConnString(), func(cfg *pgxpool.Config) { cfg.MaxConns = 1 })
		require.NoError(t, err)
		defer func() { require.NoError(t, one.Close(context.WithoutCancel(ctx))) }()
		states, err := lookupDocuments(ctx, one, []string{storedID}, settle)
		require.NoError(t, err)
		return states
	}
	_, err := pg.Pool.Exec(ctx, `UPDATE documents SET vector_mutation_pending = TRUE, vector_mutation_until = clock_timestamp()`)
	require.NoError(t, err)
	want := documentState{Status: "completed", PublishedIncarnation: currentIncarnation, PublishedAttempt: publishedAttempt}
	require.Equal(t, want, lookup(false)[storedID])
	require.Equal(t, want, lookup(true)[storedID])

	_, err = pg.Pool.Exec(ctx, `ALTER TABLE hosted_vector_revisions RENAME TO moved_revisions`)
	require.NoError(t, err)
	require.Equal(t, documentState{Status: "completed"}, lookup(true)[storedID], "a database that predates the table")
}

// publishBetween publishes a revision after the documents are read and before the revisions in work are.
type publishBetween struct{ publish func() }

func (p *publishBetween) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if p.publish != nil && strings.Contains(data.SQL, "FROM hosted_vector_manifests") {
		publish := p.publish
		p.publish = nil
		publish()
	}
	return ctx
}

func (*publishBetween) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestReconcileKeepsARevisionThatIsPublishedMeanwhile(t *testing.T) {
	pg := completedAttempt(t, currentIncarnation, publishedAttempt)
	ctx := t.Context()
	run := func(statement string) {
		t.Helper()
		_, err := pg.Pool.Exec(ctx, statement)
		require.NoError(t, err)
	}
	run(`UPDATE documents SET scoped_vectors = FALSE, vector_attempt = NULL`)
	run(`INSERT INTO hosted_vector_manifests(revision_id, document_id, incarnation, attempt, id_prefix, vector_ids, chunk_ids, state)
		SELECT revision::uuid, id, incarnation, 1, 'prefix', ARRAY[]::text[], ARRAY[]::uuid[], state
		FROM documents, (VALUES ('` + activeManifest + `', 'active'), ('` + otherManifest + `', 'writing')) m(revision, state)`)
	run(`INSERT INTO hosted_vector_revisions(document_id, incarnation, active_revision_id) SELECT id, incarnation, '` + activeManifest + `' FROM documents`)
	between := &publishBetween{publish: func() {
		run(`UPDATE hosted_vector_manifests SET state = 'retired', retired_at = now() WHERE state = 'active';
			INSERT INTO hosted_vector_cleanups(revision_id, document_id, incarnation, id_prefix, vector_ids)
				SELECT revision_id, document_id, incarnation, id_prefix, vector_ids FROM hosted_vector_manifests WHERE state = 'retired';
			UPDATE hosted_vector_manifests SET state = 'active' WHERE state = 'writing';
			UPDATE hosted_vector_revisions SET active_revision_id = '` + otherManifest + `'`)
	}}
	reader, err := pgstore.NewClient(ctx, pg.Pool.Config().ConnString(), pgstore.WithQueryTracer(between))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close(context.WithoutCancel(ctx))) })

	idx := &recheckIndex{}
	idx.add("new", map[string]string{"doc_id": storedID, "revision_id": otherManifest})
	lookup := func(ctx context.Context, ids []string) (map[string]documentState, error) {
		return lookupDocuments(ctx, reader, ids, true)
	}
	refs := []vectorRef{{ID: "new", DocID: storedID, RevisionID: otherManifest}}
	orphans, err := currentOrphans(ctx, lookup, refs, 10)
	require.NoError(t, err)
	require.Nil(t, between.publish, "the revision was published between the reads")
	require.Empty(t, orphans)
	orphans, err = currentOrphans(ctx, lookup, refs, 10)
	require.NoError(t, err)
	require.Empty(t, orphans)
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
