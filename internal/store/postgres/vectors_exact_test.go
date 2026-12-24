package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/Victoroide/quarry-rag/internal/store/memory"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func isolatedVectorDatabase(t *testing.T, baseURL string, clientOpts ...Option) (client *Client, dbURL string) {
	t.Helper()
	dbURL = pgtest.Sibling(t, baseURL)
	client, err := NewClient(t.Context(), dbURL, clientOpts...)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close(context.Background())) })
	require.NoError(t, client.RunMigrations(t.Context()))
	return client, dbURL
}

// routedFirstSnapshot is the expected LOCAL result with a top-up: the routed
// document's chunks, then the rest of the scope, both in the database's order.
func routedFirstSnapshot(t *testing.T, tx pgx.Tx, embedding []float32, dims, topK int, filter domain.VectorFilter, target string) []domain.ScoredChunk {
	t.Helper()
	scope := exhaustiveQuerySnapshot(t, tx, embedding, dims, topK, filter)
	filter.DocumentIDs = []string{target}
	routed := exhaustiveQuerySnapshot(t, tx, embedding, dims, topK, filter)
	topUp := slices.DeleteFunc(scope, func(sc domain.ScoredChunk) bool { return string(sc.Chunk.DocumentID) == target })
	merged := slices.Concat(routed, topUp)
	return merged[:min(topK, len(merged))]
}

func exhaustiveQuerySnapshot(t *testing.T, tx pgx.Tx, embedding []float32, dims, topK int, filter domain.VectorFilter) []domain.ScoredChunk {
	t.Helper()
	literal, err := vectorLiteral(embedding, dims)
	require.NoError(t, err)
	args := []any{literal}
	var where strings.Builder
	where.WriteString("d.status='completed'")
	if filter.DocType != "" {
		args = append(args, filter.DocType)
		fmt.Fprintf(&where, " AND v.doc_type=$%d AND d.doc_type=$%d", len(args), len(args))
	}
	if filter.Collection != "" {
		args = append(args, filter.Collection)
		fmt.Fprintf(&where, " AND v.collection=$%d AND d.collection=$%d", len(args), len(args))
	}
	if filter.DocumentIDs != nil {
		var ids []string
		seen := make(map[string]struct{}, len(filter.DocumentIDs))
		for _, id := range filter.DocumentIDs {
			if parsed, parseErr := uuid.Parse(id); parseErr == nil && parsed.String() == id {
				if _, dup := seen[id]; !dup {
					seen[id] = struct{}{}
					ids = append(ids, id)
				}
			}
		}
		if len(ids) == 0 {
			return []domain.ScoredChunk{}
		}
		args = append(args, ids)
		fmt.Fprintf(&where, " AND d.id=ANY($%d::uuid[])", len(args))
	}
	limitClause := ""
	if topK > 0 {
		args = append(args, topK)
		limitClause = fmt.Sprintf(" LIMIT $%d", len(args))
	}
	sql := fmt.Sprintf(`SELECT v.chunk_id,v.document_id::text,v.chunk_index,v.doc_type,v.collection,v.text,v.kind,v.quality,v.token_count,v.pages,v.table_ids,v.row_ids,1-(v.embedding <=> $1::text::vector) AS score,
 `+rankedIdentitySQL+`
 FROM chunk_vectors v JOIN documents d ON d.id=v.document_id
 WHERE %s
 ORDER BY (v.embedding <=> $1::text::vector) ASC, v.chunk_id ASC%s`, where.String(), limitClause)
	_, err = tx.Exec(t.Context(), `SET LOCAL enable_indexscan = off`)
	require.NoError(t, err)
	out, err := scanScoredChunks(t.Context(), tx, sql, args...)
	require.NoError(t, err)
	return out
}

func requireExactScoredParity(t *testing.T, want, got []domain.ScoredChunk) {
	t.Helper()
	require.Len(t, got, len(want))
	for i := range want {
		require.Equal(t, want[i].Chunk, got[i].Chunk, "chunk mismatch at position %d", i)
		require.InDelta(t, want[i].Score, got[i].Score, 1e-12, "score mismatch at position %d", i)
		require.Equal(t, want[i].ObservedIncarnation, got[i].ObservedIncarnation, "incarnation mismatch at position %d", i)
	}
}

func recallAtK(want, got []domain.ScoredChunk, k int) float64 {
	if k <= 0 || len(want) == 0 {
		return 1
	}
	wantN := min(k, len(want))
	wantSet := make(map[domain.ChunkID]struct{}, wantN)
	for _, sc := range want[:wantN] {
		wantSet[sc.Chunk.ID] = struct{}{}
	}
	hits := 0
	for _, sc := range got {
		if _, ok := wantSet[sc.Chunk.ID]; ok {
			hits++
		}
	}
	return float64(hits) / float64(wantN)
}

func seedCompletedDocument(t *testing.T, c *Client, id, docType, collection string) {
	t.Helper()
	_, err := c.Pool.Exec(t.Context(), `INSERT INTO documents(id,content,content_preview,status,doc_type,collection)
		VALUES($1,'Synthetic body','Synthetic preview','completed',$2,$3)`, id, docType, collection)
	require.NoError(t, err)
}

