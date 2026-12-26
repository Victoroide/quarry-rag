package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
)

var errNotVerified = errors.New("the target did not pass verification")

type verifyReport struct {
	Action       string           `json:"action"`
	Generation   string           `json:"generation"`
	ProfileHash  string           `json:"profile_hash"`
	CorpusDigest string           `json:"corpus_digest"`
	Passed       bool             `json:"passed"`
	Recorded     bool             `json:"recorded"`
	Failures     []string         `json:"failures"`
	Expected     expectedCounts   `json:"expected"`
	Coverage     coverageReport   `json:"coverage"`
	Unexpected   unexpectedReport `json:"unexpected"`
	Sample       sampleReport     `json:"sample"`
	Reopened     int              `json:"reopened_documents,omitempty"`
	// damaged lists the documents with missing, invalid or different records.
	damaged []string
}

type expectedCounts struct {
	Documents int `json:"documents"`
	Chunks    int `json:"chunks"`
}

type coverageReport struct {
	KeyCoverage       float64 `json:"key_coverage"`
	ProfileCoverage   float64 `json:"profile_coverage"`
	Missing           int     `json:"missing_keys"`
	BadVectors        int     `json:"invalid_vectors"`
	Mismatched        int     `json:"mismatched_records"`
	DocumentsMissing  int     `json:"documents_without_checkpoint"`
	DocumentsStale    int     `json:"documents_with_stale_checkpoint"`
	Unstable          int     `json:"documents_changed_during_scan"`
	Inconsistent      int     `json:"inconsistent_documents"`
	TaggedVectors     int     `json:"documents_with_tagged_vectors"`
	ManifestedVectors int     `json:"documents_with_manifested_vectors,omitempty"`
	NamedVectors      int     `json:"documents_with_names_in_vectors,omitempty"`
	NotReembedded     int     `json:"documents_without_full_reembedding,omitempty"`
}

// damagedRecords counts the expected records that staging has to write again.
func (c coverageReport) damagedRecords() int { return c.Missing + c.BadVectors + c.Mismatched }

type unexpectedReport struct {
	Checked bool     `json:"listing_checked"`
	Records int      `json:"out_of_scope_records"`
	Sample  []string `json:"sample"`
}

type sampleReport struct {
	Requested     int          `json:"requested"`
	Queries       int          `json:"queries"`
	Skipped       int          `json:"skipped"`
	SkippedChunks []namedChunk `json:"skipped_chunks,omitempty"`
	MeanRecall    float64      `json:"mean_recall"`
	// Conclusive counts the queries whose documents hold more chunks than -top-k.
	// Every index returns the same chunks for the others.
	Conclusive      int      `json:"conclusive_queries"`
	LowestRecall    float64  `json:"lowest_possible_recall"`
	Unproven        bool     `json:"unproven_recall_accepted,omitempty"`
	HitRate         float64  `json:"self_hit_rate"`
	ForbiddenHits   int      `json:"forbidden_hits"`
	OwnerQueries    int      `json:"owner_queries,omitempty"`
	OwnerMisses     int      `json:"owner_queries_without_hits,omitempty"`
	P95Milliseconds float64  `json:"p95_ms"`
	MinRecall       float64  `json:"min_recall"`
	MaxP95          string   `json:"max_p95"`
	TopK            int      `json:"top_k"`
	ScopeDocuments  int      `json:"scope_documents"`
	SourceProfile   string   `json:"source_profile_hash,omitempty"`
	SourceQueryOnly bool     `json:"source_profile_query_only,omitempty"`
	QueryVectors    string   `json:"query_vectors,omitempty"`
	EmbeddingCalls  int      `json:"embedding_calls"`
	ChunkIDs        []string `json:"chunk_ids,omitempty"`
	// advice names the values with which the recall can fail.
	advice string
}

// namedChunk names a sampled chunk together with its document, because a chunk
// key alone does not lead to one.
type namedChunk struct {
	DocumentID string `json:"document_id"`
	ChunkID    string `json:"chunk_id"`
}

// skip counts a sampled chunk that could not be measured and names the first ones.
func (r *sampleReport) skip(c sampleChunk) {
	r.Skipped++
	r.SkippedChunks = nameChunk(r.SkippedChunks, c)
}

func nameChunk(named []namedChunk, c sampleChunk) []namedChunk {
	if len(named) == maxNamed {
		return named
	}
	return append(named, namedChunk{DocumentID: string(c.sourceIdentity.documentID), ChunkID: string(c.sourceIdentity.chunkID)})
}

type scopeDoc struct {
	id, chunkID, revisionID, collection string
	// chunks is the chunk count of the document.
	chunks int
}

type sampleChunk struct {
	id, sourceKey, collection string
	sourceIdentity            sourceChunkIdentity
	textHash                  [sha256.Size]byte
	// name is what the vector holds beside the text.
	name string
	// lineKey is the target key of the chunk whose vector is mixed in, and empty for none.
	lineKey string
}

// verifier compares a staged target with PostgreSQL, the authority, and with the
// current target, using only scoped queries.
type verifier struct {
	corpus          corpus
	ledger          ledger
	target          vectorReader
	source          vectorReader
	generation      string
	profile         domain.EmbeddingProfile
	sourceProfile   domain.EmbeddingProfile
	sourceQueryOnly bool
	// embed computes the target queries when the models differ and no file is given.
	embed domain.EmbeddingProvider
	// taggedTarget is true for a store whose records carry the document
	// incarnation they were written for, so each record must name it, and whose
	// keys are revision-qualified for manifested and tagged documents.
	taggedTarget bool
	// sourceTagged is the key property of the store that source reads.
	sourceTagged bool
	opts         options
	now          func() time.Time
}

