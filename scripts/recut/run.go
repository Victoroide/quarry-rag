package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/aws/smithy-go"
)

const (
	documentPage = 100
	// reportTimeout limits the counts that end a report.
	reportTimeout = time.Minute
	// finishTimeout limits the work on the documents of a group after a signal or the time limit of the run.
	finishTimeout = 5 * time.Minute
	// otherModel is the similarity of two vectors of one text below which two models made them.
	otherModel = 0.5
	// rowNumbersDenied is the reason of a table that a login with rights on single columns cannot cut.
	rowNumbersDenied = "the login needs SELECT and UPDATE (table_rows) on documents, and SELECT and INSERT (table_row_first, table_row_last) on chunks"
)

// corpus is the part of the PostgreSQL store that the command uses.
type corpus interface {
	RecutDocumentIDs(ctx context.Context, collection *string, outdated bool, after string, limit int) ([]string, error)
	CountUnfinishedDocuments(ctx context.Context, collection *string) (int, error)
	LoadStoredDocument(ctx context.Context, id string) (*pgstore.StoredDocument, error)
	StoredVectors(ctx context.Context, id domain.DocumentID, positions []int) (map[string][]float32, error)
	ExchangeChunks(ctx context.Context, doc *pgstore.StoredDocument, name string, chunks []domain.Chunk) (bool, error)
	MarkCurrent(ctx context.Context, doc *pgstore.StoredDocument) (bool, error)
	WritersOpen(ctx context.Context) error
	VectorRows(ctx context.Context) (live, dead int64, err error)
}

var errCallLimit = errors.New("the limit of embedding calls is reached")

// errNameChange ends a run that was not asked to change names. Otherwise a shell without
// EMBEDDING_CONTEXT would take the names out of the vectors of every document.
var errNameChange = errors.New("the name that its vectors hold would change, and -context is not set")

// errStop ends a run at a limit. The report names the limit and where to go on.
type errStop string

func (e errStop) Error() string { return string(e) }

// meteredEmbedder counts the requests of a run and sends none above the limit.
type meteredEmbedder struct {
	provider domain.EmbeddingProvider
	limit    int64
	calls    atomic.Int64
}

func (m *meteredEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	if m.calls.Add(1) > m.limit {
		m.calls.Add(-1)
		return nil, errCallLimit
	}
	return m.provider.Embed(ctx, text)
}

type recutter struct {
	corpus corpus
	// hosted is the corpus when the vectors are in Pinecone, and nil otherwise.
	hosted *hostedStore
	cut    pipeline.Stage
	// embed and meter are nil when the run may not call the provider.
	embed pipeline.Stage
	meter *meteredEmbedder
	// compareModel asks for a comparison of the model with a stored vector before the first other request.
	compareModel bool
	modelFits    bool
	opts         options
	report       report
	// group holds the documents that have their vectors and are exchanged together, and last the ID read last.
	group []*hostedCut
	last  string
}

// cutCounts are the numbers that a document adds to the report once it is exchanged.
type cutCounts struct {
	before, after, reused int
	tokens                int64
	textOutdated          bool
	nameChanged           bool
}

func (r *report) add(c cutCounts) {
	r.Cut++
	if c.textOutdated {
		r.TextOutdated++
	}
	if c.nameChanged {
		r.NamesChanged++
	}
	r.ChunksBefore += c.before
	r.ChunksAfter += c.after
	r.Reused += c.reused
	r.EstimatedTokens += c.tokens
}

func (r *recutter) run(ctx context.Context) error {
	r.report.NextAfter, r.last = r.opts.After, r.opts.After
	work, done := r.workContext(ctx)
	defer done()
	err := r.documents(ctx, work)
	// The embeddings of a group are paid for, so it is exchanged whatever ended the loop.
	if groupErr := r.exchangeGroup(work); groupErr != nil {
		err = groupErr
	}
	if r.meter != nil {
		r.report.EmbeddingCalls = r.meter.calls.Load()
	}
	var stop errStop
	switch {
	case errors.As(err, &stop):
		r.report.Stopped, err = string(stop), nil
	case errors.Is(err, domain.ErrWritersFrozen):
		r.report.Stopped, err = stoppedFrozen, nil
	case errors.Is(err, errNameChange):
		r.report.Stopped = stoppedName
	case err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded):
		r.report.Stopped, err = stoppedTime, nil
	case err != nil && ctx.Err() != nil:
		r.report.Stopped = stoppedSignal
	case err != nil:
		r.report.Stopped = stoppedError
	default:
		r.report.NextAfter = ""
	}
	// The counts below only inform, so a run that used up its time still reports them.
	statsCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reportTimeout)
	defer cancel()
	var statsErr error
	if r.report.NotCompleted, statsErr = r.corpus.CountUnfinishedDocuments(statsCtx, r.opts.Collection); statsErr != nil {
		err = errors.Join(err, statsErr)
	}
	if r.report.LiveVectors, r.report.ReplacedVectors, statsErr = r.corpus.VectorRows(statsCtx); statsErr != nil {
		err = errors.Join(err, statsErr)
	}
	r.report.finish(r.opts)
	r.report.rebuildAdvice(domain.VectorTable(r.report.Generation))
	return err
}

