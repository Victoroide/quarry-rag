package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

const recutText = "The first sentence of a stored text. The second one follows it. A third one is here too. The fourth one ends the text."

// recutChunks cuts a text and gives every chunk a vector that marks the cut.
func recutChunks(ctx context.Context, id domain.DocumentID, text string, size int) []domain.Chunk {
	chunks, err := chunker.NewChunker(size, 0).ChunkForEmbedding(ctx, id, text, nil)
	if err != nil {
		panic(err) // Only a profile or an ended context can refuse a text.
	}
	for i := range chunks {
		chunks[i].Embedding = []float32{1, float32(size), float32(i)}
	}
	return chunks
}

// batchPause stops the first batch after arm until resume is called. An exchange
// sends its vectors as the first batch, after it has deleted the earlier ones.
type batchPause struct {
	armed           atomic.Bool
	reached, resume chan struct{}
	// before runs before each statement that ends with its text.
	before atomic.Pointer[beforeStatement]
}

type beforeStatement struct {
	ending string
	run    func()
}

func (p *batchPause) TraceQueryStart(ctx context.Context, _ *pgx.Conn, query pgx.TraceQueryStartData) context.Context {
	if before := p.before.Load(); before != nil && strings.HasSuffix(query.SQL, before.ending) {
		before.run()
	}
	return ctx
}
func (p *batchPause) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
func (p *batchPause) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	if p.armed.CompareAndSwap(true, false) {
		close(p.reached)
		<-p.resume
	}
	return ctx
}
func (p *batchPause) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}
func (p *batchPause) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData)     {}

// arm returns the function that lets the stopped batch go on. It also runs when
// the test ends, so that a failed test does not wait for its own exchange.
func (p *batchPause) arm(t *testing.T) (release func()) {
	resume := make(chan struct{})
	p.reached, p.resume = make(chan struct{}), resume
	p.armed.Store(true)
	release = sync.OnceFunc(func() { close(resume) })
	t.Cleanup(release)
	return release
}

func recutDatabase(t *testing.T) (*Client, *VectorStore, *batchPause) {
	t.Helper()
	pause := &batchPause{}
	c, v := vectorDatabase(t, WithQueryTracer(pause))
	v.RouteCompletion()
	return c, v, pause
}