func explainVectorPlan(ctx context.Context, c *Client, settings, statement string, args ...any) (string, error) {
	tx, err := c.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if settings != "" {
		if _, setupErr := tx.Exec(ctx, settings); setupErr != nil {
			return "", setupErr
		}
	}
	rows, err := tx.Query(ctx, statement, args...)
	if err != nil {
		return "", err
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	return strings.Join(lines, "\n"), err
}

func TestExactScope(t *testing.T) {
	baseURL := pgtest.StartVector(t, testcontainers.WithAfterReadyCommand(testcontainers.NewRawCommand(
		[]string{"localedef", "--no-archive", "-i", "es_ES", "-f", "UTF-8", "es_ES.utf8"},
		tcexec.WithUser("root"),
	)))

	t.Run("OptionsValidation", func(t *testing.T) {
		c, _ := isolatedVectorDatabase(t, baseURL)
		for _, invalid := range []int{-1, 100001} {
			_, storeErr := NewVectorStore(t.Context(), c, 3, WithExactScopeMax(invalid))
			require.Error(t, storeErr)
		}
		for _, valid := range []int{0, 1, 100000} {
			vs, storeErr := NewVectorStore(t.Context(), c, 3, WithExactScopeMax(valid))
			require.NoError(t, storeErr)
			require.Equal(t, valid, vs.exactScopeMax)
		}
	})

	t.Run("ThresholdBoundariesAndParity", func(t *testing.T) {
		c, _ := isolatedVectorDatabase(t, baseURL)
		const threshold = 10
		const topK = 5
		v, storeErr := NewVectorStore(t.Context(), c, 3, WithExactScopeMax(threshold))
		require.NoError(t, storeErr)

		distractorDoc := uuid.NewString()
		seedCompletedDocument(t, c, distractorDoc, "report", "distractor")
		_, execErr := c.Pool.Exec(t.Context(), `INSERT INTO chunk_vectors(chunk_id,document_id,chunk_index,doc_type,collection,text,token_count,embedding)
			SELECT 'dist-'||i,$1::uuid,i,'report','distractor','distractor',1,('[1,'||(i*0.0001)||',0]')::vector
			FROM generate_series(1,5000) i`, distractorDoc)
		require.NoError(t, execErr)

		rareDoc := uuid.NewString()
		seedCompletedDocument(t, c, rareDoc, "report", "rare")
		initial := []domain.Chunk{
			{ID: "01-closest", DocumentID: domain.DocumentID(rareDoc), Index: 0, Text: "closest", TokenCount: 1, Embedding: []float32{1, 0, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "rare"}},
			{ID: "02-second", DocumentID: domain.DocumentID(rareDoc), Index: 1, Text: "second", TokenCount: 1, Embedding: []float32{0.9, 0.1, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "rare"}},
			{ID: "03-third", DocumentID: domain.DocumentID(rareDoc), Index: 2, Text: "third", TokenCount: 1, Embedding: []float32{0.8, 0.2, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "rare"}},
			{ID: "tie-d", DocumentID: domain.DocumentID(rareDoc), Index: 3, Text: "tie-d", TokenCount: 1, Embedding: []float32{0.6, 0.4, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "rare"}},
			{ID: "tie-b", DocumentID: domain.DocumentID(rareDoc), Index: 4, Text: "tie-b", TokenCount: 1, Embedding: []float32{0.6, 0.4, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "rare"}},
			{ID: "tie-c", DocumentID: domain.DocumentID(rareDoc), Index: 5, Text: "tie-c", TokenCount: 1, Embedding: []float32{0.6, 0.4, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "rare"}},
			{ID: "tie-e", DocumentID: domain.DocumentID(rareDoc), Index: 6, Text: "tie-e", TokenCount: 1, Embedding: []float32{0.6, 0.4, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "rare"}},
			{ID: "08-farther", DocumentID: domain.DocumentID(rareDoc), Index: 7, Text: "farther", TokenCount: 1, Embedding: []float32{0.4, 0.8, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "rare"}},
			{ID: "09-farthest", DocumentID: domain.DocumentID(rareDoc), Index: 8, Text: "farthest", TokenCount: 1, Embedding: []float32{0.1, 0.9, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "rare"}},
		}
		require.NoError(t, v.Upsert(t.Context(), "", initial))
		_, execErr = c.Pool.Exec(t.Context(), `ANALYZE chunk_vectors`)
		require.NoError(t, execErr)

		queryVec := []float32{1, 0, 0}
		filter := domain.VectorFilter{Collection: "rare", DocType: "report"}

		checkExactStep := func(subT *testing.T, wantCandidates int) {
			subT.Helper()
			m := metrics.NewService(nil)
			ctx := metrics.WithService(subT.Context(), m)
			got, report, qErr := v.QueryFilteredDetailed(ctx, queryVec, topK, filter)
			require.NoError(subT, qErr)
			require.Equal(subT, SearchStrategyExact, report.Strategy)
			require.Equal(subT, SearchStatusOK, report.Status)
			require.True(subT, report.Probed)
			require.Equal(subT, wantCandidates, report.Candidates)

			tx, txErr := c.Pool.BeginTx(subT.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
			require.NoError(subT, txErr)
			defer func() { _ = tx.Rollback(context.Background()) }()
			want := exhaustiveQuerySnapshot(subT, tx, queryVec, 3, topK, filter)
			requireExactScoredParity(subT, want, got)

			var b strings.Builder
			require.NoError(subT, m.Registry.WriteText(&b))
			require.Contains(subT, b.String(), `quarry_pgvector_search_total{strategy="exact",status="ok"} 1`)
		}

		t.Run("threshold-1", func(subT *testing.T) {
			checkExactStep(subT, threshold-1)
		})

		require.NoError(t, v.Upsert(t.Context(), "", []domain.Chunk{
			{ID: "tie-a", DocumentID: domain.DocumentID(rareDoc), Index: 9, Text: "tie-a", TokenCount: 1, Embedding: []float32{0.6, 0.4, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "rare"}},
		}))
		t.Run("threshold", func(subT *testing.T) {
			checkExactStep(subT, threshold)
			got, qErr := v.QueryFiltered(subT.Context(), queryVec, topK, filter)
			require.NoError(subT, qErr)
			require.Len(subT, got, topK)
			require.Equal(subT, domain.ChunkID("tie-a"), got[3].Chunk.ID)
			require.Equal(subT, domain.ChunkID("tie-b"), got[4].Chunk.ID)
		})

		require.NoError(t, v.Upsert(t.Context(), "", []domain.Chunk{
			{ID: "11-overflow", DocumentID: domain.DocumentID(rareDoc), Index: 10, Text: "overflow", TokenCount: 1, Embedding: []float32{0.2, 0.9, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "rare"}},
		}))
		t.Run("a collection above the setting", func(subT *testing.T) {
			checkExactStep(subT, threshold+1)
		})
	})

	t.Run("OneDocumentWithManyChunksAndFilterCombinations", func(t *testing.T) {
		c, _ := isolatedVectorDatabase(t, baseURL)
		v, storeErr := NewVectorStore(t.Context(), c, 3, WithExactScopeMax(10))
		require.NoError(t, storeErr)

		largeDoc := uuid.NewString()
		smallDocA := uuid.NewString()
		smallDocB := uuid.NewString()
		processingDoc := uuid.NewString()
		failedDoc := uuid.NewString()
		deletedDoc := uuid.NewString()

		seedCompletedDocument(t, c, largeDoc, "manual", "big")
		seedCompletedDocument(t, c, smallDocA, "report", "small")
		seedCompletedDocument(t, c, smallDocB, "note", "small")
		seedCompletedDocument(t, c, processingDoc, "report", "small")
		require.NoError(t, c.UpdateDocumentStatus(t.Context(), domain.DocumentID(processingDoc), "processing"))
		seedCompletedDocument(t, c, failedDoc, "report", "small")
		require.NoError(t, c.UpdateDocumentStatus(t.Context(), domain.DocumentID(failedDoc), "failed"))
		seedCompletedDocument(t, c, deletedDoc, "report", "small")

		_, execErr := c.Pool.Exec(t.Context(), `INSERT INTO chunk_vectors(chunk_id,document_id,chunk_index,doc_type,collection,text,token_count,embedding)
			SELECT 'large-'||i,$1::uuid,i,'manual','big','large',1,('[1,'||(i*0.01)||',0]')::vector
			FROM generate_series(1,2000) i`, largeDoc)
		require.NoError(t, execErr)

		for i := range 25 {
			require.NoError(t, v.Upsert(t.Context(), "", []domain.Chunk{
				{ID: domain.ChunkID(fmt.Sprintf("proc-%d", i)), DocumentID: domain.DocumentID(processingDoc), Index: i, Text: "processing", Embedding: []float32{1, 0, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "small"}},
				{ID: domain.ChunkID(fmt.Sprintf("fail-%d", i)), DocumentID: domain.DocumentID(failedDoc), Index: i, Text: "failed", Embedding: []float32{1, 0, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "small"}},
			}))
		}
		require.NoError(t, v.Upsert(t.Context(), "", []domain.Chunk{
			{ID: "small-a-1", DocumentID: domain.DocumentID(smallDocA), Index: 0, Text: "a1", Embedding: []float32{0.9, 0.1, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "small"}},
			{ID: "small-a-2", DocumentID: domain.DocumentID(smallDocA), Index: 1, Text: "a2", Embedding: []float32{0.7, 0.7, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "small"}},
			{ID: "small-b-1", DocumentID: domain.DocumentID(smallDocB), Index: 0, Text: "b1", Embedding: []float32{0.8, 0.2, 0}, Metadata: map[string]any{"doc_type": "note", "collection": "small"}},
			{ID: "deleted-1", DocumentID: domain.DocumentID(deletedDoc), Index: 0, Text: "del", Embedding: []float32{1, 0, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "small"}},
		}))
		require.NoError(t, c.DeleteDocument(t.Context(), domain.DocumentID(deletedDoc)))

		got, report, qErr := v.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 5, domain.VectorFilter{Collection: "big"})
		require.NoError(t, qErr)
		require.Equal(t, SearchStrategyExact, report.Strategy, "a collection is exact above a lower setting")
		require.Equal(t, 2000, report.Candidates)
		require.Len(t, got, 5)

		got, report, qErr = v.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 5, domain.VectorFilter{DocumentIDs: []string{largeDoc}})
		require.NoError(t, qErr)
		require.Equal(t, SearchStrategyExact, report.Strategy, "a list is exact above a lower setting")
		require.Equal(t, 2000, report.Candidates)
		require.Len(t, got, 5)

		got, report, qErr = v.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 5, domain.VectorFilter{})
		require.NoError(t, qErr)
		require.Equal(t, SearchStrategyExact, report.Strategy, "so is a small store without a filter")
		require.True(t, report.Probed)
		require.Len(t, got, 5)

		manyIDs := make([]string, 0, 15)
		for range 12 {
			manyIDs = append(manyIDs, uuid.NewString())
		}
		manyIDs = append(manyIDs, processingDoc, failedDoc, smallDocA)
		got, report, qErr = v.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 5, domain.VectorFilter{Collection: "small", DocType: "report", DocumentIDs: manyIDs})
		require.NoError(t, qErr)
		require.Equal(t, SearchStrategyExact, report.Strategy)
		require.Equal(t, SearchStatusOK, report.Status)
		require.Equal(t, 52, report.Candidates, "a list is counted without the state of its documents")
		require.Equal(t, []domain.ChunkID{"small-a-1", "small-a-2"}, []domain.ChunkID{got[0].Chunk.ID, got[1].Chunk.ID})

		revokedIDs := []string{smallDocB, deletedDoc}
		tx, txErr := c.Pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		require.NoError(t, txErr)
		defer func() { _ = tx.Rollback(context.Background()) }()
		for _, tc := range []struct {
			name         string
			filter       domain.VectorFilter
			wantStrategy SearchStrategy
		}{
			{"collection", domain.VectorFilter{Collection: "small"}, SearchStrategyExact},
			{"doc_type", domain.VectorFilter{DocType: "note"}, SearchStrategyExact},
			{"doc_ids", domain.VectorFilter{DocumentIDs: []string{smallDocA, smallDocB, deletedDoc, processingDoc}}, SearchStrategyExact},
			{"collection+doc_type", domain.VectorFilter{Collection: "small", DocType: "report"}, SearchStrategyExact},
			{"collection+doc_ids", domain.VectorFilter{Collection: "small", DocumentIDs: revokedIDs}, SearchStrategyExact},
			{"doc_type+doc_ids", domain.VectorFilter{DocType: "note", DocumentIDs: revokedIDs}, SearchStrategyExact},
			{"all_three", domain.VectorFilter{Collection: "small", DocType: "report", DocumentIDs: []string{smallDocA, smallDocB}}, SearchStrategyExact},
			{"empty_collection", domain.VectorFilter{Collection: "missing"}, SearchStrategyExact},
			{"empty_revoked", domain.VectorFilter{Collection: "small", DocType: "report", DocumentIDs: revokedIDs}, SearchStrategyExact},
		} {
			t.Run(tc.name, func(t *testing.T) {
				actual, rpt, subErr := v.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 5, tc.filter)
				require.NoError(t, subErr)
				require.Equal(t, tc.wantStrategy, rpt.Strategy)
				require.Equal(t, SearchStatusOK, rpt.Status)
				expected := exhaustiveQuerySnapshot(t, tx, []float32{1, 0, 0}, 3, 5, tc.filter)
				requireExactScoredParity(t, expected, actual)
				for _, sc := range actual {
					require.NotEqual(t, domain.DocumentID(processingDoc), sc.Chunk.DocumentID)
					require.NotEqual(t, domain.DocumentID(failedDoc), sc.Chunk.DocumentID)
					require.NotEqual(t, domain.DocumentID(deletedDoc), sc.Chunk.DocumentID)
				}
			})
		}
	})

	t.Run("StaleDocumentLabelsAndCollectionMove", func(t *testing.T) {
		c, _ := isolatedVectorDatabase(t, baseURL)
		movedDoc := uuid.NewString()
		eligibleDoc := uuid.NewString()
		seedCompletedDocument(t, c, movedDoc, "report", "archive")
		seedCompletedDocument(t, c, eligibleDoc, "report", "archive")

		movedChunk := domain.Chunk{
			ID:         domain.ChunkID(uuid.NewString()),
			DocumentID: domain.DocumentID(movedDoc),
			Index:      0,
			Text:       "Moved document top score.",
			TokenCount: 4,
			Embedding:  []float32{1, 0, 0},
			Metadata:   map[string]any{"doc_type": "report", "collection": "archive"},
		}
		eligibleChunk := domain.Chunk{
			ID:         domain.ChunkID(uuid.NewString()),
			DocumentID: domain.DocumentID(eligibleDoc),
			Index:      0,
			Text:       "Eligible archive evidence.",
			TokenCount: 3,
			Embedding:  []float32{0.8, 0.4, 0},
			Metadata:   map[string]any{"doc_type": "report", "collection": "archive"},
		}
		require.NoError(t, c.InsertChunks(t.Context(), []domain.Chunk{movedChunk, eligibleChunk}))

		disabled, storeErr := NewVectorStore(t.Context(), c, 3)
		require.NoError(t, storeErr)
		require.NoError(t, disabled.Upsert(t.Context(), "", []domain.Chunk{movedChunk, eligibleChunk}))

		// Move movedDoc to another collection without rewriting chunk_vectors.
		_, execErr := c.Pool.Exec(t.Context(), `UPDATE documents SET collection='moved' WHERE id=$1`, movedDoc)
		require.NoError(t, execErr)

		filter := domain.VectorFilter{Collection: "archive", DocType: "report"}
		t.Run("DisabledFollowsTheLabelOfTheDocument", func(t *testing.T) {
			got, report, queryErr := disabled.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 2, filter)
			require.NoError(t, queryErr)
			require.Equal(t, SearchReport{Strategy: SearchStrategyExact, Status: SearchStatusOK, ProbeAttempted: true, Probed: true, Candidates: 2}, report)
			require.Len(t, got, 1)
			require.Equal(t, eligibleChunk.ID, got[0].Chunk.ID)
		})

		storeOne, storeErr := NewVectorStore(t.Context(), c, 3, WithExactScopeMax(1))
		require.NoError(t, storeErr)
		storeTwo, storeErr := NewVectorStore(t.Context(), c, 3, WithExactScopeMax(2))
		require.NoError(t, storeErr)

		tx, txErr := c.Pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		require.NoError(t, txErr)
		defer func() { _ = tx.Rollback(context.Background()) }()

		wantMoved := exhaustiveQuerySnapshot(t, tx, []float32{1, 0, 0}, 3, 1, filter)
		require.Len(t, wantMoved, 1)
		require.Equal(t, eligibleChunk.ID, wantMoved[0].Chunk.ID)

		for _, tc := range []struct {
			name  string
			store *VectorStore
		}{
			{"threshold=1", storeOne},
			{"threshold=2", storeTwo},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, rpt, qErr := tc.store.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 1, filter)
				require.NoError(t, qErr)
				require.Equal(t, SearchStrategyExact, rpt.Strategy)
				require.Equal(t, SearchStatusOK, rpt.Status)
				require.True(t, rpt.Probed)
				require.Equal(t, 2, rpt.Candidates, "the count reads the labels of the chunks only")
				requireExactScoredParity(t, wantMoved, got)

				// End-to-end pipeline retrieval must not let the higher-scoring moved doc displace eligibleDoc at K=1.
				ret := retriever.NewRetriever(tc.store, staticEmbedder{vec: []float32{1, 0, 0}}, 0.7, 1)
				qc := &pipeline.QueryContext{
					OriginalQuery: "What is in the archive?",
					RequestedMode: "local",
					MaxChunks:     1,
					FilterDocType: "report",
					Collection:    "archive",
				}
				vis := Visibility{Pool: c.Pool, Collection: "archive", DocType: "report"}
				prevs := Previews{Pool: c.Pool, Collection: "archive", DocType: "report"}
				_, pipeErr := pipeline.RunRetrievalPipeline(t.Context(), qc, []pipeline.QueryStage{
					pipeline.NewDecomposeStage(),
					pipeline.NewRoutingStageWithScope(ret, vis, prevs),
					pipeline.NewRetrievalStageWithVisibility(ret, vis),
				})
				require.NoError(t, pipeErr)
				require.Len(t, qc.RetrievedChunks, 1)
				require.Equal(t, eligibleChunk.ID, qc.RetrievedChunks[0].Chunk.ID)
			})
		}

		// With 3 eligible docs (above the setting of 2) and 1 stale moved doc, movedDoc is excluded before K too.
		extraDocA, extraDocB := uuid.NewString(), uuid.NewString()
		seedCompletedDocument(t, c, extraDocA, "report", "archive")
		seedCompletedDocument(t, c, extraDocB, "report", "archive")
		extraChunks := []domain.Chunk{
			{ID: domain.ChunkID(uuid.NewString()), DocumentID: domain.DocumentID(extraDocA), Text: "extra a", TokenCount: 2, Embedding: []float32{0.7, 0.5, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "archive"}},
			{ID: domain.ChunkID(uuid.NewString()), DocumentID: domain.DocumentID(extraDocB), Text: "extra b", TokenCount: 2, Embedding: []float32{0.6, 0.6, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "archive"}},
		}
		require.NoError(t, c.InsertChunks(t.Context(), extraChunks))
		require.NoError(t, storeTwo.Upsert(t.Context(), "", extraChunks))

		txAbove, txAErr := c.Pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		require.NoError(t, txAErr)
		defer func() { _ = txAbove.Rollback(context.Background()) }()
		wantAbove := exhaustiveQuerySnapshot(t, txAbove, []float32{1, 0, 0}, 3, 3, filter)
		require.Len(t, wantAbove, 3)

		gotAbove, rptAbove, qErr := storeTwo.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 3, filter)
		require.NoError(t, qErr)
		require.Equal(t, SearchStrategyExact, rptAbove.Strategy)
		require.Equal(t, 4, rptAbove.Candidates)
		requireExactScoredParity(t, wantAbove, gotAbove)

		// Also verify stale doc_type exclusion against independent baseline.
		_, execErr = c.Pool.Exec(t.Context(), `UPDATE documents SET doc_type='memo' WHERE id=$1`, eligibleDoc)
		require.NoError(t, execErr)
		txType, txTErr := c.Pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		require.NoError(t, txTErr)
		defer func() { _ = txType.Rollback(context.Background()) }()
		wantType := exhaustiveQuerySnapshot(t, txType, []float32{1, 0, 0}, 3, 2, filter)
		require.Len(t, wantType, 2)
		gotType, rptType, qErr := storeTwo.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 2, filter)
		require.NoError(t, qErr)
		require.Equal(t, SearchStrategyExact, rptType.Strategy)
		require.Equal(t, 4, rptType.Candidates)
		requireExactScoredParity(t, wantType, gotType)

		t.Run("DestinationLabels", func(t *testing.T) {
			_, updateErr := c.Pool.Exec(t.Context(), `UPDATE documents SET doc_type='memo' WHERE id=$1`, movedDoc)
			require.NoError(t, updateErr)
			filters := []domain.VectorFilter{
				{Collection: "moved"},
				{DocType: "memo"},
				{Collection: "moved", DocType: "memo"},
			}
			emptySnapshot, emptySnapErr := c.Pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
			require.NoError(t, emptySnapErr)
			defer func() { _ = emptySnapshot.Rollback(context.Background()) }()
			for _, filter := range filters {
				want := exhaustiveQuerySnapshot(t, emptySnapshot, []float32{1, 0, 0}, 3, 3, filter)
				require.Empty(t, want, "%+v", filter)
				got, report, queryErr := storeTwo.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 3, filter)
				require.NoError(t, queryErr)
				require.Equal(t, SearchStrategyExact, report.Strategy)
				require.True(t, report.Probed)
				require.Zero(t, report.Candidates)
				require.Empty(t, got)
			}
			require.NoError(t, emptySnapshot.Rollback(t.Context()))

			destination := uuid.NewString()
			seedCompletedDocument(t, c, destination, "memo", "moved")
			require.NoError(t, storeTwo.Upsert(t.Context(), "", []domain.Chunk{
				{ID: "destination-first", DocumentID: domain.DocumentID(destination), Embedding: []float32{0.7, 0.5, 0}, Metadata: map[string]any{"doc_type": "memo", "collection": "moved"}},
				{ID: "destination-second", DocumentID: domain.DocumentID(destination), Index: 1, Embedding: []float32{0.6, 0.6, 0}, Metadata: map[string]any{"doc_type": "memo", "collection": "moved"}},
			}))
			snapshot, snapErr := c.Pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
			require.NoError(t, snapErr)
			defer func() { _ = snapshot.Rollback(context.Background()) }()
			for _, filter := range filters {
				want := exhaustiveQuerySnapshot(t, snapshot, []float32{1, 0, 0}, 3, 3, filter)
				require.Len(t, want, 2)
				for _, store := range []*VectorStore{storeOne, storeTwo} {
					got, report, queryErr := store.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 3, filter)
					require.NoError(t, queryErr)
					require.Equal(t, SearchStrategyExact, report.Strategy)
					require.True(t, report.Probed)
					require.Equal(t, 2, report.Candidates)
					requireExactScoredParity(t, want, got)
					require.Equal(t, domain.ChunkID("destination-first"), got[0].Chunk.ID)
					require.Equal(t, domain.ChunkID("destination-second"), got[1].Chunk.ID)
					for _, chunk := range got {
						require.Equal(t, domain.DocumentID(destination), chunk.Chunk.DocumentID)
						require.Equal(t, map[string]any{"doc_type": "memo", "collection": "moved"}, chunk.Chunk.Metadata)
					}
				}
			}
		})
	})

	t.Run("LocalTopUpUsesDatabaseCollation", func(t *testing.T) {
		c, err := NewClient(t.Context(), pgtest.SiblingNumericCollation(t, baseURL))
		require.NoError(t, err)
		t.Cleanup(c.Pool.Close)
		require.NoError(t, c.RunMigrations(t.Context()))
		vectors, err := NewVectorStore(t.Context(), c, 3, WithExactScopeMax(8))
		require.NoError(t, err)

		const target = "00000000-0000-4000-8000-000000000003"
		query := []float32{1, 0, 0}
		splitter := chunker.NewChunker(32, 4)
		// The database orders tied-2, tied-5, tied-9, tied-10; byte order starts at tied-10.
		for docID, chunkID := range map[string]domain.ChunkID{
			target:                                 "tied-5",
			"00000000-0000-4000-8000-000000000004": "tied-10",
			"00000000-0000-4000-8000-000000000005": "tied-9",
			"00000000-0000-4000-8000-000000000006": "tied-2",
		} {
			seedCompletedDocument(t, c, docID, "report", "archive")
			chunks := splitter.Chunk(domain.DocumentID(docID), "Identical search evidence.")
			require.Len(t, chunks, 1)
			chunks[0].ID = chunkID
			chunks[0].Embedding = query
			chunks[0].Metadata["doc_type"] = "report"
			chunks[0].Metadata["collection"] = "archive"
			require.NoError(t, vectors.Upsert(t.Context(), "", chunks))
		}

		filter := domain.VectorFilter{Collection: "archive"}
		ret := retriever.NewRetriever(tracing.WrapVectorStore(vectors, "postgresql"), nil, 0.7, 2)
		for k, wantLocal := range map[int][]string{1: {"tied-5"}, 2: {"tied-5", "tied-2"}, 4: {"tied-5", "tied-2", "tied-9", "tied-10"}} {
			t.Run(fmt.Sprintf("K=%d", k), func(t *testing.T) {
				tx, err := c.Pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
				require.NoError(t, err)
				defer func() { _ = tx.Rollback(context.Background()) }()
				want := exhaustiveQuerySnapshot(t, tx, query, 3, k, filter)
				require.Len(t, want, k)
				require.Equal(t, domain.ChunkID("tied-2"), want[0].Chunk.ID)
				for _, chunk := range want {
					require.Equal(t, 1.0, chunk.Score)
				}
				direct, report, err := vectors.QueryFilteredDetailed(t.Context(), query, k, filter)
				require.NoError(t, err)
				require.Equal(t, SearchStrategyExact, report.Strategy)
				requireExactScoredParity(t, want, direct)

				local, err := ret.RetrieveWithEmbedding(t.Context(), query, retriever.RetrievalModeLocal, target, k, filter)
				require.NoError(t, err)
				require.Equal(t, retriever.RetrievalModeLocal, local.Mode)
				requireExactScoredParity(t, routedFirstSnapshot(t, tx, query, 3, k, filter, target), local.Chunks)
				var got []string
				for _, sc := range local.Chunks {
					got = append(got, string(sc.Chunk.ID))
				}
				require.Equal(t, wantLocal, got)
			})
		}
	})

	t.Run("IndexRolloutDisabledAndConcurrentPrebuild", func(t *testing.T) {
		c, dbURL := isolatedVectorDatabase(t, baseURL)
		// Initialize base vector schema with feature disabled (exactScopeMax=0).
		disabledStore, storeErr := NewVectorStore(t.Context(), c, 3)
		require.NoError(t, storeErr)

		docID := uuid.NewString()
		seedCompletedDocument(t, c, docID, "report", "rollout")
		require.NoError(t, disabledStore.Upsert(t.Context(), "", []domain.Chunk{
			{ID: "r1", DocumentID: domain.DocumentID(docID), Index: 0, Text: "rollout-1", Embedding: []float32{1, 0, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "rollout"}},
			{ID: "r2", DocumentID: domain.DocumentID(docID), Index: 1, Text: "rollout-2", Embedding: []float32{0.9, 0.1, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "rollout"}},
		}))

		// Simulate an upgrade on a populated table at exactScopeMax=0 while a writer holds RowExclusiveLock:
		// startup must skip composite index creation and must not block on ShareLock.
		writerTx, wErr := c.Pool.Begin(t.Context())
		require.NoError(t, wErr)
		defer func() { _ = writerTx.Rollback(context.Background()) }()
		_, updErr := writerTx.Exec(t.Context(), `UPDATE chunk_vectors SET text='updating' WHERE chunk_id='r1'`)
		require.NoError(t, updErr)

		upgradeCtx, cancelUpgrade := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancelUpgrade()
		_, storeErr = NewVectorStore(upgradeCtx, c, 3, WithExactScopeMax(0))
		require.NoError(t, storeErr)
		require.NoError(t, writerTx.Commit(t.Context()))

		var compositeCount int
		require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_indexes WHERE tablename='chunk_vectors' AND indexname IN ('idx_chunk_vectors_collection_doc_type','idx_chunk_vectors_doc_type_document_id')`).Scan(&compositeCount))
		require.Zero(t, compositeCount)

		// Hold a writer open so PostgreSQL waits during the concurrent build.
		writeClient, wcErr := NewClient(t.Context(), dbURL)
		require.NoError(t, wcErr)
		t.Cleanup(func() { require.NoError(t, writeClient.Close(context.Background())) })
		prebuildWriter, wErr := writeClient.Pool.Begin(t.Context())
		require.NoError(t, wErr)
		defer func() { _ = prebuildWriter.Rollback(context.Background()) }()
		_, updErr = prebuildWriter.Exec(t.Context(), `UPDATE chunk_vectors SET token_count=2 WHERE chunk_id='r1'`)
		require.NoError(t, updErr)

		buildCtx, cancelBuild := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancelBuild()
		buildErr := make(chan error, 1)
		go func() {
			_, err := NewVectorStore(buildCtx, c, 3, WithExactScopeMax(10))
			buildErr <- err
		}()
		require.Eventually(t, func() bool {
			var waiting bool
			err := c.Pool.QueryRow(buildCtx, `SELECT EXISTS (
				SELECT FROM pg_stat_activity
				WHERE datname=current_database() AND wait_event_type='Lock'
				  AND query LIKE 'CREATE INDEX CONCURRENTLY%chunk_vectors%'
			)`).Scan(&waiting)
			return err == nil && waiting
		}, 5*time.Second, 20*time.Millisecond)
		writeCtx, cancelWrite := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancelWrite()
		_, updErr = c.Pool.Exec(writeCtx, `UPDATE chunk_vectors SET token_count=3 WHERE chunk_id='r2'`)
		require.NoError(t, updErr)
		admitCtx, cancelAdmission := context.WithTimeout(t.Context(), time.Second)
		defer cancelAdmission()
		accepted, admitErr := writeClient.AcceptDocument(admitCtx, jobsRequest("document accepted during optional index build"))
		require.NoError(t, admitErr)
		require.Equal(t, domain.AcceptAccepted, accepted.Outcome)
		require.NoError(t, prebuildWriter.Commit(t.Context()))
		require.NoError(t, <-buildErr)

		var validCount int
		require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_index i JOIN pg_class idx ON idx.oid=i.indexrelid WHERE i.indrelid='chunk_vectors'::regclass AND idx.relname IN ('idx_chunk_vectors_collection_doc_type','idx_chunk_vectors_doc_type_document_id') AND i.indisvalid`).Scan(&validCount))
		require.Equal(t, 2, validCount)

		// Cancel a concurrent build of the intended definition while a writer keeps it waiting.
		_, dropErr := c.Pool.Exec(t.Context(), `DROP INDEX CONCURRENTLY idx_chunk_vectors_collection_doc_type`)
		require.NoError(t, dropErr)
		interruptedWriter, beginErr := writeClient.Pool.Begin(t.Context())
		require.NoError(t, beginErr)
		defer func() { _ = interruptedWriter.Rollback(context.Background()) }()
		_, updateErr := interruptedWriter.Exec(t.Context(), `UPDATE chunk_vectors SET token_count=4 WHERE chunk_id='r1'`)
		require.NoError(t, updateErr)
		interruptedCtx, cancelInterrupted := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancelInterrupted()
		interrupted := make(chan error, 1)
		go func() {
			_, interruptedErr := NewVectorStore(interruptedCtx, c, 3, WithExactScopeMax(10))
			interrupted <- interruptedErr
		}()
		var builderPID int32
		require.Eventually(t, func() bool {
			err := c.Pool.QueryRow(interruptedCtx, `SELECT pid FROM pg_stat_activity
				WHERE datname=current_database() AND wait_event_type='Lock'
				  AND query LIKE 'CREATE INDEX CONCURRENTLY%chunk_vectors%'
				  AND EXISTS (SELECT FROM pg_index
				              WHERE indexrelid=to_regclass('idx_chunk_vectors_collection_doc_type') AND NOT indisvalid)`).Scan(&builderPID)
			return err == nil
		}, 5*time.Second, 20*time.Millisecond)
		var canceled bool
		require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT pg_cancel_backend($1)`, builderPID).Scan(&canceled))
		require.True(t, canceled)
		interruptedErr := <-interrupted
		var pgErr *pgconn.PgError
		require.ErrorAs(t, interruptedErr, &pgErr)
		require.Equal(t, "57014", pgErr.Code)
		require.ErrorContains(t, interruptedErr, "inspect")
		require.NotContains(t, interruptedErr.Error(), "DROP INDEX")
		require.NoError(t, interruptedWriter.Rollback(t.Context()))

		_, failErr := NewVectorStore(t.Context(), c, 3, WithExactScopeMax(10))
		require.Error(t, failErr)
		require.Contains(t, failErr.Error(), "idx_chunk_vectors_collection_doc_type")
		require.Contains(t, failErr.Error(), `DROP INDEX CONCURRENTLY "public"."idx_chunk_vectors_collection_doc_type"`)
		require.Contains(t, failErr.Error(), "CREATE INDEX CONCURRENTLY")
		require.Contains(t, failErr.Error(), `ON "public"."chunk_vectors"`)

		_, dropInvalidErr := c.Pool.Exec(t.Context(), `DROP INDEX CONCURRENTLY IF EXISTS idx_chunk_vectors_collection_doc_type`)
		require.NoError(t, dropInvalidErr)
		rebuiltStore, rebuildErr := NewVectorStore(t.Context(), c, 3, WithExactScopeMax(10))
		require.NoError(t, rebuildErr)
		got, rpt, qErr := rebuiltStore.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 5, domain.VectorFilter{Collection: "rollout"})
		require.NoError(t, qErr)
		require.Equal(t, SearchStrategyExact, rpt.Strategy)
		require.Len(t, got, 2)
	})

	t.Run("IndexRolloutServingRoleDuringOwnerPrebuild", func(t *testing.T) {
		c, dbURL := isolatedVectorDatabase(t, baseURL)
		_, err := NewVectorStore(t.Context(), c, 3)
		require.NoError(t, err)
		role := pgx.Identifier{pgtest.Role(t, dbURL, "exact_scope_service")}.Sanitize()
		_, err = c.Pool.Exec(t.Context(), `CREATE ROLE `+role+`;
			GRANT USAGE ON SCHEMA public TO `+role+`;
			GRANT SELECT, INSERT, UPDATE, DELETE ON chunk_vectors TO `+role)
		require.NoError(t, err)
		service := grantRoleClient(t, dbURL, "SET SESSION AUTHORIZATION "+role)

		writer, err := c.Pool.Begin(t.Context())
		require.NoError(t, err)
		defer func() { _ = writer.Rollback(context.Background()) }()
		_, err = writer.Exec(t.Context(), `LOCK TABLE chunk_vectors IN ROW EXCLUSIVE MODE`)
		require.NoError(t, err)

		buildCtx, cancelBuild := context.WithTimeout(t.Context(), 20*time.Second)
		buildDone := make(chan struct{})
		var buildErr error
		go func() {
			defer close(buildDone)
			_, buildErr = c.Pool.Exec(buildCtx, `CREATE INDEX CONCURRENTLY idx_chunk_vectors_collection_doc_type
				ON public.chunk_vectors USING btree (collection, doc_type, document_id)`)
		}()
		defer func() {
			cancelBuild()
			<-buildDone
		}()

		const progress = `SELECT EXISTS (SELECT FROM pg_stat_progress_create_index
			WHERE datname = current_database() AND index_relid = to_regclass('public.idx_chunk_vectors_collection_doc_type'))`
		require.Eventually(t, func() bool {
			var building bool
			queryErr := c.Pool.QueryRow(buildCtx, progress).Scan(&building)
			return queryErr == nil && building
		}, 7*time.Second, 20*time.Millisecond)
		var serviceSeesBuild bool
		require.NoError(t, service.Pool.QueryRow(buildCtx, progress).Scan(&serviceSeesBuild))
		require.False(t, serviceSeesBuild)

		_, startupErr := NewVectorStore(buildCtx, service, 3, WithExactScopeMax(8))
		require.Error(t, startupErr)
		require.NotContains(t, startupErr.Error(), "DROP INDEX")
		require.ErrorContains(t, startupErr, "pg_read_all_stats")

		require.NoError(t, writer.Rollback(t.Context()))
		<-buildDone
		require.NoError(t, buildErr)
		_, err = c.Pool.Exec(t.Context(), `CREATE INDEX CONCURRENTLY idx_chunk_vectors_doc_type_document_id
			ON public.chunk_vectors USING btree (doc_type, document_id)`)
		require.NoError(t, err)
		_, err = NewVectorStore(t.Context(), service, 3, WithExactScopeMax(8))
		require.NoError(t, err)
	})

	t.Run("IndexRolloutRejectsConflictingObjects", func(t *testing.T) {
		for _, tc := range []struct {
			name, ddl, diagnostic string
		}{
			{"foreign_unique_index", `CREATE TABLE application_records(seq int); CREATE UNIQUE INDEX idx_chunk_vectors_collection_doc_type ON application_records(seq)`, "object-name conflict"},
			{"table_with_index_name", `CREATE TABLE idx_chunk_vectors_collection_doc_type(seq int)`, "object-name conflict"},
			{"wrong_keys", `CREATE INDEX idx_chunk_vectors_collection_doc_type ON chunk_vectors(token_count)`, "incompatible definition"},
			{"partial_index", `CREATE INDEX idx_chunk_vectors_doc_type_document_id ON chunk_vectors(doc_type, document_id) WHERE false`, "incompatible definition"},
			{"extra_key", `CREATE INDEX idx_chunk_vectors_doc_type_document_id ON chunk_vectors(doc_type, document_id, token_count DESC)`, "incompatible definition"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c, _ := isolatedVectorDatabase(t, baseURL)
				_, initErr := NewVectorStore(t.Context(), c, 3)
				require.NoError(t, initErr)
				_, ddlErr := c.Pool.Exec(t.Context(), tc.ddl)
				require.NoError(t, ddlErr)
				_, startupErr := NewVectorStore(t.Context(), c, 3, WithExactScopeMax(10))
				require.ErrorContains(t, startupErr, tc.diagnostic)
				require.NotContains(t, startupErr.Error(), "DROP INDEX")
			})
		}
	})

	t.Run("IndexRolloutResolvesVectorTableSchema", func(t *testing.T) {
		c, dbURL := isolatedVectorDatabase(t, baseURL)
		_, initErr := NewVectorStore(t.Context(), c, 3)
		require.NoError(t, initErr)
		_, ddlErr := c.Pool.Exec(t.Context(), `CREATE SCHEMA "vector scope";
			ALTER TABLE chunk_vectors SET SCHEMA "vector scope";
			CREATE TABLE application_records(seq int);
			CREATE UNIQUE INDEX idx_chunk_vectors_collection_doc_type ON application_records(seq)`)
		require.NoError(t, ddlErr)
		scoped, connectErr := NewClient(t.Context(), dbURL, func(config *pgxpool.Config) {
			config.ConnConfig.RuntimeParams["search_path"] = `"vector scope", public`
		})
		require.NoError(t, connectErr)
		t.Cleanup(func() { require.NoError(t, scoped.Close(context.Background())) })

		var schema string
		require.NoError(t, scoped.Pool.QueryRow(t.Context(), `SELECT current_schema()`).Scan(&schema))
		require.Equal(t, "vector scope", schema)
		_, startupErr := NewVectorStore(t.Context(), scoped, 3, WithExactScopeMax(10))
		require.NoError(t, startupErr)
		var count int
		require.NoError(t, scoped.Pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_indexes
			WHERE schemaname='vector scope' AND tablename='chunk_vectors'
			  AND indexname IN ('idx_chunk_vectors_collection_doc_type','idx_chunk_vectors_doc_type_document_id')`).Scan(&count))
		require.Equal(t, 2, count)
	})

	t.Run("DenseDistractorsRareCollectionAndApproximateRecall", func(t *testing.T) {
		c, dbURL := isolatedVectorDatabase(t, baseURL)
		hnswStore, storeErr := NewVectorStore(t.Context(), c, 3)
		require.NoError(t, storeErr)
		exactStore, storeErr := NewVectorStore(t.Context(), c, 3, WithExactScopeMax(20))
		require.NoError(t, storeErr)

		distractorDoc := uuid.NewString()
		rareDoc := uuid.NewString()
		mediumDoc := uuid.NewString()
		seedCompletedDocument(t, c, distractorDoc, "report", "shared")
		seedCompletedDocument(t, c, rareDoc, "report", "shared")
		seedCompletedDocument(t, c, mediumDoc, "report", "medium")

		seedTx, seedErr := c.Pool.Begin(t.Context())
		require.NoError(t, seedErr)
		defer func() { _ = seedTx.Rollback(context.Background()) }()
		_, execErr := seedTx.Exec(t.Context(), `SET LOCAL statement_timeout = '2min'`)
		require.NoError(t, execErr)
		_, execErr = seedTx.Exec(t.Context(), `INSERT INTO chunk_vectors(chunk_id,document_id,chunk_index,doc_type,collection,text,token_count,embedding)
			SELECT 'dist-'||i,$1::uuid,i,'report','shared','distractor',1,('[1,'||((i%1000)*0.0001)||','||((i/1000)*0.0001)||']')::vector
			FROM generate_series(1,25000) i`, distractorDoc)
		require.NoError(t, execErr)
		require.NoError(t, seedTx.Commit(t.Context()))
		// Place six eligible chunks farther from the query than the dense distractors.
		_, execErr = c.Pool.Exec(t.Context(), `INSERT INTO chunk_vectors(chunk_id,document_id,chunk_index,doc_type,collection,text,token_count,embedding)
			SELECT 'rare-'||i,$1::uuid,i,'report','shared','rare',1,('['||(-0.8+i*0.05)||',0.3,0]')::vector
			FROM generate_series(1,6) i`, rareDoc)
		require.NoError(t, execErr)
		_, execErr = c.Pool.Exec(t.Context(), `INSERT INTO chunk_vectors(chunk_id,document_id,chunk_index,doc_type,collection,text,token_count,embedding)
			SELECT 'med-'||i,$1::uuid,i,'report','medium','medium',1,('['||(1.0-i*0.004)||','||(0.01+i*0.004)||',0]')::vector
			FROM generate_series(1,150) i`, mediumDoc)
		require.NoError(t, execErr)
		_, execErr = c.Pool.Exec(t.Context(), `ANALYZE chunk_vectors`)
		require.NoError(t, execErr)

		queryVec := []float32{1, 0, 0}
		rareIDs := make([]string, 0, 1000)
		for range 999 {
			rareIDs = append(rareIDs, uuid.NewString())
		}
		rareIDs = append(rareIDs, rareDoc)
		rareFilter := domain.VectorFilter{Collection: "shared", DocType: "report", DocumentIDs: rareIDs}
		mediumFilter := domain.VectorFilter{Collection: "medium", DocType: "report"}

		tx, txErr := c.Pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		require.NoError(t, txErr)
		defer func() { _ = tx.Rollback(context.Background()) }()
		wantRare := exhaustiveQuerySnapshot(t, tx, queryVec, 3, 10, rareFilter)
		require.Len(t, wantRare, 6)
		wantMedium := exhaustiveQuerySnapshot(t, tx, queryVec, 3, 10, mediumFilter)
		require.Len(t, wantMedium, 10)

		explainFilter := func(store *VectorStore, filter domain.VectorFilter) string {
			t.Helper()
			sqlQ, sqlArgs, ok := searchSQL("chunk_vectors", "[1,0,0]", 10, filter, store.exactScopeMax > 0)
			require.True(t, ok)
			plan, expErr := explainVectorPlan(t.Context(), store.client, `SET LOCAL hnsw.iterative_scan = strict_order`, "EXPLAIN "+sqlQ, sqlArgs...)
			require.NoError(t, expErr)
			return plan
		}

		// These settings make the planner choose idx_chunk_vectors_embedding.
		hnswForcedURL := withFixtureOptions(t, dbURL, "enable_seqscan=off&enable_sort=off")
		hnswForcedClient, fErr := NewClient(t.Context(), hnswForcedURL)
		require.NoError(t, fErr)
		t.Cleanup(func() { require.NoError(t, hnswForcedClient.Close(context.Background())) })
		hnswForcedStore, storeErr := NewVectorStore(t.Context(), hnswForcedClient, 3)
		require.NoError(t, storeErr)

		// The index would miss the listed chunks behind the distractors, so their
		// search is exact without the setting too. The same holds for a collection.
		require.Contains(t, explainFilter(hnswForcedStore, rareFilter), "idx_chunk_vectors_embedding")
		require.Contains(t, explainFilter(hnswForcedStore, mediumFilter), "idx_chunk_vectors_embedding")
		for _, store := range []*VectorStore{hnswForcedStore, hnswStore} {
			gotListed, rptListed, listErr := store.QueryFilteredDetailed(t.Context(), queryVec, 10, rareFilter)
			require.NoError(t, listErr)
			require.Equal(t, SearchStrategyExact, rptListed.Strategy)
			require.Equal(t, 6, rptListed.Candidates)
			requireExactScoredParity(t, wantRare, gotListed)
		}

		gotExactRare, rptExactRare, qErr := exactStore.QueryFilteredDetailed(t.Context(), queryVec, 10, rareFilter)
		require.NoError(t, qErr)
		require.Equal(t, SearchStrategyExact, rptExactRare.Strategy)
		require.Equal(t, SearchStatusOK, rptExactRare.Status)
		require.True(t, rptExactRare.Probed)
		require.Equal(t, 6, rptExactRare.Candidates)
		requireExactScoredParity(t, wantRare, gotExactRare)
		require.Equal(t, 1.0, recallAtK(wantRare, gotExactRare, 6))

		// Verify exact mode still achieves 100% recall under enable_seqscan=off&enable_sort=off,
		// also for the 150 chunks of a collection above the setting.
		exactForcedStore, storeErr := NewVectorStore(t.Context(), hnswForcedClient, 3, WithExactScopeMax(20))
		require.NoError(t, storeErr)
		gotExactForced, rptExactForced, qErr := exactForcedStore.QueryFilteredDetailed(t.Context(), queryVec, 10, rareFilter)
		require.NoError(t, qErr)
		require.Equal(t, SearchStrategyExact, rptExactForced.Strategy)
		require.Equal(t, SearchStatusOK, rptExactForced.Status)
		requireExactScoredParity(t, wantRare, gotExactForced)

		for _, store := range []*VectorStore{hnswStore, exactStore, hnswForcedStore, exactForcedStore} {
			gotMedium, rptMedium, mediumErr := store.QueryFilteredDetailed(t.Context(), queryVec, 10, mediumFilter)
			require.NoError(t, mediumErr)
			require.Equal(t, SearchReport{Strategy: SearchStrategyExact, Status: SearchStatusOK, ProbeAttempted: true, Probed: true, Candidates: 150}, rptMedium)
			requireExactScoredParity(t, wantMedium, gotMedium)
		}
	})

	t.Run("StoreWithFewerChunksThanAsked", func(t *testing.T) {
		c, _ := isolatedVectorDatabase(t, baseURL)
		docID := uuid.NewString()
		seedCompletedDocument(t, c, docID, "report", "small")
		v, storeErr := NewVectorStore(t.Context(), c, 3)
		require.NoError(t, storeErr)
		require.NoError(t, v.Upsert(t.Context(), "", []domain.Chunk{
			{ID: "only-1", DocumentID: domain.DocumentID(docID), Index: 0, Text: "one", Embedding: []float32{1, 0, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "small"}},
			{ID: "only-2", DocumentID: domain.DocumentID(docID), Index: 1, Text: "two", Embedding: []float32{0.8, 0.2, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "small"}},
		}))
		got, rpt, qErr := v.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 10, domain.VectorFilter{})
		require.NoError(t, qErr)
		require.Equal(t, SearchReport{Strategy: SearchStrategyExact, Status: SearchStatusOK, ProbeAttempted: true, Probed: true, Candidates: 2}, rpt)
		require.Len(t, got, 2)
	})

	t.Run("ProbeReportingAndShortCircuits", func(t *testing.T) {
		c, dbURL := isolatedVectorDatabase(t, baseURL)
		docID := uuid.NewString()
		seedCompletedDocument(t, c, docID, "report", "populated")
		vs, storeErr := NewVectorStore(t.Context(), c, 3, WithExactScopeMax(10))
		require.NoError(t, storeErr)
		require.NoError(t, vs.Upsert(t.Context(), "", []domain.Chunk{
			{ID: "p1", DocumentID: domain.DocumentID(docID), Index: 0, Text: "populated", Embedding: []float32{1, 0, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "populated"}},
		}))

		recorder := tracetest.NewSpanRecorder()
		prev := otel.GetTracerProvider()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
		otel.SetTracerProvider(tp)
		t.Cleanup(func() {
			otel.SetTracerProvider(prev)
			require.NoError(t, tp.Shutdown(context.Background()))
		})

		// Zero matches on an enabled filtered probe: Probed=true and Candidates=0 is measured.
		gotZero, rptZero, qErr := vs.QueryFilteredDetailed(metrics.WithService(t.Context(), metrics.NewService(nil)), []float32{1, 0, 0}, 5, domain.VectorFilter{Collection: "missing"})
		require.NoError(t, qErr)
		require.Empty(t, gotZero)
		require.Equal(t, SearchStrategyExact, rptZero.Strategy)
		require.Equal(t, SearchStatusOK, rptZero.Status)
		require.True(t, rptZero.ProbeAttempted)
		require.True(t, rptZero.Probed)
		require.Zero(t, rptZero.Candidates)

		ctxZero, spanZero := otel.Tracer("test").Start(metrics.WithService(t.Context(), metrics.NewService(nil)), "zero-match-span")
		_, rptSpanZero, zErr := vs.QueryFilteredDetailed(ctxZero, []float32{1, 0, 0}, 5, domain.VectorFilter{Collection: "missing"})
		require.NoError(t, zErr)
		require.True(t, rptSpanZero.Probed)
		spanZero.End()
		ended := recorder.Ended()
		lastSpan := ended[len(ended)-1]
		var foundCandidates bool
		var recordedCandidates int64
		for _, attr := range lastSpan.Attributes() {
			if attr.Key == "quarry.vector.scope_candidates" {
				foundCandidates = true
				recordedCandidates = attr.Value.AsInt64()
			}
		}
		require.True(t, foundCandidates)
		require.Zero(t, recordedCandidates)

		// Short-circuits before SQL: empty allowlist & invalid-only UUID list.
		for _, f := range []domain.VectorFilter{
			{DocumentIDs: []string{}},
			{DocumentIDs: []string{"not-a-uuid"}},
		} {
			gotShort, rptShort, sErr := vs.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 5, f)
			require.NoError(t, sErr)
			require.Empty(t, gotShort)
			require.Empty(t, rptShort.Strategy)
			require.Equal(t, SearchStatusOK, rptShort.Status)
			require.False(t, rptShort.ProbeAttempted)
			require.False(t, rptShort.Probed)
			require.Zero(t, rptShort.Candidates)
		}

		// Invalid topK short-circuit before SQL returns SearchStatusError.
		_, rptTopK, topKErr := vs.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 10001, domain.VectorFilter{Collection: "populated"})
		require.Error(t, topKErr)
		require.Empty(t, rptTopK.Strategy)
		require.Equal(t, SearchStatusError, rptTopK.Status)
		require.False(t, rptTopK.ProbeAttempted)
		require.False(t, rptTopK.Probed)

		// Failed count query against populated table must NOT publish scope_candidates=0.
		closedCountClient, ccErr := NewClient(t.Context(), dbURL)
		require.NoError(t, ccErr)
		t.Cleanup(func() { require.NoError(t, closedCountClient.Close(context.Background())) })
		brokenVS, bvErr := NewVectorStore(t.Context(), closedCountClient, 3, WithExactScopeMax(10))
		require.NoError(t, bvErr)

		failSchemaClient, fsErr := NewClient(t.Context(), dbURL)
		require.NoError(t, fsErr)
		t.Cleanup(func() { require.NoError(t, failSchemaClient.Close(context.Background())) })
		_, renameErr := failSchemaClient.Pool.Exec(t.Context(), `ALTER TABLE chunk_vectors RENAME TO hidden_chunk_vectors`)
		require.NoError(t, renameErr)

		ctxFailCount, spanFailCount := otel.Tracer("test").Start(metrics.WithService(t.Context(), metrics.NewService(nil)), "failed-probe-count")
		_, rptFailCount, fcErr := brokenVS.QueryFilteredDetailed(ctxFailCount, []float32{1, 0, 0}, 5, domain.VectorFilter{Collection: "populated"})
		spanFailCount.End()
		require.Error(t, fcErr)
		require.Equal(t, SearchStrategyProbe, rptFailCount.Strategy)
		require.Equal(t, SearchStatusError, rptFailCount.Status)
		require.True(t, rptFailCount.ProbeAttempted)
		require.False(t, rptFailCount.Probed)
		require.Zero(t, rptFailCount.Candidates)
		for _, sp := range recorder.Ended() {
			if sp.Name() != "failed-probe-count" {
				continue
			}
			for _, attr := range sp.Attributes() {
				require.NotEqual(t, "quarry.vector.scope_candidates", string(attr.Key))
			}
		}

		// A closed pool prevents the probe from being attempted.
		_, restoreErr := failSchemaClient.Pool.Exec(t.Context(), `ALTER TABLE hidden_chunk_vectors RENAME TO chunk_vectors`)
		require.NoError(t, restoreErr)
		require.NoError(t, closedCountClient.Close(t.Context()))
		ctxAcqFail, spanAcqFail := otel.Tracer("test").Start(metrics.WithService(t.Context(), metrics.NewService(nil)), "failed-acquire")
		_, rptAcqFail, acqErr := brokenVS.QueryFilteredDetailed(ctxAcqFail, []float32{1, 0, 0}, 5, domain.VectorFilter{Collection: "populated"})
		spanAcqFail.End()
		require.Error(t, acqErr)
		require.Equal(t, SearchStrategyProbe, rptAcqFail.Strategy)
		require.Equal(t, SearchStatusError, rptAcqFail.Status)
		require.False(t, rptAcqFail.ProbeAttempted)
		require.False(t, rptAcqFail.Probed)
		for _, sp := range recorder.Ended() {
			if sp.Name() != "failed-acquire" {
				continue
			}
			for _, attr := range sp.Attributes() {
				require.NotEqual(t, "quarry.vector.scope_candidates", string(attr.Key))
			}
		}
	})

	t.Run("PreservesPoolIsolationWhenSkippingProbe", func(t *testing.T) {
		tracer := &transactionSettingsTracer{}
		isoURL := withFixtureOptions(t, pgtest.Sibling(t, baseURL), "default_transaction_isolation=serializable")
		setupClient, scErr := NewClient(t.Context(), isoURL)
		require.NoError(t, scErr)
		t.Cleanup(func() { require.NoError(t, setupClient.Close(context.Background())) })
		require.NoError(t, setupClient.RunMigrations(t.Context()))
		initVS, ivErr := NewVectorStore(t.Context(), setupClient, 3, WithExactScopeMax(10))
		require.NoError(t, ivErr)
		docID := uuid.NewString()
		seedCompletedDocument(t, setupClient, docID, "report", "iso")
		require.NoError(t, initVS.Upsert(t.Context(), "", []domain.Chunk{
			{ID: "iso-1", DocumentID: domain.DocumentID(docID), Index: 0, Text: "serializable", Embedding: []float32{1, 0, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "iso"}},
		}))

		c, cErr := NewClient(t.Context(), isoURL, WithQueryTracer(tracer))
		require.NoError(t, cErr)
		t.Cleanup(func() { require.NoError(t, c.Close(context.Background())) })

		disabledVS, dErr := NewVectorStore(t.Context(), c, 3, WithExactScopeMax(0))
		require.NoError(t, dErr)
		enabledVS, eErr := NewVectorStore(t.Context(), c, 3, WithExactScopeMax(10))
		require.NoError(t, eErr)

		checkRuntimeIsolation := func(wantIsolation string, filter domain.VectorFilter, vs *VectorStore, wantProbed bool, wantChunks int) {
			t.Helper()
			tracer.settings = nil
			tracer.err = nil
			got, rpt, qErr := vs.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 5, filter)
			require.NoError(t, qErr)
			require.Len(t, got, wantChunks)
			require.Equal(t, wantProbed, rpt.Probed)
			require.Equal(t, wantProbed, rpt.ProbeAttempted)
			require.NoError(t, tracer.err)
			require.Equal(t, []string{wantIsolation, "on"}, tracer.settings)

			conn, acqErr := c.Pool.Acquire(t.Context())
			require.NoError(t, acqErr)
			defer conn.Release()
			var iso string
			require.NoError(t, conn.QueryRow(t.Context(), `SHOW transaction_isolation`).Scan(&iso))
			require.Equal(t, "serializable", iso)
		}

		stranger := domain.AuthorizedScope{TenantID: uuid.NewString(), PrincipalID: uuid.NewString()}
		checkRuntimeIsolation("serializable", domain.VectorFilter{Authorized: &stranger}, disabledVS, false, 0)
		checkRuntimeIsolation("repeatable read", domain.VectorFilter{Authorized: &stranger}, enabledVS, true, 0)
		for _, vs := range []*VectorStore{disabledVS, enabledVS} {
			checkRuntimeIsolation("repeatable read", domain.VectorFilter{}, vs, true, 1)
			checkRuntimeIsolation("repeatable read", domain.VectorFilter{Collection: "iso"}, vs, true, 1)
		}
	})

	t.Run("RejectsInvalidVectorsInBothStrategies", func(t *testing.T) {
		c, _ := isolatedVectorDatabase(t, baseURL)
		docID := uuid.NewString()
		seedCompletedDocument(t, c, docID, "report", "small")
		base, storeErr := NewVectorStore(t.Context(), c, 3)
		require.NoError(t, storeErr)
		require.NoError(t, base.Upsert(t.Context(), "", []domain.Chunk{
			{ID: "c1", DocumentID: domain.DocumentID(docID), Index: 0, Text: "one", Embedding: []float32{1, 0, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "small"}},
		}))

		exactStore, storeErr := NewVectorStore(t.Context(), c, 3, WithExactScopeMax(10))
		require.NoError(t, storeErr)
		invalidEmbeddings := [][]float32{
			nil,
			{},
			{1, 0},
			{1, 0, 0, 0},
			{0, 0, 0},
			{1, float32(math.NaN()), 0},
			{1, float32(math.Inf(1)), 0},
			{1, float32(math.Inf(-1)), 0},
		}
		filters := []domain.VectorFilter{
			{},
			{Collection: "small"},
			{Collection: "missing"},
			{DocumentIDs: []string{docID}},
			{DocumentIDs: []string{"invalid"}},
		}
		for _, vs := range []*VectorStore{base, exactStore} {
			for _, filter := range filters {
				for _, emb := range invalidEmbeddings {
					_, rpt, queryErr := vs.QueryFilteredDetailed(t.Context(), emb, 5, filter)
					require.Error(t, queryErr)
					require.Equal(t, SearchStatusError, rpt.Status)
					require.Empty(t, rpt.Strategy)
					require.False(t, rpt.ProbeAttempted)
					require.False(t, rpt.Probed)
				}
			}
		}
	})

	t.Run("ConcurrentDeletionConsistentSnapshot", func(t *testing.T) {
		tracer := &probePauseTracer{}
		c, _ := isolatedVectorDatabase(t, baseURL, WithQueryTracer(tracer))

		for _, tc := range []struct {
			name      string
			threshold int
			docs      int
		}{
			{"below the setting", 5, 3},
			{"above the setting", 2, 4},
		} {
			t.Run(tc.name, func(t *testing.T) {
				vs, storeErr := NewVectorStore(t.Context(), c, 3, WithExactScopeMax(tc.threshold))
				require.NoError(t, storeErr)
				collection := "snap-" + uuid.NewString()
				docIDs := make([]string, tc.docs)
				for i := range tc.docs {
					docIDs[i] = uuid.NewString()
					seedCompletedDocument(t, c, docIDs[i], "report", collection)
					require.NoError(t, vs.Upsert(t.Context(), "", []domain.Chunk{
						{ID: domain.ChunkID(fmt.Sprintf("%s-%d", collection, i)), DocumentID: domain.DocumentID(docIDs[i]), Index: 0, Text: "keep", Embedding: []float32{1, float32(i) * 0.01, 0}, Metadata: map[string]any{"doc_type": "report", "collection": collection}},
					}))
				}

				tracer.mu.Lock()
				tracer.onProbe = func() {
					require.NoError(t, c.DeleteDocument(context.Background(), domain.DocumentID(docIDs[0])))
				}
				tracer.mu.Unlock()

				got, rpt, qErr := vs.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 10, domain.VectorFilter{Collection: collection})
				require.NoError(t, qErr)
				require.Equal(t, SearchStrategyExact, rpt.Strategy)
				require.Len(t, got, tc.docs)

				after, _, qErr := vs.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 10, domain.VectorFilter{Collection: collection})
				require.NoError(t, qErr)
				require.Len(t, after, tc.docs-1)
			})
		}
	})

	t.Run("ExplainShapesAndIndexUsage", func(t *testing.T) {
		c, _ := isolatedVectorDatabase(t, baseURL)
		vs, storeErr := NewVectorStore(t.Context(), c, 3, WithExactScopeMax(20))
		require.NoError(t, storeErr)
		seedSearchVectors(t, c, 2000, 100)
		rareDoc := uuid.NewString()
		seedCompletedDocument(t, c, rareDoc, "brief", "rare")
		require.NoError(t, vs.Upsert(t.Context(), "", []domain.Chunk{
			{ID: "rare-1", DocumentID: domain.DocumentID(rareDoc), Index: 0, Text: "rare", Embedding: []float32{1, 0, 0}, Metadata: map[string]any{"doc_type": "brief", "collection": "rare"}},
		}))
		_, execErr := c.Pool.Exec(t.Context(), `ANALYZE chunk_vectors; ANALYZE documents`)
		require.NoError(t, execErr)

		explain := func(settings, sql string, args ...any) string {
			t.Helper()
			plan, planErr := explainVectorPlan(t.Context(), c, settings, "EXPLAIN (ANALYZE, BUFFERS) "+sql, args...)
			require.NoError(t, planErr)
			require.Zero(t, c.Pool.Stat().AcquiredConns())
			return plan
		}

		_, planErr := explainVectorPlan(t.Context(), c, "", "EXPLAIN SELECT * FROM missing_vector_plan_fixture")
		var pgErr *pgconn.PgError
		require.ErrorAs(t, planErr, &pgErr)
		require.Equal(t, "42P01", pgErr.Code)
		require.Zero(t, c.Pool.Stat().AcquiredConns())

		var compositeCount int
		require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_indexes WHERE tablename='chunk_vectors' AND indexname IN ('idx_chunk_vectors_collection_doc_type','idx_chunk_vectors_doc_type_document_id')`).Scan(&compositeCount))
		require.Equal(t, 2, compositeCount)

		for _, filter := range []domain.VectorFilter{
			{Collection: "rare"},
			{DocType: "brief"},
			{Collection: "rare", DocType: "brief"},
			{DocumentIDs: []string{rareDoc}},
			{Collection: "rare", DocumentIDs: []string{rareDoc}},
			{DocType: "brief", DocumentIDs: []string{rareDoc}},
			{Collection: "rare", DocType: "brief", DocumentIDs: []string{rareDoc}},
		} {
			probeQ, probeArgs, ok := probeSQL("chunk_vectors", 21, filter)
			require.True(t, ok)
			exactQ, exactArgs, ok := exactSQL("chunk_vectors", "[1,0,0]", 5, 21, filter)
			require.True(t, ok)
			searchQ, searchArgs, ok := searchSQL("chunk_vectors", "[1,0,0]", 5, filter, true)
			require.True(t, ok)

			// Default planner settings must avoid HNSW on probe/exact and keep Limit.
			defProbe := explain("", probeQ, probeArgs...)
			defExact := explain("", exactQ, exactArgs...)
			require.Contains(t, defProbe, "Limit")
			require.NotContains(t, defProbe, "idx_chunk_vectors_embedding")
			require.Contains(t, defExact, "CTE candidates")
			require.NotContains(t, defExact, "idx_chunk_vectors_embedding")

			// Even with seqscan/sort penalized, exactSQL must never touch HNSW, while searchSQL uses HNSW.
			const penalizedSetup = `SET LOCAL enable_seqscan = off; SET LOCAL enable_sort = off`
			probePlan := explain(penalizedSetup, probeQ, probeArgs...)
			t.Logf("PROBE EXPLAIN %+v:\n%s", filter, probePlan)
			require.Contains(t, probePlan, "Limit")
			require.NotContains(t, probePlan, "idx_chunk_vectors_embedding")
			require.Contains(t, probePlan, "idx_chunk_vectors_")

			exactPlan := explain(penalizedSetup, exactQ, exactArgs...)
			t.Logf("EXACT EXPLAIN %+v:\n%s", filter, exactPlan)
			require.NotContains(t, exactPlan, "idx_chunk_vectors_embedding")
			require.Contains(t, exactPlan, "CTE candidates")
			require.Contains(t, exactPlan, "Sort")

			searchPlan := explain(penalizedSetup, searchQ, searchArgs...)
			require.Contains(t, searchPlan, "idx_chunk_vectors_embedding")
		}
	})

	t.Run("CancellationTimeoutsAndPoolDefaults", func(t *testing.T) {
		setupClient, dbURL := isolatedVectorDatabase(t, baseURL)
		baseSetup, storeErr := NewVectorStore(t.Context(), setupClient, 3)
		require.NoError(t, storeErr)

		docID := uuid.NewString()
		seedCompletedDocument(t, setupClient, docID, "report", "timeout-scope")
		chunks := make([]domain.Chunk, 0, 10)
		for i := range 10 {
			chunks = append(chunks, domain.Chunk{
				ID:         domain.ChunkID(fmt.Sprintf("t-%d", i)),
				DocumentID: domain.DocumentID(docID),
				Index:      i,
				Text:       "timeout",
				TokenCount: 1,
				Embedding:  []float32{1, float32(i) * 0.01, 0},
				Metadata:   map[string]any{"doc_type": "report", "collection": "timeout-scope"},
			})
		}
		require.NoError(t, baseSetup.Upsert(t.Context(), "", chunks))

		// An empty wantScan stands for the default of the server, which pgvector 1.0
		// changed to the value that a search sets. Only the source of the setting
		// then tells whether a search left it behind.
		checkPoolDefaults := func(t *testing.T, poolClient *Client, wantTimeout, wantScan, wantScanTuples, wantLocale string) {
			t.Helper()
			conn, acquireErr := poolClient.Pool.Acquire(t.Context())
			require.NoError(t, acquireErr)
			defer conn.Release()
			// An unused or replaced connection may not have loaded pgvector yet.
			_, loadErr := conn.Exec(t.Context(), `LOAD 'vector'`)
			require.NoError(t, loadErr)
			var st, hnswScan, scanSource, hnswScanTuples, lc string
			require.NoError(t, conn.QueryRow(t.Context(), `SHOW statement_timeout`).Scan(&st))
			require.NoError(t, conn.QueryRow(t.Context(),
				`SELECT setting, source FROM pg_settings WHERE name='hnsw.iterative_scan'`).Scan(&hnswScan, &scanSource))
			require.NoError(t, conn.QueryRow(t.Context(), `SHOW hnsw.max_scan_tuples`).Scan(&hnswScanTuples))
			require.NoError(t, conn.QueryRow(t.Context(), `SHOW lc_messages`).Scan(&lc))
			require.Equal(t, wantTimeout, st)
			if wantScan == "" {
				require.Equal(t, "default", scanSource, "hnsw.iterative_scan is %s", hnswScan)
			} else {
				require.Equal(t, wantScan, hnswScan)
			}
			require.Equal(t, wantScanTuples, hnswScanTuples)
			if wantLocale != "" {
				require.Equal(t, wantLocale, lc)
			}
		}

		t.Run("canceled context", func(t *testing.T) {
			vs, vErr := NewVectorStore(t.Context(), setupClient, 3, WithExactScopeMax(20))
			require.NoError(t, vErr)
			m := metrics.NewService(nil)
			ctx, cancel := context.WithCancel(metrics.WithService(t.Context(), m))
			cancel()
			_, rpt, qErr := vs.QueryFilteredDetailed(ctx, []float32{1, 0, 0}, 5, domain.VectorFilter{Collection: "timeout-scope"})
			require.ErrorIs(t, qErr, context.Canceled)
			require.NotErrorIs(t, qErr, context.DeadlineExceeded)
			require.Equal(t, SearchStatusCanceled, rpt.Status)
			checkPoolDefaults(t, setupClient, "30s", "", "20000", "")
		})

		t.Run("expired deadline", func(t *testing.T) {
			vs, vErr := NewVectorStore(t.Context(), setupClient, 3, WithExactScopeMax(20))
			require.NoError(t, vErr)
			m := metrics.NewService(nil)
			ctx, cancel := context.WithDeadline(metrics.WithService(t.Context(), m), time.Now().Add(-time.Millisecond))
			defer cancel()
			_, rpt, qErr := vs.QueryFilteredDetailed(ctx, []float32{1, 0, 0}, 5, domain.VectorFilter{Collection: "timeout-scope"})
			require.ErrorIs(t, qErr, context.DeadlineExceeded)
			require.Equal(t, SearchStatusTimeout, rpt.Status)
			checkPoolDefaults(t, setupClient, "30s", "", "20000", "")
		})

		t.Run("in-flight caller cancel under conflicting lock", func(t *testing.T) {
			waitURL := withFixtureOptions(t, dbURL, "statement_timeout=5000&application_name=cancel-wait-worker")
			waitClient, wcErr := NewClient(t.Context(), waitURL)
			require.NoError(t, wcErr)
			t.Cleanup(func() { require.NoError(t, waitClient.Close(context.Background())) })
			vs, vErr := NewVectorStore(t.Context(), waitClient, 3, WithExactScopeMax(20))
			require.NoError(t, vErr)

			lockerTx, lockErr := setupClient.Pool.Begin(t.Context())
			require.NoError(t, lockErr)
			defer func() { _ = lockerTx.Rollback(context.Background()) }()
			_, execErr := lockerTx.Exec(t.Context(), `LOCK TABLE chunk_vectors IN ACCESS EXCLUSIVE MODE`)
			require.NoError(t, execErr)

			ctx, cancel := context.WithCancel(metrics.WithService(t.Context(), metrics.NewService(nil)))
			defer cancel()
			type res struct {
				rpt SearchReport
				err error
			}
			done := make(chan res, 1)
			go func() {
				_, rpt, qErr := vs.QueryFilteredDetailed(ctx, []float32{1, 0, 0}, 5, domain.VectorFilter{Collection: "timeout-scope"})
				done <- res{rpt: rpt, err: qErr}
			}()

			require.Eventually(t, func() bool {
				var waiting bool
				err := setupClient.Pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
					WHERE datname=current_database() AND application_name='cancel-wait-worker' AND wait_event_type='Lock')`).Scan(&waiting)
				return err == nil && waiting
			}, 5*time.Second, 10*time.Millisecond)
			cancel()

			out := <-done
			require.ErrorIs(t, out.err, context.Canceled)
			require.NotErrorIs(t, out.err, context.DeadlineExceeded)
			require.Equal(t, SearchStatusCanceled, out.rpt.Status)
			require.True(t, out.rpt.ProbeAttempted)
			require.False(t, out.rpt.Probed)
			require.NoError(t, lockerTx.Rollback(t.Context()))
			checkPoolDefaults(t, waitClient, "5s", "", "20000", "")
		})

		t.Run("deterministic lock timeout across locales and modes", func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			prevTP := otel.GetTracerProvider()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			otel.SetTracerProvider(tp)
			t.Cleanup(func() {
				otel.SetTracerProvider(prevTP)
				require.NoError(t, tp.Shutdown(context.Background()))
			})

			stranger := domain.AuthorizedScope{TenantID: uuid.NewString(), PrincipalID: uuid.NewString()}
			for _, tc := range []struct {
				name     string
				locale   string
				filter   domain.VectorFilter
				wantStat SearchStrategy
			}{
				{"C grants", "C", domain.VectorFilter{Authorized: &stranger}, SearchStrategyHNSW},
				{"C unfiltered", "C", domain.VectorFilter{}, SearchStrategyProbe},
				{"C collection", "C", domain.VectorFilter{Collection: "timeout-scope"}, SearchStrategyProbe},
				{"es_ES grants", "es_ES.utf8", domain.VectorFilter{Authorized: &stranger}, SearchStrategyHNSW},
				{"es_ES unfiltered", "es_ES.utf8", domain.VectorFilter{}, SearchStrategyProbe},
				{"es_ES collection", "es_ES.utf8", domain.VectorFilter{Collection: "timeout-scope"}, SearchStrategyProbe},
			} {
				t.Run(tc.name, func(t *testing.T) {
					options := "statement_timeout=250&hnsw.iterative_scan=relaxed_order&hnsw.max_scan_tuples=7777&lc_messages=" + tc.locale
					timeoutClient, cErr := NewClient(t.Context(), withFixtureOptions(t, dbURL, options))
					require.NoError(t, cErr)
					t.Cleanup(func() { require.NoError(t, timeoutClient.Close(context.Background())) })
					vs, vErr := NewVectorStore(t.Context(), timeoutClient, 3)
					require.NoError(t, vErr)

					// Verify server actually honors the requested locale on this PostgreSQL image.
					var activeLocale string
					require.NoError(t, timeoutClient.Pool.QueryRow(t.Context(), `SHOW lc_messages`).Scan(&activeLocale))
					require.Equal(t, tc.locale, activeLocale)

					lockerTx, lockErr := setupClient.Pool.Begin(t.Context())
					require.NoError(t, lockErr)
					defer func() { _ = lockerTx.Rollback(context.Background()) }()
					_, execErr := lockerTx.Exec(t.Context(), `LOCK TABLE chunk_vectors IN ACCESS EXCLUSIVE MODE`)
					require.NoError(t, execErr)

					type queryOutcome struct {
						rpt SearchReport
						err error
					}
					const workers = 8
					outcomes := make([]queryOutcome, workers)
					m := metrics.NewService(nil)
					var wg sync.WaitGroup
					for i := range workers {
						wg.Go(func() {
							qCtx, span := otel.Tracer("test").Start(metrics.WithService(t.Context(), m), "locked-timeout")
							_, rpt, qErr := vs.QueryFilteredDetailed(qCtx, []float32{1, 0, 0}, 5, tc.filter)
							span.End()
							outcomes[i] = queryOutcome{rpt: rpt, err: qErr}
						})
					}
					wg.Wait()

					for i, outcome := range outcomes {
						require.Error(t, outcome.err, "worker %d", i)
						require.ErrorIs(t, outcome.err, context.DeadlineExceeded, "worker %d", i)
						var pgErr *pgconn.PgError
						require.ErrorAs(t, outcome.err, &pgErr, "worker %d", i)
						require.Equal(t, "57014", pgErr.Code, "worker %d", i)
						if tc.locale == "C" {
							require.Contains(t, pgErr.Message, "statement timeout")
						} else {
							require.NotContains(t, pgErr.Message, "statement timeout")
						}
						require.Equal(t, SearchStatusTimeout, outcome.rpt.Status, "worker %d", i)
						require.Equal(t, tc.wantStat, outcome.rpt.Strategy, "worker %d", i)
						require.Equal(t, tc.wantStat == SearchStrategyProbe, outcome.rpt.ProbeAttempted, "worker %d", i)
						require.False(t, outcome.rpt.Probed, "worker %d", i)
					}

					var out strings.Builder
					require.NoError(t, m.Registry.WriteText(&out))
					require.Contains(t, out.String(), fmt.Sprintf(`quarry_pgvector_search_total{strategy=%q,status="timeout"} %d`, tc.wantStat, workers))

					for _, sp := range recorder.Ended() {
						if sp.Name() != "locked-timeout" {
							continue
						}
						for _, attr := range sp.Attributes() {
							require.NotEqual(t, "quarry.vector.scope_candidates", string(attr.Key))
						}
					}

					// Release conflicting lock and verify pooled connection reuse succeeds and settings stay intact.
					require.NoError(t, lockerTx.Rollback(t.Context()))
					reuseGot, reuseRpt, reuseErr := vs.QueryFilteredDetailed(metrics.WithService(t.Context(), m), []float32{1, 0, 0}, 5, tc.filter)
					require.NoError(t, reuseErr)
					wantStatus, wantHits := SearchStatusOK, 5
					if tc.filter.Authorized != nil { // The stranger may read nothing.
						wantStatus, wantHits = SearchStatusPartial, 0
					}
					require.Equal(t, wantStatus, reuseRpt.Status)
					require.Len(t, reuseGot, wantHits)
					checkPoolDefaults(t, timeoutClient, "250ms", "relaxed_order", "7777", tc.locale)
				})
			}
		})
	})

	t.Run("IntegrationWithRetrieverAndTelemetry", func(t *testing.T) {
		c, _ := isolatedVectorDatabase(t, baseURL)
		vs, storeErr := NewVectorStore(t.Context(), c, 3, WithExactScopeMax(20))
		require.NoError(t, storeErr)

		distractor := uuid.NewString()
		seedCompletedDocument(t, c, distractor, "report", "distractor")
		_, execErr := c.Pool.Exec(t.Context(), `INSERT INTO chunk_vectors(chunk_id,document_id,chunk_index,doc_type,collection,text,token_count,embedding)
			SELECT 'd-'||i,$1::uuid,i,'report','distractor','distractor',1,'[1,0.01,0]'::vector FROM generate_series(1,3000) i`, distractor)
		require.NoError(t, execErr)

		rareID := uuid.NewString()
		seedCompletedDocument(t, c, rareID, "report", "rare")
		rareChunk := domain.Chunk{ID: domain.ChunkID(uuid.NewString()), DocumentID: domain.DocumentID(rareID), Index: 0, Text: "Rare archive record.", TokenCount: 3, Embedding: []float32{1, 0, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "rare"}}
		require.NoError(t, c.InsertChunks(t.Context(), []domain.Chunk{rareChunk}))
		require.NoError(t, vs.Upsert(t.Context(), "", []domain.Chunk{rareChunk}))

		recorder := tracetest.NewSpanRecorder()
		prev := otel.GetTracerProvider()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
		otel.SetTracerProvider(tp)
		t.Cleanup(func() {
			otel.SetTracerProvider(prev)
			require.NoError(t, tp.Shutdown(context.Background()))
		})

		tracedStore := tracing.WrapVectorStore(vs, "postgresql")
		ret := retriever.NewRetriever(tracedStore, staticEmbedder{vec: []float32{1, 0, 0}}, 0.7, 5)
		m := metrics.NewService(nil)
		ctx := metrics.WithService(t.Context(), m)

		qc := &pipeline.QueryContext{
			OriginalQuery: "What is in the rare archive?",
			MaxChunks:     5,
			FilterDocType: "report",
			Collection:    "rare",
		}
		vis := Visibility{Pool: c.Pool, Collection: "rare", DocType: "report"}
		prevs := Previews{Pool: c.Pool, Collection: "rare", DocType: "report"}
		_, pipeErr := pipeline.RunRetrievalPipeline(ctx, qc, []pipeline.QueryStage{
			pipeline.NewDecomposeStage(),
			pipeline.NewRoutingStageWithScope(ret, vis, prevs),
			pipeline.NewRetrievalStageWithVisibility(ret, vis),
		})
		require.NoError(t, pipeErr)
		require.Len(t, qc.RetrievedChunks, 1)
		require.Equal(t, rareChunk.ID, qc.RetrievedChunks[0].Chunk.ID)

		var b strings.Builder
		require.NoError(t, m.Registry.WriteText(&b))
		require.Contains(t, b.String(), `quarry_pgvector_search_total{strategy="exact",status="ok"}`)

		var vectorSpans int
		for _, sp := range recorder.Ended() {
			if sp.Name() != "vector.query" {
				continue
			}
			vectorSpans++
			attrs := map[string]string{}
			for _, a := range sp.Attributes() {
				attrs[string(a.Key)] = a.Value.AsString()
			}
			require.Equal(t, "exact", attrs["quarry.vector.strategy"])
			require.Equal(t, "ok", attrs["quarry.vector.status"])
		}
		require.GreaterOrEqual(t, vectorSpans, 2)

		t.Run("LocalTopUpTieBreakParity", func(t *testing.T) {
			tieDocOther := uuid.NewString()
			tieDocLocal := uuid.NewString()
			_, insErr := c.Pool.Exec(t.Context(), `INSERT INTO documents(id,content,content_preview,status,doc_type,collection) VALUES
				($1,'Overview text','Overview text','completed','report','ties'),
				($2,'Cedar Facility operations report','Cedar Facility operations report','completed','report','ties')`, tieDocOther, tieDocLocal)
			require.NoError(t, insErr)

			chunk001 := domain.Chunk{ID: domain.ChunkID("00000000-0000-4000-8000-000000000001"), DocumentID: domain.DocumentID(tieDocOther), Index: 0, Text: "First tied record.", TokenCount: 3, Embedding: []float32{1, 0, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "ties"}}
			chunk002 := domain.Chunk{ID: domain.ChunkID("00000000-0000-4000-8000-000000000002"), DocumentID: domain.DocumentID(tieDocOther), Index: 1, Text: "Second tied record.", TokenCount: 3, Embedding: []float32{1, 0, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "ties"}}
			chunk003 := domain.Chunk{ID: domain.ChunkID("00000000-0000-4000-8000-000000000003"), DocumentID: domain.DocumentID(tieDocLocal), Index: 0, Text: "Cedar Facility tied record.", TokenCount: 4, Embedding: []float32{1, 0, 0}, Metadata: map[string]any{"doc_type": "report", "collection": "ties"}}

			require.NoError(t, c.InsertChunks(t.Context(), []domain.Chunk{chunk001, chunk002, chunk003}))
			require.NoError(t, vs.Upsert(t.Context(), "", []domain.Chunk{chunk001, chunk002, chunk003}))

			disabled, disabledErr := NewVectorStore(t.Context(), c, 3)
			require.NoError(t, disabledErr)
			fallback, fallbackErr := NewVectorStore(t.Context(), c, 3, WithExactScopeMax(1))
			require.NoError(t, fallbackErr)
			mem := memory.NewFakeVectorStore()
			require.NoError(t, mem.Upsert(t.Context(), "", []domain.Chunk{chunk001, chunk002, chunk003}))

			for _, tc := range []struct {
				name, system string
				store        domain.VectorStore
				want         []domain.ChunkID
			}{
				{"exact", "postgresql", vs, []domain.ChunkID{chunk003.ID, chunk001.ID}},
				{"above_the_setting", "postgresql", fallback, []domain.ChunkID{chunk003.ID, chunk001.ID}},
				{"postgres_disabled", "postgresql", disabled, []domain.ChunkID{chunk003.ID, chunk001.ID}},
				{"memory", "memory", mem, []domain.ChunkID{chunk003.ID, chunk001.ID}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					tieMetrics := metrics.NewService(nil)
					tieCtx := metrics.WithService(t.Context(), tieMetrics)
					tieRet := retriever.NewRetriever(tracing.WrapVectorStore(tc.store, tc.system), staticEmbedder{vec: []float32{1, 0, 0}}, 0.7, 2)
					tieQC := &pipeline.QueryContext{
						OriginalQuery: "What does Cedar Facility require?",
						AnswerMode:    domain.AnswerModeEvidence,
						MaxChunks:     2,
						FilterDocType: "report",
						Collection:    "ties",
					}
					tieVis := Visibility{Pool: c.Pool, Collection: "ties", DocType: "report"}
					tiePrevs := Previews{Pool: c.Pool, Collection: "ties", DocType: "report"}
					_, tiePipeErr := pipeline.RunRetrievalPipeline(tieCtx, tieQC, []pipeline.QueryStage{
						pipeline.NewDecomposeStage(),
						pipeline.NewRoutingStageWithScope(tieRet, tieVis, tiePrevs),
						pipeline.NewRetrievalStageWithVisibility(tieRet, tieVis),
					})
					require.NoError(t, tiePipeErr)
					require.Equal(t, "LOCAL", tieQC.RetrievalMode)
					require.Equal(t, tieDocLocal, tieQC.LocalDocumentID)
					require.Len(t, tieQC.RetrievedChunks, 2)
					require.Equal(t, tc.want, []domain.ChunkID{tieQC.RetrievedChunks[0].Chunk.ID, tieQC.RetrievedChunks[1].Chunk.ID})

					if tc.name == "exact" {
						var mb strings.Builder
						require.NoError(t, tieMetrics.Registry.WriteText(&mb))
						require.Contains(t, mb.String(), `quarry_pgvector_search_total{strategy="exact",status="ok"} 3`)

						txSnap, snapErr := c.Pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
						require.NoError(t, snapErr)
						defer func() { _ = txSnap.Rollback(context.Background()) }()
						wantTie := routedFirstSnapshot(t, txSnap, []float32{1, 0, 0}, 3, 2, domain.VectorFilter{Collection: "ties", DocType: "report"}, tieDocLocal)
						requireExactScoredParity(t, wantTie, tieQC.RetrievedChunks)
					}
				})
			}
		})
	})
}

