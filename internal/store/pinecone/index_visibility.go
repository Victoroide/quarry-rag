package pinecone

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"sync/atomic"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/httppool"
	"github.com/pinecone-io/go-pinecone/v5/pinecone"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const visibilityAPIVersion = "2026-07"

// visibilityPlane pins the unique host returned by DescribeIndex. A replacement
// index with the same name has its own host and cannot satisfy these receipts.
type visibilityPlane struct {
	endpoint url.URL
	apiKey   string
	http     http.Client
}

// newVisibilityPlane keeps up to concurrency idle connections for the index host,
// the most requests that its callers run at once, so that on HTTP/1.1 each
// connection serves the next request instead of closing after one.
func newVisibilityPlane(idx *pinecone.Index, apiKey string, concurrency int) (*visibilityPlane, error) {
	if idx.Spec == nil || idx.Spec.Serverless == nil {
		return nil, errors.New("pinecone: INDEX_VISIBILITY_MODE=lsn requires a serverless index")
	}
	endpoint, err := url.Parse("https://" + idx.Host)
	if err != nil || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.Path != "" || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" {
		return nil, errors.New("pinecone: invalid index host for visibility requests")
	}
	return &visibilityPlane{endpoint: *endpoint, apiKey: apiKey, http: http.Client{
		Transport:     httppool.Transport(concurrency),
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func parseVisibilityLSN(header http.Header, name string) (uint64, bool) {
	values := header.Values(name)
	if len(values) != 1 {
		return 0, false
	}
	value, err := strconv.ParseUint(values[0], 10, 64)
	return value, err == nil
}

type visibilityUpsert struct {
	Namespace string            `json:"namespace"`
	Vectors   []json.RawMessage `json:"vectors"`
}

func (p *Client) upsertForVisibility(ctx context.Context, namespace string, vectors []*pinecone.Vector) (domain.VisibilityProbe, error) {
	plane := p.visibility
	if namespace == "" {
		// Match the Go SDK so both modes write to the same namespace.
		namespace = defaultNamespace
	}
	batch := visibilityUpsert{Namespace: namespace, Vectors: make([]json.RawMessage, 0, p.batchSize)}
	envelope, err := json.Marshal(batch)
	if err != nil {
		return nil, err
	}
	var maxLSN uint64
	// Receipts bound the attempt only if every request that might have been
	// applied also returned one.
	completeReceipts := true
	flush := func() error {
		body, marshalErr := json.Marshal(batch)
		if marshalErr != nil {
			return marshalErr
		}
		var header http.Header
		if writeErr := p.mutate(ctx, false, func(attemptCtx context.Context) error {
			var ack struct {
				Count int `json:"upsertedCount"`
			}
			return dispatchWriterAttempt(attemptCtx, namespace, func(attemptCtx context.Context) (uint64, bool, error) {
				var postErr error
				header, postErr = plane.post(attemptCtx, "/vectors/upsert", body, &ack)
				if postErr != nil {
					if errors.Is(postErr, errDeliveryUncertain) {
						// The retry's receipt cannot cover this request if the index
						// applies it later. Keep retrying the write, but not the claim.
						completeReceipts = false
					}
					return 0, false, postErr
				}
				if ack.Count != len(batch.Vectors) {
					return 0, false, errors.New("pinecone: incomplete HTTP upsert acknowledgement")
				}
				lsn, hasLSN := writerMutationLSN(header)
				return lsn, hasLSN, nil
			})
		}); writeErr != nil {
			return writeErr
		}
		receipt, ok := parseVisibilityLSN(header, "x-pinecone-request-lsn")
		completeReceipts = completeReceipts && ok
		maxLSN = max(maxLSN, receipt)
		return nil
	}
	size := len(envelope)
	for _, vector := range vectors {
		encoded, encodeErr := json.Marshal(vector)
		if encodeErr != nil {
			return nil, fmt.Errorf("pinecone: encode vector for HTTP upsert: %w", encodeErr)
		}
		if len(envelope)+len(encoded) > maxUpsertBytes {
			return nil, errors.New("pinecone: vector exceeds the HTTP upsert byte limit")
		}
		if len(batch.Vectors) > 0 && (len(batch.Vectors) == p.batchSize || size+1+len(encoded) > maxUpsertBytes) {
			if flushErr := flush(); flushErr != nil {
				return nil, flushErr
			}
			clear(batch.Vectors)
			batch.Vectors = batch.Vectors[:0]
			size = len(envelope)
		}
		if len(batch.Vectors) > 0 {
			size++
		}
		batch.Vectors = append(batch.Vectors, encoded)
		size += len(encoded)
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if !completeReceipts {
		return nil, nil
	}
	return func(ctx context.Context, vector []float32) (domain.IndexVisibility, error) {
		queryCtx, cancel := context.WithTimeout(ctx, p.timeout)
		defer cancel()
		return plane.checkWatermark(queryCtx, namespace, vector, maxLSN)
	}, nil
}

func (p *visibilityPlane) checkWatermark(ctx context.Context, namespace string, vector []float32, maxLSN uint64) (domain.IndexVisibility, error) {
	watermark, ok, err := p.watermark(ctx, namespace, vector)
	if err != nil {
		return "", err
	}
	if !ok {
		return domain.VisibilityUnknown, nil
	}
	if watermark >= maxLSN {
		return domain.VisibilityWritesIndexed, nil
	}
	return "", nil
}

// watermark sends a topK 1 query and reads the highest request sequence
// number the host reports as indexed in namespace. ok is false when the reply
// carries no single decimal watermark for that namespace, or when the endpoint
// cannot confirm visibility (404, 410 or a redirect).
func (p *visibilityPlane) watermark(ctx context.Context, namespace string, vector []float32) (watermark uint64, ok bool, err error) {
	body, err := json.Marshal(struct {
		Namespace string    `json:"namespace"`
		Vector    []float32 `json:"vector"`
		TopK      int       `json:"topK"`
	}{namespace, vector, 1})
	if err != nil {
		return 0, false, err
	}
	var reply struct {
		Namespace string `json:"namespace"`
	}
	header, err := p.post(ctx, "/query", body, &reply)
	if errors.Is(err, errVisibilityUnconfirmed) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	watermark, ok = parseVisibilityLSN(header, "x-pinecone-max-indexed-lsn")
	if !ok || reply.Namespace != namespace {
		return 0, false, nil
	}
	return watermark, true, nil
}

// ErrWatermarkThrottled reports that the index host throttled a watermark
// read. Callers stop reading from that host for the rest of a pass.
var ErrWatermarkThrottled = errors.New("pinecone: watermark read throttled")

// NamespaceWatermark reads the highest request sequence number that the
// pinned index host reports as indexed in namespace. ok is false when the
// adapter has no HTTP plane, the index has no dense dimension, or the reply
// carries no usable watermark. A throttled read returns ErrWatermarkThrottled.
func (p *Client) NamespaceWatermark(ctx context.Context, namespace string) (watermark uint64, ok bool, err error) {
	if p.visibility == nil || p.dims <= 0 {
		return 0, false, nil
	}
	if namespace == "" {
		namespace = defaultNamespace
	}
	// The vector only has to be valid for the index; its result is unused.
	probe := make([]float32, p.dims)
	probe[0] = 1
	if p.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, p.timeout)
		defer cancel()
	}
	watermark, ok, err = p.visibility.watermark(ctx, namespace, probe)
	if status.Code(err) == codes.ResourceExhausted {
		return 0, false, fmt.Errorf("%w: %w", ErrWatermarkThrottled, err)
	}
	return watermark, ok, err
}

var errVisibilityUnconfirmed = errors.New("pinecone: cannot confirm visibility against this endpoint")

// errVisibilityTargetMissing marks a 404 or 410 reply. It remains an
// unconfirmed visibility reply for writes and queries.
var errVisibilityTargetMissing = fmt.Errorf("%w: target not found", errVisibilityUnconfirmed)

// errDeliveryUncertain marks a failure after which the request may still be
// applied: it reached a connection and ended without a definite rejection.
var errDeliveryUncertain = errors.New("pinecone: request delivery is uncertain")

func (p *visibilityPlane) post(ctx context.Context, path string, body []byte, reply any) (http.Header, error) {
	endpoint := p.endpoint
	endpoint.Path = path
	// Without a connection nothing was sent, so a failure is a definite rejection.
	var connected atomic.Bool
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodPost, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Api-Key", p.apiKey)
	req.Header.Set("X-Pinecone-Api-Version", visibilityAPIVersion)
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.http.Do(req)
	if err != nil {
		cause := status.Error(codes.Unavailable, "pinecone: HTTP data-plane request failed")
		if ctx.Err() != nil {
			cause = ctx.Err()
		}
		if connected.Load() {
			return nil, fmt.Errorf("%w: %w", errDeliveryUncertain, cause)
		}
		return nil, domain.RejectedVectorMutation(cause)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusBadRequest:
		return nil, status.Error(codes.InvalidArgument, "pinecone: HTTP data-plane request rejected")
	case http.StatusUnauthorized:
		return nil, status.Error(codes.Unauthenticated, "pinecone: HTTP data-plane authentication failed")
	case http.StatusForbidden:
		return nil, status.Error(codes.PermissionDenied, "pinecone: HTTP data-plane request forbidden")
	case http.StatusNotFound, http.StatusGone:
		return nil, errVisibilityTargetMissing
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return nil, errVisibilityUnconfirmed
	case http.StatusNotImplemented:
		return nil, status.Error(codes.Unimplemented, "pinecone: HTTP data-plane request not implemented")
	case http.StatusTooManyRequests:
		return nil, domain.RejectedVectorMutation(status.Error(codes.ResourceExhausted, "pinecone: HTTP data-plane request throttled"))
	case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		// A gateway can answer for a request its origin goes on to apply.
		return nil, fmt.Errorf("%w: %w", errDeliveryUncertain, status.Errorf(codes.Unavailable, "pinecone: HTTP data plane returned %d", resp.StatusCode))
	default:
		return nil, fmt.Errorf("pinecone: HTTP data plane returned %d", resp.StatusCode)
	}
	const replyLimit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, replyLimit+1))
	if err != nil {
		// The server already acknowledged the request. Do not retry the write
		// to retrieve a response body or receipt.
		return nil, errors.New("pinecone: could not read successful HTTP data-plane response")
	}
	if len(data) > replyLimit {
		return nil, errors.New("pinecone: HTTP data-plane response exceeds the byte limit")
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' || json.Unmarshal(data, reply) != nil {
		return nil, errors.New("pinecone: invalid HTTP data-plane response")
	}
	return resp.Header, nil
}