func (v *verifier) fail(rep *verifyReport, format string, args ...any) {
	rep.Failures = append(rep.Failures, fmt.Sprintf(format, args...))
}

func (v *verifier) run(ctx context.Context) (verifyReport, error) {
	rep := verifyReport{Action: string(actionVerify), Generation: v.generation, ProfileHash: v.profile.Hash(), Failures: []string{}}
	rep.Sample = sampleReport{Requested: v.opts.SampleSize, MinRecall: v.opts.MinRecall, MaxP95: v.opts.MaxP95.String(), TopK: v.opts.TopK, ScopeDocuments: v.opts.ScopeDocuments, SourceQueryOnly: v.sourceQueryOnly}
	rep.Unexpected.Sample = []string{}
	expected := map[string]scopeDoc{}
	var sample []sampleChunk
	var docs []scopeDoc
	digest := sha256.New()
	var chunkCount, loadedChunks int
	var textBytes int64
	valid, present := 0, 0
	after := ""
scan:
	for rep.Expected.Documents < v.opts.MaxDocuments {
		limit := min(v.opts.Page, v.opts.MaxDocuments-rep.Expected.Documents)
		page, err := v.corpus.DocumentRevisions(ctx, after, limit)
		if err != nil {
			return rep, err
		}
		ids := make([]string, len(page))
		for i, rev := range page {
			ids[i] = rev.ID
		}
		checkpoints, err := v.ledger.GenerationCheckpoints(ctx, v.generation, ids)
		if err != nil {
			return rep, err
		}
		for _, rev := range page {
			after = rev.ID
			rep.Expected.Documents++
			_, _ = fmt.Fprintf(digest, "%s|%s\n", rev.ID, rev.Revision)
			docs = append(docs, scopeDoc{id: rev.ID, collection: rev.Collection, chunks: rev.Chunks})
			if rev.DeclaredChunks != rev.Chunks {
				rep.Coverage.Inconsistent++
				continue
			}
			if !v.taggedTarget && rev.ActiveRevisionID != "" {
				rep.Coverage.ManifestedVectors++
				continue
			}
			if v.taggedTarget && rev.EmbeddedName != "" {
				rep.Coverage.NamedVectors++
				continue
			}
			if taggedRefusal(v.taggedTarget, rev) != "" {
				rep.Coverage.TaggedVectors++
				continue
			}
			cp, seen := checkpoints[rev.ID]
			switch {
			case !seen || !cp.Complete:
				rep.Coverage.DocumentsMissing++
			case cp.SourceRevision != rev.Revision || cp.Incarnation != rev.Incarnation:
				rep.Coverage.DocumentsStale++
			case v.sourceQueryOnly && (cp.Copied != 0 || cp.Embedded != rev.Chunks):
				rep.Coverage.NotReembedded++
			}
			snap, err := v.corpus.LoadDocumentSnapshotBounded(ctx, rev.ID, v.opts.MaxChunks-loadedChunks, v.opts.MaxBytes-textBytes)
			if errors.Is(err, pgstore.ErrSnapshotLimit) {
				v.fail(&rep, "verification exceeds -max-chunks or -max-bytes, so completeness cannot be proven")
				break scan
			}
			if err != nil {
				return rep, err
			}
			if snap == nil {
				rep.Coverage.Unstable++
				continue
			}
			loadedChunks += len(snap.Chunks)
			textBytes += snap.TextBytes
			if snap.Revision != rev.Revision {
				rep.Coverage.Unstable++
				continue
			}
			chunkCount += len(snap.Chunks)
			before := rep.Coverage.damagedRecords()
			p, ok, err := v.compareDocument(ctx, snap, &rep, expected, &sample)
			if err != nil {
				return rep, err
			}
			if rep.Coverage.damagedRecords() > before {
				rep.damaged = append(rep.damaged, snap.ID)
			}
			present += p
			valid += ok
		}
		if len(page) < limit {
			break
		}
	}
	rep.Expected.Chunks = chunkCount
	if rep.Expected.Documents == v.opts.MaxDocuments && len(rep.Failures) == 0 {
		more, err := v.corpus.HasDocumentsAfter(ctx, after)
		if err != nil {
			return rep, err
		}
		if more {
			v.fail(&rep, "verification exceeds -max-documents, so completeness cannot be proven")
		}
	}
	if len(rep.Failures) != 0 {
		return rep, nil
	}
	rep.CorpusDigest = hex.EncodeToString(digest.Sum(nil))
	if chunkCount > 0 {
		rep.Coverage.KeyCoverage = float64(present) / float64(chunkCount)
		rep.Coverage.ProfileCoverage = float64(valid) / float64(chunkCount)
	}
	if err := v.listUnexpected(ctx, expected, &rep); err != nil {
		return rep, err
	}
	if err := v.matchedQueries(ctx, rep.CorpusDigest, sample, docs, expected, &rep); err != nil {
		return rep, err
	}
	v.judge(&rep)
	return rep, nil
}

