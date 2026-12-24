package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestConnectionShareIsAPartOfThePool(t *testing.T) {
	for _, tc := range []struct {
		poolMax, part int32
		want          int
	}{{1, 2, 1}, {2, 2, 1}, {3, 2, 1}, {16, 2, 8}, {4, 8, 1}, {16, 8, 2}} {
		require.Equal(t, tc.want, cap(newConnectionShare(tc.poolMax, tc.part)), tc)
	}
}

func TestConnectionShareWaitsUntilAPlaceIsFree(t *testing.T) {
	share := newConnectionShare(2, 2)
	require.True(t, share.tryTake())
	require.False(t, share.tryTake())
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, share.take(ended), context.Canceled)
	waited := make(chan error, 1)
	go func() { waited <- share.take(t.Context()) }()
	select {
	case err := <-waited:
		t.Fatal("a second caller got the only place", err)
	case <-time.After(50 * time.Millisecond):
	}
	share.giveBack()
	require.NoError(t, <-waited)
	share.giveBack()
	require.Empty(t, share)
}

func TestConnectionShareWithoutALimit(t *testing.T) {
	var share connectionShare
	require.True(t, share.tryTake())
	require.NoError(t, share.take(t.Context()))
	share.giveBack()
}

func TestBroadSearchWaitsWithoutAConnection(t *testing.T) {
	c, _ := vectorDatabase(t, func(cfg *pgxpool.Config) { cfg.MaxConns = 5 })
	broad, small, outside := uuid.NewString(), uuid.NewString(), uuid.NewString()
	seedCompletedDocument(t, c, broad, "report", "team")
	seedCompletedDocument(t, c, small, "report", "")
	seedCompletedDocument(t, c, outside, "report", "") // Without it the collection would cover the store.
	for _, statement := range []string{
		`INSERT INTO chunk_vectors(chunk_id,document_id,chunk_index,doc_type,collection,text,token_count,embedding)
 SELECT 'broad-'||i, '` + broad + `'::uuid, i, 'report', 'team', 'text', 1, ('[1,'||i*0.001||',0]')::vector FROM generate_series(1,10001) i
 UNION ALL SELECT 'small-1', '` + small + `'::uuid, 1, 'report', '', 'text', 1, '[1,0,0]'
 UNION ALL SELECT 'outside-'||i, '` + outside + `'::uuid, i, 'report', '', 'text', 1, '[-1,0,0]' FROM generate_series(1,600) i`,
		`UPDATE documents SET metadata=jsonb_build_object('broad', id='` + broad + `')`,
	} {
		_, err := c.Pool.Exec(t.Context(), statement)
		require.NoError(t, err)
	}
	vectors := &VectorStore{client: c, dimensions: 3, table: "chunk_vectors"}
	type result struct {
		chunks []domain.ScoredChunk
		report SearchReport
		err    error
	}
	search := func(ctx context.Context, filter domain.VectorFilter) (r result) {
		r.chunks, r.report, r.err = vectors.QueryFilteredDetailed(ctx, []float32{1, 0, 0}, 3, filter)
		return r
	}
	require.Equal(t, 2, cap(c.broadSearches))
	for name, filter := range map[string]domain.VectorFilter{
		"list":       {DocumentIDs: []string{broad}},
		"collection": {Collection: "team"},
		"metadata":   {Metadata: []domain.MetadataCondition{{Key: "broad", Op: domain.MetadataEqual, Value: true}}},
	} {
		t.Run(name, func(t *testing.T) {
			free := search(t.Context(), filter)
			require.NoError(t, free.err)
			require.Equal(t, SearchReport{Strategy: SearchStrategyExact, Status: SearchStatusOK, ProbeAttempted: true, Probed: true, Candidates: listedExactScopeMax + 1}, free.report)
			require.Len(t, free.chunks, 3)
			require.Empty(t, c.broadSearches, "a finished search gives its place back")

			for range cap(c.broadSearches) {
				require.True(t, c.broadSearches.tryTake())
			}
			begins := c.Pool.Stat().AcquireCount()
			waited := make(chan result, 1)
			go func() { waited <- search(t.Context(), filter) }()
			if len(filter.Metadata) == 0 {
				require.Eventually(t, func() bool {
					stat := c.Pool.Stat()
					return stat.AcquireCount() > begins && stat.AcquiredConns() == 0
				}, 10*time.Second, 5*time.Millisecond, "a search that waits holds no connection")
			} else {
				require.Never(t, func() bool { return c.Pool.Stat().AcquireCount() > begins }, 200*time.Millisecond, 5*time.Millisecond, "a search by metadata waits before it counts")
			}
			narrow := search(t.Context(), domain.VectorFilter{DocumentIDs: []string{small}})
			require.NoError(t, narrow.err)
			require.Len(t, narrow.chunks, 1, "a small search does not wait")
			select {
			case <-waited:
				t.Fatal("a broad search ran without a place")
			default:
			}

			short, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			late := search(short, filter)
			require.ErrorIs(t, late.err, context.DeadlineExceeded)
			require.Equal(t, SearchStatusTimeout, late.report.Status)
			require.Len(t, c.broadSearches, cap(c.broadSearches), "a search that gave up took no place")

			c.broadSearches.giveBack()
			after := <-waited
			require.NoError(t, after.err)
			require.Equal(t, free.report, after.report)
			requireExactScoredParity(t, free.chunks, after.chunks)
			c.broadSearches.giveBack()
			require.Empty(t, c.broadSearches)
		})
	}
	t.Run("matching documents", func(t *testing.T) {
		unknown := domain.VectorFilter{Metadata: []domain.MetadataCondition{{Key: "unknown", Op: domain.MetadataEqual, Value: true}}}
		for range cap(c.broadSearches) {
			require.True(t, c.broadSearches.tryTake())
		}
		begins := c.Pool.Stat().AcquireCount()
		short, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		_, err := MatchingDocuments(short, c.Pool, unknown, 1)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, begins, c.Pool.Stat().AcquireCount(), "a look that waits takes no connection")
		c.broadSearches.giveBack()
		ids, err := MatchingDocuments(t.Context(), c.Pool, unknown, 1)
		require.NoError(t, err)
		require.Empty(t, ids)
		require.Len(t, c.broadSearches, cap(c.broadSearches)-1, "a finished look gives its place back")
		c.broadSearches.giveBack()
		require.Empty(t, c.broadSearches)
	})
	t.Run("a label that covers the store", func(t *testing.T) {
		filter := domain.VectorFilter{DocType: "report"}
		for range cap(c.broadSearches) {
			require.True(t, c.broadSearches.tryTake())
		}
		short, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		require.ErrorIs(t, search(short, filter).err, context.DeadlineExceeded)
		require.Zero(t, c.Pool.Stat().AcquiredConns())
		c.broadSearches.giveBack()
		found := search(t.Context(), filter)
		require.NoError(t, found.err)
		require.Equal(t, SearchStrategyHNSW, found.report.Strategy)
		c.broadSearches.giveBack()
		require.Empty(t, c.broadSearches)
	})
	t.Run("a failed search gives its place back", func(t *testing.T) {
		_, err := c.Pool.Exec(t.Context(), `ALTER TABLE chunk_vectors RENAME COLUMN kind TO renamed`)
		require.NoError(t, err)
		require.Error(t, search(t.Context(), domain.VectorFilter{DocumentIDs: []string{broad}}).err)
		require.Empty(t, c.broadSearches)
	})
}

