package llm

import "context"

// Content is a text block with an optional Bedrock guardrail qualifier.
type Content struct {
	Text      string
	Qualifier string
}

// Message carries provider-neutral conversation content.
type Message struct {
	Role    string
	Content []Content
}

// Request specifies a synthesis call independently of its transport.
type Request struct {
	Model       string
	System      string
	Messages    []Message
	Temperature float32
	MaxTokens   int
}

// StopReason describes why synthesis ended.
type StopReason string

// Stop reasons retain Bedrock compatibility at the synthesis boundary.
const (
	StopEndTurn   StopReason = "end_turn"
	StopSequence  StopReason = "stop_sequence"
	StopMaxTokens StopReason = "max_tokens"
	StopFiltered  StopReason = "content_filtered"
	// StopRefused is a refusal of the model that came without any answer text.
	StopRefused         StopReason = "refusal"
	StopGuardrail       StopReason = "guardrail_intervened"
	StopContextExceeded StopReason = "model_context_window_exceeded"
)

// Known reports whether r is one of the stop reasons above. A model server sends any
// other text, so a caller that copies a reason into telemetry checks it first.
func (r StopReason) Known() bool {
	switch r {
	case StopEndTurn, StopSequence, StopMaxTokens, StopFiltered, StopRefused, StopGuardrail, StopContextExceeded:
		return true
	}
	return false
}

// Usage counts tokens reported by the provider.
type Usage struct {
	InputTokens  int32
	OutputTokens int32
	total        int32 // with the reasoning that some servers leave out of OutputTokens
}

// Response is the final synthesized text and optional token usage.
type Response struct {
	Text       string
	StopReason StopReason
	Usage      *Usage
	// PromptCut says that the server read only a part of the prompt, as cutPrompt
	// tells from its count of the input tokens. It reports no error then.
	PromptCut bool
	// EndedEarly says that the server ended the answer for its length, but before the
	// output limit of the request.
	EndedEarly bool
}

// Generator supports synchronous and incremental synthesis.
// Stream invokes delta synchronously and stops on its first error.
type Generator interface {
	Generate(context.Context, Request) (*Response, error)
	Stream(context.Context, Request, func(string) error) (*Response, error)
}

// SetGenerator selects a provider-neutral synthesis implementation.
func (a *Ambassador) SetGenerator(g Generator) { a.generator = g }

// Generate executes a provider-neutral synthesis request.
func (a *Ambassador) Generate(ctx context.Context, request Request) (*Response, error) {
	return a.synthesisGenerator().Generate(ctx, request)
}

// Stream executes a provider-neutral streaming synthesis request.
func (a *Ambassador) Stream(ctx context.Context, request Request, delta func(string) error) (*Response, error) {
	return a.synthesisGenerator().Stream(ctx, request, delta)
}

func (a *Ambassador) synthesisGenerator() Generator {
	if a.generator != nil {
		return a.generator
	}
	return bedrockGenerator{a}
}
