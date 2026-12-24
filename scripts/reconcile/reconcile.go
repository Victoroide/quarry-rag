package main

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sort"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	"github.com/Victoroide/quarry-rag/internal/worker"
	"github.com/google/uuid"
	"github.com/pinecone-io/go-pinecone/v5/pinecone"
)

type vectorRef struct {
	ID         string
	DocID      string
	RevisionID string
	// Incarnation and Attempt are the tags of the worker attempt that wrote the vector.
	Incarnation string
	Attempt     string
}

// writerDeletes sends journaled deletes whose replies carry the provider's
// request sequence number. It is nil unless the deployment confirms writes by
// sequence number.
type writerDeletes interface {
	DeleteIDs(ctx context.Context, namespace string, ids []string) error
	DeleteAll(ctx context.Context, namespace string) error
}

type documentState struct {
	Status           string
	HasJob           bool
	ActiveRevision   string
	PendingRevisions map[string]bool
	TrackedRevisions map[string]bool
	// PublishedIncarnation is the only one whose tagged vectors queries can use. It is
	// empty unless the document is completed and no vector change is running. A change
	// whose claim has ended was interrupted, and its vectors were never published.
	PublishedIncarnation string
	// PublishedAttempt names the attempt of that incarnation whose vectors queries use.
	// It is empty when the attempt is not known.
	PublishedAttempt string
}

// supersedes reports whether ref belongs to another incarnation than the published one,
// such as that of a deleted document with the same ID, or to an earlier attempt of the
// published one. Vectors without a valid incarnation tag, such as those of a hosted
// manifest, never do.
func (s documentState) supersedes(ref vectorRef) bool {
	if s.PublishedIncarnation == "" || s.HasJob || !domain.ValidManifestIncarnation(ref.Incarnation) {
		return false
	}
	if ref.Incarnation != s.PublishedIncarnation {
		return true
	}
	if s.PublishedAttempt == "" {
		return false
	}
	attempt, err := uuid.Parse(ref.Attempt)
	return err == nil && attempt.String() != s.PublishedAttempt
}

type documentLookup func(context.Context, []string) (map[string]documentState, error)

// admissionPauser runs work while no document can be accepted for ingestion.
type admissionPauser func(ctx context.Context, work func(context.Context) error) error

type vectorIndex interface {
	ListVectors(context.Context, *pinecone.ListVectorsRequest) (*pinecone.ListVectorsResponse, error)
	FetchVectors(context.Context, []string) (*pinecone.FetchVectorsResponse, error)
	DescribeIndexStats(context.Context) (*pinecone.DescribeIndexStatsResponse, error)
	DeleteVectorsById(context.Context, []string) error
}

type report struct {
	OrphanVectors    int `json:"orphan_vectors"`
	OrphanNamespaces int `json:"orphan_namespaces"`
	// The deleted counts are the entries whose delete request was acknowledged.
	DeletedVectors    int `json:"deleted_vectors"`
	DeletedNamespaces int `json:"deleted_namespaces"`
	// The skipped counts are the selected entries that the check before the deletion kept.
	SkippedVectors      int      `json:"skipped_vectors,omitempty"`
	SkippedNamespaces   int      `json:"skipped_namespaces,omitempty"`
	RetiredRevisions    int      `json:"retired_revisions,omitempty"`
	RetiredVectors      int      `json:"retired_vectors,omitempty"`
	UnresolvedRevisions int      `json:"unresolved_revisions,omitempty"`
	UnresolvedVectors   int      `json:"unresolved_vectors,omitempty"`
	SweptRevisions      int      `json:"swept_revisions,omitempty"`
	SweptVectors        int      `json:"swept_vectors,omitempty"`
	SweepError          string   `json:"sweep_error,omitempty"`
	Sample              []string `json:"sample"`
}

func (r *report) addSweep(swept worker.SweepReport) {
	r.SweptRevisions = swept.TasksCompleted
	r.SweptVectors = swept.VectorsDeleted
	r.SweepError = swept.LastError
}

func selectOrphanVectors(refs []vectorRef, states map[string]documentState, limit int) []string {
	var ids []string
	for _, ref := range refs {
		if len(ids) >= limit {
			break
		}
		id, err := uuid.Parse(ref.DocID)
		if err != nil {
			ids = append(ids, ref.ID)
			continue
		}
		state, hasState := states[id.String()]
		exists := hasState && state.Status != ""
		if ref.RevisionID != "" {
			if hasState && (state.ActiveRevision == ref.RevisionID || state.PendingRevisions[ref.RevisionID] || state.TrackedRevisions[ref.RevisionID]) {
				continue
			}
			if !exists || (state.Status == "failed" && !state.HasJob) || state.ActiveRevision != "" {
				ids = append(ids, ref.ID)
			}
			continue
		}
		if !exists || (state.Status == "failed" && !state.HasJob) || state.supersedes(ref) {
			ids = append(ids, ref.ID)
		}
	}
	return ids
}

