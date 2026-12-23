package embedder

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/stretchr/testify/require"
)

// askingProvider refuses the first requests and asks for a wait in Retry-After. It
// records when each request arrives.
type askingProvider struct {
	refusals int
	refusal  answer
	header   func() string
	arrivals []time.Time
}

func (p *askingProvider) Do(r *http.Request) (*http.Response, error) {
	p.arrivals = append(p.arrivals, time.Now())
	if len(p.arrivals) > p.refusals {
		return always(embedded).Do(r)
	}
	response, err := always(p.refusal).Do(r)
	if err == nil {
		response.Header.Set("Retry-After", p.header())
	}
	return response, err
}

func askingEmbedder(t *testing.T, p *askingProvider) *BedrockEmbedder {
	t.Helper()
	e := limitTestEmbedder(t, 4, nil)
	e.rt = bedrockruntime.New(e.rt.Options(), func(o *bedrockruntime.Options) { o.HTTPClient = p })
	return e
}

func asks(value string) func() string { return func() string { return value } }

func asksForDate(wait time.Duration) func() string {
	return func() string { return time.Now().Add(wait).UTC().Format(http.TimeFormat) }
}

var unavailable = answer{status: http.StatusServiceUnavailable, code: "ServiceUnavailableException", body: `{"message":"busy"}`}

func TestBedrockKeepsTheRequestedWait(t *testing.T) {
	for _, tc := range []struct {
		name     string
		refusal  answer
		header   func() string
		wait     time.Duration
		requests int
	}{
		{"429", throttled, asks("30"), 30 * time.Second, 1},
		{"503", unavailable, asks("30"), 30 * time.Second, 1},
		{"date", throttled, asksForDate(30 * time.Second), 30 * time.Second, 1},
		{"longer than ingestion waits", throttled, asks("3600"), time.Hour, 1},
		{"just above the time limit", throttled, asks("15"), 15 * time.Second, 1},
		{"unreadable", throttled, asks("soon"), 0, 4},
		{"negative", throttled, asks("-30"), 0, 4},
		{"past date", throttled, asksForDate(-time.Hour), 0, 4},
		{"other failure", answer{status: http.StatusInternalServerError, code: "InternalServerException", body: "{}"}, asks("30"), 0, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &askingProvider{refusals: 100, refusal: tc.refusal, header: tc.header}
				start := time.Now()
				_, err := askingEmbedder(t, p).Embed(t.Context(), "text")
				require.Error(t, err)
				require.NotErrorIs(t, err, context.DeadlineExceeded)
				require.Equal(t, tc.refusal.status != http.StatusInternalServerError, errors.Is(err, domain.ErrUpstreamThrottled))
				require.Equal(t, tc.wait, domain.ThrottledWait(err))
				require.Len(t, p.arrivals, tc.requests)
				if tc.requests == 1 {
					require.Zero(t, time.Since(start), "the call returns at once, so that ingestion can wait")
				}
			})
		})
	}
}

func TestBedrockRepeatsARequestAfterTheRequestedWait(t *testing.T) {
	for name, header := range map[string]func() string{"seconds": asks("12"), "date": asksForDate(12 * time.Second)} {
		t.Run(name, func(t *testing.T) {
			// The backoff is random, so one run does not show that it is never shorter.
			for range 20 {
				synctest.Test(t, func(t *testing.T) {
					p := &askingProvider{refusals: 1, refusal: throttled, header: header}
					_, err := askingEmbedder(t, p).Embed(t.Context(), "text")
					require.NoError(t, err)
					require.Len(t, p.arrivals, 2)
					require.GreaterOrEqual(t, p.arrivals[1].Sub(p.arrivals[0]), 12*time.Second)
				})
			}
		})
	}
}

func TestBedrockIngestionWaitsAsRequested(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &askingProvider{refusals: 1, refusal: throttled, header: asks("30")}
		job := ingest(t, askingEmbedder(t, p), 1, 1).jobs[0]
		require.Equal(t, "completed", job.state, job.reason)
		require.Equal(t, 1, job.Attempts)
		require.Len(t, p.arrivals, 2)
		require.GreaterOrEqual(t, p.arrivals[1].Sub(p.arrivals[0]), 30*time.Second)
	})
}

// Ingestion stores the reason, so the wait must not be part of it.
func TestBedrockReasonDoesNotNameTheWait(t *testing.T) {
	for _, header := range []func() string{asks("30"), asks("300"), asksForDate(time.Minute)} {
		synctest.Test(t, func(t *testing.T) {
			_, err := askingEmbedder(t, &askingProvider{refusals: 100, refusal: throttled, header: header}).Embed(t.Context(), "text")
			require.EqualError(t, err, "embedder: invoke model: operation error Bedrock Runtime: InvokeModel, https response error StatusCode: 429, RequestID: , ThrottlingException: "+throttlingMessage)
		})
	}
}
