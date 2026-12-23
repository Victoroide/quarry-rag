package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
)

// maxNamed bounds the documents and chunks that a report names.
const maxNamed = 20

// checkReport is the result of comparing the active index with PostgreSQL.
type checkReport struct {
	Action     string `json:"action"`
	Generation string `json:"generation"`
	Store      string `json:"store"`
	Target     string `json:"target"`
	Host       string `json:"host,omitempty"`
	// After is the cursor of the run. The report says nothing about the
	// documents up to it.
	After    string `json:"after,omitempty"`
	Scanned  int    `json:"scanned_documents"`
	Chunks   int    `json:"checked_chunks"`
	Missing  int    `json:"missing_vectors"`
	Unusable int    `json:"unusable_vectors"`
	// Affected counts the documents with a missing or unusable vector.
	Affected    int      `json:"affected_documents"`
	AffectedIDs []string `json:"affected_document_ids"`
	// Unchecked counts the documents whose expected keys could not be
	// determined, so nothing is known about their vectors.
	Unchecked    int      `json:"unchecked_documents"`
	UncheckedIDs []string `json:"unchecked_document_ids"`
	Vanished     int      `json:"vanished_documents"`
	// Complete is true when the run reached the last completed document.
	Complete  bool   `json:"complete"`
	Stopped   string `json:"stopped,omitempty"`
	NextAfter string `json:"next_after,omitempty"`
	bytes     int64
}

// outcome returns nil only when every scanned document has usable vectors and
// no document is left to scan after the cursor of the run.
func (r checkReport) outcome() error {
	var out []error
	if r.Affected > 0 {
		out = append(out, fmt.Errorf("%d completed documents have missing or unusable vectors in the active index", r.Affected))
	}
	if r.Unchecked > 0 {
		out = append(out, fmt.Errorf("%d completed documents could not be checked", r.Unchecked))
	}
	if r.Stopped != "" {
		out = append(out, fmt.Errorf("the check is not complete, because it stopped at the %s; continue with -after %s", r.Stopped, r.NextAfter))
	}
	return errors.Join(out...)
}

func (r *checkReport) uncheck(id string) {
	r.Unchecked++
	if len(r.UncheckedIDs) < maxNamed {
		r.UncheckedIDs = append(r.UncheckedIDs, id)
	}
}

// activeChecker compares completed documents with the index that serves them.
// It has no ledger and no writer, so it cannot change anything.
type activeChecker struct {
	corpus corpus
	active vectorReader
	// tagged is the key property of the store that active reads.
	tagged     bool
	dimensions int
	opts       options
}

func (c *activeChecker) run(ctx context.Context, rep *checkReport) error {
	rep.After, rep.NextAfter = c.opts.After, c.opts.After
	for rep.Scanned < c.opts.MaxDocuments {
		limit := min(c.opts.Page, c.opts.MaxDocuments-rep.Scanned)
		page, err := c.corpus.DocumentRevisions(ctx, rep.NextAfter, limit)
		if err != nil {
			return err
		}
		for _, rev := range page {
			err = c.document(ctx, rev.ID, rep)
			var stop errStop
			if errors.As(err, &stop) {
				rep.Stopped = string(stop)
				return nil
			}
			if err != nil {
				return fmt.Errorf("document %s: %w", rev.ID, err)
			}
			rep.Scanned++
			rep.NextAfter = rev.ID
		}
		if len(page) < limit {
			break
		}
	}
	if rep.Scanned == c.opts.MaxDocuments {
		more, err := c.corpus.HasDocumentsAfter(ctx, rep.NextAfter)
		if err != nil {
			return err
		}
		if more {
			rep.Stopped = "document limit"
			return nil
		}
	}
	rep.NextAfter = ""
	rep.Complete = true
	return nil
}