// readReferences reads the tags of the vectors, page IDs at a time.
func readReferences(ctx context.Context, idx vectorIndex, ids []string, page int) ([]vectorRef, error) {
	refs := make([]vectorRef, 0, len(ids))
	for part := range slices.Chunk(ids, page) {
		read, err := fetchReferences(ctx, idx, part)
		if err != nil {
			return nil, err
		}
		refs = append(refs, read...)
	}
	return refs, nil
}

// currentOrphans reads the state of the documents and returns the IDs of the vectors
// that are orphaned now. The tags in refs must be older than this state.
func currentOrphans(ctx context.Context, lookup documentLookup, refs []vectorRef, limit int) ([]string, error) {
	docIDs := make([]string, 0, len(refs))
	for _, ref := range refs {
		docIDs = append(docIDs, ref.DocID)
	}
	states, err := lookup(ctx, docIDs)
	if err != nil {
		return nil, err
	}
	return selectOrphanVectors(refs, states, limit), nil
}

// deleteOrphans deletes the vectors that are still orphaned. It returns the number that
// Pinecone acknowledged and the number that the check kept, also with an error that
// comes later.
//
// The order is: read the tags, pause the admission, read the documents, delete by ID. A
// vector without an attempt or a revision keeps its ID when its document is ingested
// again, so no document may be accepted between the check and the answer.
func deleteOrphans(ctx context.Context, idx vectorIndex, writers writerDeletes, lookup documentLookup, pause admissionPauser, ids []string, page int) (deleted, kept int, err error) {
	refs, err := readReferences(ctx, idx, ids, page)
	if err != nil {
		return 0, 0, fmt.Errorf("check vectors before deleting them: %w", err)
	}
	if len(refs) == 0 {
		return 0, len(ids), nil
	}
	err = pause(ctx, func(ctx context.Context) error {
		orphans, checkErr := currentOrphans(ctx, lookup, refs, len(refs))
		if checkErr != nil {
			return fmt.Errorf("check documents before deleting vectors: %w", checkErr)
		}
		kept = len(ids) - len(orphans)
		if len(orphans) == 0 {
			return nil
		}
		if deleteErr := deleteReconcileVectorIDs(ctx, idx, writers, "", orphans); deleteErr != nil {
			return fmt.Errorf("delete orphaned vectors: %w", deleteErr)
		}
		deleted = len(orphans)
		return nil
	})
	return deleted, kept, err
}

func selectOrphanNamespaces(counts map[string]uint32, states map[string]documentState, limit int) []string {
	names := make([]string, 0, len(counts))
	for name := range counts {
		names = append(names, name)
	}
	sort.Strings(names)
	var selected []string
	remaining := uint64(max(limit, 0))
	for _, name := range names {
		id, err := uuid.Parse(name)
		if err != nil {
			continue
		}
		if _, exists := states[id.String()]; exists && states[id.String()].Status != "" {
			continue
		}
		cost := max(uint64(counts[name]), 1)
		if cost > remaining {
			continue
		}
		selected = append(selected, name)
		remaining -= cost
	}
	return selected
}

