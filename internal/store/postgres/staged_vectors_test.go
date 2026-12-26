package postgres

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// documentRemovals are the ways to delete a document before checkpointed deletion is active.
var documentRemovals = map[string]func(context.Context, *Client, *StoredDocument) error{
	"row":            exchangeRemovals["row"],
	"deletion by ID": removeStoredByID,
	"deletion by ID with a hosted index": func(ctx context.Context, c *Client, doc *StoredDocument) error {
		return c.WithLegacyDeletion(ctx, doc.ID, func(store domain.LegacyDocumentStore) error {
			target, err := store.PrepareLegacyDeletion(ctx, doc.ID, hostedSpec)
			if err != nil {
				return err
			}
			if retireErr := store.RetireLegacyDocument(ctx, doc.ID, target); retireErr != nil {
				return retireErr
			}
			return store.CompleteLegacyDeletion(ctx, doc.ID, target, false)
		})
	},
	"live document": func(ctx context.Context, c *Client, doc *StoredDocument) error {
		return c.RemoveLiveDocument(ctx, &domain.Document{ID: doc.ID, Incarnation: doc.Incarnation})
	},
}

func stagedIndex(t *testing.T, c *Client) *VectorStore {
	t.Helper()
	staged, err := CreateGenerationVectorStore(t.Context(), c, 3, "g2")
	require.NoError(t, err)
	return staged
}

// stagedChunks are the chunks of a document as make reindex writes them.
func stagedChunks(ctx context.Context, doc *StoredDocument) []domain.Chunk {
	chunks := recutChunks(ctx, doc.ID, doc.Text, 12)
	for i := range chunks {
		chunks[i].VectorIncarnation = doc.Incarnation
	}
	return chunks
}

