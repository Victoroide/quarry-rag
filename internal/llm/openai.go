package llm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"strings"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/metrics"
)

// OpenAIClient synthesizes text using an OpenAI-compatible chat endpoint.
type OpenAIClient struct {
	http            *OpenAIHTTPClient
	model           string
	sampling        string
	tokenLimitField string
	windows         contextWindows
}

// NewOpenAIClient creates a chat client from explicit provider configuration.
func NewOpenAIClient(cfg *config.Config) (*OpenAIClient, error) {
	transport, err := NewOpenAIHTTPClient(cfg.OpenAIBaseURL, cfg.OpenAIAPIKey, cfg.QueryConcurrency)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.OpenAIChatModel) == "" {
		return nil, errors.New("openai: chat model is required")
	}
	return &OpenAIClient{http: transport, model: cfg.OpenAIChatModel, sampling: cfg.OpenAIChatSampling, tokenLimitField: cfg.OpenAIChatTokenLimitField}, nil
}

// OpenAIDeployment identifies the endpoint and model used by this generator.
func (c *OpenAIClient) OpenAIDeployment() (base, model string) {
	return c.http.base, c.model
}

// openAIStreamBytesPerToken allows one SSE chunk for each output token. A server
// that streams its reasoning sends a chunk for each reasoning token as well.
const openAIStreamBytesPerToken = 1 << 10

type openAIMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// openAIRequest is a chat completion request. Temperature is nil when the
// client sends no sampling parameter, and exactly one of MaxTokens and
// MaxCompletionTokens is set.
type openAIRequest struct {
	Model               string               `json:"model"`
	Messages            []openAIMessage      `json:"messages"`
	Temperature         *float32             `json:"temperature,omitempty"`
	MaxTokens           int                  `json:"max_tokens,omitempty"`
	MaxCompletionTokens int                  `json:"max_completion_tokens,omitempty"`
	Stream              bool                 `json:"stream,omitempty"`
	StreamOptions       *openAIStreamOptions `json:"stream_options,omitempty"`
}
type openAIStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// openAIOutput is the part of a message or delta that the client reads. A refusal
// is the model's own text that it declines the request; it is not an answer, so
// only its presence is kept, and a value that is not text does not spoil the answer.
type openAIOutput struct {
	Content string          `json:"content"`
	Refusal json.RawMessage `json:"refusal"`
}

func (o openAIOutput) refused() bool { return len(o.Refusal) > len(`""`) && o.Refusal[0] == '"' }

