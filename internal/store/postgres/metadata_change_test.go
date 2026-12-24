package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// storedMetadata seeds a completed document whose update time is in the past.
func storedMetadata(t *testing.T, c *Client, metadata string) domain.DocumentID {
	t.Helper()
	id := uuid.NewString()
	grantExec(t, c, `INSERT INTO documents(id,content,metadata,status,chunk_count,incarnation,updated_at)
		VALUES($1,'text',$2,'completed',1,gen_random_uuid(),NOW()-interval '1 day')`, id, metadata)
	return domain.DocumentID(id)
}

// decodedFields reads fields as the API does, with every digit of a number.
func decodedFields(t *testing.T, text string) map[string]any {
	t.Helper()
	var fields map[string]any
	require.NoError(t, decodeMetadata([]byte(text), &fields))
	return fields
}

// documentRow returns the stored metadata, and everything else that a change must leave alone.
func documentRow(t *testing.T, c *Client, id domain.DocumentID) (metadata, rest, version string) {
	t.Helper()
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT metadata::text,(to_jsonb(d)-'metadata')::text,xmin::text FROM documents d WHERE id=$1`, string(id)).
		Scan(&metadata, &rest, &version))
	return metadata, rest, version
}

func TestMetadataChangeMergesFields(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	for _, tc := range []struct {
		name, stored, set, want string
		remove                  []string
		unwritten               bool
	}{
		{name: "set", stored: `{"a":1,"doc_type":"legal"}`, set: `{"b":"x"}`, want: `{"a":1,"b":"x","doc_type":"legal"}`},
		{name: "replace an object as a whole", stored: `{"a":{"x":1,"y":2}}`, set: `{"a":{"x":5}}`, want: `{"a":{"x":5}}`},
		{name: "remove", stored: `{"a":1,"b":2,"c":3}`, remove: []string{"a", "c"}, want: `{"b":2}`},
		{name: "set and remove", stored: `{"a":1,"b":2}`, set: `{"c":[1,null]}`, remove: []string{"a"}, want: `{"b":2,"c":[1,null]}`},
		{name: "null is a value", stored: `{"a":1}`, set: `{"a":null}`, want: `{"a":null}`},
		{name: "a field with an empty name", stored: `{"":1,"a":2}`, remove: []string{""}, want: `{"a":2}`},
		{name: "a name is not a path", stored: `{"a":{"b":1},"a.b":2}`, remove: []string{"a.b", "b"}, want: `{"a":{"b":1}}`},
		{name: "a stored list", stored: `[1,2]`, set: `{"a":1}`, want: `{"a":1}`},
		{name: "a stored text", stored: `"text"`, set: `{"a":1}`, want: `{"a":1}`},
		{name: "a stored null", stored: `null`, set: `{"a":1}`, want: `{"a":1}`},
		{name: "digits", stored: `{"n":1234567890123456789012345678.10,"k":1}`, set: `{"m":0.10,"big":9007199254740993}`, want: `{"n":1234567890123456789012345678.10,"k":1,"m":0.10,"big":9007199254740993}`},
		{name: "other digits of an equal number", stored: `{"a":1}`, set: `{"a":1.0}`, want: `{"a":1.0}`},
		{name: "remove a missing field", stored: `{"a":1}`, remove: []string{"b"}, want: `{"a":1}`, unwritten: true},
		{name: "the same values", stored: `{"a":[1,{"x":2.50}],"b":null}`, set: `{"b":null,"a":[1,{"x":2.50}]}`, want: `{"a":[1,{"x":2.50}],"b":null}`, unwritten: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := storedMetadata(t, c, tc.stored)
			_, before, version := documentRow(t, c, id)
			change := domain.DocumentMetadataChange{Remove: tc.remove}
			if tc.set != "" {
				change.Set = decodedFields(t, tc.set)
			}
			changed, err := c.ChangeDocumentMetadata(t.Context(), id, change)
			require.NoError(t, err)
			var want string
			require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT $1::jsonb::text`, tc.want).Scan(&want))
			metadata, after, written := documentRow(t, c, id)
			require.Equal(t, want, metadata)
			require.Equal(t, want, string(changed.Metadata), "the answer has every digit")
			require.Equal(t, before, after, "the update time, the incarnation and the text stay")
			require.Equal(t, !tc.unwritten, changed.Written)
			require.Equal(t, tc.unwritten, version == written)
		})
	}
}

