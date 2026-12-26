package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/ocr"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	s3store "github.com/Victoroide/quarry-rag/internal/store/s3"
	"github.com/jackc/pgx/v5/pgconn"
)

// The words at the start of a line of the report.
const (
	lineOK      = "ok"
	lineFailed  = "FAILED"
	lineOff     = "off"
	lineWarning = "warning"
)

// The names of the questions, in the order of the report.
const (
	askDatabase  = "database"
	askEmbedding = "embedding"
	askChat      = "chat"
	askRerank    = "rerank"
	askOCR       = "ocr"
	askBucket    = "bucket"
	askVectors   = "vectors"
	askWords     = "words"
	askDocuments = "documents"
)

var questionOrder = []string{askDatabase, askEmbedding, askChat, askRerank, askOCR, askBucket, askVectors, askWords, askDocuments}

// checkLimits are the time limits of the questions that no setting bounds. They are
// those that the start uses for the same question.
type checkLimits struct {
	// database bounds the connection and the question about the schema, as the
	// start bounds its first steps.
	database time.Duration
	// store bounds each question to the database after the connection.
	store time.Duration
	// bucket and recognition bound the question to the file store and to Tika.
	bucket, recognition time.Duration
	// grace is the time after the longest limit in which a library that ignores
	// its context may still answer.
	grace time.Duration
}

var defaultCheckLimits = checkLimits{database: 30 * time.Second, store: 10 * time.Second, bucket: 10 * time.Second, recognition: 5 * time.Second, grace: 3 * time.Second}

// bound is the longest that the report can take. The questions run beside each
// other, so it is the longest of the chains in which one waits for another: the
// words, the documents and the comparison of vectors wait for the connection to the
// database, and the comparison also for the embedding model.
func (l checkLimits) bound(cfg *config.Config) time.Duration {
	if cfg.FakeMode {
		return l.database + l.store + l.grace
	}
	models := max(cfg.EmbedTimeout, cfg.SynthesisTimeout, cfg.RerankTimeout)
	compare := embeddingCheckTimeout
	if cfg.VectorStore != "postgres" {
		compare += cfg.PineconeTimeout
	}
	chain := max(l.database+l.store, max(l.database, cfg.EmbedTimeout)+compare)
	return max(chain, models, l.bucket, l.recognition) + l.grace
}

// checkLine is one line of the report.
type checkLine struct{ status, name, text string }

func (l checkLine) String() string {
	return strings.TrimRight(fmt.Sprintf("%-8s %-10s %s", l.status, l.name, l.text), " ")
}

// setupDatabase is what the check asks of the database. Every method reads and
// none writes.
type setupDatabase interface {
	SchemaVersions(ctx context.Context) (applied, known int, err error)
	// OtherStores names the schemas with documents beside one that has no store.
	OtherStores(ctx context.Context) ([]string, error)
	CountFailedDocuments(ctx context.Context) (int64, error)
	IngestJobQueue(ctx context.Context) (metrics.JobQueue, error)
	VectorTableExists(ctx context.Context, generation string) (bool, error)
	// ServedIndex names the vector index that the database serves, with an error if
	// the settings are of another one.
	ServedIndex(ctx context.Context, generation, store, target string, configured domain.EmbeddingProfile) (string, error)
	// WordState counts the chunks and those without words.
	WordState(ctx context.Context, generation string) (pgstore.WordState, error)
	// Vectors opens the stored vectors of a generation for reading.
	Vectors(ctx context.Context, dimensions int, generation string) (storedVectors, error)
	embeddedNames
	nameWriter
	Close(ctx context.Context) error
}

// postgresDatabase is the database of the server, seen through setupDatabase.
type postgresDatabase struct{ *pgstore.Client }

func (d postgresDatabase) WordState(ctx context.Context, generation string) (pgstore.WordState, error) {
	words, err := d.ChunkWords(generation)
	if err != nil {
		return pgstore.WordState{}, err
	}
	return words.State(ctx)
}

