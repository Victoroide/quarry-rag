package config

import (
	"net/url"
	"strings"
	"testing"
	"time"
)

// rerankAddress returns a local base address that no test calls.
func rerankAddress() string {
	address := url.URL{Scheme: "http", Host: "localhost:8080", Path: "/v1"}
	return address.String()
}

func TestLoadHTTPRerankingWithoutAWS(t *testing.T) {
	base := rerankAddress() + "/"
	providerEnvironment(t)
	t.Setenv("OPENAI_API_KEY", "chat-key")
	t.Setenv("RERANK_BASE_URL", base)
	t.Setenv("RERANK_MODEL", "org/rerank-model:v2")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AWSRegion != "" || cfg.RerankBaseURL != base || cfg.RerankModel != "org/rerank-model:v2" || cfg.RerankAPIKey != "" || cfg.RerankTimeout != 5*time.Second {
		t.Fatal("unexpected HTTP reranking configuration")
	}
	t.Setenv("RERANK_API_KEY", "rerank-key")
	if cfg, err = Load(); err != nil || cfg.RerankAPIKey != "rerank-key" {
		t.Fatalf("API key not loaded: %v", err)
	}
}

func TestHTTPRerankingIsOffByDefault(t *testing.T) {
	providerEnvironment(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RerankBaseURL != "" || cfg.RerankModel != "" || cfg.RerankAPIKey != "" {
		t.Fatal("HTTP reranking enabled by default")
	}
}

func TestHTTPRerankingValidation(t *testing.T) {
	const (
		address = "config: RERANK_BASE_URL must be an absolute HTTP address without credentials, query or fragment"
		model   = "config: RERANK_MODEL must name a model without whitespace or control characters when RERANK_BASE_URL is set"
		key     = "config: RERANK_API_KEY must not contain whitespace or control characters"
	)
	base := rerankAddress()
	for _, tc := range []struct{ name, base, model, key, arn, want string }{
		{name: "model alone", model: "private", want: "config: RERANK_MODEL requires RERANK_BASE_URL"},
		{name: "key alone", key: "private", want: "config: RERANK_API_KEY requires RERANK_BASE_URL"},
		{name: "model with ARN", model: "private", arn: "arn:private", want: "config: RERANK_MODEL requires RERANK_BASE_URL"},
		{name: "two rerankers", base: base, model: "private", arn: "arn:private", want: "config: RERANK_BASE_URL and RERANK_MODEL_ARN must not both be set"},
		{name: "relative", base: "private/v1", model: "m", want: address},
		{name: "no scheme", base: "private:8080", model: "m", want: address},
		{name: "file", base: "file:/private", model: "m", want: address},
		{name: "credentials", base: strings.Replace(base, "localhost", "user:private@localhost", 1), model: "m", want: address},
		{name: "query", base: base + "?k=private", model: "m", want: address},
		{name: "empty query", base: base + "?", model: "m", want: address},
		{name: "fragment", base: base + "#private", model: "m", want: address},
		{name: "space", base: base + "/private ", model: "m", want: address},
		{name: "unparsable", base: base + "/private\x7f", model: "m", want: address},
		{name: "no model", base: base, want: model},
		{name: "blank model", base: base, model: " ", want: model},
		{name: "model with space", base: base, model: "private model", want: model},
		{name: "model with control character", base: base, model: "private\x7f", want: model},
		{name: "key with space", base: base, model: "m", key: "private key", want: key},
		{name: "key with newline", base: base, model: "m", key: "private\n", want: key},
	} {
		for _, fake := range []string{"false", "true"} {
			t.Run(tc.name+"/fake="+fake, func(t *testing.T) {
				providerEnvironment(t)
				t.Setenv("GO_RAG_FAKE_MODE", fake)
				t.Setenv("AWS_REGION", "us-east-1")
				t.Setenv("RERANK_BASE_URL", tc.base)
				t.Setenv("RERANK_MODEL", tc.model)
				t.Setenv("RERANK_API_KEY", tc.key)
				t.Setenv("RERANK_MODEL_ARN", tc.arn)
				_, err := Load()
				if err == nil || err.Error() != tc.want {
					t.Fatalf("error = %v, want %q", err, tc.want)
				}
				if strings.Contains(err.Error(), "private") {
					t.Fatal("validation exposed a value")
				}
			})
		}
	}
}