func TestMetadataChangeRefusals(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	set := map[string]any{"a": "changed"}
	reserve := func(t *testing.T, id domain.DocumentID) {
		grantExec(t, c, `INSERT INTO document_deletions(document_id,incarnation,kind,vector_mode,step,held,finalized)
			SELECT id,incarnation,'legacy_reservation','local',0,FALSE,FALSE FROM documents WHERE id=$1`, string(id))
	}
	tooLarge := errors.New("too large")
	for _, tc := range []struct {
		name    string
		prepare func(*testing.T, domain.DocumentID)
		change  domain.DocumentMetadataChange
		want    error
	}{
		{name: "another incarnation", change: domain.DocumentMetadataChange{Incarnation: uuid.NewString()}, want: domain.ErrDeletionPreconditionFailed},
		{name: "a deletion that has begun", change: domain.DocumentMetadataChange{Incarnation: uuid.NewString()}, want: domain.ErrDocumentNotFound,
			prepare: func(t *testing.T, id domain.DocumentID) {
				reserve(t, id)
				grantExec(t, c, `UPDATE documents SET status='deleting' WHERE id=$1`, string(id))
			}},
		{name: "an open deletion", prepare: reserve, want: domain.ErrDocumentDeletionOpen},
		{name: "an open deletion of another incarnation", prepare: reserve, change: domain.DocumentMetadataChange{Incarnation: uuid.NewString()}, want: domain.ErrDeletionPreconditionFailed},
		{name: "a result that is not accepted", want: tooLarge, change: domain.DocumentMetadataChange{Accept: func(metadata map[string]any) error {
			if metadata["a"] != "changed" || metadata["n"] != json.Number("1.50") {
				return fmt.Errorf("unexpected result %v", metadata)
			}
			return tooLarge
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := storedMetadata(t, c, `{"a":"stored","n":1.50}`)
			if tc.prepare != nil {
				tc.prepare(t, id)
			}
			before, _, version := documentRow(t, c, id)
			tc.change.Set = set
			changed, err := c.ChangeDocumentMetadata(t.Context(), id, tc.change)
			require.ErrorIs(t, err, tc.want)
			require.Zero(t, changed)
			after, _, unchanged := documentRow(t, c, id)
			require.Equal(t, before, after)
			require.Equal(t, version, unchanged)
		})
	}
	_, err := c.ChangeDocumentMetadata(t.Context(), domain.DocumentID(uuid.NewString()), domain.DocumentMetadataChange{Set: set})
	require.ErrorIs(t, err, domain.ErrDocumentNotFound)

	for _, status := range []string{"processing", "completed", "failed"} {
		id := storedMetadata(t, c, `{"a":"stored"}`)
		grantExec(t, c, `UPDATE documents SET status=$2 WHERE id=$1`, string(id), status)
		_, err = c.ChangeDocumentMetadata(t.Context(), id, domain.DocumentMetadataChange{Set: set})
		require.NoError(t, err, status)
	}

	id := storedMetadata(t, c, `{"a":"stored"}`)
	grantExec(t, c, `UPDATE vector_state SET frozen=TRUE`)
	_, err = c.ChangeDocumentMetadata(t.Context(), id, domain.DocumentMetadataChange{Set: set})
	require.ErrorIs(t, err, domain.ErrWritersFrozen)
	grantExec(t, c, `UPDATE vector_state SET frozen=FALSE`)
	// The route has checked the mode before, but the corpus can change after that.
	c.SetAuthzMode("service")
	_, err = c.ChangeDocumentMetadata(t.Context(), id, domain.DocumentMetadataChange{Remove: []string{"b"}})
	require.NoError(t, err)
	grantExec(t, c, `UPDATE grant_catalog_corpus_mode SET authz_mode='grants'`)
	_, err = c.ChangeDocumentMetadata(t.Context(), id, domain.DocumentMetadataChange{Set: set})
	require.ErrorIs(t, err, domain.ErrAuthzModeMismatch)
	metadata, _, _ := documentRow(t, c, id)
	require.JSONEq(t, `{"a":"stored"}`, metadata)
}

func TestMetadataChangesDoNotLoseEachOther(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	id := storedMetadata(t, c, `{"doc_type":"legal"}`)
	const writers, changes = 8, 50
	var wg sync.WaitGroup
	for writer := range writers {
		wg.Go(func() {
			for i := range changes {
				_, err := c.ChangeDocumentMetadata(t.Context(), id, domain.DocumentMetadataChange{Set: map[string]any{fmt.Sprintf("field_%d_%d", writer, i): i, "shared": writer}})
				assert.NoError(t, err)
			}
		})
	}
	wg.Wait()
	metadata, _, _ := documentRow(t, c, id)
	fields := decodedFields(t, metadata)
	require.Len(t, fields, writers*changes+2)
	for writer := range writers {
		for i := range changes {
			require.Equal(t, json.Number(fmt.Sprint(i)), fields[fmt.Sprintf("field_%d_%d", writer, i)])
		}
	}
	require.Equal(t, "legal", fields["doc_type"])
	last, err := c.ChangeDocumentMetadata(t.Context(), id, domain.DocumentMetadataChange{Set: map[string]any{"shared": "last"}})
	require.NoError(t, err)
	require.Equal(t, "last", decodedFields(t, string(last.Metadata))["shared"])
}

// waitForDocumentLock returns when count sessions wait for a lock.
func waitForDocumentLock(t *testing.T, c *Client, count int) {
	t.Helper()
	waitForDocumentLockContext(t.Context(), t, c, count)
}

func waitForDocumentLockContext(ctx context.Context, t *testing.T, c *Client, count int) {
	t.Helper()
	require.Eventually(t, func() bool {
		var waiting int
		err := c.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`).Scan(&waiting)
		return err == nil && waiting >= count
	}, 4*time.Second, 10*time.Millisecond)
}

// TestMetadataChangeWaitsForTheDocument lets another transaction hold the document, and checks what the change
// finds after it.
func TestMetadataChangeWaitsForTheDocument(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	for _, tc := range []struct {
		name, statement string
		want            error
	}{
		{"a deletion that is reserved", `INSERT INTO document_deletions(document_id,incarnation,kind,vector_mode,step,held,finalized)
			SELECT id,incarnation,'legacy_reservation','local',0,FALSE,FALSE FROM documents WHERE id=$1`, domain.ErrDocumentDeletionOpen},
		{"a checkpointed deletion", `UPDATE documents SET status='deleting' WHERE id=$1`, domain.ErrDocumentNotFound},
		{"a removal", `DELETE FROM documents WHERE id=$1`, domain.ErrDocumentNotFound},
		{"a completion", `UPDATE documents SET chunk_count=7,updated_at=NOW() WHERE id=$1`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := storedMetadata(t, c, `{"a":1}`)
			hold, err := c.Pool.Begin(t.Context())
			require.NoError(t, err)
			defer func() { _ = hold.Rollback(context.WithoutCancel(t.Context())) }()
			_, err = hold.Exec(t.Context(), `SELECT 1 FROM documents WHERE id=$1 FOR UPDATE`, string(id))
			require.NoError(t, err)
			_, err = hold.Exec(t.Context(), tc.statement, string(id))
			require.NoError(t, err)
			done := make(chan error, 1)
			go func() {
				_, changeErr := c.ChangeDocumentMetadata(t.Context(), id, domain.DocumentMetadataChange{Set: map[string]any{"b": 2}})
				done <- changeErr
			}()
			waitForDocumentLock(t, c, 1)
			require.NoError(t, hold.Commit(t.Context()))
			if err = <-done; tc.want != nil {
				require.ErrorIs(t, err, tc.want)
				return
			}
			require.NoError(t, err)
			var chunks int
			metadata, _, _ := documentRow(t, c, id)
			require.JSONEq(t, `{"a":1,"b":2}`, metadata)
			require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT chunk_count FROM documents WHERE id=$1`, string(id)).Scan(&chunks))
			require.Equal(t, 7, chunks)
		})
	}
}

