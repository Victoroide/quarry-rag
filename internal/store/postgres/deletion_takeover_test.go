package postgres

import (
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// abandonedReservation publishes a manifested document, then fails an ID-only
// deletion of it before checkpointed deletion is activated.
func abandonedReservation(t *testing.T, c *Client, doc liveDocument, tagged bool) manifestAttempt {
	t.Helper()
	ctx := t.Context()
	attempt := startManifestAttempt(t, c, doc.id, "worker")
	ok, err := c.CompleteJob(ctx, attempt.job, attempt.chunks(doc.id, "text"), domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, ok)
	if tagged {
		markTagged(ctx, t, c, doc.id)
	}
	require.NoError(t, legacySession(ctx, t, c, doc.id, func(store *legacyDeletion) {
		target, prepareErr := store.PrepareLegacyDeletion(ctx, doc.id, hostedSpec)
		require.NoError(t, prepareErr)
		store.AbandonLegacyDeletion(ctx, doc.id, target)
	}))
	_, err = c.ActivateDeletion(ctx)
	require.NoError(t, err)
	return attempt
}

func hostedOps(recorder *deletionRecorder, incarnation string) domain.DeleteOperations {
	ops := recorder.ops(incarnation)
	ops.SourceBucket, ops.VectorIndex = "originals", "index"
	return ops
}

func TestQualifiedRetryFinishesAnIDOnlyDeletionOfAManifestedDocument(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tagged bool
		mode   string
		held   bool
	}{
		{name: "untagged", mode: legacyVectors, held: true},
		{name: "tagged", tagged: true, mode: revisionVectors},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := manifestDatabase(t)
			ctx := t.Context()
			doc := acceptDocument(t, c, "manifested before activation, "+tc.name, false, true)
			attempt := abandonedReservation(t, c, doc, tc.tagged)
			require.Equal(t, tc.mode, readReceipt(t, c, doc.id).mode)
			quiesce, err := c.WriterQuiesce(ctx, 0)
			require.NoError(t, err)
			require.EqualValues(t, 1, quiesce.OpenDeletions, "the open receipt blocks a freeze")

			recorder := newDeletionRecorder()
			recorder.hook("source", failFirst("object store outage"))
			ops := hostedOps(recorder, doc.incarnation)
			require.ErrorContains(t, c.DeleteWithCleanup(ctx, doc.id, ops), "object store outage")
			require.Equal(t, "deleting", documentStatus(t, c, doc.id), "the intent hides the document")
			receipt := readReceipt(t, c, doc.id)
			require.Equal(t, "qualified_intent", receipt.kind)
			require.Equal(t, tc.mode, receipt.mode, "the cleanup continues with the recorded backend")
			require.NoError(t, c.DeleteWithCleanup(ctx, doc.id, ops))

			vectors := []string{"namespace:" + string(doc.id), "vectors:" + string(doc.id)}
			if tc.tagged {
				vectors = []string{"revision:" + string(doc.id) + "/" + doc.incarnation}
			}
			require.Equal(t, append(vectors, "source:"+doc.key, "source:"+doc.key), recorder.all())
			receipt = readReceipt(t, c, doc.id)
			require.True(t, receipt.finalized)
			require.Equal(t, tc.held, receipt.held)
			require.Empty(t, documentStatus(t, c, doc.id))
			require.Equal(t, "deleted", cleanupReason(t, c, attempt.revision), "the sweeper removes the manifested vectors by their IDs")
			quiesce, err = c.WriterQuiesce(ctx, 0)
			require.NoError(t, err)
			require.Zero(t, quiesce.OpenDeletions)
		})
	}
}

func TestScopedRetryFinishesAnIDOnlyDeletionOfAManifestedDocument(t *testing.T) {
	c := manifestDatabase(t)
	ctx := t.Context()
	f := provisionOwnedFixture(t, c)
	req := ownedRequest(f.owner, "", "owned and manifested before activation")
	accepted, err := c.AcceptDocument(ctx, req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, accepted.Outcome)
	doc := liveDocument{id: req.Document.ID, incarnation: req.Owner.Incarnation}
	abandonedReservation(t, c, doc, false)

	recorder := newDeletionRecorder()
	ops := hostedOps(recorder, doc.incarnation)
	_, _, err = c.BeginScopedDeletion(ctx, f.peer, time.Now().Add(time.Minute), doc.id, ops)
	require.ErrorIs(t, err, domain.ErrDocumentNotFound, "only the owner may take the reservation over")
	require.Equal(t, "legacy_reservation", readReceipt(t, c, doc.id).kind)
	incarnation, complete, err := c.BeginScopedDeletion(ctx, f.owner, time.Now().Add(time.Minute), doc.id, ops)
	require.NoError(t, err)
	require.False(t, complete)
	require.NoError(t, c.ResumeScopedDeletion(ctx, doc.id, incarnation, ops))
	require.True(t, readReceipt(t, c, doc.id).finalized)
	require.Empty(t, documentStatus(t, c, doc.id))
}