func TestAdmissionWaitsWithoutAConnection(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t, func(cfg *pgxpool.Config) { cfg.MaxConns = 8 })
	require.Equal(t, 1, cap(c.admissions))
	stored := jobsAccept(t, c, "stored text")
	require.Empty(t, c.admissions)
	holder, err := otherConnection(t, c).Pool.Begin(t.Context())
	require.NoError(t, err)
	_, err = holder.Exec(t.Context(), `SELECT 1 FROM documents WHERE id=$1 FOR UPDATE`, string(stored))
	require.NoError(t, err)

	const callers = 12
	outcomes := make(chan domain.AcceptOutcome, callers)
	for range callers {
		go func() {
			accepted, acceptErr := c.AcceptDocument(t.Context(), jobsRequest("stored text"))
			if acceptErr != nil {
				t.Error(acceptErr)
			}
			outcomes <- accepted.Outcome
		}()
	}
	require.Eventually(t, func() bool { return len(c.admissions) == 1 && c.Pool.Stat().AcquiredConns() == 1 }, 10*time.Second, 5*time.Millisecond)
	short, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err = c.AcceptDocument(short, jobsRequest("another text"))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.EqualValues(t, 1, c.Pool.Stat().AcquiredConns(), "documents that wait hold no connection")
	require.NoError(t, holder.Rollback(t.Context()))
	for range callers {
		require.Equal(t, domain.AcceptInProgress, <-outcomes)
	}
	require.Eventually(t, func() bool { return len(c.admissions) == 0 }, 10*time.Second, 5*time.Millisecond)
}