// storeCut ingests a text as a worker does, with chunks of the given size.
func storeCut(ctx context.Context, t *testing.T, c *Client, text string, size int) domain.DocumentID {
	t.Helper()
	req := jobsRequest(text)
	req.CallerSupplied, req.DocType, req.Document.Metadata = true, "manual", map[string]any{"team": "a"}
	accepted, err := c.AcceptDocument(ctx, req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, accepted.Outcome)
	job, err := c.ClaimJob(ctx, "recut-test", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	done, err := c.CompleteJob(ctx, *job, recutChunks(ctx, job.Document.ID, text, size), domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, done)
	return job.Document.ID
}

func loadStored(ctx context.Context, t *testing.T, c *Client, id domain.DocumentID) *StoredDocument {
	t.Helper()
	doc, err := c.LoadStoredDocument(ctx, string(id))
	require.NoError(t, err)
	require.NotNil(t, doc)
	return doc
}

// storedCut describes the chunks and vectors of a document, and fails when they do not belong together.
func storedCut(ctx context.Context, t *testing.T, c *Client, id domain.DocumentID) (chunks int, rows string) {
	t.Helper()
	var unpaired int
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE c.id IS NULL OR v.chunk_id IS NULL),count(c.id),
			COALESCE(string_agg(concat_ws('|',replace(c.id::text,'-',''),c.chunk_index,c.text,c.token_count,v.doc_type,v.collection,v.kind,v.quality,v.embedding::text),E'\n' ORDER BY c.chunk_index),'')
		FROM (SELECT * FROM chunks WHERE document_id=$1) c
		FULL JOIN (SELECT * FROM chunk_vectors WHERE document_id=$1) v
			ON v.chunk_id=replace(c.id::text,'-','') AND v.chunk_index=c.chunk_index AND v.text=c.text AND v.token_count=c.token_count`, string(id)).
		Scan(&unpaired, &chunks, &rows))
	require.Zero(t, unpaired, "a chunk without its vector, or a vector without its chunk")
	return chunks, rows
}

func TestExchangeGivesTheRowsOfANewUpload(t *testing.T) {
	c, _, _ := recutDatabase(t)
	ctx := t.Context()
	id := storeCut(ctx, t, c, recutText, 40)
	grantExec(t, c, `UPDATE documents SET completed_at=NOW()-interval '1 day',updated_at=NOW()-interval '1 day' WHERE id=$1`, string(id))
	document := func() (row string) {
		require.NoError(t, c.Pool.QueryRow(ctx, `SELECT (to_jsonb(d)-'chunk_count'-'updated_at')::text FROM documents d WHERE id=$1`, string(id)).Scan(&row))
		return row
	}
	doc := loadStored(ctx, t, c, id)
	_, err := c.ChangeDocumentMetadata(ctx, id, domain.DocumentMetadataChange{Set: map[string]any{"team": "b"}})
	require.NoError(t, err)
	before := document()

	exchanged, err := c.ExchangeChunks(ctx, doc, "", recutChunks(ctx, id, recutText, 12))
	require.NoError(t, err)
	require.True(t, exchanged)
	require.Equal(t, before, document(), "metadata, completion time, identity and vector state stay")
	require.Contains(t, before, `"team": "b"`)
	chunks, rows := storedCut(ctx, t, c, id)
	require.Equal(t, len(recutChunks(ctx, id, recutText, 12)), chunks)
	var declared int
	var recent bool
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT chunk_count,updated_at>NOW()-interval '1 hour' FROM documents WHERE id=$1`, string(id)).Scan(&declared, &recent))
	require.Equal(t, chunks, declared)
	require.True(t, recent)

	// An upload without an ID still finds the document by its text.
	again := jobsRequest(recutText)
	matched, err := c.AcceptDocument(ctx, again)
	require.NoError(t, err)
	require.Equal(t, id, matched.DocumentID)

	require.NoError(t, c.DeleteDocument(ctx, id))
	req := jobsRequest(recutText)
	req.Document.ID, req.CallerSupplied, req.DocType = id, true, "manual"
	_, err = c.AcceptDocument(ctx, req)
	require.NoError(t, err)
	job, err := c.ClaimJob(ctx, "recut-test", time.Minute, 5)
	require.NoError(t, err)
	done, err := c.CompleteJob(ctx, *job, recutChunks(ctx, id, recutText, 12), domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, done)
	_, fresh := storedCut(ctx, t, c, id)
	require.Equal(t, fresh, rows)
}

func TestExchangeRefusesAnotherState(t *testing.T) {
	c, _, _ := recutDatabase(t)
	ctx := t.Context()
	earlier := map[extractor.FileType]int{"": 2}
	for name, change := range map[string]string{
		"open deletion": `INSERT INTO document_deletions(document_id,incarnation,kind,vector_mode,step,held,finalized)
			SELECT id,COALESCE(incarnation,id),'legacy_reservation','local',0,FALSE,FALSE FROM documents WHERE id=$1`,
		"deletion that has begun": `UPDATE documents SET status='deleting' WHERE id=$1`,
		"document in work":        `UPDATE documents SET status='processing' WHERE id=$1`,
		"other collection":        `UPDATE documents SET collection='other' WHERE id=$1`,
		"text of another upload":  `UPDATE documents SET completed_at=completed_at+interval '1 second' WHERE id=$1`,
		"other chunk text":        `UPDATE chunks SET text='changed' WHERE document_id=$1 AND chunk_index=0`,
		"removed document":        `DELETE FROM documents WHERE id=$1`,
	} {
		setRules(c, earlier)
		id := storeCut(ctx, t, c, recutText+name, 40)
		newCutRules(c)
		doc := loadStored(ctx, t, c, id)
		grantExec(t, c, change, string(id))
		var before, after int
		count := `SELECT (SELECT count(*) FROM chunks WHERE document_id=$1)+(SELECT count(*) FROM chunk_vectors WHERE document_id=$1)`
		require.NoError(t, c.Pool.QueryRow(ctx, count, string(id)).Scan(&before))
		marked, err := c.MarkCurrent(ctx, doc)
		require.NoError(t, err, name)
		require.False(t, marked, name)
		var raised int
		require.NoError(t, c.Pool.QueryRow(ctx, `SELECT count(*) FROM documents WHERE id=$1 AND extraction_version<>2`, string(id)).Scan(&raised))
		require.Zero(t, raised, name)
		exchanged, err := c.ExchangeChunks(ctx, doc, "", recutChunks(ctx, id, doc.Text, 12))
		require.NoError(t, err, name)
		require.False(t, exchanged, name)
		require.NoError(t, c.Pool.QueryRow(ctx, count, string(id)).Scan(&after))
		require.Equal(t, before, after, name)
	}

	id := storeCut(ctx, t, c, recutText, 40)
	doc := loadStored(ctx, t, c, id)
	require.NoError(t, c.FreezeWriters(ctx, LegacyGeneration))
	_, err := c.ExchangeChunks(ctx, doc, "", recutChunks(ctx, id, recutText, 12))
	require.ErrorIs(t, err, domain.ErrWritersFrozen)
	_, err = c.MarkCurrent(ctx, doc)
	require.ErrorIs(t, err, domain.ErrWritersFrozen)

	unrouted := jobsDatabase(t)
	_, err = unrouted.ExchangeChunks(ctx, doc, "", nil)
	require.ErrorContains(t, err, "needs vectors in this database")
}

