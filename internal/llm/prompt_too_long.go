package llm

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/aws/smithy-go"
)

// openAIPromptTooLongMessages are the refusals of servers that send no code or type
// of their own for a prompt that is too long: vLLM in several releases, and Ollama
// with the template of the model and with its own. The match is at the beginning,
// because another message can quote the request.
var openAIPromptTooLongMessages = regexp.MustCompile(`^(?:` + strings.Join([]string{
	`This model's maximum context length is [0-9]+ tokens\. However, `,
	`'max_tokens' or 'max_completion_tokens' is too large: [0-9]+\. This model's maximum context length is [0-9]+ tokens and your request has [0-9]+ input tokens `,
	`Input length \([0-9]+\) exceeds model's maximum context length \([0-9]+\)`,
	`request \([0-9]+ tokens\) exceeds the available context size \([0-9]+ tokens\)`,
	`You passed [0-9]+ input (?:tokens|characters) and requested [0-9]+ output tokens\. However, the model's context length is only [0-9]+ tokens`,
	`the prompt is longer than the context length currently available to the model`,
}, "|") + `)`)

// openAIPromptTooLong reports whether a server refused a chat request because the
// prompt does not fit the context window. It reads the body, whose text goes nowhere
// else, because it can hold content of the request.
func openAIPromptTooLong(response *http.Response) bool {
	if response.StatusCode != http.StatusBadRequest {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxOpenAIErrorBytes+1))
	if err != nil || len(body) > maxOpenAIErrorBytes {
		return false
	}
	// A code is a text or a number.
	type refusal struct {
		Code    json.RawMessage `json:"code"`
		Type    string          `json:"type"`
		Message string          `json:"message"`
	}
	// Earlier releases of vLLM send the fields without the error object.
	var payload struct {
		refusal
		Error *refusal `json:"error"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	sent := payload.refusal
	if payload.Error != nil {
		sent = *payload.Error
	}
	return string(sent.Code) == `"context_length_exceeded"` || // OpenAI
		sent.Type == "exceed_context_size_error" || // llama.cpp
		openAIPromptTooLongMessages.MatchString(sent.Message)
}

// bedrockPromptTooLongMessages are parts of the validation errors for a prompt that is
// too long. Bedrock has no code for them, and passes on the words of the model: Claude
// (the first two), Nova, and Llama with most other open models.
var bedrockPromptTooLongMessages = []string{
	"Input is too long for requested model",
	"prompt is too long",
	"Input Tokens Exceeded",
	"This model's maximum context length is",
}

// bedrockPromptTooLong reports whether Bedrock refused a request because the prompt
// does not fit the context window, in the answer or in an event of the stream.
func bedrockPromptTooLong(err error) bool {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) || apiErr.ErrorCode() != "ValidationException" {
		return false
	}
	for _, part := range bedrockPromptTooLongMessages {
		if strings.Contains(apiErr.ErrorMessage(), part) {
			return true
		}
	}
	return false
}
