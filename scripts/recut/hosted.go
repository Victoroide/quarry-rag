package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/google/uuid"
)

const (
	// groupDocuments and groupChunks limit the documents that are exchanged at the same time. Their new
	// vectors are in the index next to the earlier ones, and a killed run loses their embeddings.
	groupDocuments = maxIndexRequests
	groupChunks    = 4000
	// recordTime is added to the time limit of a request, so that the record of an exchange outlasts it.
	recordTime = 30 * time.Second
)

var (
	errDocumentChanged = errors.New("the document changed meanwhile")
	errNotShown        = errors.New("the index did not show the new vectors in time")
)

// hostedStore is the corpus of a deployment whose vectors are in Pinecone.
type hostedStore struct {
	*pgstore.Client
	index    *pcstore.Client
	requests indexRequests
	// watermark takes the confirmation of the index for all writes instead of looking for each vector.
	watermark              bool
	visibleWithin, timeout time.Duration
	dimensions             int
	// loaded is the document that LoadStoredDocument returned last.
	loaded *pgstore.HostedDocument
}

func newHostedStore(cfg *config.Config, pg *pgstore.Client, index *pcstore.Client) *hostedStore {
	return &hostedStore{
		Client: pg, index: index, requests: indexRequests{limit: newRequestLimit(maxIndexRequests), attempts: cfg.PineconeMaxAttempts},
		watermark: cfg.IndexVisibilityMode == "lsn", visibleWithin: cfg.IndexVisibilityTimeout, timeout: cfg.PineconeTimeout, dimensions: cfg.EmbeddingDimensions,
	}
}

func (h *hostedStore) hold() time.Duration { return h.timeout + recordTime }

// LoadStoredDocument also reads which vectors of the index are the current ones.
func (h *hostedStore) LoadStoredDocument(ctx context.Context, id string) (*pgstore.StoredDocument, error) {
	doc, err := h.LoadHostedDocument(ctx, id)
	h.loaded = doc
	if err != nil || doc == nil {
		return nil, err
	}
	// Without the name of the current vectors, nothing tells which others are left over.
	doc.Unfinished = doc.Unfinished && doc.Version != ""
	return doc.StoredDocument, nil
}

// StoredVectors fetches the vectors of the loaded document by their IDs. One that belongs to another text is left out.
func (h *hostedStore) StoredVectors(ctx context.Context, id domain.DocumentID, positions []int) (map[int]domain.Chunk, error) {
	if h.loaded == nil || h.loaded.ID != id {
		return nil, fmt.Errorf("document %s is not loaded", id)
	}
	wanted := make(map[int]bool, len(positions))
	for _, position := range positions {
		wanted[position] = true
	}
	ids, wantedChunks := make([]string, 0, len(positions)), make(map[string]domain.Chunk, len(positions))
	for _, chunk := range h.loaded.Chunks {
		if !wanted[chunk.Index] {
			continue
		}
		key, err := currentVectorID(h.loaded, chunk)
		if err != nil {
			return nil, err
		}
		ids, wantedChunks[key] = append(ids, key), chunk
	}
	vectors := make(map[int]domain.Chunk, len(ids))
	for page := range slices.Chunk(ids, pcstore.FetchBatchSize) {
		var fetched map[string]domain.Chunk
		if err := h.requests.send(ctx, func(ctx context.Context) (err error) {
			fetched, err = h.index.Fetch(ctx, page)
			return err
		}); err != nil {
			return nil, fmt.Errorf("read the vectors of the document: %w", err)
		}
		for key, chunk := range fetched {
			if want, ok := wantedChunks[key]; ok && chunk.Text == want.Text && len(chunk.Embedding) == h.dimensions {
				vectors[want.Index] = chunk
			}
		}
	}
	return vectors, nil
}

// VectorRows has no counterpart: Pinecone gives back the room of a deleted vector by itself.
func (*hostedStore) VectorRows(context.Context) (live, dead int64, err error) { return 0, 0, nil }

func currentVectorID(doc *pgstore.HostedDocument, chunk domain.Chunk) (string, error) {
	switch doc.Form {
	case pgstore.TaggedVectors:
		return pcstore.TaggedVectorID(string(doc.ID), doc.Incarnation, doc.Version, string(chunk.ID))
	case pgstore.ManifestVectors:
		return domain.FormatRevisionVectorID(doc.ID, doc.Version, chunk.Index), nil
	default:
		return string(chunk.ID), nil
	}
}

// hostedCut is a document whose new chunks have their vectors and wait for the exchange.
type hostedCut struct {
	doc     *pgstore.HostedDocument
	version string
	chunks  []domain.Chunk
	counts  cutCounts

	// One of these is set by exchange, or none after a success.
	changed bool
	err     error
	// left is set when vectors that no search uses are still in the index.
	left bool
}

