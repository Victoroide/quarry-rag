package cleanup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/tracing"
)

// busyResumeDelay is the wait before a deletion that met another one is tried again.
const busyResumeDelay = 5 * time.Second

// ResumeLocalDeletions finishes the ID-only deletions that a stopped server left
// open when the vectors are in the metadata database. A reservation keeps its
// document from being ingested again, so nothing else would end it but another
// delete request. A deletion that a running server still owns is left to that
// server until its claim ends. Deletions that begin later are not considered,
// and neither is a document that was stored later under the same ID.
func ResumeLocalDeletions(ctx context.Context, store domain.LocalDeletionStore, vectors domain.VectorDeleter, objects ObjectDeleter, targets Targets) error {
	if _, transactional := vectors.(domain.TransactionalVectorStore); !transactional {
		return nil
	}
	open, err := store.UnfinishedLocalDeletions(ctx)
	if err != nil {
		return err
	}
	for len(open) > 0 {
		var wait time.Duration
		waiting := make(map[string]bool) // by incarnation
		for _, deletion := range open {
			delay := deletion.ClaimedFor
			if delay == 0 {
				switch err = resumeLocalDeletion(ctx, store, vectors, objects, targets, deletion); {
				case err == nil, errors.Is(err, domain.ErrDocumentNotFound):
					continue
				case errors.Is(err, domain.ErrDeletionActivated):
					return nil // A qualified request takes the reservation over.
				case errors.Is(err, domain.ErrDeletionBusy), errors.Is(err, domain.ErrTooManyLegacyDeletions):
					delay = busyResumeDelay
				case ctx.Err() != nil:
					return ctx.Err()
				default:
					// The reservation stays, and the next delete request or start continues it.
					logUnfinished(ctx, deletion.ID, err)
					continue
				}
			}
			waiting[deletion.Incarnation] = true
			wait = max(wait, delay)
		}
		if len(waiting) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		current, listErr := store.UnfinishedLocalDeletions(ctx)
		if listErr != nil {
			return listErr
		}
		open = open[:0]
		for _, deletion := range current {
			if waiting[deletion.Incarnation] {
				open = append(open, deletion)
			}
		}
	}
	return nil
}

func resumeLocalDeletion(ctx context.Context, store domain.LocalDeletionStore, vectors domain.VectorDeleter, objects ObjectDeleter, targets Targets, deletion domain.UnfinishedDeletion) error {
	ctx, cancel := context.WithTimeout(ctx, domain.WriteRequestTimeout)
	defer cancel()
	err := store.RunWriterOperation(ctx, domain.WriterOperationDelete, string(deletion.ID), func(ctx context.Context) error {
		return removeGuarded(ctx, store, vectors, objects, targets, deletion.ID, deletion.Incarnation)
	})
	if err != nil {
		return fmt.Errorf("finish deletion: %w", err)
	}
	return nil
}

func logUnfinished(ctx context.Context, id domain.DocumentID, err error) {
	attributes := []any{"error", tracing.ErrorForTelemetry(ctx, err)}
	if !tracing.RedactIdentifiers(ctx) {
		attributes = append(attributes, "document_id", string(id))
	}
	slog.WarnContext(ctx, "an earlier deletion is still unfinished; repeat the delete request", attributes...)
}
