// Package main is the entry point for the Quarry microservice.
// It wires all dependencies and starts the HTTP server.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"sync"
	"syscall"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api"
	"github.com/Victoroide/quarry-rag/internal/api/handler"
	"github.com/Victoroide/quarry-rag/internal/api/middleware"
	"github.com/Victoroide/quarry-rag/internal/citationsupport"
	"github.com/Victoroide/quarry-rag/internal/cleanup"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/logctx"
	"github.com/Victoroide/quarry-rag/internal/mcphttp"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/ocr"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	memstore "github.com/Victoroide/quarry-rag/internal/store/memory"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	s3store "github.com/Victoroide/quarry-rag/internal/store/s3"
	"github.com/Victoroide/quarry-rag/internal/subjectauth"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/Victoroide/quarry-rag/internal/worker"
	"github.com/google/uuid"
)

func main() {
	if status := start(os.Args[1:]); status != 0 {
		os.Exit(status)
	}
}

// start sets up the log and does what the arguments ask for. It returns the exit
// status, which is 0 when the service stopped without an error.
func start(args []string) int {
	slog.SetDefault(newJSONLogger(os.Stderr, slog.LevelInfo))
	return command(args, os.Stdout, os.Stderr, run, checkCommand)
}

func newJSONLogger(w io.Writer, level slog.Leveler) *slog.Logger {
	return slog.New(logctx.NewHandler(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level})))
}

func run() error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if config.ConfiguredAuthzMode() != config.AuthzModeService {
		ctx = tracing.WithRedactIdentifiers(ctx, true)
	}
	stage, err := runServer(ctx)
	if err == nil {
		slog.Info("server stopped")
		return nil
	}
	return fatalErrorForTelemetry(ctx, stage, err)
}

// settings is what the server reads from its environment before its first
// connection.
type settings struct {
	cfg               *config.Config
	noEvidenceCatalog *pipeline.NoEvidenceCatalog
	citationVerifier  *citationsupport.Verifier
}

// loadSettings reads and checks every setting that needs no connection. The server
// and `server check` both call it, so that the check reads the settings in the same
// way and fails with the same errors. The stage says where an error came from.
func loadSettings(ctx context.Context) (*settings, fatalStage, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, fatalConfiguration, fmt.Errorf("startup: configuration error: %w", err)
	}
	// Everything below that reads only the configuration comes before the first
	// connection, so a wrong setting never costs a database round trip.
	if addrErr := cfg.ValidateMetricsAddr(ctx); addrErr != nil {
		return nil, fatalConfiguration, fmt.Errorf("startup: configuration error: %w", addrErr)
	}
	if mcpErr := cfg.LoadMCPHTTP(ctx); mcpErr != nil {
		return nil, fatalConfiguration, fmt.Errorf("startup: configuration error: %w", mcpErr)
	}
	if profileErr := llm.ValidateSynthesisProfile(cfg); profileErr != nil {
		return nil, fatalSynthesisProfile, synthesisProfileError(profileErr)
	}
	noEvidenceCatalog, err := pipeline.LoadNoEvidenceCatalog(cfg.NoEvidenceCatalogFile)
	if err != nil {
		return nil, fatalNoEvidenceCatalog, fmt.Errorf("startup: NO_EVIDENCE_CATALOG_FILE: %w", err)
	}
	var citationVerifier *citationsupport.Verifier
	if !cfg.FakeMode {
		citationVerifier, err = citationsupport.New(cfg.CitationSupportModel, cfg.CitationSupportEndpoint, cfg.CitationSupportToken, cfg.CitationSupportCalibrationFile, cfg.QueryConcurrency)
		if err != nil {
			return nil, fatalCitationVerifier, fmt.Errorf("startup: configure citation verifier: CITATION_SUPPORT_CALIBRATION_FILE: %w", err)
		}
	}
	return &settings{cfg: cfg, noEvidenceCatalog: noEvidenceCatalog, citationVerifier: citationVerifier}, 0, nil
}

