// Package config handles environment-based configuration loading and validation.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/Victoroide/quarry-rag/internal/evaluation"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/subjectauth"
)

// Authorization modes control whether the service trusts the caller or enforces grants.
const (
	AuthzModeService = "service"
	AuthzModeGrants  = "grants"
)

// Query answer policies control which answer modes callers can use.
const (
	QueryAnswerPolicyBoth         = "both"
	QueryAnswerPolicyEvidenceOnly = "evidence_only"
)

// Bedrock sampling settings choose the sampling parameters that synthesis
// requests to one Bedrock model carry.
const (
	BedrockSamplingAuto            = "auto"
	BedrockSamplingTemperatureTopP = "temperature_top_p"
	BedrockSamplingTemperature     = "temperature"
	BedrockSamplingNone            = "none"
)

// OpenAI chat settings choose the sampling parameter and the token limit field
// that OpenAI-compatible chat requests carry.
const (
	OpenAIChatSamplingTemperature = "temperature"
	OpenAIChatSamplingNone        = "none"

	OpenAIChatTokenLimitMaxTokens           = "max_tokens"
	OpenAIChatTokenLimitMaxCompletionTokens = "max_completion_tokens"
)

// PDF OCR modes control which pages can trigger text detection.
const (
	OCRPDFImageOnly = "image_only"
	OCRPDFMixed     = "mixed"
)

// PDF layout modes control whether plain parser extraction or Textract layout analysis is used.
const (
	PDFLayoutPlain    = "plain"
	PDFLayoutTextract = "textract"
)

const (
	// DefaultSynthesisContextTokens is the default of SYNTHESIS_CONTEXT_TOKENS.
	DefaultSynthesisContextTokens = 4000
	// RepeatSynthesisContextTokens leaves a prompt that a context window of 4,096
	// tokens usually holds.
	RepeatSynthesisContextTokens = 2400
)

// Embedding contexts name what the vectors of a chunk hold beside its text.
const (
	EmbeddingContextNone = "none"
	EmbeddingContextName = "name"

	// An embedding input profile below these limits leaves too little room beside a name.
	// The last one holds for bytes and for characters.
	minNamedInputTokens = 256
	minNamedInputBytes  = 1024
)

// Config holds all operational parameters for the service.
// Every field is populated from environment variables at startup.
type Config struct {
	ServerHost string
	ServerPort string

	LLMProvider            string
	EmbeddingProvider      string
	EmbeddingModelRevision string
	// EmbeddingModelCheck compares the embedding model with the stored vectors when the server starts.
	EmbeddingModelCheck    bool
	ExtractionChunkVersion string
	OpenAIBaseURL          string
	OpenAIAPIKey           string
	OpenAIChatModel        string
	// OpenAIChatSampling and OpenAIChatTokenLimitField choose whether chat
	// requests carry a temperature and which field carries the token limit.
	// Each is one of the OpenAIChat constants.
	OpenAIChatSampling        string
	OpenAIChatTokenLimitField string
	OpenAIEmbeddingModel      string
	// OpenAIEmbeddingBaseURL and OpenAIEmbeddingAPIKey select a separate
	// endpoint for embeddings. Read the effective values through
	// EmbeddingBaseURL and EmbeddingAPIKey.
	OpenAIEmbeddingBaseURL string
	OpenAIEmbeddingAPIKey  string

	AWSRegion      string
	AWSAccessKeyID string
	AWSSecretKey   string

	BedrockEmbedModel    string
	BedrockPrimaryModel  string
	BedrockFallbackModel string

	// BedrockPrimarySampling and BedrockFallbackSampling choose the sampling
	// parameters that synthesis requests to BedrockPrimaryModel and
	// BedrockFallbackModel carry. Each is one of the BedrockSampling constants.
	BedrockPrimarySampling  string
	BedrockFallbackSampling string

	BedrockGuardrailID      string
	BedrockGuardrailVersion string

	PineconeAPIKey    string
	PineconeIndexName string

	DatabaseURL string
	// DatabaseSchema (DATABASE_SCHEMA) names the PostgreSQL schema that holds
	// the metadata corpus. Empty keeps resolving it through the search path.
	DatabaseSchema string

	VectorStore           string
	PGVectorExactScopeMax int
	// KeywordSearch joins a search for the words of the question with the one for
	// vectors, and stores the words of every new chunk.
	KeywordSearch bool
	// VectorGeneration (VECTOR_GENERATION) selects the vector target recorded by
	// a reindex. Empty selects the legacy target.
	VectorGeneration string

	WorkerQueueSize         int
	EmbedConcurrency        int
	LocalRetrievalThreshold float64
	MaxChunksPerQuery       int

	ChunkTokenSize int
	ChunkOverlap   int

	EmbeddingDimensions   int
	EmbeddingInputProfile *embeddinginput.Profile
	// EmbeddingContext chooses what the vectors of a chunk hold beside its text. It is
	// one of the EmbeddingContext constants.
	EmbeddingContext string

	S3Bucket       string
	MaxUploadBytes int64

	OCRProvider   string
	OCRPDFMode    string
	PDFLayoutMode string
	OCRTimeout    time.Duration
	// OCRBaseURL is the address of the Tika server. OCRMaxPages, OCRConcurrency and OCRQueueMaxBytes limit the scans for it.
	OCRBaseURL       string
	OCRMaxPages      int
	OCRConcurrency   int
	OCRQueueMaxBytes int64

	// SynthesisModel selects primary, fallback or hybrid answer routing.
	SynthesisModel string
	// SynthesisInputProfile enables complete pre-synthesis input counting and budgeting.
	SynthesisInputProfile     string
	SynthesisOpenAIDeployment string

	// SynthesisContextTokens bounds the estimated tokens in excerpt bodies.
	SynthesisContextTokens int
	// SynthesisContextRepeatTokens is the bound with which a query is tried once more
	// when the model refuses the prompt as too long. Load sets it only while
	// SYNTHESIS_CONTEXT_TOKENS is not set; 0 means that no query is repeated.
	SynthesisContextRepeatTokens int
	// SynthesisMaxOutputTokens bounds the output tokens of one answer, including
	// the reasoning tokens of models that count them against the limit. 0, as in a
	// Config built without Load, means 1024.
	SynthesisMaxOutputTokens int
	// SynthesisRelativeScoreFloor sets the minimum score relative to the best match.
	SynthesisRelativeScoreFloor float64

	// FakeMode (GO_RAG_FAKE_MODE) runs the service fully offline: deterministic
	// in-memory vector store, embedder, and LLM. No AWS/Pinecone credentials
	// required. DATABASE_URL is still used for metadata (local Postgres in QA).
	// QA/local only — never enable in production.
	FakeMode bool

	// ServiceToken is merged with ServiceTokens to protect service routes.
	ServiceToken string

	AuthzMode        string
	SubjectAuthority SubjectAuthorityConfig

	S3ExpectedBucketOwner string
	// SourceUploadJournal records each original file's owner before it is written.
	SourceUploadJournal bool
	// DocumentTextDownload serves the whole stored text of completed documents.
	DocumentTextDownload bool

	PineconeUpsertBatchSize       int
	PineconeTimeout               time.Duration
	PineconeMaxAttempts           int
	HostedVisibilityRefill        bool
	HostedVisibilityExtraRequests int
	HostedVectorManifest          bool
	HostedVectorSweepInterval     time.Duration
	HostedVectorSweepPageSize     int
	HostedVectorSweepBudget       int
	HostedVectorDrainDelay        time.Duration
	HostedVectorConvergenceDelay  time.Duration

	ExtractIsolation         bool
	ExtractTimeout           time.Duration
	ExtractConcurrency       int
	ExtractMemoryLimitMB     int
	ExtractQueueTimeout      time.Duration
	DOCStories               extractor.DOCStories
	DOCXStories              extractor.DOCXStories
	MaxAllowedDocumentIDs    int
	RequireDocumentAllowlist bool

	// DocumentSetsEnabled lets a grants-mode query select documents through an
	// immutable, expiring set owned by its subject.
	DocumentSetsEnabled bool
	// DocumentSetMaxMembers is the most members a set may have and the most
	// authorized documents one set query may search.
	DocumentSetMaxMembers int
	// DocumentSetMaxBatches is the total hosted search attempts of one set query.
	DocumentSetMaxBatches int

	IngestWorkers      int
	IngestMaxAttempts  int
	IngestLease        time.Duration
	IngestJobTimeout   time.Duration
	IngestPollInterval time.Duration
	// IngestOutageLimit is how long after its acceptance a document waits for a server that is away without using up
	// its attempts.
	IngestOutageLimit  time.Duration
	IngestContentDedup domain.ContentDedup

	IndexVisibilityTimeout time.Duration
	IndexVisibilityMode    string

	AWSSessionToken    string
	AWSMaxAttempts     int
	EmbedTimeout       time.Duration
	ShutdownDrainDelay time.Duration
	HealthCacheTTL     time.Duration

	ServiceTokens []string

	QueryTimeout      time.Duration
	QueryAnswerPolicy string
	SynthesisTimeout  time.Duration
	QueryConcurrency  int
	QueryQueueTimeout time.Duration
	MinRelevanceScore float64
	HTTPReadTimeout   time.Duration
	HTTPWriteTimeout  time.Duration
	HTTPIdleTimeout   time.Duration
	LogLevel          slog.Level
	MetricsAddr       string
	// MCPHTTP is filled by LoadMCPHTTP, which only the server calls.
	MCPHTTP  MCPHTTPConfig
	Warnings []string
	Tracing  TracingConfig

	// LegacyDeletionConcurrency caps the guarded ID-only deletions one replica
	// runs at once. Zero derives the cap from the pool size.
	LegacyDeletionConcurrency int

	EvaluationCollectionPrefix string
	NoEvidenceCatalogFile      string

	RerankModelARN string
	// RerankBaseURL, RerankModel and RerankAPIKey select a compatible HTTP rerank
	// endpoint in place of RerankModelARN.
	RerankBaseURL string
	RerankModel   string
	RerankAPIKey  string
	RerankTimeout time.Duration

	RoutingPolicy             string
	RoutingMargin             *float64
	RoutingProfileFile        string
	RoutingEmbeddingRevision  string
	EffectiveRoutingMargin    float64
	RoutingCalibrationMatched bool
	RoutingProfileVersion     string

	CitationSupportModel           string
	CitationSupportEndpoint        string
	CitationSupportToken           string
	CitationSupportCalibrationFile string
	CitationSupportTimeout         time.Duration
	CitationSupportMaxPairs        int
}

