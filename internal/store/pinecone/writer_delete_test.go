package pinecone

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/pinecone-io/go-pinecone/v5/pinecone"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// writerDeleteRequest is one request the HTTP data plane received.
type writerDeleteRequest struct {
	Path string
	Body map[string]any
	IDs  int
}

type writerDeleteServer struct {
	mu       sync.Mutex
	requests []writerDeleteRequest
}

func (s *writerDeleteServer) record(t *testing.T, r *http.Request) writerDeleteRequest {
	t.Helper()
	assert.Equal(t, http.MethodPost, r.Method)
	assert.Equal(t, "2026-07", r.Header.Get("X-Pinecone-Api-Version"))
	assert.Equal(t, "test-key", r.Header.Get("Api-Key"))
	assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
	data, err := io.ReadAll(r.Body)
	assert.NoError(t, err)
	var body map[string]any
	assert.NoError(t, json.Unmarshal(data, &body))
	ids, _ := body["ids"].([]any)
	request := writerDeleteRequest{Path: r.URL.Path, Body: body, IDs: len(ids)}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, request)
	return request
}

func (s *writerDeleteServer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

// writerDeleteClient serves each delete with reply(n, request), where n counts
// requests from zero, and returns a client whose deletes use that server.
func writerDeleteClient(t *testing.T, reply func(w http.ResponseWriter, n int, request writerDeleteRequest)) (*Client, *writerDeleteServer) {
	t.Helper()
	recorded := new(writerDeleteServer)
	var served atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := recorded.record(t, r)
		reply(w, int(served.Add(1)-1), request)
	}))
	t.Cleanup(server.Close)
	c := visibilityClient(t, server)
	c.maxAttempts = 3
	return c, recorded
}

type writerAttemptRecord struct {
	Target domain.ExternalWriterTarget
	Reply  domain.ExternalWriterReply
	Err    error
}

// recordWriterAttempts enrolls ctx in a writer operation that records each
// provider attempt and its reply.
func recordWriterAttempts(ctx context.Context, records *[]writerAttemptRecord) context.Context {
	var mu sync.Mutex
	return domain.WithExternalWriterDispatch(ctx, func(ctx context.Context, target domain.ExternalWriterTarget, attempt domain.ExternalWriterAttempt) error {
		reply, err := attempt(ctx)
		mu.Lock()
		defer mu.Unlock()
		*records = append(*records, writerAttemptRecord{Target: target, Reply: reply, Err: err})
		return err
	})
}

func outcomesOf(records []writerAttemptRecord) []domain.ExternalWriterOutcome {
	outcomes := make([]domain.ExternalWriterOutcome, len(records))
	for i, record := range records {
		outcomes[i] = record.Reply.Outcome
	}
	return outcomes
}

func acknowledgeDelete(lsn string) func(http.ResponseWriter, int, writerDeleteRequest) {
	return func(w http.ResponseWriter, _ int, _ writerDeleteRequest) {
		if lsn != "" {
			w.Header().Set("x-pinecone-request-lsn", lsn)
		}
		_, _ = io.WriteString(w, `{}`)
	}
}

