package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/evaluation"
	"github.com/Victoroide/quarry-rag/internal/httppool"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/outage"
)

const maxOpenAIResponseBytes = 4 << 20

const maxOpenAIErrorBytes = 8 << 10

// RerankPath is the reranking endpoint under the base address.
const RerankPath = "/rerank"

// RerankStatusError carries the HTTP status of a refused or failed rerank request.
type RerankStatusError struct {
	Status int
	err    error
}

func (e *RerankStatusError) Error() string { return e.err.Error() }

func (e *RerankStatusError) Unwrap() error { return e.err }

// The embeddings API can return a null code for this error.
var embeddingWindowMessage = regexp.MustCompile(`^This model's maximum context length is [0-9]+ tokens, however you requested [0-9]+ tokens\b`)

// OpenAIHTTPClient shares bounded, credential-safe HTTP transport between providers.
type OpenAIHTTPClient struct {
	base   string
	key    string
	client *http.Client
}

// NewOpenAIHTTPClient creates a transport without implicit endpoints or redirects.
// The calls of one client run at most concurrency at once, as the setting that
// bounds them allows, and the client keeps that many idle connections for its
// host so that each of them serves the next call. Without that, Go's default of
// two idle connections closes every other connection after its request, which
// costs a round trip, and more with TLS, for each call of a provider on HTTP/1.1.
func NewOpenAIHTTPClient(base, key string, concurrency int) (*OpenAIHTTPClient, error) {
	address, err := url.Parse(base)
	if err != nil || address.Hostname() == "" || (address.Scheme != "http" && address.Scheme != "https") || address.User != nil || address.RawQuery != "" || address.ForceQuery || address.Fragment != "" || strings.ContainsAny(base, "\r\n\t ") {
		return nil, errors.New("openai: invalid base address")
	}
	if strings.ContainsFunc(key, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return nil, errors.New("openai: invalid API key")
	}
	return &OpenAIHTTPClient{base: normalizeOpenAIBase(base), key: key, client: &http.Client{Transport: httppool.Transport(concurrency), CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// Post sends a JSON request; the caller must close the successful response body.
func (c *OpenAIHTTPClient) Post(ctx context.Context, path string, payload any) (*http.Response, error) {
	return c.post(ctx, path, payload, false)
}

func (c *OpenAIHTTPClient) post(ctx context.Context, path string, payload any, embeddingErrors bool) (*http.Response, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, errors.New("openai: invalid request")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("openai: invalid request address")
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	if c.key != "" {
		request.Header.Set("Authorization", "Bearer "+c.key)
	}
	if scopeErr := domain.CheckEvidenceBeforeSend(ctx); scopeErr != nil {
		return nil, scopeErr
	}
	if domain.HasEvidenceCheck(ctx) {
		request.GetBody = nil
	}
	metrics.ModelRequestSent(ctx)
	response, err := c.client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, outage.Keep(openAIFailureKind(ErrConnectionFailed, transportFailureText(err)), err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		defer func() { _ = response.Body.Close() }()
		err := outage.KeepStatus(openAIStatusError(ctx, response, embeddingErrors), response.StatusCode)
		if domain.StatusRejected(response.StatusCode) {
			switch path {
			case "/chat/completions":
				err = markRejected(err)
				if openAIPromptTooLong(response) {
					err = domain.PromptTooLong(err)
				}
			case RerankPath:
				err = markRejected(err)
			case "/embeddings":
				if refusedInput(response) {
					err = domain.RefusedEmbeddingInput(err)
				} else {
					err = domain.RejectedEmbedding(err)
				}
			}
		}
		if path == RerankPath {
			err = &RerankStatusError{Status: response.StatusCode, err: err}
		}
		return nil, err
	}
	switch path {
	case "/embeddings":
		evaluation.ObserveUpstream(ctx, evaluation.EmbeddingCall, "openai", response)
	case "/chat/completions":
		evaluation.ObserveUpstream(ctx, evaluation.SynthesisCall, "openai", response)
	}
	return response, nil
}

// RetryAfter returns the wait that a response asks for in its Retry-After header, or
// zero when it names none.
func RetryAfter(header http.Header) time.Duration { return retryAfter(header, time.Now()) }

// maxRetryAfter is the longest wait read from Retry-After. A longer value, or one
// too large to represent, means at least this long.
const maxRetryAfter = (1 << 31) * time.Second

// retryAfter reads the Retry-After header, in seconds or as an HTTP date. A missing,
// invalid or past value is zero.
func retryAfter(header http.Header, now time.Time) time.Duration {
	value := strings.TrimSpace(header.Get("Retry-After"))
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		if err != nil || seconds >= uint64(maxRetryAfter/time.Second) {
			return maxRetryAfter
		}
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return min(max(0, at.Sub(now)), maxRetryAfter)
	}
	return 0
}

func openAIStatusError(ctx context.Context, response *http.Response, embeddingErrors bool) error {
	code := response.StatusCode
	switch code {
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		// The text does not change with the wait, because ingestion stores it as a reason.
		return fmt.Errorf("openai: HTTP status %d: %w", code, domain.UpstreamThrottled(RetryAfter(response.Header)))
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return fmt.Errorf("openai: HTTP status %d: %w", code, domain.ErrUpstreamTimeout)
	}
	if embeddingErrors {
		switch code {
		case http.StatusUnauthorized, http.StatusForbidden:
			return domain.ErrEmbeddingDenied
		case http.StatusBadRequest:
			body, err := io.ReadAll(io.LimitReader(response.Body, maxOpenAIErrorBytes+1))
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var payload struct {
				Error struct {
					Code    string `json:"code"`
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err == nil && len(body) <= maxOpenAIErrorBytes && json.Unmarshal(body, &payload) == nil &&
				(payload.Error.Code == "context_length_exceeded" ||
					(payload.Error.Code == "" && payload.Error.Type == "invalid_request_error" && embeddingWindowMessage.MatchString(payload.Error.Message))) {
				return domain.ErrEmbeddingModelLimit
			}
		}
	}
	if domain.StatusRejected(code) {
		return fmt.Errorf("openai: HTTP status %d", code)
	}
	return openAIFailure(fmt.Sprintf("openai: HTTP status %d", code))
}

// refusedInput reports whether the provider refused the content of a request, so
// that the same content is refused again. A server announces a temporary refusal
// with Retry-After.
func refusedInput(response *http.Response) bool {
	switch response.StatusCode {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return response.Header.Get("Retry-After") == ""
	}
	return false
}

// openAIFailure reports a request that brought no usable answer.
func openAIFailure(text string) error { return domain.ModelFailed(errors.New(text)) }

// The kinds of failure that a caller can tell apart without reading the text.
var (
	// ErrConnectionFailed marks a request that got no complete answer.
	ErrConnectionFailed = errors.New("no complete answer from the provider")
	// ErrDamagedResponse marks an answer that arrived and cannot be used.
	ErrDamagedResponse = errors.New("unusable answer from the provider")
)

// kindError is an error of a given kind, with the text of the error alone.
type kindError struct {
	error
	kind error
}

func (e kindError) Unwrap() []error { return []error{e.kind, e.error} }

// openAIFailureKind is openAIFailure with a kind that errors.Is finds.
func openAIFailureKind(kind error, text string) error {
	return domain.ModelFailed(kindError{errors.New(text), kind})
}

// Decode reads one bounded JSON response without exposing upstream response content.
func (c *OpenAIHTTPClient) Decode(ctx context.Context, path string, payload, result any) error {
	return c.decode(ctx, path, payload, result, false)
}

// DecodeEmbedding reads an embedding response and optionally classifies provider window errors.
func (c *OpenAIHTTPClient) DecodeEmbedding(ctx context.Context, payload, result any, embeddingErrors bool) error {
	return c.decode(ctx, "/embeddings", payload, result, embeddingErrors)
}

func (c *OpenAIHTTPClient) decode(ctx context.Context, path string, payload, result any, embeddingErrors bool) error {
	response, err := c.post(ctx, path, payload, embeddingErrors)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxOpenAIResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return outage.Keep(openAIFailureKind(ErrConnectionFailed, "openai: response read failed"), err)
	}
	if len(body) > maxOpenAIResponseBytes {
		return openAIFailureKind(ErrDamagedResponse, "openai: response exceeds size limit")
	}
	if json.Unmarshal(body, result) != nil {
		return openAIFailureKind(ErrDamagedResponse, "openai: invalid JSON response")
	}
	return nil
}
