package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/pinecone-io/go-pinecone/v5/pinecone"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

const storedID = "00000000-0000-4000-8000-000000000001"
const missingID = "00000000-0000-4000-8000-000000000002"

func TestOrphanVectorsAreSelected(t *testing.T) {
	refs := []vectorRef{{ID: "missing-metadata"}, {ID: "invalid", DocID: "not-a-uuid"}, {ID: "missing-row", DocID: missingID}, {ID: "stored", DocID: storedID}}
	states := map[string]documentState{storedID: {Status: "completed"}}
	require.Equal(t, []string{"missing-metadata", "invalid", "missing-row"}, selectOrphanVectors(refs, states, 10))
}

func TestFailedDocumentsAreOrphans(t *testing.T) {
	for _, tc := range []struct {
		status string
		job    bool
		orphan bool
	}{{"failed", false, true}, {"failed", true, false}, {"processing", false, false}, {"processing", true, false}, {"completed", false, false}} {
		t.Run(fmt.Sprintf("%s/job=%t", tc.status, tc.job), func(t *testing.T) {
			got := selectOrphanVectors([]vectorRef{{ID: "v", DocID: storedID}}, map[string]documentState{storedID: {Status: tc.status, HasJob: tc.job}}, 10)
			require.Equal(t, tc.orphan, len(got) == 1)
		})
	}
}

func TestLimitIsRespected(t *testing.T) {
	refs := []vectorRef{{ID: "a"}, {ID: "b"}, {ID: "c"}}
	require.Equal(t, []string{"a", "b"}, selectOrphanVectors(refs, nil, 2))
	require.Empty(t, selectOrphanVectors(refs, nil, 0))
	counts := map[string]uint32{storedID: 3, missingID: 2}
	require.Equal(t, []string{missingID}, selectOrphanNamespaces(counts, nil, 2))
	require.Empty(t, selectOrphanNamespaces(counts, nil, 0))
}

func TestNonUUIDNamespacesAreIgnored(t *testing.T) {
	counts := map[string]uint32{"": 10, "__default__": 10, "shared": 10, storedID: 1, missingID: 1}
	states := map[string]documentState{storedID: {Status: "failed"}}
	require.Equal(t, []string{missingID}, selectOrphanNamespaces(counts, states, 100))
}

type reconcileFakeIndex struct {
	refs       []vectorRef
	counts     map[string]uint32
	listErr    error
	fetchErr   error
	statsErr   error
	deleteErr  error
	deleteHook func([]string) error
	listCalls  int
	deleteSize []int
	deleted    []string
	namespaces []string
	namespace  string
}

func (f *reconcileFakeIndex) Namespace() string { return f.namespace }

func (f *reconcileFakeIndex) ListVectors(_ context.Context, req *pinecone.ListVectorsRequest) (*pinecone.ListVectorsResponse, error) {
	f.listCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	start := 0
	if req.PaginationToken != nil {
		if _, err := fmt.Sscanf(*req.PaginationToken, "%d", &start); err != nil {
			return nil, err
		}
	}
	end := min(start+int(*req.Limit), len(f.refs))
	res := &pinecone.ListVectorsResponse{}
	for _, ref := range f.refs[start:end] {
		res.VectorIds = append(res.VectorIds, &ref.ID)
	}
	if end < len(f.refs) {
		next := fmt.Sprint(end)
		res.NextPaginationToken = &next
	}
	return res, nil
}

func (f *reconcileFakeIndex) FetchVectors(_ context.Context, ids []string) (*pinecone.FetchVectorsResponse, error) {
	if f.fetchErr != nil {
		return nil, f.fetchErr
	}
	res := &pinecone.FetchVectorsResponse{Vectors: map[string]*pinecone.Vector{}}
	for _, id := range ids {
		for _, ref := range f.refs {
			if ref.ID == id {
				res.Vectors[id] = &pinecone.Vector{Id: id, Metadata: &structpb.Struct{Fields: map[string]*structpb.Value{"doc_id": structpb.NewStringValue(ref.DocID)}}}
			}
		}
	}
	return res, nil
}