// label gives the new chunks of the loaded document the identity and the metadata that an upload gives them. It
// returns the reason why the document has to keep its chunks, before anything is paid for.
func (h *hostedStore) label(ctx context.Context, ic *pipeline.IngestContext) (version, reason string, err error) {
	doc := h.loaded
	version = uuid.NewString()
	ic.DocType, ic.Collection, ic.Tenant = doc.DocType, doc.Collection, doc.Tenant
	if doc.Form == pgstore.ManifestVectors {
		if doc.Version == "" {
			return "", "its vectors have a manifest; run the command with HOSTED_VECTOR_MANIFEST=true", nil
		}
		ic.RevisionID, ic.ManifestIncarnation = version, doc.Incarnation
	} else {
		if doc.Version == "" {
			return "", "the attempt that wrote its vectors is not known; upload it again under a new ID", nil
		}
		ic.VectorRevision, ic.VectorAttempt = doc.Incarnation, version
	}
	if labelErr := pipeline.LabelVectors(ic); labelErr != nil {
		return "", "", labelErr
	}
	if !h.watermark {
		var shown bool
		askErr := h.requests.send(ctx, func(ctx context.Context) error {
			var callErr error
			shown, callErr = h.index.CanShowAll(ctx, ic.Chunks, len(doc.Chunks))
			return callErr
		})
		if askErr != nil {
			return "", "", askErr
		}
		if !shown {
			return "", tooManyChunks, nil
		}
	}
	return version, h.recordProblem(ic.Chunks), nil
}

// recordProblem names a chunk that the index would refuse, or returns nothing.
func (h *hostedStore) recordProblem(chunks []domain.Chunk) string {
	for _, chunk := range chunks {
		if err := pcstore.CheckRecord(chunk, h.dimensions); err != nil {
			return "a record of the index cannot hold a chunk: " + err.Error()
		}
	}
	return ""
}

var tooManyChunks = fmt.Sprintf("one query of the index can show %d chunks at most, so the command cannot see whether all are there; INDEX_VISIBILITY_MODE=lsn has no such limit", pcstore.MaxVisibleVectors)

// exchangeAll exchanges the documents of a group at the same time. A freeze waits until all of them are done.
func (h *hostedStore) exchangeAll(ctx context.Context, group []*hostedCut) error {
	return h.RunVectorExchange(ctx, func(ctx context.Context) error {
		var work sync.WaitGroup
		for _, cut := range group {
			work.Go(func() { h.exchange(ctx, cut) })
		}
		work.Wait()
		return nil
	})
}

// exchange writes the new vectors next to the current ones, waits until the index shows them, lets PostgreSQL
// change over, and deletes the earlier ones.
func (h *hostedStore) exchange(ctx context.Context, cut *hostedCut) {
	record, err := h.BeginHostedExchange(ctx, cut.doc, cut.version, cut.chunks, h.hold())
	if err != nil || record == nil {
		cut.changed, cut.err = err == nil, err
		return
	}
	var sent sentWrites
	writes := h.tracked(ctx, record, &sent)
	published := false
	probe, err := h.index.UpsertWithVisibility(writes, "", cut.chunks)
	var seen domain.IndexObservation
	if err == nil {
		seen, err = h.awaitVisible(ctx, record, cut.chunks, probe)
	}
	if err == nil {
		published, err = h.PublishHostedExchange(ctx, record, cut.chunks, seen)
	}
	if errors.Is(err, pgstore.ErrExchangeUnconfirmed) {
		// Either set of vectors can be the current one, so both stay. The next run reads which one it is.
		cut.err, cut.left = err, true
		return
	}
	obsolete := cut.doc
	if !published {
		cut.changed, cut.err = err == nil || errors.Is(err, errDocumentChanged), err
		if cut.changed {
			cut.err = nil
		}
		obsolete = &pgstore.HostedDocument{StoredDocument: &pgstore.StoredDocument{ID: cut.doc.ID, Incarnation: cut.doc.Incarnation, Chunks: cut.chunks}, Form: cut.doc.Form, Version: cut.version}
	}
	removed := h.remove(writes, obsolete)
	if err = h.end(ctx, record, removed, sent.unknown); err != nil {
		// The record stays and ends by itself. Another run or an orphan cleanup then finds the document.
		slog.WarnContext(ctx, "vectors that no longer count are still in the index", "document_id", cut.doc.ID, "error", err)
		cut.left = true
	}
}

// end closes the record once nothing is left to remove. After a deletion has begun that is so too, because it removes
// all vectors of the document itself. A record that ended by itself stays, so that the vectors are found again.
func (h *hostedStore) end(ctx context.Context, record *pgstore.HostedExchange, removed error, unknown bool) error {
	if errors.Is(removed, errDocumentChanged) {
		if cleaned, err := h.OthersCleanUp(ctx, record); err != nil {
			return err
		} else if cleaned {
			removed = nil
		}
	}
	if removed != nil {
		return removed
	}
	return h.EndHostedExchange(ctx, record, unknown)
}

// remove deletes the vectors of one cut by their exact IDs.
func (h *hostedStore) remove(writes context.Context, doc *pgstore.HostedDocument) error {
	ids := make([]string, len(doc.Chunks))
	for i, chunk := range doc.Chunks {
		var err error
		if ids[i], err = currentVectorID(doc, chunk); err != nil {
			return err
		}
	}
	return h.index.Delete(writes, "", ids)
}