// ListenAddr returns the TCP address on which the API server listens.
func (c *Config) ListenAddr() string {
	return net.JoinHostPort(c.ServerHost, c.ServerPort)
}

// LocalConnectAddr returns the TCP address that local clients use to reach the API listener.
func (c *Config) LocalConnectAddr() string {
	host := c.ServerHost
	if host == "" {
		host = "127.0.0.1"
	} else if addr, err := netip.ParseAddr(host); err == nil && addr.Unmap().IsUnspecified() {
		if addr.Unmap().Is4() {
			host = "127.0.0.1"
		} else {
			host = "::1"
		}
	}
	return net.JoinHostPort(host, c.ServerPort)
}

// ConfiguredAuthzMode returns the effective authorization mode before validation.
func ConfiguredAuthzMode() string {
	return envOrDefault("AUTHZ_MODE", AuthzModeService)
}

// Load reads configuration from environment variables, applies defaults,
// and validates required fields.
func Load() (*Config, error) {
	cfg := &Config{
		AuthzMode:                 ConfiguredAuthzMode(),
		MetricsAddr:               os.Getenv("METRICS_ADDR"),
		ServerHost:                os.Getenv("SERVER_HOST"),
		ServerPort:                envOrDefault("SERVER_PORT", "8081"),
		BedrockEmbedModel:         envOrDefault("BEDROCK_EMBED_MODEL", "amazon.titan-embed-text-v2:0"),
		BedrockPrimaryModel:       envOrDefault("BEDROCK_PRIMARY_MODEL", "amazon.nova-micro-v1:0"),
		BedrockFallbackModel:      envOrDefault("BEDROCK_FALLBACK_MODEL", "us.meta.llama4-maverick-17b-instruct-v1:0"),
		BedrockPrimarySampling:    envOrDefault("BEDROCK_PRIMARY_SAMPLING", BedrockSamplingAuto),
		BedrockFallbackSampling:   envOrDefault("BEDROCK_FALLBACK_SAMPLING", BedrockSamplingAuto),
		PineconeAPIKey:            os.Getenv("PINECONE_API_KEY"),
		PineconeIndexName:         os.Getenv("PINECONE_INDEX_NAME"),
		VectorStore:               envOrDefault("VECTOR_STORE", "pinecone"),
		EmbeddingContext:          envOrDefault("EMBEDDING_CONTEXT", EmbeddingContextNone),
		VectorGeneration:          os.Getenv("VECTOR_GENERATION"),
		EmbeddingModelRevision:    os.Getenv("EMBEDDING_MODEL_REVISION"),
		ExtractionChunkVersion:    os.Getenv("EXTRACTION_CHUNK_VERSION"),
		S3Bucket:                  os.Getenv("S3_BUCKET"),
		SynthesisModel:            envOrDefault("SYNTHESIS_MODEL", "fallback"),
		SynthesisInputProfile:     os.Getenv("SYNTHESIS_INPUT_PROFILE"),
		SynthesisOpenAIDeployment: os.Getenv("SYNTHESIS_OPENAI_DEPLOYMENT"),
		QueryAnswerPolicy:         envOrDefault("QUERY_ANSWER_POLICY", QueryAnswerPolicyBoth),
		NoEvidenceCatalogFile:     os.Getenv("NO_EVIDENCE_CATALOG_FILE"),
		ServiceToken:              os.Getenv("SERVICE_TOKEN"),
		ServiceTokens:             strings.Split(os.Getenv("SERVICE_TOKENS"), ","),
		RerankModelARN:            os.Getenv("RERANK_MODEL_ARN"),
		OCRProvider:               envOrDefault("OCR_PROVIDER", "none"),
		OCRPDFMode:                envOrDefault("OCR_PDF_MODE", OCRPDFImageOnly),
		OCRBaseURL:                os.Getenv("OCR_BASE_URL"),
		PDFLayoutMode:             envOrDefault("PDF_LAYOUT_MODE", PDFLayoutPlain),
		IngestContentDedup:        domain.ContentDedup(envOrDefault("INGEST_CONTENT_DEDUP", string(domain.ContentDedupCollection))),
		IndexVisibilityMode:       envOrDefault("INDEX_VISIBILITY_MODE", "sample"),
	}
	cfg.SubjectAuthority = SubjectAuthorityConfig{
		Issuer:   os.Getenv("AUTHZ_ISSUER"),
		Audience: os.Getenv("AUTHZ_AUDIENCE"),
		JWKSFile: os.Getenv("AUTHZ_JWKS_FILE"),
	}
	cfg.EvaluationCollectionPrefix = os.Getenv("EVALUATION_COLLECTION_PREFIX")
	cfg.LLMProvider = envOrDefault("LLM_PROVIDER", "bedrock")
	cfg.EmbeddingProvider = envOrDefault("EMBEDDING_PROVIDER", "bedrock")
	cfg.RerankBaseURL = os.Getenv("RERANK_BASE_URL")
	cfg.RerankModel = os.Getenv("RERANK_MODEL")
	cfg.RerankAPIKey = os.Getenv("RERANK_API_KEY")
	cfg.OpenAIBaseURL = os.Getenv("OPENAI_BASE_URL")
	cfg.OpenAIAPIKey = os.Getenv("OPENAI_API_KEY")
	cfg.OpenAIChatModel = os.Getenv("OPENAI_CHAT_MODEL")
	cfg.OpenAIChatSampling = envOrDefault("OPENAI_CHAT_SAMPLING", OpenAIChatSamplingTemperature)
	cfg.OpenAIChatTokenLimitField = envOrDefault("OPENAI_CHAT_TOKEN_LIMIT_FIELD", OpenAIChatTokenLimitMaxTokens)
	cfg.OpenAIEmbeddingModel = os.Getenv("OPENAI_EMBEDDING_MODEL")
	cfg.OpenAIEmbeddingBaseURL = os.Getenv("OPENAI_EMBEDDING_BASE_URL")
	cfg.OpenAIEmbeddingAPIKey = os.Getenv("OPENAI_EMBEDDING_API_KEY")
	cfg.BedrockGuardrailID = os.Getenv("BEDROCK_GUARDRAIL_ID")
	cfg.BedrockGuardrailVersion = os.Getenv("BEDROCK_GUARDRAIL_VERSION")
	if os.Getenv("PINECONE_ENVIRONMENT") != "" {
		cfg.Warnings = append(cfg.Warnings, "PINECONE_ENVIRONMENT is ignored")
	}
	for _, setting := range []struct {
		key      string
		dst      *int
		fallback int
	}{
		{"WORKER_QUEUE_SIZE", &cfg.WorkerQueueSize, 1000}, {"OCR_MAX_PAGES", &cfg.OCRMaxPages, 100}, {"OCR_CONCURRENCY", &cfg.OCRConcurrency, 1}, {"EMBED_CONCURRENCY", &cfg.EmbedConcurrency, 10},
		{"MAX_CHUNKS_PER_QUERY", &cfg.MaxChunksPerQuery, 10}, {"CHUNK_TOKEN_SIZE", &cfg.ChunkTokenSize, 512},
		{"CHUNK_OVERLAP", &cfg.ChunkOverlap, 64}, {"EMBEDDING_DIMENSIONS", &cfg.EmbeddingDimensions, 1024},
		{"PINECONE_UPSERT_BATCH_SIZE", &cfg.PineconeUpsertBatchSize, 100},
		{"PINECONE_MAX_ATTEMPTS", &cfg.PineconeMaxAttempts, 5},
		{"HOSTED_VISIBILITY_EXTRA_REQUESTS", &cfg.HostedVisibilityExtraRequests, 1},
		{"HOSTED_VECTOR_SWEEP_PAGE_SIZE", &cfg.HostedVectorSweepPageSize, 100},
		{"HOSTED_VECTOR_SWEEP_BUDGET", &cfg.HostedVectorSweepBudget, 1000},
		{"INGEST_WORKERS", &cfg.IngestWorkers, 2}, {"INGEST_MAX_ATTEMPTS", &cfg.IngestMaxAttempts, 5},
		{"EXTRACT_CONCURRENCY", &cfg.ExtractConcurrency, 2}, {"EXTRACT_MEMORY_LIMIT_MB", &cfg.ExtractMemoryLimitMB, 512},
		{"MAX_ALLOWED_DOCUMENT_IDS", &cfg.MaxAllowedDocumentIDs, 25000},
		{"DOCUMENT_SET_MAX_BATCHES", &cfg.DocumentSetMaxBatches, DocumentSetBatchesLimit},
		{"PGVECTOR_EXACT_SCOPE_MAX", &cfg.PGVectorExactScopeMax, 0},
		{"QUERY_CONCURRENCY", &cfg.QueryConcurrency, 32},
		{"LEGACY_DELETION_CONCURRENCY", &cfg.LegacyDeletionConcurrency, 0},
	} {
		value, err := envIntOrDefault(setting.key, setting.fallback)
		if err != nil {
			return nil, err
		}
		*setting.dst = value
	}
	if err := cfg.loadStorageEnv(); err != nil {
		return nil, err
	}
	var err error
	if cfg.SynthesisContextTokens, err = envIntOrDefault("SYNTHESIS_CONTEXT_TOKENS", DefaultSynthesisContextTokens); err != nil {
		return nil, err
	}
	if os.Getenv("SYNTHESIS_CONTEXT_TOKENS") == "" {
		cfg.SynthesisContextRepeatTokens = RepeatSynthesisContextTokens
	}
	if cfg.SynthesisMaxOutputTokens, err = envIntOrDefault("SYNTHESIS_MAX_OUTPUT_TOKENS", 1024); err != nil {
		return nil, err
	}
	if cfg.SynthesisRelativeScoreFloor, err = envFloat64OrDefault("SYNTHESIS_RELATIVE_SCORE_FLOOR", 0.55); err != nil {
		return nil, err
	}

	if cfg.OCRTimeout, err = envDurationOrDefault("OCR_TIMEOUT", 10*time.Minute); err != nil {
		return nil, err
	}
	if cfg.Tracing, err = loadTracing(); err != nil {
		return nil, err
	}
	if cfg.LogLevel, err = envLogLevel(); err != nil {
		return nil, err
	}
	if cfg.PineconeTimeout, err = envDurationOrDefault("PINECONE_TIMEOUT", 10*time.Second); err != nil {
		return nil, err
	}
	if retiredErr := cfg.warnRetiredSettings(); retiredErr != nil {
		return nil, retiredErr
	}
	if cfg.HostedVisibilityRefill, err = envBoolOrDefault("HOSTED_VISIBILITY_REFILL", false); err != nil {
		return nil, err
	}
	if cfg.HostedVectorManifest, err = envBoolOrDefault("HOSTED_VECTOR_MANIFEST", false); err != nil {
		return nil, err
	}
	if cfg.LocalRetrievalThreshold, err = envFloat64OrDefault("LOCAL_RETRIEVAL_THRESHOLD", 0.70); err != nil {
		return nil, err
	}
	if cfg.MinRelevanceScore, err = envFloat64OrDefault("MIN_RELEVANCE_SCORE", 0); err != nil {
		return nil, err
	}
	if cfg.OCRQueueMaxBytes, err = envInt64OrDefault("OCR_QUEUE_MAX_BYTES", 1<<30); err != nil {
		return nil, err
	}
	if cfg.MaxUploadBytes, err = envInt64OrDefault("MAX_UPLOAD_BYTES", 20971520); err != nil {
		return nil, err
	}
	if cfg.FakeMode, err = envBoolOrDefault("GO_RAG_FAKE_MODE", false); err != nil {
		return nil, err
	}
	if cfg.EmbeddingModelCheck, err = envBoolOrDefault("EMBEDDING_MODEL_CHECK", true); err != nil {
		return nil, err
	}
	if cfg.ExtractIsolation, err = envBoolOrDefault("EXTRACT_ISOLATION", true); err != nil {
		return nil, err
	}
	if cfg.SourceUploadJournal, err = envBoolOrDefault("SOURCE_UPLOAD_JOURNAL", false); err != nil {
		return nil, err
	}
	if cfg.DocumentTextDownload, err = envBoolOrDefault("DOCUMENT_TEXT_DOWNLOAD", false); err != nil {
		return nil, err
	}
	if cfg.ExtractTimeout, err = envDurationOrDefault("EXTRACT_TIMEOUT", 30*time.Second); err != nil {
		return nil, err
	}
	if cfg.ExtractQueueTimeout, err = envDurationOrDefault("EXTRACT_QUEUE_TIMEOUT", 5*time.Second); err != nil {
		return nil, err
	}
	if cfg.DOCStories, err = extractor.ParseDOCStories(os.Getenv("DOC_STORIES")); err != nil {
		return nil, ruleError("DOC_STORIES must list body, footnotes, endnotes, headers, footers or comments, each once")
	}
	if cfg.DOCXStories, err = extractor.ParseDOCXStories(os.Getenv("DOCX_STORIES")); err != nil {
		return nil, ruleError("DOCX_STORIES must list body, footnotes, endnotes, headers, footers or comments, each once")
	}

	if cfg.RequireDocumentAllowlist, err = envBoolOrDefault("REQUIRE_DOCUMENT_ALLOWLIST", false); err != nil {
		return nil, err
	}
	if cfg.KeywordSearch, err = envBoolOrDefault("KEYWORD_SEARCH", false); err != nil {
		return nil, err
	}
	if cfg.DocumentSetsEnabled, err = envBoolOrDefault("DOCUMENT_SETS_ENABLED", false); err != nil {
		return nil, err
	}
	if cfg.DocumentSetMaxMembers, err = envIntOrDefault("DOCUMENT_SET_MAX_MEMBERS", DocumentSetMembersLimit); err != nil {
		return nil, err
	}

	for _, setting := range []struct {
		key      string
		dst      *time.Duration
		fallback time.Duration
	}{
		{"INDEX_VISIBILITY_TIMEOUT", &cfg.IndexVisibilityTimeout, 30 * time.Second},
		{"HOSTED_VECTOR_SWEEP_INTERVAL", &cfg.HostedVectorSweepInterval, 10 * time.Second},
		{"HOSTED_VECTOR_DRAIN_DELAY", &cfg.HostedVectorDrainDelay, 30 * time.Second},
		{"HOSTED_VECTOR_CONVERGENCE_DELAY", &cfg.HostedVectorConvergenceDelay, 5 * time.Second},
		{"INGEST_LEASE", &cfg.IngestLease, 2 * time.Minute},
		{"INGEST_JOB_TIMEOUT", &cfg.IngestJobTimeout, 15 * time.Minute},
		{"INGEST_POLL_INTERVAL", &cfg.IngestPollInterval, time.Second},
		{"INGEST_OUTAGE_LIMIT", &cfg.IngestOutageLimit, 24 * time.Hour},
		{"EMBED_TIMEOUT", &cfg.EmbedTimeout, 15 * time.Second},
		{"SHUTDOWN_DRAIN_DELAY", &cfg.ShutdownDrainDelay, 5 * time.Second},
		{"HEALTH_CACHE_TTL", &cfg.HealthCacheTTL, 10 * time.Second},
		{"QUERY_TIMEOUT", &cfg.QueryTimeout, time.Minute},
		{"SYNTHESIS_TIMEOUT", &cfg.SynthesisTimeout, 45 * time.Second},
		{"QUERY_QUEUE_TIMEOUT", &cfg.QueryQueueTimeout, 2 * time.Second},
		{"HTTP_READ_TIMEOUT", &cfg.HTTPReadTimeout, time.Minute},
		{"HTTP_IDLE_TIMEOUT", &cfg.HTTPIdleTimeout, time.Minute},
		{"RERANK_TIMEOUT", &cfg.RerankTimeout, 5 * time.Second},
	} {
		value, parseErr := envDurationOrDefault(setting.key, setting.fallback)
		if parseErr != nil {
			return nil, parseErr
		}
		*setting.dst = value
	}
	if cfg.HTTPWriteTimeout, err = envDurationOrDefault("HTTP_WRITE_TIMEOUT", cfg.QueryTimeout+15*time.Second); err != nil {
		return nil, err
	}
	if loadErr := cfg.loadRoutingConfig(); loadErr != nil {
		return nil, loadErr
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if cfg.ExtractIsolation && int64(cfg.ExtractMemoryLimitMB)<<20 < 3*cfg.MaxUploadBytes {
		cfg.Warnings = append(cfg.Warnings, "EXTRACT_MEMORY_LIMIT_MB is below three times MAX_UPLOAD_BYTES; large uploads can return 422 unparseable")
	}
	if err := cfg.loadEmbeddingInputProfile(os.Getenv("EMBEDDING_INPUT_PROFILE")); err != nil {
		return nil, err
	}
	if err := cfg.checkEmbeddingContext(); err != nil {
		return nil, err
	}
	if err := cfg.loadCitationSupport(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// checkEmbeddingContext refuses a value or a combination that the vectors with names cannot work with.
func (c *Config) checkEmbeddingContext() error {
	switch c.EmbeddingContext {
	case EmbeddingContextNone:
		return nil
	case EmbeddingContextName:
	default:
		return ruleError("EMBEDDING_CONTEXT must be none or name")
	}
	if !c.KeywordSearch {
		return ruleError("EMBEDDING_CONTEXT=name requires KEYWORD_SEARCH=on, because questions about several documents find less without the search for words")
	}
	if p := c.EmbeddingInputProfile; p != nil {
		bytes, characters := p.SplitLimits()
		below := func(limit, least int) bool { return limit > 0 && limit < least }
		if below(p.TokenLimit(), minNamedInputTokens) || below(bytes, minNamedInputBytes) || below(characters, minNamedInputBytes) {
			return ruleError("EMBEDDING_CONTEXT=name requires an EMBEDDING_INPUT_PROFILE that allows %d tokens, %d bytes and %d characters or more, because the name takes a part of each input",
				minNamedInputTokens, minNamedInputBytes, minNamedInputBytes)
		}
	}
	return nil
}

func (c *Config) loadEmbeddingInputProfile(path string) error {
	if path == "" {
		return nil
	}
	if c.FakeMode {
		return detailError("EMBEDDING_INPUT_PROFILE requires a configured embedding provider", "config: EMBEDDING_INPUT_PROFILE: requires a configured embedding provider", nil)
	}
	target := embeddinginput.Target{Provider: c.EmbeddingProvider, Model: c.BedrockEmbedModel}
	if c.EmbeddingProvider == "openai" {
		target.Model, target.BaseURL = c.OpenAIEmbeddingModel, c.EmbeddingBaseURL()
	}
	var err error
	c.EmbeddingInputProfile, err = embeddinginput.Load(path, target)
	if err != nil {
		return detailError("EMBEDDING_INPUT_PROFILE must refer to a valid profile file for the configured embedding provider and model", fmt.Sprintf("config: EMBEDDING_INPUT_PROFILE: %v", err), err)
	}
	return nil
}

func (c *Config) validate() error {
	if err := c.validateProviders(); err != nil {
		return err
	}
	if (c.BedrockGuardrailID == "") != (c.BedrockGuardrailVersion == "") {
		return ruleError("BEDROCK_GUARDRAIL_ID and BEDROCK_GUARDRAIL_VERSION must be both set or both empty")
	}
	if c.BedrockGuardrailID != "" {
		if strings.ContainsFunc(c.BedrockGuardrailID, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
			return ruleError("BEDROCK_GUARDRAIL_ID must not contain whitespace or control characters")
		}
		if c.BedrockGuardrailVersion != "DRAFT" {
			version := c.BedrockGuardrailVersion
			if version[0] < '1' || version[0] > '9' || strings.IndexFunc(version, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
				return ruleError("BEDROCK_GUARDRAIL_VERSION must be DRAFT or a positive integer")
			}
		}
	}

	if c.RerankModelARN != "" && (!strings.HasPrefix(c.RerankModelARN, "arn:") || strings.ContainsFunc(c.RerankModelARN, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })) {
		return ruleError("RERANK_MODEL_ARN must be an ARN without whitespace or control characters")
	}
	if err := c.validateHTTPRerank(); err != nil {
		return err
	}
	if c.RerankTimeout < time.Second || c.RerankTimeout > time.Minute {
		return ruleError("RERANK_TIMEOUT must be between 1s and 60s")
	}
	if c.OCRProvider != "none" && c.OCRProvider != "textract" && c.OCRProvider != "tika" {
		return ruleError("OCR_PROVIDER must be none, textract or tika")
	}
	if c.OCRTimeout <= 0 || (c.OCRProvider != "none" && c.OCRTimeout >= c.IngestJobTimeout) {
		return ruleError("OCR_TIMEOUT must be positive and below INGEST_JOB_TIMEOUT when OCR is enabled")
	}
	if c.OCRProvider == "textract" && strings.TrimSpace(c.S3Bucket) == "" {
		return ruleError("OCR_PROVIDER=textract requires S3_BUCKET")
	}
	if err := c.validateTika(); err != nil {
		return err
	}
	switch c.OCRPDFMode {
	case "", OCRPDFImageOnly:
	case OCRPDFMixed:
		if c.OCRProvider != "textract" || c.FakeMode || !c.ExtractIsolation {
			return ruleError("OCR_PDF_MODE=mixed requires OCR_PROVIDER=textract, S3_BUCKET, EXTRACT_ISOLATION=true and GO_RAG_FAKE_MODE=false")
		}
	default:
		return ruleError("OCR_PDF_MODE must be image_only or mixed")
	}
	switch c.PDFLayoutMode {
	case "", PDFLayoutPlain:
	case PDFLayoutTextract:
		if c.OCRProvider != "textract" || c.FakeMode || !c.ExtractIsolation {
			return ruleError("PDF_LAYOUT_MODE=textract requires OCR_PROVIDER=textract, S3_BUCKET, EXTRACT_ISOLATION=true and GO_RAG_FAKE_MODE=false")
		}
	default:
		return ruleError("PDF_LAYOUT_MODE must be plain or textract")
	}
	if c.SourceUploadJournal && strings.TrimSpace(c.S3Bucket) == "" {
		return ruleError("SOURCE_UPLOAD_JOURNAL=true requires S3_BUCKET")
	}
	if c.VectorStore != "" && c.VectorStore != "pinecone" && c.VectorStore != "postgres" {
		return ruleError("VECTOR_STORE must be pinecone or postgres")
	}
	if c.PGVectorExactScopeMax < 0 || c.PGVectorExactScopeMax > 100000 {
		return ruleError("PGVECTOR_EXACT_SCOPE_MAX must be between 0 and 100000")
	}
	if c.KeywordSearch {
		switch {
		case c.FakeMode:
			return ruleError("KEYWORD_SEARCH=on does not work in offline fake mode, which keeps its vectors in memory")
		case c.VectorStore != "postgres":
			return ruleError("KEYWORD_SEARCH=on requires VECTOR_STORE=postgres, because the words stand next to the vectors in PostgreSQL")
		case c.AuthzMode == AuthzModeGrants:
			return ruleError("KEYWORD_SEARCH=on cannot be combined with AUTHZ_MODE=%s", AuthzModeGrants)
		}
	}
	if c.VectorGeneration != "" && (!domain.ValidGenerationName(c.VectorGeneration) || c.FakeMode) {
		return ruleError("VECTOR_GENERATION must be 1 to 24 lowercase letters, digits or underscores starting with a letter, and is unavailable in offline fake mode")
	}
	type requirement struct {
		name  string
		value string
	}
	if err := ValidateDatabaseSchema(c.DatabaseSchema); err != nil {
		return err
	}
	// DATABASE_URL is always required. FakeMode runs without AWS or Pinecone.
	required := []requirement{
		{"DATABASE_URL", c.DatabaseURL},
	}
	if !c.FakeMode {
		if c.LLMProvider == "bedrock" || c.EmbeddingProvider == "bedrock" || c.S3Bucket != "" || c.RerankModelARN != "" {
			required = append(required, requirement{"AWS_REGION", c.AWSRegion})
		}
	}
	if !c.FakeMode && c.VectorStore != "postgres" {
		required = append(required,
			requirement{"PINECONE_API_KEY", c.PineconeAPIKey},
			requirement{"PINECONE_INDEX_NAME", c.PineconeIndexName},
		)
	}
	var missing []string
	for _, r := range required {
		if c.requirementMissing(r.name, r.value) {
			missing = append(missing, r.name)
		}
	}
	if len(missing) > 0 {
		return ruleError("missing required environment variables: %v", missing)
	}
	if err := c.validateAWS(); err != nil {
		return err
	}
	if err := c.checkModelNames(); err != nil {
		return err
	}
	if c.EmbedTimeout < time.Second || c.EmbedTimeout > 2*time.Minute {
		return ruleError("EMBED_TIMEOUT must be between 1s and 2m")
	}
	if c.WorkerQueueSize < 1 || c.WorkerQueueSize > 100000 {
		return ruleError("WORKER_QUEUE_SIZE must be between 1 and 100000")
	}
	if c.EmbedConcurrency < 1 || c.EmbedConcurrency > 50 {
		return ruleError("EMBED_CONCURRENCY must be between 1 and 50")
	}
	if !validServerHost(c.ServerHost) {
		return ruleError("SERVER_HOST must be an IP address without brackets or a host name")
	}
	port, err := strconv.Atoi(c.ServerPort)
	if err != nil || port < 1 || port > 65535 {
		return ruleError("SERVER_PORT must be between 1 and 65535")
	}
	if c.ChunkTokenSize < 2 || c.ChunkTokenSize > 8192 {
		return ruleError("CHUNK_TOKEN_SIZE must be between 2 and 8192")
	}
	if c.ChunkOverlap < 0 || c.ChunkOverlap > c.ChunkTokenSize/2 {
		return detailError("CHUNK_OVERLAP must be between 0 and CHUNK_TOKEN_SIZE/2", fmt.Sprintf("config: CHUNK_OVERLAP must be between 0 and CHUNK_TOKEN_SIZE/2 (%d)", c.ChunkTokenSize/2), nil)
	}
	if math.IsNaN(c.LocalRetrievalThreshold) || math.IsInf(c.LocalRetrievalThreshold, 0) || c.LocalRetrievalThreshold < 0 || c.LocalRetrievalThreshold > 1 {
		return ruleError("LOCAL_RETRIEVAL_THRESHOLD must be between 0 and 1")
	}
	if c.MaxChunksPerQuery < 1 || c.MaxChunksPerQuery > domain.MaxQueryChunks {
		return ruleError("MAX_CHUNKS_PER_QUERY must be between 1 and %d", domain.MaxQueryChunks)
	}
	if c.MaxUploadBytes < 1 || c.MaxUploadBytes > 100<<20 {
		return ruleError("MAX_UPLOAD_BYTES must be between 1 and 104857600")
	}
	if err := ValidateEmbeddingDimensions(c.EmbeddingProvider, c.EmbeddingDimensions); err != nil {
		return err
	}
	if err := c.checkPostgresVectorDimensions(); err != nil {
		return err
	}
	if c.PineconeUpsertBatchSize < 1 || c.PineconeUpsertBatchSize > 1000 {
		return ruleError("PINECONE_UPSERT_BATCH_SIZE must be between 1 and 1000")
	}
	if c.PineconeTimeout < time.Second || c.PineconeTimeout > 2*time.Minute {
		return ruleError("PINECONE_TIMEOUT must be between 1s and 2m")
	}
	if c.PineconeMaxAttempts < 1 || c.PineconeMaxAttempts > 10 {
		return ruleError("PINECONE_MAX_ATTEMPTS must be between 1 and 10")
	}
	if c.HostedVisibilityExtraRequests < 0 {
		return ruleError("HOSTED_VISIBILITY_EXTRA_REQUESTS must be non-negative")
	}
	if c.HostedVectorSweepInterval < 0 || (c.HostedVectorSweepInterval > 0 && c.HostedVectorSweepInterval < 100*time.Millisecond) || c.HostedVectorSweepInterval > time.Hour {
		return ruleError("HOSTED_VECTOR_SWEEP_INTERVAL must be 0s or between 100ms and 1h")
	}
	if c.HostedVectorSweepPageSize < 1 || c.HostedVectorSweepPageSize > 1000 {
		return ruleError("HOSTED_VECTOR_SWEEP_PAGE_SIZE must be between 1 and 1000")
	}
	if c.HostedVectorSweepBudget < 1 || c.HostedVectorSweepBudget > 100000 {
		return ruleError("HOSTED_VECTOR_SWEEP_BUDGET must be between 1 and 100000")
	}
	if c.HostedVectorDrainDelay < 0 || c.HostedVectorDrainDelay > time.Hour {
		return ruleError("HOSTED_VECTOR_DRAIN_DELAY must be between 0s and 1h")
	}
	if c.HostedVectorConvergenceDelay < 0 || c.HostedVectorConvergenceDelay > time.Hour {
		return ruleError("HOSTED_VECTOR_CONVERGENCE_DELAY must be between 0s and 1h")
	}
	if err := c.checkSynthesisModel(); err != nil {
		return err
	}
	switch c.SynthesisInputProfile {
	case "", "strict":
	default:
		return ruleError("SYNTHESIS_INPUT_PROFILE must be empty or strict")
	}
	if c.SynthesisInputProfile == "strict" && c.FakeMode {
		return ruleError("SYNTHESIS_INPUT_PROFILE=strict is unsupported when GO_RAG_FAKE_MODE is enabled")
	}

	if c.SynthesisContextTokens < 256 || c.SynthesisContextTokens > 100000 {
		return ruleError("SYNTHESIS_CONTEXT_TOKENS must be between 256 and 100000")
	}
	if c.SynthesisMaxOutputTokens < 1024 || c.SynthesisMaxOutputTokens > 128000 {
		return ruleError("SYNTHESIS_MAX_OUTPUT_TOKENS must be between 1024 and 128000")
	}
	if math.IsNaN(c.SynthesisRelativeScoreFloor) || math.IsInf(c.SynthesisRelativeScoreFloor, 0) || c.SynthesisRelativeScoreFloor < 0 || c.SynthesisRelativeScoreFloor > 1 {
		return ruleError("SYNTHESIS_RELATIVE_SCORE_FLOOR must be between 0 and 1 and finite")
	}
	if err := c.validateServiceTokens(); err != nil {
		return err
	}
	if err := c.validateS3Owner(); err != nil {
		return err
	}
	if c.ExtractTimeout < time.Second || c.ExtractTimeout > 10*time.Minute {
		return ruleError("EXTRACT_TIMEOUT must be between 1s and 10m")
	}
	if c.ExtractConcurrency < 1 || c.ExtractConcurrency > 64 {
		return ruleError("EXTRACT_CONCURRENCY must be between 1 and 64")
	}
	if c.ExtractMemoryLimitMB < 64 || c.ExtractMemoryLimitMB > 8192 {
		return ruleError("EXTRACT_MEMORY_LIMIT_MB must be between 64 and 8192")
	}
	if c.ExtractQueueTimeout < 0 || c.ExtractQueueTimeout > time.Minute {
		return ruleError("EXTRACT_QUEUE_TIMEOUT must be between 0s and 60s")
	}
	if c.MaxAllowedDocumentIDs < 1 || c.MaxAllowedDocumentIDs > 100000 {
		return ruleError("MAX_ALLOWED_DOCUMENT_IDS must be between 1 and 100000")
	}
	if c.IngestWorkers < 1 || c.IngestWorkers > 32 {
		return ruleError("INGEST_WORKERS must be between 1 and 32")
	}
	if c.IngestMaxAttempts < 1 || c.IngestMaxAttempts > 20 {
		return ruleError("INGEST_MAX_ATTEMPTS must be between 1 and 20")
	}
	if c.IngestLease < 30*time.Second || c.IngestLease > 30*time.Minute {
		return ruleError("INGEST_LEASE must be between 30s and 30m")
	}
	if c.IngestJobTimeout < time.Minute || c.IngestJobTimeout > 2*time.Hour || c.IngestJobTimeout <= c.IngestLease {
		return ruleError("INGEST_JOB_TIMEOUT must be between 1m and 2h and exceed INGEST_LEASE")
	}
	if c.IngestPollInterval < 100*time.Millisecond || c.IngestPollInterval > time.Minute {
		return ruleError("INGEST_POLL_INTERVAL must be between 100ms and 1m")
	}
	if c.IngestOutageLimit < 0 || c.IngestOutageLimit > 7*24*time.Hour {
		return ruleError("INGEST_OUTAGE_LIMIT must be between 0s and 168h")
	}
	if c.IngestContentDedup != "" && c.IngestContentDedup != domain.ContentDedupCollection && c.IngestContentDedup != domain.ContentDedupOff {
		return ruleError("INGEST_CONTENT_DEDUP must be collection or off")
	}
	if c.IndexVisibilityTimeout < 0 || c.IndexVisibilityTimeout > 5*time.Minute || c.IndexVisibilityTimeout >= c.IngestJobTimeout {
		return ruleError("INDEX_VISIBILITY_TIMEOUT must be between 0s and 5m and below INGEST_JOB_TIMEOUT")
	}
	switch c.IndexVisibilityMode {
	case "", "sample", "lsn":
	default:
		return ruleError("INDEX_VISIBILITY_MODE must be sample or lsn")
	}
	if c.ShutdownDrainDelay < 0 || c.ShutdownDrainDelay > time.Minute {
		return ruleError("SHUTDOWN_DRAIN_DELAY must be between 0s and 60s")
	}
	if c.HealthCacheTTL < time.Second || c.HealthCacheTTL > 5*time.Minute {
		return ruleError("HEALTH_CACHE_TTL must be between 1s and 5m")
	}

	if c.QueryTimeout < 5*time.Second || c.QueryTimeout > 10*time.Minute {
		return ruleError("QUERY_TIMEOUT must be between 5s and 10m")
	}
	if c.QueryAnswerPolicy != "" && c.QueryAnswerPolicy != QueryAnswerPolicyBoth && c.QueryAnswerPolicy != QueryAnswerPolicyEvidenceOnly {
		return ruleError("QUERY_ANSWER_POLICY must be both or evidence_only")
	}
	if c.EvaluationCollectionPrefix != "" && !evaluation.ValidPrefix(c.EvaluationCollectionPrefix) {
		return ruleError("EVALUATION_COLLECTION_PREFIX must be a lowercase collection prefix of 1 to 40 characters")
	}
	if c.SynthesisTimeout <= 0 || c.SynthesisTimeout >= c.QueryTimeout {
		return ruleError("SYNTHESIS_TIMEOUT must be positive and below QUERY_TIMEOUT")
	}
	if c.QueryConcurrency < 1 || c.QueryConcurrency > 1024 {
		return ruleError("QUERY_CONCURRENCY must be between 1 and 1024")
	}
	if c.LegacyDeletionConcurrency < 0 || c.LegacyDeletionConcurrency > 64 {
		return ruleError("LEGACY_DELETION_CONCURRENCY must be between 0 and 64")
	}
	if c.QueryQueueTimeout < 0 || c.QueryQueueTimeout > time.Minute {
		return ruleError("QUERY_QUEUE_TIMEOUT must be between 0s and 60s")
	}
	if math.IsNaN(c.MinRelevanceScore) || math.IsInf(c.MinRelevanceScore, 0) || c.MinRelevanceScore < 0 || c.MinRelevanceScore > 1 {
		return ruleError("MIN_RELEVANCE_SCORE must be between 0 and 1")
	}
	if c.HTTPReadTimeout < 5*time.Second || c.HTTPReadTimeout > 30*time.Minute {
		return ruleError("HTTP_READ_TIMEOUT must be between 5s and 30m")
	}
	if c.HTTPWriteTimeout <= c.QueryTimeout {
		return ruleError("HTTP_WRITE_TIMEOUT must exceed QUERY_TIMEOUT")
	}
	if c.HTTPIdleTimeout <= 0 {
		return ruleError("HTTP_IDLE_TIMEOUT must be positive")
	}
	switch c.LogLevel {
	case slog.LevelDebug, slog.LevelInfo, slog.LevelWarn, slog.LevelError:
	default:
		return ruleError("LOG_LEVEL must be debug, info, warn or error")
	}
	if err := c.validateAuthzMode(); err != nil {
		return err
	}
	if err := c.validateDocumentSets(); err != nil {
		return err
	}
	return c.validateAndResolveRouting()
}

func (c *Config) validateAuthzMode() error {
	if c.AuthzMode == "" {
		c.AuthzMode = AuthzModeService
	}
	switch c.AuthzMode {
	case AuthzModeService:
		return nil
	case AuthzModeGrants:
	default:
		return ruleError("AUTHZ_MODE must be %s or %s", AuthzModeService, AuthzModeGrants)
	}
	if c.FakeMode {
		return ruleError("AUTHZ_MODE=%s requires GO_RAG_FAKE_MODE=false", AuthzModeGrants)
	}
	if len(c.ServiceTokens) == 0 {
		return ruleError("AUTHZ_MODE=%s requires SERVICE_TOKEN or SERVICE_TOKENS", AuthzModeGrants)
	}
	if c.IngestContentDedup != domain.ContentDedupOff {
		return ruleError("AUTHZ_MODE=%s requires INGEST_CONTENT_DEDUP=off", AuthzModeGrants)
	}
	if c.VectorStore != "postgres" && c.VectorStore != "pinecone" {
		return ruleError("AUTHZ_MODE=%s requires VECTOR_STORE=postgres or pinecone", AuthzModeGrants)
	}
	if c.Tracing.CaptureContent {
		return ruleError("AUTHZ_MODE=%s requires OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT=false", AuthzModeGrants)
	}
	if c.EvaluationCollectionPrefix != "" {
		return ruleError("AUTHZ_MODE=%s does not support EVALUATION_COLLECTION_PREFIX", AuthzModeGrants)
	}
	verifier, err := subjectauth.NewVerifier(c.SubjectAuthority.Issuer, c.SubjectAuthority.Audience, c.SubjectAuthority.JWKSFile)
	if err != nil {
		return detailError(fmt.Sprintf("AUTHZ_MODE=%s: %s", AuthzModeGrants, err.Error()), fmt.Sprintf("config: AUTHZ_MODE=%s: %v", AuthzModeGrants, err), err)
	}
	if err := verifier.ValidateTrust(); err != nil {
		return ruleError("AUTHZ_MODE=%s: AUTHZ_JWKS_FILE is missing, invalid or expired", AuthzModeGrants)
	}
	return nil
}

func envOrDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

// What a setting accepts, as a malformed value names it.
const (
	acceptsBool     = "true or false"
	acceptsInteger  = "a whole number"
	acceptsNumber   = "a number"
	acceptsDuration = "a duration such as 30s"
)

// parseEnv reads one setting. Every malformed value gets the same message: the
// name of the setting and what it accepts, never the value or the message of
// the parser, because a value can be a secret.
func parseEnv[T any](key string, fallback T, accepts string, parse func(string) (T, error)) (T, error) {
	value := os.Getenv(key)
	if value == "" {
		return fallback, nil
	}
	parsed, err := parse(value)
	if err != nil {
		var zero T
		return zero, ruleError("%s must be %s", key, accepts)
	}
	return parsed, nil
}

func envBoolOrDefault(key string, fallback bool) (bool, error) {
	return parseEnv(key, fallback, acceptsBool, func(value string) (bool, error) {
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "":
			return fallback, nil
		case "1", "true", "yes", "y", "on":
			return true, nil
		case "0", "false", "no", "n", "off":
			return false, nil
		default:
			return false, errors.New("not a boolean")
		}
	})
}
func envIntOrDefault(key string, fallback int) (int, error) {
	return parseEnv(key, fallback, acceptsInteger, strconv.Atoi)
}
func envInt64OrDefault(key string, fallback int64) (int64, error) {
	return parseEnv(key, fallback, acceptsInteger, func(value string) (int64, error) { return strconv.ParseInt(value, 10, 64) })
}
func envFloat64OrDefault(key string, fallback float64) (float64, error) {
	return parseEnv(key, fallback, acceptsNumber, func(value string) (float64, error) { return strconv.ParseFloat(value, 64) })
}

func envDurationOrDefault(key string, fallback time.Duration) (time.Duration, error) {
	return parseEnv(key, fallback, acceptsDuration, time.ParseDuration)
}

// validateBedrockSampling checks the per-model sampling settings. A request
// knows only its model identifier, so one identifier can have only one setting.
func (c *Config) validateBedrockSampling() error {
	for _, setting := range []struct{ name, value string }{
		{"BEDROCK_PRIMARY_SAMPLING", c.BedrockPrimarySampling},
		{"BEDROCK_FALLBACK_SAMPLING", c.BedrockFallbackSampling},
	} {
		switch setting.value {
		case "", BedrockSamplingAuto:
		case BedrockSamplingTemperatureTopP, BedrockSamplingTemperature, BedrockSamplingNone:
			if c.LLMProvider == "openai" {
				return ruleError("%s requires LLM_PROVIDER=bedrock", setting.name)
			}
		default:
			return ruleError("%s must be auto, temperature_top_p, temperature or none", setting.name)
		}
	}
	if c.BedrockPrimaryModel == c.BedrockFallbackModel && samplingOrAuto(c.BedrockPrimarySampling) != samplingOrAuto(c.BedrockFallbackSampling) {
		return ruleError("BEDROCK_PRIMARY_SAMPLING and BEDROCK_FALLBACK_SAMPLING must match when BEDROCK_PRIMARY_MODEL and BEDROCK_FALLBACK_MODEL are the same")
	}
	return nil
}

// validateOpenAIChatRequest checks the OpenAI chat request settings. A value
// other than the default requires LLM_PROVIDER=openai, because only the chat
// client reads it.
func (c *Config) validateOpenAIChatRequest() error {
	for _, setting := range []struct {
		name, value, fallback, other, valid string
	}{
		{"OPENAI_CHAT_SAMPLING", c.OpenAIChatSampling, OpenAIChatSamplingTemperature, OpenAIChatSamplingNone, "temperature or none"},
		{"OPENAI_CHAT_TOKEN_LIMIT_FIELD", c.OpenAIChatTokenLimitField, OpenAIChatTokenLimitMaxTokens, OpenAIChatTokenLimitMaxCompletionTokens, "max_tokens or max_completion_tokens"},
	} {
		switch setting.value {
		case "", setting.fallback:
		case setting.other:
			if c.LLMProvider != "openai" {
				return ruleError("%s requires LLM_PROVIDER=openai", setting.name)
			}
		default:
			return ruleError("%s must be %s", setting.name, setting.valid)
		}
	}
	return nil
}

// samplingOrAuto reads an empty setting, as in a Config built without Load, as auto.
func samplingOrAuto(setting string) string {
	if setting == "" {
		return BedrockSamplingAuto
	}
	return setting
}

// validateHTTPRerank checks the settings of the HTTP rerank endpoint. Its errors
// never include a value.
func (c *Config) validateHTTPRerank() error {
	if c.RerankBaseURL == "" {
		for _, setting := range []struct{ name, value string }{{"RERANK_MODEL", c.RerankModel}, {"RERANK_API_KEY", c.RerankAPIKey}} {
			if setting.value != "" {
				return ruleError("%s requires RERANK_BASE_URL", setting.name)
			}
		}
		return nil
	}
	if c.RerankModelARN != "" {
		return ruleError("RERANK_BASE_URL and RERANK_MODEL_ARN must not both be set")
	}
	if !validBaseAddress(c.RerankBaseURL) {
		return ruleError("RERANK_BASE_URL must be an absolute HTTP address without credentials, query or fragment")
	}
	invalid := func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }
	if c.RerankModel == "" || strings.ContainsFunc(c.RerankModel, invalid) {
		return ruleError("RERANK_MODEL must name a model without whitespace or control characters when RERANK_BASE_URL is set")
	}
	if strings.ContainsFunc(c.RerankAPIKey, invalid) {
		return ruleError("RERANK_API_KEY must not contain whitespace or control characters")
	}
	return nil
}

