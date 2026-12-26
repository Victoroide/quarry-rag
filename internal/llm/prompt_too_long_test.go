package llm

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

const ollamaRefusal = `{"error":{"message":"request (5012 tokens) exceeds the available context size (4096 tokens), try increasing it","type":"invalid_request_error","param":null,"code":null}}`

func requirePromptTooLong(t *testing.T, want bool, err error) {
	t.Helper()
	require.Error(t, err)
	require.Equal(t, want, errors.Is(err, domain.ErrPromptTooLong), "%v", err)
	if want {
		require.ErrorIs(t, err, domain.ErrModelRejected, "a refusal for length stays a refusal")
	}
}

// The bodies are the ones that the servers send in their own source or tests.
func TestOpenAIPromptTooLong(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"OpenAI", 400, `{"error":{"message":"Your input exceeds the context window of this model.","type":"invalid_request_error","param":"messages","code":"context_length_exceeded"}}`, true},
		{"llama.cpp", 400, `{"error":{"code":400,"message":"request (5012 tokens) exceeds the available context size (4096 tokens), try increasing it","type":"exceed_context_size_error","n_prompt_tokens":5012,"n_ctx":4096}}`, true},
		{"Ollama with the template of the model", 400, ollamaRefusal, true},
		{"Ollama with a template of its own", 400, `{"error":{"message":"the prompt is longer than the context length currently available to the model; shorten the prompt, adjust the context length in settings, or use a model with a longer context length","type":"invalid_request_error","param":null,"code":null}}`, true},
		{"vLLM, prompt", 400, `{"error":{"message":"This model's maximum context length is 4096 tokens. However, your prompt contains at least 4097 input tokens, which exceeds this limit even without any output tokens. Please reduce the length of the input prompt.","type":"BadRequestError","param":"input_tokens","code":400}}`, true},
		{"vLLM, prompt and output", 400, `{"error":{"message":"'max_tokens' or 'max_completion_tokens' is too large: 1024. This model's maximum context length is 4096 tokens and your request has 3500 input tokens (1024 > 4096 - 3500).","type":"BadRequestError","param":"max_tokens","code":400}}`, true},
		{"vLLM, other check", 400, `{"error":{"message":"Input length (5012) exceeds model's maximum context length (4096).","type":"BadRequestError","param":null,"code":400}}`, true},
		{"vLLM 0.16 and 0.17", 400, `{"error":{"message":"You passed 4940 input tokens and requested 1024 output tokens. However, the model's context length is only 4096 tokens, resulting in a maximum input length of 3072 tokens. Please reduce the length of the input prompt.","type":"BadRequestError","param":"input_tokens","code":400}}`, true},
		{"vLLM 0.16 and 0.17, characters", 400, `{"error":{"message":"You passed 90000 input characters and requested 1024 output tokens. However, the model's context length is only 4096 tokens, resulting in a maximum input length of 3072 tokens (at most 80000 characters). Please reduce the length of the input prompt.","type":"BadRequestError","param":"input_text","code":400}}`, true},
		{"vLLM before the error object", 400, `{"object":"error","message":"This model's maximum context length is 4096 tokens. However, you requested 6036 tokens (5012 in the messages, 1024 in the completion). Please reduce the length of the messages or completion.","type":"BadRequestError","param":null,"code":400}`, true},

		{"unknown model", 400, `{"error":{"message":"model not found","type":"invalid_request_error","code":"model_not_found"}}`, false},
		{"output limit alone", 400, `{"error":{"message":"max_tokens=9000 cannot be greater than max_model_len=8192. Please request fewer output tokens.","type":"BadRequestError","param":"max_tokens","code":400}}`, false},
		{"length named inside another message", 400, `{"error":{"message":"Invalid message: \"This model's maximum context length is 4096 tokens. However, \"","type":"invalid_request_error","code":null}}`, false},
		{"code in another place", 400, `{"error":{"message":"context_length_exceeded","type":"invalid_request_error","code":null}}`, false},
		{"another status", 404, ollamaRefusal, false},
		{"throttled", 429, ollamaRefusal, false},
		{"server failure", 500, ollamaRefusal, false},
		{"no JSON", 400, `<html>Bad Request</html>`, false},
		{"text as error", 400, `{"error":"request (5012 tokens) exceeds the available context size (4096 tokens)"}`, false},
		{"empty", 400, ``, false},
		{"too large to read", 400, ollamaRefusal + strings.Repeat(" ", maxOpenAIErrorBytes), false},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = fmt.Fprint(w, tc.body)
				}))
				defer server.Close()
				client, err := NewOpenAIClient(&config.Config{OpenAIBaseURL: server.URL, OpenAIChatModel: "chat"})
				require.NoError(t, err)
				if stream {
					_, err = client.Stream(t.Context(), Request{}, func(string) error { return nil })
				} else {
					_, err = client.Generate(t.Context(), Request{})
				}
				requirePromptTooLong(t, tc.want, err)
				require.Contains(t, err.Error(), fmt.Sprintf("openai: HTTP status %d", tc.status))
				for _, private := range []string{"tokens", "context", "model's"} {
					require.NotContains(t, err.Error(), private, "the text of the server stays out of the error")
				}
			})
		}
	}
}