type transactionSettingsTracer struct {
	settings []string
	err      error
}

type traceTransactionSettings struct{}

func (*transactionSettingsTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, traceTransactionSettings{}, strings.HasPrefix(data.SQL, "begin"))
}

func (b *transactionSettingsTracer) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	if ctx.Value(traceTransactionSettings{}) != true || data.Err != nil {
		return
	}
	// Use the physical connection to inspect the open transaction without
	// recursively invoking the tracer.
	rows, err := conn.PgConn().Exec(ctx, `SELECT current_setting('transaction_isolation'), current_setting('transaction_read_only')`).ReadAll()
	b.err = err
	if err == nil {
		b.settings = []string{string(rows[0].Rows[0][0]), string(rows[0].Rows[0][1])}
	}
}

type probePauseTracer struct {
	mu      sync.Mutex
	onProbe func()
}

type probeSpanKey struct{}

func (p *probePauseTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "SELECT count(*) FROM") {
		return context.WithValue(ctx, probeSpanKey{}, true)
	}
	return ctx
}

func (p *probePauseTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if active, ok := ctx.Value(probeSpanKey{}).(bool); ok && active {
		p.mu.Lock()
		fn := p.onProbe
		p.onProbe = nil
		p.mu.Unlock()
		if fn != nil {
			fn()
		}
	}
}