// validServerHost reports whether host is empty, an IP address without brackets
// or zone, or an ASCII host name of letters, digits, dots and hyphens.
func validServerHost(host string) bool {
	if host == "" {
		return true
	}
	if strings.ContainsFunc(host, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return false
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Zone() == ""
	}
	return validHostname(host)
}

func validHostname(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if label == "" || len(label) > 63 {
			return false
		}
		if !isASCIIAlnum(label[0]) || !isASCIIAlnum(label[len(label)-1]) {
			return false
		}
		for i := range len(label) {
			b := label[i]
			if !isASCIIAlnum(b) && b != '-' {
				return false
			}
		}
	}
	return !isNumericLabel(labels[len(labels)-1])
}

// isNumericLabel reports whether label is a number in decimal, octal or
// hexadecimal form, which a resolver may read as an address.
func isNumericLabel(label string) bool {
	digits := strings.TrimPrefix(strings.ToLower(label), "0x")
	isHex := len(digits) < len(label)
	for i := range len(digits) {
		b := digits[i]
		if (b < '0' || b > '9') && (!isHex || b < 'a' || b > 'f') {
			return false
		}
	}
	return true
}

func isASCIIAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// validBaseAddress reports whether value is an absolute HTTP or HTTPS address
// without credentials, query or fragment.
func validBaseAddress(value string) bool {
	base, err := url.Parse(value)
	return err == nil && base.Hostname() != "" && (base.Scheme == "http" || base.Scheme == "https") && base.User == nil && base.RawQuery == "" && !base.ForceQuery && base.Fragment == "" && !strings.ContainsAny(value, "\r\n\t ")
}