// compareDocument checks every chunk of a document against the target and
// returns how many keys are present and how many hold a valid, matching record.
func (v *verifier) compareDocument(ctx context.Context, snap *pgstore.DocumentSnapshot, rep *verifyReport, expected map[string]scopeDoc, sample *[]sampleChunk) (present, valid int, err error) {
	ids := make([]string, len(snap.Chunks))
	sourceKeys := make([]string, len(snap.Chunks))
	for i, c := range snap.Chunks {
		targetKey, keyErr := vectorKey(v.taggedTarget, snap.DocumentRevision, c)
		if keyErr != nil {
			return 0, 0, keyErr
		}
		sourceKey, keyErr := vectorKey(v.sourceTagged, snap.DocumentRevision, c)
		if keyErr != nil {
			return 0, 0, keyErr
		}
		var lineKey string
		if line := c.SheetLine; line != nil && line.Chunk >= 0 && line.Chunk < len(snap.Chunks) {
			if lineKey, keyErr = vectorKey(v.taggedTarget, snap.DocumentRevision, snap.Chunks[line.Chunk]); keyErr != nil {
				return 0, 0, keyErr
			}
		}
		ids[i] = targetKey
		sourceKeys[i] = sourceKey
		expected[targetKey] = scopeDoc{id: snap.ID, chunkID: string(c.ID), revisionID: snap.ActiveRevisionID, collection: snap.Collection}
		*sample = append(*sample, sampleChunk{
			id: targetKey, sourceKey: sourceKey, collection: snap.Collection,
			sourceIdentity: newSourceChunkIdentity(snap.DocumentRevision, c),
			textHash:       sha256.Sum256([]byte(c.Text)), name: snap.EmbeddedName, lineKey: lineKey,
		})
	}
	got := make(map[string]domain.Chunk, len(ids))
	for start := 0; start < len(ids); start += pcstore.FetchBatchSize {
		part, fetchErr := v.target.Fetch(ctx, ids[start:min(start+pcstore.FetchBatchSize, len(ids))])
		if fetchErr != nil {
			return 0, 0, fmt.Errorf("read target vectors: %w", fetchErr)
		}
		for id, c := range part {
			got[id] = c
		}
	}
	tagged := v.taggedTarget && isTagged(snap.DocumentRevision)
	type fallbackCheck struct {
		chunkIdx int
		want     layoutLists
		got      layoutLists
	}
	var fallbackChecks []fallbackCheck
	for i, want := range snap.Chunks {
		record, ok := got[ids[i]]
		if !ok {
			rep.Coverage.Missing++
			continue
		}
		present++
		collection, _ := record.Metadata["collection"].(string)
		docType, _ := record.Metadata["doc_type"].(string)
		tenant, _ := record.Metadata[domain.VectorTenantKey].(string)
		revision, _ := record.Metadata[domain.VectorRevisionKey].(string)
		attempt, _ := record.Metadata[domain.VectorAttemptKey].(string)
		switch {
		case validVector(record.Embedding, v.profile.Dimensions) != nil:
			rep.Coverage.BadVectors++
		case record.Index < 0 || record.Index != want.Index || record.DocumentID != want.DocumentID || record.ID != want.ID || record.Text != want.Text ||
			record.TokenCount != want.TokenCount || collection != snap.Collection || docType != snap.DocType ||
			v.taggedTarget && (record.VectorIncarnation != snap.Incarnation || tenant != snap.TenantID || record.RevisionID != snap.ActiveRevisionID) ||
			v.taggedTarget && !domain.MatchesIncarnation(record, snap.Incarnation) ||
			tagged && (revision != snap.Incarnation || attempt != snap.VectorAttempt):
			rep.Coverage.Mismatched++
		default:
			wantLayout, wantErr := extractLayoutLists(want.Metadata)
			gotLayout, gotErr := extractLayoutLists(record.Metadata)
			if wantErr != nil || gotErr != nil {
				rep.Coverage.Mismatched++
				continue
			}
			mismatch, needsFallback := compareCanonicalLayout(wantLayout, gotLayout)
			if mismatch {
				rep.Coverage.Mismatched++
				continue
			}
			if needsFallback {
				fallbackChecks = append(fallbackChecks, fallbackCheck{chunkIdx: i, want: wantLayout, got: gotLayout})
				continue
			}
			valid++
		}
	}
	for start := 0; start < len(fallbackChecks); start += pcstore.FetchBatchSize {
		batch := fallbackChecks[start:min(start+pcstore.FetchBatchSize, len(fallbackChecks))]
		var sourceRecords map[string]domain.Chunk
		if v.source != nil {
			needed := make([]string, len(batch))
			for i, check := range batch {
				needed[i] = sourceKeys[check.chunkIdx]
			}
			var fetchErr error
			sourceRecords, fetchErr = v.source.Fetch(ctx, needed)
			if fetchErr != nil {
				return present, valid, fmt.Errorf("read source layout evidence: %w", fetchErr)
			}
		}
		for _, check := range batch {
			want := snap.Chunks[check.chunkIdx]
			src, ok := sourceRecords[sourceKeys[check.chunkIdx]]
			if !sourceIdentityMatches(v.sourceTagged, snap, want, src, ok) || !layoutFallbackMatches(check.want, check.got, src.Metadata) {
				rep.Coverage.Mismatched++
				continue
			}
			valid++
		}
	}
	return present, valid, nil
}

type layoutLists struct {
	pages    []int
	tableIDs []string
	rowIDs   []string
}

func extractLayoutLists(md map[string]any) (layoutLists, error) {
	lp, err := domain.ExtractLayoutProvenance(md)
	if err != nil {
		return layoutLists{}, err
	}
	return layoutLists{pages: lp.Pages, tableIDs: lp.TableIDs, rowIDs: lp.RowIDs}, nil
}

