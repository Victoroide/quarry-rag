package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
)

func openAITestClient(t *testing.T, handler http.HandlerFunc, key string) *OpenAIClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := NewOpenAIClient(&config.Config{OpenAIBaseURL: server.URL + "/v1/", OpenAIAPIKey: key, OpenAIChatModel: "chat"})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func chatRequest() Request {
	return Request{Model: "chat", System: "instructions", Messages: []Message{{Role: "user", Content: []Content{{Text: "question"}}}}, Temperature: .2, MaxTokens: 100}
}

func TestOpenAIChat(t *testing.T) {
	for _, key := range []string{"", "synthetic-key"} {
		t.Run(fmt.Sprint(key != ""), func(t *testing.T) {
			client := openAITestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" || r.Header.Get("Content-Type") != "application/json" {
					t.Error("incorrect request")
				}
				wantAuth := ""
				if key != "" {
					wantAuth = "Bearer " + key
				}
				if r.Header.Get("Authorization") != wantAuth {
					t.Error("incorrect authorization")
				}
				var body struct {
					Model       string
					Messages    []struct{ Role, Content string }
					Temperature float32
					MaxTokens   int `json:"max_tokens"`
					Stream      bool
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if body.Model != "chat" || len(body.Messages) != 2 || body.Messages[0].Role != "system" || body.Messages[0].Content != "instructions" || body.Messages[1].Content != "question" || body.MaxTokens != 100 || body.Temperature != .2 || body.Stream {
					t.Errorf("incorrect body: %+v", body)
				}
				_, _ = fmt.Fprint(w, `{"choices":[{"index":0,"message":{"content":"answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":9,"completion_tokens":2}}`)
			}, key)
			out, err := client.Generate(context.Background(), chatRequest())
			if err != nil {
				t.Fatal(err)
			}
			if out.Text != "answer" || out.StopReason != StopEndTurn || out.Usage == nil || out.Usage.InputTokens != 9 || out.Usage.OutputTokens != 2 {
				t.Fatalf("unexpected result: %+v", out)
			}
		})
	}
}

