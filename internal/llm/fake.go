package llm

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
)

// FakeConverser is an offline ModelConverser for GO_RAG_FAKE_MODE. It returns a
// deterministic, grounded answer assembled from the context the synthesis stage
// already packed into the user message, with no Bedrock calls. It implements the
// Converser and ModelConverser interfaces for offline execution.
type FakeConverser struct{}

// NewFakeConverser creates the offline converser.
func NewFakeConverser() *FakeConverser { return &FakeConverser{} }

// Converse satisfies Converser.
func (f *FakeConverser) Converse(_ context.Context, messages []brtypes.Message) (*bedrockruntime.ConverseOutput, error) {
	return f.synthesize(messages), nil
}

// ConverseWithModelAndSystem satisfies ModelConverser.
func (f *FakeConverser) ConverseWithModelAndSystem(ctx context.Context, _, _ string, messages []brtypes.Message, _ float32, _ int) (*bedrockruntime.ConverseOutput, error) {
	if isRewriting(ctx) {
		return f.repeatQuestion(messages), nil
	}
	return f.synthesize(messages), nil
}

// repeatQuestion answers a rewriting call with the question unchanged.
func (f *FakeConverser) repeatQuestion(messages []brtypes.Message) *bedrockruntime.ConverseOutput {
	prompt := joinText(messages)
	const opening = "<question>"
	_, question, _ := strings.Cut(prompt[max(0, strings.LastIndex(prompt, opening)):], opening)
	question, _, _ = strings.Cut(question, "</question>")
	out := fakeOutput(question, prompt)
	out.StopReason = brtypes.StopReasonEndTurn
	return out
}

func joinText(messages []brtypes.Message) string {
	var user strings.Builder
	for _, m := range messages {
		for _, b := range m.Content {
			if text, ok := BlockText(b); ok {
				user.WriteString(text)
				user.WriteString("\n")
			}
		}
	}
	return user.String()
}

func (f *FakeConverser) synthesize(messages []brtypes.Message) *bedrockruntime.ConverseOutput {
	prompt := joinText(messages)
	answer := fmt.Sprintf(
		"[FAKE MODE]\n\n%s",
		groundedSummary(prompt),
	)
	slog.Debug("offline synthesis completed", "answer_bytes", len(answer))
	return fakeOutput(answer, prompt)
}

func fakeOutput(answer, prompt string) *bedrockruntime.ConverseOutput {
	in, out := fakeTokenCount(prompt), fakeTokenCount(answer)
	return &bedrockruntime.ConverseOutput{
		Output: &brtypes.ConverseOutputMemberMessage{
			Value: brtypes.Message{
				Role: brtypes.ConversationRoleAssistant,
				Content: []brtypes.ContentBlock{
					&brtypes.ContentBlockMemberText{Value: answer},
				},
			},
		},
		Usage: &brtypes.TokenUsage{
			InputTokens:  aws.Int32(in),
			OutputTokens: aws.Int32(out),
			TotalTokens:  aws.Int32(in + out),
		},
	}
}

// groundedSummary echoes back the most relevant non-empty context lines so the
// fake answer is provably grounded in retrieval without invoking an LLM.
func groundedSummary(prompt string) string {
	var b strings.Builder
	n := 0
	for _, line := range strings.Split(prompt, "\n") {
		l := strings.TrimSpace(line)
		if l == "" {
			continue
		}
		b.WriteString("- ")
		b.WriteString(l)
		b.WriteString("\n")
		n++
		if n >= 12 {
			break
		}
	}
	if b.Len() == 0 {
		return "No retrieved context."
	}
	return strings.TrimRight(b.String(), "\n")
}

func fakeTokenCount(text string) int32 {
	count := EstimateTokens(text)
	if count > math.MaxInt32 {
		return math.MaxInt32
	}
	if count < 0 {
		return 0
	}
	return int32(count)
}