// validateTika checks the address of the text recognition server and the limits for its scans.
func (c *Config) validateTika() error {
	if c.OCRProvider != "tika" {
		if c.OCRBaseURL != "" {
			return ruleError("OCR_BASE_URL requires OCR_PROVIDER=tika")
		}
		return nil
	}
	if c.OCRBaseURL == "" {
		return ruleError("OCR_PROVIDER=tika requires OCR_BASE_URL")
	}
	if !validBaseAddress(c.OCRBaseURL) {
		return ruleError("OCR_BASE_URL must be an absolute HTTP address without credentials, query or fragment")
	}
	if c.OCRMaxPages < 1 || c.OCRMaxPages > domain.MaxPDFPages {
		return ruleError("OCR_MAX_PAGES must be between 1 and %d", domain.MaxPDFPages)
	}
	if c.OCRConcurrency < 1 || c.OCRConcurrency > max(1, c.IngestWorkers-1) {
		return ruleError("OCR_CONCURRENCY must be at least 1 and below INGEST_WORKERS; with one worker it is 1")
	}
	// One tenant can use half of the queue, which has room for the largest file then.
	if c.AuthzMode == AuthzModeGrants && c.OCRQueueMaxBytes/2 < c.MaxUploadBytes {
		return ruleError("OCR_QUEUE_MAX_BYTES must be at least twice MAX_UPLOAD_BYTES with AUTHZ_MODE=grants")
	}
	if c.OCRQueueMaxBytes < c.MaxUploadBytes {
		return ruleError("OCR_QUEUE_MAX_BYTES must be at least MAX_UPLOAD_BYTES")
	}
	return nil
}

