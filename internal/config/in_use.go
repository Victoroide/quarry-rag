package config

import (
	"fmt"
	"os"
	"strings"
	"unicode"

	"github.com/Victoroide/quarry-rag/internal/domain"
)

// offlineReason is why a provider setting does nothing in offline mode.
const offlineReason = "offline mode (GO_RAG_FAKE_MODE=true) calls no provider"

// What a start warning says about a setting.
const (
	stateNotUsed          = "set but not used"
	stateMalformedNotUsed = "malformed and not used"
	stateMalformed        = "malformed"
)

// warnSetting records one start warning. A wrong value that the present
// configuration can run with must not stop a start that worked before, so it is
// named here and not rejected. The message never contains the value.
func (c *Config) warnSetting(key, state, why string) {
	c.Warnings = append(c.Warnings, fmt.Sprintf("%s is %s: %s", key, state, why))
}

// warnRetiredSettings names the settings that a start still accepts but no longer reads:
// excerpts always follow their rank, and no line boundaries are stored. A value that was
// allowed before is accepted, so an update stops nobody; a wrong one still ends the start.
func (c *Config) warnRetiredSettings() error {
	if policy := os.Getenv("SYNTHESIS_CONTEXT_POLICY"); policy != "" {
		if policy != "ranked" && policy != "diverse" {
			return ruleError("SYNTHESIS_CONTEXT_POLICY must be ranked or diverse")
		}
		c.warnSetting("SYNTHESIS_CONTEXT_POLICY", stateNotUsed, "excerpts always follow their rank; delete the line")
	}
	if strings.TrimSpace(os.Getenv("PRESERVE_SOURCE_LINE_BOUNDARIES")) != "" {
		if _, err := envBoolOrDefault("PRESERVE_SOURCE_LINE_BOUNDARIES", false); err != nil {
			return err
		}
		c.warnSetting("PRESERVE_SOURCE_LINE_BOUNDARIES", stateNotUsed, "no line boundaries are stored; delete the line")
	}
	return nil
}

// checkModelNames checks the settings that name a model. A Bedrock identifier
// has no whitespace or control characters. A server behind an OpenAI-compatible
// address can use any name, so only a blank one is malformed, and
// validateProviders has already refused it for a selected provider. A malformed
// name stops the start only when ordinary requests call the model.
func (c *Config) checkModelNames() error {
	type modelSetting struct {
		key, value, providerKey, provider, want string
		malformed                               func(string) bool
	}
	for _, model := range []modelSetting{
		{"BEDROCK_EMBED_MODEL", c.BedrockEmbedModel, "EMBEDDING_PROVIDER", c.EmbeddingProvider, "bedrock", malformedBedrockModel},
		{"BEDROCK_PRIMARY_MODEL", c.BedrockPrimaryModel, "LLM_PROVIDER", c.LLMProvider, "bedrock", malformedBedrockModel},
		{"BEDROCK_FALLBACK_MODEL", c.BedrockFallbackModel, "LLM_PROVIDER", c.LLMProvider, "bedrock", malformedBedrockModel},
		{"OPENAI_CHAT_MODEL", c.OpenAIChatModel, "LLM_PROVIDER", c.LLMProvider, "openai", blank},
		{"OPENAI_EMBEDDING_MODEL", c.OpenAIEmbeddingModel, "EMBEDDING_PROVIDER", c.EmbeddingProvider, "openai", blank},
	} {
		if model.value == "" || !model.malformed(model.value) {
			continue
		}
		synthesis := model.providerKey == "LLM_PROVIDER"
		switch {
		case c.FakeMode:
			c.warnSetting(model.key, stateMalformedNotUsed, offlineReason)
		case model.provider != model.want:
			c.warnSetting(model.key, stateMalformedNotUsed, fmt.Sprintf("%s is %s, not %s", model.providerKey, model.provider, model.want))
		case synthesis && c.QueryAnswerPolicy == QueryAnswerPolicyEvidenceOnly:
			c.warnSetting(model.key, stateMalformedNotUsed, "QUERY_ANSWER_POLICY is evidence_only, which calls no synthesis model")
		case model.key == "BEDROCK_PRIMARY_MODEL" && c.SynthesisModel == "fallback":
			c.warnSetting(model.key, stateMalformedNotUsed, "SYNTHESIS_MODEL is fallback, which never calls the primary model")
		case model.key == "BEDROCK_FALLBACK_MODEL" && c.SynthesisModel == "primary":
			c.warnSetting(model.key, stateMalformed, "SYNTHESIS_MODEL is primary, so only a request with a very long context calls this model, and that call fails")
		default:
			return ruleError("%s must name a model without whitespace or control characters", model.key)
		}
	}
	return nil
}

func blank(value string) bool { return strings.TrimSpace(value) == "" }

func malformedBedrockModel(name string) bool {
	return blank(name) || strings.ContainsFunc(name, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
}

// checkSynthesisModel checks the Bedrock routing policy. An OpenAI-compatible
// chat endpoint has one model and no routing, so the policy is not used there.
func (c *Config) checkSynthesisModel() error {
	if c.LLMProvider == "openai" && !c.FakeMode {
		if c.SynthesisModel != "" && c.SynthesisModel != "fallback" {
			c.warnSetting("SYNTHESIS_MODEL", stateNotUsed, "LLM_PROVIDER is openai, which has one chat model and no routing")
		}
		return nil
	}
	switch c.SynthesisModel {
	case "primary", "fallback", "hybrid":
		return nil
	}
	return ruleError("SYNTHESIS_MODEL must be primary, fallback or hybrid")
}

// checkPostgresVectorDimensions applies the largest vector that the PostgreSQL
// store accepts. The limit is the one of the store, defined once in domain.
// Offline mode keeps its vectors in memory, so a larger value is only reported.
func (c *Config) checkPostgresVectorDimensions() error {
	if c.VectorStore != "postgres" || c.EmbeddingDimensions <= domain.MaxPGVectorDimensions {
		return nil
	}
	if c.FakeMode {
		c.warnSetting("EMBEDDING_DIMENSIONS", fmt.Sprintf("above the PostgreSQL limit of %d", domain.MaxPGVectorDimensions), "offline mode (GO_RAG_FAKE_MODE=true) keeps vectors in memory and accepts it, but VECTOR_STORE=postgres outside offline mode does not")
		return nil
	}
	return ruleError("EMBEDDING_DIMENSIONS must be between 1 and %d with VECTOR_STORE=postgres", domain.MaxPGVectorDimensions)
}

// libpqNamesServer reports whether the standard PostgreSQL environment names
// the server. A DATABASE_URL of only whitespace is then a complete connection
// string, because the driver reads the rest from that environment, and an
// installation that depends on it keeps starting.
func libpqNamesServer() bool {
	for _, key := range []string{"PGHOST", "PGHOSTADDR", "PGSERVICE"} {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			return true
		}
	}
	return false
}

// requirementMissing reports whether a required setting is absent: empty, or
// only whitespace. Whitespace alone stays accepted where the service can run
// with it: DATABASE_URL that the PostgreSQL environment completes, and AWS_REGION
// when no request calls AWS.
func (c *Config) requirementMissing(name, value string) bool {
	switch {
	case value == "":
		return true
	case !blank(value):
		return false
	case name == "DATABASE_URL":
		return !libpqNamesServer()
	case name == "AWS_REGION":
		return c.EmbeddingProvider == "bedrock" || c.S3Bucket != "" || c.QueryAnswerPolicy != QueryAnswerPolicyEvidenceOnly
	}
	return true
}
