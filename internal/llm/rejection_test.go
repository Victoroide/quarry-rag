package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/require"
)

const rejectionMessage = "model provider rejected the request"

// bedrockRejectionClient returns a client whose runtime sends to handler, and a
// counter of the requests that reached it.
func bedrockRejectionClient(t *testing.T, attempts int, handler http.HandlerFunc) (*Client, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	rt := bedrockruntime.NewFromConfig(aws.Config{
		Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test-key", "test-secret", ""),
		HTTPClient: server.Client(), RetryMaxAttempts: attempts,
	}, func(o *bedrockruntime.Options) { o.BaseEndpoint = aws.String(server.URL) })
	return &Client{rt: rt, modelID: "selected", maxToks: DefaultMaxTokens}, &requests
}

func rejectionMessages() []brtypes.Message {
	return []brtypes.Message{{Role: brtypes.ConversationRoleUser, Content: []brtypes.ContentBlock{&brtypes.ContentBlockMemberText{Value: "question"}}}}
}

func bedrockErrorResponse(status int, code string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if code != "" {
			w.Header().Set("X-Amzn-Errortype", code)
		}
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, `{"message":"provider detail arn:aws:bedrock:us-east-1:123456789012:inference-profile/private"}`)
	}
}

func TestBedrockSynthesisRejections(t *testing.T) {
	htmlForbidden := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, "<html><body>Forbidden</body></html>")
	}
	for _, tc := range []struct {
		name     string
		handler  http.HandlerFunc
		rejected bool
	}{
		{"ValidationException 400", bedrockErrorResponse(400, "ValidationException"), true},
		{"ResourceNotFoundException 404", bedrockErrorResponse(404, "ResourceNotFoundException"), true},
		{"AccessDeniedException 403", bedrockErrorResponse(403, "AccessDeniedException"), true},
		{"ExpiredTokenException 403", bedrockErrorResponse(403, "ExpiredTokenException"), true},
		{"UnrecognizedClientException 403", bedrockErrorResponse(403, "UnrecognizedClientException"), true},
		{"NotAuthorized 401", bedrockErrorResponse(401, "NotAuthorized"), true},
		{"OptInRequired 403", bedrockErrorResponse(403, "OptInRequired"), true},
		{"RequestEntityTooLargeException 413", bedrockErrorResponse(413, "RequestEntityTooLargeException"), true},
		{"4xx without a Bedrock error code", bedrockErrorResponse(402, ""), true},
		{"HTML 403 from a proxy", htmlForbidden, true},
		{"ThrottlingException 429", bedrockErrorResponse(429, "ThrottlingException"), false},
		{"ThrottlingException 400", bedrockErrorResponse(400, "ThrottlingException"), false},
		{"Throttling 400", bedrockErrorResponse(400, "Throttling"), false},
		{"ServiceQuotaExceededException 400", bedrockErrorResponse(400, "ServiceQuotaExceededException"), false},
		{"TooManyRequestsException 429", bedrockErrorResponse(429, "TooManyRequestsException"), false},
		{"TooManyRequestsException 400", bedrockErrorResponse(400, "TooManyRequestsException"), false},
		{"RequestAbortedException 400", bedrockErrorResponse(400, "RequestAbortedException"), false},
		{"ModelErrorException 424", bedrockErrorResponse(424, "ModelErrorException"), false},
		{"ModelStreamErrorException 424", bedrockErrorResponse(424, "ModelStreamErrorException"), false},
		{"ModelTimeoutException 408", bedrockErrorResponse(408, "ModelTimeoutException"), false},
		{"RequestTimeoutException 408", bedrockErrorResponse(408, "RequestTimeoutException"), false},
		{"ModelNotReadyException 429", bedrockErrorResponse(429, "ModelNotReadyException"), false},
		{"InternalServerException 500", bedrockErrorResponse(500, "InternalServerException"), false},
		{"ServiceUnavailableException 503", bedrockErrorResponse(503, "ServiceUnavailableException"), false},
		{"500 without a Bedrock error code", bedrockErrorResponse(500, ""), false},
		{"302 redirect", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusFound) }, false},
	} {
		attempts := 1
		if tc.rejected {
			attempts = 2
		}
		calls := map[string]func(*Client) error{
			"converse": func(c *Client) error {
				_, err := c.ConverseWithModelAndSystem(t.Context(), "routed", "system", rejectionMessages(), .2, 100)
				return err
			},
			"converse default model": func(c *Client) error {
				_, err := c.Converse(t.Context(), rejectionMessages())
				return err
			},
			"stream": func(c *Client) error {
				_, err := c.ConverseStreamWithModelAndSystem(t.Context(), "routed", "system", rejectionMessages(), .2, 100, func(string) error { return nil })
				return err
			},
		}
		for call, run := range calls {
			t.Run(tc.name+"/"+call, func(t *testing.T) {
				client, requests := bedrockRejectionClient(t, attempts, tc.handler)
				err := run(client)
				require.Error(t, err)
				require.Equal(t, tc.rejected, errors.Is(err, domain.ErrModelRejected), "%v", err)
				if tc.rejected {
					require.Contains(t, err.Error(), rejectionMessage)
					require.EqualValues(t, 1, requests.Load(), "a refused request must not be retried")
				} else {
					require.NotContains(t, err.Error(), rejectionMessage)
				}
			})
		}
	}
}