func compareCanonicalLayout(want, got layoutLists) (mismatch, needsFallback bool) {
	if len(want.pages) > 0 {
		if !slices.Equal(want.pages, got.pages) {
			return true, false
		}
	} else if len(got.pages) > 0 {
		needsFallback = true
	}
	if len(want.tableIDs) > 0 {
		if !slices.Equal(want.tableIDs, got.tableIDs) {
			return true, false
		}
	} else if len(got.tableIDs) > 0 {
		needsFallback = true
	}
	if len(want.rowIDs) > 0 {
		if !slices.Equal(want.rowIDs, got.rowIDs) {
			return true, false
		}
	} else if len(got.rowIDs) > 0 {
		needsFallback = true
	}
	return false, needsFallback
}

func layoutFallbackMatches(want, got layoutLists, srcMD map[string]any) bool {
	if len(want.pages) == 0 && len(got.pages) > 0 {
		srcPages, err := domain.ExtractLayoutPages(srcMD)
		if err != nil || !slices.Equal(srcPages, got.pages) {
			return false
		}
	}
	if len(want.tableIDs) == 0 && len(got.tableIDs) > 0 {
		srcTables, err := domain.ExtractLayoutTableIDs(srcMD)
		if err != nil || !slices.Equal(srcTables, got.tableIDs) {
			return false
		}
	}
	if len(want.rowIDs) == 0 && len(got.rowIDs) > 0 {
		srcRows, err := domain.ExtractLayoutRowIDs(srcMD)
		if err != nil || !slices.Equal(srcRows, got.rowIDs) {
			return false
		}
	}
	return true
}

// listUnexpected enumerates the target's keys; any key outside the expected set is out of scope.
func (v *verifier) listUnexpected(ctx context.Context, expected map[string]scopeDoc, rep *verifyReport) error {
	token := ""
	scanned := 0
	for {
		limit := min(pcstore.MaxListPage, v.opts.MaxChunks-scanned)
		if limit == 0 {
			v.fail(rep, "target key listing exceeds -max-chunks, so completeness cannot be proven")
			return nil
		}
		ids, next, err := v.target.ListIDs(ctx, token, limit)
		if errors.Is(err, pcstore.ErrListingUnsupported) {
			v.fail(rep, "the target cannot list its keys, so out-of-scope records cannot be excluded")
			return nil
		}
		scanned += len(ids)
		if err != nil {
			return fmt.Errorf("list target keys: %w", err)
		}
		for _, id := range ids {
			if _, ok := expected[id]; !ok {
				rep.Unexpected.Records++
				if len(rep.Unexpected.Sample) < 20 {
					rep.Unexpected.Sample = append(rep.Unexpected.Sample, id)
				}
			}
		}
		if next == "" {
			rep.Unexpected.Checked = true
			return nil
		}
		token = next
	}
}

func score(seed, id string) string {
	sum := sha256.Sum256([]byte(seed + "|" + id))
	return hex.EncodeToString(sum[:])
}

// matchedQueries compares scoped rankings for a query independent of the staged records.
func (v *verifier) matchedQueries(ctx context.Context, seed string, chunks []sampleChunk, docs []scopeDoc, expected map[string]scopeDoc, rep *verifyReport) error {
	sorted := slices.Clone(chunks)
	sort.Slice(sorted, func(i, j int) bool { return score(seed, sorted[i].id) < score(seed, sorted[j].id) })
	sorted = sorted[:min(len(sorted), v.opts.SampleSize)]
	if len(sorted) == 0 {
		return nil
	}
	queries, err := v.queryVectors(ctx, sorted, rep)
	if err != nil {
		return err
	}
	byCollection := map[string][]string{}
	chunkCount := make(map[string]int, len(docs))
	for _, d := range docs {
		chunkCount[d.id] = d.chunks
		byCollection[d.collection] = append(byCollection[d.collection], d.id)
	}
	// Recall compares equal chunks across stores even when their physical keys differ.
	var targetBySourceKey map[string]string
	if v.sourceTagged != v.taggedTarget {
		targetBySourceKey = make(map[string]string, len(chunks))
		for _, chunk := range chunks {
			targetBySourceKey[chunk.sourceKey] = chunk.id
		}
	}
	var latencies []time.Duration
	var recallSum, lowestSum float64
	sets := collectionSets(docs)
	hits := 0
	for _, c := range sorted {
		q, ok := queries[c.id]
		if !ok || q.TextHash != hex.EncodeToString(c.textHash[:]) ||
			validVector(q.Source, v.sourceProfile.Dimensions) != nil || validVector(q.Target, v.profile.Dimensions) != nil {
			rep.Sample.skip(c)
			continue
		}
		allow := scopeFor(c, byCollection[c.collection], v.opts.ScopeDocuments)
		filter := domain.VectorFilter{DocumentIDs: allow, Collection: c.collection}
		// A scoped query is the only kind this tool sends: an unrestricted one is never a validation shortcut.
		if filter.DocumentIDs == nil || filter.MatchesNothing() {
			return errors.New("refusing an unscoped verification query")
		}
		start := v.now()
		targetHits, err := v.target.QueryFiltered(ctx, q.Target, v.opts.TopK, filter)
		elapsed := v.now().Sub(start)
		if err != nil {
			return fmt.Errorf("query the target: %w", err)
		}
		sourceHits, err := v.source.QueryFiltered(ctx, q.Source, v.opts.TopK, filter)
		if err != nil {
			return fmt.Errorf("query the current target: %w", err)
		}
		allowed := map[string]struct{}{}
		inScope := 0
		for _, id := range allow {
			allowed[id] = struct{}{}
			inScope += chunkCount[id]
		}
		expectedHit := func(chunk domain.Chunk, key string) bool {
			hitCollection, _ := chunk.Metadata["collection"].(string)
			want, ok := expected[key]
			if !ok {
				return false
			}
			_, inScope := allowed[want.id]
			if !inScope || want.id != string(chunk.DocumentID) || want.collection != hitCollection ||
				want.chunkID != string(chunk.ID) || (v.taggedTarget && want.revisionID != chunk.RevisionID) {
				return false
			}
			return true
		}
		inTarget := map[string]struct{}{}
		for _, h := range targetHits {
			key := hitKey(h.Chunk)
			if !expectedHit(h.Chunk, key) {
				rep.Sample.ForbiddenHits++
				continue
			}
			inTarget[key] = struct{}{}
		}
		baseline := make(map[string]struct{}, len(sourceHits))
		for _, h := range sourceHits {
			key := hitKey(h.Chunk)
			if targetBySourceKey != nil {
				key = targetBySourceKey[key]
			}
			if expectedHit(h.Chunk, key) {
				baseline[key] = struct{}{}
			}
		}
		if len(baseline) == 0 {
			rep.Sample.skip(c)
			continue
		}
		rep.Sample.Queries++
		if inScope > v.opts.TopK {
			rep.Sample.Conclusive++
		}
		lowestSum += lowestRecall(len(baseline), inScope, v.opts.TopK)
		sets[c.collection].weight++
		latencies = append(latencies, elapsed)
		if v.taggedTarget && c.sourceIdentity.tenantID != "" {
			rep.Sample.OwnerQueries++
			found, ownerErr := v.ownerFinds(ctx, c, q.Target)
			if ownerErr != nil {
				return fmt.Errorf("query the target as the owner of document %s: %w", c.sourceIdentity.documentID, ownerErr)
			}
			if !found {
				rep.Sample.OwnerMisses++
			}
		}
		if _, ok := inTarget[c.id]; ok {
			hits++
		}
		overlap := 0
		for id := range baseline {
			if _, ok := inTarget[id]; ok {
				overlap++
			}
		}
		recallSum += float64(overlap) / float64(len(baseline))
	}
	if rep.Sample.Queries > 0 {
		rep.Sample.MeanRecall = recallSum / float64(rep.Sample.Queries)
		rep.Sample.LowestRecall = lowestSum / float64(rep.Sample.Queries)
		if rep.Sample.LowestRecall >= v.opts.MinRecall {
			rep.Sample.advice = recallAdvice(sets, v.opts)
		}
		rep.Sample.HitRate = float64(hits) / float64(rep.Sample.Queries)
		slices.Sort(latencies)
		p95 := latencies[int(math.Ceil(0.95*float64(len(latencies))))-1]
		rep.Sample.P95Milliseconds = float64(p95) / float64(time.Millisecond)
	}
	return nil
}