// Only an answer is repeated with a shorter prompt.
func TestOpenAIPromptTooLongIsNotReadForOtherPaths(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprint(w, ollamaRefusal)
	}))
	defer server.Close()
	client, err := NewOpenAIHTTPClient(server.URL, "", 1)
	require.NoError(t, err)
	for _, path := range []string{"/embeddings", RerankPath} {
		var result any
		requirePromptTooLong(t, false, client.Decode(t.Context(), path, struct{}{}, &result))
	}
}

func TestBedrockPromptTooLong(t *testing.T) {
	const relayed = "The model returned the following errors: "
	for _, tc := range []struct {
		name, code, message string
		want                bool
	}{
		{"Claude", "ValidationException", "Input is too long for requested model.", true},
		{"newer Claude", "ValidationException", relayed + "prompt is too long: 205000 tokens > 200000 maximum", true},
		{"Nova", "ValidationException", relayed + "Input Tokens Exceeded: Number of input tokens exceeds maximum length. Please update the input to try again.", true},
		{"Llama and other open models", "ValidationException", relayed + "This model's maximum context length is 8192 tokens. Please reduce the length of the prompt", true},
		{"output limit alone", "ValidationException", "The maximum tokens you requested exceeds the model limit of 4096.", false},
		{"unknown model", "ValidationException", "The provided model identifier is invalid.", false},
		{"another error", "AccessDeniedException", "Input is too long for requested model.", false},
		{"throttled", "ThrottlingException", "Too many tokens, please wait before trying again.", false},
	} {
		payload := fmt.Sprintf(`{"message":%q}`, tc.message)
		refuse := func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Amzn-Errortype", tc.code)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, payload)
		}
		t.Run(tc.name+"/converse", func(t *testing.T) {
			client, _ := bedrockRejectionClient(t, 1, refuse)
			_, err := client.ConverseWithModelAndSystem(t.Context(), "routed", "", rejectionMessages(), 0, 0)
			requirePromptTooLong(t, tc.want, err)
			require.Contains(t, err.Error(), tc.message)
		})
		t.Run(tc.name+"/stream", func(t *testing.T) {
			client, _ := bedrockRejectionClient(t, 1, refuse)
			_, err := client.ConverseStreamWithModelAndSystem(t.Context(), "routed", "", rejectionMessages(), 0, 0, func(string) error { return nil })
			requirePromptTooLong(t, tc.want, err)
		})
		if tc.code != "ValidationException" {
			continue
		}
		// Nova and Llama open the stream and refuse in an event.
		t.Run(tc.name+"/event", func(t *testing.T) {
			client, _ := bedrockRejectionClient(t, 1, exceptionStreamWith(t, false, "validationException", payload))
			_, err := client.ConverseStreamWithModelAndSystem(t.Context(), "routed", "", rejectionMessages(), 0, 0, func(string) error { return nil })
			requirePromptTooLong(t, tc.want, err)
		})
	}
}
