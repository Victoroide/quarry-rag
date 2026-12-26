package pipeline

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/outage"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"golang.org/x/sync/errgroup"
)

// ErrNoChunks indicates that document text produced no indexable chunks.
var ErrNoChunks = errors.New("no chunks produced")

// ChunkStage splits a raw document into chunks using the sliding window chunker.
type ChunkStage struct {
	chunker *chunker.Chunker
	profile *embeddinginput.Profile
	names   bool
}

// NewChunkStage creates a ChunkStage.
func NewChunkStage(c *chunker.Chunker) *ChunkStage {
	return NewChunkStageWithEmbeddingProfile(c, nil)
}

// NewChunkStageWithEmbeddingProfile creates a ChunkStage with local model limits.
func NewChunkStageWithEmbeddingProfile(c *chunker.Chunker, p *embeddinginput.Profile) *ChunkStage {
	return &ChunkStage{chunker: c, profile: p}
}

// NewConfiguredChunkStage creates the ChunkStage of a deployment. The server and
// each command that cuts stored text use it, so that a setting that changes the
// chunks reaches all of them.
func NewConfiguredChunkStage(cfg *config.Config) *ChunkStage {
	return NewChunkStageWithEmbeddingProfile(chunker.NewChunker(cfg.ChunkTokenSize, cfg.ChunkOverlap), cfg.EmbeddingInputProfile).
		WithDocumentNames(cfg.EmbeddingContext == config.EmbeddingContextName)
}

// WithDocumentNames gives each document the name that its vectors hold.
func (s *ChunkStage) WithDocumentNames(enabled bool) *ChunkStage {
	s.names = enabled
	return s
}

// ID returns the stage identifier.
func (s *ChunkStage) ID() StageID { return StageChunk }

// Run splits the raw text, the slides, the rows of tables or ordered layout sections into chunks.
// With names, each chunk leaves room for the name of the document in the embedding input profile. A
// document that can only be cut without its name gets none, so that a name never refuses a document.
func (s *ChunkStage) Run(ctx context.Context, ic *IngestContext) error {
	redact := tracing.RedactIdentifiers(ctx) || ic.Tenant != ""
	name, err := s.name(ctx, ic)
	if err == nil {
		ic.Chunks, err = s.cut(ctx, ic, s.profile.WithPrefix(domain.EmbeddingInput(name, "")))
	}
	if name != "" && s.profile != nil && errors.Is(err, domain.ErrPermanent) {
		if ic.Chunks, err = s.cut(ctx, ic, s.profile); err == nil {
			name = ""
			attrs := []any{}
			if !redact {
				attrs = append(attrs, "document_id", ic.DocumentID)
			}
			slog.InfoContext(ctx, "the vectors of a document hold no name, because its text needs all the room of the embedding input profile", attrs...)
		}
	}
	if err != nil {
		if redact {
			return fmt.Errorf("chunk_stage: %w", err)
		}
		return fmt.Errorf("chunk_stage: document %s: %w", ic.DocumentID, err)
	}
	if len(ic.Chunks) == 0 {
		if redact {
			return fmt.Errorf("chunk_stage: %w", ErrNoChunks)
		}
		return fmt.Errorf("chunk_stage: document %s: %w", ic.DocumentID, ErrNoChunks)
	}
	ic.EmbeddedName = name
	chunker.NameChunks(ic.Chunks, name)
	if redact {
		slog.DebugContext(ctx, "document chunked", "chunks", len(ic.Chunks))
	} else {
		slog.DebugContext(ctx, "document chunked", "document_id", ic.DocumentID, "chunks", len(ic.Chunks))
	}
	return nil
}

// name returns the name for the vectors of a document, or nothing without names.
func (s *ChunkStage) name(ctx context.Context, ic *IngestContext) (string, error) {
	if !s.names {
		return "", nil
	}
	fileName, fileType, text := orEmpty(ic.FileName), orEmpty(ic.FileType), ic.RawText
	if string(extractor.ReadAs(extractor.FileType(fileType), fileName)) != fileType {
		// An earlier release stored this table or message as plain text. Its first line names columns or a mail server.
		text = ""
	}
	return chunker.FitName(ctx, chunker.DocumentName(fileName, text, fileType), s.profile)
}

// IsWorkbook reports whether the document is cut as the sheets of a workbook.
func (ic *IngestContext) IsWorkbook() bool {
	fileType := extractor.FileType(orEmpty(ic.FileType))
	return fileType == extractor.FileTypeXLSX || fileType == extractor.FileTypeODS
}