// exchangeRemovals are the ways in which a server with vectors in PostgreSQL removes a document.
var exchangeRemovals = map[string]func(context.Context, *Client, *StoredDocument) error{
	"row":                   func(ctx context.Context, c *Client, doc *StoredDocument) error { return c.DeleteDocument(ctx, doc.ID) },
	"checkpointed deletion": removeStoredCheckpointed,
	"deletion by ID":        removeStoredByID,
}

func removeStoredCheckpointed(ctx context.Context, c *Client, doc *StoredDocument) error {
	return c.DeleteWithCleanup(ctx, doc.ID, newDeletionRecorder().ops(doc.Incarnation))
}

func removeStoredByID(ctx context.Context, c *Client, doc *StoredDocument) error {
	return c.WithLegacyDeletion(ctx, doc.ID, func(store domain.LegacyDocumentStore) error {
		target, err := store.PrepareLegacyDeletion(ctx, doc.ID, domain.LegacyDeletionSpec{})
		if err != nil {
			return err
		}
		if retireErr := store.RetireLegacyDocument(ctx, doc.ID, target); retireErr != nil {
			return retireErr
		}
		return store.CompleteLegacyDeletion(ctx, doc.ID, target, false)
	})
}

// TestExchangeAndOtherWritersTakeLocksInOneOrder stops an exchange after it has
// deleted the earlier vectors and before it writes the first new one. Without the
// first lock on the document, a deletion then holds the document and waits for
// the vectors, and PostgreSQL reports a deadlock.
func TestExchangeAndOtherWritersTakeLocksInOneOrder(t *testing.T) {
	c, v, pause := recutDatabase(t)
	ctx := t.Context()
	for name, remove := range exchangeRemovals {
		if name == "checkpointed deletion" {
			continue // Activation refuses a deletion by ID, so the last subtest covers it.
		}
		t.Run(name, func(t *testing.T) { exchangeDuringRemoval(t, c, v, pause, remove) })
	}
	_, err := c.ActivateDeletion(ctx)
	require.NoError(t, err)
	t.Run("checkpointed deletion", func(t *testing.T) { exchangeDuringRemoval(t, c, v, pause, removeStoredCheckpointed) })
}

func start(work func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- work() }()
	return done
}

func exchangeDuringRemoval(t *testing.T, c *Client, v *VectorStore, pause *batchPause, remove func(context.Context, *Client, *StoredDocument) error) {
	t.Helper()
	ctx := t.Context()
	id := storeCut(ctx, t, c, recutText+uuid.NewString(), 40)
	doc := loadStored(ctx, t, c, id)
	earlier := doc.Chunks[0].Text
	release := pause.arm(t)
	exchange := func(size int, exchanged *bool) func() error {
		return func() (err error) {
			*exchanged, err = c.ExchangeChunks(ctx, doc, "", recutChunks(ctx, id, doc.Text, size))
			return err
		}
	}
	var first, second bool
	firstDone := start(exchange(12, &first))
	<-pause.reached

	// A metadata change and a search do not wait for the vectors.
	_, err := c.ChangeDocumentMetadata(ctx, id, domain.DocumentMetadataChange{Set: map[string]any{"team": "b"}})
	require.NoError(t, err)
	found, err := v.QueryFiltered(ctx, []float32{1, 1, 1}, 10, domain.VectorFilter{DocumentIDs: []string{string(id)}})
	require.NoError(t, err)
	found, err = Visibility{Pool: c.Pool}.VisibleEvidence(ctx, found)
	require.NoError(t, err)
	require.Len(t, found, len(doc.Chunks), "the earlier chunks stay in the answers until the commit")
	require.Equal(t, earlier, found[0].Chunk.Text)

	secondDone := start(exchange(20, &second))
	waitForDocumentLock(t, c, 1)
	removed := start(func() error { return remove(ctx, c, doc) })
	waitForDocumentLock(t, c, 2)
	release()
	require.NoError(t, <-firstDone)
	require.NoError(t, <-secondDone)
	require.NoError(t, <-removed)
	require.True(t, first)
	require.False(t, second, "the chunks are no longer those that the second exchange read")
	chunks, _ := storedCut(ctx, t, c, id)
	require.Zero(t, chunks)
}