func runServer(ctx context.Context) (fatalStage, error) {
	// The check of the embedding model can stop a running server.
	ctx, stopServer := context.WithCancelCause(ctx)
	defer stopServer(nil)
	loaded, stage, err := loadSettings(ctx)
	if err != nil {
		return stage, err
	}
	cfg, noEvidenceCatalog, citationVerifier := loaded.cfg, loaded.noEvidenceCatalog, loaded.citationVerifier
	slog.SetDefault(newJSONLogger(os.Stderr, cfg.LogLevel))
	shutdownTracing, err := tracing.Setup(ctx, cfg.Tracing, buildVersion())
	if err != nil {
		return fatalTracing, fmt.Errorf("startup: tracing: %w", err)
	}
	defer func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer shutdownCancel()
		_ = shutdownTracing(shutdownCtx)
	}()
	captureContent := cfg.Tracing.CaptureContent && cfg.AuthzMode != config.AuthzModeGrants
	ctx = tracing.WithContentCapture(ctx, captureContent)
	if cfg.AuthzMode == config.AuthzModeGrants {
		ctx = tracing.WithRedactIdentifiers(ctx, true)
	}
	for _, warning := range cfg.Warnings {
		slog.Warn(warning)
	}
	logger := slog.Default()
	startupCtx, startupCancel := context.WithTimeout(ctx, 30*time.Second)
	defer startupCancel()
	pgClient, err := pgstore.NewClientWithSchema(startupCtx, cfg.DatabaseURL, cfg.DatabaseSchema, pgstore.WithQueryTracer(tracing.NewQueryTracer()))
	if err != nil {
		// The text of every error from the client begins with "postgres:", so the stage adds only "startup:".
		return fatalPostgres, fmt.Errorf("startup: %w", err)
	}
	defer func() {
		middleware.FinishRefusals()
		if closeErr := pgClient.Close(context.WithoutCancel(ctx)); closeErr != nil {
			slog.ErrorContext(ctx, "close postgres", "error", tracing.ErrorForTelemetry(ctx, closeErr))
		}
	}()
	pgClient.EnableHostedVectorManifests(cfg.HostedVectorManifest)
	pgClient.SetLegacyDeletionConcurrency(cfg.LegacyDeletionConcurrency)
	if migrationErr := migrateCorpus(startupCtx, pgClient); migrationErr != nil {
		return fatalMigrations, fmt.Errorf("startup: migrations: %w", migrationErr)
	}
	pgClient.SetAuthzMode(cfg.AuthzMode)
	logger.Info("postgres connected")

	var (
		subjectVerifier *subjectauth.Verifier
		subjectResolver middleware.SubjectResolver
		readAuthority   domain.ReadAuthority
		auditRecorder   domain.SecurityAuditRecorder
	)
	if cfg.AuthzMode == config.AuthzModeGrants {
		observer := func(event subjectauth.TrustEvent) error {
			auditCtx, auditCancel := context.WithTimeout(ctx, 2*time.Second)
			defer auditCancel()
			return pgClient.RecordSecurityAudit(auditCtx, domain.SecurityAuditEvent{
				Action:  event.Action,
				Outcome: event.Outcome,
				Reason:  event.Reason,
			})
		}
		subjectVerifier, err = subjectauth.NewVerifierWithObserver(cfg.SubjectAuthority.Issuer, cfg.SubjectAuthority.Audience, cfg.SubjectAuthority.JWKSFile, observer)
		if err != nil {
			return fatalSubjectVerifier, fmt.Errorf("startup: subject verifier: %w", err)
		}
		if trustErr := subjectVerifier.ValidateTrust(); trustErr != nil {
			return fatalSubjectTrust, fmt.Errorf("startup: subject trust validation: %w", trustErr)
		}
		subjectResolver = pgClient
		readAuthority = pgstore.GrantReader{Pool: pgClient.Pool}
		auditRecorder = pgClient
	}

	// Select vector store, embedder, and LLM. FAKE MODE (GO_RAG_FAKE_MODE) wires
	// deterministic offline implementations so the full HTTP API can be exercised
	// in local QA without Bedrock/Pinecone/S3 cost. Postgres is still the
	// metadata store. Never enable FAKE MODE in production.
	var (
		emb                   domain.EmbeddingProvider
		vectorStore           domain.VectorStore
		retrieval             []retriever.Option
		amb                   *llm.Ambassador
		s3Client              *s3store.Client
		stored                storedVectors
		fixtureVectorIdentity string
	)

	if cfg.FakeMode {
		pgClient.SetVectorGeneration(cfg.ActiveVectorGeneration())
		logger.Warn("FAKE MODE ACTIVE: deterministic in-memory vector store, embedder, and LLM. No AWS/Pinecone/S3 calls will be made.")
		mem := memstore.NewFakeVectorStore()
		vectorStore = mem
		emb = embedder.NewFakeEmbedder(cfg.EmbeddingDimensions)
		amb = llm.NewAmbassador(cfg)
		amb.SetClient(tracing.WrapConverser(llm.NewFakeConverser(), "offline", cfg.BedrockFallbackModel))
	} else {
		if cfg.VectorStore == "postgres" {
			pgVectors, vectorErr := newPostgresVectors(startupCtx, cfg, pgClient)
			if vectorErr != nil {
				return fatalPostgresVectors, fmt.Errorf("startup: postgres vectors: %w", vectorErr)
			}
			if pinErr := pinVectorGeneration(startupCtx, cfg, pgClient, ""); pinErr != nil {
				return fatalVectorGeneration, fmt.Errorf("startup: %w", pinErr)
			}
			vectorStore, stored = pgVectors, pgVectors
			if words := pgVectors.Words(); words != nil {
				retrieval = append(retrieval, retriever.WithWordSearch(pgVectors))
				defer maintainWords(ctx, words)()
			}
			fixtureVectorIdentity = domain.FixtureVectorIdentity("postgres", "", "")
		} else {
			pcClient, pcErr := openPineconeVectors(startupCtx, cfg, pgClient, pcstore.NewPineconeClient)
			if errors.As(pcErr, new(*pgstore.GenerationProfileError)) {
				return fatalVectorGeneration, fmt.Errorf("startup: %w", pcErr)
			}
			if pcErr != nil {
				return fatalPinecone, fmt.Errorf("startup: pinecone: %w", pcErr)
			}
			defer func() {
				if closeErr := pcClient.Close(); closeErr != nil {
					slog.ErrorContext(ctx, "close pinecone", "error", tracing.ErrorForTelemetry(ctx, closeErr))
				}
			}()
			vectorStore, stored = pcstore.NewDriver(pcClient), pcClient
			fixtureVectorIdentity = pcClient.FixtureVectorIdentity()
		}

		selectedEmb, embErr := newEmbeddingProvider(startupCtx, cfg)
		if embErr != nil {
			return fatalEmbedder, fmt.Errorf("startup: embedder: %w", embErr)
		}
		emb = selectedEmb

		selectedAmb, llmErr := newSynthesisProvider(startupCtx, cfg)
		if llmErr != nil {
			return fatalLLMClient, fmt.Errorf("startup: llm client: %w", llmErr)
		}
		amb = selectedAmb

		openedS3, s3Err := openFileStore(ctx, logger, cfg)
		if s3Err != nil {
			return fatalS3, fmt.Errorf("startup: s3: %w", s3Err)
		}
		s3Client = openedS3
	}

	queryDeps, err := assembleQueryComponents(cfg, vectorStore, emb, retrieval...)
	if err != nil {
		return fatalQueryComponents, err
	}
	emb = queryDeps.embedder
	vectorStore = queryDeps.vectorStore
	vecDeleter := queryDeps.vecDeleter

	// Initialize retriever.
	ret := queryDeps.retriever

	reranker, err := newReranker(startupCtx, cfg)
	if err != nil {
		return fatalReranker, fmt.Errorf("startup: reranker: %w", err)
	}

	// Build ingestion pipeline stages.
	persistOptions := []pipeline.PersistOption{pipeline.WithVisibilityWait(cfg.IndexVisibilityTimeout)}
	if cfg.IndexVisibilityMode == "lsn" {
		persistOptions = append(persistOptions, pipeline.WithLSNVisibility())
	}
	ingestStages := []pipeline.Stage{
		pipeline.NewConfiguredChunkStage(cfg),
		pipeline.NewEmbedStage(emb, cfg.EmbedConcurrency),
		pipeline.NewPersistStage(vectorStore, persistOptions...),
	}

	serviceMetrics := metrics.NewServiceForJobs(metrics.CachedGauge(10*time.Second, func() (metrics.JobQueue, error) {
		gaugeCtx, gaugeCancel := context.WithTimeout(ctx, 5*time.Second)
		defer gaugeCancel()
		queue, queueErr := pgClient.IngestJobQueue(gaugeCtx)
		if queueErr != nil {
			slog.ErrorContext(gaugeCtx, "count unfinished ingestion jobs", "error", tracing.ErrorForTelemetry(gaugeCtx, queueErr))
		}
		return queue, queueErr
	}))
	startRerankSeries(serviceMetrics, reranker)

	// Initialize worker.
	hostname, err := os.Hostname()
	if err != nil {
		return fatalHostname, fmt.Errorf("startup: hostname: %w", err)
	}
	var textDetector worker.TextExtractor
	if cfg.OCRProvider == "textract" && !cfg.FakeMode {
		detector, detectorErr := ocr.New(startupCtx, cfg)
		if detectorErr != nil {
			return fatalOCR, fmt.Errorf("startup: ocr: %w", detectorErr)
		}
		textDetector = detector
	}
	ocrConcurrency := 0
	if cfg.OCRProvider == "tika" && !cfg.FakeMode {
		if scansErr := pgClient.UseStoredScans(startupCtx); scansErr != nil {
			return fatalOCR, fmt.Errorf("startup: ocr: %w", scansErr)
		}
		tika := ocr.NewTika(cfg.OCRBaseURL, cfg.OCRTimeout, cfg.OCRConcurrency, pgClient)
		if checkErr := tika.Check(startupCtx); checkErr != nil {
			slog.WarnContext(startupCtx, "the text recognition server does not answer, scans wait for it", "error", checkErr)
		}
		textDetector, ocrConcurrency = tika, cfg.OCRConcurrency
	}
	// The last step before the worker, because it can cost requests to the model
	// and no vector may be written before its result.
	modelCheck := newEmbeddingCheck(cfg, stored, emb)
	if modelErr := modelCheck.start(ctx); modelErr != nil {
		return fatalEmbeddingModel, modelErr
	}
	owner := hostname + "-" + uuid.NewString()
	w := worker.New(pgClient, ingestStages, vecDeleter, worker.Options{FixtureVectorIdentity: fixtureVectorIdentity, HostedVectorManifest: cfg.HostedVectorManifest, Metrics: serviceMetrics, Workers: cfg.IngestWorkers, MaxAttempts: cfg.IngestMaxAttempts, Lease: cfg.IngestLease, JobTimeout: cfg.IngestJobTimeout, PollInterval: cfg.IngestPollInterval, OutageLimit: cfg.IngestOutageLimit, Owner: owner, OCR: textDetector, OCRConcurrency: ocrConcurrency, RedactTelemetry: cfg.AuthzMode == config.AuthzModeGrants})
	w.Start(ctx)
	defer func() {
		shutdownCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer stop()
		if shutdownErr := w.ShutdownContext(shutdownCtx); shutdownErr != nil {
			slog.ErrorContext(shutdownCtx, "worker shutdown", "error", tracing.ErrorForTelemetry(shutdownCtx, shutdownErr))
		}
	}()
	var originals cleanup.ObjectDeleter
	if s3Client != nil {
		originals = s3Client
	}
	defer resumeDeletions(ctx, pgClient, vecDeleter, originals, cleanup.Targets{SourceBucket: cfg.S3Bucket})()
	if cfg.HostedVectorManifest && cfg.HostedVectorSweepInterval > 0 {
		if checker, ok := vectorStore.(domain.VectorPresenceChecker); ok {
			sweeper := worker.NewSweeper(pgClient, checker, worker.SweepOptions{
				Owner:            owner,
				Lease:            cfg.IngestLease,
				PollInterval:     cfg.HostedVectorSweepInterval,
				PageSize:         cfg.HostedVectorSweepPageSize,
				Budget:           cfg.HostedVectorSweepBudget,
				ConvergenceDelay: cfg.HostedVectorConvergenceDelay,
				DrainDelay:       cfg.HostedVectorDrainDelay,
				HasWriteFence:    cfg.IndexVisibilityMode == "lsn",
				Metrics:          serviceMetrics,
			})
			sweeper.Start(ctx)
			defer func() {
				shutdownCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
				defer stop()
				if shutdownErr := sweeper.ShutdownContext(shutdownCtx); shutdownErr != nil {
					slog.ErrorContext(shutdownCtx, "vector sweeper shutdown", "error", tracing.ErrorForTelemetry(shutdownCtx, shutdownErr))
				}
			}()
		}
	}

	// Build HTTP router.
	probes := handler.NewProbes(vectorStore, pgClient, s3Client, cfg.HealthCacheTTL)
	deps := &api.RouterDeps{
		FixtureVectorIdentity: fixtureVectorIdentity,
		VectorStore:           vectorStore,
		ChunkStore:            pgClient,
		Retriever:             ret,
		Ambassador:            amb,
		Config:                cfg,
		Worker:                w,
		S3Client:              s3Client,
		PineconeDriver:        vecDeleter,
		PGPool:                pgClient.Pool,
		Probes:                probes,
		Metrics:               serviceMetrics,
		Reranker:              reranker,
		NoEvidenceCatalog:     noEvidenceCatalog,
		CitationVerifier:      citationVerifier,
		SubjectVerifier:       subjectVerifier,
		SubjectResolver:       subjectResolver,
		ReadAuthority:         readAuthority,
		AuditRecorder:         auditRecorder,
		// ID-only deletion reserves its targets under the activation lock. The
		// database decides the contract, and only the administrative
		// activation command sets the marker.
		LegacyDeletionReservations: true,
	}
	router := api.NewRouter(deps)

	srv := newAPIServer(cfg, router)

	signalCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	listener, err := listenAPI(signalCtx, srv.Addr)
	if err != nil {
		return fatalAPIListen, fmt.Errorf("server: listen: %w", err)
	}
	var additional []httpEndpoint
	if cfg.MetricsAddr != "" {
		metricsSrv := metricsServer(cfg.MetricsAddr, serviceMetrics.Registry)
		metricsListener, listenErr := listenMetrics(signalCtx, metricsSrv.Addr)
		if listenErr != nil {
			return fatalMetricsListen, errors.Join(listenErr, listener.Close())
		}
		additional = append(additional, httpEndpoint{metricsSrv, metricsListener})
		logger.Info("starting metrics server", "address", metricsSrv.Addr)
	}
	if cfg.MCPHTTP.Enabled {
		endpoint, mcpErr := openMCP(signalCtx, cfg, deps, router)
		if mcpErr != nil {
			for _, opened := range append(additional, httpEndpoint{srv, listener}) {
				mcpErr = errors.Join(mcpErr, opened.listener.Close())
			}
			return fatalMCPListen, mcpErr
		}
		additional = append(additional, endpoint)
	}
	logger.Info("starting server", "address", srv.Addr)
	defer modelCheck.repeat(signalCtx, stopServer)()
	serveErr := serve(signalCtx, srv, listener, probes, cfg.ShutdownDrainDelay, additional...)
	if cause := context.Cause(ctx); errors.As(cause, new(*config.Error)) {
		if serveErr != nil {
			slog.ErrorContext(ctx, "shutdown", "error", tracing.ErrorForTelemetry(ctx, serveErr))
		}
		return fatalEmbeddingModel, cause
	}
	return fatalServe, serveErr
}

