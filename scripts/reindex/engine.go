package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
)

// corpus reads the completed documents that PostgreSQL holds authoritatively.
type corpus interface {
	DocumentRevisions(ctx context.Context, after string, limit int) ([]pgstore.DocumentRevision, error)
	HasDocumentsAfter(ctx context.Context, after string) (bool, error)
	LoadDocumentSnapshotBounded(ctx context.Context, id string, maxChunks int, maxBytes int64) (*pgstore.DocumentSnapshot, error)
}

// ledger records durable per-document progress for one target generation.
type ledger interface {
	GenerationCheckpoints(ctx context.Context, generation string, documentIDs []string) (map[string]pgstore.Checkpoint, error)
	BeginGenerationDocument(ctx context.Context, generation, documentID string, chunkIDs []string) ([]string, error)
	CompleteGenerationDocument(ctx context.Context, generation, documentID, revision, incarnation string, chunkIDs []string, copied, embedded int) error
	OrphanedGenerationDocuments(ctx context.Context, generation string, limit int) ([]pgstore.Checkpoint, error)
	HasOrphanedGenerationDocuments(ctx context.Context, generation string) (bool, error)
	CountMissingGenerationDocuments(ctx context.Context, generation string) (int, error)
	ReopenGenerationDocuments(ctx context.Context, generation string, documentIDs []string) (int, error)
	ForgetGenerationDocument(ctx context.Context, generation, documentID string) error
}

// vectorReader reads a vector store without changing it.
type vectorReader interface {
	Fetch(ctx context.Context, ids []string) (map[string]domain.Chunk, error)
	ListIDs(ctx context.Context, token string, limit int) (ids []string, next string, err error)
	QueryFiltered(ctx context.Context, embedding []float32, topK int, filter domain.VectorFilter) ([]domain.ScoredChunk, error)
}

// vectorTarget is a staged vector store.
type vectorTarget interface {
	vectorReader
	Upsert(ctx context.Context, namespace string, chunks []domain.Chunk) error
	DeleteIDs(ctx context.Context, ids []string) error
}

// recordChecker is implemented by a target that limits the size of a record. It
// applies the limits of the write itself to a chunk whose vector has the given
// number of dimensions, so that the check needs no vector.
type recordChecker interface {
	CheckRecord(c domain.Chunk, dimensions int) error
}

// errOversized marks a document with a record that the target cannot store.
var errOversized = errors.New("the target cannot store a record of the document")

// decideCopy reports whether stored vectors may be reused. Reuse needs a proven
// source profile in the same embedding space; equal dimensions never suffice. The
// text settings do not matter, because a vector is copied only for the same
// document, position and text.
func decideCopy(source *domain.EmbeddingProfile, target domain.EmbeddingProfile) (reuse bool, reason string) {
	switch {
	case source == nil:
		return false, "the source profile is unknown; attest it or re-embed"
	case !source.SameEmbeddingSpace(target):
		return false, "the embedding profiles differ; vectors are recomputed from the stored chunks"
	}
	return true, ""
}

// targetVectorsReusable reports whether the vectors in the target itself are
// proven to come from profile. A vector record does not name its model, so the
// proof is the generation: it owns the physical target alone, records one
// profile for good, and was either verified as a whole before it became active
// or attested by the operator. A target that was never active can hold foreign
// vectors.
func targetVectorsReusable(row *pgstore.Generation, profile domain.EmbeddingProfile) bool {
	return row != nil && row.EverActive && row.Profile.Hash() == profile.Hash()
}

// deleteBatch bounds the keys of one deletion request on every store.
const deleteBatch = 1000