func countStaged(ctx context.Context, t *testing.T, c *Client, id domain.DocumentID) (rows int) {
	t.Helper()
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT count(*) FROM chunk_vectors_g2 WHERE document_id=$1`, string(id)).Scan(&rows))
	return rows
}

// TestStagedBatchGoesWithItsDocument writes a batch while an update of the document is half done, and deletes the
// document before the batch is committed. PostgreSQL grants the lock of the foreign key check in this moment and loses
// it, so this lock alone does not keep the deletion waiting.
func TestStagedBatchGoesWithItsDocument(t *testing.T) {
	for isolation, options := range map[string][]Option{"read committed": nil, repeatableReadDefault: {setRepeatableReadDefault}} {
		t.Run(isolation, func(t *testing.T) {
			pause := &batchPause{}
			c, v := vectorDatabase(t, append(options, WithQueryTracer(pause))...)
			v.RouteCompletion()
			staged := stagedIndex(t, c)
			for name, remove := range documentRemovals {
				t.Run(name, func(t *testing.T) { removeDuringStagedBatch(t, c, staged, pause, remove) })
			}
			_, err := c.ActivateDeletion(t.Context())
			require.NoError(t, err)
			t.Run("checkpointed deletion", func(t *testing.T) { removeDuringStagedBatch(t, c, staged, pause, removeStoredCheckpointed) })
		})
	}
}

func removeDuringStagedBatch(t *testing.T, c *Client, staged *VectorStore, pause *batchPause, remove func(context.Context, *Client, *StoredDocument) error) {
	t.Helper()
	ctx := t.Context()
	doc := loadStored(ctx, t, c, storeCut(ctx, t, c, recutText+uuid.NewString(), 40))
	stop := stopLargeValues(t, c)
	changed := start(func() error {
		_, err := c.ChangeDocumentMetadata(ctx, doc.ID, domain.DocumentMetadataChange{Set: map[string]any{"large": largeText()}})
		return err
	})
	waitForDocumentLock(t, c, 1)

	reached, resume := make(chan struct{}), make(chan struct{})
	var stopped atomic.Bool
	pause.before.Store(&beforeStatement{ending: "commit", run: func() {
		if stopped.CompareAndSwap(false, true) {
			close(reached)
			<-resume
		}
	}})
	written := start(func() error { return staged.Upsert(ctx, "", stagedChunks(ctx, doc)) })
	select {
	case <-reached:
	case <-time.After(4 * time.Second):
		close(resume)
		require.FailNow(t, "the batch did not reach its commit")
	}
	require.NoError(t, stop.Rollback(ctx))
	require.NoError(t, <-changed)

	removed := start(func() error { return remove(ctx, c, doc) })
	limit := time.Now().Add(4 * time.Second)
	for len(removed) == 0 && lockWaits(ctx, t, c) == 0 && time.Now().Before(limit) {
		time.Sleep(5 * time.Millisecond)
	}
	close(resume)
	require.NoError(t, <-written)
	require.NoError(t, <-removed)
	require.Zero(t, countStaged(ctx, t, c, doc.ID), "no text of a deleted document stays")
}

// TestStagedBatchBelongsToOneLifetime writes vectors that were computed for a document which is gone, or whose ID
// another document has now.
func TestStagedBatchBelongsToOneLifetime(t *testing.T) {
	c, _, _ := recutDatabase(t)
	ctx := t.Context()
	staged := stagedIndex(t, c)
	for name, again := range map[string]bool{"deleted": false, "ID used again": true} {
		t.Run(name, func(t *testing.T) {
			doc := loadStored(ctx, t, c, storeCut(ctx, t, c, recutText+uuid.NewString(), 40))
			chunks := stagedChunks(ctx, doc)
			require.NoError(t, c.DeleteDocument(ctx, doc.ID))
			if again {
				req := jobsRequest("another text")
				req.CallerSupplied, req.Document.ID = true, doc.ID
				accepted, err := c.AcceptDocument(ctx, req)
				require.NoError(t, err)
				require.Equal(t, domain.AcceptAccepted, accepted.Outcome)
			}
			err := staged.Upsert(ctx, "", chunks)
			require.ErrorIs(t, err, ErrVectorDocumentGone)
			require.False(t, domain.VectorMutationUncertain(err), "nothing was written")
			require.Zero(t, countStaged(ctx, t, c, doc.ID))
		})
	}
}

// TestStagedBatchChecksItsDocumentAfterTheWait lets a batch wait for a removal, and then sees that the document is gone.
func TestStagedBatchChecksItsDocumentAfterTheWait(t *testing.T) {
	c, _ := vectorDatabase(t, setRepeatableReadDefault)
	ctx := t.Context()
	staged := stagedIndex(t, c)
	doc := loadStored(ctx, t, c, storeCut(ctx, t, c, recutText, 40))
	removal, err := c.beginRemoval(ctx)
	require.NoError(t, err)
	defer rollbackFencedWriterTx(ctx, removal)
	require.NoError(t, lockDocumentVectors(ctx, removal, doc.ID))
	_, err = removal.Exec(ctx, `DELETE FROM documents WHERE id=$1`, string(doc.ID))
	require.NoError(t, err)
	written := start(func() error { return staged.Upsert(ctx, "", stagedChunks(ctx, doc)) })
	waitForDocumentLock(t, c, 1)
	require.NoError(t, removal.Commit(ctx))
	require.ErrorIs(t, <-written, ErrVectorDocumentGone)
}

// TestDocumentRemovalsWaitForVectorsBeforeTheRow holds the vector key of a document, as a batch does. A removal that
// already had the row would wait for the batch, and the foreign key check of the batch for the removal.
func TestDocumentRemovalsWaitForVectorsBeforeTheRow(t *testing.T) {
	c, _, _ := recutDatabase(t)
	for name, remove := range documentRemovals {
		t.Run(name, func(t *testing.T) { removeStoredDuringVectorWrite(t, c, remove) })
	}
	t.Run("evaluation fixture", func(t *testing.T) { removeFixtureDuringVectorWrite(t, c) })
	_, err := c.ActivateDeletion(t.Context())
	require.NoError(t, err)
	t.Run("checkpointed deletion", func(t *testing.T) { removeStoredDuringVectorWrite(t, c, removeStoredCheckpointed) })
}

func removeStoredDuringVectorWrite(t *testing.T, c *Client, remove func(context.Context, *Client, *StoredDocument) error) {
	t.Helper()
	ctx := t.Context()
	doc := loadStored(ctx, t, c, storeCut(ctx, t, c, recutText+uuid.NewString(), 40))
	removeDuringVectorWrite(t, c, doc.ID, func() error { return remove(ctx, c, doc) })
}

func removeFixtureDuringVectorWrite(t *testing.T, c *Client) {
	t.Helper()
	ctx := t.Context()
	fixture := admitFixture(t, c, "postgres")
	completeFixture(t, c, fixture, "postgres")
	var state string
	removeDuringVectorWrite(t, c, fixture.id, func() (err error) {
		state, err = c.DeleteEvaluationFixture(ctx, fixture.id, fixture.receipt, fixture.incarnation, "postgres", func(context.Context) error { return nil })
		return err
	})
	require.Equal(t, domain.FixtureDeleted, state)
}

func removeDuringVectorWrite(t *testing.T, c *Client, id domain.DocumentID, remove func() error) {
	t.Helper()
	ctx := t.Context()
	writer, err := c.Pool.Begin(ctx)
	require.NoError(t, err)
	defer rollbackFencedWriterTx(ctx, writer)
	_, err = writer.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(`+documentVectorLockKey+`)`, string(id))
	require.NoError(t, err)
	removed := start(remove)
	waitForDocumentLock(t, c, 1)
	_, err = writer.Exec(ctx, `SELECT 1 FROM documents WHERE id=$1 FOR UPDATE NOWAIT`, string(id))
	require.NoError(t, err, "a removal that waits holds the row")
	require.Empty(t, removed)
	require.NoError(t, writer.Rollback(ctx))
	require.NoError(t, <-removed)
	var stored bool
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM documents WHERE id=$1)`, string(id)).Scan(&stored))
	require.False(t, stored)
}

// TestStagedBatchTakesItsDocumentsInOneOrder stops a batch at its first document and checks that it holds no other one.
func TestStagedBatchTakesItsDocumentsInOneOrder(t *testing.T) {
	c, _, _ := recutDatabase(t)
	ctx := t.Context()
	staged := stagedIndex(t, c)
	docs := make([]*StoredDocument, 3)
	for i := range docs {
		docs[i] = loadStored(ctx, t, c, storeCut(ctx, t, c, recutText+uuid.NewString(), 40))
	}
	slices.SortFunc(docs, func(a, b *StoredDocument) int { return strings.Compare(string(b.ID), string(a.ID)) })
	var chunks []domain.Chunk
	for _, doc := range docs {
		chunks = append(chunks, stagedChunks(ctx, doc)...)
	}
	removal, err := c.Pool.Begin(ctx)
	require.NoError(t, err)
	defer rollbackFencedWriterTx(ctx, removal)
	first := docs[len(docs)-1].ID
	require.NoError(t, lockDocumentVectors(ctx, removal, first))
	written := start(func() error { return staged.Upsert(ctx, "", chunks) })
	waitForDocumentLock(t, c, 1)
	for _, doc := range docs[:len(docs)-1] {
		var free bool
		require.NoError(t, removal.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(`+documentVectorLockKey+`)`, string(doc.ID)).Scan(&free))
		require.True(t, free, "the batch holds a document that comes after the one it waits for")
	}
	require.NoError(t, removal.Rollback(ctx))
	require.NoError(t, <-written)
	for _, doc := range docs {
		require.Positive(t, countStaged(ctx, t, c, doc.ID))
	}
}