// newAPIServer returns the API server; its address is the one the listener
// binds and the startup log reports.
func newAPIServer(cfg *config.Config, root http.Handler) *http.Server {
	return &http.Server{
		Addr:              cfg.ListenAddr(),
		Handler:           root,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       cfg.HTTPIdleTimeout,
		ReadTimeout:       cfg.HTTPReadTimeout,
		WriteTimeout:      cfg.HTTPWriteTimeout,
	}
}

func listenAPI(ctx context.Context, addr string) (net.Listener, error) {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, bindError("SERVER_HOST and SERVER_PORT", err)
	}
	return listener, nil
}

// listenMetrics opens the metrics listener. The configuration check has already
// accepted the form of the address, so a failure here means that the system
// refuses it, usually because another program holds the port.
func listenMetrics(ctx context.Context, addr string) (net.Listener, error) {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("metrics: listen: %w", bindError("METRICS_ADDR", err))
	}
	return listener, nil
}

// maxMCPHeaderBytes holds both credentials of a caller with room to spare.
const maxMCPHeaderBytes = 32 << 10

// openMCP opens the listener of the MCP endpoint, whose tool calls go to router.
func openMCP(ctx context.Context, cfg *config.Config, deps *api.RouterDeps, router http.Handler) (httpEndpoint, error) {
	root, err := api.NewMCPHandler(deps, router, mcphttp.Options{
		AllowedOrigins: cfg.MCPHTTP.AllowedOrigins,
		Concurrency:    cfg.MCPHTTP.Concurrency,
		CallTimeout:    cfg.HTTPWriteTimeout,
		ReadOnly:       cfg.MCPHTTP.ReadOnly,
	})
	if err != nil {
		return httpEndpoint{}, fmt.Errorf("mcp: %w", err)
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.MCPHTTP.Addr)
	if err != nil {
		return httpEndpoint{}, fmt.Errorf("mcp: listen: %w", bindError("MCP_HTTP_ADDR", err))
	}
	slog.Info("starting MCP server", "address", cfg.MCPHTTP.Addr, "read_only", cfg.MCPHTTP.ReadOnly)
	// The address that was opened decides, because a host name can mean any.
	if addr, ok := listener.Addr().(*net.TCPAddr); !ok || !addr.IP.IsLoopback() {
		slog.Warn("MCP_HTTP_ADDR is not a loopback address: other machines can connect, and the service does not encrypt the connection, which carries credentials and documents; let only a TLS proxy reach this port", "opened", listener.Addr().String())
	}
	return httpEndpoint{newMCPServer(cfg, root), listener}, nil
}