func (d postgresDatabase) Vectors(ctx context.Context, dimensions int, generation string) (storedVectors, error) {
	return pgstore.OpenGenerationVectorStore(ctx, d.Client, dimensions, generation)
}

// checkDeps are the functions that the check calls to reach a server. Each of them
// builds its client with the function that the server uses.
type checkDeps struct {
	limits       checkLimits
	openDatabase func(ctx context.Context, cfg *config.Config) (setupDatabase, error)
	openPinecone func(ctx context.Context, cfg *config.Config) (storedVectors, io.Closer, error)
}

func defaultCheckDeps() checkDeps {
	return checkDeps{
		limits: defaultCheckLimits,
		openDatabase: func(ctx context.Context, cfg *config.Config) (setupDatabase, error) {
			client, err := pgstore.NewClientWithSchema(ctx, cfg.DatabaseURL, cfg.DatabaseSchema)
			if err != nil {
				return nil, err
			}
			return postgresDatabase{client}, nil
		},
		openPinecone: func(ctx context.Context, cfg *config.Config) (storedVectors, io.Closer, error) {
			client, err := pcstore.NewPineconeClient(ctx, cfg)
			if err != nil {
				return nil, nil, err
			}
			return client, client, nil
		},
	}
}

// checker holds one run of `server check`.
type checker struct {
	cfg   *config.Config
	deps  checkDeps
	clean scrubber

	// stopped is set when a signal ended the check before its questions did.
	stopped bool

	mu    sync.Mutex
	lines map[string]checkLine

	// db is set before dbReady closes, and is nil when there is no connection.
	db      setupDatabase
	dbReady chan struct{}
	// applied is the newest migration that the database holds.
	applied int
	// emb is set before embReady closes, and is nil when the model does not answer.
	emb      domain.EmbeddingProvider
	embReady chan struct{}
}