func TestQualifiedRetryLeavesOtherReservationsAlone(t *testing.T) {
	c := manifestDatabase(t)
	doc := acceptDocument(t, c, "manifested before activation", false, true)
	abandonedReservation(t, c, doc, false)
	set := func(assignment string, args ...any) {
		t.Helper()
		tag, err := c.Pool.Exec(t.Context(), `UPDATE document_deletions SET `+assignment+` WHERE document_id=$1`, append([]any{string(doc.id)}, args...)...)
		require.NoError(t, err)
		require.EqualValues(t, 1, tag.RowsAffected())
	}
	for _, tc := range []struct {
		name, change, restore string
		args                  []any
	}{
		{
			name: "live claim", change: `claim=gen_random_uuid(),claim_until=clock_timestamp()+interval '1 minute'`,
			restore: `claim=NULL,claim_until=NULL`,
		},
		{name: "another incarnation", change: `incarnation=$2`, args: []any{uuid.NewString()}, restore: `incarnation='` + doc.incarnation + `'`},
		{
			name: "vectors of a serving process", change: `vector_mode='memory',memory_owner=$2`, args: []any{uuid.NewString()},
			restore: `vector_mode='legacy',memory_owner=NULL`,
		},
		{name: "vectors of an unknown process", change: `vector_mode='memory'`, restore: `vector_mode='legacy'`},
		{name: "quarantine", change: `kind='quarantine'`, restore: `kind='legacy_reservation'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set(tc.change, tc.args...)
			before := readReceipt(t, c, doc.id)
			recorder := newDeletionRecorder()
			require.ErrorIs(t, c.DeleteWithCleanup(t.Context(), doc.id, hostedOps(recorder, doc.incarnation)), domain.ErrDeletionBusy)
			require.Empty(t, recorder.all())
			require.Equal(t, before, readReceipt(t, c, doc.id))
			require.Equal(t, "completed", documentStatus(t, c, doc.id))
			set(tc.restore)
		})
	}

	// A server with other stores leaves the document readable and the reservation
	// as it is, whatever mode it computes and whichever hosted mode is recorded.
	recorder := newDeletionRecorder()
	for name, change := range map[string]func(*domain.DeleteOperations){
		"PostgreSQL vectors": func(o *domain.DeleteOperations) {
			*o = domain.DeleteOperations{
				ExpectedIncarnation: o.ExpectedIncarnation, Source: o.Source, SourceBucket: o.SourceBucket, TransactionalVectors: true,
			}
		},
		"no vector store": func(o *domain.DeleteOperations) {
			*o = domain.DeleteOperations{ExpectedIncarnation: o.ExpectedIncarnation, Source: o.Source, SourceBucket: o.SourceBucket}
		},
		"vectors in memory": func(o *domain.DeleteOperations) {
			o.InMemory, o.MemoryOwner, o.VectorIndex, o.ManifestVectors = true, uuid.NewString(), "", nil
		},
		"vectors in memory with manifests": func(o *domain.DeleteOperations) {
			o.InMemory, o.MemoryOwner, o.VectorIndex = true, uuid.NewString(), ""
		},
		"another index":  func(o *domain.DeleteOperations) { o.VectorIndex = "another-index" },
		"another bucket": func(o *domain.DeleteOperations) { o.SourceBucket = "another-bucket" },
	} {
		for _, recorded := range []string{legacyVectors, revisionVectors} {
			t.Run(name+" for "+recorded, func(t *testing.T) {
				set(`kind='legacy_reservation',vector_mode=$2`, recorded)
				_, err := c.Pool.Exec(t.Context(), `UPDATE documents SET status='completed' WHERE id=$1`, string(doc.id))
				require.NoError(t, err)
				before := readReceipt(t, c, doc.id)
				ops := hostedOps(recorder, doc.incarnation)
				change(&ops)
				require.ErrorIs(t, c.DeleteWithCleanup(t.Context(), doc.id, ops), domain.ErrDeletionBusy)
				require.Empty(t, recorder.all())
				require.Equal(t, before, readReceipt(t, c, doc.id))
				require.Equal(t, "completed", documentStatus(t, c, doc.id))
			})
		}
	}
	// Without manifests, the retry computes the cleanup from the vector format of
	// the document, so a reservation for the other format is not its own.
	set(`kind='legacy_reservation',vector_mode='revision'`)
	plain := hostedOps(recorder, doc.incarnation)
	plain.ManifestVectors = nil
	require.ErrorIs(t, c.DeleteWithCleanup(t.Context(), doc.id, plain), domain.ErrDeletionBusy)
	require.Empty(t, recorder.all())

	set(`vector_mode='legacy'`)
	require.NoError(t, c.DeleteWithCleanup(t.Context(), doc.id, hostedOps(recorder, doc.incarnation)))
	require.True(t, readReceipt(t, c, doc.id).finalized)
}