func TestOpenAIStream(t *testing.T) {
	client := openAITestClient(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Stream  bool
			Options struct {
				IncludeUsage bool `json:"include_usage"`
			} `json:"stream_options"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if !body.Stream || !body.Options.IncludeUsage {
			t.Error("streaming and usage must be requested")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, ": heartbeat\r\ndata: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ans\"}}]}\r\n\r\n")
		w.(http.Flusher).Flush()
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"wer\"},\"finish_reason\":\"length\"}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n")
	}, "")
	var deltas []string
	out, err := client.Stream(context.Background(), chatRequest(), func(s string) error { deltas = append(deltas, s); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(deltas, []string{"ans", "wer"}) || out.Text != "answer" || out.StopReason != StopMaxTokens || out.Usage == nil || out.Usage.OutputTokens != 2 {
		t.Fatalf("unexpected stream: %+v, %+v", out, deltas)
	}
}

func TestOpenAIStreamFailures(t *testing.T) {
	for _, tc := range []struct {
		name, events string
		callback     bool
		want         string
	}{
		{"truncated", "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n", false, "incomplete"},
		{"no finish", "data: [DONE]\n\n", false, "incomplete"},
		{"malformed", "data: private-invalid-json\n\n", false, "invalid"},
		{"upstream error", "data: {\"error\":{\"message\":\"private\"}}\n\n", false, "error"},
		{"callback", "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n", true, "callback"},
		{"content after finish", "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"answer\"},\"finish_reason\":\"stop\"}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"extra\"}}]}\n\ndata: [DONE]\n\n", false, "invalid stream sequence"},
		{"second finish", "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"answer\"},\"finish_reason\":\"stop\"}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", false, "invalid stream sequence"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := openAITestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, tc.events)
			}, "")
			callbackErr := errors.New("callback")
			_, err := client.Stream(context.Background(), chatRequest(), func(string) error {
				if tc.callback {
					return callbackErr
				}
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "private") {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.callback && !errors.Is(err, callbackErr) {
				t.Fatal("callback identity lost")
			}
			// The callback writes to the client, so its error is not a provider failure.
			if errors.Is(err, domain.ErrModelFailed) == tc.callback {
				t.Fatalf("incorrect failure mark: %v", err)
			}
		})
	}
}

func TestOpenAIStreamAnnotationAfterFinish(t *testing.T) {
	client := openAITestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"answer\"},\"finish_reason\":\"stop\"}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":null}]}\n\ndata: [DONE]\n\n")
	}, "")
	var deltas []string
	out, err := client.Stream(t.Context(), chatRequest(), func(s string) error { deltas = append(deltas, s); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if out.Text != "answer" || out.StopReason != StopEndTurn || !reflect.DeepEqual(deltas, []string{"answer"}) {
		t.Fatalf("unexpected annotated stream: %+v, %+v", out, deltas)
	}
}

func TestOpenAIHTTPFailures(t *testing.T) {
	for _, code := range []int{429, 503, 408, 504, 409, 502, 401, 500} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			client := openAITestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(code)
				_, _ = fmt.Fprint(w, "private response with credentials")
			}, "synthetic-key")
			for _, stream := range []bool{false, true} {
				var err error
				if stream {
					_, err = client.Stream(context.Background(), chatRequest(), func(string) error { return nil })
				} else {
					_, err = client.Generate(context.Background(), chatRequest())
				}
				if err == nil || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "synthetic-key") {
					t.Fatalf("unsafe error: %v", err)
				}
				if errors.Is(err, domain.ErrUpstreamThrottled) != (code == 429 || code == 503) {
					t.Fatalf("incorrect throttle mapping: %v", err)
				}
				if errors.Is(err, domain.ErrUpstreamTimeout) != (code == 408 || code == 504) {
					t.Fatalf("incorrect timeout mapping: %v", err)
				}
				// A refused request has its own class, and throttling and timeouts keep theirs.
				failed := code != 429 && code != 503 && code != 408 && code != 504 && code != 401
				if errors.Is(err, domain.ErrModelFailed) != failed {
					t.Fatalf("incorrect failure mark: %v", err)
				}
			}
		})
	}
}

func TestOpenAIHTTPOversizedAnswers(t *testing.T) {
	t.Run("response", func(t *testing.T) {
		client := openAITestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"`+strings.Repeat("a", maxOpenAIResponseBytes)+`"}}]}`)
		}, "")
		_, err := client.Generate(context.Background(), chatRequest())
		if err == nil || !errors.Is(err, domain.ErrModelFailed) || !strings.Contains(err.Error(), "response exceeds size limit") {
			t.Fatalf("oversized response not marked: %v", err)
		}
	})
	t.Run("stream event", func(t *testing.T) {
		client := openAITestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			// Two lines of one event pass the scanner and together exceed the event bound.
			part := "data: " + strings.Repeat("a", 600<<10) + "\n"
			_, _ = io.WriteString(w, part+part+"\n")
		}, "")
		_, err := client.Stream(context.Background(), chatRequest(), func(string) error { return nil })
		if err == nil || !errors.Is(err, domain.ErrModelFailed) || !strings.Contains(err.Error(), "stream event exceeds size limit") {
			t.Fatalf("oversized stream event not marked: %v", err)
		}
	})
}

func TestOpenAIStreamCancellation(t *testing.T) {
	client := openAITestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}, "")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := client.Stream(ctx, chatRequest(), func(string) error { return nil })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline, got %v", err)
	}
}

func TestOpenAIModelRouting(t *testing.T) {
	cfg := &config.Config{LLMProvider: "openai", OpenAIChatModel: "chat", SynthesisModel: "hybrid", BedrockPrimaryModel: "primary", BedrockFallbackModel: "fallback"}
	for _, tokens := range []int{10, NovaMicroSafeContextLimit} {
		model, _ := Route(cfg, RoutingRequest{ContextTokens: tokens, MultiNeed: true})
		if model != "chat" {
			t.Fatalf("wrong provider model: %s", model)
		}
	}
}

func TestOpenAICompatibleStreamWithoutUsage(t *testing.T) {
	client := openAITestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"answer\"},\"finish_reason\":\"content_filter\"}]}\n\ndata: [DONE]\n\n")
	}, "")
	out, err := client.Stream(t.Context(), chatRequest(), func(string) error { return nil })
	if err != nil || out.Usage != nil || out.StopReason != StopFiltered {
		t.Fatalf("unexpected optional usage result: %+v %v", out, err)
	}
}

