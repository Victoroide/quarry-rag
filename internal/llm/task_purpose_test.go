package llm

import (
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/stretchr/testify/require"
)

func TestBedrockCountsRewritingApart(t *testing.T) {
	service := metrics.NewService(nil)
	ctx := metrics.WithService(t.Context(), service)
	client := &Client{primaryModelID: "small", modelID: "large"}
	callCtx, call := client.startCall(WithTask(ctx, TaskRewriting), "small")
	metrics.ModelRequestSent(callCtx)
	call.End(callCtx, nil)
	callCtx, call = client.startCall(ctx, "large")
	metrics.ModelRequestSent(callCtx)
	call.End(callCtx, nil)
	var page strings.Builder
	require.NoError(t, service.Registry.WriteText(&page))
	require.Contains(t, page.String(), `quarry_model_calls_total{purpose="question_rewriting",model="primary",result="completed"} 1`)
	require.Contains(t, page.String(), `quarry_model_calls_total{purpose="answer",model="fallback",result="completed"} 1`)
}