// workContext lets a group of documents in Pinecone finish after a signal or the time limit of the run.
func (r *recutter) workContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if r.hosted == nil {
		return ctx, func() {}
	}
	work, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() {
		if pause(work, finishTimeout) == nil {
			cancel()
		}
	})
	return work, func() { stop(); cancel() }
}

// documents reads one document after the other until ctx ends. work covers the requests to the index.
func (r *recutter) documents(ctx, work context.Context) error {
	for {
		limit := min(documentPage, r.opts.MaxDocuments-r.report.Scanned)
		// At the limit, one more document tells whether the run reached the end.
		ids, err := r.corpus.RecutDocumentIDs(ctx, r.opts.Collection, r.opts.Outdated, r.last, max(limit, 1))
		if err != nil {
			return err
		}
		if limit == 0 && len(ids) > 0 {
			return errStop(stoppedDocuments)
		}
		for _, id := range ids {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if documentErr := r.document(ctx, work, id); documentErr != nil {
				return fmt.Errorf("document %s: %w", id, documentErr)
			}
			r.report.Scanned++
			r.last = id
			if len(r.group) == 0 {
				r.report.NextAfter = id
			} else if r.groupIsFull() {
				if groupErr := r.exchangeGroup(work); groupErr != nil {
					return groupErr
				}
			}
		}
		if len(ids) < max(limit, 1) {
			return nil
		}
	}
}

func (r *recutter) document(ctx, work context.Context, id string) error {
	doc, err := r.corpus.LoadStoredDocument(ctx, id)
	if err != nil {
		return err
	}
	if doc == nil {
		r.report.Changed++
		return nil
	}
	if r.hosted != nil && r.hosted.loaded.Busy {
		// Another command has the document, so an exchange would be refused after its embeddings are paid.
		r.report.Busy++
		return nil
	}
	if doc.UnknownType {
		return r.keep(ctx, id, "only a later release knows this file type; cut the document with that release", nil)
	}
	ic := pipeline.NewIngestContext(doc.ID, doc.Text, nil)
	ic.FileName, ic.FileType, ic.LayoutSections = doc.FileName, doc.FileType, doc.Sections
	if err = r.cut.Run(ctx, ic); err != nil {
		if errors.Is(err, domain.ErrPermanent) && !errors.Is(err, embeddinginput.ErrInputLimit) {
			return r.keep(ctx, id, "the text cannot be cut with these settings", err)
		}
		return r.failed(ctx, ic, err)
	}
	if r.hosted != nil && r.hosted.loaded.Unfinished {
		if r.opts.Apply {
			done, finishErr := r.hosted.finish(work)
			if finishErr != nil {
				return finishErr
			}
			if !done {
				r.report.Changed++
				return nil
			}
		}
		r.report.Finished++
	}
	if doc.RowNumbersDenied && slices.ContainsFunc(ic.Chunks, func(chunk domain.Chunk) bool { return chunk.TableRows != nil }) {
		return r.keep(ctx, id, rowNumbersDenied, nil)
	}
	nameChanged := doc.EmbeddedName != ic.EmbeddedName
	if !nameChanged && doc.SameCut(ic.Chunks) {
		return r.equal(ctx, doc)
	}
	if nameChanged && r.opts.Apply && r.opts.Context == "" {
		return errNameChange
	}
	var version string
	if r.hosted != nil {
		if r.hosted.loaded.Form == pgstore.BareVectors {
			r.report.Untagged++
			r.report.UntaggedDocuments = append(r.report.UntaggedDocuments, id)
			return nil
		}
		var reason string
		if version, reason, err = r.hosted.label(ctx, ic); err != nil {
			return err
		} else if reason != "" {
			return r.keep(ctx, id, reason, nil)
		}
	}
	missing, err := r.reuseVectors(ctx, doc, ic)
	if err != nil {
		return err
	}
	counts := cutCounts{before: len(doc.Chunks), after: len(ic.Chunks), reused: len(ic.Chunks) - len(missing), textOutdated: doc.TextOutdated, nameChanged: nameChanged}
	for _, i := range missing {
		counts.tokens += int64(chunker.EstimateTokens(domain.EmbeddingInput(ic.EmbeddedName, ic.Chunks[i].Text)))
	}
	if !r.opts.Apply {
		r.report.EmbeddingCalls += r.neededCalls(missing)
		r.modelFits = r.modelFits || len(missing) > 0
		r.report.add(counts)
		return nil
	}
	if err = r.embedMissing(ctx, doc, ic, missing); err != nil {
		return r.failed(ctx, ic, err)
	}
	if r.hosted != nil {
		r.group = append(r.group, &hostedCut{doc: r.hosted.loaded, version: version, chunks: ic.Chunks, counts: counts})
		return nil
	}
	exchanged, err := r.corpus.ExchangeChunks(ctx, doc, ic.EmbeddedName, ic.Chunks)
	if err != nil {
		return r.failed(ctx, ic, err)
	}
	if !exchanged {
		r.report.Changed++
		return nil
	}
	r.report.add(counts)
	return nil
}