func newMCPServer(cfg *config.Config, root http.Handler) *http.Server {
	return &http.Server{
		Addr:              cfg.MCPHTTP.Addr,
		Handler:           root,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       cfg.HTTPIdleTimeout,
		ReadTimeout:       cfg.HTTPReadTimeout,
		WriteTimeout:      cfg.HTTPWriteTimeout,
		MaxHeaderBytes:    maxMCPHeaderBytes,
	}
}

// bindError names the settings of a listener and why it did not open. The
// network errors repeat the address and the host name; the cause alone does not.
func bindError(settings string, err error) error {
	cause := err
	if opErr := (*net.OpError)(nil); errors.As(err, &opErr) {
		cause = opErr.Err
	}
	if dnsErr := (*net.DNSError)(nil); errors.As(err, &dnsErr) {
		cause = errors.New(dnsErr.Err)
	}
	return fmt.Errorf("%s cannot be bound: %w", settings, cause)
}

// synthesisProfileError names the setting that asks for the profile. The error
// of an unsupported profile repeats the configured model, so only its kind stays.
func synthesisProfileError(err error) error {
	if errors.Is(err, llm.ErrUnsupportedProfile) {
		err = llm.ErrUnsupportedProfile
	}
	return fmt.Errorf("startup: synthesis profile: %w", &config.Error{
		Safe: "SYNTHESIS_INPUT_PROFILE=strict does not support the configured model, region or deployment",
		Err:  err,
	})
}

