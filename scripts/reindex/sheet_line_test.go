package main

import (
	"context"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	"github.com/stretchr/testify/require"
)

func lineOf(chunk int) *domain.SheetLine { return &domain.SheetLine{Text: "2023: Shops", Chunk: chunk} }

func mixedVector(t *testing.T, model, text, line string) []float32 {
	t.Helper()
	vector, err := domain.MixSheetLine(embedWith(model, text), embedWith(model, line))
	require.NoError(t, err)
	return vector
}

func TestStagingMixesTheLineOfTheSheet(t *testing.T) {
	var sent []string
	s := waitStager(embedFunc(func(_ context.Context, text string) ([]float32, error) {
		sent = append(sent, text)
		return embedWith("m", text), nil
	}), 10)
	snap := waitDocument(3)
	snap.Chunks[2].SheetLine = lineOf(1)
	chunks, _, embedded, err := s.vectors(t.Context(), snap)
	require.NoError(t, err)
	require.Equal(t, 3, embedded)
	require.Len(t, sent, 3, "the line needs no request")
	require.Equal(t, embedWith("m", "plain text 1"), chunks[1].Embedding)
	require.Equal(t, mixedVector(t, "m", "plain text 2", "plain text 1"), chunks[2].Embedding)
}

// A vector that is copied holds its line already. One that is missing in the source gets it here.
func TestStagingMixesOnlyComputedVectors(t *testing.T) {
	for name, lost := range map[string]int{"rows": 2, "sheet": 1, "nothing": -1} {
		doc, snap := matchedQuerySnapshot()
		snap.Chunks = append(snap.Chunks[:0:0], snap.Chunks[0], snap.Chunks[0], snap.Chunks[0])
		for i := range snap.Chunks {
			snap.Chunks[i].ID = domain.ChunkID([]string{"c-a", "c-b", "c-c"}[i])
			snap.Chunks[i].Index, snap.Chunks[i].Text = i, []string{"Info", "2023: Shops", "Town: Aach"}[i]
		}
		snap.Chunks[2].SheetLine = lineOf(1)
		stored := sourceChunks(doc, snap.Chunks, "m")
		stored[2].Embedding = mixedVector(t, "m", "Town: Aach", "2023: Shops")
		source, _ := memoryPinecone()
		for i := range stored {
			if i != lost {
				require.NoError(t, source.Upsert(t.Context(), "", stored[i:i+1]))
			}
		}
		s := waitStager(embedFunc(func(_ context.Context, text string) ([]float32, error) { return embedWith("m", text), nil }), 10)
		s.copyFrom = source
		chunks, copied, _, err := s.vectors(t.Context(), &snap)
		require.NoError(t, err)
		require.Equal(t, map[bool]int{true: 3, false: 2}[lost < 0], copied, name)
		for i := range chunks {
			require.Equal(t, stored[i].Embedding, chunks[i].Embedding, "%s, chunk %d", name, i)
		}
	}
}

func TestVerifyMixesTheQueriesWithoutACall(t *testing.T) {
	v, staged := computedVerifier(t, embedFunc(func(_ context.Context, text string) ([]float32, error) {
		return embedWith("m", text), nil
	}), 2)
	corpus := v.corpus.(snapshotCorpus)
	require.Len(t, staged, 2)
	corpus.snapshot.Chunks[1].SheetLine = lineOf(0)
	v.corpus = corpus
	staged[1].Embedding = mixedVector(t, "m", staged[1].Text, staged[0].Text)
	require.NoError(t, v.target.(*pcstore.Client).Upsert(t.Context(), "", staged))
	rep, err := v.run(t.Context())
	require.NoError(t, err)
	require.True(t, rep.Passed, "%v", rep.Failures)
	require.Equal(t, 2, rep.Sample.EmbeddingCalls)

	inputs := []embedInput{{text: staged[0].Text}, {text: staged[1].Text, lineKey: string(staged[0].ID)}, {lineKey: "gone"}}
	vectors := [][]float32{embedWith("m", staged[0].Text), embedWith("m", staged[1].Text), embedWith("m", "x")}
	require.NoError(t, v.mixStagedLines(t.Context(), inputs, vectors))
	require.Equal(t, [][]float32{staged[0].Embedding, staged[1].Embedding, embedWith("m", "x")}, vectors)
}