// ownerFinds reports whether a caller who may read only the sampled chunk's
// document finds it. The query carries the tenant and the incarnation that a
// hosted store filters on in grants mode, which the matched queries leave out.
// Any chunk of the document is enough, so an approximate ranking cannot fail it.
func (v *verifier) ownerFinds(ctx context.Context, c sampleChunk, query []float32) (bool, error) {
	id := string(c.sourceIdentity.documentID)
	hits, err := v.target.QueryFiltered(ctx, query, v.opts.TopK, domain.VectorFilter{
		DocumentIDs: []string{id}, Collection: c.collection,
		Authorized: &domain.AuthorizedScope{
			TenantID: c.sourceIdentity.tenantID, Incarnations: map[string]string{id: c.sourceIdentity.incarnation},
		},
	})
	return len(hits) > 0, err
}

func hitKey(c domain.Chunk) string {
	if c.VectorID != "" {
		return c.VectorID
	}
	return string(c.ID)
}

func fetchAll(ctx context.Context, r vectorReader, ids []string) (map[string]domain.Chunk, error) {
	out := make(map[string]domain.Chunk, len(ids))
	for start := 0; start < len(ids); start += pcstore.FetchBatchSize {
		part, err := r.Fetch(ctx, ids[start:min(start+pcstore.FetchBatchSize, len(ids))])
		if err != nil {
			return nil, fmt.Errorf("read vectors: %w", err)
		}
		for id, c := range part {
			out[id] = c
		}
	}
	return out, nil
}

// scopeFor returns the sample chunk's document plus a deterministic selection of
// other documents of its collection, at most limit in all.
func scopeFor(c sampleChunk, collectionDocs []string, limit int) []string {
	doc := string(c.sourceIdentity.documentID)
	others := make([]string, 0, len(collectionDocs))
	for _, id := range collectionDocs {
		if id != doc {
			others = append(others, id)
		}
	}
	sort.Slice(others, func(i, j int) bool { return score(c.id, others[i]) < score(c.id, others[j]) })
	return append([]string{doc}, others[:min(len(others), limit-1)]...)
}