// runCheck asks every server that the settings name one small question, writes
// one line for each, and returns the exit status: 1 if a line says FAILED, else 0.
// It reads the settings as the server does and stores nothing: it applies no
// migration, writes no row and starts neither workers nor the HTTP server.
func runCheck(ctx context.Context, out io.Writer, deps checkDeps) int {
	// The check writes no log: its report is the output.
	previous := slog.Default()
	defer slog.SetDefault(previous)
	slog.SetDefault(slog.New(slog.DiscardHandler))
	loaded, _, err := loadSettings(ctx)
	if err != nil {
		// Without settings there is nothing to ask. The text of the error can
		// repeat a value, so the line keeps the rule that it names.
		_, _ = fmt.Fprintln(out, checkLine{lineFailed, "settings", settingsFailure(err)})
		return 1
	}
	c := &checker{
		cfg: loaded.cfg, deps: deps, clean: newScrubber(loaded.cfg),
		lines: map[string]checkLine{}, dbReady: make(chan struct{}), embReady: make(chan struct{}),
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c.runQuestions(ctx, cancel)
	return c.write(out)
}

// settingsFailure is the sentence for a setting that the server refuses.
func settingsFailure(err error) string {
	if safe, ok := config.SafeError(err); ok {
		return safe
	}
	// Other errors name a file or a setting. They come from the same functions as
	// the start, and an address in them is hidden.
	return addressText.ReplaceAllString(strings.TrimPrefix(err.Error(), "startup: "), "***")
}

func (c *checker) runQuestions(ctx context.Context, cancel context.CancelFunc) {
	var wg sync.WaitGroup
	start := func(name string, run func(context.Context)) {
		wg.Go(func() {
			defer func() {
				if recover() != nil {
					c.set(name, lineFailed, "the question ended with a fault of this command")
				}
			}()
			run(ctx)
		})
	}
	start(askDatabase, c.database)
	start(askEmbedding, c.embedding)
	start(askChat, c.chat)
	start(askRerank, c.rerank)
	start(askOCR, c.recognition)
	start(askBucket, c.bucket)
	start(askVectors, c.vectors)
	start(askWords, c.words)
	start(askDocuments, c.documents)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	hard := time.NewTimer(c.deps.limits.bound(c.cfg))
	defer hard.Stop()
	select {
	case <-done:
		if c.db != nil {
			_ = c.db.Close(context.WithoutCancel(ctx))
		}
	case <-hard.C:
		// A library that ignores its context does not hold the report back. The
		// questions that are still open say so.
		cancel()
	case <-ctx.Done():
		// Stopped from outside: the questions get a moment to notice it.
		c.stopped = true
		select {
		case <-done:
		case <-time.After(c.deps.limits.grace):
		}
	}
}

// set records the line of a question. The first line stays, so that the answer that
// came in time is not replaced by the end of the wait.
func (c *checker) set(name, status, text string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, done := c.lines[name]; !done {
		c.lines[name] = checkLine{status, name, c.clean.clean(text)}
	}
}

// failed records a failed question with the sentence for err.
func (c *checker) failed(name string, err error, q asked) {
	c.set(name, lineFailed, explain(err, q))
}

// write prints the report and returns the exit status.
func (c *checker) write(out io.Writer) int {
	status := 0
	var report []checkLine
	if c.cfg.FakeMode {
		report = append(report, checkLine{lineWarning, "offline", "offline mode is on: answers and search results mean nothing"})
	}
	report = append(report, checkLine{lineOK, "settings", ""})
	for _, warning := range c.cfg.Warnings {
		report = append(report, checkLine{lineWarning, "settings", c.clean.clean(warning)})
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, name := range questionOrder {
		line, ok := c.lines[name]
		if !ok {
			line = checkLine{lineFailed, name, "no answer within the time of the whole check"}
			if c.stopped {
				line.text = "stopped before the answer came"
			}
		}
		report = append(report, line)
	}
	for _, line := range report {
		if line.status == lineFailed {
			status = 1
		}
		_, _ = fmt.Fprintln(out, line)
	}
	return status
}

// timed runs a question with its own time limit and returns how long it took.
func timed(ctx context.Context, limit time.Duration, run func(context.Context) error) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	began := time.Now()
	err := run(ctx)
	return time.Since(began), err
}

func took(d time.Duration) string { return fmt.Sprintf("(%.1f s)", d.Seconds()) }

// database connects as the server does and reads the schema version. It applies no
// migration.
func (c *checker) database(ctx context.Context) {
	defer close(c.dbReady)
	q := asked{limit: c.deps.limits.database}
	var applied, known int
	var db setupDatabase
	_, err := timed(ctx, q.limit, func(ctx context.Context) (err error) {
		if db, err = c.deps.openDatabase(ctx, c.cfg); err != nil {
			return err
		}
		applied, known, err = db.SchemaVersions(ctx)
		return err
	})
	if err != nil {
		if db != nil {
			_ = db.Close(context.WithoutCancel(ctx))
		}
		c.set(askDatabase, lineFailed, c.databaseFailure(err, q))
		return
	}
	c.db, c.applied = db, applied
	if applied >= known && !c.cfg.FakeMode {
		if refusal := c.servedIndex(ctx, q.limit); refusal != "" {
			c.set(askDatabase, lineFailed, refusal)
			return
		}
	}
	if applied >= known {
		_, nameErr := timed(ctx, q.limit, func(ctx context.Context) error { return checkNameWriter(ctx, c.cfg, db) })
		if errors.Is(nameErr, pgstore.ErrNamesNotWritable) {
			c.set(askDatabase, lineFailed, pgstore.ErrNamesNotWritable.Error())
			return
		} else if nameErr != nil {
			c.set(askDatabase, lineFailed, c.databaseFailure(nameErr, q))
			return
		}
	}
	switch {
	case applied == 0:
		c.set(askDatabase, lineWarning, "no tables yet; the server makes them at its first start"+otherStores(ctx, db))
	case applied < known:
		c.set(askDatabase, lineWarning, fmt.Sprintf("schema %03d of %03d; the server applies the rest at its next start", applied, known))
	case applied > known:
		c.set(askDatabase, lineWarning, fmt.Sprintf("schema %03d is newer than the %03d that this server knows", applied, known))
	default:
		c.set(askDatabase, lineOK, fmt.Sprintf("schema %03d", applied))
	}
}

// servedIndex says why the service would refuse the vector index of the settings, as
// it does after a reindex with the old settings. It is empty when the index fits, and
// when the login may not read which one the database serves.
func (c *checker) servedIndex(ctx context.Context, limit time.Duration) string {
	generation := c.cfg.ActiveVectorGeneration()
	store, target := c.cfg.VectorTarget()
	var served string
	_, err := timed(ctx, limit, func(ctx context.Context) (err error) {
		served, err = c.db.ServedIndex(ctx, generation, store, target, c.cfg.EmbeddingSettings())
		return err
	})
	var differs *pgstore.GenerationProfileError
	switch {
	case errors.As(err, &differs):
		safe, _ := config.SafeError(nameProfileSettings(c.cfg, generation, differs.Profile, err))
		return safe
	case errors.Is(err, domain.ErrGenerationMismatch):
		return fmt.Sprintf("VECTOR_GENERATION names the vector index %s, but the database serves %s", printable(generation), printable(served))
	case errors.Is(err, pgstore.ErrGenerationDrift):
		return "the stored vectors are in another store or index; check VECTOR_STORE and PINECONE_INDEX_NAME"
	}
	return ""
}

// databaseFailure words a failure of the database. The client reduces its errors to
// their kind and to the SQLSTATE codes, in plain words. Its text is shown only if it
// is made of such words and holds no sign of an address; anything else gets the
// sentence of explain.
func (c *checker) databaseFailure(err error, q asked) string {
	var server *pgconn.PgError
	if errors.As(err, &server) {
		switch server.Code {
		case "28P01", "28000":
			return "the database refused the user or the password; check DATABASE_URL"
		case "3D000":
			return "the database named in DATABASE_URL does not exist"
		case "53300":
			return "all connections of the database are in use; try again, or allow more with max_connections"
		case "57P03":
			return "the database starts or stops; try again"
		}
	}
	if text := err.Error(); strings.HasPrefix(text, "postgres:") && plainWords.MatchString(text) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		text = strings.TrimPrefix(text, "postgres: ")
		if _, kind, found := strings.Cut(text, ": "); found && errors.Is(err, pgstore.ErrConnect) {
			return "the database cannot be used (" + kind + "); is it running, and is DATABASE_URL right?"
		}
		return text + checkSetting("DATABASE_URL")
	}
	return explain(err, q)
}

