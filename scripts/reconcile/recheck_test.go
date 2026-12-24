package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/pinecone-io/go-pinecone/v5/pinecone"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

// withoutPause stands for a database in which no document is uploaded.
func withoutPause(ctx context.Context, work func(context.Context) error) error { return work(ctx) }

// recheckIndex is a fake index with the tags of each vector. It calls listed after
// each page and onDelete after each delete request.
type recheckIndex struct {
	reconcileFakeIndex
	metadata map[string]map[string]string
	fetched  []int
	gone     bool // the vectors are listed but no longer stored
	listed   func(call int)
	onDelete func()
}

func (f *recheckIndex) ListVectors(ctx context.Context, req *pinecone.ListVectorsRequest) (*pinecone.ListVectorsResponse, error) {
	res, err := f.reconcileFakeIndex.ListVectors(ctx, req)
	if f.listed != nil {
		f.listed(f.listCalls)
	}
	return res, err
}

func (f *recheckIndex) FetchVectors(_ context.Context, ids []string) (*pinecone.FetchVectorsResponse, error) {
	f.fetched = append(f.fetched, len(ids))
	res := &pinecone.FetchVectorsResponse{Vectors: map[string]*pinecone.Vector{}}
	for _, id := range ids {
		if f.gone {
			break
		}
		fields := make(map[string]*structpb.Value)
		for key, value := range f.metadata[id] {
			fields[key] = structpb.NewStringValue(value)
		}
		res.Vectors[id] = &pinecone.Vector{Id: id, Metadata: &structpb.Struct{Fields: fields}}
	}
	return res, nil
}

func (f *recheckIndex) DeleteVectorsById(ctx context.Context, ids []string) error { //nolint:revive // Match the SDK method name.
	err := f.reconcileFakeIndex.DeleteVectorsById(ctx, ids)
	if f.onDelete != nil {
		f.onDelete()
	}
	return err
}

func (f *recheckIndex) add(id string, metadata map[string]string) {
	if f.metadata == nil {
		f.metadata = make(map[string]map[string]string)
	}
	f.refs = append(f.refs, vectorRef{ID: id})
	f.metadata[id] = metadata
}

func TestReconcileKeepsADocumentCompletedDuringTheScan(t *testing.T) {
	const pages = 41
	for _, before := range []documentState{{Status: "failed"}, {}} {
		t.Run(fmt.Sprintf("status %q", before.Status), func(t *testing.T) {
			states := map[string]documentState{storedID: before}
			idx := &recheckIndex{}
			idx.add("published", map[string]string{"doc_id": storedID})
			idx.add("orphan", map[string]string{"doc_id": missingID})
			for i := 2; i < pages; i++ {
				idx.add(fmt.Sprint("other-", i), map[string]string{"doc_id": "00000000-0000-4000-8000-0000000000aa"})
			}
			states["00000000-0000-4000-8000-0000000000aa"] = documentState{Status: "completed"}
			idx.listed = func(call int) {
				if call == pages {
					states[storedID] = documentState{Status: "completed"}
				}
			}
			lookup := func(context.Context, []string) (map[string]documentState, error) { return maps.Clone(states), nil }
			result, err := reconcile(t.Context(), idx, nil, idx.deleteNamespace, lookup, withoutPause, options{Apply: true, Limit: 100, Page: 1}, &bytes.Buffer{})
			require.NoError(t, err)
			require.Equal(t, 2, result.OrphanVectors)
			require.Equal(t, 1, result.SkippedVectors)
			require.Equal(t, pages, idx.listCalls)
			require.Equal(t, []string{"orphan"}, idx.deleted)
		})
	}
}

func TestReconcileChecksDocumentsBeforeEveryDeleteRequest(t *testing.T) {
	states := map[string]documentState{}
	idx := &recheckIndex{}
	for i := range 1000 {
		idx.add(fmt.Sprint("orphan-", i), map[string]string{"doc_id": missingID})
	}
	idx.add("published", map[string]string{"doc_id": storedID})
	idx.counts = map[string]uint32{storedID: 1}
	idx.onDelete = func() { states[storedID] = documentState{Status: "completed"} }
	lookup := func(context.Context, []string) (map[string]documentState, error) { return maps.Clone(states), nil }
	result, err := reconcile(t.Context(), idx, nil, idx.deleteNamespace, lookup, withoutPause, options{Apply: true, Limit: 2000, Page: 1000}, &bytes.Buffer{})
	require.NoError(t, err)
	require.Equal(t, 1, result.SkippedVectors)
	require.Equal(t, 1, result.SkippedNamespaces)
	require.Equal(t, []int{1000}, idx.deleteSize)
	require.NotContains(t, idx.deleted, "published")
	require.Empty(t, idx.namespaces, "the document of the namespace exists by then")
}