// TestExchangeKeepsItsDocumentThroughAnUpdate starts an exchange while an update of the same row is half done. An update
// that stores a large value lets go of the page meanwhile. PostgreSQL then grants a key share lock, and the update
// overwrites it at its end. The deletion that follows would get the document and wait for the vectors.
func TestExchangeKeepsItsDocumentThroughAnUpdate(t *testing.T) {
	c, _, pause := recutDatabase(t)
	for _, name := range []string{"row", "deletion by ID", "checkpointed deletion"} {
		if name == "checkpointed deletion" {
			_, err := c.ActivateDeletion(t.Context())
			require.NoError(t, err)
		}
		t.Run(name, func(t *testing.T) { exchangeDuringUpdate(t, c, pause, exchangeRemovals[name]) })
	}
}

// stopLargeValues locks the table of the large values of documents, which stops an update that stores one in the middle.
func stopLargeValues(t *testing.T, c *Client) pgx.Tx {
	t.Helper()
	ctx := t.Context()
	var index string
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT x.indexrelid::regclass::text FROM pg_class d JOIN pg_index x ON x.indrelid=d.reltoastrelid WHERE d.oid='documents'::regclass`).Scan(&index))
	stop, err := c.Pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { rollbackFencedWriterTx(context.Background(), stop) })
	_, err = stop.Exec(ctx, `REINDEX INDEX `+index)
	require.NoError(t, err)
	return stop
}

// largeText does not get small enough by compression to stay in the row.
func largeText() string {
	var large strings.Builder
	for range 1000 {
		large.WriteString(uuid.NewString())
	}
	return large.String()
}

func lockWaits(ctx context.Context, t *testing.T, c *Client) (waiting int) {
	t.Helper()
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`).Scan(&waiting))
	return waiting
}

func exchangeDuringUpdate(t *testing.T, c *Client, pause *batchPause, remove func(context.Context, *Client, *StoredDocument) error) {
	t.Helper()
	ctx := t.Context()
	id := storeCut(ctx, t, c, recutText+uuid.NewString(), 40)
	doc := loadStored(ctx, t, c, id)

	stop := stopLargeValues(t, c)
	changed := start(func() error {
		_, changeErr := c.ChangeDocumentMetadata(ctx, id, domain.DocumentMetadataChange{Set: map[string]any{"large": largeText()}})
		return changeErr
	})
	waitForDocumentLock(t, c, 1)

	release := pause.arm(t)
	var exchanged bool
	finished := start(func() (err error) {
		exchanged, err = c.ExchangeChunks(ctx, doc, "", recutChunks(ctx, id, doc.Text, 12))
		return err
	})
	limit := time.Now().Add(4 * time.Second)
	for writing := false; !writing && lockWaits(ctx, t, c) < 2; {
		require.True(t, time.Now().Before(limit), "the exchange neither writes nor waits for the update")
		select {
		case <-pause.reached:
			writing = true // It writes vectors under a lock that the update is about to overwrite.
		case <-time.After(5 * time.Millisecond):
		}
	}
	require.NoError(t, stop.Rollback(ctx))
	require.NoError(t, <-changed)
	<-pause.reached
	_, err := c.ChangeDocumentMetadata(ctx, id, domain.DocumentMetadataChange{Set: map[string]any{"team": "b"}})
	require.NoError(t, err, "a metadata change does not wait for the vectors")

	removed := start(func() error { return remove(ctx, c, doc) })
	waitForDocumentLock(t, c, 1)
	release()
	require.NoError(t, <-finished)
	require.NoError(t, <-removed)
	require.True(t, exchanged, "the deletion came later")
	chunks, _ := storedCut(ctx, t, c, id)
	require.Zero(t, chunks)
}