// renew gives the record the time for one more request. It fails with errDocumentChanged once the record has ended.
func (h *hostedStore) renew(ctx context.Context, record *pgstore.HostedExchange) error {
	open, err := h.RenewHostedExchange(ctx, record)
	if err == nil && !open {
		err = errDocumentChanged
	}
	return err
}

// sentWrites tells what became of the requests that change the index.
type sentWrites struct {
	// unknown is set when a request had no clear answer, so that it can still take effect later.
	unknown bool
	// failed is set when a request failed in all its attempts.
	failed bool
}

// tracked sends each request that changes the index under the record of the exchange.
func (h *hostedStore) tracked(ctx context.Context, record *pgstore.HostedExchange, sent *sentWrites) context.Context {
	return domain.WithVectorDispatch(domain.TrackVectorMutation(ctx), func(_ context.Context, _ bool, call func(context.Context) error) error {
		// The given context has the time limit of one request, but this function repeats it.
		err := h.requests.send(ctx, func(ctx context.Context) error {
			if err := h.renew(ctx, record); err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(ctx, h.timeout)
			defer cancel()
			err := call(ctx)
			sent.unknown = sent.unknown || domain.VectorMutationUncertain(err)
			return err
		})
		sent.failed = sent.failed || err != nil
		return err
	})
}

// awaitVisible returns once a search can find all new vectors. An upload may go on without that, because its document
// was not in the answers before. Here the earlier vectors are deleted afterwards.
func (h *hostedStore) awaitVisible(ctx context.Context, record *pgstore.HostedExchange, chunks []domain.Chunk, probe domain.VisibilityProbe) (domain.IndexObservation, error) {
	deadline := time.Now().Add(h.visibleWithin)
	var lastErr error
	for backoff := 200 * time.Millisecond; ; backoff = min(2*backoff, 2*time.Second) {
		if err := h.renew(ctx, record); err != nil {
			return domain.IndexObservation{}, err
		}
		result, err := h.look(ctx, chunks, probe)
		switch {
		case errors.Is(err, pcstore.ErrTooManyVectors):
			return domain.IndexObservation{}, err
		case result != "":
			now := time.Now().UTC()
			return domain.IndexObservation{Visibility: result, ObservedAt: &now}, nil
		case err != nil:
			lastErr = err
		}
		if time.Now().Add(backoff).After(deadline) {
			return domain.IndexObservation{}, errors.Join(errNotShown, lastErr)
		}
		if pauseErr := pause(ctx, backoff); pauseErr != nil {
			return domain.IndexObservation{}, pauseErr
		}
	}
}

// look asks the index once. An empty result means that it does not show everything yet.
func (h *hostedStore) look(ctx context.Context, chunks []domain.Chunk, probe domain.VisibilityProbe) (result domain.IndexVisibility, err error) {
	if h.watermark && probe == nil {
		return "", errors.New("the index confirmed the writes without a sequence number")
	}
	once := indexRequests{limit: h.requests.limit, attempts: 1} // The caller asks again.
	err = once.send(ctx, func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, h.timeout)
		defer cancel()
		if h.watermark {
			seen, probeErr := probe(ctx, chunks[0].Embedding)
			if seen == domain.VisibilityWritesIndexed {
				result = seen
			}
			return probeErr
		}
		found, countErr := h.index.FindableVectors(ctx, chunks)
		if countErr == nil && found == len(chunks) {
			result = domain.VisibilitySampleSeen
		}
		return countErr
	})
	return result, err
}

// finish removes what an interrupted exchange of the loaded document left in the index. It reports false when another
// command took the document first.
func (h *hostedStore) finish(ctx context.Context) (done bool, err error) {
	doc := h.loaded
	err = h.RunVectorExchange(ctx, func(ctx context.Context) error {
		record, resumeErr := h.ResumeHostedExchange(ctx, doc, h.hold())
		if resumeErr != nil || record == nil {
			done = resumeErr == nil && doc.Form == pgstore.ManifestVectors // The sweeper has them from here on.
			return resumeErr
		}
		var sent sentWrites
		writes := h.tracked(ctx, record, &sent)
		// The search for the vectors is repeated here, and can take as long as the record lasts. A deletion that failed
		// has been repeated already.
		removed := h.requests.repeat(ctx, func(err error) bool { return !sent.failed && pcstore.Retryable(err) }, func() error {
			if renewErr := h.renew(ctx, record); renewErr != nil {
				return renewErr
			}
			deleteErr := h.index.DeleteOtherAttempts(writes, string(doc.ID), doc.Incarnation, doc.Version)
			h.requests.noteThrottle(deleteErr)
			return deleteErr
		})
		endErr := h.end(ctx, record, removed, sent.unknown)
		if endErr != nil && !errors.Is(endErr, errDocumentChanged) {
			return fmt.Errorf("remove the vectors of an interrupted run: %w", endErr)
		}
		done = endErr == nil
		return nil
	})
	return done, err
}