// migrateCorpus applies the migrations and then verifies that the bound
// metadata schema holds the migrated corpus, so a single startup stage covers
// both.
func migrateCorpus(ctx context.Context, client *pgstore.Client) error {
	if err := client.RunMigrations(ctx); err != nil {
		return err
	}
	return client.CheckMetadataCorpus(ctx)
}

func buildVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		return info.Main.Version
	}
	return ""
}

type queryComponents struct {
	vectorStore domain.VectorStore
	vecDeleter  domain.VectorDeleter
	embedder    domain.EmbeddingProvider
	retriever   *retriever.Retriever
}

// assembleQueryComponents wraps the configured embedder and vector store with
// tracing and builds the retriever used by HTTP handlers and ingestion.
func assembleQueryComponents(cfg *config.Config, vectorStore domain.VectorStore, emb domain.EmbeddingProvider, retrieval ...retriever.Option) (queryComponents, error) {
	provider, vectorSystem := "aws.bedrock", "pinecone"
	embeddingModel := cfg.BedrockEmbedModel
	if cfg.EmbeddingProvider == "openai" {
		provider, embeddingModel = "openai", cfg.OpenAIEmbeddingModel
	}
	if cfg.FakeMode {
		provider, vectorSystem = "offline", "memory"
		embeddingModel = cfg.BedrockEmbedModel
	} else if cfg.VectorStore == "postgres" {
		vectorSystem = "postgresql"
	}
	emb = tracing.WrapEmbedder(emb, provider, embeddingModel)
	vectorStore = tracing.WrapVectorStore(vectorStore, vectorSystem)
	vecDeleter, ok := vectorStore.(domain.VectorDeleter)
	if !ok {
		return queryComponents{}, errors.New("startup: vector store does not support deletion")
	}
	retrieval = append(retrieval, retriever.WithEmbeddingInputProfile(cfg.EmbeddingInputProfile))
	ret := retriever.NewRetriever(vectorStore, emb, cfg.LocalRetrievalThreshold, cfg.MaxChunksPerQuery, retrieval...)
	return queryComponents{
		vectorStore: vectorStore,
		vecDeleter:  vecDeleter,
		embedder:    emb,
		retriever:   ret,
	}, nil
}

