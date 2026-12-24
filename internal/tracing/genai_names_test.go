package tracing

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// The current OpenTelemetry names for a chat call are sent next to the older
// ones that backends still read, and the standard content names follow the same
// switch as the older ones.

type namesGenerator struct{}

func (namesGenerator) Generate(context.Context, llm.Request) (*llm.Response, error) {
	return &llm.Response{Text: "fixture-answer", StopReason: llm.StopEndTurn, Usage: &llm.Usage{InputTokens: 17, OutputTokens: 9}}, nil
}

func (g namesGenerator) Stream(ctx context.Context, r llm.Request, _ func(string) error) (*llm.Response, error) {
	return g.Generate(ctx, r)
}

type namesStreamConverser struct{ fixtureModelConverser }

func (c namesStreamConverser) ConverseStreamWithModelAndSystem(ctx context.Context, model, system string, messages []brtypes.Message, temperature float32, maxTokens int, _ func(string) error) (*bedrockruntime.ConverseOutput, error) {
	return c.ConverseWithModelAndSystem(ctx, model, system, messages, temperature, maxTokens)
}

type messageJSON struct {
	Role  string `json:"role"`
	Parts []struct {
		Type    string `json:"type"`
		Content string `json:"content"`
	} `json:"parts"`
}

func decodeMessages(t *testing.T, raw string) []messageJSON {
	t.Helper()
	var messages []messageJSON
	require.NoError(t, json.Unmarshal([]byte(raw), &messages), raw)
	return messages
}

func TestChatSpansCarryCurrentGenAINames(t *testing.T) {
	calls := map[string]func(context.Context, *testing.T, *tracetest.SpanRecorder, bool) sdktrace.ReadOnlySpan{
		"generator": func(ctx context.Context, t *testing.T, recorder *tracetest.SpanRecorder, stream bool) sdktrace.ReadOnlySpan {
			generator := WrapGenerator(namesGenerator{}, "openai")
			request := llm.Request{Model: "fixture-model", System: "fixture-system", Messages: []llm.Message{{Role: "user", Content: []llm.Content{{Text: "fixture-question"}}}}, MaxTokens: 80}
			var err error
			if stream {
				_, err = generator.Stream(ctx, request, func(string) error { return nil })
			} else {
				_, err = generator.Generate(ctx, request)
			}
			require.NoError(t, err)
			require.Len(t, recorder.Ended(), 1)
			return recorder.Ended()[0]
		},
		"converser": func(ctx context.Context, t *testing.T, recorder *tracetest.SpanRecorder, stream bool) sdktrace.ReadOnlySpan {
			converser, ok := WrapConverser(namesStreamConverser{}, "aws.bedrock", "default-model").(llm.StreamConverser)
			require.True(t, ok)
			messages := []brtypes.Message{{Role: brtypes.ConversationRoleUser, Content: []brtypes.ContentBlock{&brtypes.ContentBlockMemberText{Value: "fixture-question"}}}}
			var err error
			if stream {
				_, err = converser.ConverseStreamWithModelAndSystem(ctx, "fixture-model", "fixture-system", messages, 0.25, 80, func(string) error { return nil })
			} else {
				modelConverser, isModel := converser.(llm.ModelConverser)
				require.True(t, isModel)
				_, err = modelConverser.ConverseWithModelAndSystem(ctx, "fixture-model", "fixture-system", messages, 0.25, 80)
			}
			require.NoError(t, err)
			require.Len(t, recorder.Ended(), 1)
			return recorder.Ended()[0]
		},
	}
	for name, call := range calls {
		for _, capture := range []bool{false, true} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/capture=%t/stream=%t", name, capture, stream), func(t *testing.T) {
					span := call(WithContentCapture(t.Context(), capture), t, recordSpans(t), stream)
					attrs := spanAttrs(span)
					if stream {
						require.True(t, attrs["gen_ai.request.stream"].AsBool())
						require.True(t, attrs["gen_ai.request.streaming"].AsBool(), "the older name stays")
					} else {
						require.NotContains(t, attrs, "gen_ai.request.stream")
						require.NotContains(t, attrs, "gen_ai.request.streaming")
					}
					for _, key := range []string{"gen_ai.provider.name", "gen_ai.usage.input_tokens", "gen_ai.usage.output_tokens", "gen_ai.usage.prompt_tokens", "gen_ai.usage.completion_tokens"} {
						require.Contains(t, attrs, key)
					}
					content := []string{"gen_ai.system_instructions", "gen_ai.input.messages", "gen_ai.output.messages"}
					if !capture {
						for _, key := range content {
							require.NotContains(t, attrs, key)
						}
						for _, attr := range span.Attributes() {
							for _, text := range []string{"fixture-question", "fixture-system", "fixture-answer"} {
								require.NotContains(t, attr.Value.String(), text, string(attr.Key))
							}
						}
						return
					}
					var system []struct{ Type, Content string }
					require.NoError(t, json.Unmarshal([]byte(attrs["gen_ai.system_instructions"].AsString()), &system))
					require.Equal(t, []struct{ Type, Content string }{{"text", "fixture-system"}}, system)
					input := decodeMessages(t, attrs["gen_ai.input.messages"].AsString())
					require.Len(t, input, 1)
					require.Equal(t, "user", input[0].Role)
					require.Len(t, input[0].Parts, 1)
					require.Equal(t, "text", input[0].Parts[0].Type)
					require.Equal(t, "fixture-question", input[0].Parts[0].Content)
					output := decodeMessages(t, attrs["gen_ai.output.messages"].AsString())
					require.Len(t, output, 1)
					require.Equal(t, "assistant", output[0].Role)
					require.Len(t, output[0].Parts, 1)
					require.Equal(t, "text", output[0].Parts[0].Type)
					require.Equal(t, "fixture-answer", output[0].Parts[0].Content)
					require.Equal(t, "fixture-question", attrs["gen_ai.prompt.1.content"].AsString(), "the older names stay")
					require.Equal(t, "fixture-answer", attrs["gen_ai.completion.0.content"].AsString())
				})
			}
		}
	}
}