type stageReport struct {
	Generation     string   `json:"generation"`
	Scanned        int      `json:"scanned_documents"`
	Skipped        int      `json:"current_documents"`
	Staged         int      `json:"staged_documents"`
	Vanished       int      `json:"vanished_documents"`
	Inconsistent   []string `json:"inconsistent_documents"`
	Unsupported    []string `json:"unsupported_documents"`
	Oversized      []string `json:"oversized_documents"`
	Pruned         int      `json:"pruned_documents"`
	PrunedKeys     int      `json:"pruned_keys"`
	ScannedKeys    int      `json:"scanned_target_keys"`
	Chunks         int      `json:"staged_chunks"`
	Copied         int      `json:"copied_chunks"`
	Embedded       int      `json:"embedded_chunks"`
	Bytes          int64    `json:"staged_bytes"`
	Complete       bool     `json:"complete"`
	Missing        int      `json:"missing_documents,omitempty"`
	NextStep       string   `json:"next_step,omitempty"`
	Stopped        string   `json:"stopped,omitempty"`
	NextAfter      string   `json:"next_after,omitempty"`
	NextPruneAfter string   `json:"next_prune_after,omitempty"`
	loadedChunks   int
	loadedBytes    int64
	// frozen is true when the writers were frozen for this generation before the run.
	frozen bool
}

// errStop ends a run cleanly at a bound without staging a partial document.
type errStop string

func (e errStop) Error() string { return string(e) }

// stager copies or computes the vectors of completed documents into a target,
// recording a durable checkpoint for every document.
type stager struct {
	corpus     corpus
	ledger     ledger
	target     vectorTarget
	generation string
	profile    domain.EmbeddingProfile
	opts       options
	fence      *pgstore.GenerationFence
	retired    *pgstore.Client
	// frozen is true when the writers are frozen for this generation, so that no
	// document can arrive or change while the run reads the corpus.
	frozen bool
	// taggedTarget is true when the target stores revision-qualified hosted
	// vector IDs: manifest keys with revision_id metadata, or tagged keys.
	taggedTarget bool
	// copyFromTagged is the same property of the store that copyFrom reads.
	copyFromTagged bool
	// copyFrom serves reusable vectors; nil forces every vector to be computed
	// unless the target already holds it.
	copyFrom vectorReader
	// reuseTarget permits reuse of the vectors that the target itself holds.
	reuseTarget bool
	embed       domain.EmbeddingProvider
	calls       int
}

func validVector(v []float32, dimensions int) error {
	if len(v) != dimensions {
		return fmt.Errorf("vector has %d dimensions, want %d", len(v), dimensions)
	}
	nonzero := false
	for _, x := range v {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return errors.New("vector holds a non-finite value")
		}
		nonzero = nonzero || x != 0
	}
	if !nonzero {
		return errors.New("a cosine vector must be nonzero")
	}
	return nil
}

