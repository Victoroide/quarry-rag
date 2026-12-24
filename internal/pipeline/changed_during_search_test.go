package pipeline

import (
	"context"
	"errors"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/stretchr/testify/require"
)

// changeReader knows the current texts and which documents changed since the search.
type changeReader struct {
	currentChunks
	asked   [][]domain.LostDocument
	changed bool
	err     error
}

func (r *changeReader) DocumentsChanged(_ context.Context, lost []domain.LostDocument) (bool, error) {
	r.asked = append(r.asked, lost)
	return r.changed, r.err
}

func (r *changeReader) ObserveEvidenceSnapshot(context.Context) (string, error) { return "1:1:", nil }

func newChangeReader(changed bool, err error) *changeReader {
	return &changeReader{changed: changed, err: err, currentChunks: currentChunks{check: func(hits []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
		var current []domain.ScoredChunk
		for _, hit := range hits {
			if hit.Chunk.Text == "current" {
				current = append(current, hit)
			}
		}
		return current, nil
	}}}
}

func TestLostHitsOfAChangedDocumentEndTheQuery(t *testing.T) {
	const docA, docB = "10000000-0000-4000-8000-000000000001", "10000000-0000-4000-8000-000000000002"
	stale, other, kept := refillHit("a", docA, "stale", .9), refillHit("b", docB, "current", .8), refillHit("c", docA, "current", .7)
	unavailable := errors.New("database unavailable")
	lost := [][]domain.LostDocument{{{ID: docA, Snapshot: "1:1:"}}}
	seen := stale
	seen.SearchSnapshot = "2:2:"
	for _, tt := range []struct {
		name    string
		hits    []domain.ScoredChunk
		changed bool
		err     error
		asked   [][]domain.LostDocument
		want    error
	}{
		{name: "the only document changed", hits: []domain.ScoredChunk{stale}, changed: true, asked: lost, want: ErrEvidenceScopeChanged},
		{name: "one of two documents changed", hits: []domain.ScoredChunk{stale, other}, changed: true, asked: lost, want: ErrEvidenceScopeChanged},
		{name: "the search read a snapshot itself", hits: []domain.ScoredChunk{seen}, changed: true, asked: [][]domain.LostDocument{{{ID: docA, Snapshot: "2:2:"}}}, want: ErrEvidenceScopeChanged},
		{name: "leftover vectors of an unchanged document", hits: []domain.ScoredChunk{stale, other}, asked: lost},
		{name: "the document has a current hit too", hits: []domain.ScoredChunk{stale, kept}, changed: true},
		{name: "no hit is lost", hits: []domain.ScoredChunk{other}, changed: true},
		{name: "the lookup fails", hits: []domain.ScoredChunk{stale}, err: unavailable, asked: lost, want: unavailable},
	} {
		for _, refill := range []bool{false, true} {
			t.Run(tt.name+map[bool]string{true: ", with refill"}[refill], func(t *testing.T) {
				index := refillIndex{search: func(hostedSearch) ([]domain.ScoredChunk, int, error) { return tt.hits, 1, nil }}
				reader := newChangeReader(tt.changed, tt.err)
				ret := retriever.NewRetriever(index, &scopeCountingEmbedder{}, .7, 10)
				qc := &QueryContext{OriginalQuery: "archive", RequestedMode: "global", EvidenceVisibility: reader,
					HostedVisibilityRefill: refill, HostedVisibilityExtraRequests: 1}
				require.NoError(t, NewRoutingStage(ret).Run(t.Context(), qc))
				err := NewRetrievalStage(ret).Run(t.Context(), qc)
				require.Equal(t, tt.asked, reader.asked, "the database is asked only when a document lost all its hits")
				if tt.want != nil {
					require.ErrorIs(t, err, tt.want)
					require.Empty(t, qc.RetrievedChunks)
					return
				}
				require.NoError(t, err)
			})
		}
	}
}

// A wider search finds new chunks of the document, but they rank behind the limit. The answer without it is right.
func TestADocumentThatALaterSearchFoundIsNotLost(t *testing.T) {
	const docA, docB, docC = "10000000-0000-4000-8000-000000000001", "10000000-0000-4000-8000-000000000002", "10000000-0000-4000-8000-000000000003"
	hits := []domain.ScoredChunk{refillHit("a", docA, "stale", .9), refillHit("b", docB, "current", .8), refillHit("c", docC, "current", .7), refillHit("d", docA, "current", .6)}
	index := refillIndex{search: func(search hostedSearch) ([]domain.ScoredChunk, int, error) { return hits[:search.topK], 1, nil }}
	reader := newChangeReader(true, nil)
	ret := retriever.NewRetriever(index, &scopeCountingEmbedder{}, .7, 2)
	qc := &QueryContext{OriginalQuery: "archive", RequestedMode: "global", EvidenceVisibility: reader,
		HostedVisibilityRefill: true, HostedVisibilityExtraRequests: 1}
	require.NoError(t, NewRoutingStage(ret).Run(t.Context(), qc))
	require.NoError(t, NewRetrievalStage(ret).Run(t.Context(), qc))
	require.Empty(t, reader.asked)
	require.Len(t, qc.RetrievedChunks, 2)
	require.Equal(t, domain.DocumentID(docB), qc.RetrievedChunks[0].Chunk.DocumentID)
}

