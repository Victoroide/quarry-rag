package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/aws/smithy-go"
)

const (
	documentPage = 100
	// reportTimeout limits the counts that end a report.
	reportTimeout = time.Minute
	// otherModel is the similarity of two vectors of one text below which two models made them.
	otherModel = 0.5
)

// corpus is the part of the PostgreSQL store that the command uses.
type corpus interface {
	RecutDocumentIDs(ctx context.Context, collection *string, outdated bool, after string, limit int) ([]string, error)
	CountUnfinishedDocuments(ctx context.Context, collection *string) (int, error)
	LoadStoredDocument(ctx context.Context, id string) (*pgstore.StoredDocument, error)
	StoredVectors(ctx context.Context, id domain.DocumentID, positions []int) (map[string][]float32, error)
	ExchangeChunks(ctx context.Context, doc *pgstore.StoredDocument, chunks []domain.Chunk) (bool, error)
	MarkCurrent(ctx context.Context, doc *pgstore.StoredDocument) (bool, error)
	WritersOpen(ctx context.Context) error
	VectorRows(ctx context.Context) (live, dead int64, err error)
}

var errCallLimit = errors.New("the limit of embedding calls is reached")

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
	cut    pipeline.Stage
	// embed and meter are nil when the run may not call the provider.
	embed pipeline.Stage
	meter *meteredEmbedder
	// compareModel asks for a comparison of the model with a stored vector before the first other request.
	compareModel bool
	modelFits    bool
	opts         options
	report       report
}

func (r *recutter) run(ctx context.Context) error {
	r.report.NextAfter = r.opts.After
	err := r.documents(ctx)
	if r.meter != nil {
		r.report.EmbeddingCalls = r.meter.calls.Load()
	}
	var stop errStop
	switch {
	case errors.As(err, &stop):
		r.report.Stopped, err = string(stop), nil
	case errors.Is(err, domain.ErrWritersFrozen):
		r.report.Stopped, err = stoppedFrozen, nil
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

func (r *recutter) documents(ctx context.Context) error {
	for {
		limit := min(documentPage, r.opts.MaxDocuments-r.report.Scanned)
		// At the limit, one more document tells whether the run reached the end.
		ids, err := r.corpus.RecutDocumentIDs(ctx, r.opts.Collection, r.opts.Outdated, r.report.NextAfter, max(limit, 1))
		if err != nil {
			return err
		}
		if limit == 0 && len(ids) > 0 {
			return errStop(stoppedDocuments)
		}
		for _, id := range ids {
			if documentErr := r.document(ctx, id); documentErr != nil {
				return fmt.Errorf("document %s: %w", id, documentErr)
			}
			r.report.Scanned++
			r.report.NextAfter = id
		}
		if len(ids) < max(limit, 1) {
			return nil
		}
	}
}

func (r *recutter) document(ctx context.Context, id string) error {
	doc, err := r.corpus.LoadStoredDocument(ctx, id)
	if err != nil {
		return err
	}
	if doc == nil {
		r.report.Changed++
		return nil
	}
	if doc.UnknownType {
		return r.keep(ctx, id, "only a later release knows this file type; cut the document with that release", nil)
	}
	ic := pipeline.NewIngestContext(doc.ID, doc.Text, nil)
	ic.FileType, ic.LayoutSections = doc.FileType, doc.Sections
	if err = r.cut.Run(ctx, ic); err != nil {
		if errors.Is(err, domain.ErrPermanent) && !errors.Is(err, embeddinginput.ErrInputLimit) {
			return r.keep(ctx, id, "the text cannot be cut with these settings", err)
		}
		return r.failed(ctx, id, err)
	}
	if doc.SameCut(ic.Chunks) {
		return r.equal(ctx, doc)
	}
	missing, err := r.reuseVectors(ctx, doc, ic.Chunks)
	if err != nil {
		return err
	}
	if r.opts.Apply {
		exchanged, exchangeErr := r.exchange(ctx, doc, ic.Chunks, missing)
		if exchangeErr != nil {
			return r.failed(ctx, id, exchangeErr)
		}
		if !exchanged {
			r.report.Changed++
			return nil
		}
	} else {
		r.report.EmbeddingCalls += r.neededCalls(missing)
		r.modelFits = r.modelFits || len(missing) > 0
	}
	r.report.Cut++
	if doc.TextOutdated {
		r.report.TextOutdated++
	}
	r.report.ChunksBefore += len(doc.Chunks)
	r.report.ChunksAfter += len(ic.Chunks)
	r.report.Reused += len(ic.Chunks) - len(missing)
	for _, i := range missing {
		r.report.EstimatedTokens += int64(ic.Chunks[i].TokenCount)
	}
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
// model and the text. Without -apply it reads no vector.
func (r *recutter) reuseVectors(ctx context.Context, doc *pgstore.StoredDocument, chunks []domain.Chunk) (missing []int, err error) {
	stored := make(map[string]int, len(doc.Chunks))
	for _, ch := range doc.Chunks {
		stored[ch.Text] = ch.Index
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

// exchange embeds the missing chunks and replaces those of the document. It asks
// for the limit and for a freeze before the first request, because a request
// costs money and its result would be lost.
func (r *recutter) exchange(ctx context.Context, doc *pgstore.StoredDocument, chunks []domain.Chunk, missing []int) (bool, error) {
	if len(missing) > 0 {
		if needed := r.neededCalls(missing); needed > int64(r.opts.MaxEmbedCalls)-r.calls() {
			if r.calls() == 0 {
				return false, fmt.Errorf("it alone needs %d embedding calls, more than -max-embed-calls allows", needed)
			}
			return false, errStop(stoppedCalls)
		}
	}
	if err := r.corpus.WritersOpen(ctx); err != nil {
		return false, err
	}
	if len(missing) > 0 {
		if err := r.checkModel(ctx, doc); err != nil {
			return false, err
		}
		ic := pipeline.NewIngestContext(doc.ID, "", nil)
		for _, i := range missing {
			ic.Chunks = append(ic.Chunks, chunks[i])
		}
		if err := r.embed.Run(ctx, ic); err != nil {
			if errors.Is(err, errCallLimit) {
				return false, errStop(stoppedCalls)
			}
			return false, err
		}
		for k, i := range missing {
			chunks[i].Embedding = ic.Chunks[k].Embedding
		}
	}
	return r.corpus.ExchangeChunks(ctx, doc, chunks)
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
	sample := doc.Chunks[0]
	stored, err := r.corpus.StoredVectors(ctx, doc.ID, []int{sample.Index})
	if err != nil {
		return err
	}
	ic := pipeline.NewIngestContext(doc.ID, "", nil)
	ic.Chunks = []domain.Chunk{sample}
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
func (r *recutter) failed(ctx context.Context, id string, err error) error {
	var reason string
	switch {
	case errors.Is(err, pipeline.ErrNoChunks):
		reason = "the stored text gives no chunk"
	case errors.Is(err, embeddinginput.ErrInputLimit), errors.Is(err, domain.ErrEmbeddingModelLimit):
		reason = "a chunk exceeds the limit of the embedding model"
	case errors.Is(err, domain.ErrEmbeddingInputRefused):
		reason = "the embedding provider refuses the text of a chunk"
	case r.modelFits && validationFailure(err):
		reason = "the embedding provider refuses the text of a chunk"
	default:
		return err
	}
	return r.keep(ctx, id, reason, err)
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