type staticEmbedder struct{ vec []float32 }

func (s staticEmbedder) Embed(context.Context, string) ([]float32, error) { return s.vec, nil }

func TestPgvectorReportsRankedVectorIdentity(t *testing.T) {
	c, _ := isolatedVectorDatabase(t, pgtest.StartVector(t), func(cfg *pgxpool.Config) { cfg.MaxConns = 1 })
	ctx := t.Context()
	vs, err := NewVectorStore(ctx, c, 3)
	require.NoError(t, err)
	// The statement for a store that is too large to be compared as a whole.
	throughIndex := func(t *testing.T, filter domain.VectorFilter) []domain.ScoredChunk {
		t.Helper()
		tx, err := c.Pool.BeginTx(t.Context(), pgx.TxOptions{BeginQuery: beginStoreSearchSQL})
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
		literal, err := vectorLiteral(retrievalQuery, 3)
		require.NoError(t, err)
		query, args := storeSQL("chunk_vectors", literal, 1, filter)
		missed := true
		got, err := scanCheckedChunks(t.Context(), tx, &missed, query, args...)
		require.NoError(t, err)
		require.False(t, missed)
		return got
	}
	for _, tc := range []struct {
		name                      string
		scoped, pending, required bool
		attempt                   *string
		historical                bool
	}{
		{name: "legacy untagged"},
		{name: "historical untagged", historical: true},
		{name: "incarnation required", required: true},
		{name: "published", scoped: true, attempt: new(uuid.NewString())},
		{name: "null attempt", scoped: true},
		{name: "pending", scoped: true, pending: true, attempt: new(uuid.NewString())},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			id, incarnation := uuid.NewString(), uuid.NewString()
			storedIncarnation := &incarnation
			if tc.historical {
				storedIncarnation = nil
				incarnation = id
			}
			_, err := c.Pool.Exec(ctx, `DELETE FROM documents`)
			require.NoError(t, err)
			_, err = c.Pool.Exec(ctx, `INSERT INTO documents
 (id, incarnation, content, status, doc_type, collection, scoped_vectors, vector_attempt, vector_mutation_pending, vector_incarnation_required)
 VALUES ($1,$2,'Ranked record.','completed','report',$7,$3,$4,$5,$6)`,
				id, storedIncarnation, tc.scoped, tc.attempt, tc.pending, tc.required, tc.name)
			require.NoError(t, err)
			legacyMetadata := map[string]any{"doc_type": "report", "collection": tc.name, "kind": "body", "quality": "good"}
			input := domain.Chunk{ID: domain.ChunkID(uuid.NewString()), DocumentID: domain.DocumentID(id), Text: "Ranked record.",
				TokenCount: 2, Embedding: retrievalQuery, VectorIncarnation: uuid.NewString(), Metadata: legacyMetadata}
			input.Metadata[domain.VectorRevisionKey] = uuid.NewString()
			input.Metadata[domain.VectorAttemptKey] = uuid.NewString()
			require.NoError(t, vs.Upsert(ctx, "", []domain.Chunk{input}))
			wantMetadata := map[string]any{"doc_type": "report", "collection": tc.name, "kind": "body", "quality": "good"}
			wantVectorIncarnation := ""
			if tc.required {
				wantVectorIncarnation = incarnation
			}
			if tc.scoped && !tc.pending && tc.attempt != nil {
				wantMetadata[domain.VectorRevisionKey] = incarnation
				wantMetadata[domain.VectorAttemptKey] = *tc.attempt
				wantVectorIncarnation = incarnation
			}
			check := func(got []domain.ScoredChunk) {
				t.Helper()
				require.Len(t, got, 1)
				require.Equal(t, input.ID, got[0].Chunk.ID)
				require.Equal(t, float64(1), got[0].Score)
				require.Equal(t, incarnation, got[0].ObservedIncarnation)
				require.Equal(t, wantVectorIncarnation, got[0].Chunk.VectorIncarnation)
				require.Equal(t, wantMetadata, got[0].Chunk.Metadata)
			}
			for _, filter := range []domain.VectorFilter{{}, {Collection: tc.name}} {
				for _, k := range []int{0, 1} {
					got, exact, err := vs.QueryFilteredWithExactness(ctx, retrievalQuery, k, filter)
					require.NoError(t, err)
					require.True(t, exact)
					check(got)
				}
				check(throughIndex(t, filter))
			}
		})
	}
}