func TestWriterDeleteRecordsRequestLSN(t *testing.T) {
	t.Run("ids in batches of 1000", func(t *testing.T) {
		c, server := writerDeleteClient(t, func(w http.ResponseWriter, n int, _ writerDeleteRequest) {
			w.Header().Set("x-pinecone-request-lsn", fmt.Sprint(40+n))
			_, _ = io.WriteString(w, `{}`)
		})
		ids := make([]string, 2500)
		for i := range ids {
			ids[i] = fmt.Sprintf("vector-%d", i)
		}
		var records []writerAttemptRecord
		require.NoError(t, c.Delete(recordWriterAttempts(t.Context(), &records), "", ids))
		require.Len(t, server.requests, 3)
		for i, want := range []int{1000, 1000, 500} {
			request := server.requests[i]
			require.Equal(t, "/vectors/delete", request.Path)
			require.Equal(t, want, request.IDs)
			require.Equal(t, defaultNamespace, request.Body["namespace"])
			require.Equal(t, fmt.Sprintf("vector-%d", i*1000), request.Body["ids"].([]any)[0])
			require.NotContains(t, request.Body, "deleteAll")
			require.NotContains(t, request.Body, "filter")
		}
		require.Len(t, records, 3, "each batch is its own attempt")
		for i, record := range records {
			require.NoError(t, record.Err)
			require.Equal(t, domain.ExternalWriterTarget{Provider: domain.ExternalWriterProviderPinecone, Namespace: defaultNamespace}, record.Target)
			require.Equal(t, domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged, RequestLSN: uint64(40 + i), HasLSN: true}, record.Reply)
		}
	})

	t.Run("delete all", func(t *testing.T) {
		c, server := writerDeleteClient(t, acknowledgeDelete("42"))
		var records []writerAttemptRecord
		require.NoError(t, c.DeleteAllVectorsInNamespace(recordWriterAttempts(t.Context(), &records), "ns"))
		require.Len(t, server.requests, 1)
		require.Equal(t, map[string]any{"deleteAll": true, "namespace": "ns"}, server.requests[0].Body)
		require.Len(t, records, 1)
		require.Equal(t, "ns", records[0].Target.Namespace)
		require.Equal(t, domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged, RequestLSN: 42, HasLSN: true}, records[0].Reply)
	})

	t.Run("manifest revision filter", func(t *testing.T) {
		c, server := writerDeleteClient(t, acknowledgeDelete("43"))
		var records []writerAttemptRecord
		require.NoError(t, c.DeleteByManifestRevision(recordWriterAttempts(t.Context(), &records), "doc-1", "rev-1", nil))
		require.Len(t, server.requests, 1)
		require.Equal(t, map[string]any{
			"namespace": defaultNamespace,
			"filter": map[string]any{
				"doc_id":      map[string]any{"$eq": "doc-1"},
				"revision_id": map[string]any{"$eq": "rev-1"},
			},
		}, server.requests[0].Body)
		require.Len(t, records, 1)
		require.Equal(t, domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged, RequestLSN: 43, HasLSN: true}, records[0].Reply)
	})

	t.Run("document ownership filter", func(t *testing.T) {
		c, server := writerDeleteClient(t, acknowledgeDelete("44"))
		c.defaultConn = &fakeIndexConn{}
		c.dims = 2
		c.ownershipFilters = ownershipFilters{document: true, revision: true, attempt: true}
		var records []writerAttemptRecord
		require.NoError(t, c.DeleteByDocID(recordWriterAttempts(t.Context(), &records), "doc-1"))
		require.Len(t, server.requests, 1)
		require.Equal(t, map[string]any{
			"namespace": defaultNamespace,
			"filter": map[string]any{
				"doc_id":                 map[string]any{"$eq": "doc-1"},
				domain.VectorRevisionKey: map[string]any{"$exists": false},
				domain.VectorAttemptKey:  map[string]any{"$exists": false},
			},
		}, server.requests[0].Body)
		require.Len(t, records, 1)
		require.Equal(t, domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged, RequestLSN: 44, HasLSN: true}, records[0].Reply)
	})
}

func TestWriterDeleteRejectsUnusableLSN(t *testing.T) {
	for _, tt := range []struct {
		name   string
		values []string
		want   domain.ExternalWriterReply
	}{
		{"absent", nil, domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged}},
		{"duplicated", []string{"5", "6"}, domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged}},
		{"not a number", []string{"abc"}, domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged}},
		{"negative", []string{"-1"}, domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged}},
		{"signed", []string{"+5"}, domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged}},
		{"fraction", []string{"4.2"}, domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged}},
		{"overflow", []string{"18446744073709551616"}, domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged}},
		{"zero", []string{"0"}, domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged}},
		{"one", []string{"1"}, domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged, RequestLSN: 1, HasLSN: true}},
		{"maximum", []string{"18446744073709551615"}, domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged, RequestLSN: 18446744073709551615, HasLSN: true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, server := writerDeleteClient(t, func(w http.ResponseWriter, _ int, _ writerDeleteRequest) {
				for _, value := range tt.values {
					w.Header().Add("x-pinecone-request-lsn", value)
				}
				_, _ = io.WriteString(w, `{}`)
			})
			var records []writerAttemptRecord
			require.NoError(t, c.Delete(recordWriterAttempts(t.Context(), &records), "ns", []string{"v1"}))
			require.Equal(t, 1, server.count())
			require.Len(t, records, 1)
			require.Equal(t, tt.want, records[0].Reply)
		})
	}
}

