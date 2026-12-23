package pinecone

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/pinecone-io/go-pinecone/v5/pinecone"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

type fakeIndexConn struct {
	upsert       func(context.Context, []*pinecone.Vector) (uint32, error)
	query        func(context.Context, *pinecone.QueryByVectorValuesRequest) (*pinecone.QueryVectorsResponse, error)
	filterDelete func(context.Context, *structpb.Struct) error
	deleteIDs    func(context.Context, []string) error
	deleteAll    func(context.Context) error
	fetch        func(context.Context, []string) (*pinecone.FetchVectorsResponse, error)
	list         func(context.Context, *pinecone.ListVectorsRequest) (*pinecone.ListVectorsResponse, error)
	closed       int
}

func (f *fakeIndexConn) FetchVectors(ctx context.Context, ids []string) (*pinecone.FetchVectorsResponse, error) {
	if f.fetch != nil {
		return f.fetch(ctx, ids)
	}
	return &pinecone.FetchVectorsResponse{}, nil
}
func (f *fakeIndexConn) ListVectors(ctx context.Context, req *pinecone.ListVectorsRequest) (*pinecone.ListVectorsResponse, error) {
	if f.list != nil {
		return f.list(ctx, req)
	}
	return &pinecone.ListVectorsResponse{}, nil
}

func (f *fakeIndexConn) UpsertVectors(ctx context.Context, vectors []*pinecone.Vector) (uint32, error) {
	if f.upsert != nil {
		return f.upsert(ctx, vectors)
	}
	if len(vectors) > 1000 {
		return 0, errors.New("too many vectors")
	}
	return uint32(len(vectors)), nil // #nosec G115 -- The batch length is bounded above.
}
func (f *fakeIndexConn) QueryByVectorValues(ctx context.Context, req *pinecone.QueryByVectorValuesRequest) (*pinecone.QueryVectorsResponse, error) {
	if f.query != nil {
		return f.query(ctx, req)
	}
	return &pinecone.QueryVectorsResponse{}, nil
}
func (f *fakeIndexConn) DeleteVectorsByFilter(ctx context.Context, filter *structpb.Struct) error {
	if f.filterDelete != nil {
		return f.filterDelete(ctx, filter)
	}
	return nil
}

func (f *fakeIndexConn) DeleteVectorsByID(ctx context.Context, ids []string) error {
	if f.deleteIDs != nil {
		return f.deleteIDs(ctx, ids)
	}
	return nil
}
func (f *fakeIndexConn) DeleteAllVectorsInNamespace(ctx context.Context) error {
	if f.deleteAll != nil {
		return f.deleteAll(ctx)
	}
	return nil
}
func (f *fakeIndexConn) Close() error { f.closed++; return nil }

func testClient(conn *fakeIndexConn) *Client {
	return &Client{defaultConn: conn, ownershipFilters: ownershipFilters{document: true}, batchSize: 100, timeout: time.Second, maxAttempts: 5, dims: 1024}
}

func testChunks(count, dims, textBytes int) []domain.Chunk {
	chunks := make([]domain.Chunk, count)
	for i := range chunks {
		chunks[i] = domain.Chunk{ID: domain.ChunkID(fmt.Sprintf("chunk-%d", i)), DocumentID: "doc", Index: i, Text: strings.Repeat("x", textBytes), Embedding: make([]float32, dims)}
	}
	return chunks
}

func TestUpsertSplitsByCountAndBytes(t *testing.T) {
	for _, batchSize := range []int{100, 1000} {
		t.Run(fmt.Sprint(batchSize), func(t *testing.T) {
			seen := make(map[string]bool)
			calls := 0
			conn := &fakeIndexConn{upsert: func(_ context.Context, vectors []*pinecone.Vector) (uint32, error) {
				calls++
				if len(vectors) == 0 || len(vectors) > batchSize {
					t.Fatalf("batch has %d vectors, limit %d", len(vectors), batchSize)
				}
				size := 0
				for _, v := range vectors {
					size += 4*len(*v.Values) + len(v.Id) + proto.Size(v.Metadata) + 32
					if seen[v.Id] {
						t.Fatalf("duplicate vector %s", v.Id)
					}
					seen[v.Id] = true
				}
				if size > 1572864 {
					t.Fatalf("batch estimate is %d bytes", size)
				}
				if len(vectors) > 1000 {
					return 0, errors.New("too many vectors")
				}
				return uint32(len(vectors)), nil // #nosec G115 -- The batch length is bounded above.
			}}
			client := testClient(conn)
			client.batchSize = batchSize
			if err := client.Upsert(t.Context(), "", testChunks(950, 1024, 2400)); err != nil {
				t.Fatal(err)
			}
			if len(seen) != 950 || calls < 2 {
				t.Fatalf("received %d vectors in %d batches", len(seen), calls)
			}
		})
	}
}

func TestUpsertRetriesTransientCodes(t *testing.T) {
	for _, code := range []codes.Code{codes.Unavailable, codes.ResourceExhausted, codes.Aborted, codes.Internal, codes.DeadlineExceeded} {
		t.Run(code.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				conn := &fakeIndexConn{upsert: func(ctx context.Context, _ []*pinecone.Vector) (uint32, error) {
					if _, ok := ctx.Deadline(); !ok {
						t.Fatal("missing per-attempt deadline")
					}
					calls++
					if calls < 3 {
						return 0, status.Error(code, "temporary")
					}
					return 1, nil
				}}
				if err := testClient(conn).Upsert(t.Context(), "", testChunks(1, 1024, 10)); err != nil {
					t.Fatal(err)
				}
				if calls != 3 {
					t.Fatalf("got %d attempts", calls)
				}
			})
		})
	}
}

func TestUpsertDoesNotRetryInvalidArgument(t *testing.T) {
	calls := 0
	conn := &fakeIndexConn{upsert: func(context.Context, []*pinecone.Vector) (uint32, error) {
		calls++
		return 0, status.Error(codes.InvalidArgument, "invalid")
	}}
	err := testClient(conn).Upsert(t.Context(), "", testChunks(1, 1024, 10))
	if status.Code(err) != codes.InvalidArgument || calls != 1 {
		t.Fatalf("attempts=%d error=%v", calls, err)
	}
}

func TestRetriesStopWhenContextEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		calls := 0
		client := testClient(&fakeIndexConn{upsert: func(context.Context, []*pinecone.Vector) (uint32, error) {
			calls++
			cancel()
			return 0, status.Error(codes.Unavailable, "temporary")
		}})
		if err := client.Upsert(ctx, "", testChunks(1, 1024, 10)); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected cancellation: %v", err)
		}
		if calls != 1 {
			t.Fatalf("got %d attempts after cancellation", calls)
		}
		if err := client.Upsert(ctx, "", testChunks(1, 1024, 10)); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected cancellation: %v", err)
		}
		if calls != 1 {
			t.Fatal("called transport with canceled context")
		}
	})
}

func TestAttemptTimeoutAndLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		client := testClient(&fakeIndexConn{})
		err := client.do(t.Context(), 3, func(ctx context.Context) error { calls++; <-ctx.Done(); return ctx.Err() })
		if !errors.Is(err, context.DeadlineExceeded) || calls != 3 {
			t.Fatalf("attempts=%d error=%v", calls, err)
		}
	})
}

func TestRecordMetadataAbove40KBIsRejected(t *testing.T) {
	for _, text := range []string{strings.Repeat("x", 40960), strings.Repeat("\x01", 7000)} {
		calls := 0
		client := testClient(&fakeIndexConn{upsert: func(context.Context, []*pinecone.Vector) (uint32, error) { calls++; return 1, nil }})
		chunks := testChunks(2, 1024, 10)
		chunks[1].Text = text
		err := client.Upsert(t.Context(), "", chunks)
		if !errors.Is(err, ErrMetadataTooLarge) || calls != 0 {
			t.Fatalf("attempts=%d error=%v", calls, err)
		}
	}
}

func TestRecordMetadataAt40KBIsAccepted(t *testing.T) {
	md, err := json.Marshal(map[string]any{"doc_id": "doc", "chunk_index": float64(0), "text": "", "token_count": float64(0)})
	if err != nil {
		t.Fatal(err)
	}
	chunks := testChunks(1, 1024, 40960-len(md))
	if err := testClient(&fakeIndexConn{}).Upsert(t.Context(), "", chunks); err != nil {
		t.Fatal(err)
	}
}

func TestChunkFromManifestIncarnationMetadata(t *testing.T) {
	claim, revision := uuid.NewString(), uuid.NewString()
	chunks := testChunks(3, 1024, 0)
	for i := range chunks {
		chunks[i].RevisionID = revision
		chunks[i].VectorIncarnation = claim
		chunks[i].VectorID = domain.FormatRevisionVectorID(chunks[i].DocumentID, revision, chunks[i].Index)
	}
	var encoded []*pinecone.Vector
	var batches int
	client := testClient(&fakeIndexConn{upsert: func(_ context.Context, vectors []*pinecone.Vector) (uint32, error) {
		count := len(vectors)
		if uint64(count) > math.MaxUint32 {
			return 0, fmt.Errorf("batch contains too many vectors: %d", count)
		}
		batches++
		encoded = append(encoded, vectors...)
		return uint32(count), nil
	}})
	client.batchSize = 2
	require.NoError(t, client.Upsert(t.Context(), "", chunks))
	require.Equal(t, 2, batches)
	require.Len(t, encoded, len(chunks))
	for i, vector := range encoded {
		require.Equal(t, claim, vector.Metadata.Fields[domain.VectorIncarnationKey].GetStringValue())
		decoded, ok := chunkFromMetadata(vector.Id, vector.Metadata)
		require.True(t, ok)
		require.Equal(t, chunks[i].ID, decoded.ID)
		require.Equal(t, chunks[i].VectorID, decoded.VectorID)
		require.Equal(t, claim, decoded.VectorIncarnation)
		require.Equal(t, revision, decoded.RevisionID)
	}

	vector := encoded[0]
	for _, bad := range []*structpb.Value{
		structpb.NewStringValue(""), structpb.NewStringValue("not-a-uuid"), structpb.NewStringValue(uuid.Nil.String()),
		structpb.NewStringValue("AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA"), structpb.NewStringValue("urn:uuid:" + claim),
		structpb.NewStringValue(string([]byte{0xff})), structpb.NewBoolValue(true), structpb.NewNumberValue(1),
		structpb.NewNullValue(), structpb.NewListValue(&structpb.ListValue{}), structpb.NewStructValue(&structpb.Struct{}),
	} {
		vector.Metadata.Fields[domain.VectorIncarnationKey] = bad
		_, ok := chunkFromMetadata(vector.Id, vector.Metadata)
		require.False(t, ok, "reject supplied stamp %v", bad)
	}
	delete(vector.Metadata.Fields, domain.VectorIncarnationKey)
	historical, ok := chunkFromMetadata(vector.Id, vector.Metadata)
	require.True(t, ok)
	require.Empty(t, historical.VectorIncarnation)
	require.Equal(t, revision, historical.RevisionID)

	// Even an otherwise valid physical tagged ID cannot carry both identities.
	tagged := hostedHit(t, memberID(0), claim, scopeTenant, "tagged")
	tagged.Vector.Metadata.Fields["revision_id"] = structpb.NewStringValue(revision)
	_, ok = chunkFromMetadata(tagged.Vector.Id, tagged.Vector.Metadata)
	require.False(t, ok)

	last := encoded[len(encoded)-1]
	metadata, err := json.Marshal(last.Metadata.AsMap())
	require.NoError(t, err)
	lastChunk := &chunks[len(chunks)-1]
	lastChunk.Text = strings.Repeat("x", maxMetadataBytes-len(metadata))
	require.NoError(t, client.Upsert(t.Context(), "", chunks))
	require.Equal(t, 4, batches)
	lastChunk.Text += "x"
	require.ErrorIs(t, client.Upsert(t.Context(), "", chunks), ErrMetadataTooLarge)
	require.Equal(t, 4, batches, "an oversized later record prevents every batch")
}

func FuzzManifestIncarnationMetadata(f *testing.F) {
	const claim = "8a54a82c-4e81-43aa-95ea-c7ee1166b0d6"
	for _, seed := range []string{`"` + claim + `"`, `""`, `null`, `true`, `1`, `[]`, `{}`, `"\ud800"`, "invalid JSON"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input string) {
		var parsed any
		if json.Unmarshal([]byte(input), &parsed) != nil {
			return
		}
		stamp, err := structpb.NewValue(parsed)
		if err != nil {
			return
		}
		md := &structpb.Struct{Fields: map[string]*structpb.Value{
			"revision_id": structpb.NewStringValue("revision"), domain.VectorIncarnationKey: stamp,
		}}
		got, ok := chunkFromMetadata("vector", md)
		label, isString := parsed.(string)
		id, parseErr := uuid.Parse(label)
		want := isString && parseErr == nil && id != uuid.Nil && id.String() == label
		require.Equal(t, want, ok)
		if want {
			require.Equal(t, label, got.VectorIncarnation)
		}
	})
}