// joinedCountSQL counts candidates by joining documents and the readable
// relation, both checked in full, as the ranking statements do.
func joinedCountSQL(filter domain.VectorFilter, limit int) (query string, args []any) {
	predicates := ""
	if filter.DocType != "" {
		args = append(args, filter.DocType)
		predicates += fmt.Sprintf(" AND v.doc_type=$%[1]d AND d.doc_type=$%[1]d", len(args))
	}
	if filter.Collection != "" {
		args = append(args, filter.Collection)
		predicates += fmt.Sprintf(" AND v.collection=$%[1]d AND d.collection=$%[1]d", len(args))
	}
	args = append(args, filter.Authorized.TenantID, filter.Authorized.PrincipalID, limit)
	n := len(args)
	return fmt.Sprintf(`SELECT count(*) FROM (
 SELECT 1
 FROM "chunk_vectors" v JOIN documents d ON d.id=v.document_id AND d.status='completed' JOIN grant_catalog_readable_documents g ON g.tenant_id=$%d::uuid AND g.principal_id=$%d::uuid
  AND g.document_id=d.id AND g.incarnation=COALESCE(d.incarnation,d.id)
 WHERE TRUE%s
 LIMIT $%d
) s`, n-2, n-1, predicates, n), args
}

func TestCandidateCountMatchesTheFullJoin(t *testing.T) {
	f := newRetrievalFixture(t)
	ctx := t.Context()
	near := []float32{1, 0, 0}
	report, _ := f.completeLabeled(t, f.owner, "report", "team", "team report text", near, 2)
	mixed, _ := f.completeLabeled(t, f.owner, "guide", "team", "team guide text", near, 3)
	replaced, _ := f.complete(t, f.owner, "replaced text", near)
	unfinished, _ := f.complete(t, f.owner, "unfinished text", near)
	unready, _ := f.complete(t, f.owner, "unready text", near)
	reader, stranger, disabled := f.addPrincipal(t, "reader"), f.addPrincipal(t, "stranger"), f.addPrincipal(t, "suspended")
	for _, doc := range []string{f.own, report, mixed, replaced, unfinished, unready} {
		f.grantRead(t, f.owner, doc, reader, true)
		f.grantRead(t, f.owner, doc, disabled, true)
	}
	f.setEnabled(t, disabled, "suspended", false)

	count := func(who domain.Principal, docType, collection string, limit int) (counted, joined int) {
		t.Helper()
		filter := domain.VectorFilter{DocType: docType, Collection: collection,
			Authorized: &domain.AuthorizedScope{TenantID: who.TenantID, PrincipalID: who.ID}}
		query, args := joinedCountSQL(filter, limit)
		store := &VectorStore{client: f.c, table: "chunk_vectors", dimensions: 3, exactScopeMax: limit - 1}
		require.NoError(t, pgx.BeginTxFunc(ctx, f.c.Pool, pgx.TxOptions{BeginQuery: beginProbedSearchSQL}, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, query, args...).Scan(&joined); err != nil {
				return err
			}
			var err error
			counted, err = store.countCandidates(ctx, tx, filter)
			return err
		}))
		return counted, joined
	}
	counted, joined := count(f.owner, "", "", 100)
	require.Equal(t, []int{10, 10}, []int{counted, joined}, "every document is readable before the rows are changed")

	// Triggers prevent these states; a count must still exclude them.
	require.NoError(t, pgx.BeginFunc(ctx, f.c.Pool, func(tx pgx.Tx) error {
		for _, change := range []struct{ sql, document string }{
			{`UPDATE documents SET incarnation=gen_random_uuid() WHERE id=$1`, replaced},
			{`UPDATE documents SET status='processing' WHERE id=$1`, unfinished},
			{`UPDATE grant_catalog_document_ownership SET ready=FALSE WHERE document_id=$1`, unready},
			{`UPDATE chunk_vectors SET doc_type='report' WHERE document_id=$1 AND chunk_index=0`, mixed},
			{`UPDATE chunk_vectors SET collection='' WHERE document_id=$1 AND chunk_index=1`, mixed},
		} {
			if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, change.sql, change.document)
			if err != nil {
				return err
			}
			require.EqualValues(t, 1, tag.RowsAffected(), change.sql)
		}
		return nil
	}))

	for _, tc := range []struct {
		name                string
		who                 domain.Principal
		docType, collection string
		readable            int
	}{
		{"owner", f.owner, "", "", 7},
		{"owner by type", f.owner, "guide", "", 4},
		{"owner by other type", f.owner, "report", "", 2},
		{"owner by collection", f.owner, "", "team", 4},
		{"owner by both labels", f.owner, "guide", "team", 1},
		{"owner by unused type", f.owner, "memo", "", 0},
		{"grant reader", reader, "", "", 6},
		{"grant reader by type", reader, "guide", "", 3},
		{"grant reader by collection", reader, "", "team", 4},
		{"grant reader by both labels", reader, "report", "team", 2},
		{"reader of none", stranger, "", "", 0},
		{"reader of none by both labels", stranger, "guide", "team", 0},
		{"disabled principal", disabled, "", "", 0},
		{"disabled principal by both labels", disabled, "guide", "team", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, limit := range []int{1, tc.readable - 1, tc.readable, tc.readable + 1, 100} {
				if limit < 1 {
					continue
				}
				counted, joined := count(tc.who, tc.docType, tc.collection, limit)
				require.Equal(t, joined, counted, "limit %d", limit)
				require.Equal(t, min(limit, tc.readable), counted, "limit %d", limit)
			}
		})
	}
}