// The probe loses the better document. A search in the other one cannot find it again. A search in the whole scope
// begins after the change, so its result is right also without the document.
func TestADocumentThatTheProbeLost(t *testing.T) {
	const docA, docB = "10000000-0000-4000-8000-000000000001", "10000000-0000-4000-8000-000000000002"
	for _, tt := range []struct {
		name  string
		score float64
		mode  retriever.RetrievalMode
		want  error
	}{
		{"the route picks the other document", .8, retriever.RetrievalModeLocal, ErrEvidenceScopeChanged},
		{"the route searches the whole scope", .5, retriever.RetrievalModeGlobal, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hits := []domain.ScoredChunk{refillHit("a", docA, "stale", .9), refillHit("b", docB, "current", tt.score)}
			index := refillIndex{search: func(hostedSearch) ([]domain.ScoredChunk, int, error) {
				found := hits
				hits = hits[len(hits)-1:]
				return found, 1, nil
			}}
			reader := newChangeReader(true, nil)
			ret := retriever.NewRetriever(index, &scopeCountingEmbedder{}, .7, 1)
			qc := &QueryContext{OriginalQuery: "archive", EvidenceVisibility: reader}
			require.NoError(t, NewRoutingStage(ret).Run(t.Context(), qc))
			require.Equal(t, string(tt.mode), qc.RetrievalMode)
			require.ErrorIs(t, NewRetrievalStage(ret).Run(t.Context(), qc), tt.want)
		})
	}
}

// observedEmbedder tells whether the snapshot was read when the query was embedded.
type observedEmbedder struct {
	observed *bool
	early    bool
}

func (e *observedEmbedder) Embed(context.Context, string) ([]float32, error) {
	e.early = *e.observed
	return []float32{1}, nil
}

type observingReader struct {
	*changeReader
	observed bool
}

func (r *observingReader) ObserveEvidenceSnapshot(context.Context) (string, error) {
	r.observed = true
	return "1:1:", nil
}

// An embedding can take longer than the search. A change during it comes before the search, so the snapshot must see it.
func TestTheSnapshotIsReadAfterTheEmbedding(t *testing.T) {
	for _, mode := range []string{"auto", "local"} {
		reader := &observingReader{changeReader: newChangeReader(false, nil)}
		embedder := &observedEmbedder{observed: &reader.observed}
		searched := false
		index := refillIndex{search: func(hostedSearch) ([]domain.ScoredChunk, int, error) {
			searched = true
			require.True(t, reader.observed, "the snapshot is read before the search")
			return []domain.ScoredChunk{refillHit("a", "10000000-0000-4000-8000-000000000001", "current", .9)}, 1, nil
		}}
		qc := &QueryContext{OriginalQuery: "archive", RequestedMode: mode, EvidenceVisibility: reader}
		require.NoError(t, NewRoutingStage(retriever.NewRetriever(index, embedder, .7, 1)).Run(t.Context(), qc))
		require.True(t, searched)
		require.False(t, embedder.early, mode)
	}
}

// In grants mode the checks are wrapped. The answer to the question and its failure have to pass through.
func TestFailClosedChecksAskForChangedDocuments(t *testing.T) {
	lost := []domain.LostDocument{{ID: "10000000-0000-4000-8000-000000000001", Snapshot: "1:1:"}}
	for _, tt := range []struct {
		reader domain.EvidenceVisibility
		want   bool
		err    error
	}{
		{reader: newChangeReader(true, nil), want: true},
		{reader: newChangeReader(false, nil)},
		{reader: newChangeReader(false, errors.New("database unavailable")), err: ErrAuthorizationUnavailable},
		{reader: currentChunks{}},
	} {
		wrapped, ok := FailClosedChecks(domain.SubjectEvidence{Visibility: tt.reader}).Visibility.(domain.DocumentChangeReader)
		require.True(t, ok)
		changed, err := wrapped.DocumentsChanged(t.Context(), lost)
		require.ErrorIs(t, err, tt.err)
		require.Equal(t, tt.want, changed)
	}
}