type httpEndpoint struct {
	server   *http.Server
	listener net.Listener
}

func metricsServer(addr string, registry *metrics.Registry) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		if err := registry.WriteText(w); err != nil {
			slog.ErrorContext(r.Context(), "write metrics", "error", tracing.ErrorForTelemetry(r.Context(), err))
		}
	})
	return &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: time.Minute}
}

// errServiceStopping is the cause of a request that a stop of the service ended.
var errServiceStopping = errors.New("the service is stopping")

func serve(ctx context.Context, srv *http.Server, listener net.Listener, probes *handler.Probes, drain time.Duration, additional ...httpEndpoint) error {
	endpoints := append([]httpEndpoint{{srv, listener}}, additional...)
	results := make(chan error, len(endpoints))
	stops := make([]context.CancelCauseFunc, len(endpoints))
	for i, endpoint := range endpoints {
		// A request that outlives the grace period ends with a cause of its own,
		// so that it is not taken for one whose caller left.
		requests, stopRequests := context.WithCancelCause(context.WithoutCancel(ctx))
		stops[i] = stopRequests
		endpoint.server.BaseContext = func(net.Listener) context.Context { return requests }
		go func() { results <- endpoint.server.Serve(endpoint.listener) }()
	}
	defer func() {
		for _, stopRequests := range stops {
			stopRequests(nil)
		}
	}()
	remaining := len(endpoints)
	var result error
	select {
	case err := <-results:
		remaining--
		if !errors.Is(err, http.ErrServerClosed) {
			result = fmt.Errorf("server: %w", err)
		}
	case <-ctx.Done():
		slog.Info("shutdown signal received", "drain_delay", drain.String())
		secondSignal := make(chan os.Signal, 1)
		signal.Notify(secondSignal, syscall.SIGINT, syscall.SIGTERM)
		defer signal.Stop(secondSignal)
		probes.SetDraining(true)
		timer := time.NewTimer(drain)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-secondSignal:
			slog.Info("second shutdown signal received; skipping drain delay")
		}
	}
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	shutdownErrors := make(chan error, len(endpoints))
	var wg sync.WaitGroup
	for i, endpoint := range endpoints {
		wg.Go(func() {
			if err := endpoint.server.Shutdown(shutdownCtx); err != nil {
				stops[i](errServiceStopping)
				shutdownErrors <- errors.Join(fmt.Errorf("server shutdown: %w", err), endpoint.server.Close())
			}
		})
	}
	wg.Wait()
	close(shutdownErrors)
	for err := range shutdownErrors {
		result = errors.Join(result, err)
	}
	for range remaining {
		if err := <-results; !errors.Is(err, http.ErrServerClosed) {
			result = errors.Join(result, fmt.Errorf("server: %w", err))
		}
	}
	return result
}
