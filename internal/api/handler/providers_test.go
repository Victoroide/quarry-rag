package handler

import (
	"fmt"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
)

func TestProviderNeutralThrottling(t *testing.T) {
	code, retry, body := queryErrorResponse(fmt.Errorf("provider: %w", domain.ErrUpstreamThrottled))
	if code != 503 || retry != "2" || body.Error != "upstream_throttled" {
		t.Fatalf("unexpected response: %d %s %+v", code, retry, body)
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