func TestCandidateCountSettingsNeverReachRanking(t *testing.T) {
	f := newRetrievalFixture(t)
	client, tracer, session := singleConnection(t, f.c)
	vectors, err := NewVectorStore(t.Context(), client, 3)
	require.NoError(t, err)
	backend, initial := session()
	require.True(t, strings.HasPrefix(initial, "on on on on "), "the count must have something to change: %s", initial)
	require.True(t, strings.HasSuffix(initial, " auto"), "the count must have something to change: %s", initial)
	early := strings.Replace(strings.Replace(initial, "on on on on", "off off off off", 1), "auto", "force_custom_plan", 1)
	readable := domain.VectorFilter{Authorized: &domain.AuthorizedScope{TenantID: f.owner.TenantID, PrincipalID: f.owner.ID}}
	planned := strings.Replace(initial, "auto", "force_custom_plan", 1)
	listed := readable
	listed.DocumentIDs = []string{f.own, f.shared}
	isCount := func(sql string) bool { return strings.HasPrefix(sql, "SELECT count(*) FROM (") }
	unchanged := func(t *testing.T) {
		t.Helper()
		after, settings := session()
		require.Equal(t, backend, after, "the search must keep the connection")
		require.Equal(t, initial, settings, "the settings must end with the count")
	}

	for _, tc := range []struct {
		name     string
		filter   domain.VectorFilter
		limit    int
		strategy SearchStrategy
		counting string
		ranking  string
	}{
		{"exact", readable, 100, SearchStrategyExact, early, planned},
		{"index", readable, 1, SearchStrategyHNSW, early, planned},
		{"listed documents", listed, 100, SearchStrategyExact, planned, planned},
		{"listed documents by index", listed, 1, SearchStrategyHNSW, planned, planned},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vectors.exactScopeMax = tc.limit
			tracer.statements = nil
			chunks, report, err := vectors.QueryFilteredDetailed(t.Context(), retrievalQuery, 10, tc.filter)
			require.NoError(t, err)
			require.NoError(t, tracer.err)
			require.Len(t, chunks, 2)
			require.Equal(t, tc.strategy, report.Strategy)
			var counts, rankings []string
			for _, statement := range tracer.statements {
				switch {
				case isCount(statement.sql):
					counts = append(counts, statement.settings)
				case strings.Contains(statement.sql, "<=>"):
					rankings = append(rankings, statement.settings)
				}
			}
			require.Equal(t, []string{tc.counting}, counts)
			require.Equal(t, []string{tc.ranking}, rankings, "ranking only gets a plan of its own")
			unchanged(t)
		})
	}

	vectors.exactScopeMax = 100
	for _, moment := range []string{"before", "after"} {
		t.Run("canceled "+moment+" the count", func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			counting := false
			interrupt := func(sql string) {
				if isCount(sql) {
					counting = true
					cancel()
				}
			}
			tracer.started, tracer.ended = nil, interrupt
			if moment == "before" {
				tracer.started, tracer.ended = interrupt, nil
			}
			_, report, err := vectors.QueryFilteredDetailed(ctx, retrievalQuery, 10, readable)
			tracer.started, tracer.ended = nil, nil
			require.True(t, counting)
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, SearchStatusCanceled, report.Status)
			unchanged(t)
		})
	}

	t.Run("refused by the server", func(t *testing.T) {
		_, err := client.Pool.Exec(t.Context(), `SET lock_timeout='50ms'`)
		require.NoError(t, err)
		blocker, err := f.c.Pool.Begin(t.Context())
		require.NoError(t, err)
		defer func() { _ = blocker.Rollback(context.WithoutCancel(t.Context())) }()
		_, err = blocker.Exec(t.Context(), `LOCK TABLE chunk_vectors IN ACCESS EXCLUSIVE MODE`)
		require.NoError(t, err)
		tracer.statements = nil
		_, _, err = vectors.QueryFilteredDetailed(t.Context(), retrievalQuery, 10, readable)
		var refused *pgconn.PgError
		require.ErrorAs(t, err, &refused)
		require.Equal(t, "55P03", refused.Code)
		require.True(t, slices.ContainsFunc(tracer.statements, func(statement plannedStatement) bool {
			return isCount(statement.sql) && statement.settings == early
		}), "the server must refuse the count itself")
		unchanged(t)
	})
}

func TestProbeSQLUsesTheReadableRelationAloneOnlyForReadableDocuments(t *testing.T) {
	const tenant, principal = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	const set, document = "33333333-3333-4333-8333-333333333333", "44444444-4444-4444-8444-444444444444"
	scope := &domain.AuthorizedScope{TenantID: tenant, PrincipalID: principal}
	inSet := &domain.AuthorizedScope{TenantID: tenant, PrincipalID: principal, DocumentSet: &domain.DocumentSetRef{ID: set}}
	for _, tc := range []struct {
		name   string
		filter domain.VectorFilter
		query  string
		args   []any
	}{
		{"readable documents", domain.VectorFilter{Authorized: scope}, `SELECT count(*) FROM (
 SELECT 1
 FROM "chunk_vectors" v JOIN grant_catalog_readable_documents g ON g.tenant_id=$1::uuid AND g.principal_id=$2::uuid
  AND g.document_id=v.document_id
 WHERE TRUE
 LIMIT $3
) s`, []any{tenant, principal, 101}},
		{"readable documents by label", domain.VectorFilter{Authorized: scope, DocType: "guide", Collection: "team"}, `SELECT count(*) FROM (
 SELECT 1
 FROM "chunk_vectors" v JOIN grant_catalog_readable_documents g ON g.tenant_id=$3::uuid AND g.principal_id=$4::uuid
  AND g.document_id=v.document_id
 WHERE TRUE AND v.doc_type=$1 AND g.doc_type=$1 AND v.collection=$2 AND g.collection=$2
 LIMIT $5
) s`, []any{"guide", "team", tenant, principal, 101}},
		{"labels", domain.VectorFilter{DocType: "guide", Collection: "team"}, `SELECT count(*) FROM (
 SELECT 1
 FROM "chunk_vectors" v JOIN documents d ON d.id=v.document_id AND d.status='completed'
 WHERE TRUE AND v.doc_type=$1 AND d.doc_type=$1 AND v.collection=$2 AND d.collection=$2
 LIMIT $3
) s`, []any{"guide", "team", 101}},
		{"document list", domain.VectorFilter{DocumentIDs: []string{document}}, `SELECT count(*) FROM (
 SELECT 1
 FROM "chunk_vectors" v JOIN documents d ON d.id=v.document_id AND d.status='completed'
 WHERE TRUE AND v.document_id=ANY($1::uuid[])
 LIMIT $2
) s`, []any{[]string{document}, 101}},
		{"readable document list", domain.VectorFilter{Authorized: scope, DocumentIDs: []string{document}}, `SELECT count(*) FROM (
 SELECT 1
 FROM "chunk_vectors" v JOIN documents d ON d.id=v.document_id AND d.status='completed' JOIN grant_catalog_readable_documents g ON g.tenant_id=$2::uuid AND g.principal_id=$3::uuid
  AND g.document_id=d.id AND g.incarnation=COALESCE(d.incarnation,d.id) AND g.document_id=ANY($1::uuid[])
 WHERE TRUE
 LIMIT $4
) s`, []any{[]string{document}, tenant, principal, 101}},
		{"document set by label", domain.VectorFilter{Authorized: inSet, DocType: "guide"}, `SELECT count(*) FROM (
 SELECT 1
 FROM "chunk_vectors" v JOIN documents d ON d.id=v.document_id AND d.status='completed' JOIN grant_catalog_document_set_readable g ON g.tenant_id=$2::uuid AND g.principal_id=$3::uuid
  AND g.set_id=$4::uuid AND g.document_id=d.id AND g.incarnation=COALESCE(d.incarnation,d.id)
 WHERE TRUE AND v.doc_type=$1 AND d.doc_type=$1
 LIMIT $5
) s`, []any{"guide", tenant, principal, set, 101}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query, args, ok := probeSQL("chunk_vectors", 101, tc.filter)
			require.True(t, ok)
			require.Equal(t, tc.query, query)
			require.Equal(t, tc.args, args)
		})
	}
	for name, invalid := range map[string]*domain.AuthorizedScope{
		"no principal": {TenantID: tenant}, "no tenant": {PrincipalID: principal}, "malformed": {TenantID: tenant, PrincipalID: "x"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, ok := probeSQL("chunk_vectors", 101, domain.VectorFilter{Authorized: invalid})
			require.False(t, ok)
		})
	}
}

// seedReadableVectors gives each document of seedReadableCatalog one chunk.
func seedReadableVectors(t *testing.T, c *Client) {
	t.Helper()
	_, err := c.Pool.Exec(t.Context(), `INSERT INTO chunk_vectors(chunk_id,document_id,chunk_index,doc_type,text,token_count,embedding)
 SELECT 'plan-'||i,md5('plan document'||i)::uuid,0,'guide','synthetic',1,('[1,'||(i*0.001)||',0]')::vector FROM generate_series(1,$1::int) i`, readableCatalogDocuments)
	require.NoError(t, err)
	_, err = c.Pool.Exec(t.Context(), `ANALYZE chunk_vectors`)
	require.NoError(t, err)
}

func TestCandidateCountStopsAtItsLimit(t *testing.T) {
	c, _ := vectorDatabase(t)
	s := seedReadableCatalog(t, c)
	seedReadableVectors(t, c)
	for _, tc := range []struct {
		name, principal string
		limit           int
		maxRead         int64
	}{
		// Each candidate is one ownership row and its document twice: the access
		// view reads its assignment, the readable view its status.
		{"owner", s.owner, 101, 3 * 101},
		{"reader", s.reader, 101, 3 * 10},
	} {
		for _, docType := range []string{"", "guide"} {
			t.Run(tc.name+" "+docType, func(t *testing.T) {
				query, args, ok := probeSQL("chunk_vectors", tc.limit, domain.VectorFilter{DocType: docType,
					Authorized: &domain.AuthorizedScope{TenantID: s.tenant, PrincipalID: tc.principal}})
				require.True(t, ok)
				requireStopsEarly(t, c, false, tc.maxRead, query, args...)
			})
		}
	}
}

// The best plan of a count depends on who reads and on the labels, and the
// server caches at most one generic plan for each statement text. Counts that
// find many candidates must not leave such a plan to the counts that find few.
func TestCandidateCountPlansDoNotDependOnTheirOrder(t *testing.T) {
	c, _ := vectorDatabase(t)
	s := seedReadableCatalog(t, c)
	seedReadableVectors(t, c)
	// With few grants, and no space left from deleted ones, a generic plan costs
	// about as much as the owner's, so the server may keep it.
	_, err := c.Pool.Exec(t.Context(), `DELETE FROM grant_catalog_document_grants WHERE principal_id<>$1::uuid AND document_id<>md5('plan document1')::uuid`, s.reader)
	require.NoError(t, err)
	_, err = c.Pool.Exec(t.Context(), `VACUUM (FULL, ANALYZE) grant_catalog_document_grants`)
	require.NoError(t, err)
	type count struct {
		name, principal, docType string
		candidates               int
	}
	// Each group shares one statement text.
	for _, group := range []struct {
		name   string
		counts []count
	}{
		{"principals", []count{
			{"owner", s.owner, "", 1001},
			{"reader", s.reader, "", 10},
			{"stranger", s.stranger, "", 0},
		}},
		{"types", []count{
			{"owner", s.owner, "guide", 1001},
			{"reader", s.reader, "guide", 10},
			{"a type that matches nothing", s.owner, "absent", 0},
		}},
	} {
		smallFirst := slices.Clone(group.counts)
		slices.Reverse(smallFirst)
		for _, order := range [][]count{group.counts, smallFirst} {
			t.Run(group.name+", "+order[0].name+" first", func(t *testing.T) {
				ctx := t.Context()
				client, tracer, session := singleConnection(t, c)
				vectors, err := NewVectorStore(ctx, client, 3)
				require.NoError(t, err)
				vectors.exactScopeMax = 1000
				backend, _ := session()
				for _, tc := range order {
					var last plannedStatement
					// The server considers a generic plan from the sixth execution on.
					for range 10 {
						tracer.statements = nil
						tx, beginErr := client.Pool.BeginTx(ctx, pgx.TxOptions{BeginQuery: beginProbedSearchSQL})
						require.NoError(t, beginErr)
						candidates, countErr := vectors.countCandidates(ctx, tx, domain.VectorFilter{DocType: tc.docType,
							Authorized: &domain.AuthorizedScope{TenantID: s.tenant, PrincipalID: tc.principal}})
						require.NoError(t, countErr)
						require.NoError(t, tx.Rollback(ctx))
						require.NoError(t, tracer.err)
						require.Equal(t, tc.candidates, candidates, tc.name)
						last = tracer.statements[slices.IndexFunc(tracer.statements, func(statement plannedStatement) bool {
							return strings.HasPrefix(statement.sql, "SELECT count(*) FROM (")
						})]
					}
					tx, beginErr := client.Pool.Begin(ctx)
					require.NoError(t, beginErr)
					applyPlannerSettings(t, tx, last.settings)
					plan, generic := cachedPlan(t, tx, last)
					require.NoError(t, tx.Rollback(ctx))
					require.Zero(t, generic, "%s must not run a cached plan", tc.name)
					require.Contains(t, plan, tc.principal, "%s must be planned for its own values", tc.name)
					require.NotRegexp(t, `\$\d`, plan, "%s must be planned for its own values", tc.name)
				}
				after, _ := session()
				require.Equal(t, backend, after, "all counts must share the connection")
			})
		}
	}
}

// applyPlannerSettings gives tx the settings that plannerSettingsSQL read.
func applyPlannerSettings(t *testing.T, tx pgx.Tx, settings string) {
	t.Helper()
	_, err := tx.Exec(t.Context(), `SELECT set_config(name, value, true) FROM unnest(
 ARRAY['enable_hashjoin','enable_mergejoin','enable_seqscan','jit','max_parallel_workers_per_gather','plan_cache_mode'],
 $1::text[]) s(name, value)`, strings.Fields(settings))
	require.NoError(t, err)
}

// The server reuses one plan for every list, label or metadata condition from the
// sixth execution on, which changes both the time and the hits of a repeated question.
func TestListedDocumentSearchIsPlannedForItsOwnList(t *testing.T) {
	c, _ := vectorDatabase(t)
	kept, extra, moved, few, aside := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	seedCompletedDocument(t, c, few, "memo", "small")
	// Without these chunks the larger labels would cover the store.
	seedCompletedDocument(t, c, aside, "aside", "aside")
	seedCompletedDocument(t, c, kept, "report", "team")
	seedCompletedDocument(t, c, extra, "report", "other")
	seedCompletedDocument(t, c, moved, "report", "other")
	_, err := c.Pool.Exec(t.Context(), `INSERT INTO chunk_vectors(chunk_id,document_id,chunk_index,doc_type,collection,text,token_count,embedding)
 SELECT 'kept-'||i, $1::uuid, i, 'report', 'team', 'kept', 1, ('[1,'||($2::int-i+1)*0.0001||',0]')::vector FROM generate_series(1,$2::int) i
 UNION ALL SELECT 'extra-1', $3::uuid, 1, 'report', 'other', 'extra', 1, '[1,0,0]'
 UNION ALL SELECT 'moved-1', $4::uuid, 1, 'report', 'team', 'moved', 1, '[1,0,0]'
 UNION ALL SELECT 'few-'||i, $5::uuid, i, 'memo', 'small', 'few', 1, ('[-1,'||i||',0]')::vector FROM generate_series(1,6) i
 UNION ALL SELECT 'aside-'||i, $6::uuid, i, 'aside', 'aside', 'aside', 1, '[-1,0,0]' FROM generate_series(1,600) i`, kept, listedExactScopeMax, extra, moved, few, aside)
	require.NoError(t, err)
	_, err = c.Pool.Exec(t.Context(), `UPDATE documents SET metadata=jsonb_build_object('team', 'legal', 'extra', id<>$1)`, kept)
	require.NoError(t, err)
	_, err = c.Pool.Exec(t.Context(), `ANALYZE chunk_vectors`)
	require.NoError(t, err)
	// The nearest chunk of the long document is stored last, so a search that
	// ranks only some of its chunks misses it.
	last := fmt.Sprintf("kept-%d", listedExactScopeMax)
	mostlyUnknown := []string{kept}
	for range listedExactScopeMax {
		mostlyUnknown = append(mostlyUnknown, uuid.NewString())
	}
	keptByMetadata := []domain.MetadataCondition{{Key: "team", Op: domain.MetadataEqual, Value: "legal"}, {Key: "extra", Op: domain.MetadataEqual, Value: false}}

	for _, tc := range []struct {
		name    string
		limit   int
		filter  domain.VectorFilter
		ranking string
		nearest string
	}{
		{"up to the limit", 0, domain.VectorFilter{DocumentIDs: []string{kept}}, "candidates", last},
		{"above the limit", 0, domain.VectorFilter{DocumentIDs: []string{kept, extra}}, "ranked", "extra-1"},
		{"a longer list with few stored documents", 0, domain.VectorFilter{DocumentIDs: mostlyUnknown}, "candidates", last},
		{"above the limit, up to it by label", 0, domain.VectorFilter{DocumentIDs: []string{kept, extra}, Collection: "team"}, "candidates", last},
		{"a lower setting", 1, domain.VectorFilter{DocumentIDs: []string{kept}}, "candidates", last},
		{"a higher setting", listedExactScopeMax + 1, domain.VectorFilter{DocumentIDs: []string{kept, extra}}, "ranked", "extra-1"},
		{"up to the limit by metadata", 0, domain.VectorFilter{Metadata: keptByMetadata}, "candidates", last},
		{"above the limit by metadata", 0, domain.VectorFilter{Metadata: keptByMetadata[:1]}, "ranked", "extra-1"},
		{"up to the limit by list and metadata", 0, domain.VectorFilter{Metadata: keptByMetadata, DocumentIDs: []string{kept, extra}}, "candidates", last},
		{"a lower setting by metadata", 1, domain.VectorFilter{Metadata: keptByMetadata}, "candidates", last},
		{"a higher setting by metadata", listedExactScopeMax + 2, domain.VectorFilter{Metadata: keptByMetadata[:1]}, "ranked", "extra-1"},
		{"up to the limit by collection", 0, domain.VectorFilter{Collection: "small"}, "candidates", "few-6"},
		{"up to the limit by type", 0, domain.VectorFilter{DocType: "memo"}, "candidates", "few-6"},
		{"above the limit by collection", 0, domain.VectorFilter{Collection: "team"}, "ranked", last},
		{"above the limit by type", 0, domain.VectorFilter{DocType: "report"}, "ranked", "extra-1"},
		{"above the limit by collection and type", 0, domain.VectorFilter{Collection: "team", DocType: "report"}, "ranked", last},
		{"a lower setting by collection", 1, domain.VectorFilter{Collection: "small"}, "candidates", "few-6"},
		{"a higher setting by collection", listedExactScopeMax + 2, domain.VectorFilter{Collection: "team"}, "ranked", last},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, tracer, session := singleConnection(t, c)
			vectors := &VectorStore{client: client, dimensions: 3, table: "chunk_vectors", exactScopeMax: tc.limit}
			backend, initial := session()
			require.True(t, strings.HasSuffix(initial, " auto"), initial)
			fields := strings.Fields(initial)
			require.Equal(t, "on", fields[3], "compiling must be something to turn off")
			require.NotEqual(t, "0", fields[4], "parallel workers must be something to turn off")
			fields[4], fields[5] = "0", "force_custom_plan"
			planned := strings.Join(fields, " ")
			fields[3] = "off"
			settings := map[string]string{"candidates": planned, "ranked": strings.Join(fields, " ")}
			for range 10 {
				tracer.statements = nil
				chunks, report, searchErr := vectors.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 5, tc.filter)
				require.NoError(t, searchErr)
				require.NoError(t, tracer.err)
				require.Len(t, chunks, 5)
				require.Equal(t, SearchStrategyExact, report.Strategy)
				require.Equal(t, tc.nearest, string(chunks[0].Chunk.ID))
				var searches []plannedStatement
				for _, statement := range tracer.statements {
					if strings.Contains(statement.sql, "chunk_vectors") {
						searches = append(searches, statement)
					}
				}
				counts, ranking := searches[:len(searches)-1], searches[len(searches)-1]
				counted := map[string]int{"candidates": 1, "ranked": 2}[tc.ranking]
				if tc.ranking == "ranked" && tc.filter.DocumentIDs == nil && len(tc.filter.Metadata) == 0 {
					counted += 2 // Whether a label covers the store.
					require.Equal(t, coveredOutsideMax+1, counts[1].args[len(counts[1].args)-1])
				}
				require.Len(t, counts, counted, "a store within the exact limit is counted instead of all matches")
				require.Equal(t, listedExactScopeMax+1, counts[0].args[len(counts[0].args)-1])
				if tc.ranking == "ranked" {
					stored := counts[len(counts)-1]
					require.Equal(t, storedCountSQL("chunk_vectors"), stored.sql)
					require.Equal(t, []any{listedRankedScopeMax + 1}, stored.args)
				}
				for _, count := range counts {
					require.Equal(t, planned, count.settings, count.sql)
				}
				require.Equal(t, settings[tc.ranking], ranking.settings, ranking.sql)
				require.True(t, strings.HasPrefix(ranking.sql, "WITH "+tc.ranking+" AS MATERIALIZED"), ranking.sql)
			}
			var generic int64
			require.NoError(t, client.Pool.QueryRow(t.Context(),
				`SELECT sum(generic_plans) FROM pg_prepared_statements WHERE statement LIKE $1`, "%chunk_vectors%").Scan(&generic))
			require.Zero(t, generic)
			after, restored := session()
			require.Equal(t, backend, after, "the searches must share the connection")
			require.Equal(t, initial, restored, "the settings must end with the search")
		})
	}

	// A label counts only when the document has it too, with both kinds of search.
	vectors := &VectorStore{client: c, dimensions: 3, table: "chunk_vectors"}
	for _, tc := range []struct {
		name  string
		ids   []string
		found int
	}{
		{"label of the chunks only, up to the limit", []string{moved}, 0},
		{"label of the chunks only, above the limit", []string{kept, moved}, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chunks, report, searchErr := vectors.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 5, domain.VectorFilter{DocumentIDs: tc.ids, Collection: "team"})
			require.NoError(t, searchErr)
			require.Equal(t, SearchStrategyExact, report.Strategy)
			require.Len(t, chunks, tc.found)
			require.NotContains(t, documentIDs(chunks), moved)
		})
	}

	_, err = c.Pool.Exec(t.Context(), `UPDATE documents SET status='deleting' WHERE id=$1`, kept)
	require.NoError(t, err)
	chunks, report, err := vectors.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 5, domain.VectorFilter{DocumentIDs: []string{kept, extra}})
	require.NoError(t, err)
	require.Equal(t, listedExactScopeMax+1, report.Candidates, "the count includes a document that is being deleted")
	require.Equal(t, SearchStatusOK, report.Status)
	require.Equal(t, []string{extra}, documentIDs(chunks))
}