func TestBedrockRejectionKeepsTheSDKError(t *testing.T) {
	client, _ := bedrockRejectionClient(t, 1, bedrockErrorResponse(400, "ValidationException"))
	_, err := client.ConverseWithModelAndSystem(t.Context(), "routed", "", rejectionMessages(), 0, 0)
	require.ErrorIs(t, err, domain.ErrModelRejected)
	var validation *brtypes.ValidationException
	require.ErrorAs(t, err, &validation)
	require.Contains(t, err.Error(), "llm: converse (model=routed)")
}

func exceptionStream(t *testing.T, textBefore bool, exceptionType string) http.HandlerFunc {
	t.Helper()
	return exceptionStreamWith(t, textBefore, exceptionType, `{"message":"stream detail"}`)
}

func exceptionStreamWith(t *testing.T, textBefore bool, exceptionType, detail string) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		encoder := eventstream.NewEncoder()
		send := func(messageType, name, payload string) {
			message := eventstream.Message{Payload: []byte(payload)}
			message.Headers.Set(":message-type", eventstream.StringValue(messageType))
			if messageType == "exception" {
				message.Headers.Set(":exception-type", eventstream.StringValue(name))
			} else {
				message.Headers.Set(":event-type", eventstream.StringValue(name))
			}
			message.Headers.Set(":content-type", eventstream.StringValue("application/json"))
			require.NoError(t, encoder.Encode(w, message))
			require.NoError(t, http.NewResponseController(w).Flush())
		}
		send("event", "messageStart", `{"role":"assistant"}`)
		if textBefore {
			send("event", "contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"partial"}}`)
		}
		send("exception", exceptionType, detail)
	}
}

func TestBedrockStreamRejectionEvent(t *testing.T) {
	for _, tc := range []struct {
		event    string
		rejected bool
	}{
		{"validationException", true},
		{"throttlingException", false},
		{"modelStreamErrorException", false},
		{"serviceUnavailableException", false},
		{"internalServerException", false},
	} {
		for _, textBefore := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/text=%t", tc.event, textBefore), func(t *testing.T) {
				client, requests := bedrockRejectionClient(t, 2, exceptionStream(t, textBefore, tc.event))
				var text strings.Builder
				_, err := client.ConverseStreamWithModelAndSystem(t.Context(), "routed", "", rejectionMessages(), 0, 0, func(delta string) error {
					text.WriteString(delta)
					return nil
				})
				require.Error(t, err)
				require.Equal(t, tc.rejected, errors.Is(err, domain.ErrModelRejected), "%v", err)
				require.Contains(t, err.Error(), "llm: read stream")
				require.EqualValues(t, 1, requests.Load())
				require.Equal(t, textBefore, text.String() == "partial")
				if tc.rejected {
					var validation *brtypes.ValidationException
					require.ErrorAs(t, err, &validation)
				}
			})
		}
	}
}