func TestChatSpanOmitsEmptySystemInstructions(t *testing.T) {
	recorder := recordSpans(t)
	request := llm.Request{Model: "fixture-model", Messages: []llm.Message{{Role: "user", Content: []llm.Content{{Text: "fixture-question"}}}}}
	_, err := WrapGenerator(namesGenerator{}, "openai").Generate(WithContentCapture(t.Context(), true), request)
	require.NoError(t, err)
	attrs := spanAttrs(recorder.Ended()[0])
	require.NotContains(t, attrs, "gen_ai.system_instructions")
	require.Equal(t, "fixture-question", decodeMessages(t, attrs["gen_ai.input.messages"].AsString())[0].Parts[0].Content)
}

func TestChatSpanKeepsTheOrderOfMessages(t *testing.T) {
	attrs := make(map[string]string)
	for _, attr := range promptAttributes("fixture-system", []chatMessage{{"user", "first"}, {"assistant", "second"}, {"user", "third"}}) {
		attrs[string(attr.Key)] = attr.Value.AsString()
	}
	input := decodeMessages(t, attrs["gen_ai.input.messages"])
	require.Len(t, input, 3)
	for i, want := range []chatMessage{{"user", "first"}, {"assistant", "second"}, {"user", "third"}} {
		require.Equal(t, want.role, input[i].Role)
		require.Equal(t, want.text, input[i].Parts[0].Content)
		require.Equal(t, want.role, attrs[fmt.Sprintf("gen_ai.prompt.%d.role", i+1)])
		require.Equal(t, want.text, attrs[fmt.Sprintf("gen_ai.prompt.%d.content", i+1)])
	}
}