// visibilityDelete is one delete request of the HTTP data plane: IDs, a
// metadata filter, or the whole namespace.
type visibilityDelete struct {
	IDs       []string        `json:"ids,omitempty"`
	DeleteAll bool            `json:"deleteAll,omitempty"`
	Namespace string          `json:"namespace"`
	Filter    json.RawMessage `json:"filter,omitempty"`
}

// deleteForWriter sends one delete over the HTTP data plane and returns the
// request sequence number when the reply carries a usable one: exactly one
// positive decimal value. Any other reply is acknowledged without one.
func (p *visibilityPlane) deleteForWriter(ctx context.Context, request visibilityDelete) (lsn uint64, hasLSN bool, err error) {
	if request.Namespace == "" {
		request.Namespace = defaultNamespace
	}
	body, err := json.Marshal(request)
	if err != nil {
		return 0, false, domain.RejectedVectorMutation(fmt.Errorf("pinecone: encode HTTP delete: %w", err))
	}
	var reply struct{}
	header, err := p.post(ctx, "/vectors/delete", body, &reply)
	if errors.Is(err, errVisibilityTargetMissing) {
		// Treated like a gRPC NotFound: the caller ignores it, and the attempt
		// stays unconfirmed because no 404 is documented for this endpoint.
		return 0, false, status.Error(codes.NotFound, "pinecone: HTTP data-plane delete target not found")
	}
	if err != nil {
		return 0, false, err
	}
	lsn, hasLSN = writerMutationLSN(header)
	return lsn, hasLSN, nil
}

// writerMutationLSN reads the request sequence number of a write or a delete. Zero
// cannot be told apart from a reply without an assigned sequence, so it counts
// as missing.
func writerMutationLSN(header http.Header) (uint64, bool) {
	lsn, ok := parseVisibilityLSN(header, "x-pinecone-request-lsn")
	if !ok || lsn == 0 {
		return 0, false
	}
	return lsn, true
}
