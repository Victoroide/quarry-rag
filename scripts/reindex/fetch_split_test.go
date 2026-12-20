package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pineconetest"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

const oversizedSourceDocument = "0b9f5a6e-8a39-4f42-9c3f-0a3f7b2d9e11"

// oversizedSource serves one document of chunks chunks, each with dims values
// and textBytes of text, from a source index over gRPC with the client's
// default receive limit.
func oversizedSource(t *testing.T, chunks, dims, textBytes int) (*pineconetest.FetchServer, *pcstore.Client, *pgstore.DocumentSnapshot) {
	t.Helper()
	undashed := strings.ReplaceAll(oversizedSourceDocument, "-", "")
	values := make([]float32, dims)
	for i := range values {
		values[i] = 0.01
	}
	snap := &pgstore.DocumentSnapshot{DocumentRevision: pgstore.DocumentRevision{
		ID: oversizedSourceDocument, Incarnation: oversizedSourceDocument, DocType: "reference",
	}}
	records := make(map[string]pineconetest.FetchRecord, chunks)
	for i := range chunks {
		id := fmt.Sprintf("%s-%04d", undashed, i)
		text := fmt.Sprintf("%04d", i) + strings.Repeat("t", textBytes-4)
		snap.Chunks = append(snap.Chunks, domain.Chunk{ID: domain.ChunkID(id), DocumentID: oversizedSourceDocument, Index: i, Text: text, TokenCount: 10})
		md, err := structpb.NewStruct(map[string]any{
			"doc_id": oversizedSourceDocument, "chunk_id": id, "chunk_index": float64(i),
			"text": text, "token_count": float64(10), "doc_type": "reference",
		})
		require.NoError(t, err)
		records[id] = pineconetest.FetchRecord{Values: values, Metadata: md}
	}
	server := pineconetest.NewFetchServer(t, func(id string) (pineconetest.FetchRecord, bool) {
		record, ok := records[id]
		return record, ok
	})
	client := pcstore.NewClientForIndex(server.Connection(t), &config.Config{
		PineconeMaxAttempts: 5, PineconeTimeout: 10 * time.Second, EmbeddingDimensions: dims, PineconeUpsertBatchSize: 100,
	}, "local")
	return server, client, snap
}

func fetchRequestIDs(server *pineconetest.FetchServer) [][]string {
	var out [][]string
	for _, request := range server.Requests() {
		out = append(out, request.IDs)
	}
	return out
}

func TestOversizedSourceReplyIsCopied(t *testing.T) {
	const dims = 3072
	for _, budget := range []int{1000, 0} {
		t.Run(fmt.Sprintf("budget %d", budget), func(t *testing.T) {
			server, client, snap := oversizedSource(t, 100, dims, 30000)
			embedder := &countingEmbedder{model: "target"}
			s := &stager{
				profile: domain.EmbeddingProfile{Dimensions: dims}, opts: options{MaxEmbedCalls: budget},
				copyFrom: pineconeStore{client}, copyFromTagged: true, taggedTarget: true, embed: embedder,
			}
			chunks, copied, embedded, err := s.vectors(t.Context(), snap)
			require.NoError(t, err)
			require.Equal(t, 100, copied)
			require.Zero(t, embedded)
			require.Zero(t, embedder.calls.Load())
			require.Len(t, chunks, 100)
			for _, chunk := range chunks {
				require.Len(t, chunk.Embedding, dims)
			}
			keys := make([]string, len(snap.Chunks))
			for i, chunk := range snap.Chunks {
				keys[i] = string(chunk.ID)
			}
			require.Equal(t, [][]string{keys, keys[:50], keys[50:]}, fetchRequestIDs(server))
		})
	}
}

// failingSource fails every read with err.
type failingSource struct {
	vectorReader
	err   error
	reads int
}

func (s *failingSource) Fetch(context.Context, []string) (map[string]domain.Chunk, error) {
	s.reads++
	return nil, s.err
}

func TestOversizedSourceRecordStopsStaging(t *testing.T) {
	const id = "0b9f5a6e8a394f429c3f0a3f7b2d9e11-0000"
	sizeStatus := status.Error(codes.ResourceExhausted, "grpc: received message larger than max (4194305 vs. 4194304)")
	tooLarge := fmt.Errorf("pinecone: fetch 1 vectors: %w", fmt.Errorf("%w: record %q: %w", pcstore.ErrFetchRecordTooLarge, id, sizeStatus))
	unavailable := errors.New("source read unavailable")
	snap := &pgstore.DocumentSnapshot{
		DocumentRevision: pgstore.DocumentRevision{ID: oversizedSourceDocument, Incarnation: oversizedSourceDocument, DocType: "reference"},
		Chunks:           []domain.Chunk{{ID: domain.ChunkID(id), DocumentID: oversizedSourceDocument, Text: "text", TokenCount: 1}},
	}
	stage := func(source *failingSource, embedder *countingEmbedder) (int, int, error) {
		s := &stager{
			profile: domain.EmbeddingProfile{Dimensions: testDims}, opts: options{MaxEmbedCalls: 1000},
			copyFrom: source, copyFromTagged: true, taggedTarget: true, embed: embedder,
		}
		_, copied, embedded, err := s.vectors(t.Context(), snap)
		return copied, embedded, err
	}

	t.Run("oversized record", func(t *testing.T) {
		embedder := &countingEmbedder{model: "target"}
		source := &failingSource{err: tooLarge}
		copied, embedded, err := stage(source, embedder)
		require.ErrorContains(t, err, "read source vectors")
		require.ErrorIs(t, err, pcstore.ErrFetchRecordTooLarge)
		require.Zero(t, copied)
		require.Zero(t, embedded)
		require.Zero(t, embedder.calls.Load())
		require.Equal(t, 1, source.reads)
	})
	t.Run("unavailable source stays soft", func(t *testing.T) {
		embedder := &countingEmbedder{model: "target"}
		_, embedded, err := stage(&failingSource{err: unavailable}, embedder)
		require.NoError(t, err)
		require.Equal(t, 1, embedded)
		require.EqualValues(t, 1, embedder.calls.Load())
	})
	require.True(t, hardSourceError(t.Context(), tooLarge))
	require.False(t, hardSourceError(t.Context(), unavailable))
}

func TestVerificationReadsOversizedReplies(t *testing.T) {
	server, client, snap := oversizedSource(t, 100, 3072, 30000)
	keys := make([]string, len(snap.Chunks))
	for i, chunk := range snap.Chunks {
		keys[i] = string(chunk.ID)
	}
	got, err := fetchAll(t.Context(), pineconeStore{client}, keys)
	require.NoError(t, err)
	require.Len(t, got, 100)
	for i, key := range keys {
		require.Equal(t, i, got[key].Index)
		require.Len(t, got[key].Embedding, 3072)
	}
	require.Equal(t, [][]string{keys, keys[:50], keys[50:]}, fetchRequestIDs(server))
}
