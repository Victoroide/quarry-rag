package handler

import (
	"fmt"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"
)

func TestProviderNeutralThrottling(t *testing.T) {
	code, retry, body := queryErrorResponse(fmt.Errorf("provider: %w", domain.ErrUpstreamThrottled))
	if code != 503 || retry != "2" || body.Error != "upstream_throttled" {
		t.Fatalf("unexpected response: %d %s %+v", code, retry, body)
	}
}

func TestThrottledRetryAfter(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"no wait", domain.UpstreamThrottled(0), "2"},
		{"the sentinel without a wait", domain.ErrUpstreamThrottled, "2"},
		{"one second", domain.UpstreamThrottled(time.Second), "2"},
		{"two seconds", domain.UpstreamThrottled(2 * time.Second), "2"},
		{"rounded up to the next second", domain.UpstreamThrottled(2*time.Second + time.Millisecond), "3"},
		{"a fraction", domain.UpstreamThrottled(44200 * time.Millisecond), "45"},
		{"a minute", domain.UpstreamThrottled(time.Minute), "60"},
		{"the upper bound", domain.UpstreamThrottled(120 * time.Second), "120"},
		{"below the bound, rounded up to it", domain.UpstreamThrottled(119500 * time.Millisecond), "120"},
		{"above the bound", domain.UpstreamThrottled(121 * time.Second), "120"},
		{"a day", domain.UpstreamThrottled(24 * time.Hour), "120"},
		{"wrapped", fmt.Errorf("embedder: %w", domain.UpstreamThrottled(30*time.Second)), "30"},
		{"a Bedrock throttling error", &smithy.GenericAPIError{Code: "ThrottlingException"}, "2"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			code, retry, body := queryErrorResponse(fmt.Errorf("query: %w", tc.err))
			require.Equal(t, 503, code)
			require.Equal(t, tc.want, retry)
			require.Equal(t, APIError{Error: "upstream_throttled", Message: "upstream service is busy"}, body)
		})
	}
}

func TestEmptySynthesisResponse(t *testing.T) {
	code, retry, body := queryErrorResponse(fmt.Errorf("synthesis_stage: %w", pipeline.ErrSynthesisEmpty))
	if code != 502 || retry != "" || body.Error != "synthesis" || body.Message != "answer synthesis returned no text" {
		t.Fatalf("unexpected response: %d %q %+v", code, retry, body)
	}
}

func TestEmptySynthesisAtOutputLimitKeepsResponse(t *testing.T) {
	err := fmt.Errorf("synthesis_stage: %w: the model stopped at the limit of 4096 output tokens", pipeline.ErrSynthesisEmpty)
	code, retry, body := queryErrorResponse(err)
	if code != 502 || retry != "" || body.Error != "synthesis" || body.Message != "answer synthesis returned no text" {
		t.Fatalf("unexpected response: %d %q %+v", code, retry, body)
	}
}