func TestOpenAIDoesNotFollowRedirects(t *testing.T) {
	received := false
	destination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { received = true }))
	defer destination.Close()
	client := openAITestClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
	}, "synthetic-key")
	_, err := client.Generate(t.Context(), chatRequest())
	if err == nil || received {
		t.Fatalf("redirect forwarded credentials: received=%v error=%v", received, err)
	}
}

func TestOpenAIMalformedCompletions(t *testing.T) {
	for _, body := range []string{`private-invalid-json`, `{"error":{"message":"private"}}`, `{"choices":[]}`, `{"choices":[{"index":0,"message":{"content":"private"}}]}`, `{"choices":[{"index":1,"message":{"content":"private"},"finish_reason":"stop"}]}`} {
		client := openAITestClient(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, body) }, "")
		_, err := client.Generate(t.Context(), chatRequest())
		if err == nil || strings.Contains(err.Error(), "private") {
			t.Fatalf("invalid or unsafe error: %v", err)
		}
	}
}

func TestOpenAIStreamDeliversBeforeCompletion(t *testing.T) {
	delivered := make(chan struct{})
	client := openAITestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"first\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-delivered:
		case <-r.Context().Done():
			return
		}
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}, "")
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	out, err := client.Stream(ctx, chatRequest(), func(string) error { close(delivered); return nil })
	if err != nil || out.Text != "first" {
		t.Fatalf("stream did not deliver incrementally: %+v %v", out, err)
	}
}

func TestOpenAIStreamCallbackClosesBody(t *testing.T) {
	closed := make(chan struct{})
	client := openAITestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"first\"}}]}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(closed)
	}, "")
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	callbackErr := errors.New("stop consuming")
	_, err := client.Stream(ctx, chatRequest(), func(string) error { return callbackErr })
	if !errors.Is(err, callbackErr) {
		t.Fatalf("callback error lost: %v", err)
	}
	select {
	case <-closed:
	case <-ctx.Done():
		t.Fatal("upstream body was not closed after callback error")
	}
}

// refusingTransport models a stack that refuses the first stream and reopens
// the request body for another send only when the request makes that possible.
type refusingTransport struct {
	sends  int
	bodies []string
}

func (t *refusingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.sends++
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	_ = r.Body.Close()
	t.bodies = append(t.bodies, string(body))
	if t.sends > 1 {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}")), Header: make(http.Header), Request: r}, nil
	}
	if r.GetBody == nil {
		return nil, errors.New("stream refused")
	}
	fresh, err := r.GetBody()
	if err != nil {
		return nil, err
	}
	retry := r.Clone(r.Context())
	retry.Body = fresh
	return t.RoundTrip(retry)
}

func refusingClient(t *testing.T) (*OpenAIHTTPClient, *refusingTransport) {
	t.Helper()
	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	client, err := NewOpenAIHTTPClient(server.URL, "", 1)
	if err != nil {
		t.Fatal(err)
	}
	transport := &refusingTransport{}
	client.client.Transport = transport
	return client, transport
}

func TestOpenAIEvidenceCheckedRequestsAreNotReplayedByTheTransport(t *testing.T) {
	payload := map[string]string{"message": "evidence"}
	t.Run("ordinary requests keep transport retries", func(t *testing.T) {
		client, transport := refusingClient(t)
		response, err := client.Post(t.Context(), "/chat/completions", payload)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if transport.sends != 2 || transport.bodies[0] != transport.bodies[1] || transport.bodies[0] == "" {
			t.Fatalf("ordinary retry changed: sends=%d bodies=%q", transport.sends, transport.bodies)
		}
	})
	t.Run("checked requests send once per check", func(t *testing.T) {
		client, transport := refusingClient(t)
		checks := 0
		ctx := domain.WithEvidenceCheck(t.Context(), func(context.Context) error { checks++; return nil })
		refused, err := client.Post(ctx, "/chat/completions", payload)
		if err == nil {
			_ = refused.Body.Close()
			t.Fatal("refused stream was replayed below the evidence check")
		}
		if transport.sends != 1 || checks != 1 {
			t.Fatalf("checked request escaped its check: sends=%d checks=%d", transport.sends, checks)
		}
		response, err := client.Post(ctx, "/chat/completions", payload)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if transport.sends != 2 || checks != 2 || transport.bodies[1] != transport.bodies[0] {
			t.Fatalf("application retry did not repeat the check: sends=%d checks=%d bodies=%q", transport.sends, checks, transport.bodies)
		}
	})
}