// TestExchangeReadsTheDocumentAfterTheWait lets an exchange wait for a metadata change. With a snapshot from before the
// wait, PostgreSQL would refuse the lock on the changed row.
func TestExchangeReadsTheDocumentAfterTheWait(t *testing.T) {
	c, v := vectorDatabase(t, setRepeatableReadDefault)
	v.RouteCompletion()
	ctx := t.Context()
	doc := loadStored(ctx, t, c, storeCut(ctx, t, c, recutText, 40))
	change, err := c.Pool.Begin(ctx)
	require.NoError(t, err)
	defer rollbackFencedWriterTx(ctx, change)
	_, err = change.Exec(ctx, `UPDATE documents SET metadata='{"team":"b"}' WHERE id=$1`, string(doc.ID))
	require.NoError(t, err)
	var exchanged bool
	finished := start(func() (err error) {
		exchanged, err = c.ExchangeChunks(ctx, doc, "", recutChunks(ctx, doc.ID, doc.Text, 12))
		return err
	})
	waitForDocumentLock(t, c, 1)
	require.NoError(t, change.Commit(ctx))
	require.NoError(t, <-finished)
	require.True(t, exchanged)
}

// TestExchangeWaitsForADocumentWithoutALockOnIt puts a deletion in line behind an update, and an exchange behind both.
// An exchange that already had a lock on the row would wait for the deletion, and the deletion for the exchange.
func TestExchangeWaitsForADocumentWithoutALockOnIt(t *testing.T) {
	c, _, pause := recutDatabase(t)
	ctx := t.Context()
	id := storeCut(ctx, t, c, recutText, 40)
	doc := loadStored(ctx, t, c, id)
	stop := stopLargeValues(t, c)
	change, err := c.Pool.Begin(ctx)
	require.NoError(t, err)
	defer rollbackFencedWriterTx(ctx, change)
	changed := start(func() error {
		_, changeErr := change.Exec(ctx, `UPDATE documents SET metadata=jsonb_build_object('large',$2::text) WHERE id=$1`, string(id), largeText())
		return changeErr
	})
	waitForDocumentLock(t, c, 1)

	reached, resume := make(chan struct{}), make(chan struct{})
	pause.before.Store(&beforeStatement{ending: "FOR NO KEY UPDATE", run: sync.OnceFunc(func() { close(reached); <-resume })})
	finished := start(func() error {
		_, exchangeErr := c.ExchangeChunks(ctx, doc, "", recutChunks(ctx, id, doc.Text, 12))
		return exchangeErr
	})
	<-reached
	removed := start(func() error { return c.DeleteDocument(ctx, id) })
	waitForDocumentLock(t, c, 2)
	require.NoError(t, stop.Rollback(ctx))
	require.NoError(t, <-changed)
	close(resume)
	waitForDocumentLock(t, c, 2)
	require.NoError(t, change.Commit(ctx))
	require.NoError(t, <-removed)
	require.NoError(t, <-finished)
	chunks, _ := storedCut(ctx, t, c, id)
	require.Zero(t, chunks)
}