func (s *ChunkStage) cut(ctx context.Context, ic *IngestContext, profile *embeddinginput.Profile) ([]domain.Chunk, error) {
	chunks := s.chunker
	slides := ic.FileType != nil && extractor.FileType(*ic.FileType) == extractor.FileTypePPTX
	if ic.FileType != nil {
		switch extractor.FileType(*ic.FileType) {
		case extractor.FileTypePDF, extractor.FileTypeDOCX, extractor.FileTypeDOC, extractor.FileTypePPTX, extractor.FileTypeODT,
			extractor.FileTypePNG, extractor.FileTypeJPEG, extractor.FileTypeTIFF:
			chunks = chunks.ForExtractedText()
		case extractor.FileTypeEML:
			chunks = chunks.ForMessage()
		}
	}
	table := ic.FileType != nil && extractor.FileType(*ic.FileType) == extractor.FileTypeCSV
	switch {
	case table: // A row is a line of its own in every chunk, so no separator gets lost.
		return chunks.ChunkTable(ctx, ic.DocumentID, ic.RawText, profile)
	case ic.IsWorkbook():
		if ic.WithoutSheetLines {
			chunks = chunks.WithoutSheetLines()
		}
		return chunks.ChunkSheets(ctx, ic.DocumentID, ic.RawText, profile)
	case slides:
		return chunks.ChunkSlides(ctx, ic.DocumentID, ic.RawText, profile)
	case len(ic.LayoutSections) > 0:
		return chunks.ChunkLayout(ctx, ic.DocumentID, ic.LayoutSections, profile)
	}
	return chunks.ChunkForEmbedding(ctx, ic.DocumentID, ic.RawText, profile)
}

func orEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// EmbedStage generates embeddings for all chunks concurrently.
type EmbedStage struct {
	embedder    domain.EmbeddingProvider
	concurrency int
	// accepted counts the embeddings the provider returned for any document, so that
	// documents that share a rate limit see each other's progress.
	accepted atomic.Int64
	// awayLine is when the last line about an answer 503 was written, in nanoseconds.
	awayLine atomic.Int64
	// kept holds the embeddings of attempts that ended early.
	kept keptEmbeddings
}

// awayLineInterval is the time between two lines about waits after an answer 503.
const awayLineInterval = 10 * time.Second

// mayLogAway limits these lines, because every document can wait at once while the server is away.
func (s *EmbedStage) mayLogAway() bool {
	now, last := time.Now().UnixNano(), s.awayLine.Load()
	return (last == 0 || now-last >= int64(awayLineInterval)) && s.awayLine.CompareAndSwap(last, now)
}

// NewEmbedStage creates an EmbedStage.
func NewEmbedStage(emb domain.EmbeddingProvider, concurrency int) *EmbedStage {
	if concurrency < 1 {
		concurrency = 1
	}
	return &EmbedStage{embedder: emb, concurrency: concurrency, kept: keptEmbeddings{limit: maxKeptBytes}}
}

// ID returns the stage identifier.
func (s *EmbedStage) ID() StageID { return StageEmbed }

// Check sends one short text to the embedding server. Its error tells whether the server is away.
func (s *EmbedStage) Check(ctx context.Context) error {
	_, err := s.embedder.Embed(ctx, "ping")
	return err
}

// Keep holds the finished embeddings of an attempt that ended early in memory, so that Run sends only the other
// chunks when the document is tried again. It returns how many the document has. No request of the attempt may
// still run.
func (s *EmbedStage) Keep(ic *IngestContext) int { return s.kept.keep(ic) }

// Forget drops the kept embeddings of a document that has no further attempt.
func (s *EmbedStage) Forget(incarnation string) { s.kept.forget(incarnation) }

// KeptSince drops the embeddings of the documents first kept before oldest and returns the other documents by
// their incarnation.
func (s *EmbedStage) KeptSince(oldest time.Time) map[string]domain.DocumentID {
	return s.kept.keptSince(oldest)
}