func TestOpenAISynthesisRejections(t *testing.T) {
	for _, tc := range []struct {
		status    int
		rejected  bool
		throttled bool
	}{
		{307, false, false},
		{400, true, false},
		{401, true, false},
		{402, true, false},
		{403, true, false},
		{404, true, false},
		{408, false, false},
		{409, false, false},
		{413, true, false},
		{422, true, false},
		{424, false, false},
		{429, false, true},
		{500, false, false},
		{503, false, true},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/stream=%t", tc.status, stream), func(t *testing.T) {
				var requests atomic.Int32
				client := openAITestClient(t, func(w http.ResponseWriter, _ *http.Request) {
					requests.Add(1)
					w.WriteHeader(tc.status)
					_, _ = fmt.Fprint(w, `{"error":{"message":"private provider detail"}}`)
				}, "synthetic-key")
				var err error
				if stream {
					_, err = client.Stream(t.Context(), chatRequest(), func(string) error { return nil })
				} else {
					_, err = client.Generate(t.Context(), chatRequest())
				}
				require.Error(t, err)
				require.EqualValues(t, 1, requests.Load())
				require.Equal(t, tc.rejected, errors.Is(err, domain.ErrModelRejected), "%v", err)
				require.Equal(t, tc.throttled, errors.Is(err, domain.ErrUpstreamThrottled), "%v", err)
				require.NotContains(t, err.Error(), "private")
				if tc.status == 400 {
					require.EqualError(t, err, rejectionMessage+": openai: HTTP status 400")
				}
			})
		}
	}
}

func TestOpenAIEmbeddingRejections(t *testing.T) {
	const window = `{"error":{"code":"context_length_exceeded","message":"private provider detail"}}`
	for _, tc := range []struct {
		status     int
		body       string
		retryAfter string
		rejected   bool
		// refused is whether the same input is refused again: 400, 413 and 422 without Retry-After.
		refused bool
		// text is the error text with and without embedding error handling.
		text, textWithErrors string
	}{
		{400, "", "", true, true, "openai: HTTP status 400", "openai: HTTP status 400"},
		{400, "", "5", true, false, "openai: HTTP status 400", "openai: HTTP status 400"},
		{400, window, "", true, true, "openai: HTTP status 400", domain.ErrEmbeddingModelLimit.Error()},
		{401, "", "", true, false, "openai: HTTP status 401", domain.ErrEmbeddingDenied.Error()},
		{402, "", "", true, false, "openai: HTTP status 402", "openai: HTTP status 402"},
		{403, "", "", true, false, "openai: HTTP status 403", domain.ErrEmbeddingDenied.Error()},
		{404, "", "", true, false, "openai: HTTP status 404", "openai: HTTP status 404"},
		{413, "", "", true, true, "openai: HTTP status 413", "openai: HTTP status 413"},
		{413, "", "5", true, false, "openai: HTTP status 413", "openai: HTTP status 413"},
		{413, "", "Wed, 21 Oct 2026 07:28:00 GMT", true, false, "openai: HTTP status 413", "openai: HTTP status 413"},
		{415, "", "", true, false, "openai: HTTP status 415", "openai: HTTP status 415"},
		{422, "", "", true, true, "openai: HTTP status 422", "openai: HTTP status 422"},
		{422, "", "5", true, false, "openai: HTTP status 422", "openai: HTTP status 422"},
		{408, "", "", false, false, "openai: HTTP status 408: upstream service timed out", "openai: HTTP status 408: upstream service timed out"},
		{409, "", "", false, false, "openai: HTTP status 409", "openai: HTTP status 409"},
		{424, "", "", false, false, "openai: HTTP status 424", "openai: HTTP status 424"},
		{429, "", "", false, false, "openai: HTTP status 429: upstream service is busy", "openai: HTTP status 429: upstream service is busy"},
		{500, "", "", false, false, "openai: HTTP status 500", "openai: HTTP status 500"},
		{503, "", "", false, false, "openai: HTTP status 503: upstream service is busy", "openai: HTTP status 503: upstream service is busy"},
		{504, "", "", false, false, "openai: HTTP status 504: upstream service timed out", "openai: HTTP status 504: upstream service timed out"},
	} {
		for _, embeddingErrors := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/errors=%t/%d/%q", tc.status, embeddingErrors, len(tc.body), tc.retryAfter), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if tc.retryAfter != "" {
						w.Header().Set("Retry-After", tc.retryAfter)
					}
					w.WriteHeader(tc.status)
					_, _ = fmt.Fprint(w, tc.body)
				}))
				t.Cleanup(server.Close)
				client, err := NewOpenAIHTTPClient(server.URL+"/v1", "synthetic-key", 1)
				require.NoError(t, err)
				var result struct{}
				err = client.DecodeEmbedding(t.Context(), map[string]string{"input": "text"}, &result, embeddingErrors)
				require.Error(t, err)
				require.Equal(t, tc.rejected, errors.Is(err, domain.ErrEmbeddingRejected), "%v", err)
				require.Equal(t, tc.rejected, errors.Is(err, domain.ErrModelRejected), "%v", err)
				require.Equal(t, tc.refused, errors.Is(err, domain.ErrEmbeddingInputRefused), "%v", err)
				want := tc.text
				if embeddingErrors {
					want = tc.textWithErrors
				}
				require.EqualError(t, err, want)
			})
		}
	}
}