func (f *reconcileFakeIndex) DescribeIndexStats(context.Context) (*pinecone.DescribeIndexStatsResponse, error) {
	res := &pinecone.DescribeIndexStatsResponse{Namespaces: map[string]*pinecone.NamespaceSummary{}}
	for name, count := range f.counts {
		res.Namespaces[name] = &pinecone.NamespaceSummary{VectorCount: count}
	}
	return res, f.statsErr
}

func (f *reconcileFakeIndex) DeleteVectorsById(_ context.Context, ids []string) error { //nolint:revive // Match the SDK method name.
	if f.deleteHook != nil {
		return f.deleteHook(ids)
	}
	f.deleteSize = append(f.deleteSize, len(ids))
	f.deleted = append(f.deleted, ids...)
	return f.deleteErr
}

func (f *reconcileFakeIndex) deleteNamespace(_ context.Context, name string) error {
	f.namespaces = append(f.namespaces, name)
	return f.deleteErr
}

// reconcile scans and deletes as an applied run does, without the sweep and its checks.
func reconcile(ctx context.Context, idx vectorIndex, writers writerDeletes, deleteNamespace func(context.Context, string) error, lookup documentLookup, pause admissionPauser, opts options, warnings io.Writer) (report, error) {
	found, err := selectOrphans(ctx, idx, lookup, opts, warnings)
	if err != nil || !opts.Apply {
		return found.report(), err
	}
	return deleteSelected(ctx, idx, writers, deleteNamespace, lookup, pause, found, opts.Page)
}

func noDocuments(context.Context, []string) (map[string]documentState, error) { return nil, nil }

func TestReconcileOrphanDeletesRequireConfirmedMark(t *testing.T) {
	for _, refusal := range []error{errors.New("dispatch mark commit reply lost"), errors.New("writer operation reservation missing")} {
		t.Run(refusal.Error(), func(t *testing.T) {
			idx := &reconcileFakeIndex{refs: []vectorRef{{ID: "orphan"}}}
			var marks int
			ctx := domain.WithExternalWriterDispatch(t.Context(), func(context.Context, domain.ExternalWriterTarget, domain.ExternalWriterAttempt) error {
				marks++
				return refusal
			})
			_, err := reconcile(ctx, idx, nil, idx.deleteNamespace, noDocuments, withoutPause, options{Apply: true, Limit: 1, Page: 1}, &bytes.Buffer{})
			require.ErrorIs(t, err, refusal)
			require.Equal(t, 1, marks)
			require.Empty(t, idx.deleted)
		})
	}
}