// judge applies the declared cutover criteria; anything unmeasured counts as failed.
func (v *verifier) judge(rep *verifyReport) {
	c := rep.Coverage
	if c.Inconsistent > 0 {
		v.fail(rep, "%d documents declare a chunk count that differs from their stored chunks", c.Inconsistent)
	}
	if c.TaggedVectors > 0 {
		v.fail(rep, "%d tagged documents have no determinable published vector attempt", c.TaggedVectors)
	}
	if c.ManifestedVectors > 0 {
		v.fail(rep, "%d documents own hosted vector revisions, which this target does not store", c.ManifestedVectors)
	}
	if c.NamedVectors > 0 {
		v.fail(rep, "%s", namedRefusal(c.NamedVectors))
	}
	if c.DocumentsMissing > 0 || c.DocumentsStale > 0 {
		v.fail(rep, "%d documents lack a current checkpoint and %d have a stale one", c.DocumentsMissing, c.DocumentsStale)
	}
	if c.NotReembedded > 0 {
		v.fail(rep, "%d documents lack a fully recomputed checkpoint for an unattested source", c.NotReembedded)
	}
	if c.Unstable > 0 {
		v.fail(rep, "%d documents changed during the scan; freeze writers first", c.Unstable)
	}
	if c.Missing > 0 {
		v.fail(rep, "%d expected keys are missing from the target", c.Missing)
	}
	if c.BadVectors > 0 {
		v.fail(rep, "%d vectors have the wrong dimension or an invalid value", c.BadVectors)
	}
	if c.Mismatched > 0 {
		v.fail(rep, "%d records differ from PostgreSQL in document, chunk, position, text, token count, type, collection, tenant, revision, incarnation or layout provenance", c.Mismatched)
	}
	if rep.Unexpected.Records > 0 {
		v.fail(rep, "%d records in the target are outside the expected set", rep.Unexpected.Records)
	}
	s := rep.Sample
	switch {
	case rep.Expected.Chunks == 0:
		v.fail(rep, "no chunks exist, so no acceptance sample can be drawn")
	case s.Queries == 0 || s.Queries < s.Requested:
		v.fail(rep, "only %d of %d sample queries ran with a usable baseline (%d unmeasurable)", s.Queries, s.Requested, s.Skipped)
	}
	if s.ForbiddenHits > 0 {
		v.fail(rep, "%d results fell outside the query scope", s.ForbiddenHits)
	}
	if s.OwnerMisses > 0 {
		v.fail(rep, "%d of %d queries with the access of the document's tenant found nothing", s.OwnerMisses, s.OwnerQueries)
	}
	if s.Queries > 0 && s.Conclusive == 0 {
		if v.opts.AcceptUnprovenRecall {
			rep.Sample.Unproven = true
		} else {
			v.fail(rep, "%s", unprovenRecall(s.TopK, s.advice))
		}
	}
	if s.Queries > 0 && s.MeanRecall < s.MinRecall {
		v.fail(rep, "mean recall %.3f is below the declared %.3f", s.MeanRecall, s.MinRecall)
	}
	if s.Queries > 0 && s.P95Milliseconds > float64(v.opts.MaxP95)/float64(time.Millisecond) {
		v.fail(rep, "p95 latency %.1f ms exceeds the declared %s", s.P95Milliseconds, s.MaxP95)
	}
	rep.Passed = len(rep.Failures) == 0
}

func verifyReportWriteError(rep verifyReport, applied bool, err error) error {
	if rep.Passed {
		if rep.Recorded {
			return fmt.Errorf("generation %q passed verification and the result was recorded, but its report could not be written: %w", rep.Generation, err)
		}
		return fmt.Errorf("generation %q passed verification, but its report could not be written: %w", rep.Generation, err)
	}
	outcome := errNotVerified
	if len(rep.Failures) > 0 {
		outcome = fmt.Errorf("%w: %s", errNotVerified, strings.Join(rep.Failures, "; "))
	}
	writeErr := err
	if applied {
		writeErr = fmt.Errorf("generation %q failed verification and any earlier approval was revoked, but its report could not be written: %w", rep.Generation, err)
	}
	return errors.Join(outcome, writeErr)
}

// verificationStoppedError names the revocation that -verify -apply already committed when a later step fails.
func verificationStoppedError(generation string, passed bool, err error) error {
	if passed {
		return fmt.Errorf("generation %q passed verification and any earlier approval was revoked, but the result could not be recorded: %w", generation, err)
	}
	return fmt.Errorf("generation %q: any earlier approval was revoked, but verification did not finish: %w", generation, err)
}

// verificationRevocationUnconfirmedError names the approval that an applied verification may have revoked when the
// commit of the revocation was sent but not confirmed.
func verificationRevocationUnconfirmedError(generation string, err error) error {
	return fmt.Errorf("generation %q: the commit that revokes any earlier approval was not confirmed, so the approval may already be revoked; check target.state in inventory before relying on it: %w", generation, err)
}

// verificationRecordUnconfirmedError names the result that an applied verification may have recorded when the
// commit of the result was sent but not confirmed.
func verificationRecordUnconfirmedError(generation string, err error) error {
	return fmt.Errorf("generation %q passed verification and any earlier approval was revoked, but the commit that records the result was not confirmed, so the result may already be recorded; check target.state in inventory before relying on it: %w", generation, err)
}

// verificationFailedError names the revocation that accompanies a verification that ran but did not pass.
func verificationFailedError(generation string, applied bool) error {
	if applied {
		return fmt.Errorf("generation %q failed verification and any earlier approval was revoked: %w", generation, errNotVerified)
	}
	return errNotVerified
}