// Run generates embeddings for all chunks, with the name of the document if it has one, except
// those that an earlier attempt finished and Keep still holds. When the provider limits the rate, it keeps the embeddings it has,
// waits with no request in flight and continues with the chunks that are left. At the end it mixes the
// lines of the sheets into the vectors of their rows, which takes no request of its own.
func (s *EmbedStage) Run(ctx context.Context, ic *IngestContext) error {
	redact := tracing.RedactIdentifiers(ctx) || ic.Tenant != ""
	pending := make([]int, len(ic.Chunks))
	for i := range pending {
		pending[i] = i
	}
	done := make([]bool, len(ic.Chunks))
	ic.mixed = make([]bool, len(ic.Chunks))
	if ic.ReusedEmbeddings = s.kept.use(ic, done); ic.ReusedEmbeddings > 0 {
		pending = slices.DeleteFunc(pending, func(i int) bool { return done[i] })
		attrs := []any{"embeddings_reused", ic.ReusedEmbeddings, "chunks_left", len(pending)}
		if !redact {
			attrs = append(attrs, "document_id", ic.DocumentID)
		}
		slog.InfoContext(ctx, "embeddings of an earlier attempt are used again", attrs...)
		// A chunk that stops the server is one of those that the earlier attempt left out in between. They go last, so
		// that the server first answers the others and does not stop again for every few of them.
		last := len(done) - 1
		for !done[last] {
			last--
		}
		next, _ := slices.BinarySearch(pending, last)
		pending = slices.Concat(pending[next:], pending[:next])
	}
	accepted := s.accepted.Load()
	for batch, idle := pending, 0; len(pending) > 0; {
		err := s.embed(ctx, ic, batch, done, redact)
		if ctx.Err() != nil {
			return cmp.Or(err, ctx.Err())
		}
		pending = slices.DeleteFunc(pending, func(i int) bool { return done[i] })
		if now := s.accepted.Load(); now != accepted {
			accepted, idle = now, 0
		}
		if err == nil {
			batch = pending
			continue
		}
		wait, ok := domain.ThrottleWait(ctx, err, idle)
		if !ok {
			return err
		}
		attrs := []any{"wait_ms", float64(wait) / float64(time.Millisecond), "chunks_left", len(pending)}
		if !redact {
			attrs = append(attrs, "document_id", ic.DocumentID)
		}
		level := slog.LevelWarn
		if outage.Away(err) && !s.mayLogAway() {
			level = slog.LevelDebug
		}
		slog.Log(ctx, level, "embedding provider limits the rate", attrs...)
		if err := sleep(ctx, wait); err != nil {
			return err
		}
		// Refused requests can count against the limit, so one request finds out
		// whether it has passed before the others follow.
		batch, idle = pending[:1], idle+1
	}
	if err := domain.MixSheetLines(ic.Chunks, ic.mixed); err != nil {
		return fmt.Errorf("embed_stage: %w", err)
	}
	if redact {
		slog.DebugContext(ctx, "document chunks embedded", "chunks", len(ic.Chunks))
	} else {
		slog.DebugContext(ctx, "document chunks embedded", "document_id", ic.DocumentID, "chunks", len(ic.Chunks))
	}
	return nil
}