func TestReconcileOrphanDeleteFragments(t *testing.T) {
	for _, test := range []struct {
		name      string
		apply     bool
		lostReply bool
	}{
		{name: "dry run"},
		{name: "mixed apply", apply: true},
		{name: "lost reply stops further batches", apply: true, lostReply: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			idx := &reconcileFakeIndex{namespace: "legacy", counts: map[string]uint32{missingID: 1}}
			for i := range 1001 {
				idx.refs = append(idx.refs, vectorRef{ID: fmt.Sprint(i)})
			}
			var dispatches int
			var batches []int
			lost := status.Error(codes.Unavailable, "reply lost")
			if test.lostReply {
				idx.deleteHook = func(ids []string) error {
					batches = append(batches, len(ids))
					return lost
				}
			}
			ctx := domain.WithExternalWriterDispatch(t.Context(), func(ctx context.Context, target domain.ExternalWriterTarget, send domain.ExternalWriterAttempt) error {
				dispatches++
				reply, err := send(ctx)
				require.NotEqual(t, domain.ExternalWriterRejected, reply.Outcome)
				require.Equal(t, domain.ExternalWriterProviderPinecone, target.Provider)
				return err
			})
			deleteNamespace := func(ctx context.Context, namespace string) error {
				return pcstore.DispatchWriterMutation(ctx, namespace, func(ctx context.Context) error {
					return idx.deleteNamespace(ctx, namespace)
				})
			}
			result, err := reconcile(ctx, idx, nil, deleteNamespace, noDocuments, withoutPause, options{Apply: test.apply, Limit: 1002, Page: 1000}, &bytes.Buffer{})
			require.Equal(t, 1001, result.OrphanVectors)
			require.Equal(t, 1, result.OrphanNamespaces)
			if test.lostReply {
				require.ErrorIs(t, err, lost)
				require.Equal(t, []int{1000}, batches)
				require.Empty(t, idx.namespaces)
				require.Equal(t, 1, dispatches)
				return
			}
			require.NoError(t, err)
			if !test.apply {
				require.Empty(t, idx.deleted)
				require.Empty(t, idx.namespaces)
				require.Zero(t, dispatches)
				return
			}
			require.Equal(t, []int{1000, 1}, idx.deleteSize)
			require.Equal(t, []string{missingID}, idx.namespaces)
			require.Equal(t, 3, dispatches)
		})
	}
}

func TestReconcileDryRunAndApply(t *testing.T) {
	for _, apply := range []bool{false, true} {
		t.Run(fmt.Sprint(apply), func(t *testing.T) {
			idx := &reconcileFakeIndex{refs: []vectorRef{{ID: "a"}, {ID: "b", DocID: missingID}, {ID: "c", DocID: storedID}}, counts: map[string]uint32{missingID: 2}}
			lookup := func(context.Context, []string) (map[string]documentState, error) {
				return map[string]documentState{storedID: {Status: "completed"}}, nil
			}
			r, err := reconcile(t.Context(), idx, nil, idx.deleteNamespace, lookup, withoutPause, options{Apply: apply, Limit: 4, Page: 1}, &bytes.Buffer{})
			require.NoError(t, err)
			require.Equal(t, 2, r.OrphanVectors)
			require.Equal(t, 1, r.OrphanNamespaces)
			require.Equal(t, 3, idx.listCalls)
			if apply {
				require.Equal(t, []string{"a", "b"}, idx.deleted)
				require.Equal(t, []string{missingID}, idx.namespaces)
			} else {
				require.Empty(t, idx.deleted)
				require.Empty(t, idx.namespaces)
			}
		})
	}
}

func TestReconcileApplyBatchesAndSharesLimit(t *testing.T) {
	idx := &reconcileFakeIndex{counts: map[string]uint32{missingID: 1}}
	for i := range 2500 {
		idx.refs = append(idx.refs, vectorRef{ID: fmt.Sprint(i)})
	}
	r, err := reconcile(t.Context(), idx, nil, idx.deleteNamespace, noDocuments, withoutPause, options{Apply: true, Limit: 2100, Page: 1000}, &bytes.Buffer{})
	require.NoError(t, err)
	require.Equal(t, 2100, r.OrphanVectors)
	require.Zero(t, r.OrphanNamespaces)
	require.Equal(t, []int{1000, 1000, 100}, idx.deleteSize)
	require.Len(t, idx.deleted, 2100)
	require.Empty(t, idx.namespaces)
	require.LessOrEqual(t, len(r.Sample), 20)
}

func TestReconcileUnsupportedListOnly(t *testing.T) {
	for _, code := range []codes.Code{codes.Unimplemented, codes.InvalidArgument, codes.PermissionDenied, codes.Unavailable} {
		t.Run(code.String(), func(t *testing.T) {
			idx := &reconcileFakeIndex{listErr: status.Error(code, "list unavailable"), counts: map[string]uint32{missingID: 1}}
			var warnings bytes.Buffer
			r, err := reconcile(t.Context(), idx, nil, idx.deleteNamespace, noDocuments, withoutPause, options{Apply: true, Limit: 10, Page: 1}, &warnings)
			if code == codes.Unimplemented {
				require.NoError(t, err)
				require.Equal(t, 1, r.OrphanNamespaces)
				require.Contains(t, warnings.String(), "namespace")
			} else {
				require.Error(t, err)
				require.Empty(t, idx.namespaces)
			}
		})
	}
}