func TestOpenAIRequestParameters(t *testing.T) {
	const prefix = `{"model":"%s","messages":[{"role":"system","content":"instructions"},{"role":"user","content":"question"}]`
	type settings struct{ sampling, limitField string }
	defaults := []settings{
		{"", ""},
		{config.OpenAIChatSamplingTemperature, config.OpenAIChatTokenLimitMaxTokens},
	}
	synthesis := Request{System: "instructions", Messages: []Message{{Role: "user", Content: []Content{{Text: "question"}}}}, Temperature: .2, MaxTokens: 1024}
	for _, tc := range []struct {
		name     string
		models   []string
		settings []settings
		request  func(Request) Request
		tail     string
	}{
		{
			name:     "default request is unchanged",
			models:   []string{"gpt-4o-2024-08-06", "gpt-4o-mini-2024-07-18", "gpt-4-0613", "gpt-5.4", "llama3.1:8b"},
			settings: defaults,
			request:  func(r Request) Request { return r },
			tail:     `,"temperature":0.2,"max_tokens":1024`,
		},
		{
			name:     "explicit zero temperature and no limit",
			models:   []string{"gpt-4o-2024-08-06", "llama3.1:8b"},
			settings: defaults,
			request:  func(r Request) Request { r.Temperature, r.MaxTokens = 0, 0; return r },
			tail:     `,"temperature":0,"max_tokens":4096`,
		},
		{
			name:     "sampling none",
			models:   []string{"gpt-5.4", "llama3.1:8b"},
			settings: []settings{{config.OpenAIChatSamplingNone, ""}, {config.OpenAIChatSamplingNone, config.OpenAIChatTokenLimitMaxTokens}},
			request:  func(r Request) Request { return r },
			tail:     `,"max_tokens":1024`,
		},
		{
			name:     "sampling none ignores a request temperature of zero",
			models:   []string{"gpt-5.4"},
			settings: []settings{{config.OpenAIChatSamplingNone, ""}},
			request:  func(r Request) Request { r.Temperature = 0; return r },
			tail:     `,"max_tokens":1024`,
		},
		{
			name:     "max_completion_tokens",
			models:   []string{"gpt-5.4", "llama3.1:8b"},
			settings: []settings{{"", config.OpenAIChatTokenLimitMaxCompletionTokens}, {config.OpenAIChatSamplingTemperature, config.OpenAIChatTokenLimitMaxCompletionTokens}},
			request:  func(r Request) Request { return r },
			tail:     `,"temperature":0.2,"max_completion_tokens":1024`,
		},
		{
			name:     "max_completion_tokens without a limit",
			models:   []string{"gpt-5.4"},
			settings: []settings{{"", config.OpenAIChatTokenLimitMaxCompletionTokens}},
			request:  func(r Request) Request { r.MaxTokens = -1; return r },
			tail:     `,"temperature":0.2,"max_completion_tokens":4096`,
		},
		{
			name:     "both",
			models:   []string{"gpt-5.4", "llama3.1:8b"},
			settings: []settings{{config.OpenAIChatSamplingNone, config.OpenAIChatTokenLimitMaxCompletionTokens}},
			request:  func(r Request) Request { return r },
			tail:     `,"max_completion_tokens":1024`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, model := range tc.models {
				for _, setting := range tc.settings {
					for _, stream := range []bool{false, true} {
						t.Run(fmt.Sprintf("%s/%q/%q/stream=%t", model, setting.sampling, setting.limitField, stream), func(t *testing.T) {
							var body string
							server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
								raw, err := io.ReadAll(r.Body)
								if err != nil {
									t.Error(err)
								}
								body = string(raw)
								if stream {
									w.Header().Set("Content-Type", "text/event-stream")
									_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"answer\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
									return
								}
								_, _ = fmt.Fprint(w, `{"choices":[{"index":0,"message":{"content":"answer"},"finish_reason":"stop"}]}`)
							}))
							defer server.Close()
							client, err := NewOpenAIClient(&config.Config{OpenAIBaseURL: server.URL, OpenAIChatModel: model, OpenAIChatSampling: setting.sampling, OpenAIChatTokenLimitField: setting.limitField})
							if err != nil {
								t.Fatal(err)
							}
							request := tc.request(synthesis)
							request.Model = model
							var out *Response
							if stream {
								out, err = client.Stream(context.Background(), request, func(string) error { return nil })
							} else {
								out, err = client.Generate(context.Background(), request)
							}
							if err != nil || out.Text != "answer" {
								t.Fatalf("result = %+v, %v", out, err)
							}
							want := fmt.Sprintf(prefix, model) + tc.tail
							if stream {
								want += `,"stream":true,"stream_options":{"include_usage":true}`
							}
							if want += "}"; body != want {
								t.Fatalf("body = %s\nwant   %s", body, want)
							}
						})
					}
				}
			}
		})
	}
}

