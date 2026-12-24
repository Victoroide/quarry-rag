// Package embedder provides embedding generation using AWS Bedrock Titan Embed V2.
package embedder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/Victoroide/quarry-rag/internal/awsconf"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/Victoroide/quarry-rag/internal/evaluation"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/outage"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"golang.org/x/sync/semaphore"
)

// titanEmbedRequest is the JSON payload for Titan Embeddings V2.
type titanEmbedRequest struct {
	InputText  string `json:"inputText"`
	Dimensions int    `json:"dimensions,omitempty"`
	Normalize  bool   `json:"normalize"`
}

// titanEmbedResponse is the JSON response from Titan Embeddings V2.
type titanEmbedResponse struct {
	Embedding  []float32          `json:"embedding"`
	TokenCount llm.ReportedTokens `json:"inputTextTokenCount"`
}

// ErrInvalidEmbedding indicates an embedding with invalid dimensions or values.
var ErrInvalidEmbedding = errors.New("embedder: invalid embedding")

// BedrockEmbedder generates vector embeddings using AWS Bedrock Titan
// Embeddings V2 with bounded concurrency via semaphore.
type BedrockEmbedder struct {
	rt         *bedrockruntime.Client
	modelID    string
	dimensions int
	sem        *semaphore.Weighted
	timeout    time.Duration
	profile    *embeddinginput.Profile
}

// NewBedrockEmbedder creates an embedder from the service configuration.
func NewBedrockEmbedder(ctx context.Context, cfg *config.Config) (*BedrockEmbedder, error) {
	awsCfg, err := awsconf.Load(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("embedder: load aws config: %w", err)
	}
	rt := bedrockruntime.NewFromConfig(awsCfg, func(options *bedrockruntime.Options) {
		options.HTTPClient = evaluation.ObserveBedrockHTTP(options.HTTPClient, evaluation.EmbeddingCall)
	})
	return &BedrockEmbedder{
		rt:         rt,
		modelID:    cfg.BedrockEmbedModel,
		dimensions: cfg.EmbeddingDimensions,
		sem:        semaphore.NewWeighted(int64(cfg.EmbedConcurrency)),
		timeout:    cfg.EmbedTimeout,
		profile:    cfg.EmbeddingInputProfile,
	}, nil
}

// Embed generates a single embedding vector for the given text.
// Satisfies domain.EmbeddingProvider.
func (e *BedrockEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	if err := e.sem.Acquire(ctx, 1); err != nil {
		return nil, fmt.Errorf("embedder: acquire semaphore: %w", err)
	}
	defer e.sem.Release(1)
	// The timeout bounds the model call, not the wait for a concurrency slot.
	caller := ctx
	ctx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	if _, err := e.profile.Check(ctx, text); err != nil {
		return nil, err
	}
	vector, err := e.embedSingle(ctx, text)
	return vector, outage.Unanswered(caller, err)
}

func (e *BedrockEmbedder) embedSingle(ctx context.Context, text string) (_ []float32, callErr error) {
	ctx, call := metrics.StartModelCall(ctx, metrics.PurposeEmbedding, metrics.ModelConfigured)
	defer func() { call.End(ctx, callErr) }()
	payload, err := json.Marshal(titanEmbedRequest{
		InputText:  text,
		Dimensions: e.dimensions,
		Normalize:  true,
	})
	if err != nil {
		return nil, fmt.Errorf("embedder: marshal request: %w", err)
	}
	out, err := e.rt.InvokeModel(ctx, &bedrockruntime.InvokeModelInput{
		ModelId:     aws.String(e.modelID),
		ContentType: aws.String("application/json"),
		Accept:      aws.String("application/json"),
		Body:        payload,
	}, retryBefore(ctx), func(o *bedrockruntime.Options) { o.HTTPClient = call.Sends(o.HTTPClient) })
	if err != nil {
		cause := err
		// The answer of a credential service does not describe the input.
		if e.profile != nil && !errors.Is(err, domain.ErrCredentialsUnavailable) {
			cause = bedrockEmbeddingError(err)
		}
		// The input profile can replace the provider's error, so the original decides.
		switch {
		case llm.BedrockThrottled(err):
			cause = throttledError{domain.ModelThrottled(cause), requestedWait(err)}
		case llm.BedrockRejected(err):
			cause = domain.RejectedEmbedding(cause)
		case llm.BedrockFailed(err):
			cause = domain.ModelFailed(cause)
		}
		return nil, fmt.Errorf("embedder: invoke model: %w", cause)
	}
	var resp titanEmbedResponse
	if err := json.Unmarshal(out.Body, &resp); err != nil {
		return nil, fmt.Errorf("embedder: unmarshal response: %w", domain.ModelFailed(err))
	}
	call.Tokens(int64(resp.TokenCount), 0)
	if len(resp.Embedding) != e.dimensions {
		err := fmt.Errorf("%w: got %d dimensions, want %d", ErrInvalidEmbedding, len(resp.Embedding), e.dimensions)
		// Another length is a wrong EMBEDDING_DIMENSIONS; no vector at all is no usable answer.
		if len(resp.Embedding) == 0 {
			err = domain.ModelFailed(err)
		}
		return nil, err
	}
	for _, value := range resp.Embedding {
		if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
			return nil, domain.ModelFailed(fmt.Errorf("%w: non-finite value", ErrInvalidEmbedding))
		}
	}
	slog.DebugContext(ctx, "generated embedding", "dimensions", len(resp.Embedding), "characters", len(text))
	return resp.Embedding, nil
}

