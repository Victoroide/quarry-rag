package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/llm"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"
)

// whatever carries a secret in its text, as the errors of some libraries do.
type leaky struct{ text string }

func (e leaky) Error() string { return e.text }

type awsError struct{ code, message string }

func (e awsError) Error() string                 { return e.code + ": " + e.message }
func (e awsError) ErrorCode() string             { return e.code }
func (e awsError) ErrorMessage() string          { return e.message }
func (e awsError) ErrorFault() smithy.ErrorFault { return smithy.FaultServer }

// The sentence of a failure holds nothing from the text of the error, whatever the
// error is made of.
func TestExplainNeverRepeatsTheTextOfAnError(t *testing.T) {
	secrets := []string{testKey, testDBSecret, testAddrToken, "10.9.8.7", "The pump needs 3 bar."}
	carried := strings.Join(secrets, " ")
	address := &url.Error{Op: "Post", URL: "http://admin:" + testAddrToken + "@10.9.8.7:8080/v1/embeddings?key=" + testKey, Err: errors.New("dial tcp 10.9.8.7:8080: connect: connection refused")}
	q := asked{address: "OPENAI_BASE_URL", key: "OPENAI_API_KEY", model: "OPENAI_CHAT_MODEL", modelName: "qwen3:4b", limit: 15 * time.Second, limitSetting: "EMBED_TIMEOUT"}
	for name, err := range map[string]error{
		"unknown":            leaky{carried},
		"wrapped unknown":    fmt.Errorf("openai: %w", leaky{carried}),
		"address error":      address,
		"status with text":   fmt.Errorf("openai: HTTP status 502: %s", carried),
		"damaged answer":     fmt.Errorf("%w: %s", llm.ErrDamagedResponse, carried),
		"connection":         fmt.Errorf("%w: %s", llm.ErrConnectionFailed, carried),
		"denied":             fmt.Errorf("%w: %s", domain.ErrEmbeddingDenied, carried),
		"invalid embedding":  fmt.Errorf("%w: %s", embedder.ErrInvalidEmbedding, carried),
		"deadline":           fmt.Errorf("%w: %s", context.DeadlineExceeded, carried),
		"credentials":        fmt.Errorf("%w: %s", domain.ErrCredentialsUnavailable, carried),
		"AWS error":          awsError{"AccessDeniedException", carried},
		"AWS code with text": awsError{carried, carried},
		"config with values": &config.Error{Safe: "OPENAI_BASE_URL is wrong", Full: "config: " + carried},
	} {
		t.Run(name, func(t *testing.T) {
			sentence := explain(err, q)
			require.NotEmpty(t, sentence)
			for _, secret := range secrets {
				require.NotContains(t, sentence, secret)
			}
		})
	}
}

func TestExplainWordsEachKind(t *testing.T) {
	q := asked{address: "OPENAI_BASE_URL", key: "OPENAI_API_KEY", model: "OPENAI_CHAT_MODEL", modelName: "qwen3:4b", limit: 1500 * time.Millisecond, limitSetting: "SYNTHESIS_TIMEOUT"}
	for want, err := range map[string]error{
		"no answer within 1.5 s (SYNTHESIS_TIMEOUT)": context.DeadlineExceeded,
		"stopped before the answer came":             context.Canceled,
		"AWS answered AccessDeniedException; check OPENAI_CHAT_MODEL, AWS_REGION and the rights of the AWS login":                                      awsError{"AccessDeniedException", "x"},
		"the model returns 1024 dimensions, but EMBEDDING_DIMENSIONS is 768":                                                                           fmt.Errorf("%w: got 1024 dimensions, want 768", embedder.ErrInvalidEmbedding),
		"the server refused the request (HTTP status 400); check OPENAI_CHAT_MODEL and OPENAI_BASE_URL":                                                errors.New("openai: HTTP status 400"),
		"the server is busy and asks to wait (HTTP status 429)":                                                                                        errors.New("openai: HTTP status 429: upstream service is busy"),
		"the request failed for a reason that this command does not show, because it could name a secret; check OPENAI_CHAT_MODEL and OPENAI_BASE_URL": errors.New("something else"),
	} {
		require.Equal(t, want, explain(err, q))
	}
	require.Equal(t, "the server has nothing at this address (HTTP status 404); check OPENAI_BASE_URL", explain(errors.New("openai: HTTP status 404"), asked{address: "OPENAI_BASE_URL"}))
	require.Equal(t, "the server sends the request to another address (HTTP status 302); check OPENAI_BASE_URL", explain(errors.New("openai: HTTP status 302"), q))
	require.Equal(t, "the server refused the request (HTTP status 401); check OCR_BASE_URL", explain(errors.New("ocr: the text recognition server answered with status 401"), asked{address: "OCR_BASE_URL"}))
	require.Equal(t, "no answer from the server; is the server running?", explain(llm.ErrConnectionFailed, asked{}))
}

func TestScrubberRemovesSecretsAndAddresses(t *testing.T) {
	cfg := &config.Config{
		OpenAIAPIKey: testKey, RerankAPIKey: testRerankKey, ServiceTokens: []string{"service-token-1"},
		DatabaseURL:   "postgres://rag:" + testDBSecret + "@db.internal:5432/rag",
		OpenAIBaseURL: "http://u:" + testAddrToken + "@models.internal/v1",
	}
	cfg.AWSSecretKey = "aws-secret-value"
	clean := newScrubber(cfg)
	text := clean.clean("a " + testKey + " b " + testRerankKey + " c service-token-1 d " + testDBSecret + " e " + testAddrToken +
		" f aws-secret-value g " + cfg.DatabaseURL + " h https://other.example/path?x=1 i")
	for _, secret := range []string{testKey, testRerankKey, "service-token-1", testDBSecret, testAddrToken, "aws-secret-value", "db.internal", "other.example"} {
		require.NotContains(t, text, secret)
	}
	require.Contains(t, text, "a *** b ***")

	// A server without keys often gets a word as its key.
	cfg.OpenAIAPIKey = "none"
	require.Equal(t, "none failed, none waiting", newScrubber(cfg).clean("none failed, none waiting"))
}

func TestExplainNamesAMissingProfile(t *testing.T) {
	err := fmt.Errorf("s3: load aws config: %w", awsconfig.SharedConfigProfileNotExistError{Profile: "account-7", Err: errors.New("x")})
	require.Equal(t, "the AWS profile does not exist here; check AWS_PROFILE and the files of the AWS login", explain(err, asked{}))
}

// The search for AWS credentials ends at limits of its own.
func TestExplainNamesMissingCredentialsBeforeATimeLimit(t *testing.T) {
	err := domain.CredentialsUnavailable(fmt.Errorf("metadata: %w", context.DeadlineExceeded))
	require.Contains(t, explain(err, asked{limit: 15 * time.Second}), "no credentials for AWS")
}