func (c *Config) validateProviders() error {
	if c.LLMProvider == "" {
		c.LLMProvider = "bedrock"
	}
	if c.EmbeddingProvider == "" {
		c.EmbeddingProvider = "bedrock"
	}
	for _, provider := range []struct{ name, value string }{{"LLM_PROVIDER", c.LLMProvider}, {"EMBEDDING_PROVIDER", c.EmbeddingProvider}} {
		if provider.value != "bedrock" && provider.value != "openai" {
			return ruleError("%s must be bedrock or openai", provider.name)
		}
	}
	if c.LLMProvider == "openai" && (c.BedrockGuardrailID != "" || c.BedrockGuardrailVersion != "") {
		return detailError("BEDROCK_GUARDRAIL_ID and BEDROCK_GUARDRAIL_VERSION require LLM_PROVIDER=bedrock", "config: Bedrock guardrails require LLM_PROVIDER=bedrock", nil)
	}
	if err := c.validateBedrockSampling(); err != nil {
		return err
	}
	if err := c.validateOpenAIChatRequest(); err != nil {
		return err
	}
	if err := c.validateEmbeddingEndpoint(); err != nil {
		return err
	}
	if c.LLMProvider != "openai" && c.EmbeddingProvider != "openai" {
		return nil
	}
	if (c.LLMProvider == "openai" || c.OpenAIEmbeddingBaseURL == "") && !validBaseAddress(c.OpenAIBaseURL) {
		return ruleError("OPENAI_BASE_URL must be an absolute HTTP address without credentials, query or fragment")
	}
	if strings.ContainsFunc(c.OpenAIAPIKey, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return ruleError("OPENAI_API_KEY must not contain whitespace or control characters")
	}
	for _, model := range []struct {
		name, value string
		required    bool
	}{{"OPENAI_CHAT_MODEL", c.OpenAIChatModel, c.LLMProvider == "openai"}, {"OPENAI_EMBEDDING_MODEL", c.OpenAIEmbeddingModel, c.EmbeddingProvider == "openai"}} {
		if model.required && (strings.TrimSpace(model.value) == "" || strings.ContainsFunc(model.value, unicode.IsControl)) {
			return ruleError("%s must name a model", model.name)
		}
	}
	return nil
}