func TestValidateIndexRejectsDimensionMismatch(t *testing.T) {
	idx := &pinecone.Index{Dimension: new(int32(512)), Metric: pinecone.Cosine, Status: &pinecone.IndexStatus{Ready: true}}
	err := validateIndex(idx, &config.Config{EmbeddingDimensions: 1024})
	require.EqualError(t, err, "pinecone: index shape does not match configuration: index dimension 512 does not match EMBEDDING_DIMENSIONS 1024")
	require.ErrorIs(t, err, ErrIndexShape)
	var dimension *IndexDimensionError
	require.ErrorAs(t, err, &dimension)
	require.Equal(t, 512, dimension.Stored)
}

func TestValidateIndexRejectsMissingDimension(t *testing.T) {
	idx := &pinecone.Index{Metric: pinecone.Cosine, Status: &pinecone.IndexStatus{Ready: true}}
	if err := validateIndex(idx, &config.Config{EmbeddingDimensions: 1024}); err == nil {
		t.Fatal("accepted missing dimension")
	}
}

func TestUpsertPreservesVectorValues(t *testing.T) {
	chunks := testChunks(2, 2, 10)
	chunks[0].Embedding = []float32{0.25, -0.5}
	chunks[1].Embedding = []float32{0.75, 1}
	calls := 0
	conn := &fakeIndexConn{upsert: func(_ context.Context, vectors []*pinecone.Vector) (uint32, error) {
		calls++
		if len(vectors) != 2 {
			t.Fatalf("got %d vectors", len(vectors))
		}
		for i, want := range [][]float32{{0.25, -0.5}, {0.75, 1}} {
			if vectors[i].Values == nil || len(*vectors[i].Values) != 2 {
				t.Fatalf("missing values for vector %d", i)
			}
			for j, value := range want {
				if (*vectors[i].Values)[j] != value {
					t.Fatalf("vector %d value %d: got %v, want %v", i, j, (*vectors[i].Values)[j], value)
				}
			}
		}
		return 2, nil
	}}
	if err := testClient(conn).Upsert(t.Context(), "", chunks); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("upsert called %d times", calls)
	}
}
func TestValidateIndexRejectsNonCosine(t *testing.T) {
	idx := &pinecone.Index{Dimension: new(int32(1024)), Metric: pinecone.Dotproduct, Status: &pinecone.IndexStatus{Ready: true}}
	if err := validateIndex(idx, &config.Config{EmbeddingDimensions: 1024}); err == nil {
		t.Fatal("accepted incompatible metric")
	}
}
func TestValidateIndexReadiness(t *testing.T) {
	idx := &pinecone.Index{Dimension: new(int32(1024)), Metric: pinecone.Cosine}
	cfg := &config.Config{EmbeddingDimensions: 1024}
	if err := validateIndex(idx, cfg); err == nil {
		t.Fatal("accepted missing status")
	}
	idx.Status = &pinecone.IndexStatus{}
	if err := validateIndex(idx, cfg); err == nil {
		t.Fatal("accepted unready index")
	}
	idx.Status.Ready = true
	if err := validateIndex(idx, cfg); err != nil {
		t.Fatal(err)
	}
}

func TestClientReusesDefaultConnection(t *testing.T) {
	conn := &fakeIndexConn{}
	client := testClient(conn)
	dials := 0
	client.dial = func(string) (indexConn, error) { dials++; return &fakeIndexConn{}, nil }
	for range 2 {
		if err := client.Upsert(t.Context(), "", testChunks(1, 1024, 10)); err != nil {
			t.Fatal(err)
		}
		if _, err := client.Query(t.Context(), "", []float32{1}, 1, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := client.QueryAllNamespaces(t.Context(), []float32{1}, 1, ""); err != nil {
			t.Fatal(err)
		}
		if err := client.Delete(t.Context(), "", []string{"id"}); err != nil {
			t.Fatal(err)
		}
	}
	if dials != 0 || conn.closed != 0 {
		t.Fatalf("dials=%d closes=%d", dials, conn.closed)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if conn.closed != 1 {
		t.Fatalf("connection closed %d times", conn.closed)
	}
}

func TestLegacyNamespaceConnectionRemainsOpen(t *testing.T) {
	client := testClient(&fakeIndexConn{})
	var conns []*fakeIndexConn
	client.dial = func(namespace string) (indexConn, error) {
		if namespace != "legacy" {
			t.Fatalf("namespace=%q", namespace)
		}
		conn := &fakeIndexConn{deleteAll: func(context.Context) error { return status.Error(codes.NotFound, "missing") }}
		conns = append(conns, conn)
		return conn, nil
	}
	for range 2 {
		if err := client.DeleteAllVectorsInNamespace(t.Context(), "legacy"); err != nil {
			t.Fatal(err)
		}
	}
	if len(conns) != 2 {
		t.Fatalf("dialed %d connections", len(conns))
	}
	for _, conn := range conns {
		if conn.closed != 0 {
			t.Fatalf("closed %d times", conn.closed)
		}
	}
}

func TestLegacyConnectionRemainsOpenOnError(t *testing.T) {
	conn := &fakeIndexConn{query: func(context.Context, *pinecone.QueryByVectorValuesRequest) (*pinecone.QueryVectorsResponse, error) {
		return nil, status.Error(codes.InvalidArgument, "bad")
	}}
	client := testClient(&fakeIndexConn{})
	client.dial = func(string) (indexConn, error) { return conn, nil }
	if _, err := client.Query(t.Context(), "legacy", []float32{1}, 1, ""); err == nil {
		t.Fatal("expected query failure")
	}
	if conn.closed != 0 {
		t.Fatalf("closed %d times", conn.closed)
	}
}

func TestQueryRetriesAtMostThreeTimes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		client := testClient(&fakeIndexConn{query: func(_ context.Context, req *pinecone.QueryByVectorValuesRequest) (*pinecone.QueryVectorsResponse, error) {
			calls++
			if !req.IncludeMetadata || req.MetadataFilter.GetFields()["doc_type"].GetStringValue() != "report" {
				t.Fatal("query options lost")
			}
			return nil, status.Error(codes.Unavailable, "temporary")
		}})
		if _, err := client.Query(t.Context(), "", []float32{1}, 1, "report"); status.Code(err) != codes.Unavailable || calls != 3 {
			t.Fatalf("attempts=%d error=%v", calls, err)
		}
	})
}