// verify checks a staged generation and, with -apply under the freeze, records a passing result. Before an applied
// verification revokes an earlier approval it runs the read-only checks, opens the target and the current target and,
// if it has to compute queries, compares the configured model with the recorded profile. It also refuses queries that can
// prove nothing whatever sample is drawn. A failure of any of them leaves the approval in place. The checks run again once the revocation has committed. When the commit of the revocation or of
// a passing result is not confirmed, the error says that it may have taken effect.
func (d deps) verify(ctx context.Context, opts options, p targetPlan, out io.Writer) error {
	var fence *pgstore.GenerationFence
	var frozenAt time.Time
	if opts.Apply {
		var err error
		fence, err = d.pg.FenceGeneration(ctx, p.generation)
		if err != nil {
			return err
		}
		defer fence.Close(ctx)
	}
	in, err := d.verifyPreconditions(ctx, opts, p)
	if err != nil {
		return err
	}
	origin := queryOrigin(opts, in.sourceProfile, in.row.Profile, in.sourceQueryOnly)
	target, source, closeStores, err := d.openVerifyStores(ctx, p, in)
	if err != nil {
		if _, otherLength := storedDimensions(err); otherLength && origin == "" {
			return fmt.Errorf("%w: %w", errNoQueryVectors, err)
		}
		return err
	}
	defer closeStores()
	if origin == queriesComputed {
		if in.embed, err = d.newEmbedder(ctx, in.row.Profile); err != nil {
			return fmt.Errorf("configure the embedding model of the target for verification: %w", err)
		}
	}
	if opts.Apply && !opts.AcceptUnprovenRecall {
		if proofErr := d.requireProvingQueries(ctx, opts); proofErr != nil {
			return proofErr
		}
	}
	if opts.Apply {
		frozenAt, err = fence.BeginVerification(ctx)
		if err != nil {
			if errors.Is(err, pgstore.ErrGenerationCommitUnconfirmed) {
				return verificationRevocationUnconfirmedError(p.generation, err)
			}
			return err
		}
		if err = d.verifyGuard(ctx, opts, p, in); err != nil {
			return verificationStoppedError(p.generation, false, err)
		}
	}
	rep, err := d.scanTarget(ctx, opts, p, in, target, source, fence, frozenAt)
	if err != nil {
		if opts.Apply {
			if rep.Passed && errors.Is(err, pgstore.ErrGenerationCommitUnconfirmed) {
				return verificationRecordUnconfirmedError(p.generation, err)
			}
			return verificationStoppedError(p.generation, rep.Passed, err)
		}
		return err
	}
	rep.Sample.logProof(ctx)
	var reopenErr error
	if opts.Apply {
		reopenErr = reopenDamaged(ctx, fence, &rep)
	}
	if encodeErr := json.NewEncoder(out).Encode(rep); encodeErr != nil {
		return errors.Join(verifyReportWriteError(rep, opts.Apply, encodeErr), reopenErr)
	}
	if !rep.Passed {
		return errors.Join(verificationFailedError(p.generation, opts.Apply), reopenErr)
	}
	return nil
}

// reopenDamaged opens the checkpoints of the documents whose records failed an
// applied verification, so that the next staging run writes exactly these
// documents again, and names that step in the failures of the report.
func reopenDamaged(ctx context.Context, fence *pgstore.GenerationFence, rep *verifyReport) error {
	if len(rep.damaged) == 0 {
		return nil
	}
	reopened, err := fence.Ledger().ReopenGenerationDocuments(ctx, rep.Generation, rep.damaged)
	if err != nil {
		return fmt.Errorf("the documents with damaged records could not be opened for staging, so verify again with -apply: %w", err)
	}
	rep.Reopened = reopened
	rep.Failures = append(rep.Failures, fmt.Sprintf("%d documents have missing, invalid or different records and are open for staging again; stage from the beginning, then verify again", len(rep.damaged)))
	return nil
}

// verifyInputs are the facts the read-only checks of a verification establish.
type verifyInputs struct {
	row             *pgstore.Generation
	sourceProfile   domain.EmbeddingProfile
	sourceHost      string
	sourceQueryOnly bool
	// embed is set after the checks, only for computed queries.
	embed domain.EmbeddingProvider
}

// sameVerifyInputs reports whether b binds the same target, current target and profiles as a. It ignores the state and
// the approval evidence of the row, which beginning a verification changes itself.
func sameVerifyInputs(a, b verifyInputs) bool {
	return a.row.Name == b.row.Name && a.row.Store == b.row.Store && a.row.Target == b.row.Target && a.row.Host == b.row.Host &&
		a.row.Profile.Hash() == b.row.Profile.Hash() && a.row.Origin == b.row.Origin &&
		a.sourceProfile.Hash() == b.sourceProfile.Hash() && a.sourceHost == b.sourceHost && a.sourceQueryOnly == b.sourceQueryOnly
}

// verifyGuard repeats the read-only checks after an applied verification has revoked the approval and requires them to
// bind what the first run bound.
func (d deps) verifyGuard(ctx context.Context, opts options, p targetPlan, first verifyInputs) error {
	again, err := d.verifyPreconditions(ctx, opts, p)
	if err != nil {
		return err
	}
	if !sameVerifyInputs(first, again) {
		return fmt.Errorf("generation %q or the current target changed before verification began", p.generation)
	}
	return nil
}