// reconcile returns with an error the report of what it did until then.
func reconcile(ctx context.Context, idx vectorIndex, writers writerDeletes, deleteNamespace func(context.Context, string) error, lookup documentLookup, pause admissionPauser, opts options, warnings io.Writer) (report, error) {
	result := report{Sample: []string{}}
	if opts.Limit <= 0 {
		return result, nil
	}
	stats, err := idx.DescribeIndexStats(ctx)
	if err != nil {
		return result, fmt.Errorf("describe index statistics: %w", err)
	}
	ids, err := scanVectors(ctx, idx, lookup, opts, warnings)
	result.OrphanVectors = len(ids)
	for _, id := range ids[:min(len(ids), 20)] {
		result.Sample = append(result.Sample, "vector:"+id)
	}
	if err != nil {
		return result, err
	}
	counts := make(map[string]uint32)
	var names []string
	for name, summary := range stats.Namespaces {
		if _, parseErr := uuid.Parse(name); parseErr == nil && summary != nil {
			counts[name] = summary.VectorCount
			names = append(names, name)
		}
	}
	states := make(map[string]documentState)
	for start := 0; start < len(names); start += 1000 {
		batch, lookupErr := lookup(ctx, names[start:min(start+1000, len(names))])
		if lookupErr != nil {
			return result, lookupErr
		}
		for id, state := range batch {
			states[id] = state
		}
	}
	namespaces := selectOrphanNamespaces(counts, states, opts.Limit-len(ids))
	result.OrphanNamespaces = len(namespaces)
	for _, name := range namespaces[:min(len(namespaces), 20-len(result.Sample))] {
		result.Sample = append(result.Sample, "namespace:"+name)
	}
	if !opts.Apply {
		return result, nil
	}
	// The scan can take long, so its own check does not count here.
	for batch := range slices.Chunk(ids, 1000) {
		deleted, kept, err := deleteOrphans(ctx, idx, writers, lookup, pause, batch, opts.Page)
		result.DeletedVectors += deleted
		result.SkippedVectors += kept
		if err != nil {
			return result, err
		}
	}
	for _, name := range namespaces {
		states, err := lookup(ctx, []string{name})
		if err != nil {
			return result, fmt.Errorf("check the document before deleting namespace %q: %w", name, err)
		}
		if len(selectOrphanNamespaces(map[string]uint32{name: 1}, states, 1)) == 0 {
			result.SkippedNamespaces++
			continue
		}
		if err := deleteNamespace(ctx, name); err != nil {
			return result, fmt.Errorf("delete orphaned namespace %q: %w", name, err)
		}
		result.DeletedNamespaces++
	}
	return result, nil
}

// deleteReconcileVectorIDs sends a delete the writer journal guards over the
// HTTP data plane when one is configured, and every other delete over the SDK.
func deleteReconcileVectorIDs(ctx context.Context, idx vectorIndex, writers writerDeletes, namespace string, ids []string) error {
	if writers != nil && domain.HasExternalWriterDispatch(ctx) {
		return writers.DeleteIDs(ctx, namespace, ids)
	}
	return pcstore.DispatchWriterMutation(ctx, namespace, func(ctx context.Context) error {
		return idx.DeleteVectorsById(ctx, ids)
	})
}

// namespaceDeleter removes a whole namespace, choosing the path as
// deleteReconcileVectorIDs does.
func namespaceDeleter(writers writerDeletes, sdkDelete func(context.Context, string) error) func(context.Context, string) error {
	return func(ctx context.Context, namespace string) error {
		if writers != nil && domain.HasExternalWriterDispatch(ctx) {
			return writers.DeleteAll(ctx, namespace)
		}
		return pcstore.DispatchWriterMutation(ctx, namespace, func(ctx context.Context) error {
			return sdkDelete(ctx, namespace)
		})
	}
}

// scanVectors returns with an error the vectors that it selected until then.
func scanVectors(ctx context.Context, idx vectorIndex, lookup documentLookup, opts options, warnings io.Writer) ([]string, error) {
	var selected []string
	var token *string
	seen := make(map[string]bool)
	for len(selected) < opts.Limit {
		pageSize := min(opts.Page, opts.Limit-len(selected))
		if pageSize < 1 || pageSize > 1000 {
			return selected, fmt.Errorf("vector listing page size must be between 1 and 1000")
		}
		page := uint32(pageSize)
		res, err := idx.ListVectors(ctx, &pinecone.ListVectorsRequest{Limit: &page, PaginationToken: token})
		if err != nil {
			if listUnsupported(err) {
				if _, writeErr := fmt.Fprintln(warnings, "vector listing is unsupported; reconciling namespaces only"); writeErr != nil {
					return nil, writeErr
				}
				return nil, nil
			}
			return selected, fmt.Errorf("list vectors: %w", err)
		}
		var ids []string
		for _, id := range res.VectorIds {
			if id != nil && *id != "" {
				ids = append(ids, *id)
			}
		}
		if len(ids) > 0 {
			refs, fetchErr := fetchReferences(ctx, idx, ids)
			if fetchErr != nil {
				return selected, fetchErr
			}
			orphans, orphanErr := currentOrphans(ctx, lookup, refs, opts.Limit-len(selected))
			if orphanErr != nil {
				return selected, orphanErr
			}
			selected = append(selected, orphans...)
		}
		token = res.NextPaginationToken
		if token == nil || *token == "" {
			break
		}
		if seen[*token] {
			return selected, fmt.Errorf("vector listing repeated a pagination token")
		}
		seen[*token] = true
	}
	return selected, nil
}