// TestMetadataChangeGivesUpOnAHeldDocument has several changes, because one that queues behind another waits for
// two locks in turn.
func TestMetadataChangeGivesUpOnAHeldDocument(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	id := storedMetadata(t, c, `{"a":1}`)
	hold, err := c.Pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = hold.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = hold.Exec(t.Context(), `SELECT 1 FROM documents WHERE id=$1 FOR UPDATE`, string(id))
	require.NoError(t, err)
	var wg sync.WaitGroup
	for i := range 3 {
		waitForDocumentLock(t, c, i)
		wg.Go(func() {
			start := time.Now()
			_, changeErr := c.ChangeDocumentMetadata(t.Context(), id, domain.DocumentMetadataChange{Set: map[string]any{"a": 2}})
			assert.ErrorIs(t, changeErr, domain.ErrDocumentBusy)
			// Two lock timeouts in turn take 10 seconds, and the statement timeout 5.5.
			assert.Less(t, time.Since(start), 8*time.Second)
		})
	}
	wg.Wait()
	require.NoError(t, hold.Rollback(t.Context()))
	metadata, _, _ := documentRow(t, c, id)
	require.JSONEq(t, `{"a":1}`, metadata)
}

// TestMetadataChangeGivesUpOnALockedTable holds the lock of an index that is built, which stops only the write.
func TestMetadataChangeGivesUpOnALockedTable(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	id := storedMetadata(t, c, `{"a":1}`)
	hold, err := c.Pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = hold.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = hold.Exec(t.Context(), `LOCK TABLE documents IN SHARE MODE`)
	require.NoError(t, err)
	_, err = c.ChangeDocumentMetadata(t.Context(), id, domain.DocumentMetadataChange{Set: map[string]any{"a": 2}})
	require.ErrorIs(t, err, domain.ErrDocumentBusy)
	metadata, _, _ := documentRow(t, c, id)
	require.JSONEq(t, `{"a":1}`, metadata)
}