func (s *stager) run(ctx context.Context) (stageReport, error) {
	rep := stageReport{Generation: s.generation, Inconsistent: []string{}, Unsupported: []string{}, Oversized: []string{}, NextAfter: s.opts.After, NextPruneAfter: s.opts.PruneAfter, frozen: s.frozen}
	for rep.Scanned < s.opts.MaxDocuments {
		limit := min(s.opts.Page, s.opts.MaxDocuments-rep.Scanned)
		page, err := s.corpus.DocumentRevisions(ctx, rep.NextAfter, limit)
		if err != nil {
			return rep, err
		}
		ids := make([]string, len(page))
		for i, rev := range page {
			ids[i] = rev.ID
		}
		prior, err := s.ledger.GenerationCheckpoints(ctx, s.generation, ids)
		if err != nil {
			return rep, err
		}
		for _, rev := range page {
			rep.Scanned++
			cp := prior[rev.ID]
			listed := rep.listed()
			switch {
			case rev.DeclaredChunks != rev.Chunks:
				rep.Inconsistent = append(rep.Inconsistent, rev.ID)
			case taggedRefusal(s.taggedTarget, rev) != "":
				rep.Unsupported = append(rep.Unsupported, rev.ID)
			case cp.Complete && cp.SourceRevision == rev.Revision && cp.Incarnation == rev.Incarnation:
				rep.Skipped++
			default:
				if stageErr := s.stageDocument(ctx, rev, cp.ChunkIDs, &rep); stageErr != nil {
					stageErr = stopStage(&rep, fmt.Errorf("document %s: %w", rev.ID, stageErr))
					return rep, stageErr
				}
			}
			if cp.Complete && rep.listed() > listed {
				// The checkpoint of an earlier run is not current for a document that
				// this run lists, and a continued run must still count the document.
				if _, reopenErr := s.ledger.ReopenGenerationDocuments(ctx, s.generation, []string{rev.ID}); reopenErr != nil {
					return rep, reopenErr
				}
			}
			rep.NextAfter = rev.ID
		}
		if len(page) < limit {
			break
		}
	}
	if rep.Scanned == s.opts.MaxDocuments {
		more, err := s.corpus.HasDocumentsAfter(ctx, rep.NextAfter)
		if err != nil {
			return rep, err
		}
		if more {
			rep.Stopped = "document limit"
			return rep, nil
		}
	}
	if err := s.prune(ctx, &rep); err != nil {
		err = stopStage(&rep, err)
		return rep, err
	}
	if s.retired != nil {
		if err := s.pruneRetired(ctx, &rep); err != nil {
			err = stopStage(&rep, err)
			return rep, err
		}
	}
	// The lists above name the documents of this run only, and a run continued
	// with -after never sees the documents before its cursor, nor those that
	// arrived or changed while it ran. The ledger holds what the generation has.
	missing, err := s.ledger.CountMissingGenerationDocuments(ctx, s.generation)
	if err != nil {
		return rep, fmt.Errorf("count the documents without a current checkpoint: %w", err)
	}
	rep.NextAfter = ""
	rep.Missing = missing
	rep.NextStep = rep.nextStep()
	rep.Complete = missing == 0 && rep.listed() == 0
	return rep, nil
}

// listed counts the documents that the run could not stage.
func (r *stageReport) listed() int {
	return len(r.Inconsistent) + len(r.Unsupported) + len(r.Oversized)
}

// nextStep names what brings the missing documents into the generation. A
// document that the run lists stays missing until it is changed, and a service
// that accepts documents can always add one behind the cursor.
func (r *stageReport) nextStep() string {
	const again = "run the command again without -after: it stages the missing documents or lists those it cannot stage"
	switch {
	case r.Missing == 0:
		return ""
	case r.listed() > 0:
		return "repair, split or delete the documents that this report lists, then run the command again without -after"
	case !r.frozen:
		return "freeze the writers for this generation, then " + again
	}
	return again
}

func stopStage(rep *stageReport, err error) error {
	var stop errStop
	if errors.As(err, &stop) {
		rep.Stopped = string(stop)
		return nil
	}
	return err
}

