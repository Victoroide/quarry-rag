package worker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/stretchr/testify/require"
)

// incarnationStore is a queue whose documents have an incarnation, as in PostgreSQL.
type incarnationStore struct {
	*queueStore
	asked atomic.Int64
}

func (s *incarnationStore) ClaimJobInScope(ctx context.Context, owner string, lease time.Duration, attempts int, fixture string, text, mixed, layout bool, scope domain.ClaimScope) (*domain.Job, error) {
	job, err := s.queueStore.ClaimJobInScope(ctx, owner, lease, attempts, fixture, text, mixed, layout, scope)
	if job != nil {
		job.Incarnation = "incarnation of " + string(job.Document.ID)
	}
	return job, err
}

func (s *incarnationStore) ClaimPDFProfilesForFixtureStore(ctx context.Context, owner string, lease time.Duration, attempts int, fixture string, text, mixed, layout bool) (*domain.Job, error) {
	return s.ClaimJobInScope(ctx, owner, lease, attempts, fixture, text, mixed, layout, domain.ClaimScope{Text: true, Detection: true})
}

func (s *incarnationStore) ProcessingIncarnations(_ context.Context, ids []domain.DocumentID) (processing []string, err error) {
	s.asked.Add(1)
	for _, id := range ids {
		if s.job(string(id)).state == "processing" {
			processing = append(processing, "incarnation of "+string(id))
		}
	}
	return processing, nil
}

// manyChunks cuts every document into the same number of different chunks.
type manyChunks int

func (manyChunks) ID() pipeline.StageID { return pipeline.StageChunk }
func (n manyChunks) Run(_ context.Context, ic *pipeline.IngestContext) error {
	ic.Chunks = nil
	for i := range int(n) {
		ic.Chunks = append(ic.Chunks, domain.Chunk{ID: domain.ChunkID(fmt.Sprint(i)), DocumentID: ic.DocumentID, Index: i, Text: fmt.Sprint(ic.RawText, " ", i)})
	}
	return nil
}

// limitedServer embeds the first chunks and lets the others wait until their attempt ends. It always answers the
// short request with which the worker finds out whether it is there.
type limitedServer struct {
	mu     sync.Mutex
	left   int
	chunks []string
}

// asked returns the chunks sent since the last call.
func (l *limitedServer) asked() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	chunks := l.chunks
	l.chunks = nil
	return chunks
}

func (l *limitedServer) allow(requests int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.left = requests
}

func (l *limitedServer) embed(ctx context.Context, text string) error {
	if text == "ping" {
		return nil
	}
	l.mu.Lock()
	l.chunks = append(l.chunks, text)
	l.left--
	answered := l.left >= 0
	l.mu.Unlock()
	if answered {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

type keptCase struct {
	store  *incarnationStore
	model  *servers
	server *limitedServer
	stage  *pipeline.EmbedStage
	worker *Worker
}

// keptWorker has time for 60 of the 100 chunks of a document in one attempt of a minute.
func keptWorker(limit time.Duration) *keptCase {
	k := &keptCase{store: &incarnationStore{queueStore: &queueStore{}}, model: &servers{}, server: &limitedServer{left: 60}}
	k.model.set(k.server.embed, nil)
	k.stage = pipeline.NewEmbedStage(k.model, 4)
	k.worker = New(k.store, []pipeline.Stage{manyChunks(100), k.stage, storeVectors{k.model}}, nil,
		Options{Owner: "w", Workers: 2, MaxAttempts: 5, JobTimeout: time.Minute, OutageLimit: limit, Metrics: metrics.NewService(nil)})
	return k
}

func (k *keptCase) kept() int { return len(k.stage.KeptSince(time.Time{})) }

func TestALongDocumentCompletesInItsSecondAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lines := writtenLines(t)
		k := keptWorker(24 * time.Hour)
		k.store.accept("doc")
		begin(t, k.worker)
		time.Sleep(time.Minute)
		require.Equal(t, 1, k.kept())
		retried := lines("ingestion attempt failed, retry scheduled")
		require.Len(t, retried, 1)
		require.Contains(t, retried[0], "embeddings_kept=60 embeddings_reused=0")

		k.server.asked()
		k.server.allow(100)
		time.Sleep(10 * time.Second)
		job := k.store.job("doc")
		require.Equal(t, "completed", job.state)
		require.Equal(t, 2, job.tries)
		sent := k.server.asked()
		require.Len(t, sent, 40)
		slices.Sort(sent)
		require.Len(t, slices.Compact(sent), 40, "no chunk is sent twice")
		require.Zero(t, k.kept(), "nothing stays after the completion")
	})
}

func TestADocumentThatFailedForGoodKeepsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := keptWorker(24 * time.Hour)
		k.store.accept("doc")
		begin(t, k.worker)
		time.Sleep(time.Minute)
		require.Equal(t, 1, k.kept())
		k.model.set(func(context.Context, string) error { return domain.Permanent(errors.New("refused input")) }, nil)
		time.Sleep(10 * time.Second)
		require.Equal(t, "failed", k.store.job("doc").state)
		require.Zero(t, k.kept())
	})
	synctest.Test(t, func(t *testing.T) {
		k := keptWorker(24 * time.Hour)
		k.server.allow(10)
		k.store.accept("doc")
		begin(t, k.worker)
		time.Sleep(time.Hour)
		job := k.store.job("doc")
		require.Equal(t, "failed", job.state)
		require.Equal(t, 5, job.tries)
		require.Zero(t, k.kept(), "nothing stays after the last attempt")
	})
}

func TestEmbeddingsOfADocumentThatEndedElsewhereAreDropped(t *testing.T) {
	for _, state := range []string{"deleted", "completed", "failed"} {
		t.Run(state, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				k := keptWorker(24 * time.Hour)
				k.store.accept("doc")
				begin(t, k.worker)
				require.Zero(t, k.store.asked.Load(), "the store is asked only while embeddings are kept")
				time.Sleep(time.Minute)
				require.Equal(t, 1, k.kept())
				k.store.change(domain.Job{Document: domain.Document{ID: "doc"}}, func(j *queuedJob) { j.state = state })
				time.Sleep(keptCheckInterval + time.Second)
				require.Zero(t, k.kept())
				asked := k.store.asked.Load()
				time.Sleep(time.Hour)
				require.Equal(t, asked, k.store.asked.Load())
			})
		})
	}
}

func TestAClockThatWasSetBackDoesNotStopTheChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := keptWorker(24 * time.Hour)
		k.store.accept("doc")
		begin(t, k.worker)
		time.Sleep(time.Minute)
		require.Equal(t, 1, k.kept())
		k.worker.keptChecked.Store(time.Now().Add(24 * time.Hour).UnixNano())
		k.store.change(domain.Job{Document: domain.Document{ID: "doc"}}, func(j *queuedJob) { j.state = "deleted" })
		time.Sleep(keptCheckInterval + time.Second)
		require.Zero(t, k.kept())
	})
}

func TestKeptEmbeddingsEndWithTheOutageLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := keptWorker(2 * time.Hour)
		k.store.accept("doc")
		begin(t, k.worker)
		time.Sleep(time.Minute)
		require.Equal(t, 1, k.kept())
		k.store.change(domain.Job{Document: domain.Document{ID: "doc"}}, func(j *queuedJob) { j.next = time.Now().Add(24 * time.Hour) })
		time.Sleep(2*time.Hour - time.Minute)
		require.Equal(t, 1, k.kept())
		require.InDelta(t, 714, k.store.asked.Load(), 2, "the store is asked every 10 seconds")
		time.Sleep(2 * time.Minute)
		require.Zero(t, k.kept())
	})
	synctest.Test(t, func(t *testing.T) {
		k := keptWorker(0)
		k.store.accept("doc")
		begin(t, k.worker)
		time.Sleep(time.Minute)
		require.Equal(t, 1, k.store.job("doc").tries)
		require.Zero(t, k.kept(), "a limit of zero keeps nothing")
	})
}