// TestStagingRaces stages a document that is already staged, while it is cut again, changed and deleted. No order may
// end in a deadlock, in vectors without their document, or in a document without its vectors.
func TestStagingRaces(t *testing.T) {
	c, _, _ := recutDatabase(t)
	ctx := t.Context()
	staged := stagedIndex(t, c)
	large := largeText()
	race := func(rounds int, removals ...func(context.Context, *Client, *StoredDocument) error) {
		for round := range rounds {
			doc := loadStored(ctx, t, c, storeCut(ctx, t, c, recutText+uuid.NewString(), 40))
			chunks := stagedChunks(ctx, doc)
			require.NoError(t, staged.Upsert(ctx, "", chunks))
			stage := func() error { return staged.Upsert(ctx, "", chunks) }
			patch := func() error {
				_, err := c.ChangeDocumentMetadata(ctx, doc.ID, domain.DocumentMetadataChange{Set: map[string]any{"large": large}})
				return err
			}
			work := []func() error{stage, stage, patch, func() error {
				_, err := c.ExchangeChunks(ctx, doc, "", recutChunks(ctx, doc.ID, doc.Text, 20))
				return err
			}}
			removed := round%4 != 0
			if removed {
				work = append(work, func() error { return removals[round%len(removals)](ctx, c, doc) })
			}
			errs := make([]error, len(work))
			var group sync.WaitGroup
			for i, run := range work {
				group.Go(func() {
					time.Sleep(time.Duration((round*7919+i*2713)%3000) * time.Microsecond)
					errs[i] = run()
				})
			}
			group.Wait()
			for i, err := range errs {
				switch {
				case removed && i < 2 && err != nil:
					require.ErrorIs(t, err, ErrVectorDocumentGone, "round %d, batch %d", round, i)
				case removed && i == 2 && err != nil:
					require.True(t, errors.Is(err, domain.ErrDocumentNotFound) || errors.Is(err, domain.ErrDocumentDeletionOpen), "round %d: %v", round, err)
				default:
					require.NoError(t, err, "round %d, writer %d", round, i)
				}
			}
			want := len(chunks)
			if removed {
				want = 0
			}
			require.Equal(t, want, countStaged(ctx, t, c, doc.ID), "round %d", round)
		}
	}
	const rounds = 40
	race(rounds, documentRemovals["row"], documentRemovals["deletion by ID"], documentRemovals["live document"])
	_, err := c.ActivateDeletion(ctx)
	require.NoError(t, err)
	race(rounds/2, removeStoredCheckpointed)
}