// embed sends one request for each chunk of batch and marks the embedded ones in
// done. A failure cancels the other requests, also when no answer came in time. A
// throttled request, or one whose connection was refused or lost, only keeps new ones
// from starting, so that the answers of those in flight are kept. It is returned with
// the longest wait when no other request failed.
func (s *EmbedStage) embed(ctx context.Context, ic *IngestContext, batch []int, done []bool, redact bool) error {
	var mu sync.Mutex
	var refused error
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(s.concurrency)
	stopped := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return refused != nil || groupCtx.Err() != nil
	}
	for _, i := range batch {
		if stopped() {
			break
		}
		group.Go(func() error {
			if stopped() {
				return groupCtx.Err()
			}
			emb, err := s.embedder.Embed(groupCtx, domain.EmbeddingInput(ic.EmbeddedName, ic.Chunks[i].Text))
			if err == nil {
				ic.Chunks[i].Embedding, done[i] = emb, true
				s.accepted.Add(1)
				return nil
			}
			if redact {
				err = fmt.Errorf("embed_stage: %w", err)
			} else {
				err = fmt.Errorf("embed_stage: chunk %s: %w", ic.Chunks[i].ID, err)
			}
			// The others of a server that gave no answer in time would each need that time too, one after the other when
			// many documents share the connections.
			if !errors.Is(err, domain.ErrUpstreamThrottled) && (!outage.Away(err) || errors.Is(err, context.DeadlineExceeded)) {
				return err
			}
			mu.Lock()
			defer mu.Unlock()
			if refused == nil || domain.ThrottledWait(err) > domain.ThrottledWait(refused) {
				refused = err
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return err
	}
	return refused
}

// sleep waits for d or until ctx ends.
func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// PersistStage upserts chunks to the default vector namespace and can wait until search returns them.
type PersistStage struct {
	vectorStore       domain.VectorStore
	visibilityTimeout time.Duration
	lsnVisibility     bool
}

// PersistOption configures vector persistence.
type PersistOption func(*PersistStage)

// WithVisibilityWait bounds the wait for search visibility; zero disables it.
func WithVisibilityWait(timeout time.Duration) PersistOption {
	return func(s *PersistStage) { s.visibilityTimeout = timeout }
}

// WithLSNVisibility checks acknowledged write progress instead of sampling matches.
func WithLSNVisibility() PersistOption {
	return func(s *PersistStage) { s.lsnVisibility = true }
}

// NewPersistStage creates a PersistStage.
func NewPersistStage(vs domain.VectorStore, opts ...PersistOption) *PersistStage {
	s := &PersistStage{vectorStore: vs}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// ID returns the stage identifier.
func (s *PersistStage) ID() StageID { return StagePersist }

// LabelVectors gives every chunk the metadata and the identity under which a hosted
// index stores its vector, for the attempt or the revision that ic names.
func LabelVectors(ic *IngestContext) error {
	labelMetadata(ic)
	if ic.RevisionID == "" {
		return nil
	}
	return labelRevision(ic)
}

func labelMetadata(ic *IngestContext) (docType string) {
	// Labels are supplied by callers and never inferred from document content.
	docType = ic.DocType
	if docType == "" {
		docType = domain.DefaultDocType
	}
	if ic.Metadata == nil {
		ic.Metadata = make(map[string]any)
	}
	ic.Metadata["doc_type"] = docType

	// Inject doc_type into each chunk's metadata for Pinecone.
	for i := range ic.Chunks {
		if ic.Chunks[i].Metadata == nil {
			ic.Chunks[i].Metadata = make(map[string]any)
		}
		ic.Chunks[i].Metadata["doc_type"] = docType
		if ic.VectorRevision != "" {
			ic.Chunks[i].Metadata[domain.VectorRevisionKey] = ic.VectorRevision
			ic.Chunks[i].Metadata[domain.VectorAttemptKey] = ic.VectorAttempt
		}
		if ic.Collection != "" {
			ic.Chunks[i].Metadata["collection"] = ic.Collection
		}
		if ic.Tenant != "" {
			ic.Chunks[i].Metadata[domain.VectorTenantKey] = ic.Tenant
		}
	}
	return docType
}

func labelRevision(ic *IngestContext) error {
	if !domain.ValidManifestIncarnation(ic.ManifestIncarnation) {
		return errors.New("invalid manifest incarnation")
	}
	for i := range ic.Chunks {
		ic.Chunks[i].RevisionID = ic.RevisionID
		ic.Chunks[i].VectorID = domain.FormatRevisionVectorID(ic.DocumentID, ic.RevisionID, ic.Chunks[i].Index)
		ic.Chunks[i].VectorIncarnation = ic.ManifestIncarnation
	}
	return nil
}

// Run writes labeled vectors to the default namespace and waits for search visibility when configured.
func (s *PersistStage) Run(ctx context.Context, ic *IngestContext) error {
	ic.IndexObservation = domain.IndexObservation{}
	docType := labelMetadata(ic)

	if _, transactional := s.vectorStore.(domain.TransactionalVectorStore); transactional {
		return ctx.Err()
	}

	if ic.RevisionID != "" {
		if err := labelRevision(ic); err != nil {
			return fmt.Errorf("persist_stage: %w", err)
		}
		if ic.PersistManifest != nil {
			if err := ic.PersistManifest(ctx, ic.Chunks); err != nil {
				return fmt.Errorf("persist_stage: manifest: %w", err)
			}
		}
	}

	// Upsert vectors to the default namespace with doc_id metadata.
	var probe domain.VisibilityProbe
	upsert := func(ctx context.Context) error {
		if ic.RevisionID == "" {
			incarnation := domain.VectorIncarnation(ctx)
			for i := range ic.Chunks {
				if len(ic.Chunks[i].Embedding) != 0 {
					ic.Chunks[i].VectorIncarnation = incarnation
				}
			}
		}
		call := func(ctx context.Context) error {
			if writer, ok := s.vectorStore.(domain.VisibilityWriter); s.lsnVisibility && s.visibilityTimeout > 0 && ok {
				var err error
				probe, err = writer.UpsertWithVisibility(ctx, "", ic.Chunks)
				return err
			}
			return s.vectorStore.Upsert(ctx, "", ic.Chunks)
		}
		if store, ok := s.vectorStore.(domain.VectorDispatchStore); ok && store.ManagesVectorDispatch() {
			return call(ctx)
		}
		return domain.DispatchVectorMutation(ctx, false, call)
	}
	var err error
	switch {
	case ic.MutateVectors != nil:
		err = ic.MutateVectors(ctx, upsert)
	case ic.VectorRevision != "":
		return errors.New("persist_stage: job vector guard is unavailable")
	default:
		err = upsert(ctx)
	}
	if err != nil {
		return fmt.Errorf("persist_stage: upsert to default namespace: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if tracing.RedactIdentifiers(ctx) || ic.Tenant != "" {
		slog.DebugContext(ctx, "document vectors persisted", "doc_type", docType, "chunks", len(ic.Chunks))
	} else {
		slog.DebugContext(ctx, "document vectors persisted", "document_id", ic.DocumentID, "doc_type", docType, "chunks", len(ic.Chunks))
	}
	if s.visibilityTimeout <= 0 {
		ic.observeIndex(domain.VisibilityDisabled)
		return nil
	}
	var target domain.Chunk
	embedded := 0
	for _, chunk := range ic.Chunks {
		if len(chunk.Embedding) > 0 {
			target = chunk
			embedded++
		}
	}
	if !s.lsnVisibility {
		probe = s.sampleProbe(ic, target, min(embedded, 10))
	}
	if embedded == 0 || probe == nil {
		ic.observeIndex(domain.VisibilityUnknown)
		return nil
	}
	return s.waitForVisibility(ctx, ic, target.Embedding, probe)
}

func (ic *IngestContext) observeIndex(result domain.IndexVisibility) {
	now := time.Now().UTC()
	ic.IndexObservation = domain.IndexObservation{Visibility: result, ObservedAt: &now}
}

func (s *PersistStage) sampleProbe(ic *IngestContext, target domain.Chunk, topK int) domain.VisibilityProbe {
	store, ok := s.vectorStore.(domain.FilteredVectorStore)
	if !ok {
		return nil
	}
	filter := domain.VectorFilter{DocumentIDs: []string{string(ic.DocumentID)}}
	return func(ctx context.Context, embedding []float32) (domain.IndexVisibility, error) {
		chunks, err := store.QueryFiltered(ctx, embedding, topK, filter)
		if err != nil {
			return "", err
		}
		for _, chunk := range chunks {
			revision, _ := chunk.Chunk.Metadata[domain.VectorRevisionKey].(string)
			attempt, _ := chunk.Chunk.Metadata[domain.VectorAttemptKey].(string)
			if chunk.Chunk.ID == target.ID &&
				revision == ic.VectorRevision &&
				attempt == ic.VectorAttempt &&
				chunk.Chunk.VectorIncarnation == target.VectorIncarnation &&
				(target.RevisionID == "" || chunk.Chunk.RevisionID == target.RevisionID) {
				return domain.VisibilitySampleSeen, nil
			}
		}
		return "", nil
	}
}

func (s *PersistStage) waitForVisibility(ctx context.Context, ic *IngestContext, embedding []float32, probe domain.VisibilityProbe) error {
	start := time.Now()
	waitCtx, cancel := context.WithTimeout(ctx, s.visibilityTimeout)
	defer cancel()
	if stopping := ic.Stopping; stopping != nil {
		go func() {
			select {
			case <-stopping:
				cancel()
			case <-waitCtx.Done():
			}
		}()
	}
	backoff := 200 * time.Millisecond
	var probeErr error
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if waitCtx.Err() != nil || visibilityStopped(ic.Stopping) {
			break
		}
		result, err := probe(waitCtx, embedding)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if visibilityStopped(ic.Stopping) || (s.lsnVisibility && waitCtx.Err() != nil) {
			break
		}
		if err == nil && result != "" {
			ic.observeIndex(result)
			label := string(result)
			if result == domain.VisibilitySampleSeen {
				label = "visible"
			}
			metrics.FromContext(ctx).IndexVisibility.WithLabelValues(label).Inc()
			return nil
		}
		if waitCtx.Err() != nil {
			break
		}
		probeErr = err
		timer := time.NewTimer(backoff)
		select {
		case <-waitCtx.Done():
			timer.Stop()
		case <-timer.C:
		}
		backoff = min(2*backoff, 2*time.Second)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ic.observeIndex(domain.VisibilityTimeout)
	metrics.FromContext(ctx).IndexVisibility.WithLabelValues("timeout").Inc()
	var attrs []any
	if !tracing.RedactIdentifiers(ctx) && ic.Tenant == "" {
		attrs = append(attrs, "document_id", ic.DocumentID)
	}
	attrs = append(attrs, "waited_ms", time.Since(start).Milliseconds())
	if probeErr != nil {
		attrs = append(attrs, "error", tracing.ErrorForTelemetry(ctx, probeErr))
	}
	slog.WarnContext(ctx, "document vectors not yet searchable", attrs...)
	return nil
}

func visibilityStopped(stopping <-chan struct{}) bool {
	select {
	case <-stopping:
		return true
	default:
		return false
	}
}