// The vector index stops before it reaches documents about another subject than
// the question, so above the limit of the exact statement a search still ranks
// every matching chunk. The connection asks for the vector index in every plan,
// so the result cannot depend on what PostgreSQL estimates.
func TestListedDocumentSearchAboveTheLimitRanksEveryChunk(t *testing.T) {
	c, _ := vectorDatabase(t)
	far, extra, near := uuid.NewString(), uuid.NewString(), uuid.NewString()
	seedCompletedDocument(t, c, far, "report", "legal")
	seedCompletedDocument(t, c, extra, "report", "legal")
	seedCompletedDocument(t, c, near, "note", "")
	_, err := c.Pool.Exec(t.Context(), `INSERT INTO chunk_vectors(chunk_id,document_id,chunk_index,doc_type,collection,text,token_count,embedding)
 SELECT 'far-'||i, $1::uuid, i, 'report', 'legal', 'far', 1, ('[1,'||(1+i%1000)||','||(1+i/1000)||']')::vector FROM generate_series(1,$4::int) i
 UNION ALL SELECT 'extra-1', $2::uuid, 1, 'report', 'legal', 'extra', 1, '[1,0.9,0.9]'
 UNION ALL SELECT 'near-'||i, $3::uuid, i, 'note', '', 'near', 1, ('[1,'||i*0.0001||',0]')::vector FROM generate_series(1,2000) i`,
		far, extra, near, listedExactScopeMax)
	require.NoError(t, err)
	_, err = c.Pool.Exec(t.Context(), `UPDATE documents SET metadata=jsonb_build_object('team', 'legal') WHERE id=ANY($1::uuid[])`, []string{far, extra})
	require.NoError(t, err)
	_, err = c.Pool.Exec(t.Context(), `ANALYZE chunk_vectors`)
	require.NoError(t, err)
	query := []float32{1, 0, 0}
	var want []string
	rows, err := c.Pool.Query(t.Context(), `SELECT chunk_id FROM (SELECT chunk_id, (embedding <=> '[1,0,0]')+0 AS distance FROM chunk_vectors WHERE document_id<>$1) s ORDER BY distance, chunk_id LIMIT 20`, near)
	require.NoError(t, err)
	want, err = pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Equal(t, "extra-1", want[0])

	// A pooler can require one of the modes without prepared statements.
	stores := map[pgx.QueryExecMode]*VectorStore{}
	for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeCacheStatement, pgx.QueryExecModeExec, pgx.QueryExecModeSimpleProtocol} {
		client, clientErr := NewClient(t.Context(), c.Pool.Config().ConnString(), func(cfg *pgxpool.Config) {
			cfg.MaxConns = 1
			cfg.ConnConfig.DefaultQueryExecMode = mode
			for name, value := range map[string]string{"enable_seqscan": "off", "enable_bitmapscan": "off", "enable_sort": "off", "hnsw.max_scan_tuples": "1"} {
				cfg.ConnConfig.RuntimeParams[name] = value
			}
		})
		require.NoError(t, clientErr)
		t.Cleanup(client.Pool.Close)
		stores[mode] = &VectorStore{client: client, dimensions: 3, table: "chunk_vectors"}
	}
	for name, filter := range map[string]domain.VectorFilter{
		"list":              {DocumentIDs: []string{far, extra}},
		"metadata":          {Metadata: []domain.MetadataCondition{{Key: "team", Op: domain.MetadataEqual, Value: "legal"}}},
		"list and metadata": {DocumentIDs: []string{far, extra, near}, Metadata: []domain.MetadataCondition{{Key: "team", Op: domain.MetadataEqual, Value: "legal"}}},
		"list and type":     {DocumentIDs: []string{far, extra}, DocType: "report"},
		"collection":        {Collection: "legal"},
		"type":              {DocType: "report"},
		"both labels":       {Collection: "legal", DocType: "report"},
	} {
		t.Run(name, func(t *testing.T) {
			for mode, vectors := range stores {
				for range 10 {
					chunks, report, searchErr := vectors.QueryFilteredDetailed(t.Context(), query, 20, filter)
					require.NoError(t, searchErr, mode)
					got := make([]string, len(chunks))
					for i, chunk := range chunks {
						got[i] = string(chunk.Chunk.ID)
					}
					require.Equal(t, want, got, mode)
					require.Equal(t, SearchReport{Strategy: SearchStrategyExact, Status: SearchStatusOK, ProbeAttempted: true, Probed: true, Candidates: listedExactScopeMax + 1}, report)
				}
			}
		})
	}
}

// A collection is only a part of the store, and the vector index finds few of its
// chunks when the question is about something else. The hits are compared with a
// calculation that does not use the index. The connection prefers the index, so
// the result cannot depend on what PostgreSQL estimates. Without a filter a store of
// this size does not use the index either.
func TestSearchByLabelFindsEveryNearestChunk(t *testing.T) {
	const dimensions, subjects, documents, perDocument, topK = 64, 4, 15, 100, 10
	c, err := NewClient(t.Context(), pgtest.StartVector(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close(context.Background())) })
	require.NoError(t, c.RunMigrations(t.Context()))
	vectors, err := NewVectorStore(t.Context(), c, dimensions)
	require.NoError(t, err)
	random := rand.NewPCG(1, 2)
	near := func(center []float32) []float32 {
		out := make([]float32, dimensions)
		for i := range out {
			out[i] = float32(random.Uint64()%2001)/1000 - 1
			if center != nil {
				out[i] = center[i] + out[i]*0.8
			}
		}
		return out
	}
	centers := make([][]float32, subjects)
	for subject := range centers {
		centers[subject] = near(nil)
		for range documents {
			id := uuid.NewString()
			labels := map[string]any{"collection": fmt.Sprintf("collection-%d", subject), "doc_type": fmt.Sprintf("type-%d", subject)}
			seedCompletedDocument(t, c, id, labels["doc_type"].(string), labels["collection"].(string))
			chunks := make([]domain.Chunk, perDocument)
			for i := range chunks {
				chunks[i] = domain.Chunk{ID: domain.ChunkID(uuid.NewString()), DocumentID: domain.DocumentID(id), Index: i, Text: "text", TokenCount: 1, Embedding: near(centers[subject]), Metadata: labels}
			}
			require.NoError(t, vectors.Upsert(t.Context(), "", chunks))
		}
	}
	_, err = c.Pool.Exec(t.Context(), `ANALYZE chunk_vectors`)
	require.NoError(t, err)
	client, err := NewClient(t.Context(), filteredVectorFixtureAddress(t, c.Pool.Config().ConnString()), func(cfg *pgxpool.Config) { cfg.MaxConns = 1 })
	require.NoError(t, err)
	t.Cleanup(client.Pool.Close)
	vectors = &VectorStore{client: client, dimensions: dimensions, table: "chunk_vectors"}
	tx, err := c.Pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()

	for name, filter := range map[string]domain.VectorFilter{
		"collection":  {Collection: "collection-0"},
		"type":        {DocType: "type-0"},
		"both labels": {Collection: "collection-0", DocType: "type-0"},
		"no filter":   {},
	} {
		for about, question := range map[string]func(i int) []float32{
			"its own subject":   func(int) []float32 { return near(centers[0]) },
			"another subject":   func(i int) []float32 { return near(centers[1+i%(subjects-1)]) },
			"no subject at all": func(int) []float32 { return near(nil) },
		} {
			t.Run(name+", "+about, func(t *testing.T) {
				var found float64
				for i := range topK {
					embedding := question(i)
					want := exhaustiveQuerySnapshot(t, tx, embedding, dimensions, topK, filter)
					got, report, searchErr := vectors.QueryFilteredDetailed(t.Context(), embedding, topK, filter)
					require.NoError(t, searchErr)
					require.Equal(t, SearchStrategyExact, report.Strategy)
					require.Len(t, got, topK)
					found += recallAtK(want, got, topK)
				}
				require.InDelta(t, topK, found, 1e-9, "share of the nearest chunks, summed over the questions")
			})
		}
	}
	require.EqualValues(t, 1, client.Pool.Stat().NewConnsCount(), "the searches must share the connection")
}

// The vector index of a store with separate subjects has few links from one to
// another, and chance decides which. A question between the subjects then missed all
// chunks of one in many builds. Each build has to find 99 of 100, for every kind of
// question, although the store is too large to be compared as a whole each time. One
// chunk without links can be missing for two questions, so there are 40 of each kind.
func TestSearchFindsTheNearestChunksOfEverySubject(t *testing.T) {
	const dimensions, subjects, topK, builds, asked = 64, 4, 10, 5, 40
	c, err := NewClient(t.Context(), pgtest.StartVector(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close(context.Background())) })
	require.NoError(t, c.RunMigrations(t.Context()))
	_, err = NewVectorStore(t.Context(), c, dimensions)
	require.NoError(t, err)
	id := uuid.NewString()
	seedCompletedDocument(t, c, id, "report", "team")
	random := rand.NewPCG(1, 2)
	near := func(center []float32) []float32 {
		out := make([]float32, dimensions)
		for i := range out {
			out[i] = float32(random.Uint64()%2001)/1000 - 1
			if center != nil {
				out[i] = center[i] + out[i]*0.8
			}
		}
		return out
	}
	var centers [subjects][]float32
	var rows [][]any
	for subject := range centers {
		centers[subject] = near(nil)
		for i := range listedExactScopeMax/subjects + 100 {
			embedding, literalErr := vectorLiteral(near(centers[subject]), dimensions)
			require.NoError(t, literalErr)
			hash := sha256.Sum256([]byte(embedding)) // Real IDs are hashes too.
			rows = append(rows, []any{hex.EncodeToString(hash[:16]), id, i, embedding})
		}
	}
	tx, err := c.Pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), `CREATE TEMP TABLE seed(chunk_id text, document_id text, chunk_index int, embedding text) ON COMMIT DROP`)
	require.NoError(t, err)
	_, err = tx.CopyFrom(t.Context(), pgx.Identifier{"seed"}, []string{"chunk_id", "document_id", "chunk_index", "embedding"}, pgx.CopyFromRows(rows))
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `INSERT INTO chunk_vectors(chunk_id,document_id,chunk_index,doc_type,collection,text,token_count,embedding)
 SELECT chunk_id,document_id::uuid,chunk_index,'report','team','text',1,embedding::vector FROM seed`)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(t.Context()))
	_, err = c.Pool.Exec(t.Context(), `ANALYZE chunk_vectors`)
	require.NoError(t, err)

	type question struct {
		embedding []float32
		nearest   []domain.ScoredChunk
	}
	questions := map[string][]question{}
	snapshot, err := c.Pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = snapshot.Rollback(context.WithoutCancel(t.Context())) }()
	for i := range asked {
		for _, q := range []struct {
			about     string
			embedding []float32
		}{{"one subject", near(centers[i%subjects])}, {"no subject at all", near(nil)}} {
			want := exhaustiveQuerySnapshot(t, snapshot, q.embedding, dimensions, topK, domain.VectorFilter{})
			questions[q.about] = append(questions[q.about], question{q.embedding, want})
		}
	}
	require.NoError(t, snapshot.Rollback(t.Context())) // Its lock would hold up the next build.

	vectors := &VectorStore{client: c, dimensions: dimensions, table: "chunk_vectors"}
	var throughIndex, compared []float32 // questions of the last build
	for build := range builds {
		if build > 0 {
			_, err = c.Pool.Exec(t.Context(), `REINDEX INDEX idx_chunk_vectors_embedding`)
			require.NoError(t, err)
		}
		throughIndex, compared = nil, nil
		for about, list := range questions {
			var found float64
			for _, q := range list {
				got, report, searchErr := vectors.QueryFilteredDetailed(t.Context(), q.embedding, topK, domain.VectorFilter{})
				require.NoError(t, searchErr)
				require.Len(t, got, topK)
				require.Equal(t, SearchReport{Strategy: report.Strategy, Status: SearchStatusOK, ProbeAttempted: true, Probed: true, Candidates: listedExactScopeMax + 1}, report)
				share := recallAtK(q.nearest, got, topK)
				if report.Strategy == SearchStrategyExact {
					require.InDelta(t, 1, share, 1e-9, "every chunk was compared")
					compared = q.embedding
				} else {
					require.Equal(t, SearchStrategyHNSW, report.Strategy)
					throughIndex = q.embedding
				}
				found += share
			}
			// Exactly 99 of 100 holds, whatever the rounding of the sum.
			require.InDelta(t, asked, found, 0.01*asked+1e-9, "build %d, %s: share of the nearest chunks, summed over the questions", build+1, about)
		}
	}

	t.Run("a number of candidates set in the database counts", func(t *testing.T) {
		client, clientErr := NewClient(t.Context(), withFixtureOptions(t, c.Pool.Config().ConnString(), "hnsw.ef_search=100"))
		require.NoError(t, clientErr)
		t.Cleanup(func() { require.NoError(t, client.Close(context.Background())) })
		fewer := &VectorStore{client: client, dimensions: dimensions, table: "chunk_vectors"}
		for _, list := range questions {
			for _, q := range list {
				got, report, searchErr := fewer.QueryFilteredDetailed(t.Context(), q.embedding, topK, domain.VectorFilter{})
				require.NoError(t, searchErr)
				require.Len(t, got, topK)
				require.Equal(t, SearchStrategyHNSW, report.Strategy)
			}
		}
	})

	// Only a search that the index did not answer takes one of the places for broad ones.
	require.NotNil(t, throughIndex)
	require.NotNil(t, compared)
	for range cap(c.broadSearches) {
		require.True(t, c.broadSearches.tryTake())
	}
	_, report, err := vectors.QueryFilteredDetailed(t.Context(), throughIndex, topK, domain.VectorFilter{})
	require.NoError(t, err)
	require.Equal(t, SearchStrategyHNSW, report.Strategy)
	waiting, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, _, err = vectors.QueryFilteredDetailed(waiting, compared, topK, domain.VectorFilter{})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	for range cap(c.broadSearches) {
		c.broadSearches.giveBack()
	}
	_, report, err = vectors.QueryFilteredDetailed(t.Context(), compared, topK, domain.VectorFilter{})
	require.NoError(t, err)
	require.Equal(t, SearchStrategyExact, report.Strategy)

	// The statement for such a store has conditions of its own. It has to leave out the
	// same chunks as the others, and to go on when most of the nearest are left out.
	t.Run("only completed chunks with the label", func(t *testing.T) {
		elsewhere, unfinished := uuid.NewString(), uuid.NewString()
		seedCompletedDocument(t, c, elsewhere, "report", "elsewhere")
		seedCompletedDocument(t, c, unfinished, "report", "team")
		_, err := c.Pool.Exec(t.Context(), `UPDATE documents SET status='processing' WHERE id=$1`, unfinished)
		require.NoError(t, err)
		embedding := questions["one subject"][0].embedding
		literal, err := vectorLiteral(embedding, dimensions)
		require.NoError(t, err)
		for _, move := range []struct {
			to, collection string
			nearest        int
		}{{elsewhere, "elsewhere", topK / 2}, {unfinished, "team", topK / 2}, {unfinished, "team", missedRank + topK}} {
			_, err = c.Pool.Exec(t.Context(), `UPDATE chunk_vectors SET document_id=$1, collection=$2 WHERE chunk_id IN
 (SELECT chunk_id FROM chunk_vectors WHERE document_id=$3 ORDER BY (embedding <=> $4::text::vector)+0 LIMIT $5)`, move.to, move.collection, id, literal, move.nearest)
			require.NoError(t, err)
			for _, filter := range []domain.VectorFilter{{}, {Collection: "team"}} {
				got, _, searchErr := vectors.QueryFilteredDetailed(t.Context(), embedding, topK, filter)
				require.NoError(t, searchErr)
				require.Len(t, got, topK)
				for _, chunk := range got {
					require.NotEqual(t, unfinished, string(chunk.Chunk.DocumentID), "the document is not completed")
					if filter.Collection != "" {
						require.Equal(t, id, string(chunk.Chunk.DocumentID), "the other document has another label")
					}
				}
			}
		}
	})
}

// countingTx answers the counts of a store with so many chunks inside and outside
// a label, each up to its limit.
type countingTx struct {
	pgx.Tx
	matching, outside int
}

type countRow int

func (r countRow) Scan(dest ...any) error {
	*dest[0].(*int) = int(r)
	return nil
}

func (tx countingTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	count := tx.matching + tx.outside
	switch {
	case strings.Contains(sql, "WHERE NOT ("):
		count = tx.outside
	case strings.Contains(sql, "WHERE"):
		count = tx.matching
	}
	return countRow(min(count, args[len(args)-1].(int)))
}

// A store that reaches the bound of the chunks outside has a million chunks.
func TestLabelCoversStoreUpToItsBounds(t *testing.T) {
	vectors := &VectorStore{table: "chunk_vectors"}
	for _, tc := range []struct {
		matching, outside int
		covers            bool
	}{
		{listedExactScopeMax + 1, 0, true},
		{950000, 50000, true},
		{949999, 50000, false},
		{950019, 50001, false},
		{5000000, 50001, false},
		{5000000, 50000, true},
	} {
		covers, err := vectors.labelCoversStore(t.Context(), countingTx{matching: tc.matching, outside: tc.outside}, domain.VectorFilter{DocType: "report"}, listedExactScopeMax+1)
		require.NoError(t, err)
		require.Equal(t, tc.covers, covers, "%d matching, %d outside", tc.matching, tc.outside)
	}
}