func TestOpenAIClientSampling(t *testing.T) {
	for _, tc := range []struct {
		name     string
		client   *OpenAIClient
		temp     bool
		wantTopP bool
	}{
		{"built without settings", &OpenAIClient{}, true, false},
		{"empty", &OpenAIClient{sampling: ""}, true, false},
		{"temperature", &OpenAIClient{sampling: config.OpenAIChatSamplingTemperature}, true, false},
		{"none", &OpenAIClient{sampling: config.OpenAIChatSamplingNone}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reporter SamplingReporter = tc.client
			if temperature, topP := reporter.Sampling("any"); temperature != tc.temp || topP != tc.wantTopP {
				t.Fatalf("Sampling = (%t, %t), want (%t, %t)", temperature, topP, tc.temp, tc.wantTopP)
			}
		})
	}
}

func TestOpenAICountIgnoresRequestParameters(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("counting must not send a request")
	}))
	defer server.Close()
	request := Request{System: "instructions", Messages: []Message{{Role: "user", Content: []Content{{Text: "question"}}}}, Temperature: .2, MaxTokens: 1024}
	for _, model := range []string{"gpt-4o-2024-08-06", "gpt-4o-mini-2024-07-18", "gpt-4-0613"} {
		request.Model = model
		wantTokens, wantMethod, err := CountOpenAIChatTokens(model, request)
		if err != nil {
			t.Fatal(err)
		}
		for _, sampling := range []string{config.OpenAIChatSamplingTemperature, config.OpenAIChatSamplingNone} {
			for _, field := range []string{config.OpenAIChatTokenLimitMaxTokens, config.OpenAIChatTokenLimitMaxCompletionTokens} {
				t.Run(model+"/"+sampling+"/"+field, func(t *testing.T) {
					client, err := NewOpenAIClient(&config.Config{OpenAIBaseURL: server.URL, OpenAIChatModel: model, OpenAIChatSampling: sampling, OpenAIChatTokenLimitField: field})
					if err != nil {
						t.Fatal(err)
					}
					got, err := client.CountRequestInput(context.Background(), request)
					if err != nil {
						t.Fatal(err)
					}
					if got.InputTokens != wantTokens || got.Method != wantMethod {
						t.Fatalf("count = %d %s, want %d %s", got.InputTokens, got.Method, wantTokens, wantMethod)
					}
				})
			}
		}
	}
}

// writeReasoning writes chunks of reasoning of 238 bytes each, as a server that
// streams its reasoning does. It reports whether the client is still reading.
func writeReasoning(w io.Writer, chunks int) bool {
	const prefix, suffix = `data: {"choices":[{"index":0,"delta":{"reasoning_content":"`, "\"}}]}\n\n"
	const size = 238
	chunk := prefix + strings.Repeat("r", size-len(prefix)-len(suffix)) + suffix
	for range chunks {
		if _, err := io.WriteString(w, chunk); err != nil {
			return false
		}
	}
	return true
}

// reasoningStream serves a stream of reasoning chunks, then an answer.
func reasoningStream(chunks int) http.HandlerFunc {
	return answerStream(chunks, "answer")
}

// answerStream serves reasoning chunks, then each part as one content delta of
// the answer, then the finish event.
func answerStream(reasoningChunks int, parts ...string) http.HandlerFunc {
	events := make([]string, len(parts))
	for i, part := range parts {
		encoded, err := json.Marshal(part)
		if err != nil {
			panic(err)
		}
		events[i] = `data: {"choices":[{"index":0,"delta":{"content":` + string(encoded) + "}}]}\n\n"
	}
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if !writeReasoning(w, reasoningChunks) {
			return
		}
		for _, event := range events {
			if _, err := io.WriteString(w, event); err != nil {
				return
			}
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}
}

