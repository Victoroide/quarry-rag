package pinecone

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/testutil/pineconetest"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

const transportDocumentID = "0b9f5a6e-8a39-4f42-9c3f-0a3f7b2d9e11"

func transportKeys(n int) []string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("0b9f5a6e8a394f429c3f0a3f7b2d9e11-%04d", i)
	}
	return keys
}

func transportText(i, size int) string {
	prefix := fmt.Sprintf("%04d", i)
	return prefix + strings.Repeat("t", size-len(prefix))
}

// transportRecords stores one chunk per key at its position, with dims values
// and textBytes of text, labeled as the reindex copy path reads them.
func transportRecords(t *testing.T, keys []string, dims, textBytes int) map[string]pineconetest.FetchRecord {
	t.Helper()
	values := make([]float32, dims)
	for i := range values {
		values[i] = 0.01
	}
	records := make(map[string]pineconetest.FetchRecord, len(keys))
	for i, key := range keys {
		md, err := structpb.NewStruct(map[string]any{
			"doc_id": transportDocumentID, "chunk_id": key, "chunk_index": float64(i),
			"text": transportText(i, textBytes), "token_count": float64(10), "doc_type": "reference",
		})
		require.NoError(t, err)
		records[key] = pineconetest.FetchRecord{Values: values, Metadata: md}
	}
	return records
}

func transportClient(t *testing.T, server *pineconetest.FetchServer, dims int) *Client {
	t.Helper()
	return NewClientForIndex(server.Connection(t), &config.Config{
		PineconeMaxAttempts: 5, PineconeTimeout: 10 * time.Second, EmbeddingDimensions: dims, PineconeUpsertBatchSize: 100,
	}, "local")
}

func requestIDs(requests []pineconetest.FetchRequest) [][]string {
	out := make([][]string, len(requests))
	for i, request := range requests {
		out[i] = request.IDs
	}
	return out
}

// requireTransportSplit checks the receive-limit contract of a halved read:
// the refused reply is over the limit and both halves fit.
func requireTransportSplit(t *testing.T, requests []pineconetest.FetchRequest) {
	t.Helper()
	require.Len(t, requests, 3)
	require.Greater(t, requests[0].ReplyBytes, fetchReceiveLimit)
	require.LessOrEqual(t, requests[1].ReplyBytes, fetchReceiveLimit)
	require.LessOrEqual(t, requests[2].ReplyBytes, fetchReceiveLimit)
}

func TestClientFetchSplitsOversizedReplies(t *testing.T) {
	const dims = 3072
	keys := transportKeys(100)
	for _, tc := range []struct {
		name      string
		textBytes int
		want      [][]string
	}{
		{name: "fitting", textBytes: 20000, want: [][]string{keys}},
		{name: "oversized", textBytes: 30000, want: [][]string{keys, keys[:50], keys[50:]}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records := transportRecords(t, keys, dims, tc.textBytes)
			server := pineconetest.NewFetchServer(t, func(id string) (pineconetest.FetchRecord, bool) {
				record, ok := records[id]
				return record, ok
			})
			got, err := transportClient(t, server, dims).Fetch(t.Context(), keys)
			require.NoError(t, err)
			requests := server.Requests()
			require.Equal(t, tc.want, requestIDs(requests))
			if len(tc.want) > 1 {
				requireTransportSplit(t, requests)
			}
			require.Len(t, got, len(keys))
			for i, key := range keys {
				chunk, ok := got[key]
				require.True(t, ok, key)
				require.Equal(t, i, chunk.Index)
				require.Len(t, chunk.Embedding, dims)
				require.Equal(t, transportText(i, tc.textBytes), chunk.Text)
			}
		})
	}

	t.Run("oversized record", func(t *testing.T) {
		pair := keys[:2]
		records := transportRecords(t, pair, dims, 100)
		heavy := records[pair[1]]
		heavy.PadTo = fetchReceiveLimit + 1
		records[pair[1]] = heavy
		server := pineconetest.NewFetchServer(t, func(id string) (pineconetest.FetchRecord, bool) {
			record, ok := records[id]
			return record, ok
		})
		got, err := transportClient(t, server, dims).Fetch(t.Context(), pair)
		require.Nil(t, got)
		require.ErrorIs(t, err, ErrFetchRecordTooLarge)
		require.Equal(t, codes.ResourceExhausted, status.Code(err))
		require.ErrorContains(t, err, fmt.Sprintf("%q", pair[1]))
		require.Equal(t, [][]string{pair, pair[:1], pair[1:]}, requestIDs(server.Requests()))
	})

	t.Run("transient failure is retried", func(t *testing.T) {
		records := transportRecords(t, keys, dims, 2000)
		server := pineconetest.NewFetchServer(t, func(id string) (pineconetest.FetchRecord, bool) {
			record, ok := records[id]
			return record, ok
		})
		server.FailNext(status.Error(codes.Unavailable, "fetch unavailable"))
		got, err := transportClient(t, server, dims).Fetch(t.Context(), keys)
		require.NoError(t, err)
		require.Len(t, got, len(keys))
		require.Equal(t, [][]string{keys, keys}, requestIDs(server.Requests()))
	})
}

func TestClientFetchPresentVectorIDsSplitsOversizedReplies(t *testing.T) {
	const dims = 1024
	keys := transportKeys(1000)
	for _, tc := range []struct {
		name      string
		textBytes int
		present   func(int) bool
		want      [][]string
	}{
		{name: "all present", textBytes: 2000, present: func(int) bool { return true }, want: [][]string{keys, keys[:500], keys[500:]}},
		{name: "every other present", textBytes: 5000, present: func(i int) bool { return i%2 == 0 }, want: [][]string{keys, keys[:500], keys[500:]}},
		{name: "600 present", textBytes: 2000, present: func(i int) bool { return i < 600 }, want: [][]string{keys}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records := transportRecords(t, keys, dims, tc.textBytes)
			var want []string
			for i, key := range keys {
				if tc.present(i) {
					want = append(want, key)
					continue
				}
				delete(records, key)
			}
			server := pineconetest.NewFetchServer(t, func(id string) (pineconetest.FetchRecord, bool) {
				record, ok := records[id]
				return record, ok
			})
			got, err := transportClient(t, server, dims).FetchPresentVectorIDs(t.Context(), "", keys)
			require.NoError(t, err)
			require.Equal(t, want, got)
			requests := server.Requests()
			require.Equal(t, tc.want, requestIDs(requests))
			if len(tc.want) > 1 {
				requireTransportSplit(t, requests)
			}
		})
	}

	t.Run("oversized record is not retried", func(t *testing.T) {
		records := transportRecords(t, keys[:1], dims, 100)
		heavy := records[keys[0]]
		heavy.PadTo = fetchReceiveLimit + 1
		records[keys[0]] = heavy
		server := pineconetest.NewFetchServer(t, func(id string) (pineconetest.FetchRecord, bool) {
			record, ok := records[id]
			return record, ok
		})
		got, err := transportClient(t, server, dims).FetchPresentVectorIDs(t.Context(), "", keys[:1])
		require.Nil(t, got)
		require.ErrorIs(t, err, ErrFetchRecordTooLarge)
		require.Equal(t, [][]string{keys[:1]}, requestIDs(server.Requests()))
	})
}