func TestReconcileReadErrorsPreventDeletion(t *testing.T) {
	failure := errors.New("read failed")
	for _, stage := range []string{"fetch", "lookup", "stats"} {
		t.Run(stage, func(t *testing.T) {
			idx := &reconcileFakeIndex{refs: []vectorRef{{ID: "a", DocID: missingID}}}
			lookup := noDocuments
			switch stage {
			case "fetch":
				idx.fetchErr = failure
			case "lookup":
				lookup = func(context.Context, []string) (map[string]documentState, error) { return nil, failure }
			case "stats":
				idx.statsErr = failure
			}
			_, err := reconcile(t.Context(), idx, nil, idx.deleteNamespace, lookup, withoutPause, options{Apply: true, Limit: 10, Page: 100}, &bytes.Buffer{})
			require.ErrorIs(t, err, failure)
			require.Empty(t, idx.deleted)
			require.Empty(t, idx.namespaces)
		})
	}
}

func TestReconcileFlags(t *testing.T) {
	opts, err := parseOptions(nil, &bytes.Buffer{})
	require.NoError(t, err)
	require.False(t, opts.Apply)
	require.Equal(t, 100000, opts.Limit)
	require.Equal(t, 100, opts.Page)
	opts, err = parseOptions([]string{"-apply", "-limit=2", "-page=1"}, &bytes.Buffer{})
	require.NoError(t, err)
	require.True(t, opts.Apply)
	require.Equal(t, 2, opts.Limit)
	require.Equal(t, 1, opts.Page)
	opts, err = parseOptions([]string{"-apply", "-confirm-index-owned"}, &bytes.Buffer{})
	require.NoError(t, err)
	require.True(t, opts.ConfirmIndexOwned)
	for _, args := range [][]string{
		{"-limit=0"}, {"-limit=-1"}, {"-page=0"}, {"-page=1001"}, {"unexpected"},
		{"-confirm-index-owned"},
		{"-confirm-index-owned", "-apply", "-backfill-collections"},
		{"-confirm-index-owned", "-apply", "-superseded-unrevisioned"},
		{"-confirm-index-owned", "-apply", "-source-uploads"},
	} {
		_, err = parseOptions(args, &bytes.Buffer{})
		require.Error(t, err)
	}
}

func TestPodListingErrors(t *testing.T) {
	for _, message := range []string{"list is not supported on pod-based indexes", "list is only supported on serverless indexes"} {
		idx := &reconcileFakeIndex{listErr: status.Error(codes.InvalidArgument, message), counts: map[string]uint32{missingID: 1}}
		r, err := reconcile(t.Context(), idx, nil, idx.deleteNamespace, noDocuments, withoutPause, options{Limit: 10, Page: 1}, &bytes.Buffer{})
		require.NoError(t, err)
		require.Equal(t, 1, r.OrphanNamespaces)
		require.Empty(t, idx.namespaces)
	}
}

func TestReconcileDeleteErrorsAreReported(t *testing.T) {
	failure := errors.New("delete failed")
	for _, namespace := range []bool{false, true} {
		idx := &reconcileFakeIndex{deleteErr: failure}
		if namespace {
			idx.counts = map[string]uint32{missingID: 1}
		} else {
			idx.refs = []vectorRef{{ID: "a"}}
		}
		_, err := reconcile(t.Context(), idx, nil, idx.deleteNamespace, noDocuments, withoutPause, options{Apply: true, Limit: 10, Page: 1}, &bytes.Buffer{})
		require.ErrorIs(t, err, failure)
	}
}

