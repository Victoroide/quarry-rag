package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/require"
)

func TestConverseGuardrailConfiguration(t *testing.T) {
	for _, version := range []string{"", "DRAFT", "12"} {
		for _, routed := range []bool{false, true} {
			t.Run(fmt.Sprintf("version=%q/routed=%t", version, routed), func(t *testing.T) {
				t.Setenv("GO_RAG_FAKE_MODE", "true")
				t.Setenv("DATABASE_URL", "host=localhost dbname=rag")
				t.Setenv("AWS_REGION", "us-east-1")
				t.Setenv("AWS_ACCESS_KEY_ID", "test-key")
				t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret")
				t.Setenv("BEDROCK_GUARDRAIL_ID", "")
				if version != "" {
					t.Setenv("BEDROCK_GUARDRAIL_ID", "guardrail-id")
				}
				t.Setenv("BEDROCK_GUARDRAIL_VERSION", version)
				cfg, err := config.Load()
				require.NoError(t, err)
				client, err := NewClient(t.Context(), cfg)
				require.NoError(t, err)
				var request map[string]any
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if decodeErr := json.NewDecoder(r.Body).Decode(&request); decodeErr != nil {
						t.Error(decodeErr)
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"output":{"message":{"role":"assistant","content":[{"text":"answer"}]}},"stopReason":"end_turn","usage":{"inputTokens":1,"outputTokens":1,"totalTokens":2},"metrics":{"latencyMs":1}}`))
				}))
				t.Cleanup(server.Close)
				client.rt = bedrockruntime.NewFromConfig(aws.Config{
					Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test-key", "test-secret", ""),
				}, func(o *bedrockruntime.Options) { o.BaseEndpoint = aws.String(server.URL) })
				messages := []brtypes.Message{{Role: brtypes.ConversationRoleUser, Content: []brtypes.ContentBlock{&brtypes.ContentBlockMemberText{Value: "question"}}}}
				var output *bedrockruntime.ConverseOutput
				if routed {
					output, err = client.ConverseWithModelAndSystem(t.Context(), "selected-model", "system instruction", messages, .2, 1024)
				} else {
					output, err = client.Converse(t.Context(), messages)
				}
				require.NoError(t, err)
				require.Equal(t, "answer", ExtractText(output))
				if version == "" {
					require.NotContains(t, request, "guardrailConfig")
				} else {
					require.Equal(t, map[string]any{"guardrailIdentifier": "guardrail-id", "guardrailVersion": version}, request["guardrailConfig"])
				}
				require.Equal(t, []any{map[string]any{"role": "user", "content": []any{map[string]any{"text": "question"}}}}, request["messages"])
			})
		}
	}
}

func TestFakeConverserReadsGuardContent(t *testing.T) {
	messages := []brtypes.Message{{Role: brtypes.ConversationRoleUser, Content: []brtypes.ContentBlock{
		&brtypes.ContentBlockMemberGuardContent{Value: &brtypes.GuardrailConverseContentBlockMemberText{Value: brtypes.GuardrailConverseTextBlock{Text: aws.String("guarded question"), Qualifiers: []brtypes.GuardrailConverseContentQualifier{brtypes.GuardrailConverseContentQualifierQuery}}}},
		&brtypes.ContentBlockMemberGuardContent{Value: &brtypes.GuardrailConverseContentBlockMemberText{Value: brtypes.GuardrailConverseTextBlock{Text: aws.String("guarded evidence"), Qualifiers: []brtypes.GuardrailConverseContentQualifier{brtypes.GuardrailConverseContentQualifierGroundingSource}}}},
		&brtypes.ContentBlockMemberText{Value: "closing instruction"},
	}}}
	output, err := NewFakeConverser().ConverseWithModelAndSystem(context.Background(), "offline", "", messages, .2, 1024)
	require.NoError(t, err)
	require.Equal(t, "[FAKE MODE]\n\n- guarded question\n- guarded evidence\n- closing instruction", ExtractText(output))
}

func TestBedrockEvidenceCheckedRequestsAreNotReplayableBelowTheCheck(t *testing.T) {
	messages := []brtypes.Message{{Role: brtypes.ConversationRoleUser, Content: []brtypes.ContentBlock{&brtypes.ContentBlockMemberText{Value: "evidence"}}}}
	operations := map[string]func(*Client, context.Context) error{
		"count": func(c *Client, ctx context.Context) error {
			_, err := c.CountTokensWithMaxAttempts(ctx, "selected", "", messages, 3)
			return err
		},
		"converse": func(c *Client, ctx context.Context) error {
			_, err := c.ConverseWithModelAndSystem(ctx, "selected", "", messages, .2, 0)
			return err
		},
		"stream": func(c *Client, ctx context.Context) error {
			_, err := c.ConverseStreamWithModelAndSystem(ctx, "selected", "", messages, .2, 0, func(string) error { return nil })
			return err
		},
	}
	for name, call := range operations {
		for _, guarded := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s guarded=%t", name, guarded), func(t *testing.T) {
				var seen, replayable bool
				transport := smithyhttp.ClientDoFunc(func(r *http.Request) (*http.Response, error) {
					seen, replayable = true, r.GetBody != nil
					return nil, errors.New("stop")
				})
				reopenable := middleware.FinalizeMiddlewareFunc("reopenable", func(ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler) (middleware.FinalizeOutput, middleware.Metadata, error) {
					if request, ok := in.Request.(*smithyhttp.Request); ok {
						request.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
					}
					return next.HandleFinalize(ctx, in)
				})
				rt := bedrockruntime.NewFromConfig(aws.Config{
					Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("synthetic-key", "synthetic-secret", ""),
					HTTPClient: transport, Retryer: func() aws.Retryer { return aws.NopRetryer{} },
				}, func(o *bedrockruntime.Options) {
					o.APIOptions = append(o.APIOptions, func(stack *middleware.Stack) error {
						return stack.Finalize.Add(reopenable, middleware.After)
					})
				})
				ctx := t.Context()
				if guarded {
					ctx = domain.WithEvidenceCheck(ctx, func(context.Context) error { return nil })
				}
				_ = call(&Client{rt: rt, maxToks: DefaultMaxTokens}, ctx)
				require.True(t, seen, "the request never reached the transport")
				require.Equal(t, !guarded, replayable)
			})
		}
	}
}

func TestBedrockSampling(t *testing.T) {
	const (
		applicationProfile = "arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/a1b2c3d4e5f6"
		provisionedModel   = "arn:aws:bedrock:us-east-1:123456789012:provisioned-model/abcdefghijkl"
	)
	for _, tc := range []struct {
		name, model, setting string
		temperature, topP    bool
	}{
		{"nova default", "amazon.nova-micro-v1:0", "", true, true},
		{"llama auto", "us.meta.llama4-maverick-17b-instruct-v1:0", "auto", true, true},
		{"claude 3 haiku", "anthropic.claude-3-haiku-20240307-v1:0", "auto", true, false},
		{"claude 3.5 sonnet", "anthropic.claude-3-5-sonnet-20241022-v2:0", "auto", true, false},
		{"claude 3.7 sonnet", "anthropic.claude-3-7-sonnet-20250219-v1:0", "auto", true, false},
		{"claude sonnet 4 date is not a minor version", "anthropic.claude-sonnet-4-20250514-v1:0", "auto", true, false},
		{"claude opus 4.1", "anthropic.claude-opus-4-1-20250805-v1:0", "auto", true, false},
		{"claude sonnet 4.5 profile", "us.anthropic.claude-sonnet-4-5-20250929-v1:0", "auto", true, false},
		{"claude haiku 4.5 foundation model arn", "arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-haiku-4-5-20251001-v1:0", "auto", true, false},
		{"claude haiku 4.5 without revision", "anthropic.claude-haiku-4-5", "auto", true, false},
		{"claude opus 4.5 global profile", "global.anthropic.claude-opus-4-5-20251101-v1:0", "auto", true, false},
		{"claude opus 4.6", "anthropic.claude-opus-4-6-v1", "auto", true, false},
		{"claude sonnet 4.6", "anthropic.claude-sonnet-4-6", "auto", true, false},
		{"claude opus 4.7", "anthropic.claude-opus-4-7", "auto", false, false},
		{"claude opus 4.8 global profile", "global.anthropic.claude-opus-4-8", "auto", false, false},
		{"claude opus 5", "anthropic.claude-opus-5", "auto", false, false},
		{"claude opus 5.5", "anthropic.claude-opus-5-5", "auto", false, false},
		{"claude sonnet 5", "anthropic.claude-sonnet-5", "auto", false, false},
		{"claude haiku 5.5", "anthropic.claude-haiku-5-5", "auto", false, false},
		{"claude fable 5", "anthropic.claude-fable-5", "auto", false, false},
		{"claude fable 5.2", "anthropic.claude-fable-5-2", "auto", false, false},
		{"claude mythos 5.1", "anthropic.claude-mythos-5-1", "auto", false, false},
		{"claude sonnet 5.5 inference profile arn", "arn:aws:bedrock:us-east-1:123456789012:inference-profile/us.anthropic.claude-sonnet-5-5", "auto", false, false},
		{"claude v2 has no readable version", "anthropic.claude-v2:1", "auto", false, false},
		{"claude instant has no readable version", "anthropic.claude-instant-v1", "auto", false, false},
		{"application inference profile arn names no model", applicationProfile, "auto", true, true},
		{"provisioned throughput arn names no model", provisionedModel, "auto", true, true},
		{"application inference profile with temperature", applicationProfile, "temperature", true, false},
		{"application inference profile with none", applicationProfile, "none", false, false},
		{"claude opus 4.7 with temperature_top_p", "anthropic.claude-opus-4-7", "temperature_top_p", true, true},
		{"nova with none", "amazon.nova-micro-v1:0", "none", false, false},
		{"claude opus 4.1 with temperature_top_p", "anthropic.claude-opus-4-1-20250805-v1:0", "temperature_top_p", true, true},
		{"claude opus 4.7 with temperature", "anthropic.claude-opus-4-7", "temperature", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			temperature, topP := bedrockSampling(tc.model, tc.setting)
			require.Equal(t, tc.temperature, temperature, "temperature")
			require.Equal(t, tc.topP, topP, "topP")
		})
	}
}

func TestClaudeModelVersion(t *testing.T) {
	for _, tc := range []struct {
		model            string
		major, minor     int
		claude, readable bool
	}{
		{"anthropic.claude-sonnet-4-20250514-v1:0", 4, 0, true, true},
		{"anthropic.claude-3-5-sonnet-20241022-v2:0", 3, 5, true, true},
		{"anthropic.claude-opus-4-1-20250805-v1:0", 4, 1, true, true},
		{"anthropic.claude-fable-5", 5, 0, true, true},
		{"anthropic.claude-fable-5-2", 5, 2, true, true},
		{"arn:aws:bedrock:us-east-1:123456789012:inference-profile/us.anthropic.claude-sonnet-5-5", 5, 5, true, true},
		{"anthropic.claude-v2:1", 0, 0, true, false},
		{"anthropic.claude-instant-v1", 0, 0, true, false},
		{"amazon.nova-micro-v1:0", 0, 0, false, false},
		{"", 0, 0, false, false},
	} {
		t.Run(tc.model, func(t *testing.T) {
			major, minor, claude, readable := claudeModelVersion(tc.model)
			require.Equal(t, []any{tc.major, tc.minor, tc.claude, tc.readable}, []any{major, minor, claude, readable})
		})
	}
}

// samplingWireClient returns a client built from the environment that sends to a
// server which records each request and rejects it, so that the test sees the
// request the client built.
func samplingWireClient(t *testing.T, env map[string]string) (client *Client, requests <-chan samplingRequest) {
	t.Helper()
	t.Setenv("GO_RAG_FAKE_MODE", "true")
	t.Setenv("DATABASE_URL", "host=localhost dbname=rag")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "test-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret")
	for _, name := range []string{"BEDROCK_PRIMARY_MODEL", "BEDROCK_FALLBACK_MODEL", "BEDROCK_PRIMARY_SAMPLING", "BEDROCK_FALLBACK_SAMPLING"} {
		t.Setenv(name, env[name])
	}
	cfg, err := config.Load()
	require.NoError(t, err)
	client, err = NewClient(t.Context(), cfg)
	require.NoError(t, err)
	recorded := make(chan samplingRequest, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			t.Error(readErr)
		}
		var decoded struct {
			InferenceConfig json.RawMessage `json:"inferenceConfig"`
		}
		if unmarshalErr := json.Unmarshal(body, &decoded); unmarshalErr != nil {
			t.Error(unmarshalErr)
		}
		recorded <- samplingRequest{path: r.URL.Path, body: string(body), inference: string(decoded.InferenceConfig)}
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)
	client.rt = bedrockruntime.NewFromConfig(aws.Config{
		Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test-key", "test-secret", ""),
	}, func(o *bedrockruntime.Options) { o.BaseEndpoint = aws.String(server.URL) })
	return client, recorded
}

type samplingRequest struct{ path, body, inference string }

func TestBedrockRequestSampling(t *testing.T) {
	const applicationProfile = "arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/a1b2c3d4e5f6"
	messages := countTestMessages()
	noop := func(string) error { return nil }

	// sync and stream send the call's token limit and the model-less call sends
	// the client default, so each case names the three inference configurations.
	type inference struct{ sync, stream, modelless string }
	for _, tc := range []struct {
		name  string
		env   map[string]string
		model string
		want  inference
	}{
		{
			name:  "default nova",
			model: "amazon.nova-micro-v1:0",
			want: inference{
				sync:      `{"maxTokens":1024,"temperature":0.2,"topP":0.9}`,
				stream:    `{"maxTokens":4096,"temperature":0.2,"topP":0.9}`,
				modelless: `{"maxTokens":4096,"temperature":0,"topP":0.9}`,
			},
		},
		{
			name:  "default llama",
			model: "us.meta.llama4-maverick-17b-instruct-v1:0",
			want: inference{
				sync:      `{"maxTokens":1024,"temperature":0.2,"topP":0.9}`,
				stream:    `{"maxTokens":4096,"temperature":0.2,"topP":0.9}`,
				modelless: `{"maxTokens":4096,"temperature":0,"topP":0.9}`,
			},
		},
		{
			name:  "claude opus 4.7",
			env:   map[string]string{"BEDROCK_FALLBACK_MODEL": "anthropic.claude-opus-4-7"},
			model: "anthropic.claude-opus-4-7",
			want:  inference{sync: `{"maxTokens":1024}`, stream: `{"maxTokens":4096}`, modelless: `{"maxTokens":4096}`},
		},
		{
			name:  "claude opus 4.1",
			env:   map[string]string{"BEDROCK_FALLBACK_MODEL": "anthropic.claude-opus-4-1-20250805-v1:0"},
			model: "anthropic.claude-opus-4-1-20250805-v1:0",
			want: inference{
				sync:      `{"maxTokens":1024,"temperature":0.2}`,
				stream:    `{"maxTokens":4096,"temperature":0.2}`,
				modelless: `{"maxTokens":4096,"temperature":0}`,
			},
		},
		{
			name:  "application profile on auto",
			env:   map[string]string{"BEDROCK_FALLBACK_MODEL": applicationProfile},
			model: applicationProfile,
			want: inference{
				sync:      `{"maxTokens":1024,"temperature":0.2,"topP":0.9}`,
				stream:    `{"maxTokens":4096,"temperature":0.2,"topP":0.9}`,
				modelless: `{"maxTokens":4096,"temperature":0,"topP":0.9}`,
			},
		},
		{
			name:  "application profile with temperature",
			env:   map[string]string{"BEDROCK_FALLBACK_MODEL": applicationProfile, "BEDROCK_FALLBACK_SAMPLING": "temperature"},
			model: applicationProfile,
			want: inference{
				sync:      `{"maxTokens":1024,"temperature":0.2}`,
				stream:    `{"maxTokens":4096,"temperature":0.2}`,
				modelless: `{"maxTokens":4096,"temperature":0}`,
			},
		},
		{
			name:  "application profile with none",
			env:   map[string]string{"BEDROCK_FALLBACK_MODEL": applicationProfile, "BEDROCK_FALLBACK_SAMPLING": "none"},
			model: applicationProfile,
			want:  inference{sync: `{"maxTokens":1024}`, stream: `{"maxTokens":4096}`, modelless: `{"maxTokens":4096}`},
		},
		{
			name:  "primary setting reaches the primary model",
			env:   map[string]string{"BEDROCK_PRIMARY_SAMPLING": "none"},
			model: "amazon.nova-micro-v1:0",
			want: inference{
				sync:   `{"maxTokens":1024}`,
				stream: `{"maxTokens":4096}`,
				// The model-less call uses the fallback model, which stays on auto.
				modelless: `{"maxTokens":4096,"temperature":0,"topP":0.9}`,
			},
		},
		{
			name:  "primary setting leaves the fallback model alone",
			env:   map[string]string{"BEDROCK_PRIMARY_SAMPLING": "none"},
			model: "us.meta.llama4-maverick-17b-instruct-v1:0",
			want: inference{
				sync:      `{"maxTokens":1024,"temperature":0.2,"topP":0.9}`,
				stream:    `{"maxTokens":4096,"temperature":0.2,"topP":0.9}`,
				modelless: `{"maxTokens":4096,"temperature":0,"topP":0.9}`,
			},
		},
		{
			name:  "unconfigured model stays on auto",
			env:   map[string]string{"BEDROCK_PRIMARY_SAMPLING": "none"},
			model: "selected",
			want: inference{
				sync:      `{"maxTokens":1024,"temperature":0.2,"topP":0.9}`,
				stream:    `{"maxTokens":4096,"temperature":0.2,"topP":0.9}`,
				modelless: `{"maxTokens":4096,"temperature":0,"topP":0.9}`,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, requests := samplingWireClient(t, tc.env)

			_, _ = client.ConverseWithModelAndSystem(t.Context(), tc.model, "instructions", messages, .2, 1024)
			require.Equal(t, tc.want.sync, (<-requests).inference, "converse")

			_, _ = client.ConverseStreamWithModelAndSystem(t.Context(), tc.model, "instructions", messages, .2, 0, noop)
			require.Equal(t, tc.want.stream, (<-requests).inference, "converse stream")

			_, _ = client.Converse(t.Context(), messages)
			require.Equal(t, tc.want.modelless, (<-requests).inference, "model-less converse")
		})
	}

	t.Run("default request body is unchanged", func(t *testing.T) {
		client, requests := samplingWireClient(t, nil)
		for _, model := range []string{"amazon.nova-micro-v1:0", "us.meta.llama4-maverick-17b-instruct-v1:0"} {
			_, _ = client.ConverseWithModelAndSystem(t.Context(), model, "instructions", messages, .2, 1024)
			got := <-requests
			require.Equal(t, "/model/"+model+"/converse", got.path)
			require.Equal(t, `{"inferenceConfig":{"maxTokens":1024,"temperature":0.2,"topP":0.9},"messages":[{"content":[{"text":"evidence"}],"role":"user"}],"system":[{"text":"instructions"}]}`, got.body)

			_, _ = client.ConverseStreamWithModelAndSystem(t.Context(), model, "instructions", messages, .2, 1024, noop)
			got = <-requests
			require.Equal(t, "/model/"+model+"/converse-stream", got.path)
			require.Equal(t, `{"inferenceConfig":{"maxTokens":1024,"temperature":0.2,"topP":0.9},"messages":[{"content":[{"text":"evidence"}],"role":"user"}],"system":[{"text":"instructions"}]}`, got.body)
		}
	})
}

func TestClientSamplingReportsTheConfiguredSetting(t *testing.T) {
	client := &Client{}
	temperature, topP := client.Sampling("selected")
	require.True(t, temperature)
	require.True(t, topP)
	temperature, topP = client.Sampling("anthropic.claude-opus-4-7")
	require.False(t, temperature)
	require.False(t, topP)

	client.sampling = map[string]string{"selected": "temperature", "anthropic.claude-opus-4-7": "temperature_top_p"}
	temperature, topP = client.Sampling("selected")
	require.True(t, temperature)
	require.False(t, topP)
	temperature, topP = client.Sampling("anthropic.claude-opus-4-7")
	require.True(t, temperature)
	require.True(t, topP)

	var reporter SamplingReporter = client
	_, _ = reporter.Sampling("selected")
}

func TestLogSynthesisSampling(t *testing.T) {
	const applicationProfile = "arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/a1b2c3d4e5f6"
	type record struct {
		Level       string `json:"level"`
		Message     string `json:"msg"`
		ModelID     string `json:"model_id"`
		Variable    string `json:"variable"`
		Setting     string `json:"setting"`
		Temperature bool   `json:"temperature"`
		TopP        bool   `json:"top_p"`
	}
	logRecords := func(t *testing.T, cfg *config.Config) []record {
		t.Helper()
		var buf bytes.Buffer
		LogSynthesisSampling(t.Context(), slog.New(slog.NewJSONHandler(&buf, nil)), cfg)
		var records []record
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			if line == "" {
				continue
			}
			var r record
			require.NoError(t, json.Unmarshal([]byte(line), &r))
			records = append(records, r)
		}
		return records
	}
	const (
		nova  = "amazon.nova-micro-v1:0"
		llama = "us.meta.llama4-maverick-17b-instruct-v1:0"
	)

	t.Run("default policy logs the fallback model only", func(t *testing.T) {
		records := logRecords(t, &config.Config{BedrockPrimaryModel: nova, BedrockFallbackModel: llama})
		require.Equal(t, []record{{
			Level: "INFO", Message: "bedrock synthesis sampling", ModelID: llama,
			Variable: "BEDROCK_FALLBACK_SAMPLING", Temperature: true, TopP: true,
		}}, records)
	})

	t.Run("hybrid warns for an arn left on auto", func(t *testing.T) {
		records := logRecords(t, &config.Config{
			SynthesisModel: "hybrid", BedrockPrimaryModel: nova, BedrockFallbackModel: applicationProfile,
			BedrockPrimarySampling: "auto", BedrockFallbackSampling: "auto",
		})
		require.Equal(t, []record{
			{Level: "INFO", Message: "bedrock synthesis sampling", ModelID: nova, Variable: "BEDROCK_PRIMARY_SAMPLING", Setting: "auto", Temperature: true, TopP: true},
			{Level: "WARN", Message: "bedrock synthesis sampling may not match the model", ModelID: applicationProfile, Variable: "BEDROCK_FALLBACK_SAMPLING", Setting: "auto", Temperature: true, TopP: true},
		}, records)
	})

	t.Run("an explicit setting never warns", func(t *testing.T) {
		records := logRecords(t, &config.Config{
			SynthesisModel: "hybrid", BedrockPrimaryModel: nova, BedrockFallbackModel: applicationProfile,
			BedrockPrimarySampling: "auto", BedrockFallbackSampling: "temperature",
		})
		require.Equal(t, []record{
			{Level: "INFO", Message: "bedrock synthesis sampling", ModelID: nova, Variable: "BEDROCK_PRIMARY_SAMPLING", Setting: "auto", Temperature: true, TopP: true},
			{Level: "INFO", Message: "bedrock synthesis sampling", ModelID: applicationProfile, Variable: "BEDROCK_FALLBACK_SAMPLING", Setting: "temperature", Temperature: true, TopP: false},
		}, records)
	})

	t.Run("an arn that gets one parameter does not warn", func(t *testing.T) {
		records := logRecords(t, &config.Config{
			BedrockPrimaryModel: nova, BedrockFallbackModel: "arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-opus-4-7",
			BedrockFallbackSampling: "auto",
		})
		require.Len(t, records, 1)
		require.Equal(t, "INFO", records[0].Level)
		require.False(t, records[0].Temperature)
		require.False(t, records[0].TopP)
	})

	t.Run("hybrid reads a claude model on auto", func(t *testing.T) {
		records := logRecords(t, &config.Config{
			SynthesisModel: "hybrid", BedrockPrimaryModel: "anthropic.claude-opus-4-7", BedrockFallbackModel: llama,
			BedrockPrimarySampling: "auto", BedrockFallbackSampling: "auto",
		})
		require.Len(t, records, 2)
		require.Equal(t, record{Level: "INFO", Message: "bedrock synthesis sampling", ModelID: "anthropic.claude-opus-4-7", Variable: "BEDROCK_PRIMARY_SAMPLING", Setting: "auto"}, records[0])
	})

	t.Run("one model for both roles is logged once", func(t *testing.T) {
		records := logRecords(t, &config.Config{
			SynthesisModel: "primary", BedrockPrimaryModel: nova, BedrockFallbackModel: nova,
			BedrockPrimarySampling: "none", BedrockFallbackSampling: "none",
		})
		require.Len(t, records, 1)
		require.Equal(t, "BEDROCK_FALLBACK_SAMPLING", records[0].Variable)
		require.Equal(t, "none", records[0].Setting)
	})
}
