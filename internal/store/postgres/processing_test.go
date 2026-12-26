package postgres

import (
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProcessingIncarnations(t *testing.T) {
	parallelDatabaseTest(t)
	k := newIngestionCase(t)
	accept := func(content string) domain.Job {
		jobsAccept(t, k.c, content)
		return k.claim()
	}
	running, retried, failed, completed, deleted := accept("running"), accept("retried"), accept("failed"), accept("completed"), accept("deleted")
	require.NoError(t, k.c.RetryJob(t.Context(), retried, time.Hour, "the time is over"))
	require.NoError(t, k.c.FailJob(t.Context(), failed, "refused input"))
	ok, err := k.c.CompleteJob(t.Context(), completed, []domain.Chunk{{ID: domain.ChunkID(uuid.NewString()), DocumentID: completed.Document.ID, Text: "completed"}}, domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, k.c.DeleteDocument(t.Context(), deleted.Document.ID))

	ids := []domain.DocumentID{domain.DocumentID(uuid.NewString())}
	for _, job := range []domain.Job{running, retried, failed, completed, deleted} {
		ids = append(ids, job.Document.ID)
	}
	processing, err := k.c.ProcessingIncarnations(t.Context(), ids)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{running.Incarnation, retried.Incarnation}, processing)

	processing, err = k.c.ProcessingIncarnations(t.Context(), nil)
	require.NoError(t, err)
	require.Empty(t, processing)
}