// The scan and the check before a deletion read the same number of vectors at a time.
func TestReconcileReadsVectorsInPages(t *testing.T) {
	idx := &recheckIndex{}
	for i := range 250 {
		idx.add(fmt.Sprint("orphan-", i), map[string]string{"doc_id": missingID})
	}
	_, err := reconcile(t.Context(), idx, nil, idx.deleteNamespace, noDocuments, withoutPause, options{Apply: true, Limit: 1000, Page: 100}, &bytes.Buffer{})
	require.NoError(t, err)
	require.Equal(t, []int{100, 100, 50, 100, 100, 50}, idx.fetched)
	require.Equal(t, []int{250}, idx.deleteSize)
	require.Equal(t, vectorIDs(idx.refs), idx.deleted)
}

func vectorIDs(refs []vectorRef) (ids []string) {
	for _, ref := range refs {
		ids = append(ids, ref.ID)
	}
	return ids
}

func TestReconcileSelectsVectorsOfEarlierAttempts(t *testing.T) {
	const (
		incarnation = "00000000-0000-4000-8000-0000000000b1"
		published   = "00000000-0000-4000-8000-0000000000c1"
		earlier     = "00000000-0000-4000-8000-0000000000c2"
	)
	tagged := func(revision, attempt string) map[string]string {
		return map[string]string{"doc_id": storedID, domain.VectorRevisionKey: revision, domain.VectorAttemptKey: attempt}
	}
	for _, apply := range []bool{false, true} {
		t.Run(fmt.Sprint("apply=", apply), func(t *testing.T) {
			pg := completedAttempt(t, incarnation, published)
			idx := &recheckIndex{}
			idx.add("published", tagged(incarnation, published))
			idx.add("earlier", tagged(incarnation, earlier))
			idx.add("other incarnation", tagged("00000000-0000-4000-8000-0000000000b2", earlier))
			idx.add("no attempt", map[string]string{"doc_id": storedID, domain.VectorRevisionKey: incarnation})
			idx.add("manifest", map[string]string{"doc_id": storedID, "revision_id": earlier})
			idx.add("invalid attempt", tagged(incarnation, "unknown"))
			lookup := func(ctx context.Context, ids []string) (map[string]documentState, error) {
				return lookupDocuments(ctx, pg, ids, apply)
			}
			result, err := reconcile(t.Context(), idx, nil, idx.deleteNamespace, lookup, withoutPause, options{Apply: apply, Limit: 100, Page: 10}, &bytes.Buffer{})
			require.NoError(t, err)
			require.Equal(t, 2, result.OrphanVectors)
			require.Equal(t, []string{"vector:earlier", "vector:other incarnation"}, result.Sample)
			if apply {
				require.Equal(t, []string{"earlier", "other incarnation"}, idx.deleted)
			} else {
				require.Empty(t, idx.deleted)
			}
		})
	}
}

func TestReconcileStopsWhenTheCheckBeforeADeletionFails(t *testing.T) {
	lost := errors.New("connection lost")
	vector, namespace := &recheckIndex{}, &recheckIndex{}
	vector.add("orphan", map[string]string{"doc_id": missingID})
	namespace.counts = map[string]uint32{missingID: 1}
	for name, idx := range map[string]*recheckIndex{"vectors": vector, "namespace": namespace} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			lookup := func(_ context.Context, ids []string) (map[string]documentState, error) {
				if len(ids) == 0 {
					return nil, nil
				}
				calls++
				if calls > 1 {
					return nil, lost
				}
				return nil, nil
			}
			_, err := reconcile(t.Context(), idx, nil, idx.deleteNamespace, lookup, withoutPause, options{Apply: true, Limit: 10, Page: 10}, &bytes.Buffer{})
			require.ErrorIs(t, err, lost)
			require.Empty(t, idx.deleted)
			require.Empty(t, idx.namespaces)
		})
	}
}