// TestMetadataChangeLetsAFreezeGoFirst starts a change after a freeze that waits for an earlier change.
func TestMetadataChangeLetsAFreezeGoFirst(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	held, other := storedMetadata(t, c, `{"a":1}`), storedMetadata(t, c, `{"a":1}`)
	hold, err := c.Pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = hold.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = hold.Exec(t.Context(), `SELECT 1 FROM documents WHERE id=$1 FOR UPDATE`, string(held))
	require.NoError(t, err)
	change := func(id domain.DocumentID) func() error {
		return func() error {
			_, changeErr := c.ChangeDocumentMetadata(t.Context(), id, domain.DocumentMetadataChange{Set: map[string]any{"a": 2}})
			return changeErr
		}
	}
	earlier := start(change(held))
	waitForDocumentLock(t, c, 1)
	accepted, err := c.AcceptDocument(t.Context(), jobsRequest("an upload does not wait for a change"))
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, accepted.Outcome)
	frozen := start(func() error { return c.FreezeWriters(t.Context(), LegacyGeneration) })
	waitForDocumentLock(t, c, 2)
	later := start(change(other))
	waitForDocumentLock(t, c, 3)
	require.NoError(t, hold.Rollback(t.Context()))
	require.NoError(t, <-earlier)
	require.NoError(t, <-frozen)
	require.ErrorIs(t, <-later, domain.ErrWritersFrozen)
	metadata, _, _ := documentRow(t, c, other)
	require.JSONEq(t, `{"a":1}`, metadata)
}

func TestMetadataChangeDuringIngestionAndReplacement(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	ctx := t.Context()
	req := jobsRequest("statement of the archive")
	req.CallerSupplied, req.Document.Metadata = true, map[string]any{"a": 1}
	id := req.Document.ID
	accepted, err := c.AcceptDocument(ctx, req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, accepted.Outcome)
	first, err := c.ChangeDocumentMetadata(ctx, id, domain.DocumentMetadataChange{Set: map[string]any{"queued": true}})
	require.NoError(t, err)
	job, err := c.ClaimJob(ctx, "worker", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)

	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 20 {
			_, changeErr := c.ChangeDocumentMetadata(ctx, id, domain.DocumentMetadataChange{Set: map[string]any{fmt.Sprintf("during_%d", i): i}})
			assert.NoError(t, changeErr)
		}
	})
	completed, err := c.CompleteJob(ctx, *job, nil, domain.IndexObservation{})
	wg.Wait()
	require.NoError(t, err)
	require.True(t, completed)
	summary, err := c.WithDocumentMetadata().GetDocumentSummary(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "completed", summary.Status)
	fields := decodedFields(t, string(summary.Metadata))
	require.Len(t, fields, 23, "the metadata of the upload, the document type and every change")
	require.Equal(t, true, fields["queued"])

	// The same content again is a duplicate and keeps the changed metadata.
	req.Document.Metadata = map[string]any{"a": 9}
	again, err := c.AcceptDocument(ctx, req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptDuplicate, again.Outcome)
	metadata, _, _ := documentRow(t, c, id)
	require.JSONEq(t, string(summary.Metadata), metadata)

	// A new upload under the ID has another incarnation and its own metadata.
	grantExec(t, c, `DELETE FROM documents WHERE id=$1`, string(id))
	again, err = c.AcceptDocument(ctx, req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, again.Outcome)
	_, err = c.ChangeDocumentMetadata(ctx, id, domain.DocumentMetadataChange{Incarnation: first.Incarnation, Set: map[string]any{"a": 1}})
	require.ErrorIs(t, err, domain.ErrDeletionPreconditionFailed)
	metadata, _, _ = documentRow(t, c, id)
	require.JSONEq(t, `{"a":9,"doc_type":"document"}`, metadata)
}