// plainWords matches a text of letters, digits, spaces and the signs of a sentence,
// without the signs of an address or of an assignment.
var plainWords = regexp.MustCompile(`^[A-Za-z0-9 .,:;()_-]+$`)

// ready waits for the question that others need, or for the end of the check.
func ready(ctx context.Context, done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

func (c *checker) offline(name string) bool {
	if c.cfg.FakeMode {
		c.set(name, lineOff, "offline mode")
		return true
	}
	return false
}

// embedding embeds one sentence with the model of the settings.
func (c *checker) embedding(ctx context.Context) {
	defer close(c.embReady)
	if c.offline(askEmbedding) {
		return
	}
	q := c.embeddingQuestion()
	var provider domain.EmbeddingProvider
	var size int
	took1, err := timed(ctx, q.limit, func(ctx context.Context) error {
		var buildErr error
		if provider, buildErr = newEmbeddingProvider(ctx, c.cfg); buildErr != nil {
			return buildErr
		}
		vector, embedErr := provider.Embed(ctx, "The pump needs 3 bar.")
		size = len(vector)
		return embedErr
	})
	if err != nil {
		c.failed(askEmbedding, err, q)
		return
	}
	c.emb = provider
	c.set(askEmbedding, lineOK, fmt.Sprintf("%d dimensions %s", size, took(took1)))
}

func (c *checker) embeddingQuestion() asked {
	cfg := c.cfg
	q := asked{limit: cfg.EmbedTimeout, limitSetting: "EMBED_TIMEOUT", dimensions: cfg.EmbeddingDimensions}
	if cfg.EmbeddingProvider == "openai" {
		q.address, q.key, q.model, q.modelName = "OPENAI_BASE_URL", "OPENAI_API_KEY", "OPENAI_EMBEDDING_MODEL", cfg.OpenAIEmbeddingModel
		if cfg.OpenAIEmbeddingBaseURL != "" {
			q.address, q.key = "OPENAI_EMBEDDING_BASE_URL", "OPENAI_EMBEDDING_API_KEY"
		}
		return q
	}
	q.model = "BEDROCK_EMBED_MODEL"
	return q
}

// chat asks the model that answers an ordinary question for one short answer, and
// shows the context window that the server gives it. With SYNTHESIS_MODEL=hybrid
// the service also uses a second model, so both are asked, and the line names each.
func (c *checker) chat(ctx context.Context) {
	if c.offline(askChat) {
		return
	}
	targets := chatTargets(c.cfg)
	lines := make([]checkLine, len(targets))
	var wg sync.WaitGroup
	for i, target := range targets {
		wg.Go(func() { lines[i] = c.askChat(ctx, target.model) })
	}
	wg.Wait()
	merged := mergeChat(targets, lines)
	c.set(askChat, merged.status, merged.text)
}

// chatTarget is a model that the service uses to answer, with the name that the
// line gives it when there are two.
type chatTarget struct{ label, model string }

// chatTargets lists the models that the service routes to. Only the hybrid choice of
// a Bedrock model uses a second one.
func chatTargets(cfg *config.Config) []chatTarget {
	primary, _ := llm.Route(cfg, llm.RoutingRequest{})
	if fallback, _ := llm.Route(cfg, llm.RoutingRequest{MultiNeed: true}); cfg.LLMProvider != "openai" && fallback != primary {
		return []chatTarget{{"primary model", primary}, {"fallback model", fallback}}
	}
	return []chatTarget{{"", primary}}
}

// mergeChat makes one line of the answers: the worst status, and with two models the
// text of each, under its name.
func mergeChat(targets []chatTarget, lines []checkLine) checkLine {
	if len(lines) == 1 {
		return lines[0]
	}
	merged := checkLine{status: lineOK}
	var texts []string
	for i, line := range lines {
		texts = append(texts, targets[i].label+": "+line.text)
		if line.status == lineFailed || line.status == lineWarning && merged.status == lineOK {
			merged.status = line.status
		}
	}
	merged.text = strings.Join(texts, "; ")
	return merged
}

// askChat asks one model for one short answer. The line that it returns has only
// the status and the text.
func (c *checker) askChat(ctx context.Context, model string) checkLine {
	cfg := c.cfg
	q := asked{limit: cfg.SynthesisTimeout, limitSetting: "SYNTHESIS_TIMEOUT"}
	if cfg.LLMProvider == "openai" {
		q.address, q.key, q.model, q.modelName = "OPENAI_BASE_URL", "OPENAI_API_KEY", "OPENAI_CHAT_MODEL", model
		q.others = []string{"OPENAI_CHAT_TOKEN_LIMIT_FIELD", "OPENAI_CHAT_SAMPLING"}
	} else if q.model = "BEDROCK_FALLBACK_MODEL"; model == cfg.BedrockPrimaryModel {
		// The name can hold the number of an account, so it is not shown.
		q.model = "BEDROCK_PRIMARY_MODEL"
	}
	var answer *llm.Response
	var window int
	spent, err := timed(ctx, q.limit, func(ctx context.Context) error {
		ambassador, buildErr := newSynthesisProvider(ctx, cfg)
		if buildErr != nil {
			return buildErr
		}
		var askErr error
		answer, askErr = ambassador.Generate(ctx, llm.Request{
			Model: model, System: "Answer with one word.", MaxTokens: 1024,
			Messages: []llm.Message{{Role: "user", Content: []llm.Content{{Text: "Say ready."}}}},
		})
		if askErr == nil {
			window = ambassador.ContextWindow(ctx, model, true)
		}
		return askErr
	})
	switch {
	case err != nil:
		return checkLine{status: lineFailed, text: explain(err, q)}
	case strings.TrimSpace(answer.Text) == "" && answer.StopReason == llm.StopMaxTokens:
		return checkLine{status: lineWarning, text: "the model used the 1,024 tokens of this question before it answered, as one that thinks first can; ask the service a question to see its answer"}
	case strings.TrimSpace(answer.Text) == "":
		return checkLine{status: lineFailed, text: "the model answered with no text" + checkSetting(q.model)}
	}
	text := "answers"
	if window > 0 {
		text += fmt.Sprintf(", window %s tokens", thousands(int64(window)))
	}
	return checkLine{status: lineOK, text: text + " " + took(spent)}
}

// rerank has two passages put in order. The one that answers the question must come first.
func (c *checker) rerank(ctx context.Context) {
	cfg := c.cfg
	if c.offline(askRerank) {
		return
	}
	q := asked{limit: cfg.RerankTimeout, limitSetting: "RERANK_TIMEOUT"}
	if cfg.RerankBaseURL != "" {
		q.address, q.key, q.model, q.modelName = "RERANK_BASE_URL", "RERANK_API_KEY", "RERANK_MODEL", cfg.RerankModel
	} else {
		q.model = "RERANK_MODEL_ARN"
	}
	var first domain.ChunkID
	var unconfigured bool
	spent, err := timed(ctx, q.limit, func(ctx context.Context) error {
		reranker, buildErr := newReranker(ctx, cfg)
		if buildErr != nil {
			return buildErr
		}
		if reranker == nil {
			unconfigured = true
			return nil
		}
		hits := []domain.ScoredChunk{
			{Chunk: domain.Chunk{ID: "a", Text: "Bread is baked."}},
			{Chunk: domain.Chunk{ID: "b", Text: "The pump needs 3 bar."}},
		}
		ranked, rankErr := reranker.Rerank(ctx, "Which pressure does the pump need?", hits)
		if rankErr == nil && len(ranked) > 0 {
			first = ranked[0].Chunk.ID
		}
		return rankErr
	})
	switch {
	case unconfigured:
		c.set(askRerank, lineOff, "RERANK_BASE_URL and RERANK_MODEL_ARN are not set")
	case err != nil:
		c.failed(askRerank, err, q)
	case first != "b":
		c.set(askRerank, lineFailed, "the model does not put the right passage first"+checkSetting(q.model))
	default:
		c.set(askRerank, lineOK, "orders passages "+took(spent))
	}
}

// recognition asks the text recognition server for its version.
func (c *checker) recognition(ctx context.Context) {
	cfg := c.cfg
	switch {
	case c.offline(askOCR):
		return
	case cfg.OCRProvider == "textract":
		c.set(askOCR, lineOff, "Amazon Textract is not asked by this command")
		return
	case cfg.OCRProvider != "tika":
		c.set(askOCR, lineOff, "OCR_PROVIDER is none, so scans are not read")
		return
	}
	q := asked{limit: c.deps.limits.recognition, address: "OCR_BASE_URL"}
	var version string
	spent, err := timed(ctx, q.limit, func(ctx context.Context) (err error) {
		version, err = ocr.NewTika(cfg.OCRBaseURL, cfg.OCRTimeout, 1, nil).Version(ctx)
		return err
	})
	if err != nil {
		c.failed(askOCR, err, q)
		return
	}
	if !strings.Contains(version, "Tika") {
		c.set(askOCR, lineWarning, "the server answers, but not as Tika does"+checkSetting(q.address))
		return
	}
	c.set(askOCR, lineOK, version+" "+took(spent))
}

// bucket asks for the head of the bucket, as the start does.
func (c *checker) bucket(ctx context.Context) {
	cfg := c.cfg
	switch {
	case c.offline(askBucket):
		return
	case cfg.S3Bucket == "":
		c.set(askBucket, lineOff, "S3_BUCKET is not set, so original files are not stored")
		return
	}
	q := asked{limit: c.deps.limits.bucket, model: "S3_BUCKET"}
	_, err := timed(ctx, q.limit, func(ctx context.Context) error {
		files, newErr := s3store.New(ctx, cfg)
		if newErr != nil {
			return newErr
		}
		return files.Verify(ctx)
	})
	switch {
	case errors.Is(err, s3store.ErrBucketUnavailable):
		c.set(askBucket, lineFailed, "the bucket does not exist, or the login may not read it"+checkSetting(q.model))
	case err != nil:
		c.failed(askBucket, err, q)
	default:
		c.set(askBucket, lineOK, "the bucket answers")
	}
}

// vectors runs the comparison that every start makes: a few stored chunks are
// embedded again, and the model must give the vectors that are stored.
func (c *checker) vectors(ctx context.Context) {
	cfg := c.cfg
	if c.offline(askVectors) {
		return
	}
	if !cfg.EmbeddingModelCheck {
		c.set(askVectors, lineOff, "EMBEDDING_MODEL_CHECK is off")
		return
	}
	if !ready(ctx, c.embReady) || c.emb == nil {
		c.set(askVectors, lineOff, "not compared, because the embedding model does not answer")
		return
	}
	var stored storedVectors
	var names embeddedNames
	q := asked{limit: embeddingCheckTimeout}
	if cfg.VectorStore == "postgres" {
		if !ready(ctx, c.dbReady) || c.db == nil || c.applied == 0 {
			c.set(askVectors, lineOff, "not compared, because the database gave nothing to read")
			return
		}
		// One limit for the opening and the comparison.
		limited, cancel := context.WithTimeout(ctx, q.limit)
		defer cancel()
		ctx = limited
		opened, ok := c.openVectors(ctx, q)
		if !ok {
			return
		}
		stored, names = opened, c.db
	} else {
		client, closer, err := c.deps.openPinecone(ctx, cfg)
		if err != nil {
			c.failed(askVectors, err, asked{limit: cfg.PineconeTimeout, limitSetting: "PINECONE_TIMEOUT", key: "PINECONE_API_KEY", address: "PINECONE_INDEX_NAME"})
			return
		}
		defer func() { _ = closer.Close() }()
		stored = client
	}
	result, err := newEmbeddingCheck(cfg, stored, names, c.emb).attempt(ctx)
	switch {
	case err == nil:
		c.describeVectors(result)
	case errors.Is(err, errNoStoredVectors):
		c.set(askVectors, lineOK, "none stored yet, so there is nothing to compare")
	case errors.Is(err, errNoUsableSample), errors.Is(err, pcstore.ErrListingUnsupported):
		c.set(askVectors, lineWarning, "the stored vectors cannot be compared with the model")
	default:
		// The service starts in this case too, and compares again later.
		c.set(askVectors, lineWarning, "not compared with the model: "+explain(err, q))
	}
}

// openVectors opens the stored vectors of the configured generation for reading. It
// reports a missing table, or the size that disagrees with EMBEDDING_DIMENSIONS,
// with a line of its own and returns false.
func (c *checker) openVectors(ctx context.Context, q asked) (storedVectors, bool) {
	cfg := c.cfg
	generation := cfg.ActiveVectorGeneration()
	exists, err := c.db.VectorTableExists(ctx, generation)
	if err != nil {
		c.failed(askVectors, err, q)
		return nil, false
	}
	if !exists {
		c.set(askVectors, lineOK, "none stored yet, so there is nothing to compare")
		return nil, false
	}
	opened, err := c.db.Vectors(ctx, cfg.EmbeddingDimensions, generation)
	if err != nil {
		var mismatch *pgstore.VectorDimensionError
		if errors.As(err, &mismatch) {
			// The server stops with the same sentence.
			safe, _ := config.SafeError(nameDimensionSetting(err))
			c.set(askVectors, lineFailed, safe)
			return nil, false
		}
		c.failed(askVectors, err, q)
		return nil, false
	}
	return opened, true
}

func (c *checker) describeVectors(result embeddingResult) {
	kind, text := result.assess()
	switch kind {
	case verdictOther:
		c.set(askVectors, lineFailed, text)
	case verdictMixed, verdictVersion, verdictUnknown:
		c.set(askVectors, lineWarning, text)
	default:
		c.set(askVectors, lineOK, fmt.Sprintf("%d stored chunks give the vectors that are stored", result.checked))
	}
}

// words counts the chunks that have no words yet, when the word search is on.
func (c *checker) words(ctx context.Context) {
	cfg := c.cfg
	switch {
	case c.offline(askWords):
		return
	case !cfg.KeywordSearch:
		c.set(askWords, lineOff, "KEYWORD_SEARCH is off")
		return
	case !ready(ctx, c.dbReady) || c.db == nil || c.applied == 0:
		c.set(askWords, lineOff, "not counted, because the database gave nothing to read")
		return
	}
	q := asked{limit: c.deps.limits.store}
	var state pgstore.WordState
	_, err := timed(ctx, q.limit, func(ctx context.Context) (err error) {
		state, err = c.db.WordState(ctx, cfg.ActiveVectorGeneration())
		return err
	})
	switch {
	case err != nil:
		c.set(askWords, lineWarning, "not counted: "+explain(err, q))
	case state.Chunks == 0:
		c.set(askWords, lineOK, "no chunks stored yet")
	case state.Missing > 0:
		c.set(askWords, lineWarning, fmt.Sprintf("%s of %s chunks without words, run make words ARGS=\"-apply\"", thousands(state.Missing), thousands(state.Chunks)))
	default:
		c.set(askWords, lineOK, fmt.Sprintf("all %s chunks have words", thousands(state.Chunks)))
	}
}

// documents counts the documents that failed and the jobs that wait or run.
func (c *checker) documents(ctx context.Context) {
	if !ready(ctx, c.dbReady) || c.db == nil || c.applied == 0 {
		c.set(askDocuments, lineOff, "not counted, because the database gave nothing to read")
		return
	}
	q := asked{limit: c.deps.limits.store}
	var failed int64
	var queue metrics.JobQueue
	_, err := timed(ctx, q.limit, func(ctx context.Context) (err error) {
		if failed, err = c.db.CountFailedDocuments(ctx); err != nil {
			return err
		}
		queue, err = c.db.IngestJobQueue(ctx)
		return err
	})
	var parts []string
	if failed > 0 {
		parts = append(parts, fmt.Sprintf("%s failed", thousands(failed)))
	}
	if open := queue.Pending + queue.Running; open > 0 {
		verb := "wait or run"
		if open == 1 {
			verb = "waits or runs"
		}
		parts = append(parts, fmt.Sprintf("%s %s", thousands(open), verb))
	}
	switch {
	case err != nil:
		c.set(askDocuments, lineWarning, "not counted: "+explain(err, q))
	case failed > 0:
		c.set(askDocuments, lineWarning, strings.Join(parts, ", "))
	case len(parts) > 0:
		c.set(askDocuments, lineOK, "none failed, "+strings.Join(parts, ", "))
	default:
		c.set(askDocuments, lineOK, "none failed, none waiting")
	}
}

// thousands writes a count with a comma between the groups of three digits.
func thousands(n int64) string {
	digits := fmt.Sprint(n)
	var out []byte
	for i := range len(digits) {
		if i > 0 && (len(digits)-i)%3 == 0 && digits[i-1] != '-' {
			out = append(out, ',')
		}
		out = append(out, digits[i])
	}
	return string(out)
}