func legacyMatch(id string) *pinecone.ScoredVector {
	return &pinecone.ScoredVector{Vector: &pinecone.Vector{Id: id, Metadata: &structpb.Struct{
		Fields: map[string]*structpb.Value{"doc_id": structpb.NewStringValue("doc")},
	}}}
}

func TestFilterDeleteFallsBackToIDs(t *testing.T) {
	for _, code := range []codes.Code{codes.InvalidArgument, codes.Unimplemented, codes.FailedPrecondition} {
		t.Run(code.String(), func(t *testing.T) {
			calls := 0
			conn := &fakeIndexConn{
				filterDelete: func(context.Context, *structpb.Struct) error { return status.Error(code, "unsupported") },
				query: func(_ context.Context, req *pinecone.QueryByVectorValuesRequest) (*pinecone.QueryVectorsResponse, error) {
					calls++
					require.EqualValues(t, cleanupPageSize, req.TopK)
					require.True(t, req.IncludeMetadata)
					require.False(t, req.IncludeValues)
					require.Equal(t, map[string]any{
						"doc_id":                 map[string]any{"$eq": "doc"},
						domain.VectorRevisionKey: map[string]any{"$exists": false},
						domain.VectorAttemptKey:  map[string]any{"$exists": false},
					}, req.MetadataFilter.AsMap())
					if calls == 1 {
						return &pinecone.QueryVectorsResponse{Matches: []*pinecone.ScoredVector{legacyMatch("first")}}, nil
					}
					return &pinecone.QueryVectorsResponse{}, nil
				},
				deleteIDs: func(_ context.Context, ids []string) error {
					require.Equal(t, []string{"first"}, ids)
					return nil
				},
			}
			c := testClient(conn)
			c.ownershipFilters = ownershipFilters{document: true, revision: true, attempt: true}
			require.NoError(t, c.DeleteByDocID(t.Context(), "doc"))
			require.Equal(t, 2, calls)
		})
	}
}

func TestFilterDeleteFallbackDeletesOnlyNewIDs(t *testing.T) {
	queries := 0
	var deletes [][]string
	conn := &fakeIndexConn{
		query: func(context.Context, *pinecone.QueryByVectorValuesRequest) (*pinecone.QueryVectorsResponse, error) {
			queries++
			switch queries {
			case 1:
				return &pinecone.QueryVectorsResponse{Matches: []*pinecone.ScoredVector{legacyMatch("first")}}, nil
			case 2:
				return &pinecone.QueryVectorsResponse{Matches: []*pinecone.ScoredVector{legacyMatch("first"), legacyMatch("second")}}, nil
			default:
				return &pinecone.QueryVectorsResponse{}, nil
			}
		},
		deleteIDs: func(_ context.Context, ids []string) error {
			deletes = append(deletes, ids)
			return nil
		},
	}
	require.NoError(t, testClient(conn).DeleteByDocID(t.Context(), "doc"))
	require.Equal(t, [][]string{{"first"}, {"second"}}, deletes)
}

func TestDeleteRetriesAndMissingVectors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, missing := range []bool{false, true} {
			calls := 0
			client := testClient(&fakeIndexConn{filterDelete: func(context.Context, *structpb.Struct) error {
				calls++
				if calls == 1 {
					return status.Error(codes.Unavailable, "temporary")
				}
				if missing {
					return status.Error(codes.NotFound, "missing")
				}
				return nil
			}})
			client.ownershipFilters = ownershipFilters{document: true, revision: true, attempt: true}
			if err := client.DeleteByDocID(t.Context(), "doc"); err != nil || calls != 2 {
				t.Fatalf("attempts=%d error=%v", calls, err)
			}
		}
	})
}

func layoutStringList(items ...string) *structpb.Value {
	values := make([]*structpb.Value, len(items))
	for i, item := range items {
		values[i] = structpb.NewStringValue(item)
	}
	return structpb.NewListValue(&structpb.ListValue{Values: values})
}

func layoutMetadataFixture(vectorID string) (*structpb.Struct, domain.Chunk) {
	md := &structpb.Struct{Fields: map[string]*structpb.Value{
		"chunk_id":               structpb.NewStringValue("chunk"),
		"doc_id":                 structpb.NewStringValue("doc"),
		"revision_id":            structpb.NewStringValue("revision"),
		"chunk_index":            structpb.NewNumberValue(3),
		"text":                   structpb.NewStringValue("table content"),
		"token_count":            structpb.NewNumberValue(2),
		"doc_type":               structpb.NewStringValue("report"),
		domain.VectorTenantKey:   structpb.NewStringValue("tenant"),
		domain.LayoutPagesKey:    layoutStringList("5", "2", "5"),
		domain.LayoutTableIDsKey: layoutStringList("p1-t2", "p1-t1", "p1-t2"),
		domain.LayoutRowIDsKey:   layoutStringList("p1-t2-r8", "p1-t2-r7", "p1-t2-r8"),
	}}
	want := domain.Chunk{
		ID: "chunk", VectorID: vectorID, DocumentID: "doc", RevisionID: "revision",
		Index: 3, Text: "table content", TokenCount: 2,
		Metadata: map[string]any{
			"doc_type":               "report",
			domain.VectorTenantKey:   "tenant",
			domain.LayoutPagesKey:    []int{5, 2},
			domain.LayoutTableIDsKey: []string{"p1-t2", "p1-t1"},
			domain.LayoutRowIDsKey:   []string{"p1-t2-r8", "p1-t2-r7"},
		},
	}
	return md, want
}