type fakeGate struct{ err error }

func (g fakeGate) AcquireWriter(context.Context) (func(), error) { return func() {}, g.err }

func TestAliasedOrphansStayWithTheOrphanReconciler(t *testing.T) {
	const aliasedMissing = "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"
	const aliasedStored = "b0eebc99-9c0b-4ef8-bb6d-6bb9bd380a22"
	const aliasedFailed = "c0eebc99-9c0b-4ef8-bb6d-6bb9bd380a33"
	refs := []vectorRef{
		{ID: "missing-upper", DocID: strings.ToUpper(aliasedMissing)},
		{ID: "missing-braced", DocID: "{" + strings.ToUpper(aliasedMissing) + "}"},
		{ID: "missing-urn", DocID: "urn:uuid:" + aliasedMissing},
		{ID: "missing-compact", DocID: strings.ReplaceAll(aliasedMissing, "-", "")},
		{ID: "failed-upper", DocID: strings.ToUpper(aliasedFailed)},
		{ID: "live-upper", DocID: strings.ToUpper(aliasedStored)},
	}
	states := map[string]documentState{
		aliasedStored: {Status: "completed"},
		aliasedFailed: {Status: "failed"},
	}
	got := selectOrphanVectors(refs, states, 100)
	require.Equal(t, []string{"missing-upper", "missing-braced", "missing-urn", "missing-compact", "failed-upper"}, got)
}

func TestMaintenanceWritesRespectTheWriterGate(t *testing.T) {
	frozen := fakeGate{err: domain.ErrWritersFrozen}
	_, err := acquireMaintenanceWriter(t.Context(), frozen, options{})
	require.NoError(t, err, "a dry run only reads")
	_, err = acquireMaintenanceWriter(t.Context(), fakeGate{}, options{Apply: true})
	require.NoError(t, err)
	_, err = acquireMaintenanceWriter(t.Context(), frozen, options{Apply: true})
	require.ErrorIs(t, err, domain.ErrWritersFrozen)
	require.ErrorContains(t, err, "paused")
	_, err = acquireMaintenanceWriter(t.Context(), fakeGate{err: domain.ErrGenerationMismatch}, options{Apply: true, BackfillCollections: true})
	require.ErrorIs(t, err, domain.ErrGenerationMismatch)
	_, err = acquireMaintenanceWriter(t.Context(), fakeGate{err: domain.ErrGenerationMismatch}, options{Apply: true, BackfillScoped: true})
	require.ErrorIs(t, err, domain.ErrGenerationMismatch)
	_, err = acquireMaintenanceWriter(t.Context(), fakeGate{err: domain.ErrGenerationMismatch}, options{Apply: true, CanonicalDocumentIDs: true})
	require.ErrorIs(t, err, domain.ErrGenerationMismatch)
}