// validateEmbeddingEndpoint checks the settings of the separate embedding
// endpoint. Its errors never include a value.
func (c *Config) validateEmbeddingEndpoint() error {
	if c.OpenAIEmbeddingBaseURL == "" {
		if c.OpenAIEmbeddingAPIKey != "" {
			return ruleError("OPENAI_EMBEDDING_API_KEY requires OPENAI_EMBEDDING_BASE_URL")
		}
		return nil
	}
	if c.EmbeddingProvider != "openai" {
		return ruleError("OPENAI_EMBEDDING_BASE_URL requires EMBEDDING_PROVIDER=openai")
	}
	if !validBaseAddress(c.OpenAIEmbeddingBaseURL) {
		return ruleError("OPENAI_EMBEDDING_BASE_URL must be an absolute HTTP address without credentials, query or fragment")
	}
	if strings.ContainsFunc(c.OpenAIEmbeddingAPIKey, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return ruleError("OPENAI_EMBEDDING_API_KEY must not contain whitespace or control characters")
	}
	return nil
}

// EmbeddingBaseURL returns the address that embedding requests go to:
// OPENAI_EMBEDDING_BASE_URL when set, otherwise OPENAI_BASE_URL.
func (c *Config) EmbeddingBaseURL() string {
	if c.OpenAIEmbeddingBaseURL != "" {
		return c.OpenAIEmbeddingBaseURL
	}
	return c.OpenAIBaseURL
}