// document checks one document. It counts a vector as missing only if the
// document did not change while its vectors were read.
func (c *activeChecker) document(ctx context.Context, id string, rep *checkReport) error {
	snap, err := c.corpus.LoadDocumentSnapshotBounded(ctx, id, c.opts.MaxChunks-rep.Chunks, c.opts.MaxBytes-rep.bytes)
	if errors.Is(err, pgstore.ErrSnapshotLimit) {
		if rep.Chunks == 0 {
			return fmt.Errorf("document alone exceeds -max-chunks or -max-bytes: %w", err)
		}
		return errStop("chunk or byte limit")
	}
	if err != nil {
		return err
	}
	if snap == nil {
		rep.Vanished++
		return nil
	}
	if snap.DeclaredChunks != len(snap.Chunks) || taggedRefusal(c.tagged, snap.DocumentRevision) != "" {
		rep.uncheck(id)
		return nil
	}
	missing, unusable, err := c.compare(ctx, snap)
	if err != nil {
		return err
	}
	if missing+unusable > 0 {
		again, loadErr := c.corpus.LoadDocumentSnapshotBounded(ctx, id, len(snap.Chunks), snap.TextBytes)
		if errors.Is(loadErr, pgstore.ErrSnapshotLimit) {
			// The document has grown since the first read.
			rep.uncheck(id)
			return nil
		}
		if loadErr != nil {
			return loadErr
		}
		if again == nil {
			rep.Vanished++
			return nil
		}
		if again.Revision != snap.Revision {
			rep.uncheck(id)
			return nil
		}
		rep.Affected++
		if len(rep.AffectedIDs) < maxNamed {
			rep.AffectedIDs = append(rep.AffectedIDs, id)
		}
	}
	rep.Chunks += len(snap.Chunks)
	rep.bytes += snap.TextBytes
	rep.Missing += missing
	rep.Unusable += unusable
	return nil
}

// compare counts the chunks without a record and those whose record belongs to
// another state of the document or holds no valid vector. The terms are those
// on which staging copies a vector.
func (c *activeChecker) compare(ctx context.Context, snap *pgstore.DocumentSnapshot) (missing, unusable int, err error) {
	keys := make([]string, len(snap.Chunks))
	for i, chunk := range snap.Chunks {
		if keys[i], err = vectorKey(c.tagged, snap.DocumentRevision, chunk); err != nil {
			return 0, 0, err
		}
	}
	// One batch at a time keeps at most one page of vectors in memory.
	for start := 0; start < len(keys); start += pcstore.FetchBatchSize {
		end := min(start+pcstore.FetchBatchSize, len(keys))
		held, fetchErr := c.active.Fetch(ctx, keys[start:end])
		if fetchErr != nil {
			return 0, 0, fmt.Errorf("read the active index: %w", fetchErr)
		}
		for i := start; i < end; i++ {
			record, ok := held[keys[i]]
			switch {
			case !ok:
				missing++
			case !sourceIdentityMatches(c.tagged, snap, snap.Chunks[i], record, ok) || validVector(record.Embedding, c.dimensions) != nil:
				unusable++
			}
		}
	}
	return missing, unusable, nil
}

// checkActive reports the completed documents whose vectors are missing in the
// active index. It writes nothing, takes no lock and needs no freeze.
func (d deps) checkActive(ctx context.Context, opts options, live liveTarget, out io.Writer) error {
	profile, _, host, err := d.sourceProfile(ctx, live)
	if err != nil {
		return err
	}
	dimensions := d.cfg.EmbeddingDimensions
	if profile != nil {
		dimensions = profile.Dimensions
	}
	active, closeActive, _, err := d.openBound(ctx, targetSpec{Store: live.store, Target: live.target, Generation: live.generation, Dimensions: dimensions}, host)
	if err != nil {
		return fmt.Errorf("open the active index: %w", err)
	}
	defer closeActive()
	c := &activeChecker{corpus: d.pg, active: active, tagged: live.store == "pinecone", dimensions: dimensions, opts: opts}
	rep := checkReport{Action: string(actionCheckActive), Generation: live.generation, Store: live.store, Target: live.target, Host: host, AffectedIDs: []string{}, UncheckedIDs: []string{}}
	runErr := c.run(ctx, &rep)
	outcome := errors.Join(runErr, rep.outcome())
	if encodeErr := json.NewEncoder(out).Encode(rep); encodeErr != nil {
		return errors.Join(outcome, fmt.Errorf("the report of the check could not be written: %w", encodeErr))
	}
	return outcome
}