func TestOpenAIChatRejectionIsNotARefusedEmbeddingInput(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)
	client, err := NewOpenAIHTTPClient(server.URL+"/v1", "synthetic-key", 1)
	require.NoError(t, err)
	var result struct{}
	err = client.Decode(t.Context(), "/chat/completions", map[string]string{"model": "chat"}, &result)
	require.Error(t, err)
	require.ErrorIs(t, err, domain.ErrModelRejected)
	require.NotErrorIs(t, err, domain.ErrEmbeddingInputRefused)
	require.NotErrorIs(t, err, domain.ErrEmbeddingRejected)
}

func TestCountErrorsAreNotModelRejections(t *testing.T) {
	client, requests := bedrockRejectionClient(t, 2, bedrockErrorResponse(400, "ValidationException"))
	_, err := client.CountTokensWithMaxAttempts(t.Context(), "routed", "system", rejectionMessages(), 2)
	require.Error(t, err)
	require.EqualValues(t, 1, requests.Load())
	require.NotErrorIs(t, err, domain.ErrModelRejected)
	require.NotContains(t, err.Error(), rejectionMessage)
}

func TestBedrockRejected(t *testing.T) {
	response := func(status int, cause error) error {
		return &smithyhttp.ResponseError{Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}}, Err: cause}
	}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"plain", errors.New("plain"), false},
		{"canceled", context.Canceled, false},
		{"validation without a status", &smithy.GenericAPIError{Code: "ValidationException"}, true},
		{"validation event", fmt.Errorf("stream: %w", &smithy.GenericAPIError{Code: "ValidationException"}), true},
		{"denied", response(403, &smithy.GenericAPIError{Code: "AccessDeniedException"}), true},
		{"unknown model", response(404, &smithy.GenericAPIError{Code: "ResourceNotFoundException"}), true},
		{"403 without a code", response(403, errors.New("proxy")), true},
		{"quota at 400", response(400, &smithy.GenericAPIError{Code: "ServiceQuotaExceededException"}), false},
		{"throttling at 400", response(400, &smithy.GenericAPIError{Code: "ThrottlingException"}), false},
		{"too many requests at 400", response(400, &smithy.GenericAPIError{Code: "TooManyRequestsException"}), false},
		{"aborted at 400", response(400, &smithy.GenericAPIError{Code: "RequestAbortedException"}), false},
		{"429", response(429, errors.New("busy")), false},
		{"408", response(408, &smithy.GenericAPIError{Code: "ModelTimeoutException"}), false},
		{"409", response(409, errors.New("conflict")), false},
		{"424", response(424, &smithy.GenericAPIError{Code: "ModelErrorException"}), false},
		{"500", response(500, errors.New("internal")), false},
		{"503", response(503, &smithy.GenericAPIError{Code: "ServiceUnavailableException"}), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, BedrockRejected(tc.err))
			marked := bedrockError(tc.err)
			require.Equal(t, tc.want, errors.Is(marked, domain.ErrModelRejected))
			if tc.err != nil {
				require.ErrorIs(t, marked, tc.err)
			}
		})
	}
}

