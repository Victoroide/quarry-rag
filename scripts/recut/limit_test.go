package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// raise keeps the largest value that it was given.
func raise(largest *atomic.Int64, value int64) {
	for {
		if old := largest.Load(); value <= old || largest.CompareAndSwap(old, value) {
			return
		}
	}
}

// TestThrottledIndexGetsHalfTheRequests keeps the limit full while the index refuses one request after the other.
func TestThrottledIndexGetsHalfTheRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requests := indexRequests{limit: newRequestLimit(8), attempts: 3}
		var running, sent atomic.Int64
		var most [2]atomic.Int64 // Before and after the first refusal has reached the command.
		call := func(context.Context) error {
			now, n := running.Add(1), sent.Add(1)
			defer running.Add(-1)
			phase := &most[0]
			if n > 16 {
				phase = &most[1]
			}
			raise(phase, now)
			time.Sleep(time.Second)
			if n == 3 || n == 5 {
				return status.Error(codes.ResourceExhausted, "too many requests")
			}
			return nil
		}
		var work sync.WaitGroup
		for range 60 {
			work.Go(func() { require.NoError(t, requests.send(t.Context(), call)) })
		}
		work.Wait()
		require.Equal(t, int64(62), sent.Load(), "the two refused requests are sent again")
		require.Equal(t, int64(8), most[0].Load())
		require.Equal(t, int64(4), most[1].Load(), "a second refusal does not lower the limit again")
		require.Len(t, requests.limit.free, 4)
	})
}

func TestIndexRequestsAreRepeatedOnlyWhenThatCanHelp(t *testing.T) {
	down, refused := status.Error(codes.Unavailable, "down"), status.Error(codes.InvalidArgument, "refused")
	for name, tt := range map[string]struct {
		answers []error
		sent    int
		want    error
	}{
		"success":          {answers: []error{nil}, sent: 1},
		"passing failure":  {answers: []error{down, down, nil}, sent: 3},
		"lasting failure":  {answers: []error{down, down, down, nil}, sent: 3, want: down},
		"refused":          {answers: []error{refused, nil}, sent: 1, want: refused},
		"document changed": {answers: []error{errDocumentChanged, nil}, sent: 1, want: errDocumentChanged},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				requests := indexRequests{limit: newRequestLimit(1), attempts: 3}
				sent := 0
				err := requests.send(t.Context(), func(context.Context) error { sent++; return tt.answers[sent-1] })
				require.ErrorIs(t, err, tt.want)
				require.Equal(t, tt.sent, sent)
				require.Len(t, requests.limit.free, 1, "the place is free again")
			})
		})
	}
	ended, end := context.WithCancel(t.Context())
	end()
	requests := indexRequests{limit: newRequestLimit(0), attempts: 3}
	require.ErrorIs(t, requests.send(ended, nil), context.Canceled, "no request without a place")
}

// TestWorkEndsSomeTimeAfterASignal keeps a group that hangs from holding up the end of the command for ever.
func TestWorkEndsSomeTimeAfterASignal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, interrupt := context.WithCancel(t.Context())
		work, done := (&recutter{hosted: &hostedStore{}}).workContext(ctx)
		defer done()
		time.Sleep(2 * finishTimeout)
		interrupt()
		time.Sleep(finishTimeout - time.Second)
		require.NoError(t, work.Err(), "the documents that are paid for are still exchanged")
		time.Sleep(2 * time.Second)
		require.Error(t, work.Err())
	})
}

// TestWatermarkOfTheIndex reads the confirmation of all writes, which only a data plane over HTTP gives.
func TestWatermarkOfTheIndex(t *testing.T) {
	index := pcstore.NewClientForIndex(pcstore.NewMemoryIndex(dimensions), hostedConfig(20, false), "recut.test")
	store := newHostedStore(hostedConfig(20, false), nil, index)
	store.watermark = true
	chunks := []domain.Chunk{{Embedding: []float32{1, 0, 0, 0}}}
	_, err := store.look(t.Context(), chunks, nil)
	require.ErrorContains(t, err, "without a sequence number")

	reached := domain.IndexVisibility("")
	probe := func(context.Context, []float32) (domain.IndexVisibility, error) { return reached, nil }
	result, err := store.look(t.Context(), chunks, probe)
	require.NoError(t, err)
	require.Empty(t, result)
	reached = domain.VisibilityWritesIndexed
	result, err = store.look(t.Context(), chunks, probe)
	require.NoError(t, err)
	require.Equal(t, domain.VisibilityWritesIndexed, result)
	reached = domain.VisibilitySampleSeen
	result, err = store.look(t.Context(), chunks, probe)
	require.NoError(t, err)
	require.Empty(t, result, "a sample says nothing about the other vectors")
	failed := errors.New("no answer")
	_, err = store.look(t.Context(), chunks, func(context.Context, []float32) (domain.IndexVisibility, error) { return "", failed })
	require.ErrorIs(t, err, failed)
}
