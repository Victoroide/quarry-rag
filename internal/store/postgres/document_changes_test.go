package postgres

import (
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestDocumentsChangedCountsTheScopeOnly(t *testing.T) {
	c, _, _ := recutDatabase(t)
	ctx := t.Context()
	before, err := Visibility{Pool: c.Pool}.ObserveEvidenceSnapshot(ctx)
	require.NoError(t, err)
	id := storeCut(ctx, t, c, recutText, 40)
	var collection string
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT collection FROM documents WHERE id=$1`, string(id)).Scan(&collection))
	team := func(name string) []domain.MetadataCondition {
		return []domain.MetadataCondition{{Key: "team", Op: domain.MetadataEqual, Value: name}}
	}
	check := func(v Visibility, want bool, reason string) {
		t.Helper()
		v.Pool = c.Pool
		unknown := domain.DocumentID(uuid.NewString())
		changed, checkErr := v.DocumentsChanged(ctx, []domain.LostDocument{{ID: "not-a-uuid", Snapshot: before}, {ID: unknown, Snapshot: before}, {ID: id, Snapshot: before}})
		require.NoError(t, checkErr)
		require.Equal(t, want, changed, reason)
	}
	check(Visibility{}, true, "completed after the search")
	check(Visibility{Collection: collection, DocType: "manual", Metadata: team("a")}, true, "within the scope")
	check(Visibility{Collection: "another"}, false, "another collection")
	check(Visibility{DocType: "another"}, false, "another type")
	check(Visibility{Metadata: team("b")}, false, "other metadata")
	check(Visibility{Subject: &domain.Principal{TenantID: uuid.NewString(), ID: uuid.NewString()}}, false, "a reader without a grant learns nothing")
	changed, err := Visibility{Pool: c.Pool}.DocumentsChanged(ctx, []domain.LostDocument{{ID: id}})
	require.NoError(t, err)
	require.False(t, changed, "nothing tells what the search saw")
	_, err = c.Pool.Exec(ctx, `UPDATE documents SET status='processing' WHERE id=$1`, string(id))
	require.NoError(t, err)
	check(Visibility{}, false, "not completed")
}

// A reader learns of a change only for a document that this reader may read.
func TestDocumentsChangedFollowsTheGrants(t *testing.T) {
	f := newRetrievalFixture(t)
	ctx := t.Context()
	before, err := Visibility{Pool: f.c.Pool}.ObserveEvidenceSnapshot(ctx)
	require.NoError(t, err)
	id, _ := f.complete(t, f.owner, "a text that comes after the search", []float32{1, 0, 0})
	check := func(reader domain.Principal, want bool, reason string) {
		t.Helper()
		changed, checkErr := Visibility{Pool: f.c.Pool, Subject: &reader}.DocumentsChanged(ctx, []domain.LostDocument{{ID: domain.DocumentID(id), Snapshot: before}})
		require.NoError(t, checkErr)
		require.Equal(t, want, changed, reason)
	}
	check(f.owner, true, "the owner")
	check(f.peer, false, "another principal of the tenant")
	check(f.outsider, false, "another tenant")
	f.grantRead(t, f.owner, id, f.peer, true)
	check(f.peer, true, "a reader with a grant")
	f.grantRead(t, f.owner, id, f.peer, false)
	check(f.peer, false, "a reader whose grant was taken back")
}

// Every way to search has a statement of its own. A hit without the snapshot of its search would hide a change of its
// document without an error.
func TestEverySearchReturnsItsSnapshot(t *testing.T) {
	c, v, _ := recutDatabase(t)
	ctx := t.Context()
	storeCut(ctx, t, c, recutText, 40)
	const literal = "[1,1,1]"
	filter := domain.VectorFilter{DocType: "manual"}
	tx, err := c.Pool.Begin(ctx)
	require.NoError(t, err)
	defer rollbackFencedWriterTx(ctx, tx)
	check := func(name string, hits []domain.ScoredChunk, searchErr error) {
		t.Helper()
		require.NoError(t, searchErr, name)
		require.NotEmpty(t, hits, name)
		for _, hit := range hits {
			require.NotEmpty(t, hit.SearchSnapshot, name)
		}
	}
	query, args, _ := exactSQL(v.table, literal, 10, 100, filter)
	hits, err := scanScoredChunks(ctx, tx, query, args...)
	check("exact", hits, err)
	query, args, _ = rankedSQL(v.table, literal, 10, filter)
	hits, err = scanScoredChunks(ctx, tx, query, args...)
	check("ranked", hits, err)
	query, args, _ = searchSQL(v.table, literal, 10, filter, true)
	hits, err = scanScoredChunks(ctx, tx, query, args...)
	check("by the index", hits, err)
	query, args = nearestSQL(v.table, literal, 10, filter)
	hits, err = scanScoredChunks(ctx, tx, query, args...)
	check("nearest", hits, err)
	var missed bool
	query, args = storeSQL(v.table, literal, 10, domain.VectorFilter{})
	hits, err = scanCheckedChunks(ctx, tx, &missed, query, args...)
	check("whole store", hits, err)
}

// TestDocumentsChangedNeedsNoClock changes a document just before a search, which is no change during it, and in a
// transaction that begins long before the search and commits after it, which is one.
func TestDocumentsChangedNeedsNoClock(t *testing.T) {
	c, v, _ := recutDatabase(t)
	ctx := t.Context()
	visibility := Visibility{Pool: c.Pool}
	id := storeCut(ctx, t, c, recutText, 40)
	search := func() []domain.LostDocument {
		t.Helper()
		snapshot, err := visibility.ObserveEvidenceSnapshot(ctx)
		require.NoError(t, err)
		hits, err := v.QueryFiltered(ctx, []float32{1, 1, 1}, 10, domain.VectorFilter{DocumentIDs: []string{string(id)}})
		require.NoError(t, err)
		require.NotEmpty(t, hits)
		require.NotEmpty(t, hits[0].SearchSnapshot)
		return []domain.LostDocument{{ID: id, Snapshot: snapshot}, {ID: id, Snapshot: hits[0].SearchSnapshot}}
	}
	check := func(lost []domain.LostDocument, want bool) {
		t.Helper()
		for _, document := range lost {
			changed, err := visibility.DocumentsChanged(ctx, []domain.LostDocument{document})
			require.NoError(t, err)
			require.Equal(t, want, changed, "%+v", document)
		}
	}
	check(search(), false)

	tx, err := c.Pool.Begin(ctx)
	require.NoError(t, err)
	defer rollbackFencedWriterTx(ctx, tx)
	_, err = tx.Exec(ctx, `UPDATE documents SET updated_at=now()-interval '1 hour' WHERE id=$1`, string(id))
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `UPDATE chunks SET token_count=token_count WHERE document_id=$1`, string(id))
	require.NoError(t, err)
	early := search()
	check(early, false)
	require.NoError(t, tx.Commit(ctx))
	check(early, true)
	check(search(), false)
}

// A hosted index can return vectors that an earlier change left behind. They lose their hits in every query, so a
// change of the metadata at that moment must not end it. New chunks must.
func TestDocumentsChangedNeedsNewChunksForAHostedIndex(t *testing.T) {
	c, _, _ := recutDatabase(t)
	ctx := t.Context()
	visibility := Visibility{Pool: c.Pool}
	id := storeCut(ctx, t, c, recutText, 40)
	snapshot, err := visibility.ObserveEvidenceSnapshot(ctx)
	require.NoError(t, err)
	check := func(want bool, reason string) {
		t.Helper()
		changed, checkErr := visibility.DocumentsChanged(ctx, []domain.LostDocument{{ID: id, Snapshot: snapshot}})
		require.NoError(t, checkErr)
		require.Equal(t, want, changed, reason)
	}
	_, err = c.ChangeDocumentMetadata(ctx, id, domain.DocumentMetadataChange{Set: map[string]any{"team": "b"}})
	require.NoError(t, err)
	check(false, "only the metadata changed")
	doc := loadStored(ctx, t, c, id)
	marked, err := c.MarkCurrent(ctx, doc)
	require.NoError(t, err)
	require.True(t, marked)
	check(false, "only the number of the extraction changed")

	exchanged, err := c.ExchangeChunks(ctx, doc, "", recutChunks(ctx, id, doc.Text, 12))
	require.NoError(t, err)
	require.True(t, exchanged)
	check(true, "the chunks are new")
	grantExec(t, c, `VACUUM (FREEZE) documents, chunks`)
	check(true, "the chunks are new, and their rows frozen")
	snapshot, err = visibility.ObserveEvidenceSnapshot(ctx)
	require.NoError(t, err)
	check(false, "the chunks are older than the search, and their rows frozen")

	grantExec(t, c, `UPDATE documents SET status='completed'`)
	grantExec(t, c, `DELETE FROM chunks`)
	check(false, "there are no chunks that the search came too early for")
}

// A server past its first 4,294,967,296 transactions has snapshots with larger numbers than xmin can hold.
func TestWrittenAfterCountsWholeTransactionNumbers(t *testing.T) {
	c, _, _ := recutDatabase(t)
	for _, tt := range []struct {
		name, snapshot, xmin string
		next                 int64
		want                 bool
	}{
		{"before the search", "4294968028:4294968028:", "731", 4294968029, false},
		{"after the search", "4294968028:4294968028:", "732", 4294968029, true},
		{"open during the search", "4294968020:4294968028:4294968020", "724", 4294968029, true},
		{"before the change of the upper half", "4294967300:4294967300:", "4294967290", 4294967301, false},
		{"in the first half", "728:730:728", "728", 731, true},
	} {
		var written bool
		require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT `+writtenAfter("c")+` FROM (SELECT $1::text AS snapshot) hit,(SELECT $2::text::xid AS xmin) c,(SELECT $3::bigint AS next) n`,
			tt.snapshot, tt.xmin, tt.next).Scan(&written), tt.name)
		require.Equal(t, tt.want, written, tt.name)
	}
}