type openAIResponse struct {
	Choices []struct {
		Index        int          `json:"index"`
		Message      openAIOutput `json:"message"`
		Delta        openAIOutput `json:"delta"`
		FinishReason string       `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		InputTokens  int32 `json:"prompt_tokens"`
		OutputTokens int32 `json:"completion_tokens"`
		TotalTokens  int32 `json:"total_tokens"`
	} `json:"usage"`
	Error json.RawMessage `json:"error"`
}

func (c *OpenAIClient) request(r Request, stream bool) (openAIRequest, error) {
	request := openAIRequest{Model: r.Model, Stream: stream}
	if request.Model == "" {
		request.Model = c.model
	}
	if c.sampling != config.OpenAIChatSamplingNone {
		temperature := r.Temperature
		request.Temperature = &temperature
	}
	limit := r.MaxTokens
	if limit <= 0 {
		limit = DefaultMaxTokens
	}
	if c.tokenLimitField == config.OpenAIChatTokenLimitMaxCompletionTokens {
		request.MaxCompletionTokens = limit
	} else {
		request.MaxTokens = limit
	}
	if stream {
		request.StreamOptions = &openAIStreamOptions{IncludeUsage: true}
	}
	if r.System != "" {
		request.Messages = append(request.Messages, openAIMessage{Role: "system", Content: r.System})
	}
	for _, message := range r.Messages {
		var text strings.Builder
		for _, block := range message.Content {
			if block.Qualifier != "" {
				return openAIRequest{}, errors.New("openai: Bedrock guardrail content is unsupported")
			}
			text.WriteString(block.Text)
		}
		request.Messages = append(request.Messages, openAIMessage{Role: message.Role, Content: text.String()})
	}
	return request, nil
}

func openAIStopReason(reason string) StopReason {
	switch reason {
	case "stop":
		return StopEndTurn
	case "length":
		return StopMaxTokens
	case "content_filter":
		return StopFiltered
	default:
		return StopReason(reason)
	}
}

func (r openAIResponse) usage() *Usage {
	if r.Usage == nil {
		return nil
	}
	return &Usage{InputTokens: r.Usage.InputTokens, OutputTokens: r.Usage.OutputTokens, total: r.Usage.TotalTokens}
}

// countTokens passes the reported usage to the metrics of the call.
func (r openAIResponse) countTokens(call *metrics.ModelCall) {
	if r.Usage != nil {
		call.Tokens(int64(r.Usage.InputTokens), int64(r.Usage.OutputTokens))
	}
}

func (r openAIResponse) hasError() bool { return len(r.Error) > 0 && string(r.Error) != "null" }

// openAIThrottleNames are the types and codes with which OpenAI documents a rate
// limit or an overloaded model, and the statuses 429 and 503 that compatible
// servers put in the code. Spend limits and exhausted credit are not among them,
// because waiting does not end them.
var openAIThrottleNames = map[string]bool{
	"429": true, "503": true,
	"rate_limit_error": true, "rate_limit_exceeded": true, "slow_down": true,
	"server_is_overloaded": true, "service_unavailable_error": true,
}

// failure turns the error object of a 200 answer into an error with the given
// text. The code decides the class, and the type only without a code, because one
// type can cover a short limit and spent credit. The provider's message stays out
// of the error, because it can hold content of the request.
func (r openAIResponse) failure(text string) error {
	var object struct {
		Type json.RawMessage `json:"type"`
		Code json.RawMessage `json:"code"`
	}
	if json.Unmarshal(r.Error, &object) != nil {
		return openAIFailure(text)
	}
	name := strings.Trim(string(object.Code), `"`)
	if name == "" || name == "null" {
		name = strings.Trim(string(object.Type), `"`)
	}
	if openAIThrottleNames[name] {
		return domain.ModelThrottled(errors.New(text + ": rate limit or overload"))
	}
	return openAIFailure(text)
}

// Sampling reports which sampling parameters a chat request carries: the
// temperature unless OPENAI_CHAT_SAMPLING is none, and never top_p. One setting
// covers every model this client sends to.
func (c *OpenAIClient) Sampling(string) (temperature, topP bool) {
	return c.sampling != config.OpenAIChatSamplingNone, false
}

// CountRequestInput counts serialized chat completion input tokens using an explicitly matched local tokenizer.
func (c *OpenAIClient) CountRequestInput(ctx context.Context, r Request) (CountResult, error) {
	if err := ctx.Err(); err != nil {
		return CountResult{}, err
	}
	model := r.Model
	if model == "" {
		model = c.model
	}
	tokens, method, err := countOpenAIChatTokens(ctx, model, r)
	if err != nil {
		return CountResult{}, err
	}
	return CountResult{InputTokens: tokens, Method: method}, nil
}

// Generate returns one completion and its usage, without transport retries.
func (c *OpenAIClient) Generate(ctx context.Context, r Request) (_ *Response, callErr error) {
	ctx, call := metrics.StartModelCall(ctx, metrics.PurposeAnswer, metrics.ModelConfigured)
	defer func() { call.End(ctx, callErr) }()
	request, err := c.request(r, false)
	if err != nil {
		return nil, err
	}
	var response openAIResponse
	if err := c.http.Decode(ctx, "/chat/completions", request, &response); err != nil {
		return nil, err
	}
	response.countTokens(call)
	if response.hasError() {
		return nil, response.failure("openai: error object in completion response")
	}
	if len(response.Choices) != 1 || response.Choices[0].Index != 0 || response.Choices[0].FinishReason == "" {
		return nil, openAIFailure("openai: invalid completion response")
	}
	choice := response.Choices[0]
	out := &Response{Text: withoutInlineReasoning(choice.Message.Content), StopReason: openAIStopReason(choice.FinishReason), Usage: response.usage()}
	out.PromptCut, out.EndedEarly = cutPrompt(r, out.Usage), endedEarly(r, out)
	if choice.Message.refused() && strings.TrimSpace(out.Text) == "" && out.StopReason == StopEndTurn {
		out.StopReason = StopRefused
	}
	return out, nil
}

// Stream delivers SSE deltas synchronously until a finish reason and DONE marker.
// Usage is optional because compatible servers may omit it; absent usage stays nil.
func (c *OpenAIClient) Stream(ctx context.Context, r Request, delta func(string) error) (_ *Response, callErr error) {
	if delta == nil {
		return nil, errors.New("openai: stream callback is required")
	}
	ctx, call := metrics.StartModelCall(ctx, metrics.PurposeAnswer, metrics.ModelConfigured)
	defer func() { call.End(ctx, callErr) }()
	delta = call.Delta(delta)
	request, err := c.request(r, true)
	if err != nil {
		return nil, err
	}
	response, err := c.http.Post(ctx, "/chat/completions", request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	media, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || media != "text/event-stream" {
		return nil, openAIFailure("openai: expected event stream")
	}
	streamLimit := max(int64(maxOpenAIResponseBytes), int64(max(request.MaxTokens, request.MaxCompletionTokens))*openAIStreamBytesPerToken)
	scanner := bufio.NewScanner(io.LimitReader(response.Body, streamLimit+1))
	scanner.Buffer(make([]byte, 4096), 1<<20)
	var text, event strings.Builder
	out := &Response{}
	done, refused := false, false
	// The size limit counts the content that the server sends, reasoning included.
	var received int
	var filter reasoningFilter
	// emit delivers text that is certain to belong to the answer.
	emit := func(answer string) error {
		if answer == "" {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := delta(answer); err != nil {
			return err
		}
		text.WriteString(answer)
		return nil
	}
	dispatch := func() error {
		if event.Len() == 0 {
			return nil
		}
		data := strings.TrimSuffix(event.String(), "\n")
		event.Reset()
		if data == "[DONE]" {
			if out.StopReason == "" {
				return openAIFailure("openai: incomplete response stream")
			}
			if refused && strings.TrimSpace(text.String()) == "" && out.StopReason == StopEndTurn {
				out.StopReason = StopRefused
			}
			done = true
			return nil
		}
		var chunk openAIResponse
		if json.Unmarshal([]byte(data), &chunk) != nil {
			return openAIFailure("openai: invalid stream event")
		}
		if chunk.hasError() {
			return chunk.failure("openai: upstream stream error")
		}
		if chunk.Usage != nil {
			out.Usage = chunk.usage()
			chunk.countTokens(call)
		}
		if len(chunk.Choices) > 1 {
			return openAIFailure("openai: invalid stream choices")
		}
		for _, choice := range chunk.Choices {
			if choice.Index != 0 || (out.StopReason != "" && (choice.Delta.Content != "" || choice.FinishReason != "")) {
				return openAIFailure("openai: invalid stream sequence")
			}
			refused = refused || choice.Delta.refused()
			if choice.Delta.Content != "" {
				// The stream limit leaves room for reasoning chunks, which are not
				// kept. The content is bounded like a response, so a block of
				// reasoning inside it counts as well, and is not kept either.
				if received+len(choice.Delta.Content) > maxOpenAIResponseBytes {
					return openAIFailure("openai: answer exceeds size limit")
				}
				received += len(choice.Delta.Content)
				if err := emit(filter.write(choice.Delta.Content)); err != nil {
					return err
				}
			}
			if choice.FinishReason != "" {
				out.StopReason = openAIStopReason(choice.FinishReason)
				// No content follows a finish reason, so the held text is answer.
				if err := emit(filter.flush()); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		line := scanner.Text()
		if line == "" {
			if err := dispatch(); err != nil {
				return nil, err
			}
			if done {
				out.Text = text.String()
				out.PromptCut, out.EndedEarly = cutPrompt(r, out.Usage), endedEarly(r, out)
				return out, nil
			}
		} else if value, ok := strings.CutPrefix(line, "data:"); ok {
			value = strings.TrimPrefix(value, " ")
			if event.Len()+len(value) > 1<<20 {
				return nil, openAIFailure("openai: stream event exceeds size limit")
			}
			event.WriteString(value)
			event.WriteByte('\n')
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if scanner.Err() != nil {
		return nil, openAIFailure("openai: stream read failed")
	}
	return nil, openAIFailure("openai: incomplete response stream")
}