func TestWriterDeleteReplyBodies(t *testing.T) {
	for _, tt := range []struct {
		name, body   string
		acknowledged bool
	}{
		{"empty object", `{}`, true},
		{"unknown fields", `{"x":1}`, true},
		{"empty", ``, false},
		{"array", `[]`, false},
		{"invalid", `{"x":`, false},
		{"over the limit", `{"x":"` + strings.Repeat("a", 64<<10) + `"}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, server := writerDeleteClient(t, func(w http.ResponseWriter, _ int, _ writerDeleteRequest) {
				w.Header().Set("x-pinecone-request-lsn", "7")
				_, _ = io.WriteString(w, tt.body)
			})
			var records []writerAttemptRecord
			err := c.Delete(recordWriterAttempts(t.Context(), &records), "ns", []string{"v1"})
			require.Equal(t, 1, server.count(), "a reply the server sent is never retried")
			require.Len(t, records, 1)
			if tt.acknowledged {
				require.NoError(t, err)
				require.Equal(t, domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged, RequestLSN: 7, HasLSN: true}, records[0].Reply)
				return
			}
			require.Error(t, err)
			require.Equal(t, domain.ExternalWriterReply{Outcome: domain.ExternalWriterUnconfirmed}, records[0].Reply)
		})
	}
}

func TestWriterDeleteStatusOutcomes(t *testing.T) {
	unconfirmed, rejected, acknowledged := domain.ExternalWriterUnconfirmed, domain.ExternalWriterRejected, domain.ExternalWriterAcknowledged
	for _, tt := range []struct {
		name     string
		statuses []int // per request; the last one repeats
		code     codes.Code
		want     []domain.ExternalWriterOutcome
	}{
		{"bad request", []int{http.StatusBadRequest}, codes.InvalidArgument, []domain.ExternalWriterOutcome{rejected}},
		{"unauthorized", []int{http.StatusUnauthorized}, codes.Unauthenticated, []domain.ExternalWriterOutcome{rejected}},
		{"forbidden", []int{http.StatusForbidden}, codes.PermissionDenied, []domain.ExternalWriterOutcome{rejected}},
		{"not found", []int{http.StatusNotFound}, codes.OK, []domain.ExternalWriterOutcome{unconfirmed}},
		{"gone", []int{http.StatusGone}, codes.OK, []domain.ExternalWriterOutcome{unconfirmed}},
		{"moved permanently", []int{http.StatusMovedPermanently}, codes.Unknown, []domain.ExternalWriterOutcome{unconfirmed}},
		{"temporary redirect", []int{http.StatusTemporaryRedirect}, codes.Unknown, []domain.ExternalWriterOutcome{unconfirmed}},
		{"throttled", []int{http.StatusTooManyRequests}, codes.ResourceExhausted, []domain.ExternalWriterOutcome{rejected, rejected, rejected}},
		{"internal error then success", []int{http.StatusInternalServerError, http.StatusOK}, codes.OK, []domain.ExternalWriterOutcome{unconfirmed, acknowledged}},
		{"unavailable then success", []int{http.StatusServiceUnavailable, http.StatusOK}, codes.OK, []domain.ExternalWriterOutcome{unconfirmed, acknowledged}},
		{"not implemented", []int{http.StatusNotImplemented}, codes.Unimplemented, []domain.ExternalWriterOutcome{rejected}},
		{"teapot", []int{http.StatusTeapot}, codes.Unknown, []domain.ExternalWriterOutcome{unconfirmed}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, server := writerDeleteClient(t, func(w http.ResponseWriter, n int, _ writerDeleteRequest) {
				code := tt.statuses[min(n, len(tt.statuses)-1)]
				if code != http.StatusOK {
					w.WriteHeader(code)
					return
				}
				w.Header().Set("x-pinecone-request-lsn", fmt.Sprint(70+n))
				_, _ = io.WriteString(w, `{}`)
			})
			var records []writerAttemptRecord
			err := c.Delete(recordWriterAttempts(t.Context(), &records), "ns", []string{"v1"})
			require.Equal(t, tt.want, outcomesOf(records))
			require.Equal(t, len(tt.want), server.count(), "each request is its own attempt")
			if tt.code == codes.OK {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				require.Equal(t, tt.code, status.Code(err))
			}
			last := records[len(records)-1].Reply
			if last.Outcome == acknowledged {
				require.Equal(t, domain.ExternalWriterReply{Outcome: acknowledged, RequestLSN: uint64(70 + len(records) - 1), HasLSN: true}, last,
					"the retry records its own sequence number")
			} else {
				require.False(t, last.HasLSN)
			}
		})
	}
}

func TestWriterDeleteFilterFallback(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusNotImplemented} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			// The first listing returns one vector under the requested prefix;
			// later listings find it deleted.
			newLister := func() *fakeIndexConn {
				var lists atomic.Int32
				return &fakeIndexConn{
					list: func(_ context.Context, req *pinecone.ListVectorsRequest) (*pinecone.ListVectorsResponse, error) {
						if lists.Add(1) > 1 {
							return &pinecone.ListVectorsResponse{}, nil
						}
						id := *req.Prefix + "0"
						return &pinecone.ListVectorsResponse{VectorIds: []*string{&id}}, nil
					},
					filterDelete: func(context.Context, *structpb.Struct) error {
						t.Error("a journaled filter delete used gRPC")
						return nil
					},
					deleteIDs: func(context.Context, []string) error {
						t.Error("a journaled ID delete used gRPC")
						return nil
					},
				}
			}
			reply := func(w http.ResponseWriter, _ int, request writerDeleteRequest) {
				if _, filtered := request.Body["filter"]; filtered {
					w.WriteHeader(code)
					return
				}
				w.Header().Set("x-pinecone-request-lsn", "9")
				_, _ = io.WriteString(w, `{}`)
			}

			t.Run("manifest revision", func(t *testing.T) {
				c, server := writerDeleteClient(t, reply)
				c.defaultConn = newLister()
				var records []writerAttemptRecord
				require.NoError(t, c.DeleteByManifestRevision(recordWriterAttempts(t.Context(), &records), "doc-1", "rev-1", nil))
				require.Len(t, server.requests, 2)
				require.Contains(t, server.requests[0].Body, "filter")
				require.Equal(t, []any{"doc-1#rev-1#0"}, server.requests[1].Body["ids"])
				require.Equal(t, []domain.ExternalWriterOutcome{domain.ExternalWriterRejected, domain.ExternalWriterAcknowledged}, outcomesOf(records))
				require.True(t, records[1].Reply.HasLSN)
			})

			t.Run("document revision", func(t *testing.T) {
				c, server := writerDeleteClient(t, reply)
				c.defaultConn = newLister()
				c.dims = 2
				c.ownershipFilters = ownershipFilters{document: true, revision: true, attempt: true}
				var records []writerAttemptRecord
				require.NoError(t, c.DeleteByRevision(recordWriterAttempts(t.Context(), &records), "doc-1", "rev-1"))
				require.Len(t, server.requests, 2)
				require.Contains(t, server.requests[0].Body, "filter")
				require.Equal(t, []any{"doc-1/rev-1/0"}, server.requests[1].Body["ids"])
				require.Equal(t, domain.ExternalWriterRejected, records[0].Reply.Outcome)
				require.Equal(t, domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged, RequestLSN: 9, HasLSN: true}, records[1].Reply)
			})
		})
	}
}

func TestWriterDeleteTransportFailures(t *testing.T) {
	t.Run("refused dial is never sent", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Error("a closed listener received a request")
		}))
		c := visibilityClient(t, server)
		c.maxAttempts = 2
		server.Close()
		var records []writerAttemptRecord
		err := c.Delete(recordWriterAttempts(t.Context(), &records), "ns", []string{"v1"})
		require.Equal(t, codes.Unavailable, status.Code(err))
		require.False(t, domain.VectorMutationUncertain(err))
		require.Equal(t, []domain.ExternalWriterOutcome{domain.ExternalWriterRejected, domain.ExternalWriterRejected}, outcomesOf(records))
	})

	t.Run("connection closed without a reply", func(t *testing.T) {
		var received atomic.Int32
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			received.Add(1)
			conn, _, err := http.NewResponseController(w).Hijack()
			if assert.NoError(t, err) {
				_ = conn.Close()
			}
		}))
		t.Cleanup(server.Close)
		c := visibilityClient(t, server)
		c.maxAttempts = 2
		var records []writerAttemptRecord
		err := c.Delete(recordWriterAttempts(t.Context(), &records), "ns", []string{"v1"})
		require.Error(t, err)
		require.ErrorIs(t, err, errDeliveryUncertain)
		require.Equal(t, []domain.ExternalWriterOutcome{domain.ExternalWriterUnconfirmed, domain.ExternalWriterUnconfirmed}, outcomesOf(records))
		require.EqualValues(t, 2, received.Load(), "each retry is its own attempt")
	})

	t.Run("caller canceled before the call", func(t *testing.T) {
		c, server := writerDeleteClient(t, acknowledgeDelete("1"))
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		var records []writerAttemptRecord
		require.ErrorIs(t, c.Delete(recordWriterAttempts(ctx, &records), "ns", []string{"v1"}), context.Canceled)
		require.Empty(t, records)
		require.Zero(t, server.count())
	})

	t.Run("canceled after the attempt was registered", func(t *testing.T) {
		c, server := writerDeleteClient(t, acknowledgeDelete("1"))
		var records []writerAttemptRecord
		ctx := domain.WithExternalWriterDispatch(t.Context(), func(ctx context.Context, target domain.ExternalWriterTarget, attempt domain.ExternalWriterAttempt) error {
			attemptCtx, cancel := context.WithCancel(ctx)
			cancel()
			reply, err := attempt(attemptCtx)
			records = append(records, writerAttemptRecord{Target: target, Reply: reply, Err: err})
			return err
		})
		require.ErrorIs(t, c.Delete(ctx, "ns", []string{"v1"}), context.Canceled)
		require.Zero(t, server.count(), "no request reaches the server")
		require.Equal(t, []domain.ExternalWriterOutcome{domain.ExternalWriterRejected}, outcomesOf(records))
	})

	t.Run("empty filter is refused before any attempt", func(t *testing.T) {
		c, server := writerDeleteClient(t, acknowledgeDelete("1"))
		var records []writerAttemptRecord
		require.ErrorContains(t, c.deleteByFilter(recordWriterAttempts(t.Context(), &records), &structpb.Struct{}), "empty delete filter")
		require.ErrorContains(t, c.deleteByFilter(recordWriterAttempts(t.Context(), &records), nil), "empty delete filter")
		require.Empty(t, records)
		require.Zero(t, server.count())
	})
}

func TestWriterDeleteKeepsGRPCPath(t *testing.T) {
	var httpRequests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		httpRequests.Add(1)
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(server.Close)
	plane := visibilityClient(t, server).visibility

	deleteAll := func(t *testing.T, c *Client, ctx context.Context) {
		t.Helper()
		require.NoError(t, c.Delete(ctx, "", []string{"v1"}))
		require.NoError(t, c.DeleteAllVectorsInNamespace(ctx, ""))
		require.NoError(t, c.DeleteByManifestRevision(ctx, "doc-1", "rev-1", nil))
	}

	t.Run("no writer dispatch", func(t *testing.T) {
		fixture := newGRPCWriteFixture(t)
		fixture.allowWrites(t)
		fixture.driver.client.visibility = plane
		deleteAll(t, fixture.driver.client, t.Context())
		require.EqualValues(t, 3, fixture.received.Load())
		require.Zero(t, httpRequests.Load())
	})

	t.Run("no visibility plane", func(t *testing.T) {
		fixture := newGRPCWriteFixture(t)
		fixture.allowWrites(t)
		var records []writerAttemptRecord
		deleteAll(t, fixture.driver.client, recordWriterAttempts(t.Context(), &records))
		require.EqualValues(t, 3, fixture.received.Load())
		require.Zero(t, httpRequests.Load())
		require.Len(t, records, 3)
		for _, record := range records {
			require.Equal(t, domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged}, record.Reply,
				"the gRPC client exposes no request sequence number")
		}
	})
}

func FuzzWriterDeleteLSN(f *testing.F) {
	for _, seed := range []string{"", "0", "00", "1", "42", "-1", "+1", " 1", "4.2", "abc", "18446744073709551615", "18446744073709551616"} {
		f.Add(seed, false)
	}
	f.Add("7", true)
	f.Fuzz(func(t *testing.T, raw string, duplicated bool) {
		header := http.Header{}
		header.Add("X-Pinecone-Request-Lsn", raw)
		if duplicated {
			header.Add("X-Pinecone-Request-Lsn", raw)
		}
		lsn, ok := writerMutationLSN(header)
		if !ok {
			require.Zero(t, lsn)
		}
		value, parseErr := strconv.ParseUint(raw, 10, 64)
		usable := !duplicated && parseErr == nil && value > 0 && strings.Trim(raw, "0123456789") == ""
		require.Equal(t, usable, ok, "header %q duplicated=%v", raw, duplicated)
		if usable {
			require.Equal(t, value, lsn)
		}
	})
}

// writerDeletePlane is the exported plane of a maintenance command served by
// reply, counting requests from zero.
func writerDeletePlane(t *testing.T, reply func(w http.ResponseWriter, n int, request writerDeleteRequest)) (*WriterDeletePlane, *writerDeleteServer) {
	t.Helper()
	c, server := writerDeleteClient(t, reply)
	return &WriterDeletePlane{plane: c.visibility}, server
}

// writerPlaneDeletes are the two delete forms of the exported plane.
var writerPlaneDeletes = []struct {
	name string
	run  func(context.Context, *WriterDeletePlane) error
}{
	{"by IDs", func(ctx context.Context, p *WriterDeletePlane) error { return p.DeleteIDs(ctx, "ns", []string{"v1"}) }},
	{"namespace", func(ctx context.Context, p *WriterDeletePlane) error { return p.DeleteAll(ctx, "ns") }},
}

func TestNewWriterDeletePlane(t *testing.T) {
	serverless := &pinecone.IndexSpec{Serverless: &pinecone.ServerlessSpec{}}
	plane, err := NewWriterDeletePlane(&pinecone.Index{Host: "index.example", Spec: serverless}, "test-key")
	require.NoError(t, err)
	require.Equal(t, "https://index.example", plane.plane.endpoint.String())
	require.Equal(t, "test-key", plane.plane.apiKey)
	for name, index := range map[string]*pinecone.Index{
		"pod index": {Host: "index.example", Spec: &pinecone.IndexSpec{Pod: &pinecone.PodSpec{}}},
		"no spec":   {Host: "index.example"},
		"no host":   {Spec: serverless},
		"with path": {Host: "index.example/path", Spec: serverless},
	} {
		t.Run(name, func(t *testing.T) {
			plane, err := NewWriterDeletePlane(index, "test-key")
			require.Error(t, err)
			require.Nil(t, plane)
		})
	}
}

func TestWriterDeletePlane(t *testing.T) {
	t.Run("IDs in batches of 1000 record their sequence numbers", func(t *testing.T) {
		p, server := writerDeletePlane(t, func(w http.ResponseWriter, n int, _ writerDeleteRequest) {
			w.Header().Set("x-pinecone-request-lsn", fmt.Sprint(42+n))
			_, _ = io.WriteString(w, `{}`)
		})
		ids := make([]string, 2500)
		for i := range ids {
			ids[i] = fmt.Sprintf("v%d", i)
		}
		var records []writerAttemptRecord
		require.NoError(t, p.DeleteIDs(recordWriterAttempts(t.Context(), &records), "", ids))
		require.Len(t, server.requests, 3)
		for i, size := range []int{1000, 1000, 500} {
			require.Equal(t, "/vectors/delete", server.requests[i].Path)
			require.Equal(t, size, server.requests[i].IDs)
			require.Equal(t, defaultNamespace, server.requests[i].Body["namespace"])
			require.Equal(t, domain.ExternalWriterTarget{Provider: domain.ExternalWriterProviderPinecone, Namespace: defaultNamespace}, records[i].Target)
			require.Equal(t, domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged, RequestLSN: uint64(42 + i), HasLSN: true}, records[i].Reply)
		}
	})

	t.Run("no IDs send nothing", func(t *testing.T) {
		p, server := writerDeletePlane(t, acknowledgeDelete("1"))
		var records []writerAttemptRecord
		require.NoError(t, p.DeleteIDs(recordWriterAttempts(t.Context(), &records), "ns", nil))
		require.Empty(t, records)
		require.Zero(t, server.count())
	})

	t.Run("namespace delete", func(t *testing.T) {
		p, server := writerDeletePlane(t, acknowledgeDelete("9"))
		var records []writerAttemptRecord
		require.NoError(t, p.DeleteAll(recordWriterAttempts(t.Context(), &records), "ns"))
		require.Equal(t, map[string]any{"deleteAll": true, "namespace": "ns"}, server.requests[0].Body)
		require.Len(t, records, 1)
		require.Equal(t, domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged, RequestLSN: 9, HasLSN: true}, records[0].Reply)
	})

	t.Run("a failed batch stops the later batches", func(t *testing.T) {
		p, server := writerDeletePlane(t, func(w http.ResponseWriter, n int, _ writerDeleteRequest) {
			if n == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("x-pinecone-request-lsn", "5")
			_, _ = io.WriteString(w, `{}`)
		})
		var records []writerAttemptRecord
		err := p.DeleteIDs(recordWriterAttempts(t.Context(), &records), "ns", make([]string, 2500))
		require.ErrorIs(t, err, errDeliveryUncertain)
		require.Equal(t, 2, server.count())
		require.Equal(t, []domain.ExternalWriterOutcome{domain.ExternalWriterAcknowledged, domain.ExternalWriterUnconfirmed}, outcomesOf(records))
	})
}

func TestWriterDeletePlaneOutcomes(t *testing.T) {
	unconfirmed, rejected, acknowledged := domain.ExternalWriterUnconfirmed, domain.ExternalWriterRejected, domain.ExternalWriterAcknowledged
	for _, tt := range []struct {
		name    string
		status  int
		headers []string
		body    string
		code    codes.Code // codes.OK means the call succeeds
		want    domain.ExternalWriterReply
	}{
		{"sequence number", http.StatusOK, []string{"3"}, `{}`, codes.OK, domain.ExternalWriterReply{Outcome: acknowledged, RequestLSN: 3, HasLSN: true}},
		{"no sequence number", http.StatusOK, nil, `{}`, codes.OK, domain.ExternalWriterReply{Outcome: acknowledged}},
		{"two sequence numbers", http.StatusOK, []string{"3", "4"}, `{}`, codes.OK, domain.ExternalWriterReply{Outcome: acknowledged}},
		{"zero", http.StatusOK, []string{"0"}, `{}`, codes.OK, domain.ExternalWriterReply{Outcome: acknowledged}},
		{"empty body", http.StatusOK, []string{"3"}, ``, codes.Unknown, domain.ExternalWriterReply{Outcome: unconfirmed}},
		{"bad request", http.StatusBadRequest, nil, ``, codes.InvalidArgument, domain.ExternalWriterReply{Outcome: rejected}},
		{"unauthorized", http.StatusUnauthorized, nil, ``, codes.Unauthenticated, domain.ExternalWriterReply{Outcome: rejected}},
		{"forbidden", http.StatusForbidden, nil, ``, codes.PermissionDenied, domain.ExternalWriterReply{Outcome: rejected}},
		{"not found", http.StatusNotFound, nil, ``, codes.OK, domain.ExternalWriterReply{Outcome: unconfirmed}},
		{"gone", http.StatusGone, nil, ``, codes.OK, domain.ExternalWriterReply{Outcome: unconfirmed}},
		{"redirect", http.StatusTemporaryRedirect, nil, ``, codes.Unknown, domain.ExternalWriterReply{Outcome: unconfirmed}},
		{"throttled", http.StatusTooManyRequests, nil, ``, codes.ResourceExhausted, domain.ExternalWriterReply{Outcome: rejected}},
		{"internal error", http.StatusInternalServerError, nil, ``, codes.Unavailable, domain.ExternalWriterReply{Outcome: unconfirmed}},
		{"unavailable", http.StatusServiceUnavailable, nil, ``, codes.Unavailable, domain.ExternalWriterReply{Outcome: unconfirmed}},
		{"not implemented", http.StatusNotImplemented, nil, ``, codes.Unimplemented, domain.ExternalWriterReply{Outcome: rejected}},
	} {
		for _, form := range writerPlaneDeletes {
			t.Run(tt.name+" "+form.name, func(t *testing.T) {
				p, server := writerDeletePlane(t, func(w http.ResponseWriter, _ int, _ writerDeleteRequest) {
					for _, value := range tt.headers {
						w.Header().Add("x-pinecone-request-lsn", value)
					}
					w.WriteHeader(tt.status)
					_, _ = io.WriteString(w, tt.body)
				})
				var records []writerAttemptRecord
				err := form.run(recordWriterAttempts(t.Context(), &records), p)
				require.Equal(t, 1, server.count(), "every delete is a single attempt")
				require.Len(t, records, 1)
				require.Equal(t, tt.want, records[0].Reply)
				if tt.code == codes.OK {
					require.NoError(t, err)
					return
				}
				require.Error(t, err)
				require.Equal(t, tt.code, status.Code(err))
			})
		}
	}
}

func TestWriterDeletePlaneTransportFailures(t *testing.T) {
	for _, form := range writerPlaneDeletes {
		t.Run("refused dial "+form.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Error("a closed listener received a request")
			}))
			p := &WriterDeletePlane{plane: visibilityClient(t, server).visibility}
			server.Close()
			var records []writerAttemptRecord
			err := form.run(recordWriterAttempts(t.Context(), &records), p)
			require.Equal(t, codes.Unavailable, status.Code(err))
			require.Equal(t, []domain.ExternalWriterOutcome{domain.ExternalWriterRejected}, outcomesOf(records))
		})

		t.Run("closed without a reply "+form.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				conn, _, err := http.NewResponseController(w).Hijack()
				if assert.NoError(t, err) {
					_ = conn.Close()
				}
			}))
			t.Cleanup(server.Close)
			p := &WriterDeletePlane{plane: visibilityClient(t, server).visibility}
			var records []writerAttemptRecord
			err := form.run(recordWriterAttempts(t.Context(), &records), p)
			require.ErrorIs(t, err, errDeliveryUncertain)
			require.Equal(t, []domain.ExternalWriterOutcome{domain.ExternalWriterUnconfirmed}, outcomesOf(records))
		})

		t.Run("canceled before the call "+form.name, func(t *testing.T) {
			p, server := writerDeletePlane(t, acknowledgeDelete("1"))
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			var records []writerAttemptRecord
			require.ErrorIs(t, form.run(recordWriterAttempts(ctx, &records), p), context.Canceled)
			require.Empty(t, records)
			require.Zero(t, server.count())
		})

		t.Run("canceled after the attempt was registered "+form.name, func(t *testing.T) {
			p, server := writerDeletePlane(t, acknowledgeDelete("1"))
			var records []writerAttemptRecord
			ctx := domain.WithExternalWriterDispatch(t.Context(), func(ctx context.Context, target domain.ExternalWriterTarget, attempt domain.ExternalWriterAttempt) error {
				attemptCtx, cancel := context.WithCancel(ctx)
				cancel()
				reply, err := attempt(attemptCtx)
				records = append(records, writerAttemptRecord{Target: target, Reply: reply, Err: err})
				return err
			})
			require.ErrorIs(t, form.run(ctx, p), context.Canceled)
			require.Zero(t, server.count())
			require.Equal(t, []domain.ExternalWriterOutcome{domain.ExternalWriterRejected}, outcomesOf(records))
		})
	}
}