func (r *recutter) groupIsFull() bool {
	chunks := 0
	for _, cut := range r.group {
		chunks += len(cut.chunks)
	}
	return len(r.group) >= groupDocuments || chunks >= groupChunks
}

// exchangeGroup exchanges the waiting documents and counts them in the order of their IDs. The next run continues
// after the last document before the first error.
func (r *recutter) exchangeGroup(ctx context.Context) error {
	group := r.group
	r.group = nil
	if len(group) == 0 {
		return nil
	}
	if err := r.hosted.exchangeAll(ctx, group); err != nil {
		return err
	}
	var first error
	hidden := 0
	for _, cut := range group {
		id := string(cut.doc.ID)
		if cut.left {
			r.report.Unfinished++
		}
		switch {
		case errors.Is(cut.err, errNotShown):
			hidden++
			r.report.notShown++
			_ = r.keep(ctx, id, "the index did not show its new vectors within INDEX_VISIBILITY_TIMEOUT", cut.err)
		case errors.Is(cut.err, pcstore.ErrTooManyVectors):
			_ = r.keep(ctx, id, tooManyChunks, cut.err)
		case cut.err != nil:
			if first == nil {
				first = fmt.Errorf("document %s: %w", id, cut.err)
			}
		case cut.changed:
			r.report.Changed++
		default:
			r.report.add(cut.counts)
		}
		if first == nil {
			r.report.NextAfter = id
		}
	}
	switch {
	case first != nil:
		return first
	case hidden == len(group):
		// Every further document would cost its embeddings and end in the same way.
		return errStop(stoppedIndex)
	}
	r.report.NextAfter = r.last
	return nil
}

// equal counts a document that already has the right chunks. One that is listed as
// outdated only because of the splitting gets the current number.
func (r *recutter) equal(ctx context.Context, doc *pgstore.StoredDocument) error {
	switch {
	case doc.TextOutdated:
		r.report.TextOutdated++
	case doc.Outdated:
		if r.opts.Apply {
			marked, err := r.corpus.MarkCurrent(ctx, doc)
			if err != nil {
				return err
			}
			if !marked {
				r.report.Changed++
				return nil
			}
		}
		r.report.Renumbered++
	}
	r.report.Equal++
	return nil
}

// reuseVectors gives each chunk whose text the document already has its stored
// vector, and returns the positions of the others. A vector depends only on the
// model, the text and the name that it holds, so another name reuses none.
// Without -apply it reads no vector.
func (r *recutter) reuseVectors(ctx context.Context, doc *pgstore.StoredDocument, cut *pipeline.IngestContext) (missing []int, err error) {
	chunks := cut.Chunks
	stored := make(map[string]int, len(doc.Chunks))
	if doc.EmbeddedName == cut.EmbeddedName {
		for _, ch := range doc.Chunks {
			stored[ch.Text] = ch.Index
		}
	}
	var positions []int
	for _, ch := range chunks {
		if position, ok := stored[ch.Text]; ok {
			positions = append(positions, position)
		}
	}
	var vectors map[string][]float32
	if r.opts.Apply && len(positions) > 0 {
		if vectors, err = r.corpus.StoredVectors(ctx, doc.ID, positions); err != nil {
			return nil, err
		}
	}
	for i := range chunks {
		_, known := stored[chunks[i].Text]
		if r.opts.Apply {
			chunks[i].Embedding, known = vectors[chunks[i].Text]
		}
		if !known {
			missing = append(missing, i)
		}
	}
	return missing, nil
}

