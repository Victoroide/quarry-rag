package pipeline

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

// slowEmbedder answers the first limit requests. The others wait until their attempt ends, or fail with err.
type slowEmbedder struct {
	requestLog
	limit int
	err   error

	mu       sync.Mutex
	requests int
}

func (e *slowEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	e.begin(text)
	e.mu.Lock()
	e.requests++
	answered := e.requests <= e.limit
	e.mu.Unlock()
	time.Sleep(time.Millisecond)
	switch {
	case answered:
		return vectorOf(text), nil
	case e.err != nil:
		return nil, e.err
	default:
		<-ctx.Done()
		return nil, ctx.Err()
	}
}

func (e *slowEmbedder) reset(limit int) (sent int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	sent, e.requests, e.limit = e.requests, 0, limit
	return sent
}

func attemptOf(incarnation string, chunks int) *IngestContext {
	ic := documentOf("document", chunks)
	ic.Incarnation = incarnation
	return ic
}

// embedded returns a document whose chunks all have a vector of the given length. Its texts start with its incarnation.
func embedded(incarnation string, chunks, numbers int) *IngestContext {
	ic := attemptOf(incarnation, chunks)
	for i := range ic.Chunks {
		ic.Chunks[i].Text = incarnation + " " + ic.Chunks[i].Text
		ic.Chunks[i].Embedding = make([]float32, numbers)
		ic.Chunks[i].Embedding[0] = 1
	}
	return ic
}

// requireCounted checks that the counted size is the sum of the entries and within the limit.
func requireCounted(t *testing.T, k *keptEmbeddings) {
	t.Helper()
	k.mu.Lock()
	defer k.mu.Unlock()
	size := 0
	for _, d := range k.documents {
		size += keptDocumentBytes + len(d.id) + len(d.incarnation)
		for _, e := range d.embeddings {
			size += keptEmbeddingBytes + numberBytes*cap(e.vector)
		}
	}
	require.Equal(t, size, k.bytes)
	require.LessOrEqual(t, k.bytes, k.limit)
}

func TestTheNextAttemptSendsOnlyTheMissingChunks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureLogs(t)
		e := &slowEmbedder{limit: 60}
		s := NewEmbedStage(e, 4)
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		first := attemptOf("a", 100)
		require.ErrorIs(t, s.Run(ctx, first), context.DeadlineExceeded)
		require.Equal(t, 60, s.Keep(first))
		require.NotContains(t, logs.text(), "embeddings_reused")

		e.reset(100)
		second := attemptOf("a", 100)
		require.NoError(t, s.Run(t.Context(), second))
		require.Equal(t, 40, e.reset(100))
		require.Equal(t, 60, second.ReusedEmbeddings)
		requireVectors(t, second)
		require.Contains(t, logs.text(), "embeddings_reused=60 chunks_left=40 document_id=document")

		// The document can still fail after its last embedding, for example in the vector store.
		require.Equal(t, 100, s.Keep(second))
		third := attemptOf("a", 100)
		require.NoError(t, s.Run(t.Context(), third))
		require.Zero(t, e.reset(100))
		requireVectors(t, third)

		s.Forget("a")
		requireCounted(t, &s.kept)
		require.Zero(t, s.kept.bytes)
		require.NoError(t, s.Run(t.Context(), attemptOf("a", 100)))
		require.Equal(t, 100, e.reset(100))
	})
}

func TestChunksLeftOutInBetweenGoLast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provider := &scriptedEmbedder{answer: func(string, int) (time.Duration, error) { return time.Millisecond, nil }}
		s := NewEmbedStage(provider, 1)
		first := attemptOf("a", 9)
		for _, i := range []int{0, 2, 3, 5} {
			first.Chunks[i].Embedding = vectorOf(first.Chunks[i].Text)
		}
		require.Equal(t, 4, s.Keep(first))
		second := attemptOf("a", 9)
		require.NoError(t, s.Run(t.Context(), second))
		var order []string
		for _, request := range provider.all() {
			order = append(order, request.text)
		}
		require.Equal(t, []string{"text 6", "text 7", "text 8", "text 1", "text 4"}, order)
		requireVectors(t, second)
	})
}

