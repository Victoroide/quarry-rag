package config

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func providerEnvironment(t *testing.T) {
	t.Helper()
	awsConfigEnvironment(t)
	t.Setenv("LLM_PROVIDER", "openai")
	t.Setenv("EMBEDDING_PROVIDER", "openai")
	server := httptest.NewServer(nil)
	t.Cleanup(server.Close)
	t.Setenv("OPENAI_BASE_URL", server.URL+"/v1/")
	t.Setenv("OPENAI_CHAT_MODEL", "chat")
	t.Setenv("OPENAI_EMBEDDING_MODEL", "embed")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("AWS_REGION", "")
	t.Setenv("S3_BUCKET", "")
	t.Setenv("EMBEDDING_DIMENSIONS", "3")
}

func TestOpenAIProviderConfiguration(t *testing.T) {
	for _, dimensions := range []string{"1", "3", "4096"} {
		t.Run(dimensions, func(t *testing.T) {
			providerEnvironment(t)
			t.Setenv("EMBEDDING_DIMENSIONS", dimensions)
			if _, err := Load(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestBedrockMissingVariableOrder(t *testing.T) {
	awsConfigEnvironment(t)
	t.Setenv("LLM_PROVIDER", "")
	t.Setenv("EMBEDDING_PROVIDER", "")
	t.Setenv("AWS_REGION", "")
	t.Setenv("PINECONE_API_KEY", "")
	t.Setenv("PINECONE_INDEX_NAME", "")
	_, err := Load()
	const want = "config: missing required environment variables: [AWS_REGION PINECONE_API_KEY PINECONE_INDEX_NAME]"
	if err == nil || err.Error() != want {
		t.Fatalf("expected %q, got %v", want, err)
	}
}

func TestProviderValidation(t *testing.T) {
	for _, tc := range []struct{ key, value, want string }{
		{"LLM_PROVIDER", "unknown", "LLM_PROVIDER"},
		{"EMBEDDING_PROVIDER", "unknown", "EMBEDDING_PROVIDER"},
		{"OPENAI_BASE_URL", "", "OPENAI_BASE_URL"},
		{"OPENAI_BASE_URL", "relative/path", "OPENAI_BASE_URL"},
		{"OPENAI_BASE_URL", "file:/tmp/socket", "OPENAI_BASE_URL"},
		{"OPENAI_CHAT_MODEL", "", "OPENAI_CHAT_MODEL"},
		{"OPENAI_EMBEDDING_MODEL", " ", "OPENAI_EMBEDDING_MODEL"},
		{"OPENAI_API_KEY", "private\nkey", "OPENAI_API_KEY"},
		{"EMBEDDING_DIMENSIONS", "0", "EMBEDDING_DIMENSIONS"},
		{"EMBEDDING_DIMENSIONS", "4097", "EMBEDDING_DIMENSIONS"},
		{"LLM_PROVIDER", "bedrock", "AWS_REGION"},
		{"EMBEDDING_PROVIDER", "bedrock", "AWS_REGION"},
		{"S3_BUCKET", "bucket", "AWS_REGION"},
		{"RERANK_MODEL_ARN", "arn:aws:bedrock:us-east-1::foundation-model/amazon.rerank-v1:0", "AWS_REGION"},
	} {
		t.Run(tc.key+tc.value, func(t *testing.T) {
			providerEnvironment(t)
			t.Setenv(tc.key, tc.value)
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %s validation error, got %v", tc.want, err)
			}
			if strings.Contains(err.Error(), "private") {
				t.Fatal("validation exposed a secret")
			}
		})
	}
}

func TestOpenAIRejectsBedrockGuardrails(t *testing.T) {
	providerEnvironment(t)
	t.Setenv("BEDROCK_GUARDRAIL_ID", "guardrail")
	t.Setenv("BEDROCK_GUARDRAIL_VERSION", "1")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "LLM_PROVIDER") {
		t.Fatalf("expected guardrail provider error, got %v", err)
	}
}

func TestBedrockSamplingSettings(t *testing.T) {
	variables := []string{"BEDROCK_PRIMARY_SAMPLING", "BEDROCK_FALLBACK_SAMPLING"}

	t.Run("defaults to auto", func(t *testing.T) {
		for _, empty := range []bool{false, true} {
			awsConfigEnvironment(t)
			for _, name := range variables {
				if empty {
					t.Setenv(name, "")
				}
			}
			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if cfg.BedrockPrimarySampling != BedrockSamplingAuto || cfg.BedrockFallbackSampling != BedrockSamplingAuto {
				t.Fatalf("empty=%v: settings = %q, %q; want auto", empty, cfg.BedrockPrimarySampling, cfg.BedrockFallbackSampling)
			}
		}
	})

	t.Run("accepts each value", func(t *testing.T) {
		for _, name := range variables {
			for _, value := range []string{BedrockSamplingAuto, BedrockSamplingTemperatureTopP, BedrockSamplingTemperature, BedrockSamplingNone} {
				t.Run(name+"/"+value, func(t *testing.T) {
					awsConfigEnvironment(t)
					t.Setenv(name, value)
					cfg, err := Load()
					if err != nil {
						t.Fatal(err)
					}
					got := cfg.BedrockPrimarySampling
					if name == "BEDROCK_FALLBACK_SAMPLING" {
						got = cfg.BedrockFallbackSampling
					}
					if got != value {
						t.Fatalf("%s = %q, want %q", name, got, value)
					}
				})
			}
		}
	})

	t.Run("rejects other values", func(t *testing.T) {
		for _, name := range variables {
			for _, value := range []string{"Temperature", "top_p", "both", " none", "none ", "AUTO"} {
				t.Run(name+"/"+value, func(t *testing.T) {
					awsConfigEnvironment(t)
					t.Setenv(name, value)
					_, err := Load()
					want := "config: " + name + " must be auto, temperature_top_p, temperature or none"
					if err == nil || err.Error() != want {
						t.Fatalf("error = %v, want %q (without the rejected value)", err, want)
					}
				})
			}
		}
	})

	t.Run("requires bedrock", func(t *testing.T) {
		for _, name := range variables {
			providerEnvironment(t)
			t.Setenv(name, "none")
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), "LLM_PROVIDER") || !strings.Contains(err.Error(), name) {
				t.Fatalf("%s: expected provider error naming the variable, got %v", name, err)
			}
			t.Setenv(name, "auto")
			if _, err := Load(); err != nil {
				t.Fatalf("%s=auto with openai: %v", name, err)
			}
		}
	})

	t.Run("openai still rejects an unknown value", func(t *testing.T) {
		providerEnvironment(t)
		t.Setenv("BEDROCK_FALLBACK_SAMPLING", "both")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "BEDROCK_FALLBACK_SAMPLING") {
			t.Fatalf("expected an error naming the variable, got %v", err)
		}
	})

	t.Run("one model has one setting", func(t *testing.T) {
		awsConfigEnvironment(t)
		t.Setenv("BEDROCK_PRIMARY_MODEL", "x")
		t.Setenv("BEDROCK_FALLBACK_MODEL", "x")
		t.Setenv("BEDROCK_PRIMARY_SAMPLING", "none")
		t.Setenv("BEDROCK_FALLBACK_SAMPLING", "temperature")
		_, err := Load()
		if err == nil || !strings.Contains(err.Error(), "BEDROCK_PRIMARY_SAMPLING") || !strings.Contains(err.Error(), "BEDROCK_FALLBACK_SAMPLING") {
			t.Fatalf("expected an error naming both variables, got %v", err)
		}
		t.Setenv("BEDROCK_FALLBACK_SAMPLING", "none")
		if _, err := Load(); err != nil {
			t.Fatalf("equal settings rejected: %v", err)
		}
	})

	t.Run("different models may differ", func(t *testing.T) {
		awsConfigEnvironment(t)
		t.Setenv("BEDROCK_PRIMARY_SAMPLING", "none")
		t.Setenv("BEDROCK_FALLBACK_SAMPLING", "temperature")
		if _, err := Load(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestMixedProviderConfiguration(t *testing.T) {
	for _, provider := range []string{"chat", "embedding"} {
		t.Run(provider, func(t *testing.T) {
			providerEnvironment(t)
			t.Setenv("AWS_REGION", "us-east-1")
			if provider == "chat" {
				t.Setenv("EMBEDDING_PROVIDER", "bedrock")
				t.Setenv("EMBEDDING_DIMENSIONS", "1024")
				t.Setenv("OPENAI_EMBEDDING_MODEL", "")
			} else {
				t.Setenv("LLM_PROVIDER", "bedrock")
				t.Setenv("OPENAI_CHAT_MODEL", "")
				t.Setenv("BEDROCK_GUARDRAIL_ID", "guardrail")
				t.Setenv("BEDROCK_GUARDRAIL_VERSION", "1")
			}
			if _, err := Load(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestOpenAIBaseAddressValidation(t *testing.T) {
	for _, suffix := range []string{"?key=private", "#private", "?"} {
		t.Run(suffix, func(t *testing.T) {
			providerEnvironment(t)
			server := httptest.NewServer(nil)
			defer server.Close()
			t.Setenv("OPENAI_BASE_URL", server.URL+suffix)
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), "OPENAI_BASE_URL") || strings.Contains(err.Error(), "private") {
				t.Fatalf("unsafe validation: %v", err)
			}
		})
	}
}

func TestOpenAIChatRequestSettings(t *testing.T) {
	const (
		sampling   = "OPENAI_CHAT_SAMPLING"
		limitField = "OPENAI_CHAT_TOKEN_LIMIT_FIELD"
	)

	t.Run("defaults", func(t *testing.T) {
		for _, empty := range []bool{false, true} {
			providerEnvironment(t)
			if empty {
				t.Setenv(sampling, "")
				t.Setenv(limitField, "")
			}
			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if cfg.OpenAIChatSampling != OpenAIChatSamplingTemperature || cfg.OpenAIChatTokenLimitField != OpenAIChatTokenLimitMaxTokens {
				t.Fatalf("empty=%v: settings = %q, %q; want temperature, max_tokens", empty, cfg.OpenAIChatSampling, cfg.OpenAIChatTokenLimitField)
			}
		}
	})

	t.Run("accepts each value", func(t *testing.T) {
		for _, samplingValue := range []string{OpenAIChatSamplingTemperature, OpenAIChatSamplingNone} {
			for _, limitValue := range []string{OpenAIChatTokenLimitMaxTokens, OpenAIChatTokenLimitMaxCompletionTokens} {
				t.Run(samplingValue+"/"+limitValue, func(t *testing.T) {
					providerEnvironment(t)
					t.Setenv(sampling, samplingValue)
					t.Setenv(limitField, limitValue)
					cfg, err := Load()
					if err != nil {
						t.Fatal(err)
					}
					if cfg.OpenAIChatSampling != samplingValue || cfg.OpenAIChatTokenLimitField != limitValue {
						t.Fatalf("settings = %q, %q; want %q, %q", cfg.OpenAIChatSampling, cfg.OpenAIChatTokenLimitField, samplingValue, limitValue)
					}
				})
			}
		}
	})

	t.Run("rejects other values", func(t *testing.T) {
		for name, rejected := range map[string][]string{
			sampling:   {"auto", "temperature_top_p", "top_p", "Temperature", " none", "none "},
			limitField: {"auto", "max_output_tokens", "maxTokens", "MAX_TOKENS", " max_tokens"},
		} {
			want := "config: " + sampling + " must be temperature or none"
			if name == limitField {
				want = "config: " + limitField + " must be max_tokens or max_completion_tokens"
			}
			for _, value := range rejected {
				t.Run(name+"/"+value, func(t *testing.T) {
					providerEnvironment(t)
					t.Setenv(name, value)
					if _, err := Load(); err == nil || err.Error() != want {
						t.Fatalf("error = %v, want %q (without the rejected value)", err, want)
					}
				})
				t.Run("bedrock/"+name+"/"+value, func(t *testing.T) {
					awsConfigEnvironment(t)
					t.Setenv(name, value)
					if _, err := Load(); err == nil || err.Error() != want {
						t.Fatalf("error = %v, want %q", err, want)
					}
				})
			}
		}
	})

	t.Run("requires openai", func(t *testing.T) {
		for name, value := range map[string]string{sampling: OpenAIChatSamplingNone, limitField: OpenAIChatTokenLimitMaxCompletionTokens} {
			want := "config: " + name + " requires LLM_PROVIDER=openai"
			t.Run(name, func(t *testing.T) {
				awsConfigEnvironment(t)
				t.Setenv(name, value)
				if _, err := Load(); err == nil || err.Error() != want {
					t.Fatalf("error = %v, want %q", err, want)
				}
			})
			t.Run("bedrock chat with openai embeddings/"+name, func(t *testing.T) {
				providerEnvironment(t)
				t.Setenv("LLM_PROVIDER", "bedrock")
				t.Setenv(name, value)
				if _, err := Load(); err == nil || err.Error() != want {
					t.Fatalf("error = %v, want %q", err, want)
				}
			})
		}
		awsConfigEnvironment(t)
		t.Setenv(sampling, OpenAIChatSamplingTemperature)
		t.Setenv(limitField, OpenAIChatTokenLimitMaxTokens)
		if _, err := Load(); err != nil {
			t.Fatalf("defaults with bedrock: %v", err)
		}
	})
}