func TestEarlierAttemptsNeedAPublishedOne(t *testing.T) {
	const (
		incarnation = "00000000-0000-4000-8000-0000000000b1"
		published   = "00000000-0000-4000-8000-0000000000c1"
		earlier     = "00000000-0000-4000-8000-0000000000c2"
	)
	completed := documentState{Status: "completed", PublishedIncarnation: incarnation, PublishedAttempt: published}
	running := completed
	running.HasJob = true
	for _, tc := range []struct {
		name                 string
		state                documentState
		incarnation, attempt string
		selected             bool
	}{
		{"earlier attempt", completed, incarnation, earlier, true},
		{"published attempt", completed, incarnation, published, false},
		{"published attempt in capitals", completed, incarnation, strings.ToUpper(published), false},
		{"other incarnation", completed, "00000000-0000-4000-8000-0000000000b2", earlier, true},
		{"no attempt tag", completed, incarnation, "", false},
		{"no tags", completed, "", "", false},
		{"invalid attempt tag", completed, incarnation, "unknown", false},
		{"attempt in progress", running, incarnation, earlier, false},
		{"unknown published attempt", documentState{Status: "completed"}, "", earlier, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := vectorRef{ID: "vector", DocID: storedID, Incarnation: tc.incarnation, Attempt: tc.attempt}
			ids := selectOrphanVectors([]vectorRef{ref}, map[string]documentState{storedID: tc.state}, 1)
			require.Equal(t, tc.selected, len(ids) == 1)
		})
	}
}

func TestLookupNamesOnlyAKnownPublishedAttempt(t *testing.T) {
	const (
		incarnation = "00000000-0000-4000-8000-0000000000b1"
		published   = "00000000-0000-4000-8000-0000000000c1"
	)
	pg := completedAttempt(t, incarnation, published)
	for _, tc := range []struct {
		change string
		want   documentState
	}{
		{"status = 'completed'", documentState{Status: "completed", PublishedIncarnation: incarnation, PublishedAttempt: published}},
		{"vector_mutation_pending = TRUE", documentState{Status: "completed"}},
		{"vector_mutation_pending = FALSE, status = 'processing'", documentState{Status: "processing"}},
		{"status = 'completed', scoped_vectors = FALSE", documentState{Status: "completed", PublishedIncarnation: incarnation}},
		{"scoped_vectors = TRUE, vector_attempt = NULL", documentState{Status: "completed", PublishedIncarnation: incarnation}},
	} {
		_, err := pg.Pool.Exec(t.Context(), "UPDATE documents SET "+tc.change+" WHERE id = $1", storedID)
		require.NoError(t, err)
		states, err := lookupDocuments(t.Context(), pg, []string{storedID}, false)
		require.NoError(t, err)
		require.Equal(t, map[string]documentState{storedID: tc.want}, states, tc.change)
	}

	// A document from before incarnations uses its ID.
	_, err := pg.Pool.Exec(t.Context(), `INSERT INTO documents(id, content, status, incarnation, scoped_vectors, vector_attempt)
		VALUES ($1, 'synthetic', 'completed', NULL, TRUE, $2)`, missingID, published)
	require.NoError(t, err)
	states, err := lookupDocuments(t.Context(), pg, []string{missingID}, false)
	require.NoError(t, err)
	require.Equal(t, documentState{Status: "completed", PublishedIncarnation: missingID, PublishedAttempt: published}, states[missingID])
}

// completedAttempt stores storedID as a completed document with tagged vectors.
func completedAttempt(t *testing.T, incarnation, attempt string) *pgstore.Client {
	t.Helper()
	pg, err := pgstore.NewClient(t.Context(), pgtest.Start(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pg.Close(context.WithoutCancel(t.Context()))) })
	require.NoError(t, pg.RunMigrations(t.Context()))
	_, err = pg.Pool.Exec(t.Context(), `INSERT INTO documents(id, content, status, incarnation, scoped_vectors, vector_attempt)
		VALUES ($1, 'synthetic', 'completed', $2, TRUE, $3)`, storedID, incarnation, attempt)
	require.NoError(t, err)
	return pg
}