func TestFreezeWaitsForAnAppliedReconcilePass(t *testing.T) {
	pg, err := pgstore.NewClient(t.Context(), pgtest.Start(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pg.Close(context.Background())) })
	require.NoError(t, pg.RunMigrations(t.Context()))
	index := &reconcileFakeIndex{counts: map[string]uint32{missingID: 1}}
	started, finish := make(chan struct{}), make(chan struct{})
	deleted := make(chan error, 1)
	opts := options{Apply: true, Limit: 10, Page: 1}
	go func() {
		deleted <- runMaintenance(t.Context(), pg, opts, func(ctx context.Context) error {
			_, err := reconcile(ctx, index, nil, func(ctx context.Context, name string) error {
				close(started)
				select {
				case <-finish:
					return index.deleteNamespace(ctx, name)
				case <-ctx.Done():
					return ctx.Err()
				}
			}, noDocuments, withoutPause, opts, &bytes.Buffer{})
			return err
		})
	}()
	select {
	case <-started:
	case err := <-deleted:
		t.Fatalf("reconcile completed before deleting the namespace: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("reconcile did not reach namespace deletion")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	require.Error(t, pg.FreezeWriters(ctx, "g2"))
	close(finish)
	require.NoError(t, <-deleted)
	require.NoError(t, pg.FreezeWriters(t.Context(), "g2"))
}

type countingGate struct{ calls int }

func (g *countingGate) AcquireWriter(context.Context) (func(), error) {
	g.calls++
	return func() {}, nil
}

func TestDryRunMaintenanceTakesNoWriterSession(t *testing.T) {
	gate := &countingGate{}
	worked := 0
	work := func(context.Context) error { worked++; return nil }
	require.NoError(t, runMaintenance(t.Context(), gate, options{}, work))
	require.Equal(t, 1, worked)
	require.Equal(t, 0, gate.calls)
	require.NoError(t, runMaintenance(t.Context(), gate, options{Apply: true}, work))
	require.Equal(t, 2, worked)
	require.Equal(t, 1, gate.calls)
}

func TestSelectOrphanVectorsProtectsManifestedRevisions(t *testing.T) {
	refs := []vectorRef{
		{ID: storedID + "#rev-active#0", DocID: storedID, RevisionID: "rev-active"},
		{ID: storedID + "#rev-pending#0", DocID: storedID, RevisionID: "rev-pending"},
		{ID: storedID + "#rev-tracked#0", DocID: storedID, RevisionID: "rev-tracked"},
		{ID: storedID + "#rev-untracked#0", DocID: storedID, RevisionID: "rev-untracked"},
		{ID: missingID + "#rev-deleted-tracked#0", DocID: missingID, RevisionID: "rev-deleted-tracked"},
		{ID: missingID + "#rev-deleted-untracked#0", DocID: missingID, RevisionID: "rev-deleted-untracked"},
		{ID: "legacy-ok", DocID: storedID},
		{ID: "legacy-missing", DocID: missingID},
	}
	states := map[string]documentState{
		storedID: {
			Status:           "completed",
			ActiveRevision:   "rev-active",
			PendingRevisions: map[string]bool{"rev-pending": true},
			TrackedRevisions: map[string]bool{"rev-tracked": true},
		},
		missingID: {
			TrackedRevisions: map[string]bool{"rev-deleted-tracked": true},
		},
	}
	got := selectOrphanVectors(refs, states, 100)
	require.Equal(t, []string{
		storedID + "#rev-untracked#0",
		missingID + "#rev-deleted-untracked#0",
		"legacy-missing",
	}, got)
}

type maintenanceOperationGate struct {
	countingGate
	actions []string
}

func (g *maintenanceOperationGate) RunWriterOperation(ctx context.Context, kind domain.WriterOperationKind, action string, work func(context.Context) error) error {
	if kind != domain.WriterOperationReconcile {
		return errors.New("unexpected maintenance operation")
	}
	g.actions = append(g.actions, action)
	return work(domain.WithExternalWriterDispatch(ctx, func(ctx context.Context, _ domain.ExternalWriterTarget, attempt domain.ExternalWriterAttempt) error {
		_, err := attempt(ctx)
		return err
	}))
}

func TestGuardedReconcileUsesWriterOperation(t *testing.T) {
	gate := new(maintenanceOperationGate)
	ctx := t.Context()
	for _, opts := range []options{
		{},
		{Apply: true},
		{Apply: true, BackfillScoped: true},
		{Apply: true, BackfillCollections: true},
		{Apply: true, CanonicalDocumentIDs: true},
	} {
		require.NoError(t, runMaintenance(ctx, gate, opts, func(ctx context.Context) error {
			require.Equal(t, opts.Apply, domain.HasExternalWriterDispatch(ctx))
			return nil
		}))
	}
	require.Zero(t, gate.calls)
	require.Equal(t, []string{"orphans", "scoped", "collections", "canonical-document-ids"}, gate.actions)
}
