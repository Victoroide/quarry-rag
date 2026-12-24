package metrics

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"

	"github.com/Victoroide/quarry-rag/internal/domain"
)

// Purposes of a call to a model provider.
const (
	PurposeAnswer        = "answer"
	PurposeEmbedding     = "embedding"
	PurposeReranking     = "reranking"
	PurposeCitationCheck = "citation_check"
	PurposeRewriting     = "question_rewriting"
)

// Configured models of a call. Only Bedrock answers have two; every other
// purpose has one model and uses ModelConfigured.
const (
	ModelPrimary    = "primary"
	ModelFallback   = "fallback"
	ModelConfigured = "configured"
)

// ModelCall counts one call to a model provider. Retries within the provider's
// client belong to the same call.
type ModelCall struct {
	service        *Service
	purpose, model string
	sent           atomic.Bool
	stopped        bool
	input, output  int64
}

type modelCallKey struct{}

// StartModelCall begins a call that the returned context carries to the transport.
func StartModelCall(ctx context.Context, purpose, model string) (context.Context, *ModelCall) {
	call := &ModelCall{service: FromContext(ctx), purpose: purpose, model: model}
	return context.WithValue(ctx, modelCallKey{}, call), call
}

// ModelRequestSent notes that the request of the call in ctx leaves the service.
// A call without a request reached no provider and is not counted.
func ModelRequestSent(ctx context.Context) {
	if call, ok := ctx.Value(modelCallKey{}).(*ModelCall); ok && ctx.Err() == nil {
		call.sent.Store(true)
	}
}

// HTTPClient sends the requests of a provider SDK.
type HTTPClient interface {
	Do(*http.Request) (*http.Response, error)
}

type httpClientFunc func(*http.Request) (*http.Response, error)

func (f httpClientFunc) Do(r *http.Request) (*http.Response, error) { return f(r) }

// Sends returns client with each request noted as sent. Pass the client of the
// model operation alone: a request for credentials is not a call to the provider.
func (c *ModelCall) Sends(client HTTPClient) HTTPClient {
	return httpClientFunc(func(r *http.Request) (*http.Response, error) {
		ModelRequestSent(r.Context())
		return client.Do(r)
	})
}

// Delta returns delta with its error noted, because the service then stops the
// stream and the provider did not fail.
func (c *ModelCall) Delta(delta func(string) error) func(string) error {
	return func(text string) error {
		err := delta(text)
		c.stopped = c.stopped || err != nil
		return err
	}
}

// Tokens sets the token counts that the provider reported. A stream can report
// a running total, so the last report replaces the ones before it.
func (c *ModelCall) Tokens(input, output int64) { c.input, c.output = input, output }

// End counts the call once, with the tokens reported until then.
func (c *ModelCall) End(ctx context.Context, err error) {
	if !c.sent.Load() {
		return
	}
	c.service.ModelCalls.WithLabelValues(c.purpose, c.model, c.result(ctx, err)).Inc()
	for direction, tokens := range map[string]int64{"input": c.input, "output": c.output} {
		// A count of zero or less is no report.
		if tokens > 0 {
			c.service.ModelTokens.WithLabelValues(c.purpose, c.model, direction).Add(float64(tokens))
		}
	}
}

func (c *ModelCall) result(ctx context.Context, err error) string {
	ended := func(cause error) bool { return errors.Is(err, cause) || errors.Is(ctx.Err(), cause) }
	switch {
	case err == nil:
		return "completed"
	case ended(context.Canceled):
		return "canceled"
	case ended(context.DeadlineExceeded):
		return "timeout"
	case c.stopped:
		return "canceled"
	case errors.Is(err, domain.ErrUpstreamThrottled):
		return "throttled"
	case errors.Is(err, domain.ErrModelRejected):
		return "rejected"
	default:
		return "failed"
	}
}