// throttledError is a throttled call with the wait that Bedrock asked for. The text
// is that of the call, because ingestion stores it as the failure reason of the document.
type throttledError struct {
	error
	wait time.Duration
}

func (e throttledError) Unwrap() []error {
	return []error{e.error, domain.UpstreamThrottled(e.wait)}
}

// requestedWait returns the wait that a throttled answer asks for in Retry-After, or
// zero. The SDK reads only x-amz-retry-after.
func requestedWait(err error) time.Duration {
	var response *smithyhttp.ResponseError
	if !llm.BedrockThrottled(err) || !errors.As(err, &response) || response.Response == nil || response.Response.Response == nil {
		return 0
	}
	return llm.RetryAfter(response.Response.Header)
}

// maxRetryMargin bounds the time that a retry leaves for its request.
const maxRetryMargin = time.Second

// retryBefore ends the retries of a call when the next request would have too little
// time before the deadline of ctx. The call then returns the provider's error instead
// of a timeout, so that ingestion can wait for a rate limit.
func retryBefore(ctx context.Context) func(*bedrockruntime.Options) {
	return func(o *bedrockruntime.Options) {
		deadline, bounded := ctx.Deadline()
		if retryer, ok := o.Retryer.(aws.RetryerV2); ok && bounded {
			o.Retryer = &deadlineRetryer{RetryerV2: retryer, start: time.Now(), deadline: deadline}
		}
	}
}

// deadlineRetryer is the retryer of one call.
type deadlineRetryer struct {
	aws.RetryerV2
	start, deadline time.Time
	// margin is a quarter of the time of the call and as long as the first request
	// took, up to maxRetryMargin.
	margin time.Duration
}

// RetryDelay shortens the first wait when that leaves the margin, so that a call with
// a short time limit still recovers from one failure. No retry starts before the wait
// that Bedrock asks for has passed.
func (r *deadlineRetryer) RetryDelay(attempt int, err error) (time.Duration, error) {
	delay, delayErr := r.RetryerV2.RetryDelay(attempt, err)
	if delayErr != nil {
		return delay, delayErr
	}
	if attempt == 1 {
		r.margin = min(maxRetryMargin, r.deadline.Sub(r.start)/4+time.Since(r.start))
	}
	left := time.Until(r.deadline) - r.margin
	if attempt == 1 {
		delay = min(delay, left)
	}
	delay = max(delay, requestedWait(err))
	if left <= 0 || retryWait(delay, err) > left {
		return 0, err
	}
	return delay, nil
}

// retryWait returns how long the SDK waits for a backoff of delay: the wait that the
// provider asks for in milliseconds can extend it by up to five seconds.
func retryWait(delay time.Duration, err error) time.Duration {
	var response *smithyhttp.ResponseError
	if !errors.As(err, &response) || response.Response == nil || response.Response.Response == nil {
		return delay
	}
	asked, parseErr := strconv.ParseInt(response.Response.Header.Get("X-Amz-Retry-After"), 10, 64)
	if parseErr != nil {
		return delay
	}
	return min(max(delay, time.Duration(asked)*time.Millisecond), delay+5*time.Second)
}

func bedrockEmbeddingError(err error) error {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "AccessDeniedException":
			return domain.ErrEmbeddingDenied
		case "ValidationException":
			message := strings.TrimPrefix(apiErr.ErrorMessage(), "400 Bad Request: ")
			if strings.HasPrefix(message, "Too many input tokens.") || message == "Input is too long for requested model." {
				return domain.ErrEmbeddingModelLimit
			}
		}
	}
	return err
}