// TestExchangeBetweenItsTwoLocks lets a deletion ask for the document while only the second transaction has it, or ends
// the session of this transaction.
func TestExchangeBetweenItsTwoLocks(t *testing.T) {
	c, _, pause := recutDatabase(t)
	ctx := t.Context()
	removeBetweenTheLocks(t, c, pause, exchangeRemovals["row"])
	removeBetweenTheLocks(t, c, pause, removeStoredByID)
	_, err := c.ActivateDeletion(ctx)
	require.NoError(t, err)
	removeBetweenTheLocks(t, c, pause, removeStoredCheckpointed)

	doc, finished, resume := exchangeBetweenItsLocks(t, c, pause)
	var ended bool
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT pg_terminate_backend(pid,5000) FROM pg_stat_activity
		WHERE datname=current_database() AND state='idle in transaction' AND query LIKE '%FOR NO KEY UPDATE'`).Scan(&ended))
	require.True(t, ended)
	resume()
	require.ErrorContains(t, <-finished, "end the lock on the document", "an update can have started before the first transaction had its lock")
	require.NoError(t, c.DeleteDocument(ctx, doc.ID))
}

// exchangeBetweenItsLocks starts an exchange that stops before the lock of its first transaction until resume is called.
func exchangeBetweenItsLocks(t *testing.T, c *Client, pause *batchPause) (doc *StoredDocument, finished <-chan error, resume func()) {
	t.Helper()
	ctx := t.Context()
	id := storeCut(ctx, t, c, recutText+uuid.NewString(), 40)
	doc = loadStored(ctx, t, c, id)
	reached, stopped := make(chan struct{}), make(chan struct{})
	resume = sync.OnceFunc(func() { close(stopped) })
	t.Cleanup(resume)
	pause.before.Store(&beforeStatement{ending: "FOR KEY SHARE", run: sync.OnceFunc(func() { close(reached); <-stopped })})
	finished = start(func() error {
		exchanged, err := c.ExchangeChunks(ctx, doc, "", recutChunks(ctx, id, doc.Text, 12))
		if err == nil && !exchanged {
			err = errors.New("the deletion came first")
		}
		return err
	})
	<-reached
	return doc, finished, resume
}

func removeBetweenTheLocks(t *testing.T, c *Client, pause *batchPause, remove func(context.Context, *Client, *StoredDocument) error) {
	t.Helper()
	ctx := t.Context()
	doc, finished, resume := exchangeBetweenItsLocks(t, c, pause)
	removed := start(func() error { return remove(ctx, c, doc) })
	waitForDocumentLock(t, c, 1)
	resume()
	require.NoError(t, <-finished)
	require.NoError(t, <-removed)
	chunks, _ := storedCut(ctx, t, c, doc.ID)
	require.Zero(t, chunks)
}

// TestExchangeGetsItsTurn changes the metadata of a document again and again, so that another update always waits for it.
func TestExchangeGetsItsTurn(t *testing.T) {
	c, _, _ := recutDatabase(t)
	id := storeCut(t.Context(), t, c, recutText, 40)
	doc := loadStored(t.Context(), t, c, id)
	changing, stop := context.WithCancel(t.Context())
	var changes sync.WaitGroup
	defer changes.Wait()
	defer stop()
	var count atomic.Int64
	for range metadataChangePart {
		changes.Go(func() {
			for changing.Err() == nil {
				_, _ = c.ChangeDocumentMetadata(changing, id, domain.DocumentMetadataChange{Set: map[string]any{"count": count.Add(1)}})
			}
		})
	}
	require.Eventually(t, func() bool { return count.Load() > 100 }, 4*time.Second, time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	exchanged, err := c.ExchangeChunks(ctx, doc, "", recutChunks(ctx, id, doc.Text, 12))
	require.NoError(t, err)
	require.True(t, exchanged)
}

// TestUploadDoesNotWaitForAnExchange sends the content of a document again while its vectors are exchanged. An upload
// holds the admission lock, so one that waited for the document would hold up every other upload and each PATCH.
func TestUploadDoesNotWaitForAnExchange(t *testing.T) {
	c, _, pause := recutDatabase(t)
	ctx := t.Context()
	id := storeCut(ctx, t, c, recutText, 40)
	doc := loadStored(ctx, t, c, id)
	release := pause.arm(t)
	exchanged := start(func() error {
		_, err := c.ExchangeChunks(ctx, doc, "", recutChunks(ctx, id, recutText, 12))
		return err
	})
	<-pause.reached
	uploadCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	named := jobsRequest(recutText)
	named.Document.ID, named.CallerSupplied, named.DocType = id, true, "manual"
	for name, req := range map[string]domain.AcceptRequest{"the same text": jobsRequest(recutText), "the same ID": named} {
		accepted, err := c.AcceptDocument(uploadCtx, req)
		require.NoError(t, err, name)
		require.Equal(t, domain.AcceptDuplicate, accepted.Outcome, name)
		require.Equal(t, id, accepted.DocumentID, name)
	}
	release()
	require.NoError(t, <-exchanged)
}

func TestSearchFindsTheNewChunksAfterAnExchange(t *testing.T) {
	c, v, _ := recutDatabase(t)
	ctx := t.Context()
	id := storeCut(ctx, t, c, recutText, 40)
	filter := domain.VectorFilter{DocumentIDs: []string{string(id)}}
	stale, err := v.QueryFiltered(ctx, []float32{1, 1, 1}, 10, filter)
	require.NoError(t, err)
	next := recutChunks(ctx, id, recutText, 12)
	exchanged, err := c.ExchangeChunks(ctx, loadStored(ctx, t, c, id), "", next)
	require.NoError(t, err)
	require.True(t, exchanged)
	visibility := Visibility{Pool: c.Pool}
	stale, err = visibility.VisibleEvidence(ctx, stale)
	require.NoError(t, err)
	require.Empty(t, stale, "a hit from before the exchange never passes as a new chunk")
	fresh, err := v.QueryFiltered(ctx, []float32{1, 1, 1}, 10, filter)
	require.NoError(t, err)
	fresh, err = visibility.VisibleEvidence(ctx, fresh)
	require.NoError(t, err)
	require.Len(t, fresh, len(next))
}

func TestExchangeLetsAFreezeGoFirst(t *testing.T) {
	c, _, pause := recutDatabase(t)
	ctx := t.Context()
	one, two := storeCut(ctx, t, c, recutText+"one", 40), storeCut(ctx, t, c, recutText+"two", 40)
	exchange := func(id domain.DocumentID) func() error {
		doc := loadStored(ctx, t, c, id)
		return func() error {
			_, err := c.ExchangeChunks(ctx, doc, "", recutChunks(ctx, id, doc.Text, 12))
			return err
		}
	}
	first, second := exchange(one), exchange(two)
	release := pause.arm(t)
	earlier := start(first)
	<-pause.reached
	frozen := start(func() error { return c.FreezeWriters(ctx, LegacyGeneration) })
	waitForDocumentLock(t, c, 1)
	later := start(second)
	waitForDocumentLock(t, c, 2)
	release()
	require.NoError(t, <-earlier)
	require.NoError(t, <-frozen)
	require.ErrorIs(t, <-later, domain.ErrWritersFrozen)
}

// TestExchangeRaces lets two exchanges, a new number, metadata changes and a
// deletion start at about the same time, again and again. No order may end in a
// deadlock, a chunk without its vector, or a lost number or metadata change.
func TestExchangeRaces(t *testing.T) {
	c, _, _ := recutDatabase(t)
	ctx := t.Context()
	large := largeText() // An update of a row with a large value lets go of its page in the middle.
	race := func(rounds int, removals ...func(context.Context, *Client, *StoredDocument) error) {
		for round := range rounds {
			setRules(c, map[extractor.FileType]int{"": 2})
			id := storeCut(ctx, t, c, fmt.Sprintf("%s Round %d of %s.", strings.Repeat(recutText+" ", 4), round, uuid.NewString()), 40)
			newCutRules(c)
			doc := loadStored(ctx, t, c, id)
			var exchanged atomic.Int32
			exchange := func(size int) func() error {
				return func() error {
					ok, err := c.ExchangeChunks(ctx, doc, "", recutChunks(ctx, id, doc.Text, size))
					if ok {
						exchanged.Add(1)
					}
					return err
				}
			}
			patch := func(field string) func() error {
				return func() error {
					_, err := c.ChangeDocumentMetadata(ctx, id, domain.DocumentMetadataChange{Set: map[string]any{field: round, "large": large}})
					return err
				}
			}
			mark := func() error {
				_, err := c.MarkCurrent(ctx, doc)
				return err
			}
			work := []func() error{exchange(12), exchange(20), patch("x"), patch("y"), mark}
			removed := round%2 == 0
			if removed {
				remove := removals[round/2%len(removals)]
				work = append(work, func() error { return remove(ctx, c, doc) })
			}
			errs := make([]error, len(work))
			var group sync.WaitGroup
			for i, run := range work {
				group.Go(func() {
					// Another order in every round, and the same ones in every run.
					time.Sleep(time.Duration((round*7919+i*2713)%4000) * time.Microsecond)
					errs[i] = run()
				})
			}
			group.Wait()
			chunks, _ := storedCut(ctx, t, c, id)
			for i, err := range errs {
				if gone := removed && (i == 2 || i == 3); !gone {
					require.NoError(t, err, "round %d, writer %d", round, i)
				}
			}
			if removed {
				require.Zero(t, chunks)
				continue
			}
			require.EqualValues(t, 1, exchanged.Load(), "one of two exchanges finds the chunks that it read")
			var metadata string
			var version *int
			require.NoError(t, c.Pool.QueryRow(ctx, `SELECT metadata::text,extraction_version FROM documents WHERE id=$1`, string(id)).Scan(&metadata, &version))
			fields := decodedFields(t, metadata)
			require.Equal(t, json.Number(fmt.Sprint(round)), fields["x"])
			require.Equal(t, json.Number(fmt.Sprint(round)), fields["y"])
			require.Equal(t, new(3), version)
		}
	}
	const rounds = 40
	race(rounds, exchangeRemovals["row"], removeStoredByID)
	_, err := c.ActivateDeletion(ctx)
	require.NoError(t, err)
	race(rounds/2, removeStoredCheckpointed)
}

func TestLoadStoredDocument(t *testing.T) {
	c, _, _ := recutDatabase(t)
	ctx := t.Context()
	id := storeCut(ctx, t, c, recutText, 12)
	doc := loadStored(ctx, t, c, id)
	require.Equal(t, recutText, doc.Text)
	require.Equal(t, "manual", doc.DocType)
	require.Nil(t, doc.FileType)
	require.Nil(t, doc.Sections)
	require.True(t, doc.SameCut(recutChunks(ctx, id, recutText, 12)))
	require.False(t, doc.SameCut(recutChunks(ctx, id, recutText, 40)))

	marked, err := chunker.NewChunker(12, 0).ChunkForEmbeddingWithLineBoundaries(ctx, id, recutText, nil)
	require.NoError(t, err)
	require.False(t, doc.SameCut(marked), "stored chunks without line boundaries get them")
	grantExec(t, c, `UPDATE chunks SET source_line_boundaries='{}' WHERE document_id=$1`, string(id))
	doc = loadStored(ctx, t, c, id)
	require.True(t, doc.SameCut(marked))
	require.True(t, doc.SameCut(recutChunks(ctx, id, recutText, 12)), "a cut that records no boundaries does not remove them")

	positions := []int{0, len(doc.Chunks) - 1}
	vectors, err := c.StoredVectors(ctx, id, positions)
	require.NoError(t, err)
	require.Len(t, vectors, 2)
	require.Equal(t, []float32{1, 12, float32(positions[1])}, vectors[doc.Chunks[positions[1]].Text])

	pages := `[{"number":1,"state":"complete","sections":[{"page":1,"text":"one"}]},{"number":2,"state":"complete","sections":[{"page":2,"table_id":"t","row_id":"r","text":"two"}]}]`
	grantExec(t, c, `INSERT INTO document_pdf_extractions(document_id,profile,manifest,coverage,page_results) VALUES($1,$2,'{}','complete',$3)`, string(id), domain.LayoutPDFProfile, pages)
	grantExec(t, c, `UPDATE documents SET file_type='pdf' WHERE id=$1`, string(id))
	doc = loadStored(ctx, t, c, id)
	require.Equal(t, []domain.LayoutSection{{Page: 1, Text: "one"}, {Page: 2, TableID: "t", RowID: "r", Text: "two"}}, doc.Sections)
	require.Equal(t, "pdf", *doc.FileType)

	for _, status := range []string{"processing", "failed", "deleting"} {
		grantExec(t, c, `UPDATE documents SET status=$2 WHERE id=$1`, string(id), status)
		doc, err = c.LoadStoredDocument(ctx, string(id))
		require.NoError(t, err)
		require.Nil(t, doc, status)
	}
}

func TestRecutSelection(t *testing.T) {
	c, _, _ := recutDatabase(t)
	ctx := t.Context()
	ids := make([]string, 5)
	for i := range ids {
		ids[i] = fmt.Sprintf("10000000-0000-4000-8000-%012d", i)
		grantExec(t, c, `INSERT INTO documents(id,content,metadata,status,chunk_count,collection) VALUES($1,'text','{}','completed',0,$2)`, ids[i], []string{"", "b"}[i%2])
	}
	list := func(collection *string, after string, limit int) []string {
		found, err := c.RecutDocumentIDs(ctx, collection, false, after, limit)
		require.NoError(t, err)
		return found
	}
	none, named := "", "b"
	require.Equal(t, ids, list(nil, "", 10))
	require.Equal(t, ids[2:4], list(nil, ids[1], 2))
	require.Equal(t, []string{ids[0], ids[2], ids[4]}, list(&none, "", 10))
	require.Equal(t, []string{ids[3]}, list(&named, ids[1], 10))

	grantExec(t, c, `UPDATE documents SET status='failed' WHERE id=$1`, ids[0])
	grantExec(t, c, `UPDATE documents SET status='processing' WHERE id=$1`, ids[1])
	grantExec(t, c, `INSERT INTO document_deletions(document_id,incarnation,kind,vector_mode,step,held,finalized) VALUES($1,$1,'legacy_reservation','local',0,FALSE,FALSE)`, ids[2])
	fixture := fixtureShapedID()
	accepted, err := c.AcceptDocument(ctx, fixtureRequest(fixture, uuid.NewString(), "postgres"))
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, accepted.Outcome)
	grantExec(t, c, `UPDATE documents SET status='completed' WHERE id=$1`, string(fixture))
	require.Equal(t, ids[3:], list(nil, "", 10))
	unfinished, err := c.CountUnfinishedDocuments(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, 2, unfinished)
	unfinished, err = c.CountUnfinishedDocuments(ctx, &named)
	require.NoError(t, err)
	require.Equal(t, 1, unfinished)
}