func TestMetadataChangeIsVisibleToTheNextFilter(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	id := storedMetadata(t, c, `{"department":0}`)
	matching := func(value int, listed ...string) []string {
		filter := domain.VectorFilter{Metadata: []domain.MetadataCondition{{Key: "department", Op: domain.MetadataEqual, Value: json.Number(fmt.Sprint(value))}}}
		if len(listed) != 0 {
			filter.DocumentIDs = listed
		}
		ids, err := MatchingDocuments(t.Context(), c.Pool, filter, 10)
		require.NoError(t, err)
		return ids
	}
	for i := 1; i <= 100; i++ {
		_, err := c.ChangeDocumentMetadata(t.Context(), id, domain.DocumentMetadataChange{Set: map[string]any{"department": i}})
		require.NoError(t, err)
		require.Equal(t, []string{string(id)}, matching(i))
		require.Empty(t, matching(i-1))
	}
	require.Empty(t, matching(100, uuid.NewString()), "metadata brings no document into a list that leaves it out")
}

// TestMetadataChangeKeepsGrants changes documents while an operator prepares the grant catalog.
func TestMetadataChangeKeepsGrants(t *testing.T) {
	parallelDatabaseTest(t)
	ctx := t.Context()
	f := newOwnedFixture(t)
	c := f.c
	published, pending := uuid.NewString(), uuid.NewString()
	for _, id := range []string{published, pending} {
		grantExec(t, c, `INSERT INTO documents(id,content,metadata,status,chunk_count) VALUES($1,'text','{"department":"legal"}','completed',1)`, id)
		grantExec(t, c, `INSERT INTO chunks(id,document_id,chunk_index,text,token_count) VALUES($1,$2,0,'text',1)`, uuid.NewString(), id)
	}
	f.importBatch(t, func(b map[string]any) {
		b["assignments"] = []grantEntry{grantAssignment(t, c, f.tenant, f.owner.ID, published), grantAssignment(t, c, f.tenant, f.owner.ID, pending)}
		b["grants"] = []grantEntry{{"tenant_id": f.tenant, "principal_id": f.peer.ID, "document_id": published, "incarnation": grantIncarnation(t, c, published), "can_read": true, "can_download": false}}
	})
	publish := func(id string) bool {
		t.Helper()
		candidates, err := c.BackfillCandidates(ctx, "", 10)
		require.NoError(t, err)
		for _, candidate := range candidates {
			if candidate.DocumentID == id {
				ok, publishErr := c.PublishVerifiedDocument(ctx, candidate)
				require.NoError(t, publishErr)
				return ok
			}
		}
		t.Fatalf("document %s is not a candidate", id)
		return false
	}
	require.True(t, publish(published))
	candidates, err := c.BackfillCandidates(ctx, "", 10)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	rights := func() (all string) {
		t.Helper()
		require.NoError(t, c.Pool.QueryRow(ctx, `SELECT COALESCE(string_agg(r::text, ';' ORDER BY r::text),'') FROM grant_catalog_document_access r`).Scan(&all))
		return all
	}
	before := rights()
	require.NotEmpty(t, before)
	for _, id := range []string{published, pending} {
		_, err = c.ChangeDocumentMetadata(ctx, domain.DocumentID(id), domain.DocumentMetadataChange{Set: map[string]any{"department": "sales", "owner": f.outsider.ID}})
		require.NoError(t, err)
	}
	require.Equal(t, before, rights())
	assertDocumentAccess(t, c, published, f.owner.ID, true, true, true)
	assertDocumentAccess(t, c, published, f.peer.ID, true, false, false)
	assertDocumentAccess(t, c, published, f.outsider.ID, false, false, false)

	// A published document takes new grants, and its old assignment is not needed again.
	f.importBatch(t, func(b map[string]any) {
		b["grants"] = []grantEntry{{"tenant_id": f.tenant, "principal_id": f.peer.ID, "document_id": published, "incarnation": grantIncarnation(t, c, published), "can_read": true, "can_download": true}}
	})
	assertDocumentAccess(t, c, published, f.peer.ID, true, true, false)
	repeated := testGrantBatch(f.revision)
	repeated["assignments"] = []grantEntry{grantAssignment(t, c, f.tenant, f.owner.ID, published)}
	_, err = importTestBatch(ctx, c, repeated, true)
	require.Error(t, err)

	// The snapshot of a pending import is out of date: it stays hidden until a new assignment.
	ok, err := c.PublishVerifiedDocument(ctx, candidates[0])
	require.NoError(t, err)
	require.False(t, ok)
	assertDocumentAccess(t, c, pending, f.owner.ID, false, false, false)
	f.importBatch(t, func(b map[string]any) {
		b["assignments"] = []grantEntry{grantAssignment(t, c, f.tenant, f.owner.ID, pending)}
	})
	require.True(t, publish(pending))
	assertDocumentAccess(t, c, pending, f.owner.ID, true, true, true)
}
