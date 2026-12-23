package integration

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/cleanup"
	"github.com/Victoroide/quarry-rag/internal/domain"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// localVectorRoutes serves deletions with the vectors in PostgreSQL and a
// stand-in for the bucket that holds the original files.
func localVectorRoutes(t *testing.T) (*pgstore.Client, *deletionStores, deletionRoutes) {
	t.Helper()
	c, err := pgstore.NewClient(t.Context(), pgtest.StartVector(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close(context.Background())) })
	require.NoError(t, c.RunMigrations(t.Context()))
	vectors, err := pgstore.NewVectorStore(t.Context(), c, 8)
	require.NoError(t, err)
	stores := newDeletionStores()
	routes := legacyRoutes(stores)
	routes.vectors = tracing.WrapVectorStore(vectors, "postgresql").(domain.VectorDeleter)
	return c, stores, routes
}

// startVectorWrite begins a vector write of the job and reports once the write
// runs or was refused. The write lasts until finish is called.
func startVectorWrite(ctx context.Context, c *pgstore.Client, job domain.Job) (started <-chan error, finish func() error) {
	begun, release, done := make(chan error, 1), make(chan struct{}), make(chan error, 1)
	go func() {
		err := c.MutateJobVectors(ctx, job, func(ctx context.Context) error {
			return domain.DispatchVectorMutation(ctx, false, func(context.Context) error {
				begun <- nil
				<-release
				return nil
			})
		})
		if err != nil {
			select {
			case begun <- err:
			default:
			}
		}
		done <- err
	}()
	return begun, func() error { close(release); return <-done }
}