// A label on nearly the whole store loses hardly more hits than a search without a
// filter, but an exact search would take many times longer. The counts decide at 95
// percent of all chunks.
func TestLabelThatCoversTheStoreUsesTheIndex(t *testing.T) {
	c, _ := vectorDatabase(t)
	inside, outside := uuid.NewString(), uuid.NewString()
	seedCompletedDocument(t, c, inside, "report", "team")
	seedCompletedDocument(t, c, outside, "note", "other")
	store := func(matching, others int) {
		t.Helper()
		_, err := c.Pool.Exec(t.Context(), `DELETE FROM chunk_vectors`)
		require.NoError(t, err)
		_, err = c.Pool.Exec(t.Context(), `INSERT INTO chunk_vectors(chunk_id,document_id,chunk_index,doc_type,collection,text,token_count,embedding)
 SELECT 'inside-'||i, $1::uuid, i, 'report', 'team', 'text', 1, ('[1,'||i*0.001||',0]')::vector FROM generate_series(1,$3::int) i
 UNION ALL SELECT 'outside-'||i, $2::uuid, i, 'note', 'other', 'text', 1, ('[1,0,'||i*0.001||']')::vector FROM generate_series(1,$4::int) i`, inside, outside, matching, others)
		require.NoError(t, err)
		_, err = c.Pool.Exec(t.Context(), `ANALYZE chunk_vectors`)
		require.NoError(t, err)
	}
	client, tracer, session := singleConnection(t, c)
	backend, initial := session()
	vectors := &VectorStore{client: client, dimensions: 3, table: "chunk_vectors"}
	question := []float32{1, 0, 0}
	labels := map[string]domain.VectorFilter{
		"collection":  {Collection: "team"},
		"type":        {DocType: "report"},
		"both labels": {Collection: "team", DocType: "report"},
	}
	ranking := func() []string { // the settings and the statement before the rollback
		last := len(tracer.statements) - 1
		return []string{tracer.statements[last-2].sql, tracer.statements[last-1].sql}
	}
	for _, tc := range []struct {
		matching, outside int
		covers            bool
	}{
		{listedExactScopeMax + 1, 526, true}, // 19 times 526 is 9,994.
		{listedExactScopeMax + 1, 527, false},
		{12008, 632, true}, // The first count stops below 19 times 632, so this one counts on.
		{12007, 632, false},
	} {
		store(tc.matching, tc.outside)
		for name, filter := range labels {
			t.Run(fmt.Sprintf("%d inside, %d outside, %s", tc.matching, tc.outside, name), func(t *testing.T) {
				tracer.statements = nil
				chunks, report, err := vectors.QueryFilteredDetailed(t.Context(), question, 10, filter)
				require.NoError(t, err)
				require.NoError(t, tracer.err)
				require.Len(t, chunks, 10)
				want := SearchReport{Strategy: SearchStrategyExact, Status: SearchStatusOK, ProbeAttempted: true, Probed: true, Candidates: listedExactScopeMax + 1}
				settings := rankedSettingsSQL
				statement, _, _ := rankedSQL("chunk_vectors", "[1,0,0]", 10, filter)
				if tc.covers {
					want.Strategy, settings = SearchStrategyHNSW, enterIndexSQL
					statement, _ = storeSQL("chunk_vectors", "[1,0,0]", 10, filter)
				}
				require.Equal(t, want, report)
				require.Equal(t, []string{settings, statement}, ranking())
			})
		}
	}

	store(listedExactScopeMax+1, 0)
	for name, filter := range labels {
		t.Run("nothing outside, "+name, func(t *testing.T) {
			want, _, err := vectors.QueryFilteredDetailed(t.Context(), question, 10, domain.VectorFilter{})
			require.NoError(t, err)
			got, report, err := vectors.QueryFilteredDetailed(t.Context(), question, 10, filter)
			require.NoError(t, err)
			require.Equal(t, SearchStrategyHNSW, report.Strategy)
			require.Equal(t, want, got)
		})
	}
	t.Run("a list or metadata stays exact", func(t *testing.T) {
		_, err := c.Pool.Exec(t.Context(), `UPDATE documents SET metadata='{"team": "legal"}' WHERE id=$1`, inside)
		require.NoError(t, err)
		for _, filter := range []domain.VectorFilter{
			{DocumentIDs: []string{inside}, Collection: "team"},
			{Metadata: []domain.MetadataCondition{{Key: "team", Op: domain.MetadataEqual, Value: "legal"}}, Collection: "team"},
		} {
			_, report, searchErr := vectors.QueryFilteredDetailed(t.Context(), question, 10, filter)
			require.NoError(t, searchErr)
			require.Equal(t, SearchStrategyExact, report.Strategy)
		}
	})
	after, restored := session()
	require.Equal(t, backend, after, "the searches must share the connection")
	require.Equal(t, initial, restored, "the settings must end with the search")
}

// PostgreSQL can reuse one plan for all calls of a statement from the sixth on. That
// plan converts the question from text again for every chunk that it ranks, so a
// search that was fast becomes many times slower on the same connection.
func TestEverySearchIsPlannedForItsOwnValues(t *testing.T) {
	f := newRetrievalFixture(t)
	set := f.createSet(t, f.owner, "planned", f.own)
	owner := domain.AuthorizedScope{TenantID: f.owner.TenantID, PrincipalID: f.owner.ID}
	inSet := owner
	inSet.DocumentSet = &domain.DocumentSetRef{ID: set.ID}
	filters := map[string]domain.VectorFilter{
		"everything":        {},
		"type":              {DocType: "guide"},
		"list":              {DocumentIDs: []string{f.own}},
		"grants":            {Authorized: &owner},
		"grants and labels": {Authorized: &owner, DocType: "guide"},
		"grants and a list": {Authorized: &owner, DocumentIDs: []string{f.own, f.shared}},
		"document set":      {Authorized: &inSet},
	}
	// Whether the server prefers the shared plan depends on its estimates. The second
	// mode always takes it unless the search asks for a plan of its own.
	for _, mode := range []string{"auto", "force_generic_plan"} {
		// Without the count, below its limit and above it.
		for _, limit := range []int{0, 100, 1} {
			for name, filter := range filters {
				t.Run(fmt.Sprintf("%s, limit %d, %s", mode, limit, name), func(t *testing.T) {
					client, err := NewClient(t.Context(), f.c.Pool.Config().ConnString(), func(cfg *pgxpool.Config) {
						cfg.MaxConns = 1
						cfg.ConnConfig.RuntimeParams["plan_cache_mode"] = mode
					})
					require.NoError(t, err)
					t.Cleanup(client.Pool.Close)
					vectors := &VectorStore{client: client, dimensions: 3, table: "chunk_vectors", exactScopeMax: limit}
					for call := 1; call <= 10; call++ {
						chunks, _, searchErr := vectors.QueryFilteredDetailed(t.Context(), retrievalQuery, 10, filter)
						require.NoError(t, searchErr)
						require.NotEmpty(t, chunks)
						var own, shared int64
						require.NoError(t, client.Pool.QueryRow(t.Context(), `SELECT min(custom_plans), sum(generic_plans)::bigint FROM pg_prepared_statements
 WHERE statement LIKE '%chunk_vectors%' AND statement NOT LIKE '%pg_prepared_statements%'`).Scan(&own, &shared))
						require.EqualValues(t, call, own, "call %d", call)
						require.Zero(t, shared, "call %d reused a plan", call)
					}
					var after string
					require.NoError(t, client.Pool.QueryRow(t.Context(), `SHOW plan_cache_mode`).Scan(&after))
					require.Equal(t, mode, after, "the setting must end with the search")
				})
			}
		}
	}
}

// Only a search without grants needs a count that no setting asked for. With grants,
// PostgreSQL chooses the plan.
func TestOtherSearchesKeepTheirStatementAndSettings(t *testing.T) {
	f := newRetrievalFixture(t)
	set := f.createSet(t, f.owner, "unchanged", f.own)
	client, tracer, session := singleConnection(t, f.c)
	vectors := &VectorStore{client: client, dimensions: 3, table: "chunk_vectors"}
	_, initial := session()
	owner := domain.AuthorizedScope{TenantID: f.owner.TenantID, PrincipalID: f.owner.ID}
	inSet := owner
	inSet.DocumentSet = &domain.DocumentSetRef{ID: set.ID}
	planned := strings.Replace(initial, "auto", "force_custom_plan", 1)
	for name, search := range map[string]struct {
		topK   int
		filter domain.VectorFilter
	}{
		"grants":                {10, domain.VectorFilter{Authorized: &owner}},
		"grants, many chunks":   {indexCandidates + 1, domain.VectorFilter{Authorized: &owner}},
		"grants and labels":     {10, domain.VectorFilter{Authorized: &owner, DocType: "guide", Collection: "team"}},
		"document set":          {10, domain.VectorFilter{Authorized: &inSet}},
		"grants and a document": {10, domain.VectorFilter{Authorized: &owner, DocumentIDs: []string{f.own}}},
	} {
		t.Run(name, func(t *testing.T) {
			tracer.statements = nil
			_, report, err := vectors.QueryFilteredDetailed(t.Context(), retrievalQuery, search.topK, search.filter)
			require.NoError(t, err)
			require.False(t, report.ProbeAttempted)
			query, _, ok := searchSQL("chunk_vectors", "[1,0,0]", search.topK, search.filter, false)
			require.True(t, ok)
			want := []string{beginSearchSQL, indexOrderSQL, query, "rollback"}
			var statements []string
			for _, statement := range tracer.statements {
				statements = append(statements, statement.sql)
				if statement.sql == query {
					require.Equal(t, planned, statement.settings)
				}
			}
			require.Equal(t, want, statements)
			_, after := session()
			require.Equal(t, initial, after)
		})
	}
}

func TestRankedSQLFiltersDocumentsBeforeItComputesDistances(t *testing.T) {
	byMetadata := []domain.MetadataCondition{{Key: "team", Op: domain.MetadataEqual, Value: "legal"}}
	for zero, filter := range map[string]domain.VectorFilter{
		"0":                  {DocumentIDs: []string{uuid.NewString()}},
		"0*length(d.status)": {Metadata: byMetadata},
	} {
		query, _, ok := rankedSQL("chunk_vectors", "[1,0,0]", 5, filter)
		require.True(t, ok)
		require.Contains(t, query, "(v.embedding <=> $1::text::vector)+"+zero+" AS distance\n")
	}
}

// A search through the vector index looks at more chunks than the server's defaults.
// It respects what the operator set and leaves the session as it was.
func TestIndexSearchSettings(t *testing.T) {
	c, _ := vectorDatabase(t)
	// Before the extension is loaded its settings are missing, and empty after a rollback.
	const settings = `SELECT concat_ws(' ', coalesce(current_setting('hnsw.ef_search', true), ''), coalesce(current_setting('hnsw.iterative_scan', true), ''),
 coalesce(current_setting('hnsw.max_scan_tuples', true), ''), coalesce(current_setting('hnsw.scan_mem_multiplier', true), ''),
 current_setting('enable_sort'), current_setting('enable_seqscan'), current_setting('jit'))`
	const unloaded, loaded = `SELECT 1`, `SELECT '[1,0,0]'::vector <=> '[1,0,0]'::vector`
	type setting struct{ name, before, want string }
	for kind, search := range map[string]struct {
		begin, settings string
		cases           []setting
	}{
		"for candidates": {beginListedSearchSQL, nearestSettingsSQL, []setting{
			{"before the extension is loaded", unloaded, "1000 relaxed_order 100000 16 off on off"},
			{"after an earlier search ended", unloaded, "1000 relaxed_order 100000 16 off on off"},
			{"with the defaults", loaded, "1000 relaxed_order 100000 16 off on off"},
			{"with higher values of the server", `SET hnsw.max_scan_tuples = 200000; SET hnsw.scan_mem_multiplier = 20.5`, "1000 relaxed_order 200000 20.5 off on off"},
			{"with lower values of the server", `SET hnsw.max_scan_tuples = 10; SET hnsw.scan_mem_multiplier = 1`, "1000 relaxed_order 100000 16 off on off"},
		}},
		"without a filter": {beginStoreSearchSQL, wideIndexSQL, []setting{
			{"before the extension is loaded", unloaded, "1000 strict_order   off off off"},
			{"after an earlier search ended", unloaded, "1000 strict_order   off off off"},
			{"with the defaults", loaded, "1000 strict_order 20000 1 off off off"},
			{"with more candidates than the default", `SET hnsw.ef_search = 150`, "150 strict_order 20000 1 off off off"},
			{"with fewer candidates than the default", `SET hnsw.ef_search = 20`, "20 strict_order 20000 1 off off off"},
		}},
	} {
		client, _, session := singleConnection(t, c)
		backend, _ := session()
		for _, tc := range search.cases {
			t.Run(kind+", "+tc.name, func(t *testing.T) {
				_, err := client.Pool.Exec(t.Context(), tc.before)
				require.NoError(t, err)
				var before, inside, isolation, readOnly, after string
				require.NoError(t, client.Pool.QueryRow(t.Context(), settings).Scan(&before))
				tx, err := client.Pool.BeginTx(t.Context(), pgx.TxOptions{BeginQuery: search.begin})
				require.NoError(t, err)
				defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
				_, err = tx.Exec(t.Context(), search.settings)
				require.NoError(t, err)
				require.NoError(t, tx.QueryRow(t.Context(), settings).Scan(&inside))
				require.NoError(t, tx.QueryRow(t.Context(), `SELECT current_setting('transaction_isolation'), current_setting('transaction_read_only')`).Scan(&isolation, &readOnly))
				require.NoError(t, tx.Rollback(t.Context()))
				require.Equal(t, []string{tc.want, "repeatable read", "on"}, []string{inside, isolation, readOnly})
				require.NoError(t, client.Pool.QueryRow(t.Context(), settings).Scan(&after))
				require.Equal(t, before, after)
			})
		}
		after, _ := session()
		require.Equal(t, backend, after, "the searches must share the connection")
	}

	for name, search := range map[string]struct{ settings, set, want string }{
		"without a filter":            {wideIndexSQL, "150", "150"},
		"with grants":                 {indexOrderSQL, "150", "150"},
		"with grants, nothing is set": {indexOrderSQL, "", "40"},
		"for candidates":              {nearestSettingsSQL, "150", "1000"},
	} {
		t.Run("a number set in the database counts before the extension is loaded, "+name, func(t *testing.T) {
			client, err := NewClient(t.Context(), c.Pool.Config().ConnString(), func(cfg *pgxpool.Config) {
				cfg.MaxConns = 1
				if search.set != "" {
					cfg.ConnConfig.RuntimeParams["hnsw.ef_search"] = search.set
				}
			})
			require.NoError(t, err)
			t.Cleanup(client.Pool.Close)
			tx, err := client.Pool.Begin(t.Context())
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
			_, err = tx.Exec(t.Context(), search.settings)
			require.NoError(t, err)
			_, err = tx.Exec(t.Context(), loaded)
			require.NoError(t, err)
			var candidates string
			require.NoError(t, tx.QueryRow(t.Context(), `SHOW hnsw.ef_search`).Scan(&candidates))
			require.Equal(t, search.want, candidates)
		})
	}
}

// With more matching chunks than every exact limit the vector index is used on
// every call, and its candidates are ranked again.
func TestListedDocumentSearchAboveEveryExactLimitUsesTheIndex(t *testing.T) {
	c, _ := vectorDatabase(t)
	listed, other, fewer, deleting, moved, outside := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, id := range []string{listed, other, fewer, deleting} {
		seedCompletedDocument(t, c, id, "report", "team")
	}
	seedCompletedDocument(t, c, moved, "report", "other")
	seedCompletedDocument(t, c, outside, "note", "other") // Without it the labels would cover the store.
	var index string
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT indexdef FROM pg_indexes WHERE tablename='chunk_vectors' AND indexdef LIKE '%USING hnsw%'`).Scan(&index))
	index, _, _ = strings.Cut(index, " WITH ")
	for _, statement := range []string{
		`DROP INDEX idx_chunk_vectors_embedding`,
		fmt.Sprintf(`INSERT INTO chunk_vectors(chunk_id,document_id,chunk_index,doc_type,collection,text,token_count,embedding)
 SELECT 'chunk-'||i, (CASE WHEN i>%[1]d THEN '%[3]s' ELSE '%[2]s' END)::uuid, i, 'report', 'team', 'text', 1,
  ('[1,'||CASE WHEN i>%[1]d THEN i-%[1]d ELSE 100+i%%1000 END*0.001||','||(i/1000)*0.01||']')::vector
 FROM generate_series(1,%[1]d+50) i
 UNION ALL SELECT 'fewer-'||i, '%[4]s'::uuid, i, 'report', 'team', 'text', 1, ('[1,'||2+i*0.001||',0]')::vector FROM generate_series(1,%[5]d) i
 UNION ALL SELECT 'deleting-1', '%[6]s'::uuid, 1, 'report', 'team', 'text', 1, '[1,0,0]'
 UNION ALL SELECT 'moved-1', '%[7]s'::uuid, 1, 'report', 'team', 'text', 1, '[1,0,0]'
 UNION ALL SELECT 'outside-'||i, '%[8]s'::uuid, i, 'note', 'other', 'text', 1, ('[-1,'||i*0.001||',0]')::vector FROM generate_series(1,14000) i`,
			listedRankedScopeMax+1, listed, other, fewer, listedExactScopeMax+1, deleting, moved, outside),
		// Workers would build it in shared memory, of which a container has little.
		`BEGIN; SET LOCAL max_parallel_maintenance_workers = 0; ` + index + ` WITH (m = 4, ef_construction = 16); COMMIT`,
		`UPDATE documents SET metadata=jsonb_build_object('listed', id IN ('` + listed + `','` + deleting + `'))`,
		`UPDATE documents SET status='deleting' WHERE id='` + deleting + `'`,
		`ANALYZE chunk_vectors`, `ANALYZE documents`,
	} {
		_, err := c.Pool.Exec(t.Context(), statement)
		require.NoError(t, err)
	}
	rows, err := c.Pool.Query(t.Context(), `SELECT chunk_id FROM (SELECT chunk_id, (embedding <=> '[1,0,0]')+0 AS distance FROM chunk_vectors WHERE document_id=$1) s ORDER BY distance, chunk_id LIMIT 10`, listed)
	require.NoError(t, err)
	want, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)

	client, tracer, session := singleConnection(t, c)
	backend, initial := session()
	vectors := &VectorStore{client: client, dimensions: 3, table: "chunk_vectors"}
	// The nearest chunks of all belong to a document that is being deleted, and to
	// one that has the label no longer.
	for name, filter := range map[string]domain.VectorFilter{
		"list":           {DocumentIDs: []string{listed, deleting}},
		"list and label": {DocumentIDs: []string{listed, deleting, moved}, Collection: "team"},
		"metadata":       {Metadata: []domain.MetadataCondition{{Key: "listed", Op: domain.MetadataEqual, Value: true}}},
		"collection":     {Collection: "team"},
		"both labels":    {Collection: "team", DocType: "report"},
	} {
		t.Run(name, func(t *testing.T) {
			for range 7 {
				tracer.statements = nil
				chunks, report, searchErr := vectors.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 10, filter)
				require.NoError(t, searchErr)
				require.NoError(t, tracer.err)
				// Workers fail for lack of shared memory when many searches run at once.
				for _, statement := range tracer.statements[1 : len(tracer.statements)-1] {
					require.Equal(t, "0", strings.Fields(statement.settings)[4], statement.sql)
				}
				require.Equal(t, SearchReport{Strategy: SearchStrategyHNSW, Status: SearchStatusOK, ProbeAttempted: true, Probed: true, Candidates: listedRankedScopeMax + 1}, report)
				got := make([]string, len(chunks))
				for i, chunk := range chunks {
					got[i] = string(chunk.Chunk.ID)
				}
				require.Equal(t, want, got)
			}
			query, args := nearestSQL("chunk_vectors", "[1,0,0]", 10, filter)
			ranking := tracer.statements[len(tracer.statements)-2]
			require.Equal(t, query, ranking.sql)
			require.Equal(t, withUUIDs(slices.Clone(args)), ranking.args)
			require.Equal(t, listedCandidates, args[len(args)-2])
			// The index returns its candidates only roughly in order, so all of them are
			// read before the nearest are chosen.
			read, planErr := explainVectorPlan(t.Context(), c, nearestSettingsSQL, "EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF, SUMMARY OFF) "+query, args...)
			require.NoError(t, planErr)
			require.Regexp(t, fmt.Sprintf(`Limit \(actual rows=%d(\.00)? loops=1\)`, listedCandidates), read)
			// The estimates speak against the index here, and it is used all the same.
			const dearIndex = `SET LOCAL random_page_cost = 100000`
			for settings, used := range map[string]bool{dearIndex: false, dearIndex + ";" + nearestSettingsSQL: true} {
				plan, planErr := explainVectorPlan(t.Context(), c, settings, "EXPLAIN "+query, args...)
				require.NoError(t, planErr)
				require.Equal(t, used, strings.Contains(plan, "Index Scan using idx_chunk_vectors_embedding"), plan)
			}
		})
	}
	chunks, report, err := vectors.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 2, domain.VectorFilter{DocumentIDs: []string{fewer}})
	require.NoError(t, err)
	require.Equal(t, SearchReport{Strategy: SearchStrategyExact, Status: SearchStatusOK, ProbeAttempted: true, Probed: true, Candidates: listedExactScopeMax + 1}, report)
	require.Equal(t, []string{"fewer-1", "fewer-2"}, []string{string(chunks[0].Chunk.ID), string(chunks[1].Chunk.ID)})
	// With one chunk less the same document is searched exactly, whatever the setting.
	_, err = c.Pool.Exec(t.Context(), `DELETE FROM chunk_vectors WHERE chunk_id='chunk-1'`)
	require.NoError(t, err)
	for _, setting := range []int{0, maxExactScopeLimit} {
		vectors.exactScopeMax = setting
		chunks, report, err = vectors.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 10, domain.VectorFilter{DocumentIDs: []string{listed}})
		require.NoError(t, err)
		require.Equal(t, SearchReport{Strategy: SearchStrategyExact, Status: SearchStatusOK, ProbeAttempted: true, Probed: true, Candidates: listedRankedScopeMax}, report)
		require.Len(t, chunks, 10)
	}
	after, restored := session()
	require.Equal(t, backend, after, "the searches must share the connection")
	require.Equal(t, initial, restored, "the settings must end with the search")
}