func TestOpenAIStreamCapFollowsOutputLimit(t *testing.T) {
	const chunks = 25_000 // 5.95 MB, above the 4 MiB cap of the default limit
	for _, field := range []string{config.OpenAIChatTokenLimitMaxTokens, config.OpenAIChatTokenLimitMaxCompletionTokens} {
		for _, tc := range []struct {
			name    string
			limit   int
			wantErr string
		}{
			{name: "default limit keeps the cap", limit: 1024, wantErr: "openai: incomplete response stream"},
			{name: "limit above the stream", limit: 26_000},
			{name: "limit below the stream", limit: 4_096, wantErr: "openai: incomplete response stream"},
		} {
			t.Run(field+"/"+tc.name, func(t *testing.T) {
				server := httptest.NewServer(reasoningStream(chunks))
				t.Cleanup(server.Close)
				client, err := NewOpenAIClient(&config.Config{OpenAIBaseURL: server.URL, OpenAIChatModel: "chat", OpenAIChatTokenLimitField: field})
				if err != nil {
					t.Fatal(err)
				}
				request := chatRequest()
				request.MaxTokens = tc.limit
				out, err := client.Stream(context.Background(), request, func(string) error { return nil })
				if tc.wantErr != "" {
					if err == nil || err.Error() != tc.wantErr {
						t.Fatalf("Stream error = %v, want %q", err, tc.wantErr)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if out.Text != "answer" || out.StopReason != StopEndTurn {
					t.Fatalf("unexpected stream result: %+v", out)
				}
			})
		}
	}
}

// splitText cuts text into parts of at most size bytes.
func splitText(text string, size int) []string {
	var parts []string
	for len(text) > size {
		parts = append(parts, text[:size])
		text = text[size:]
	}
	return append(parts, text)
}

func TestOpenAIStreamAnswerLimit(t *testing.T) {
	const limit, raised = maxOpenAIResponseBytes, 25_000
	for _, tc := range []struct {
		name  string
		parts []string
		fail  bool
	}{
		{"small chunks, exactly the bound", splitText(strings.Repeat("a", limit), 1<<10), false},
		{"small chunks, one byte over", splitText(strings.Repeat("a", limit+1), 1<<10), true},
		{"large chunks, exactly the bound", splitText(strings.Repeat("a", limit), 512<<10), false},
		{"large chunks, one byte over", splitText(strings.Repeat("a", limit+1), 512<<10), true},
		{"one large step over the bound", append(splitText(strings.Repeat("a", limit-512<<10), 512<<10), strings.Repeat("a", 512<<10+1)), true},
		{"multi-byte text counts bytes, exactly", splitText(strings.Repeat("é", limit/2), 512<<10), false},
		{"multi-byte text counts bytes, over", splitText(strings.Repeat("é", limit/2+1), 512<<10), true},
		{"escaped text counts decoded bytes", splitText(strings.Repeat("\n", limit), 256<<10), false},
		{"empty deltas add nothing", append(splitText(strings.Repeat("a", limit), 512<<10), "", ""), false},
	} {
		for _, field := range []string{config.OpenAIChatTokenLimitMaxTokens, config.OpenAIChatTokenLimitMaxCompletionTokens} {
			t.Run(field+"/"+tc.name, func(t *testing.T) {
				server := httptest.NewServer(answerStream(0, tc.parts...))
				t.Cleanup(server.Close)
				client, err := NewOpenAIClient(&config.Config{OpenAIBaseURL: server.URL, OpenAIChatModel: "chat", OpenAIChatTokenLimitField: field})
				if err != nil {
					t.Fatal(err)
				}
				request := chatRequest()
				request.MaxTokens = raised
				var forwarded int
				out, err := client.Stream(context.Background(), request, func(s string) error { forwarded += len(s); return nil })
				if forwarded > limit {
					t.Fatalf("the callback received %d bytes, above the bound of %d", forwarded, limit)
				}
				if tc.fail {
					if err == nil || err.Error() != "openai: answer exceeds size limit" {
						t.Fatalf("Stream error = %v", err)
					}
					if !errors.Is(err, domain.ErrModelFailed) {
						t.Fatalf("the failure is not marked as a model failure: %v", err)
					}
					if out != nil {
						t.Fatalf("a failed stream returned a response: %d bytes of text", len(out.Text))
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if out.Text != strings.Join(tc.parts, "") || out.StopReason != StopEndTurn || forwarded != len(out.Text) {
					t.Fatalf("unexpected result: %d bytes of text, stop %q, %d bytes forwarded", len(out.Text), out.StopReason, forwarded)
				}
			})
		}
	}
}

// Reasoning chunks are read and discarded, so only the answer counts towards the bound.
func TestOpenAIStreamAnswerLimitIgnoresReasoning(t *testing.T) {
	const reasoningChunks = 23_000 // 5.2 MiB, above the bound for answer text
	answer := strings.Repeat("a", 3<<20)
	server := httptest.NewServer(answerStream(reasoningChunks, splitText(answer, 512<<10)...))
	t.Cleanup(server.Close)
	client, err := NewOpenAIClient(&config.Config{OpenAIBaseURL: server.URL, OpenAIChatModel: "chat"})
	if err != nil {
		t.Fatal(err)
	}
	request := chatRequest()
	request.MaxTokens = 25_000
	out, err := client.Stream(context.Background(), request, func(string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if out.Text != answer || out.StopReason != StopEndTurn {
		t.Fatalf("unexpected result: %d bytes of text, stop %q", len(out.Text), out.StopReason)
	}
}

func TestOpenAIThrottledWait(t *testing.T) {
	for _, code := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		for _, tc := range []struct {
			name     string
			header   func() string
			min, max time.Duration
		}{
			{"seconds", func() string { return "7" }, 7 * time.Second, 7 * time.Second},
			{"zero", func() string { return "0" }, 0, 0},
			{"padded", func() string { return " 7 " }, 7 * time.Second, 7 * time.Second},
			{"future date", func() string { return time.Now().Add(30 * time.Second).UTC().Format(http.TimeFormat) }, 28 * time.Second, 30 * time.Second},
			{"past date", func() string { return time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat) }, 0, 0},
			{"negative", func() string { return "-5" }, 0, 0},
			{"signed", func() string { return "+5" }, 0, 0},
			{"fraction", func() string { return "1.5" }, 0, 0},
			{"text", func() string { return "soon" }, 0, 0},
			{"32 bits", func() string { return "4294967295" }, maxRetryAfter, maxRetryAfter},
			{"above 32 bits", func() string { return "4294967296" }, maxRetryAfter, maxRetryAfter},
			{"above 64 bits", func() string { return strings.Repeat("9", 40) }, maxRetryAfter, maxRetryAfter},
			{"missing", func() string { return "" }, 0, 0},
		} {
			t.Run(fmt.Sprintf("%d/%s", code, tc.name), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if value := tc.header(); value != "" {
						w.Header().Set("Retry-After", value)
					}
					w.WriteHeader(code)
				}))
				t.Cleanup(server.Close)
				transport, err := NewOpenAIHTTPClient(server.URL, "", 1)
				if err != nil {
					t.Fatal(err)
				}
				chat, err := NewOpenAIClient(&config.Config{OpenAIBaseURL: server.URL, OpenAIChatModel: "chat"})
				if err != nil {
					t.Fatal(err)
				}
				var response struct{}
				embedErr := transport.DecodeEmbedding(t.Context(), struct{}{}, &response, true)
				_, chatErr := chat.Generate(t.Context(), chatRequest())
				for _, err := range []error{embedErr, chatErr} {
					if want := fmt.Sprintf("openai: HTTP status %d: upstream service is busy", code); err == nil || err.Error() != want {
						t.Fatalf("error text = %v, want %q", err, want)
					}
					if !errors.Is(err, domain.ErrUpstreamThrottled) {
						t.Fatalf("throttled class lost: %v", err)
					}
					if wait := domain.ThrottledWait(err); wait < tc.min || wait > tc.max {
						t.Fatalf("wait = %s, want %s to %s", wait, tc.min, tc.max)
					}
				}
			})
		}
	}
}

func FuzzRetryAfter(f *testing.F) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, seed := range []string{"", "0", "7", "-5", "+5", "1.5", "4294967296", now.Add(time.Minute).Format(http.TimeFormat), "Sunday, 06-Nov-94 08:49:37 GMT", "Sun Nov  6 08:49:37 1994"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, value string) {
		header := http.Header{"Retry-After": []string{value}}
		wait := retryAfter(header, now)
		if wait < 0 || wait > maxRetryAfter {
			t.Fatalf("retryAfter(%q) = %s", value, wait)
		}
		if seconds, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64); err == nil && seconds < 1<<31 && wait != time.Duration(seconds)*time.Second {
			t.Fatalf("retryAfter(%q) = %s, want %d seconds", value, wait, seconds)
		}
	})
}