// verifyPreconditions runs the read-only checks of a verification and changes nothing.
func (d deps) verifyPreconditions(ctx context.Context, opts options, p targetPlan) (verifyInputs, error) {
	row, err := d.pg.Generation(ctx, p.generation)
	if err != nil {
		return verifyInputs{}, err
	}
	if row == nil {
		return verifyInputs{}, fmt.Errorf("generation %q is not registered", p.generation)
	}
	if row.PendingWrite {
		return verifyInputs{}, fmt.Errorf("generation %q has an unconfirmed target write %s", row.Name, row.PendingWriteID.UUID)
	}
	state, err := d.pg.VectorState(ctx)
	if err != nil {
		return verifyInputs{}, err
	}
	if state.Active == p.generation || row.State == pgstore.StateActive {
		return verifyInputs{}, fmt.Errorf("generation %q is active; verify a staged generation", p.generation)
	}
	if opts.Profile != "" {
		given, readErr := d.loadTargetProfile(opts)
		if readErr != nil {
			return verifyInputs{}, readErr
		}
		if !given.SameEmbeddingSpace(row.Profile) {
			return verifyInputs{}, fmt.Errorf("%w: the profile file differs from the recorded profile", pgstore.ErrGenerationDrift)
		}
	}
	sourceProfile, _, sourceHost, err := d.sourceProfile(ctx, p.live)
	if err != nil {
		return verifyInputs{}, err
	}
	sourceQueryOnly := sourceProfile == nil
	if sourceQueryOnly {
		sourceProfile = &domain.EmbeddingProfile{}
	}
	origin := queryOrigin(opts, *sourceProfile, row.Profile, sourceQueryOnly)
	switch {
	case origin == "" && opts.Apply:
		return verifyInputs{}, errNoQueryVectors
	case origin == queriesComputed && sourceQueryOnly:
		// The stored vectors are the source queries, so only their length counts.
		if sourceProfile.Dimensions, err = d.liveDimensions(ctx, p.live, sourceHost); err != nil {
			return verifyInputs{}, err
		}
	case sourceQueryOnly:
		// The running serving encoder supplies query provenance only. The
		// historical vectors remain unattested and cannot be used for copying.
		settings := d.cfg.EmbeddingSettings()
		if configErr := settings.Validate(); configErr != nil {
			return verifyInputs{}, fmt.Errorf("configure the live serving query encoder for verification: %w", configErr)
		}
		sourceProfile = &settings
	}
	return verifyInputs{row: row, sourceProfile: *sourceProfile, sourceHost: sourceHost, sourceQueryOnly: sourceQueryOnly}, nil
}

// liveDimensions returns the vector length of a live index without a recorded
// profile. The store names it when it refuses to open with another length.
func (d deps) liveDimensions(ctx context.Context, live liveTarget, host string) (int, error) {
	const probe = 1
	_, closeStore, _, err := d.openBound(ctx, targetSpec{Store: live.store, Target: live.target, Generation: live.generation, Dimensions: probe}, host)
	if err == nil {
		closeStore()
		return probe, nil
	}
	if stored, ok := storedDimensions(err); ok {
		return stored, nil
	}
	return 0, fmt.Errorf("open the current target as the baseline: %w", err)
}

// storedDimensions returns the vector length of the store that refused to open
// because another length was asked for.
func storedDimensions(err error) (int, bool) {
	var table *pgstore.VectorDimensionError
	if errors.As(err, &table) {
		return table.Stored, true
	}
	var index *pcstore.IndexDimensionError
	if errors.As(err, &index) {
		return index.Stored, true
	}
	return 0, false
}

// requireWords refuses a PostgreSQL target without the words that a server with the setting
// searches. It would answer by vectors alone after the switch.
func (d deps) requireWords(ctx context.Context, row *pgstore.Generation) error {
	if !d.cfg.KeywordSearch || row.Store != "postgres" {
		return nil
	}
	words, err := d.pg.ChunkWords(row.Name)
	if err != nil {
		return err
	}
	state, err := words.State(ctx)
	if err != nil {
		return err
	}
	if state.Missing != 0 {
		return fmt.Errorf("KEYWORD_SEARCH is on, but %d of %d chunks in the target have no words; run make words with -generation %s -apply, then verify again", state.Missing, state.Chunks, row.Name)
	}
	return words.Check(ctx)
}

// openVerifyStores opens the target and the current target the scan reads. The returned function closes both.
func (d deps) openVerifyStores(ctx context.Context, p targetPlan, in verifyInputs) (target, source vectorReader, closeStores func(), err error) {
	row := in.row
	if wordsErr := d.requireWords(ctx, row); wordsErr != nil {
		return nil, nil, nil, wordsErr
	}
	target, closeTarget, _, err := d.openBound(ctx, targetSpec{Store: row.Store, Target: row.Target, Generation: row.Name, Dimensions: row.Profile.Dimensions}, row.Host)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("open the target: %w", err)
	}
	source, closeSource, _, err := d.openBound(ctx, targetSpec{Store: p.live.store, Target: p.live.target, Generation: p.live.generation, Dimensions: in.sourceProfile.Dimensions}, in.sourceHost)
	if err != nil {
		closeTarget()
		return nil, nil, nil, fmt.Errorf("open the current target as the baseline: %w", err)
	}
	return target, source, func() { closeSource(); closeTarget() }, nil
}

// scanTarget scans the target and, with a fence, records a passing result. A returned error with rep.Passed set means
// the target passed but its result was not recorded, or, when the error wraps
// pgstore.ErrGenerationCommitUnconfirmed, may have been recorded.
func (d deps) scanTarget(ctx context.Context, opts options, p targetPlan, in verifyInputs, target, source vectorReader, fence *pgstore.GenerationFence, frozenAt time.Time) (verifyReport, error) {
	row := in.row
	v := &verifier{corpus: d.pg, ledger: d.pg, target: target, source: source, generation: row.Name, sourceTagged: p.live.store == "pinecone", profile: row.Profile, sourceProfile: in.sourceProfile, sourceQueryOnly: in.sourceQueryOnly, embed: in.embed, taggedTarget: row.Store == "pinecone", opts: opts, now: time.Now}
	rep, err := v.run(ctx)
	if err != nil {
		return verifyReport{}, err
	}
	if rep.Passed && fence != nil {
		encoded, marshalErr := json.Marshal(rep)
		if marshalErr != nil {
			return rep, marshalErr
		}
		if recordErr := fence.RecordVerification(ctx, frozenAt, rep.CorpusDigest, encoded); recordErr != nil {
			return rep, recordErr
		}
		rep.Recorded = true
	}
	return rep, nil
}