// fetchReferences reads the listed page by exact ID, in smaller requests when a
// reply exceeds the receive limit, and returns references in listing order.
func fetchReferences(ctx context.Context, idx vectorIndex, ids []string) ([]vectorRef, error) {
	vectors := make(map[string]*pinecone.Vector, len(ids))
	if err := pcstore.FetchVectorsSplit(ctx, idx.FetchVectors, ids, func(_ int, _ []string, res *pinecone.FetchVectorsResponse) error {
		if res == nil {
			return nil
		}
		for id, vector := range res.Vectors {
			vectors[id] = vector
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("fetch vector metadata: %w", pageFetchError(err))
	}
	refs := make([]vectorRef, 0, len(ids))
	for _, id := range ids {
		vector := vectors[id]
		// A vector can disappear between listing and fetching.
		if vector == nil {
			continue
		}
		ref := vectorRef{ID: id}
		if vector.Metadata != nil {
			fields := vector.Metadata.GetFields()
			ref.DocID = fields["doc_id"].GetStringValue()
			ref.RevisionID = fields["revision_id"].GetStringValue()
			ref.Incarnation = fields[domain.VectorRevisionKey].GetStringValue()
			ref.Attempt = fields[domain.VectorAttemptKey].GetStringValue()
		}
		refs = append(refs, ref)
	}
	return refs, nil
}

func listUnsupported(err error) bool { return pcstore.ListingUnsupported(err) }

// retiredRevisionStore is the metadata that tracks hosted vector revisions
// awaiting cleanup.
type retiredRevisionStore interface {
	domain.VectorManifestStore
	ListPendingVectorCleanups(ctx context.Context, limit int) ([]domain.VectorCleanupTask, error)
	RetireAbandonedManifests(ctx context.Context, age time.Duration) (int64, error)
}

// abandonedAge is far above the time that the vectors of one document need between
// the record of their revision and its activation.
const abandonedAge = time.Hour

// sweepSettings carries the deployment values that shape a retired-revision sweep.
type sweepSettings struct {
	DrainDelay time.Duration
	WriteFence bool
}

// reconcileRevisions sweeps retired revisions when applying, then scans for
// legacy orphans and reports both. Residue and a deferred provider failure are
// outcomes of the sweep and appear in the report. Only a failure that aborts the
// sweep, such as a claim or database error, stops the run, and the report then has what
// was done until then.
func reconcileRevisions(ctx context.Context, store retiredRevisionStore, checker domain.VectorPresenceChecker, idx vectorIndex,
	writers writerDeletes, deleteNamespace func(context.Context, string) error, lookup documentLookup, pause admissionPauser, opts options, settings sweepSettings, warnings io.Writer) (report, error) {
	var swept worker.SweepReport
	if opts.Apply {
		if _, err := store.RetireAbandonedManifests(ctx, abandonedAge); err != nil && !isUndefinedTable(err) {
			return report{Sample: []string{}}, err
		}
		sweeper := worker.NewSweeper(store, checker, worker.SweepOptions{
			Owner:            "reconcile-cli",
			Lease:            2 * time.Minute,
			PageSize:         opts.Page,
			Budget:           opts.Limit,
			ConvergenceDelay: 0,
			DrainDelay:       settings.DrainDelay,
			HasWriteFence:    settings.WriteFence,
		})
		var sweepErr error
		swept, sweepErr = sweeper.SweepOnce(ctx)
		if sweepErr != nil && !isUndefinedTable(sweepErr) {
			stopped := report{Sample: []string{}}
			stopped.addSweep(swept)
			return stopped, sweepErr
		}
	}
	scanOpts := opts
	if opts.Apply {
		scanOpts.Limit = max(opts.Limit-swept.VectorsDeleted, 0)
	}
	result, err := reconcile(ctx, idx, writers, deleteNamespace, lookup, pause, scanOpts, warnings)
	result.addSweep(swept)
	if err != nil {
		return result, err
	}
	cleanups, listErr := store.ListPendingVectorCleanups(ctx, opts.Limit)
	if listErr != nil {
		if isUndefinedTable(listErr) {
			return result, nil
		}
		return result, listErr
	}
	for _, task := range cleanups {
		rem := max(len(task.VectorIDs)-task.NextOffset, 0)
		result.RetiredRevisions++
		result.RetiredVectors += rem
		if task.State == "unresolved" {
			// Verification found residue after every recorded ID was deleted, so
			// the cursor is at its end. Every recorded vector stays unverified.
			result.UnresolvedRevisions++
			result.UnresolvedVectors += len(task.VectorIDs)
		}
		if len(result.Sample) < 20 {
			result.Sample = append(result.Sample, "retired:"+task.RevisionID)
		}
	}
	return result, nil
}