// EmbeddingAPIKey returns the credential for EmbeddingBaseURL. A separate
// address never inherits OPENAI_API_KEY, so the key of the answer endpoint is
// not sent to another host unless the operator repeats it.
func (c *Config) EmbeddingAPIKey() string {
	if c.OpenAIEmbeddingBaseURL != "" {
		return c.OpenAIEmbeddingAPIKey
	}
	return c.OpenAIAPIKey
}

// ActiveVectorGeneration returns the generation this process serves.
func (c *Config) ActiveVectorGeneration() string {
	if c.VectorGeneration == "" {
		return domain.LegacyGeneration
	}
	return c.VectorGeneration
}

// VectorTarget names the store and the table or index this process serves.
func (c *Config) VectorTarget() (store, target string) {
	if c.VectorStore == "postgres" {
		return "postgres", domain.VectorTable(c.ActiveVectorGeneration())
	}
	return "pinecone", c.PineconeIndexName
}

// ValidateEmbeddingDimensions checks whether the provider can produce the requested shape.
func ValidateEmbeddingDimensions(provider string, dimensions int) error {
	if provider == domain.EmbeddingProviderOpenAI {
		if dimensions < 1 || dimensions > domain.MaxProfileDimensions {
			return ruleError("EMBEDDING_DIMENSIONS must be between 1 and %d", domain.MaxProfileDimensions)
		}
	} else if dimensions != 256 && dimensions != 512 && dimensions != 1024 {
		return ruleError("EMBEDDING_DIMENSIONS must be 256, 512 or 1024")
	}
	return nil
}