// embedMissing embeds the chunks without a vector. It asks for the limit and for a
// freeze before the first request, because a request costs money and its result
// would be lost.
func (r *recutter) embedMissing(ctx context.Context, doc *pgstore.StoredDocument, cut *pipeline.IngestContext, missing []int) error {
	if len(missing) > 0 {
		if needed := r.neededCalls(missing); needed > int64(r.opts.MaxEmbedCalls)-r.calls() {
			if r.calls() == 0 {
				return fmt.Errorf("it alone needs %d embedding calls, more than -max-embed-calls allows", needed)
			}
			return errStop(stoppedCalls)
		}
	}
	if err := r.corpus.WritersOpen(ctx); err != nil || len(missing) == 0 {
		return err
	}
	if err := r.checkModel(ctx, doc); err != nil {
		return err
	}
	ic := pipeline.NewIngestContext(doc.ID, "", nil)
	ic.EmbeddedName = cut.EmbeddedName
	for _, i := range missing {
		ic.Chunks = append(ic.Chunks, cut.Chunks[i])
	}
	if err := r.embed.Run(ctx, ic); err != nil {
		if errors.Is(err, errCallLimit) {
			return errStop(stoppedCalls)
		}
		return err
	}
	for k, i := range missing {
		cut.Chunks[i].Embedding = ic.Chunks[k].Embedding
	}
	return nil
}

// neededCalls returns the requests for the missing chunks, and for the comparison of the model if it is still to come.
func (r *recutter) neededCalls(missing []int) int64 {
	needed := int64(len(missing))
	if needed > 0 && r.compareModel && !r.modelFits {
		needed++
	}
	return needed
}

// checkModel embeds a stored chunk again before the first other request of a run. A server compares its model at the
// start, but this command can have other settings, and a document with vectors of two models is not found any more.
func (r *recutter) checkModel(ctx context.Context, doc *pgstore.StoredDocument) error {
	if !r.compareModel || r.modelFits || len(doc.Chunks) == 0 {
		return nil
	}
	// A hosted index can have lost a vector, so the first one that is there is compared.
	candidates := doc.Chunks[:min(len(doc.Chunks), pcstore.FetchBatchSize)]
	positions := make([]int, len(candidates))
	for i, chunk := range candidates {
		positions[i] = chunk.Index
	}
	stored, err := r.corpus.StoredVectors(ctx, doc.ID, positions)
	if err != nil {
		return err
	}
	found := slices.IndexFunc(candidates, func(chunk domain.Chunk) bool { return len(stored[chunk.Text]) > 0 })
	if found < 0 {
		return nil
	}
	sample := candidates[found]
	ic := pipeline.NewIngestContext(doc.ID, "", nil)
	ic.Chunks, ic.EmbeddedName = []domain.Chunk{sample}, doc.EmbeddedName
	if err = r.embed.Run(ctx, ic); err != nil {
		if errors.Is(err, errCallLimit) {
			return errStop(stoppedCalls)
		}
		return fmt.Errorf("compare the embedding model with a stored vector: %w", err)
	}
	similarity, usable := domain.CosineSimilarity(ic.Chunks[0].Embedding, stored[sample.Text])
	if usable && similarity < otherModel {
		return fmt.Errorf("another embedding model wrote the stored vectors: a stored text has a similarity of %.2f to its own vector; run the command with the settings of the servers", similarity)
	}
	r.modelFits = usable
	return nil
}

func (r *recutter) calls() int64 {
	if r.meter == nil {
		return 0
	}
	return r.meter.calls.Load()
}

// failed lists a document that no repetition can cut, and returns every other error.
func (r *recutter) failed(ctx context.Context, ic *pipeline.IngestContext, err error) error {
	var reason string
	switch {
	case errors.Is(err, pipeline.ErrNoChunks):
		reason = "the stored text gives no chunk"
	case errors.Is(err, embeddinginput.ErrInputLimit), errors.Is(err, domain.ErrEmbeddingModelLimit):
		reason = "a chunk exceeds the limit of the embedding model"
		if ic.EmbeddedName != "" {
			reason = "a chunk and the name of the document exceed the limit of the embedding model; lower CHUNK_TOKEN_SIZE"
		}
	case errors.Is(err, domain.ErrEmbeddingInputRefused):
		reason = "the embedding provider refuses the text of a chunk"
	case r.modelFits && validationFailure(err):
		reason = "the embedding provider refuses the text of a chunk"
	default:
		return err
	}
	return r.keep(ctx, string(ic.DocumentID), reason, err)
}

// keep lists a document that keeps its earlier chunks and lets the run go on.
func (r *recutter) keep(ctx context.Context, id, reason string, cause error) error {
	slog.WarnContext(ctx, "document keeps its chunks", "document_id", id, "error", cause)
	r.report.Failed = append(r.report.Failed, failedDocument{ID: id, Reason: reason})
	return nil
}

// validationFailure reports the answer of Bedrock to a text that is too long. It also answers a wrong model name in
// this way, so it only speaks about the text when the model has embedded another one before.
func validationFailure(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "ValidationException"
}