func TestChunkFromMetadataValidatesWholeLayoutFields(t *testing.T) {
	for _, md := range []*structpb.Struct{nil, {}} {
		got, ok := chunkFromMetadata("vector", md)
		require.True(t, ok)
		require.Equal(t, domain.ChunkID("vector"), got.ID)
		require.Equal(t, "vector", got.VectorID)
		require.Empty(t, got.Metadata)
	}

	md, want := layoutMetadataFixture("vector")
	before := proto.CloneOf(md)
	got, ok := chunkFromMetadata("vector", md)
	require.True(t, ok)
	require.Equal(t, want, got)
	require.True(t, proto.Equal(before, md), "metadata was mutated")

	maxPage := strconv.Itoa(domain.MaxPDFPages)
	md.Fields[domain.LayoutPagesKey] = layoutStringList("1", maxPage, "1")
	want.Metadata[domain.LayoutPagesKey] = []int{1, domain.MaxPDFPages}
	got, ok = chunkFromMetadata("vector", md)
	require.True(t, ok)
	require.Equal(t, want, got)

	maxTable := "p" + maxPage + "-t"
	maxTable += strings.Repeat("9", domain.MaxLayoutProvenanceIDBytes-len(maxTable))
	maxRow := "p" + maxPage + "-t1-r"
	maxRow += strings.Repeat("9", domain.MaxLayoutProvenanceIDBytes-len(maxRow))
	for _, field := range []struct {
		key      string
		valid    string
		boundary string
		want     any
		limit    int
		invalid  []string
	}{
		{domain.LayoutPagesKey, "2", maxPage, []int{domain.MaxPDFPages}, domain.MaxPDFPages,
			[]string{"", "-2", "0", strconv.Itoa(domain.MaxPDFPages + 1), "65536", "18446744073709551616", "02", "+2", " 2", "2 ", "2\n", "0x2", "2e0", "2.0", "٢", "２"}},
		{domain.LayoutTableIDsKey, "p2-t1", maxTable, []string{maxTable}, domain.MaxLayoutProvenanceIDs,
			[]string{"", " ", "p2-t1-r7", "p02-t1", "p2-t01", "p0-t1", "p2-t0", "p" + strconv.Itoa(domain.MaxPDFPages+1) + "-t1", maxTable + "9"}},
		{domain.LayoutRowIDsKey, "p2-t1-r7", maxRow, []string{maxRow}, domain.MaxLayoutProvenanceIDs,
			[]string{"", " ", "p2-t1", "p02-t1-r7", "p2-t01-r7", "p2-t1-r07", "p2-t1-r0", "p" + strconv.Itoa(domain.MaxPDFPages+1) + "-t1-r7", maxRow + "9"}},
	} {
		t.Run(field.key, func(t *testing.T) {
			check := func(t *testing.T, value *structpb.Value, present bool, expected any) {
				t.Helper()
				md, want := layoutMetadataFixture("vector")
				delete(want.Metadata, field.key)
				if expected != nil {
					want.Metadata[field.key] = expected
				}
				if present {
					md.Fields[field.key] = value
				} else {
					delete(md.Fields, field.key)
				}
				got, ok := chunkFromMetadata("vector", md)
				require.True(t, ok)
				require.Equal(t, want, got)
			}
			t.Run("absent", func(t *testing.T) { check(t, nil, false, nil) })
			for name, value := range map[string]*structpb.Value{
				"nil_value": nil, "unset_kind": {}, "nil_list": structpb.NewListValue(nil),
				"nil_list_wrapper": {Kind: (*structpb.Value_ListValue)(nil)},
				"empty_list":       layoutStringList(), "scalar": structpb.NewStringValue(field.valid),
			} {
				t.Run(name, func(t *testing.T) { check(t, value, true, nil) })
			}
			for name, bad := range map[string]*structpb.Value{
				"number": structpb.NewNumberValue(12), "bool": structpb.NewBoolValue(false),
				"null": structpb.NewNullValue(), "object": structpb.NewStructValue(&structpb.Struct{}),
				"nested_list": layoutStringList(field.valid), "nil_item": nil, "unset_item": {},
				"nil_string_wrapper": {Kind: (*structpb.Value_StringValue)(nil)},
			} {
				for position := range 3 {
					t.Run(fmt.Sprintf("%s_at_%d", name, position), func(t *testing.T) {
						list := layoutStringList(field.valid, field.valid, field.valid)
						list.GetListValue().Values[position] = bad
						check(t, list, true, nil)
					})
				}
			}
			for _, bad := range field.invalid {
				t.Run(fmt.Sprintf("malformed_%q", bad), func(t *testing.T) {
					check(t, layoutStringList(field.valid, bad), true, nil)
				})
			}
			t.Run("length_limits", func(t *testing.T) {
				item := structpb.NewStringValue(field.boundary)
				values := make([]*structpb.Value, field.limit+1)
				for i := range values {
					values[i] = item
				}
				check(t, structpb.NewListValue(&structpb.ListValue{Values: values[:field.limit]}), true, field.want)
				check(t, structpb.NewListValue(&structpb.ListValue{Values: values}), true, nil)
			})
		})
	}
}

func layoutResponseFixtures() ([]*pinecone.Vector, []domain.Chunk) {
	records := []struct {
		omit string
		bad  *structpb.Value
	}{
		{domain.LayoutPagesKey, structpb.NewListValue(&structpb.ListValue{
			Values: []*structpb.Value{structpb.NewStringValue("2"), structpb.NewBoolValue(false)},
		})},
		{domain.LayoutTableIDsKey, structpb.NewListValue(&structpb.ListValue{
			Values: []*structpb.Value{structpb.NewStringValue("p2-t1"), structpb.NewNumberValue(12)},
		})},
		{domain.LayoutRowIDsKey, layoutStringList("p2-t1-r7", "")},
		{},
	}
	vectors := make([]*pinecone.Vector, 0, len(records))
	chunks := make([]domain.Chunk, 0, len(records))
	for i, record := range records {
		id := fmt.Sprintf("vector-%d", i)
		md, chunk := layoutMetadataFixture(id)
		if record.omit != "" {
			md.Fields[record.omit] = record.bad
			delete(chunk.Metadata, record.omit)
		}
		values := []float32{float32(i), 1}
		vectors = append(vectors, &pinecone.Vector{Id: id, Metadata: md, Values: &values})
		chunks = append(chunks, chunk)
	}
	return vectors, chunks
}