// TestPublishedStatementsForTextWithoutADocument runs the statements of the backup guide as psql does: each row of their
// result is the next statement.
func TestPublishedStatementsForTextWithoutADocument(t *testing.T) {
	c, _, _ := recutDatabase(t)
	ctx := t.Context()
	staged, err := CreateGenerationVectorStore(ctx, c, 3, "g2")
	require.NoError(t, err)
	words, err := c.ChunkWords("g2")
	require.NoError(t, err)
	require.NoError(t, words.Create(ctx))
	staged.words = words
	grantExec(t, c, `CREATE TABLE chunk_vectors_2024(document_id UUID)`)
	kept := loadStored(ctx, t, c, storeCut(ctx, t, c, recutText, 40))
	left := loadStored(ctx, t, c, storeCut(ctx, t, c, recutText+" Left over.", 40))
	for _, doc := range []*StoredDocument{kept, left} {
		require.NoError(t, staged.Upsert(ctx, "", stagedChunks(ctx, doc)))
	}
	// Without triggers, as while a dump is restored, neither the vectors nor the words go with their document.
	conn, err := c.Pool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	for _, statement := range []string{`SET session_replication_role=replica`, `DELETE FROM documents WHERE id='` + string(left.ID) + `'`} {
		_, err = conn.Exec(ctx, statement)
		require.NoError(t, err)
	}
	defer func() {
		_, resetErr := conn.Exec(context.WithoutCancel(ctx), `RESET session_replication_role`)
		require.NoError(t, resetErr)
	}()

	generated := func(marker string) (statements []string) {
		published, isGexec := strings.CutSuffix(strings.TrimSpace(pgtest.PublishedSQL(t, "../../../docs", "backup-restore.md", marker)), `\gexec`)
		require.True(t, isGexec)
		rows, queryErr := conn.Query(ctx, published)
		require.NoError(t, queryErr)
		statements, queryErr = pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, queryErr)
		return statements
	}
	count := func() map[string]int {
		found := map[string]int{}
		for _, statement := range generated("without a document") {
			var table string
			var rows int
			require.NoError(t, conn.QueryRow(ctx, statement).Scan(&table, &rows))
			found[table] = rows
		}
		return found
	}
	rows := len(stagedChunks(ctx, left))
	require.Equal(t, map[string]int{"chunk_vectors": len(left.Chunks), "chunk_vectors_2024": 0, "chunk_vectors_g2": rows, "chunk_words_g2": rows}, count())
	require.Equal(t, rows, countStaged(ctx, t, c, left.ID), "counting changes nothing")
	for _, statement := range generated("DELETE FROM") {
		_, err = conn.Exec(ctx, statement)
		require.NoError(t, err)
	}
	require.Equal(t, map[string]int{"chunk_vectors": 0, "chunk_vectors_2024": 0, "chunk_vectors_g2": 0, "chunk_words_g2": 0}, count())
	require.Equal(t, len(stagedChunks(ctx, kept)), countStaged(ctx, t, c, kept.ID))
}