// stageDocument writes the vectors of one document. recorded holds the target
// keys that the ledger has for it. The limits are checked before any vector is
// computed, so a document that does not fit costs no embedding call. A document
// with a record that the target refuses is listed and skipped.
func (s *stager) stageDocument(ctx context.Context, rev pgstore.DocumentRevision, recorded []string, rep *stageReport) error {
	snap, err := s.corpus.LoadDocumentSnapshotBounded(ctx, rev.ID, s.opts.MaxChunks-rep.loadedChunks, s.opts.MaxBytes-rep.loadedBytes)
	if errors.Is(err, pgstore.ErrSnapshotLimit) {
		// A skipped document is loaded as well, so it uses up the bounds too.
		if rep.loadedChunks == 0 {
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
	rep.loadedChunks += len(snap.Chunks)
	rep.loadedBytes += snap.TextBytes
	if snap.DeclaredChunks != len(snap.Chunks) {
		rep.Inconsistent = append(rep.Inconsistent, rev.ID)
		return nil
	}
	if taggedRefusal(s.taggedTarget, snap.DocumentRevision) != "" {
		rep.Unsupported = append(rep.Unsupported, rev.ID)
		return nil
	}
	ids := make([]string, len(snap.Chunks))
	for i, c := range snap.Chunks {
		ids[i], err = vectorKey(s.taggedTarget, snap.DocumentRevision, c)
		if err != nil {
			return err
		}
	}
	if len(ids)+len(staleKeys(recorded, ids)) > s.opts.MaxChunks-rep.Chunks-rep.PrunedKeys {
		if rep.Staged == 0 {
			return errors.New("document and its stale keys alone exceed -max-chunks")
		}
		return errStop("chunk or byte limit")
	}
	chunks, copied, embedded, err := s.vectors(ctx, snap)
	if errors.Is(err, errOversized) {
		// The document gets no current checkpoint, so the generation cannot be verified.
		slog.WarnContext(ctx, "document skipped", "document_id", snap.ID, "error", err)
		rep.Oversized = append(rep.Oversized, rev.ID)
		return nil
	}
	if err != nil {
		return err
	}
	recorded, err = s.ledger.BeginGenerationDocument(ctx, s.generation, rev.ID, ids)
	if err != nil {
		return err
	}
	stale := staleKeys(recorded, ids)
	for start := 0; start < len(chunks); start += s.opts.Batch {
		if err = s.write(ctx, func() error {
			return s.target.Upsert(ctx, "", chunks[start:min(start+s.opts.Batch, len(chunks))])
		}); err != nil {
			gone, checkErr := s.goneAfterRefusal(ctx, rev.ID, err)
			if gone {
				// The keys written so far stay in the ledger, and pruning removes them.
				rep.Vanished++
				return nil
			}
			return errors.Join(fmt.Errorf("write vectors: %w", err), checkErr)
		}
	}
	if deleteErr := s.deleteKeys(ctx, stale); deleteErr != nil {
		return deleteErr
	}
	if completeErr := s.ledger.CompleteGenerationDocument(ctx, s.generation, rev.ID, snap.Revision, snap.Incarnation, ids, copied, embedded); completeErr != nil {
		return completeErr
	}
	rep.Staged++
	rep.Chunks += len(ids)
	rep.Bytes += snap.TextBytes
	rep.PrunedKeys += len(stale)
	rep.Copied += copied
	rep.Embedded += embedded
	return nil
}

// staleKeys returns the recorded keys that are not among the current ones.
func staleKeys(recorded, current []string) []string {
	keep := make(map[string]bool, len(current))
	for _, id := range current {
		keep[id] = true
	}
	var stale []string
	for _, id := range recorded {
		if !keep[id] {
			stale = append(stale, id)
		}
	}
	return stale
}

// goneAfterRefusal reports whether the target refused a write because its
// document is no longer an eligible source, or because another document has its
// ID now. A write with an unknown result never counts as refused.
func (s *stager) goneAfterRefusal(ctx context.Context, documentID string, writeErr error) (bool, error) {
	if errors.Is(writeErr, pgstore.ErrVectorDocumentGone) {
		return true, nil
	}
	if !errors.Is(writeErr, pgstore.ErrTargetWriteRefused) {
		return false, nil
	}
	// A bound of zero reads no chunk text of a document that still exists.
	snap, err := s.corpus.LoadDocumentSnapshotBounded(ctx, documentID, 0, 0)
	if errors.Is(err, pgstore.ErrSnapshotLimit) {
		return false, nil
	}
	return err == nil && snap == nil, err
}

func (s *stager) write(ctx context.Context, write func() error) error {
	if s.fence == nil {
		return write()
	}
	return s.fence.Write(ctx, write)
}

func (s *stager) deleteKeys(ctx context.Context, ids []string) error {
	for start := 0; start < len(ids); start += deleteBatch {
		if err := s.write(ctx, func() error {
			return s.target.DeleteIDs(ctx, ids[start:min(start+deleteBatch, len(ids))])
		}); err != nil {
			return fmt.Errorf("remove stale vectors: %w", err)
		}
	}
	return nil
}

// vectors returns the document's chunks with target vectors. A vector of the
// source, or else of the target itself, is reused only when it is valid, belongs
// to the same chunk text and its profile is proven identical to the target's;
// everything else is computed from the stored text within the embedding call
// budget. A stored vector already holds the line of its sheet; a computed one gets it from the
// chunk with the sheet and the titles, which is in the same document.
func (s *stager) vectors(ctx context.Context, snap *pgstore.DocumentSnapshot) (chunks []domain.Chunk, copied, embedded int, err error) {
	chunks = make([]domain.Chunk, len(snap.Chunks))
	var reusable map[string]domain.Chunk
	var sourceKeys []string
	if s.copyFrom != nil {
		sourceKeys = make([]string, len(snap.Chunks))
		for i, c := range snap.Chunks {
			sourceKeys[i], err = vectorKey(s.copyFromTagged, snap.DocumentRevision, c)
			if err != nil {
				return nil, 0, 0, err
			}
		}
		reusable = make(map[string]domain.Chunk, len(sourceKeys))
		for start := 0; start < len(sourceKeys); start += 100 {
			part, fetchErr := s.copyFrom.Fetch(ctx, sourceKeys[start:min(start+100, len(sourceKeys))])
			if hardSourceError(ctx, fetchErr) {
				return nil, 0, 0, fmt.Errorf("read source vectors: %w", fetchErr)
			}
			for id, c := range part {
				reusable[id] = c
			}
		}
	}
	var missing []int
	for i, c := range snap.Chunks {
		c.Metadata = chunkMetadata(s.taggedTarget, snap, c)
		// A target record names the document incarnation it was written for, so
		// that retrieval can discard a record that outlived its document.
		c.VectorIncarnation = snap.Incarnation
		if s.taggedTarget && snap.ActiveRevisionID != "" {
			c.RevisionID = snap.ActiveRevisionID
			c.VectorID = domain.FormatRevisionVectorID(domain.DocumentID(snap.ID), snap.ActiveRevisionID, c.Index)
		}
		chunks[i] = c
		sourceKey := string(c.ID)
		if s.copyFrom != nil {
			sourceKey = sourceKeys[i]
		}
		src, ok := reusable[sourceKey]
		identityMatches := sourceIdentityMatches(s.copyFromTagged, snap, c, src, ok)
		if identityMatches {
			copyLayoutMetadata(chunks[i].Metadata, src.Metadata)
		}
		if identityMatches && validVector(src.Embedding, s.profile.Dimensions) == nil {
			chunks[i].Embedding = src.Embedding
			copied++
			continue
		}
		missing = append(missing, i)
	}
	if s.reuseTarget && len(missing) > 0 {
		if missing, err = s.reuseTargetVectors(ctx, snap, chunks, missing); err != nil {
			return nil, 0, 0, err
		}
		copied = len(chunks) - len(missing)
	}
	if len(missing) == 0 {
		return chunks, copied, 0, nil
	}
	if s.embed == nil || s.calls+len(missing) > s.opts.MaxEmbedCalls {
		return nil, 0, 0, errStop("embedding call budget")
	}
	if checkErr := s.checkRecords(chunks); checkErr != nil {
		return nil, 0, 0, checkErr
	}
	// A document that the run does not finish is staged again from its first chunk.
	inputs := make([]embedInput, len(missing))
	for k, i := range missing {
		inputs[k] = embedInput{documentID: snap.ID, chunkID: chunks[i].ID, name: snap.EmbeddedName, text: chunks[i].Text}
	}
	vectors, err := embedInputs(ctx, s.embed, s.profile.Dimensions, inputs, s.opts.MaxEmbedCalls, &s.calls)
	if err != nil {
		return nil, 0, 0, err
	}
	stored := make([]bool, len(chunks))
	for i := range stored {
		stored[i] = true
	}
	for k, i := range missing {
		chunks[i].Embedding, stored[i] = vectors[k], false
	}
	if mixErr := domain.MixSheetLines(chunks, stored); mixErr != nil {
		return nil, 0, 0, mixErr
	}
	return chunks, copied, len(missing), nil
}

// embedInput is the stored text of a chunk that needs a vector, and the name that the vectors
// of its document hold. lineKey is that of a sampleChunk.
type embedInput struct {
	documentID string
	chunkID    domain.ChunkID
	name, text string
	lineKey    string
}

// embedInputs returns the vector of every input or an error, and errStop when the
// inputs left no longer fit into limit. The provider can limit the rate: each
// refused request is added to calls like any other, and one request at a time
// finds out whether a wait was long enough.
func embedInputs(ctx context.Context, embed domain.EmbeddingProvider, dimensions int, inputs []embedInput, limit int, calls *int) ([][]float32, error) {
	vectors := make([][]float32, 0, len(inputs))
	for idle := 0; len(vectors) < len(inputs); {
		in, left := inputs[len(vectors)], len(inputs)-len(vectors)
		vector, err := embed.Embed(ctx, domain.EmbeddingInput(in.name, in.text))
		*calls++
		if err != nil {
			err = fmt.Errorf("embed chunk %s: %w", in.chunkID, err)
			wait, ok := domain.ThrottleWait(ctx, err, idle)
			if !ok {
				return nil, err
			}
			if *calls+left > limit {
				return nil, errStop("embedding call budget")
			}
			slog.WarnContext(ctx, "embedding provider limits the rate", "document_id", in.documentID, "wait_ms", float64(wait)/float64(time.Millisecond), "chunks_left", left)
			if sleepErr := sleep(ctx, wait); sleepErr != nil {
				return nil, sleepErr
			}
			idle++
			continue
		}
		if invalid := validVector(vector, dimensions); invalid != nil {
			return nil, fmt.Errorf("embed chunk %s: %w", in.chunkID, invalid)
		}
		vectors, idle = append(vectors, vector), 0
	}
	return vectors, nil
}

// checkRecords finds a record that the target refuses before any vector is paid
// for. It runs on the records as they will be written: labels, layout and tags
// are final, and a vector that was copied or reused is already in place. A target
// without a size limit accepts every record.
func (s *stager) checkRecords(chunks []domain.Chunk) error {
	checker, ok := s.target.(recordChecker)
	if !ok {
		return nil
	}
	for _, c := range chunks {
		if err := checker.CheckRecord(c, s.profile.Dimensions); err != nil {
			return fmt.Errorf("%w: %w", errOversized, err)
		}
	}
	return nil
}

// reuseTargetVectors fills in the missing chunks whose vector the target already
// holds and returns the others. Only the vector is taken: labels and layout come
// from PostgreSQL, so a record that differs there is repaired by the write.
func (s *stager) reuseTargetVectors(ctx context.Context, snap *pgstore.DocumentSnapshot, chunks []domain.Chunk, missing []int) ([]int, error) {
	keys := make([]string, len(missing))
	for k, i := range missing {
		key, err := vectorKey(s.taggedTarget, snap.DocumentRevision, snap.Chunks[i])
		if err != nil {
			return nil, err
		}
		keys[k] = key
	}
	held, err := fetchAll(ctx, s.target, keys)
	if err != nil {
		return nil, fmt.Errorf("read the target's own vectors: %w", err)
	}
	var left []int
	for k, i := range missing {
		record, ok := held[keys[k]]
		if !sourceIdentityMatches(s.taggedTarget, snap, snap.Chunks[i], record, ok) || validVector(record.Embedding, s.profile.Dimensions) != nil {
			left = append(left, i)
			continue
		}
		chunks[i].Embedding = record.Embedding
	}
	return left, nil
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

func hardSourceError(ctx context.Context, err error) bool {
	// A record the client refuses by size is readable, so it is not treated as
	// unavailable source data.
	return err != nil && (ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, pgstore.ErrGenerationDrift) ||
		errors.Is(err, pcstore.ErrFetchRecordTooLarge))
}

// chunkMetadata derives the stored labels from PostgreSQL, the authority for
// document type and collection, and from the chunk text.
func chunkMetadata(tagged bool, snap *pgstore.DocumentSnapshot, c domain.Chunk) map[string]any {
	kind, quality := chunker.Classify(c.Text)
	md := map[string]any{"doc_type": snap.DocType, "kind": string(kind), "quality": string(quality)}
	if snap.Collection != "" {
		md["collection"] = snap.Collection
	}
	if snap.TenantID != "" {
		md[domain.VectorTenantKey] = snap.TenantID
	}
	copyLayoutMetadata(md, c.Metadata)
	if tagged && isTagged(snap.DocumentRevision) {
		md[domain.VectorRevisionKey] = snap.Incarnation
		md[domain.VectorAttemptKey] = snap.VectorAttempt
	}
	return md
}

func copyLayoutMetadata(dst, src map[string]any) {
	domain.CopyValidLayoutProvenance(dst, src)
}

// prune removes target keys of documents that are no longer eligible sources.
func (s *stager) prune(ctx context.Context, rep *stageReport) error {
	for {
		remaining := s.opts.MaxDocuments - rep.Scanned - rep.Pruned
		if remaining == 0 {
			more, err := s.ledger.HasOrphanedGenerationDocuments(ctx, s.generation)
			if err != nil || !more {
				return err
			}
			return errStop("orphan document limit")
		}
		orphans, err := s.ledger.OrphanedGenerationDocuments(ctx, s.generation, min(s.opts.Page, remaining))
		if err != nil {
			return err
		}
		if len(orphans) == 0 {
			return nil
		}
		for _, o := range orphans {
			if len(o.ChunkIDs) > s.opts.MaxChunks-rep.Chunks-rep.PrunedKeys {
				return errStop("orphan key limit")
			}
			if deleteErr := s.deleteKeys(ctx, o.ChunkIDs); deleteErr != nil {
				return deleteErr
			}
			if forgetErr := s.ledger.ForgetGenerationDocument(ctx, s.generation, o.DocumentID); forgetErr != nil {
				return forgetErr
			}
			rep.Pruned++
			rep.PrunedKeys += len(o.ChunkIDs)
		}
	}
}

func (s *stager) pruneRetired(ctx context.Context, rep *stageReport) error {
	for {
		limit := min(deleteBatch, s.opts.MaxChunks-rep.ScannedKeys)
		if limit == 0 {
			return errStop("target key scan limit")
		}
		keys, next, err := s.target.ListIDs(ctx, rep.NextPruneAfter, limit)
		if err != nil {
			return fmt.Errorf("list retired target keys: %w", err)
		}
		var untagged []string
		var tagged []pgstore.TaggedVectorKey
		for _, key := range keys {
			if s.taggedTarget {
				if doc, rev, att, chunk, ok := pcstore.ParseTaggedVectorID(key); ok {
					tagged = append(tagged, pgstore.TaggedVectorKey{
						Key:        key,
						DocumentID: doc,
						Revision:   rev,
						Attempt:    att,
						ChunkID:    chunk,
					})
					continue
				}
			}
			untagged = append(untagged, key)
		}
		var extra []string
		if len(untagged) > 0 {
			uExtra, uErr := s.retired.UnexpectedChunkKeys(ctx, untagged, s.taggedTarget)
			if uErr != nil {
				return uErr
			}
			extra = append(extra, uExtra...)
		}
		if len(tagged) > 0 {
			tExtra, tErr := s.retired.UnexpectedTaggedKeys(ctx, tagged)
			if tErr != nil {
				return tErr
			}
			extra = append(extra, tExtra...)
		}
		if deleteErr := s.deleteKeys(ctx, extra); deleteErr != nil {
			return deleteErr
		}
		rep.PrunedKeys += len(extra)
		rep.ScannedKeys += len(keys)
		rep.NextPruneAfter = next
		if next == "" {
			return nil
		}
	}
}
