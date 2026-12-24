// Package llm provides synthesis routing, Bedrock Converse calls and an OpenAI-compatible chat client.
package llm

import (
	"context"
	"log/slog"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/textutil"
)

// TaskType classifies the purpose of a Bedrock call for routing decisions.
type TaskType string

// Task types select the appropriate model route.
const (
	TaskSynthesis TaskType = "synthesis"
	// TaskRewriting completes a question with the earlier turns of its conversation.
	TaskRewriting TaskType = "question_rewriting"
)

type taskKey struct{}

// WithTask names the purpose of the model calls made with the returned context.
// A call without a purpose is a synthesis call.
func WithTask(ctx context.Context, task TaskType) context.Context {
	return context.WithValue(ctx, taskKey{}, task)
}

func isRewriting(ctx context.Context) bool { return ctx.Value(taskKey{}) == TaskRewriting }

// callPurpose returns the purpose under which the metrics count a call.
func callPurpose(ctx context.Context) string {
	if isRewriting(ctx) {
		return metrics.PurposeRewriting
	}
	return metrics.PurposeAnswer
}

// NovaMicroSafeContextLimit is the safe token ceiling for Nova Micro.
const NovaMicroSafeContextLimit = 60_000

// RoutingRequest carries the inputs needed for a routing decision.
type RoutingRequest struct {
	TaskType      TaskType
	ContextTokens int

	// MultiNeed signals that the query asks for aggregation, comparison
	// or listing across multiple entities. Used by the "hybrid"
	// synthesis model selector to send complex queries to the larger
	// model while routing simple lookups to the faster primary.
	MultiNeed bool
}

// Route selects the synthesis destination using the configured policy and context limit.
func Route(cfg *config.Config, req RoutingRequest) (modelID, reason string) {
	defer func() {
		slog.Debug("synthesis route selected", "model_id", modelID, "reason", reason)
	}()
	if cfg.LLMProvider == "openai" && !cfg.FakeMode {
		return cfg.OpenAIChatModel, "openai"
	}
	if req.ContextTokens >= NovaMicroSafeContextLimit {
		return cfg.BedrockFallbackModel, "context_limit"
	}
	switch cfg.SynthesisModel {
	case "primary":
		return cfg.BedrockPrimaryModel, "synthesis_via_primary"
	case "hybrid":
		if req.MultiNeed {
			return cfg.BedrockFallbackModel, "synthesis_hybrid_multi_need"
		}
		return cfg.BedrockPrimaryModel, "synthesis_hybrid_simple"
	default:
		return cfg.BedrockFallbackModel, "synthesis_via_fallback"
	}
}

// TokenEstimate estimates the tokens of a text read character by character:
// one for each character of a dense script and one for four others. The count
// never falls when a character is added.
type TokenEstimate struct{ dense, other int }

// Add counts one more character.
func (e *TokenEstimate) Add(r rune) {
	if textutil.IsDenseScript(r) {
		e.dense++
	} else {
		e.other++
	}
}

// Count returns the estimate for the characters added so far.
func (e TokenEstimate) Count() int { return e.dense + e.other/4 }

// EstimateTokens estimates the tokens of excerpts and prompts.
func EstimateTokens(s string) int {
	var estimate TokenEstimate
	for _, r := range s {
		estimate.Add(r)
	}
	return estimate.Count()
}
