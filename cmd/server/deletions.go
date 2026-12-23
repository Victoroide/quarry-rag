package main

import (
	"context"
	"log/slog"

	"github.com/Victoroide/quarry-rag/internal/cleanup"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/tracing"
)

// resumeDeletions finishes, in the background, the deletions that an earlier
// server left open. The returned function stops it and waits for its end, so
// that it must run before the stores close.
func resumeDeletions(ctx context.Context, store domain.LocalDeletionStore, vectors domain.VectorDeleter, objects cleanup.ObjectDeleter, targets cleanup.Targets) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := cleanup.ResumeLocalDeletions(ctx, store, vectors, objects, targets); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "finish deletions of an earlier server", "error", tracing.ErrorForTelemetry(ctx, err))
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