func TestAFailedRequestKeepsTheFinishedEmbeddings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &slowEmbedder{limit: 9, err: errors.New("the server refused the request")}
		s := NewEmbedStage(e, 3)
		first := attemptOf("a", 12)
		require.ErrorIs(t, s.Run(t.Context(), first), e.err)
		finished := 0
		for _, ch := range first.Chunks {
			if ch.Embedding != nil {
				finished++
			}
		}
		require.Equal(t, 9, finished)
		require.Equal(t, 9, s.Keep(first))
		e.reset(12)
		second := attemptOf("a", 12)
		require.NoError(t, s.Run(t.Context(), second))
		require.Equal(t, 3, e.reset(12))
		requireVectors(t, second)
	})
}

func TestKeptEmbeddingsBelongToOneTextOfOneIncarnation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &slowEmbedder{limit: 1000}
		s := NewEmbedStage(e, 4)
		first := attemptOf("a", 10)
		require.NoError(t, s.Run(t.Context(), first))
		require.Equal(t, 10, s.Keep(first))
		e.reset(1000)

		changed := attemptOf("a", 10)
		changed.Chunks[3].Text = "text 300"
		require.NoError(t, s.Run(t.Context(), changed))
		require.Equal(t, 1, e.reset(1000))
		requireVectors(t, changed)

		for _, incarnation := range []string{"b", ""} {
			other := attemptOf(incarnation, 10)
			require.NoError(t, s.Run(t.Context(), other))
			require.Equal(t, 10, e.reset(1000))
		}
		require.Zero(t, s.Keep(embedded("", 10, 2)), "a document without an incarnation is not kept")
		require.Equal(t, map[string]domain.DocumentID{"a": "document"}, s.KeptSince(time.Time{}))
	})
}

func TestAnAttemptWithoutEmbeddingsKeepsTheEarlierOnes(t *testing.T) {
	s := NewEmbedStage(nil, 1)
	require.Equal(t, 5, s.Keep(embedded("a", 5, 2)))
	require.Equal(t, 5, s.Keep(attemptOf("a", 0)))
	require.Equal(t, 5, s.Keep(attemptOf("a", 5)))
	require.Zero(t, s.Keep(attemptOf("b", 5)))
	requireCounted(t, &s.kept)
}

func TestKeepTellsWhetherAnAttemptGotFurther(t *testing.T) {
	// The limit has room for 5 of the 10 chunks.
	k := &keptEmbeddings{limit: 1100}
	begin := func() *IngestContext {
		ic := embedded("a", 10, 25)
		for i := range ic.Chunks {
			ic.Chunks[i].Embedding = nil
		}
		k.use(ic, make([]bool, len(ic.Chunks)))
		return ic
	}
	end := func(ic *IngestContext, finished int) bool {
		copy(ic.Chunks[:finished], embedded("a", 10, 25).Chunks)
		k.keep(ic)
		return ic.Further
	}
	for _, step := range []struct {
		name     string
		finished int
		further  bool
	}{
		{"nothing yet", 0, false},
		{"the first ones", 3, true},
		{"the same ones", 3, false},
		{"an attempt that ended before its first embedding", 0, false},
		{"more than there is room for", 7, true},
		{"the same rest", 7, false},
		{"a smaller rest", 6, false},
		{"the same rest after a smaller one", 7, false},
		{"a larger rest", 8, true},
	} {
		require.Equal(t, step.further, end(begin(), step.finished), step.name)
	}
	require.Len(t, k.documents[0].embeddings, 5)

	dropped := begin()
	k.forget("a")
	require.False(t, end(dropped, 8), "the embeddings were dropped during an attempt that finished no other chunk")

	k.forget("a")
	first, second := begin(), begin()
	require.True(t, end(first, 4))
	require.True(t, end(second, 3), "an attempt that began before the other one ended knows nothing of it")
}

func TestAVectorOfZerosIsNotKept(t *testing.T) {
	ic := embedded("a", 3, 2)
	ic.Chunks[1].Embedding = make([]float32, 2)
	require.Equal(t, 2, NewEmbedStage(nil, 1).Keep(ic))
}

func TestTheDocumentKeptFirstMakesRoom(t *testing.T) {
	one := newKeptDocument(embedded("a", 10, 64), maxKeptBytes).bytes
	k := &keptEmbeddings{limit: 3 * one}
	for _, incarnation := range []string{"a", "b", "c"} {
		require.Equal(t, 10, k.keep(embedded(incarnation, 10, 64)))
	}
	require.Len(t, k.keptSince(time.Time{}), 3)
	// Another attempt does not make the document a new one.
	require.Equal(t, 10, k.keep(embedded("a", 10, 64)))
	require.Equal(t, 10, k.keep(embedded("d", 10, 64)))
	require.Equal(t, map[string]domain.DocumentID{"b": "document", "c": "document", "d": "document"}, k.keptSince(time.Time{}))
	requireCounted(t, k)
}

