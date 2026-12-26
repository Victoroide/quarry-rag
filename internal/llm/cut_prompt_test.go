package llm

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/stretchr/testify/require"
)

// A cut prompt has at most half the tokens of the context window. The numbers of a
// whole prompt are the lowest ones of ten tokenizers, for each estimated token: 0.68
// in English, 0.57 in Japanese and 0.31 in Thai.
func TestAPromptThatTheServerCutIsNoticed(t *testing.T) {
	const window = 4096
	half := func(int) int { return window/2 + 3 }
	lowest := func(rate float64) func(int) int {
		return func(estimate int) int { return int(rate * float64(estimate)) }
	}
	fill := func(text string, tokens int) string {
		return strings.Repeat(text, tokens/EstimateTokens(text)+1)
	}
	english := fill("The archive opens at nine and closes at five. ", 4600)
	for _, tc := range []struct {
		name, prompt string
		reported     func(estimate int) int
		cut          bool
	}{
		{"English, whole", english, lowest(.68), false},
		{"English, cut", english, half, true},
		{"Japanese, whole", fill("公文書館は九時に開く。", 4600), lowest(.57), false},
		{"Japanese, cut", fill("公文書館は九時に開く。", 4600), half, true},
		{"Korean, cut", fill("기록관은아홉시에연다", 4600), half, true},
		{"Thai, whole", fill("หอจดหมายเหตุเปิดเก้าโมง", 4600), lowest(.31), false},
		{"Thai, cut to a quarter of what is likely", fill("หอจดหมายเหตุเปิดเก้าโมง", 4600), lowest(.1), true},
		{"Greek with four tokens for each estimated one, whole", fill("Το αρχείο ανοίγει στις εννέα. ", 4600), lowest(4), false},
		{"long runs of one character", strings.Repeat("Total"+strings.Repeat(".", 200)+strings.Repeat(" ", 200)+"17\n", 50), func(int) int { return 50 * 8 }, false},
		{"short prompt that fits", fill("The archive opens at nine. ", 600), half, false},
		{"no count", english, func(int) int { return 0 }, false},
		{"count that makes no sense", english, func(int) int { return -5 }, false},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				usage := fmt.Sprintf(`"usage":{"prompt_tokens":%d,"completion_tokens":2}`, tc.reported(EstimateTokens(tc.prompt)))
				client := openAITestClient(t, func(w http.ResponseWriter, _ *http.Request) { answerWithUsage(w, stream, usage) }, "")
				request := chatRequest()
				request.Messages[0].Content = []Content{{Text: tc.prompt}}
				require.Equal(t, tc.cut, askForCut(t, client, request, stream))
			})
		}
	}
}

// The instructions are part of the prompt. A server that reuses a prompt it has read
// still reports all of its tokens, and the reused ones in a field of their own.
func TestTheWholeRequestCountsForACutPrompt(t *testing.T) {
	text := strings.Repeat("The archive opens at nine and closes at five. ", 400)
	for _, stream := range []bool{false, true} {
		for reported, cut := range map[int]bool{2050: true, 4000: false} {
			t.Run(fmt.Sprintf("%d/stream=%t", reported, stream), func(t *testing.T) {
				usage := fmt.Sprintf(`"usage":{"prompt_tokens":%d,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":%d}}`, reported, reported-1)
				client := openAITestClient(t, func(w http.ResponseWriter, _ *http.Request) { answerWithUsage(w, stream, usage) }, "")
				request := chatRequest()
				request.System = text
				require.Equal(t, cut, askForCut(t, client, request, stream))
			})
		}
	}
}

func answerWithUsage(w http.ResponseWriter, stream bool, usage string) {
	if !stream {
		_, _ = fmt.Fprintf(w, `{"choices":[{"index":0,"message":{"content":"answer"},"finish_reason":"stop"}],%s}`, usage)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"answer\"},\"finish_reason\":\"stop\"}]}\n\ndata: {\"choices\":[],%s}\n\ndata: [DONE]\n\n", usage)
}

func askForCut(t *testing.T, client *OpenAIClient, request Request, stream bool) bool {
	t.Helper()
	ask := client.Generate
	if stream {
		ask = func(ctx context.Context, r Request) (*Response, error) {
			return client.Stream(ctx, r, func(string) error { return nil })
		}
	}
	out, err := ask(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, "answer", out.Text)
	return out.PromptCut
}

// A length stop below the limit of the request is told apart from one at the limit.
func TestAnswerThatEndedEarly(t *testing.T) {
	for _, tc := range []struct {
		finish string
		usage  string
		want   bool
	}{
		{"length", `{"prompt_tokens":3800,"completion_tokens":296}`, true},
		{"length", `{"prompt_tokens":3800,"completion_tokens":296,"total_tokens":4096}`, true},
		{"length", `{"prompt_tokens":3800,"completion_tokens":296,"total_tokens":4824}`, false}, // reasoning that is not counted
		{"length", `{"prompt_tokens":3000,"completion_tokens":1024}`, false},
		{"length", `{"prompt_tokens":3000,"completion_tokens":1021}`, false},
		{"length", `{"prompt_tokens":3800}`, false},
		{"length", `null`, false},
		{"stop", `{"prompt_tokens":3800,"completion_tokens":296}`, false},
	} {
		for _, stream := range []bool{false, true} {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Text\"},\"finish_reason\":%q}]}\n\ndata: {\"choices\":[],\"usage\":%s}\n\ndata: [DONE]\n\n", tc.finish, tc.usage)
					return
				}
				_, _ = fmt.Fprintf(w, `{"choices":[{"index":0,"message":{"content":"Text"},"finish_reason":%q}],"usage":%s}`, tc.finish, tc.usage)
			}))
			client, err := NewOpenAIClient(&config.Config{OpenAIBaseURL: server.URL, OpenAIChatModel: "chat"})
			require.NoError(t, err)
			var out *Response
			if stream {
				out, err = client.Stream(t.Context(), Request{MaxTokens: 1024}, func(string) error { return nil })
			} else {
				out, err = client.Generate(t.Context(), Request{MaxTokens: 1024})
			}
			server.Close()
			require.NoError(t, err)
			require.Equal(t, tc.want, out.EndedEarly, "%s %s stream=%t", tc.finish, tc.usage, stream)
		}
	}
}