func TestVectorWriteCannotStartWhileTheOriginalFileIsDeleted(t *testing.T) {
	c, stores, routes := localVectorRoutes(t)
	id := uuid.NewString()
	key := "source/" + id + "/original"
	acceptDeletable(t, c, id, "document that is still being ingested", false, key)
	job, err := c.ClaimJob(t.Context(), "worker", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	var writeErr error
	finish := func() error { return nil }
	stores.hook("source", func(ctx context.Context) error {
		var started <-chan error
		started, finish = startVectorWrite(ctx, c, *job)
		writeErr = <-started
		return nil
	})
	server := deletionServer(t, c, "token", routes)

	reply := sendDelete(t, server, "token", id, "")
	_ = finish()

	doc, err := c.GetDocument(t.Context(), domain.DocumentID(id))
	require.NoError(t, err)
	require.Equal(t, []string{"source:" + key}, stores.sources())
	require.Nil(t, doc, "the file is gone and the document stays; the delete answered %d %s", reply.code, reply.body)
	require.Equal(t, http.StatusOK, reply.code)
	require.ErrorIs(t, writeErr, domain.ErrJobNotOwned, "no vector write starts after the reservation")
	require.Equal(t, domain.AcceptAccepted, admission(t, c, id, "replacement"), "the ID is free again")
}

func TestDeleteDuringAVectorWriteAnswersTheSameInBothVectorModes(t *testing.T) {
	c, stores, local := localVectorRoutes(t)
	hosted := legacyRoutes(stores)
	want := httpReply{code: http.StatusServiceUnavailable, retryAfter: "5",
		body: `{"error":"busy","message":"document cleanup is in progress; retry the same request"}`}
	for _, routes := range []deletionRoutes{local, hosted} {
		id := uuid.NewString()
		acceptDeletable(t, c, id, "written while it is deleted "+id, false, "source/"+id+"/original")
		job, err := c.ClaimJob(t.Context(), "worker", time.Minute, 5)
		require.NoError(t, err)
		require.NotNil(t, job)
		started, finish := startVectorWrite(t.Context(), c, *job)
		require.NoError(t, <-started)

		reply := sendDelete(t, deletionServer(t, c, "token", routes), "token", id, "")

		require.NoError(t, finish(), "the write is not disturbed")
		require.JSONEq(t, want.body, reply.body)
		reply.body = want.body
		require.Equal(t, want, reply)
		var reserved bool
		require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT document_deletion_reserved($1)`, id).Scan(&reserved))
		require.False(t, reserved, "a refused delete reserves nothing")
	}
	require.Empty(t, stores.all(), "a refused delete reaches no store")
}

// stopDuringFileDeletion leaves the state of a server that stopped while the
// original file was being deleted. The claim of its deletion is still live.
func stopDuringFileDeletion(t *testing.T, c *pgstore.Client, id string) {
	t.Helper()
	spec := domain.LegacyDeletionSpec{SourceAvailable: true, SourceBucket: "originals"}
	require.NoError(t, c.WithLegacyDeletion(t.Context(), domain.DocumentID(id), func(store domain.LegacyDocumentStore) error {
		_, err := store.PrepareLegacyDeletion(t.Context(), domain.DocumentID(id), spec)
		return err
	}))
}

func endDeletionClaim(t *testing.T, c *pgstore.Client, id string) {
	t.Helper()
	tag, err := c.Pool.Exec(t.Context(), `UPDATE document_deletions SET claim_until=clock_timestamp() WHERE document_id=$1`, id)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
}

func resumeLocalDeletions(t *testing.T, c *pgstore.Client, routes deletionRoutes) {
	t.Helper()
	require.NoError(t, cleanup.ResumeLocalDeletions(t.Context(), c, routes.vectors, routes.objects, cleanup.Targets{SourceBucket: "originals"}))
}

func requireDeletedAndFree(t *testing.T, c *pgstore.Client, id string) {
	t.Helper()
	doc, err := c.GetDocument(t.Context(), domain.DocumentID(id))
	require.NoError(t, err)
	require.Nil(t, doc)
	require.Equal(t, domain.AcceptAccepted, admission(t, c, id, "replacement"), "the ID is free again")
}

func TestDeletionOfAStoppedServerIsFinished(t *testing.T) {
	c, stores, routes := localVectorRoutes(t)
	server := deletionServer(t, c, "token", routes)
	stopped := func(t *testing.T) (id, call string) {
		id = uuid.NewString()
		key := "source/" + id + "/original"
		acceptDeletable(t, c, id, "stopped server "+id, false, key)
		stopDuringFileDeletion(t, c, id)
		return id, "source:" + key
	}

	t.Run("by the next delete", func(t *testing.T) {
		id, call := stopped(t)
		require.Equal(t, http.StatusServiceUnavailable, sendDelete(t, server, "token", id, "").code, "the first server may still run")
		require.NotContains(t, stores.all(), call)
		endDeletionClaim(t, c, id)
		require.Equal(t, http.StatusOK, sendDelete(t, server, "token", id, "").code)
		require.Contains(t, stores.all(), call)
		requireDeletedAndFree(t, c, id)
	})
	t.Run("by the next start", func(t *testing.T) {
		id, call := stopped(t)
		endDeletionClaim(t, c, id)
		resumeLocalDeletions(t, c, routes)
		require.Contains(t, stores.all(), call)
		requireDeletedAndFree(t, c, id)
	})
	t.Run("by a start before the claim ends", func(t *testing.T) {
		id, _ := stopped(t)
		_, err := c.Pool.Exec(t.Context(), `UPDATE document_deletions SET claim_until=clock_timestamp()+interval '1 second' WHERE document_id=$1`, id)
		require.NoError(t, err)
		resumeLocalDeletions(t, c, routes)
		requireDeletedAndFree(t, c, id)
	})
}

func TestFailedFileDeletionIsContinued(t *testing.T) {
	c, stores, routes := localVectorRoutes(t)
	server := deletionServer(t, c, "token", routes)
	id := uuid.NewString()
	acceptDeletable(t, c, id, "bucket does not answer", false, "source/"+id+"/original")
	stores.hook("source", func(context.Context) error { return errors.New("bucket unavailable") })
	require.Equal(t, http.StatusInternalServerError, sendDelete(t, server, "token", id, "").code)
	resumeLocalDeletions(t, c, routes)
	doc, err := c.GetDocument(t.Context(), domain.DocumentID(id))
	require.NoError(t, err)
	require.NotNil(t, doc, "the document stays until its file is gone")

	stores.hook("source", nil)
	require.Equal(t, http.StatusOK, sendDelete(t, server, "token", id, "").code)
	requireDeletedAndFree(t, c, id)
}

// The start works from a list. While it finishes the first deletion, another
// server finishes the second one and its ID is used again.
func TestStartKeepsADocumentThatWasStoredLaterUnderTheSameID(t *testing.T) {
	c, stores, routes := localVectorRoutes(t)
	server := deletionServer(t, c, "token", routes)
	first, second := "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	for _, id := range []string{first, second} {
		acceptDeletable(t, c, id, "deleted before the start "+id, false, "source/"+id+"/original")
		stopDuringFileDeletion(t, c, id)
		endDeletionClaim(t, c, id)
	}
	reached, release, resumed := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	stores.hook("source", func(context.Context) error {
		stores.hook("source", nil)
		close(reached)
		<-release
		return nil
	})
	go func() {
		resumed <- cleanup.ResumeLocalDeletions(t.Context(), c, routes.vectors, routes.objects, cleanup.Targets{SourceBucket: "originals"})
	}()
	<-reached
	require.Equal(t, http.StatusOK, sendDelete(t, server, "token", second, "").code)
	acceptDeletable(t, c, second, "stored after the delete", false, "source/"+second+"/replacement")
	close(release)
	require.NoError(t, <-resumed)

	requireDeletedAndFree(t, c, first)
	doc, err := c.GetDocument(t.Context(), domain.DocumentID(second))
	require.NoError(t, err)
	require.NotNil(t, doc, "nobody asked to delete the newer document")
	require.Equal(t, "stored after the delete", doc.Content)
	require.NotContains(t, stores.sources(), "source:source/"+second+"/replacement")
}

func TestUploadIsNotAnsweredAsStoredWhileADeletionIsOpen(t *testing.T) {
	c, stores, routes := localVectorRoutes(t)
	server := deletionServer(t, c, "token", routes)
	id, content := uuid.NewString(), "the next start removes this document"
	acceptDeletable(t, c, id, content, false, "source/"+id+"/original")
	require.Equal(t, domain.AcceptInProgress, admission(t, c, id, content))
	stores.hook("source", func(context.Context) error { return errors.New("bucket unavailable") })
	require.Equal(t, http.StatusInternalServerError, sendDelete(t, server, "token", id, "").code)
	stores.hook("source", nil)
	for _, status := range []string{"processing", "completed"} {
		_, err := c.Pool.Exec(t.Context(), `UPDATE documents SET status=$2 WHERE id=$1`, id, status)
		require.NoError(t, err)
		require.Equal(t, domain.AcceptDeletionConflict, admission(t, c, id, content))
	}
	resumeLocalDeletions(t, c, routes)
	doc, err := c.GetDocument(t.Context(), domain.DocumentID(id))
	require.NoError(t, err)
	require.Nil(t, doc)
	require.Equal(t, domain.AcceptAccepted, admission(t, c, id, content), "the same content is stored again")
}

// olderServerDelete acts like a server that reserves nothing for vectors in
// PostgreSQL: it refuses only a live claim, and leaves the receipt as it is.
func olderServerDelete(ctx context.Context, c *pgstore.Client, objects cleanup.ObjectDeleter, id string) error {
	var key *string
	var claimed bool
	if err := c.Pool.QueryRow(ctx, `SELECT s3_key,EXISTS(SELECT 1 FROM document_deletions r WHERE r.document_id=d.id AND r.claim_until>clock_timestamp())
		FROM documents d WHERE id=$1`, id).Scan(&key, &claimed); err != nil {
		return err
	}
	if claimed {
		return domain.ErrDeletionBusy
	}
	if key != nil {
		if err := objects.Delete(ctx, *key); err != nil {
			return err
		}
	}
	return c.DeleteDocument(ctx, domain.DocumentID(id))
}

func TestOlderServerBesideANewerOneDeletesTheSameDocument(t *testing.T) {
	c, stores, routes := localVectorRoutes(t)
	server := deletionServer(t, c, "token", routes)
	accept := func(t *testing.T) string {
		id := uuid.NewString()
		acceptDeletable(t, c, id, "rolling upgrade "+id, false, "source/"+id+"/original")
		return id
	}

	t.Run("older server first", func(t *testing.T) {
		id := accept(t)
		stores.hook("source", func(ctx context.Context) error {
			// The older server is past its checks and removes the row now.
			return c.DeleteDocument(ctx, domain.DocumentID(id))
		})
		require.Equal(t, http.StatusOK, sendDelete(t, server, "token", id, "").code)
		stores.hook("source", nil)
		requireDeletedAndFree(t, c, id)
	})
	t.Run("newer server first", func(t *testing.T) {
		id := accept(t)
		stores.hook("source", func(ctx context.Context) error {
			stores.hook("source", nil)
			require.ErrorIs(t, olderServerDelete(ctx, c, stores, id), domain.ErrDeletionBusy)
			return nil
		})
		require.Equal(t, http.StatusOK, sendDelete(t, server, "token", id, "").code)
		requireDeletedAndFree(t, c, id)
	})
	for name, finish := range map[string]func(t *testing.T, id string){
		"older server ends an open deletion, then a delete": func(t *testing.T, id string) {
			require.Equal(t, http.StatusOK, sendDelete(t, server, "token", id, "").code)
			require.Equal(t, http.StatusNotFound, sendDelete(t, server, "token", id, "").code)
		},
		"older server ends an open deletion, then a start": func(t *testing.T, _ string) {
			resumeLocalDeletions(t, c, routes)
		},
	} {
		t.Run(name, func(t *testing.T) {
			id := accept(t)
			stopDuringFileDeletion(t, c, id)
			endDeletionClaim(t, c, id)
			require.NoError(t, olderServerDelete(t.Context(), c, stores, id))
			require.Equal(t, domain.AcceptDeletionConflict, admission(t, c, id, "too early"))
			finish(t, id)
			requireDeletedAndFree(t, c, id)
		})
	}
}

func TestContentOfADocumentThatIsGoingAwayIsStoredAnew(t *testing.T) {
	c, stores, routes := localVectorRoutes(t)
	server := deletionServer(t, c, "token", routes)
	upload := func() domain.AcceptResult {
		result, err := c.AcceptDocument(t.Context(), domain.AcceptRequest{
			Document:    domain.Document{ID: domain.DocumentID(uuid.NewString()), Content: "shared content"},
			Fingerprint: chunker.ScopedFingerprint("", "shared content"), ContentDedup: domain.ContentDedupCollection, MaxPending: 100,
		})
		require.NoError(t, err)
		return result
	}
	first := upload()
	require.Equal(t, domain.AcceptAccepted, first.Outcome)
	_, err := c.Pool.Exec(t.Context(), `UPDATE documents SET s3_key='source/first' WHERE id=$1`, string(first.DocumentID))
	require.NoError(t, err)
	stores.hook("source", func(context.Context) error { return errors.New("bucket unavailable") })
	require.Equal(t, http.StatusInternalServerError, sendDelete(t, server, "token", string(first.DocumentID), "").code)
	stores.hook("source", nil)

	second := upload()
	require.Equal(t, domain.AcceptAccepted, second.Outcome, "the caller named no ID, so none is blocked")
	require.NotEqual(t, first.DocumentID, second.DocumentID)
	again := upload()
	require.Equal(t, domain.AcceptInProgress, again.Outcome)
	require.Equal(t, second.DocumentID, again.DocumentID, "the content now belongs to the new document")

	resumeLocalDeletions(t, c, routes)
	requireDeletedAndFree(t, c, string(first.DocumentID))
	doc, err := c.GetDocument(t.Context(), second.DocumentID)
	require.NoError(t, err)
	require.NotNil(t, doc)
}
