package worker

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/Victoroide/quarry-rag/internal/tracing"
)

// keptCheckInterval is the shortest time between two looks for kept embeddings whose document has ended.
const keptCheckInterval = 10 * time.Second

// embeddingKeeper is a stage that can hold the finished embeddings of a document until its next attempt.
type embeddingKeeper interface {
	Keep(*pipeline.IngestContext) int
	Forget(incarnation string)
	KeptSince(oldest time.Time) map[string]domain.DocumentID
}

// processingStore tells which documents still wait for their completion.
type processingStore interface {
	ProcessingIncarnations(context.Context, []domain.DocumentID) ([]string, error)
}

func (w *Worker) embeddingKeeper() embeddingKeeper {
	for _, stage := range w.stages {
		if keeper, ok := stage.(embeddingKeeper); ok {
			return keeper
		}
	}
	return nil
}

// settleEmbeddings keeps the finished embeddings of an attempt that ended with err when another attempt can use
// them, and drops them otherwise. It returns the attributes for the log line of the attempt, and whether the next
// attempt has fewer chunks to send than this one had.
func (w *Worker) settleEmbeddings(ic *pipeline.IngestContext, err error) (attrs []any, further bool) {
	keeper := w.embeddingKeeper()
	if keeper == nil {
		return nil, false
	}
	if err == nil || permanent(err) || errors.Is(err, domain.ErrJobNotOwned) || w.opts.OutageLimit <= 0 {
		keeper.Forget(ic.Incarnation)
		return nil, false
	}
	kept := keeper.Keep(ic)
	if kept == 0 && ic.ReusedEmbeddings == 0 {
		return nil, false
	}
	embedded := 0
	for i := range ic.Chunks {
		if len(ic.Chunks[i].Embedding) > 0 {
			embedded++
		}
	}
	return []any{"embeddings_kept", kept, "embeddings_reused", ic.ReusedEmbeddings}, kept > 0 && embedded > ic.ReusedEmbeddings
}

func (w *Worker) forgetEmbeddings(incarnation string) {
	if keeper := w.embeddingKeeper(); keeper != nil {
		keeper.Forget(incarnation)
	}
}

// tidyEmbeddings drops the kept embeddings that are older than the outage limit, and those of documents that were
// deleted or that another replica has ended. The claim loops call it, so it needs no timer of its own. It asks the
// store only while embeddings are kept.
func (w *Worker) tidyEmbeddings(ctx context.Context) {
	now, last := time.Now(), w.keptChecked.Load()
	// The time is negative after the clock was set back. The checks must not stop until the clock has caught up.
	passed := now.UnixNano() - last
	if passed >= 0 && passed < int64(keptCheckInterval) || !w.keptChecked.CompareAndSwap(last, now.UnixNano()) {
		return
	}
	keeper := w.embeddingKeeper()
	if keeper == nil {
		return
	}
	kept := keeper.KeptSince(now.Add(-w.opts.OutageLimit))
	store, ok := w.store.(processingStore)
	if len(kept) == 0 || !ok {
		return
	}
	checkCtx, cancel := context.WithTimeout(ctx, stateTimeout)
	defer cancel()
	processing, err := store.ProcessingIncarnations(checkCtx, slices.Collect(maps.Values(kept)))
	if err != nil {
		slog.DebugContext(ctx, "check the documents of kept embeddings", "error", tracing.ErrorForTelemetry(ctx, err))
		return
	}
	for _, incarnation := range processing {
		delete(kept, incarnation)
	}
	for incarnation := range kept {
		keeper.Forget(incarnation)
	}
}