// EmbeddingSettings identifies the embedding request and effective text settings.
func (c *Config) EmbeddingSettings() domain.EmbeddingProfile {
	model := c.BedrockEmbedModel
	revision := c.EmbeddingModelRevision
	if c.EmbeddingProvider == domain.EmbeddingProviderOpenAI {
		model = c.OpenAIEmbeddingModel
	} else if base, version, ok := strings.Cut(model, ":"); ok && strings.Contains(base, ".") {
		if _, err := strconv.ParseUint(version, 10, 64); err == nil {
			revision = model
		}
	}
	return domain.EmbeddingProfile{Provider: c.EmbeddingProvider, Model: model, ModelRevision: revision,
		Dimensions: c.EmbeddingDimensions, Metric: domain.MetricCosine, ExtractionChunkVersion: c.TextProfile()}
}

// TextProfile combines the extraction release with settings that affect the stored text.
func (c *Config) TextProfile() string {
	if c.ExtractionChunkVersion == "" {
		return ""
	}
	identity := fmt.Sprintf("%s/size=%d/overlap=%d/ocr=%s/doc=%d/docx=%d", c.ExtractionChunkVersion,
		c.ChunkTokenSize, c.ChunkOverlap, c.OCRProvider, c.DOCStories, c.DOCXStories)
	if c.EmbeddingInputProfile != nil {
		identity += "/input=" + c.EmbeddingInputProfile.ChunkingFingerprint()
	}
	return identity
}