func TestBedrockThrottled(t *testing.T) {
	response := func(status int, cause error) error {
		return &smithyhttp.ResponseError{Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}}, Err: cause}
	}
	coded := func(code string) error { return &smithy.GenericAPIError{Code: code} }
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"plain", errors.New("plain"), false},
		{"deadline", context.DeadlineExceeded, false},
		{"throttling", coded("ThrottlingException"), true},
		{"short throttling code at 400", response(400, coded("Throttling")), true},
		{"quota", coded("ServiceQuotaExceededException"), true},
		{"too many requests", coded("TooManyRequestsException"), true},
		{"model not ready", coded("ModelNotReadyException"), true},
		{"unavailable", coded("ServiceUnavailableException"), true},
		{"wrapped", fmt.Errorf("stream: %w", coded("ThrottlingException")), true},
		{"quota at 400", response(400, coded("ServiceQuotaExceededException")), true},
		{"429 without a code", response(429, errors.New("busy")), true},
		{"503 without a code", response(503, errors.New("down")), true},
		{"validation", response(400, coded("ValidationException")), false},
		{"denied", response(403, coded("AccessDeniedException")), false},
		{"408", response(408, coded("ModelTimeoutException")), false},
		{"424", response(424, coded("ModelErrorException")), false},
		{"500", response(500, coded("InternalServerException")), false},
		{"502", response(502, errors.New("gateway")), false},
		{"504", response(504, errors.New("gateway")), false},
		{"no answer", response(0, errors.New("connection refused")), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, BedrockThrottled(tc.err))
			if tc.err != nil {
				require.False(t, BedrockThrottled(domain.CredentialsUnavailable(tc.err)), "the answer of a credential service is not Bedrock's")
			}
		})
	}
}

// A credential service answers inside the Bedrock call's error chain. Its answer
// is neither a refusal nor a failure of Bedrock.
func TestCredentialFailuresAreNotBedrockAnswers(t *testing.T) {
	response := func(status int, cause error) error {
		return &smithyhttp.ResponseError{Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}}, Err: cause}
	}
	for _, tc := range []struct {
		name             string
		err              error
		rejected, failed bool
	}{
		{"metadata 404", response(404, errors.New("request to EC2 IMDS failed")), true, true},
		{"metadata 403", response(403, errors.New("request to EC2 IMDS failed")), true, true},
		{"metadata 500", response(500, errors.New("request to EC2 IMDS failed")), false, true},
		{"denied code", response(403, &smithy.GenericAPIError{Code: "AccessDeniedException"}), true, true},
		{"validation code", &smithy.GenericAPIError{Code: "ValidationException"}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.rejected, BedrockRejected(tc.err))
			require.Equal(t, tc.failed, BedrockFailed(tc.err))
			marked := fmt.Errorf("operation error Bedrock Runtime: Converse, get identity: %w", domain.CredentialsUnavailable(tc.err))
			require.False(t, BedrockRejected(marked))
			require.False(t, BedrockFailed(marked))
			classified := bedrockError(marked)
			require.Equal(t, marked.Error(), classified.Error(), "the text names the credential service only")
			require.ErrorIs(t, classified, domain.ErrCredentialsUnavailable)
			require.ErrorIs(t, classified, tc.err)
			require.NotErrorIs(t, classified, domain.ErrModelRejected)
			require.NotErrorIs(t, classified, domain.ErrModelFailed)
		})
	}
}