func TestADocumentAboveTheLimitKeepsAPart(t *testing.T) {
	k := &keptEmbeddings{limit: 10 << 10}
	kept := k.keep(embedded("a", 1000, 64))
	require.Positive(t, kept)
	require.Less(t, kept, 1000)
	requireCounted(t, k)

	ic := embedded("a", 1000, 64)
	require.Equal(t, kept, k.use(ic, make([]bool, 1000)))
	require.Equal(t, kept, k.keep(ic))
	require.False(t, ic.Further, "the rest was embedded again, and the next attempt needs it again")

	require.Zero(t, (&keptEmbeddings{limit: 100}).keep(embedded("a", 1, 64)))
}

func TestTheSizeOfAKeptEmbeddingIsCounted(t *testing.T) {
	require.EqualValues(t, reflect.TypeFor[keptEmbedding]().Size(), keptEmbeddingBytes)
	require.LessOrEqual(t, int(reflect.TypeFor[keptDocument]().Size()), keptDocumentBytes)
	ic := embedded("a", 1, 2)
	ic.Chunks[0].Embedding = append(make([]float32, 0, 100), 1, 2)
	require.Equal(t, keptDocumentBytes+len("document")+len("a")+keptEmbeddingBytes+400, newKeptDocument(ic, maxKeptBytes).bytes)
	// The example of the deployment guide.
	require.InDelta(t, 4<<20, newKeptDocument(embedded("a", 1000, 1024), maxKeptBytes).bytes, 200<<10)
}

func TestOldEmbeddingsAreDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewEmbedStage(nil, 1)
		s.Keep(embedded("a", 5, 2))
		time.Sleep(time.Hour)
		s.Keep(embedded("b", 5, 2))
		s.Keep(embedded("a", 5, 2))
		require.Len(t, s.KeptSince(time.Now().Add(-time.Hour)), 2)
		require.Equal(t, map[string]domain.DocumentID{"b": "document"}, s.KeptSince(time.Now().Add(-time.Minute)))
		time.Sleep(time.Hour)
		require.Nil(t, s.KeptSince(time.Now().Add(-time.Minute)))
		require.Zero(t, s.kept.bytes)
	})
}

func TestTheLimitHoldsWithSeveralWorkers(t *testing.T) {
	k := &keptEmbeddings{limit: 100 << 10}
	var workers sync.WaitGroup
	for w := range 8 {
		workers.Go(func() {
			for round := range 50 {
				incarnation := fmt.Sprintf("%d-%d", w%4, round%7)
				ic := embedded(incarnation, 1+(w*round)%60, 64)
				k.use(ic, make([]bool, len(ic.Chunks)))
				k.keep(ic)
				k.mu.Lock()
				within := k.bytes <= k.limit
				k.mu.Unlock()
				if !within {
					t.Error("the kept embeddings exceed their limit")
				}
				for _, ch := range ic.Chunks {
					if !strings.HasPrefix(ch.Text, incarnation) {
						t.Error("a chunk of another document")
					}
				}
				if round%5 == 0 {
					k.forget(incarnation)
				}
				k.keptSince(time.Time{})
			}
		})
	}
	workers.Wait()
	requireCounted(t, k)
	for incarnation := range k.keptSince(time.Time{}) {
		k.forget(incarnation)
	}
	require.Zero(t, k.bytes)
	require.Empty(t, k.documents)
}

// Another attempt can run after a change of EMBEDDING_CONTEXT, and a kept vector holds the name that was sent.
func TestKeptEmbeddingsBelongToTheNameThatWasSent(t *testing.T) {
	attempt := func(name string) *IngestContext {
		ic := attemptOf("a", 3)
		ic.EmbeddedName = name
		return ic
	}
	sent := &requestRecorder{}
	s := NewEmbedStage(sent, 1)
	first := attempt("pump-7")
	require.NoError(t, s.Run(t.Context(), first))
	require.Equal(t, 3, s.Keep(first))
	for _, tc := range []struct {
		name     string
		requests int
	}{{"pump-7", 0}, {"pump-8", 3}, {"", 3}} {
		sent.texts = nil
		again := attempt(tc.name)
		require.NoError(t, s.Run(t.Context(), again))
		require.Len(t, sent.texts, tc.requests, tc.name)
		require.Equal(t, 3-tc.requests, again.ReusedEmbeddings)
	}
}