func TestPineconeQueryOmitsMalformedLayoutFields(t *testing.T) {
	const namespace = "scoped"
	vectors, chunks := layoutResponseFixtures()
	matches := make([]*pinecone.ScoredVector, 0, len(vectors))
	want := make([]domain.ScoredChunk, 0, len(vectors))
	for i, vector := range vectors {
		score := 1 - float32(i)/8
		matches = append(matches, &pinecone.ScoredVector{Vector: vector, Score: score})
		want = append(want, domain.ScoredChunk{Chunk: chunks[i], Score: float64(score), Namespace: namespace})
	}
	conn := &fakeIndexConn{query: func(_ context.Context, req *pinecone.QueryByVectorValuesRequest) (*pinecone.QueryVectorsResponse, error) {
		if !req.IncludeMetadata {
			return nil, errors.New("metadata missing from request")
		}
		return &pinecone.QueryVectorsResponse{Matches: matches}, nil
	}}
	client := testClient(conn)
	client.dial = func(ns string) (indexConn, error) {
		if ns != namespace {
			return nil, fmt.Errorf("unexpected namespace %q", ns)
		}
		return conn, nil
	}
	for i := range 8 {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			got, err := client.Query(t.Context(), namespace, []float32{1, 2}, len(want), "")
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
}

func FuzzChunkFromMetadataLayoutLists(f *testing.F) {
	f.Add(uint8(0), []byte(""))
	f.Add(uint8(0), []byte("s18446744073709551616"))
	f.Add(uint8(0), []byte("s5\x00s2\x00s5"))
	f.Add(uint8(1), []byte("sp1-t2\x00sp1-t1\x00sp1-t2"))
	f.Add(uint8(2), []byte("sp1-t2-r8\x00sp1-t2-r7\x00sp1-t2-r8"))
	f.Add(uint8(0), []byte(strings.Repeat("s2\x00", 48)+"b"))
	f.Add(uint8(1), []byte("sp2-t1\x00n\x00b\x00z\x00o\x00l\x00i\x00u"))

	keys := []string{domain.LayoutPagesKey, domain.LayoutTableIDsKey, domain.LayoutRowIDsKey}
	f.Fuzz(func(t *testing.T, field uint8, input []byte) {
		key := keys[int(field)%len(keys)]
		md, want := layoutMetadataFixture("vector")
		delete(want.Metadata, key)
		parts := bytes.SplitN(input[:min(len(input), 4096)], []byte{0}, 64)
		values := make([]*structpb.Value, 0, len(parts))
		stringsInList := make([]string, 0, len(parts))
		if len(input) > 0 {
			for _, part := range parts {
				if len(part) == 0 {
					values = append(values, nil)
					continue
				}
				var value *structpb.Value
				switch part[0] {
				case 'n':
					value = structpb.NewNumberValue(2)
				case 'b':
					value = structpb.NewBoolValue(false)
				case 'z':
					value = structpb.NewNullValue()
				case 'o':
					value = structpb.NewStructValue(&structpb.Struct{})
				case 'l':
					value = layoutStringList(string(part[1:]))
				case 'i':
					value = nil
				case 'u':
					value = &structpb.Value{}
				default:
					item := string(part[1:])
					value = structpb.NewStringValue(item)
					stringsInList = append(stringsInList, item)
				}
				values = append(values, value)
			}
		}
		md.Fields[key] = structpb.NewListValue(&structpb.ListValue{Values: values})
		if len(values) == len(stringsInList) {
			switch key {
			case domain.LayoutPagesKey:
				var pages []int
				for _, item := range stringsInList {
					page, err := strconv.Atoi(item)
					if err != nil || strconv.Itoa(page) != item {
						pages = nil
						break
					}
					pages = append(pages, page)
				}
				if valid, err := domain.ValidateLayoutPages(pages); err == nil && len(valid) > 0 {
					want.Metadata[key] = valid
				}
			case domain.LayoutTableIDsKey:
				if valid, err := domain.ValidateLayoutTableIDs(stringsInList); err == nil && len(valid) > 0 {
					want.Metadata[key] = valid
				}
			case domain.LayoutRowIDsKey:
				if valid, err := domain.ValidateLayoutRowIDs(stringsInList); err == nil && len(valid) > 0 {
					want.Metadata[key] = valid
				}
			}
		}
		before := proto.CloneOf(md)
		got, ok := chunkFromMetadata("vector", md)
		require.True(t, ok)
		require.Equal(t, want, got)
		require.True(t, proto.Equal(before, proto.CloneOf(md)), "metadata was mutated")
	})
}

func TestRoundTripsLayoutProvenanceMetadata(t *testing.T) {
	var stored []*pinecone.Vector
	conn := &fakeIndexConn{
		upsert: func(_ context.Context, vectors []*pinecone.Vector) (uint32, error) {
			stored = vectors
			return 1, nil
		},
		query: func(context.Context, *pinecone.QueryByVectorValuesRequest) (*pinecone.QueryVectorsResponse, error) {
			return &pinecone.QueryVectorsResponse{
				Matches: []*pinecone.ScoredVector{{Vector: stored[0], Score: 0.9}},
			}, nil
		},
		fetch: func(_ context.Context, ids []string) (*pinecone.FetchVectorsResponse, error) {
			out := make(map[string]*pinecone.Vector, len(ids))
			for _, id := range ids {
				for _, v := range stored {
					if v.Id == id {
						out[id] = v
					}
				}
			}
			return &pinecone.FetchVectorsResponse{Vectors: out}, nil
		},
	}
	client := testClient(conn)
	err := client.Upsert(t.Context(), "", []domain.Chunk{{
		ID:         "c1",
		DocumentID: "doc-1",
		Text:       "Header: Val",
		Embedding:  []float32{1},
		Metadata: map[string]any{
			"doc_type":  "report",
			"pages":     []int{2, 5},
			"table_ids": []string{"p2-t1"},
			"row_ids":   []string{"p2-t1-r3"},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	require.Len(t, stored, 1)
	for key, field := range stored[0].Metadata.Fields {
		lv := field.GetListValue()
		if lv == nil {
			continue
		}
		for i, elem := range lv.GetValues() {
			_, isString := elem.GetKind().(*structpb.Value_StringValue)
			require.Truef(t, isString, "metadata list field %q[%d] must be a StringValue, got %T", key, i, elem.GetKind())
		}
	}
	var gotStoredPages []string
	for _, elem := range stored[0].Metadata.Fields["pages"].GetListValue().GetValues() {
		gotStoredPages = append(gotStoredPages, elem.GetStringValue())
	}
	require.Equal(t, []string{"2", "5"}, gotStoredPages)

	assertProvenance := func(md map[string]any) {
		t.Helper()
		pages, ok := md["pages"].([]int)
		if !ok || len(pages) != 2 || pages[0] != 2 || pages[1] != 5 {
			t.Fatalf("unexpected pages metadata: %#v", md["pages"])
		}
		tids, ok := md["table_ids"].([]string)
		if !ok || len(tids) != 1 || tids[0] != "p2-t1" {
			t.Fatalf("unexpected table_ids metadata: %#v", md["table_ids"])
		}
		rids, ok := md["row_ids"].([]string)
		if !ok || len(rids) != 1 || rids[0] != "p2-t1-r3" {
			t.Fatalf("unexpected row_ids metadata: %#v", md["row_ids"])
		}
	}

	got, err := client.Query(t.Context(), "", []float32{1}, 1, "")
	if err != nil || len(got) != 1 {
		t.Fatalf("query failed: %v, len=%d", err, len(got))
	}
	assertProvenance(got[0].Chunk.Metadata)

	fetched, err := client.Fetch(t.Context(), []string{"c1"})
	require.NoError(t, err)
	require.Contains(t, fetched, "c1")
	assertProvenance(fetched["c1"].Metadata)

	// Two malformed fields are omitted independently of the valid row IDs.
	malformed := &pinecone.Vector{
		Id:     "c2",
		Values: &[]float32{1},
		Metadata: &structpb.Struct{Fields: map[string]*structpb.Value{
			"doc_id": structpb.NewStringValue("doc-1"),
			"pages": structpb.NewListValue(&structpb.ListValue{Values: []*structpb.Value{
				structpb.NewStringValue("1"),
				structpb.NewStringValue("not-a-page"),
				structpb.NewNumberValue(3),
				structpb.NewStringValue("4"),
			}}),
			"table_ids": structpb.NewListValue(&structpb.ListValue{Values: []*structpb.Value{
				structpb.NewStringValue(""),
				structpb.NewStringValue("p1-t1"),
			}}),
			"row_ids": layoutStringList("p1-t1-r2"),
		}},
	}
	matches := matchesToScoredChunks([]*pinecone.ScoredVector{{Vector: malformed}}, "")
	require.Len(t, matches, 1)
	wantMalformed := map[string]any{domain.LayoutRowIDsKey: []string{"p1-t1-r2"}}
	require.Equal(t, wantMalformed, matches[0].Chunk.Metadata)

	stored = append(stored, malformed)
	fetchedMalformed, err := client.Fetch(t.Context(), []string{"c2"})
	require.NoError(t, err)
	require.Equal(t, wantMalformed, fetchedMalformed["c2"].Metadata)
}

func TestRevisionedUpsertAndMatchRestoration(t *testing.T) {
	var sent []*pinecone.Vector
	conn := &fakeIndexConn{
		upsert: func(_ context.Context, vectors []*pinecone.Vector) (uint32, error) {
			sent = append(sent, vectors...)
			return uint32(len(vectors)), nil // #nosec G115 -- test batch length is small.
		},
		query: func(context.Context, *pinecone.QueryByVectorValuesRequest) (*pinecone.QueryVectorsResponse, error) {
			matches := make([]*pinecone.ScoredVector, 0, len(sent))
			for _, v := range sent {
				matches = append(matches, &pinecone.ScoredVector{Vector: v, Score: 0.9})
			}
			return &pinecone.QueryVectorsResponse{Matches: matches}, nil
		},
	}
	client := testClient(conn)
	chunks := []domain.Chunk{{
		ID: "public-chunk-id", DocumentID: "doc-1", Index: 0, Text: "body",
		Embedding: []float32{1, 0}, RevisionID: "rev-1", VectorID: "doc-1#rev-1#0",
	}}
	if err := client.Upsert(t.Context(), "", chunks); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 || sent[0].Id != "doc-1#rev-1#0" {
		t.Fatalf("unexpected upserted vector ID: %+v", sent)
	}
	fields := sent[0].Metadata.GetFields()
	if fields["revision_id"].GetStringValue() != "rev-1" || fields["chunk_id"].GetStringValue() != "public-chunk-id" {
		t.Fatalf("missing revision metadata: %+v", fields)
	}
	results, err := client.Query(t.Context(), "", []float32{1, 0}, 5, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Chunk.ID != "public-chunk-id" || results[0].Chunk.RevisionID != "rev-1" || results[0].Chunk.VectorID != "doc-1#rev-1#0" {
		t.Fatalf("unexpected restored chunk: %+v", results)
	}
}

func TestQueryFilteredKeepsBothRevisionsOfSamePublicChunk(t *testing.T) {
	staleMD, err := structpb.NewStruct(map[string]any{"doc_id": "doc-1", "chunk_id": "public-1", "revision_id": "rev-1", "text": "old"})
	if err != nil {
		t.Fatal(err)
	}
	activeMD, err := structpb.NewStruct(map[string]any{"doc_id": "doc-1", "chunk_id": "public-1", "revision_id": "rev-2", "text": "new"})
	if err != nil {
		t.Fatal(err)
	}
	conn := &fakeIndexConn{
		query: func(context.Context, *pinecone.QueryByVectorValuesRequest) (*pinecone.QueryVectorsResponse, error) {
			return &pinecone.QueryVectorsResponse{Matches: []*pinecone.ScoredVector{
				{Vector: &pinecone.Vector{Id: "doc-1#rev-1#0", Metadata: staleMD}, Score: 0.99},
				{Vector: &pinecone.Vector{Id: "doc-1#rev-2#0", Metadata: activeMD}, Score: 0.90},
			}}, nil
		},
	}
	got, err := testClient(conn).QueryFiltered(t.Context(), []float32{1, 0}, 5, domain.VectorFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("expected both revisions before visibility check, got %d", len(got))
	}
}

func TestDeleteByRevisionAndPresenceChecks(t *testing.T) {
	var deleted [][]string
	var usedFilter bool
	conn := &fakeIndexConn{
		filterDelete: func(_ context.Context, filter *structpb.Struct) error {
			usedFilter = true
			if filter.GetFields()["revision_id"].GetStructValue().GetFields()["$eq"].GetStringValue() != "rev-1" {
				t.Fatalf("unexpected filter: %v", filter)
			}
			return status.Error(codes.Unimplemented, "filter delete unsupported")
		},
		list: func(_ context.Context, req *pinecone.ListVectorsRequest) (*pinecone.ListVectorsResponse, error) {
			if req.Prefix == nil || *req.Prefix != "doc-1#rev-1#" {
				return nil, status.Error(codes.InvalidArgument, "list is not supported on pod-based indexes")
			}
			id := "doc-1#rev-1#0"
			return &pinecone.ListVectorsResponse{VectorIds: []*string{&id}}, nil
		},
		deleteIDs: func(_ context.Context, ids []string) error {
			deleted = append(deleted, ids)
			return nil
		},
		fetch: func(_ context.Context, ids []string) (*pinecone.FetchVectorsResponse, error) {
			return &pinecone.FetchVectorsResponse{Vectors: map[string]*pinecone.Vector{
				ids[0]: {Id: ids[0]},
			}}, nil
		},
	}
	client := testClient(conn)
	if err := client.DeleteByManifestRevision(t.Context(), "doc-1", "rev-1", nil); err != nil {
		t.Fatal(err)
	}
	if !usedFilter || len(deleted) != 1 || deleted[0][0] != "doc-1#rev-1#0" {
		t.Fatalf("unexpected revision delete fallback: filter=%v deleted=%v", usedFilter, deleted)
	}
	// Pod-style unsupported list must report supported=false without error.
	_, _, supported, err := client.ListPrefixVectorIDs(t.Context(), "", "other#", 10, "")
	if err != nil || supported {
		t.Fatalf("expected unsupported list, supported=%v err=%v", supported, err)
	}
	present, err := client.FetchPresentVectorIDs(t.Context(), "", []string{"doc-1#rev-1#0", "doc-1#rev-1#1"})
	if err != nil || len(present) != 1 || present[0] != "doc-1#rev-1#0" {
		t.Fatalf("unexpected present IDs: %v err=%v", present, err)
	}
}

func TestWriterDeleteTracksPineconeRetriesAndBatches(t *testing.T) {
	t.Run("failed dispatch mark gives zero sends", func(t *testing.T) {
		calls := 0
		adapter := testClient(&fakeIndexConn{deleteIDs: func(context.Context, []string) error {
			calls++
			return nil
		}})
		markErr := errors.New("mark failed")
		ctx := domain.WithExternalWriterDispatch(t.Context(), func(context.Context, domain.ExternalWriterTarget, domain.ExternalWriterAttempt) error {
			return markErr
		})
		require.ErrorIs(t, adapter.Delete(ctx, "", []string{"v1"}), markErr)
		require.Zero(t, calls)
	})

	t.Run("retries batches and settlement classification", func(t *testing.T) {
		var replies []domain.ExternalWriterOutcome
		calls := 0
		adapter := testClient(&fakeIndexConn{deleteIDs: func(_ context.Context, ids []string) error {
			calls++
			if calls == 1 {
				return status.Error(codes.Unavailable, "provider reply unavailable")
			}
			if len(ids) == 1 {
				return status.Error(codes.PermissionDenied, "provider rejected batch")
			}
			return nil
		}})
		ctx := domain.WithExternalWriterDispatch(t.Context(), func(ctx context.Context, _ domain.ExternalWriterTarget, attempt domain.ExternalWriterAttempt) error {
			reply, err := attempt(ctx)
			replies = append(replies, reply.Outcome)
			require.False(t, reply.HasLSN, "the SDK exposes no request sequence number")
			return err
		})
		err := adapter.Delete(ctx, "", make([]string, 1001))
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		require.Equal(t, 3, calls)
		require.Equal(t, []domain.ExternalWriterOutcome{
			domain.ExternalWriterUnconfirmed, domain.ExternalWriterAcknowledged, domain.ExternalWriterRejected,
		}, replies, "each retry and each fragment is its own attempt")
	})

	t.Run("acknowledged delete carries no sequence number", func(t *testing.T) {
		var replies []domain.ExternalWriterReply
		adapter := testClient(&fakeIndexConn{deleteIDs: func(context.Context, []string) error { return nil }})
		ctx := domain.WithExternalWriterDispatch(t.Context(), func(ctx context.Context, _ domain.ExternalWriterTarget, attempt domain.ExternalWriterAttempt) error {
			reply, err := attempt(ctx)
			replies = append(replies, reply)
			return err
		})
		require.NoError(t, adapter.Delete(ctx, "", []string{"v1"}))
		require.Equal(t, []domain.ExternalWriterReply{{Outcome: domain.ExternalWriterAcknowledged}}, replies)
	})

	t.Run("definite rejection settles", func(t *testing.T) {
		var replies []domain.ExternalWriterOutcome
		adapter := testClient(&fakeIndexConn{deleteIDs: func(context.Context, []string) error {
			return status.Error(codes.InvalidArgument, "rejected before mutation")
		}})
		ctx := domain.WithExternalWriterDispatch(t.Context(), func(ctx context.Context, _ domain.ExternalWriterTarget, attempt domain.ExternalWriterAttempt) error {
			reply, err := attempt(ctx)
			replies = append(replies, reply.Outcome)
			return err
		})
		require.Equal(t, codes.InvalidArgument, status.Code(adapter.Delete(ctx, "", []string{"v1"})))
		require.Equal(t, []domain.ExternalWriterOutcome{domain.ExternalWriterRejected}, replies)
	})
}

// TestWriterAttemptsRecordFragments checks that every 1,000-ID fragment is its
// own journaled attempt, in the namespace the delete targeted.
func TestWriterAttemptsRecordFragments(t *testing.T) {
	for _, namespace := range []string{"", "tenant-a"} {
		conn := &fakeIndexConn{deleteIDs: func(context.Context, []string) error { return nil }}
		adapter := testClient(conn)
		adapter.dial = func(string) (indexConn, error) { return conn, nil }
		var targets []domain.ExternalWriterTarget
		ctx := domain.WithExternalWriterDispatch(t.Context(), func(ctx context.Context, target domain.ExternalWriterTarget, attempt domain.ExternalWriterAttempt) error {
			targets = append(targets, target)
			_, err := attempt(ctx)
			return err
		})
		require.NoError(t, adapter.Delete(ctx, namespace, make([]string, 2500)))
		want := namespace
		if want == "" {
			want = "__default__"
		}
		require.Equal(t, []domain.ExternalWriterTarget{
			{Provider: domain.ExternalWriterProviderPinecone, Namespace: want},
			{Provider: domain.ExternalWriterProviderPinecone, Namespace: want},
			{Provider: domain.ExternalWriterProviderPinecone, Namespace: want},
		}, targets, "namespace %q", namespace)
	}
}