func TestBedrockFailures(t *testing.T) {
	closeConnection := func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}
	for _, tc := range []struct {
		name   string
		serve  http.HandlerFunc
		failed bool
	}{
		{"424", bedrockErrorResponse(424, "ModelErrorException"), true},
		{"500", bedrockErrorResponse(500, "InternalServerException"), true},
		{"502", bedrockErrorResponse(502, ""), true},
		{"409", bedrockErrorResponse(409, "ConflictException"), true},
		{"closed connection", closeConnection, true},
		{"400", bedrockErrorResponse(400, "ValidationException"), false},
		{"403", bedrockErrorResponse(403, "AccessDeniedException"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, requests := bedrockRejectionClient(t, 1, tc.serve)
			_, err := client.ConverseWithModelAndSystem(t.Context(), "routed", "system", rejectionMessages(), .2, 100)
			require.Error(t, err)
			require.EqualValues(t, 1, requests.Load())
			require.Equal(t, tc.failed, errors.Is(err, domain.ErrModelFailed), "%v", err)
			require.Equal(t, !tc.failed, errors.Is(err, domain.ErrModelRejected), "%v", err)
		})
	}
	t.Run("blocked by the evidence check", func(t *testing.T) {
		client, requests := bedrockRejectionClient(t, 1, bedrockErrorResponse(500, ""))
		blocked := errors.New("database unavailable")
		ctx := domain.WithEvidenceCheck(t.Context(), func(context.Context) error { return blocked })
		_, err := client.ConverseWithModelAndSystem(ctx, "routed", "system", rejectionMessages(), .2, 100)
		require.Error(t, err)
		require.Zero(t, requests.Load(), "a blocked request is not sent")
		require.ErrorIs(t, err, domain.ErrEvidenceCheck)
		require.NotErrorIs(t, err, domain.ErrModelFailed)
		require.NotErrorIs(t, err, domain.ErrModelRejected)
	})
	t.Run("stream that cannot be opened", func(t *testing.T) {
		client, requests := bedrockRejectionClient(t, 1, bedrockErrorResponse(500, ""))
		_, err := client.ConverseStreamWithModelAndSystem(t.Context(), "routed", "system", rejectionMessages(), .2, 100, func(string) error { return nil })
		require.Error(t, err)
		require.EqualValues(t, 1, requests.Load())
		require.ErrorIs(t, err, domain.ErrModelFailed)
	})
}

func TestRejectedStatus(t *testing.T) {
	for status := range 600 {
		want := status >= 400 && status < 500 && status != 408 && status != 409 && status != 424 && status != 429
		require.Equal(t, want, domain.StatusRejected(status), status)
	}
}

func TestBedrockErrorLeavesOtherErrorsAlone(t *testing.T) {
	require.NoError(t, bedrockError(nil))
	for _, err := range []error{context.Canceled, context.DeadlineExceeded, errors.New("plain"), domain.ErrUpstreamThrottled} {
		require.Equal(t, err, bedrockError(err))
	}
}

func TestBedrockThrottlingIsMarkedAsThrottled(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
	}{
		{429, "ThrottlingException"},
		{503, "ServiceUnavailableException"},
		{400, "ThrottlingException"},
		{400, "ServiceQuotaExceededException"},
	} {
		t.Run(fmt.Sprintf("%d %s", tc.status, tc.code), func(t *testing.T) {
			for name, call := range map[string]func(*Client) error{
				"converse": func(c *Client) error {
					_, err := c.ConverseWithModelAndSystem(t.Context(), "routed", "system", rejectionMessages(), .2, 100)
					return err
				},
				"stream": func(c *Client) error {
					_, err := c.ConverseStreamWithModelAndSystem(t.Context(), "routed", "system", rejectionMessages(), .2, 100, func(string) error { return nil })
					return err
				},
			} {
				client, _ := bedrockRejectionClient(t, 1, bedrockErrorResponse(tc.status, tc.code))
				err := call(client)
				require.Error(t, err, name)
				require.ErrorIs(t, err, domain.ErrUpstreamThrottled, name)
				require.NotErrorIs(t, err, domain.ErrModelRejected, name)
				require.NotErrorIs(t, err, domain.ErrModelFailed, name)
				require.True(t, BedrockThrottled(err), name)
			}
		})
	}
}