func TestMetadataChangeWaitsWithoutAConnection(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t, func(cfg *pgxpool.Config) { cfg.MaxConns = 8 })
	require.Equal(t, 2, cap(c.metadataChanges))
	id := storedMetadata(t, c, `{"a":1}`)
	for range cap(c.metadataChanges) {
		require.True(t, c.metadataChanges.tryTake())
	}
	change := domain.DocumentMetadataChange{Set: map[string]any{"b": 2}}
	ended, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err := c.ChangeDocumentMetadata(ended, id, change)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotErrorIs(t, err, domain.ErrDocumentBusy)

	begins := c.Pool.Stat().AcquireCount()
	_, err = c.ChangeDocumentMetadata(t.Context(), id, change)
	require.ErrorIs(t, err, domain.ErrDocumentBusy)
	require.Equal(t, begins, c.Pool.Stat().AcquireCount(), "a change that waits takes no connection")

	c.metadataChanges.giveBack()
	changed, err := c.ChangeDocumentMetadata(t.Context(), id, change)
	require.NoError(t, err)
	require.True(t, changed.Written)
	require.Len(t, c.metadataChanges, 1)
	c.metadataChanges.giveBack()
	_, err = c.ChangeDocumentMetadata(t.Context(), domain.DocumentID(uuid.NewString()), change)
	require.ErrorIs(t, err, domain.ErrDocumentNotFound)
	require.Empty(t, c.metadataChanges, "a refused change gives its place back")
}

func TestSearchWithGrantsWaitsWithoutAConnection(t *testing.T) {
	c, _ := vectorDatabase(t, func(cfg *pgxpool.Config) { cfg.MaxConns = 5 })
	catalog := seedReadableCatalog(t, c)
	seedReadableVectors(t, c)
	filter := domain.VectorFilter{Authorized: &domain.AuthorizedScope{TenantID: catalog.tenant, PrincipalID: catalog.reader}}
	for _, exact := range []int{0, 100} {
		vectors := &VectorStore{client: c, dimensions: 3, table: "chunk_vectors", exactScopeMax: exact}
		free, freeReport, err := vectors.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 3, filter)
		require.NoError(t, err)
		require.Len(t, free, 3)
		require.Empty(t, c.broadSearches, "a finished search gives its place back")

		for range cap(c.broadSearches) {
			require.True(t, c.broadSearches.tryTake())
		}
		begins := c.Pool.Stat().AcquireCount()
		short, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		_, report, err := vectors.QueryFilteredDetailed(short, []float32{1, 0, 0}, 3, filter)
		cancel()
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, SearchStatusTimeout, report.Status)
		require.Equal(t, begins, c.Pool.Stat().AcquireCount(), "a search that waits takes no connection")
		c.broadSearches.giveBack()
		after, afterReport, err := vectors.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 3, filter)
		require.NoError(t, err)
		requireExactScoredParity(t, free, after)
		require.Equal(t, freeReport, afterReport)
		c.broadSearches.giveBack()
		require.Empty(t, c.broadSearches)
	}
}
