package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
)

// captureStdout returns what run writes to the standard output.
func captureStdout(t *testing.T, run func()) string {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	require.NoError(t, err)
	stdout := os.Stdout
	defer func() { os.Stdout = stdout }()
	os.Stdout = file
	run()
	_, err = file.Seek(0, io.SeekStart)
	require.NoError(t, err)
	written, err := io.ReadAll(file)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	return string(written)
}

// The command itself, not only reconcile, must print what a stopped run has done.
func TestReconcileCommandReportsAStoppedRun(t *testing.T) {
	pg, err := pgstore.NewClient(t.Context(), pgtest.Start(t))
	require.NoError(t, err)
	t.Cleanup(pg.Pool.Close)
	require.NoError(t, pg.RunMigrations(t.Context()))
	ids := make([]string, 1001)
	for i := range ids {
		ids[i] = fmt.Sprintf("orphan-%04d", i)
	}
	// No vector of this index has a document, so only a confirmed run deletes here.
	opts := options{Apply: true, ConfirmIndexOwned: true, Limit: 2000, Page: 1000}
	metadata := supersededWireMetadata(t, 0)
	deletes := 0
	conn := supersededWireIndex(t, opts, func(method string, fields map[protowire.Number][]string) ([]byte, error) {
		switch method {
		case supersededListMethod:
			if len(fields[3]) == 0 {
				return supersededWireList(ids[:1000], "", "next"), nil
			}
			return supersededWireList(ids[1000:], "", ""), nil
		case supersededFetchMethod:
			return supersededWireFetch(fields[1], "", nil, metadata), nil
		case supersededDeleteMethod:
			deletes++
			if deletes == 2 {
				return nil, status.Error(codes.Unavailable, "network interrupted")
			}
		}
		return nil, nil
	})
	var runErr error
	printed := captureStdout(t, func() {
		runErr = reconcileIndex(t.Context(), &config.Config{}, conn, nil, pg, nil, nil, opts)
	})
	require.ErrorContains(t, runErr, "network interrupted")
	require.Equal(t, 2, deletes)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(printed), &got), "printed: %q", printed)
	require.InDelta(t, 1001, got["orphan_vectors"], 0)
	require.InDelta(t, 1000, got["deleted_vectors"], 0)
	require.NotContains(t, got, "skipped_vectors")
	require.Len(t, got["sample"], 20)
}

func TestStoppedRunKeepsTheCountsOfTheSweep(t *testing.T) {
	failure := errors.New("read failed")
	for _, tc := range []struct {
		name     string
		claimErr error
		pauseErr error
	}{
		{"the next claim fails", failure, nil},
		{"the deletion of the orphans fails", nil, failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &secondClaimStore{retiredStore: retiredStore{task: domain.VectorCleanupTask{
				RevisionID: "revision", DocumentID: storedID, VectorIDs: []string{"a", "b"}, State: "pending",
			}}, err: tc.claimErr}
			idx := &reconcileFakeIndex{refs: []vectorRef{{ID: "orphan", DocID: missingID}}}
			pause := func(context.Context, func(context.Context) error) error { return tc.pauseErr }
			result, err := reconcileRevisions(t.Context(), store, &stubbornVectors{}, idx, nil, idx.deleteNamespace, noDocuments, pause,
				options{Apply: true, Limit: 10, Page: 5}, sweepSettings{}, &bytes.Buffer{})
			require.ErrorIs(t, err, failure)
			require.Equal(t, 1, result.SweptRevisions)
			require.Equal(t, 2, result.SweptVectors)
			require.NotNil(t, result.Sample, "the report has a list, not null")
		})
	}
}

// secondClaimStore answers every claim after the first one with err.
type secondClaimStore struct {
	retiredStore
	err error
}

func (s *secondClaimStore) ClaimVectorCleanup(ctx context.Context, owner string, lease, drain time.Duration) (*domain.VectorCleanupTask, error) {
	if s.claimed {
		return nil, s.err
	}
	return s.retiredStore.ClaimVectorCleanup(ctx, owner, lease, drain)
}

func TestStoppedScanKeepsItsSelection(t *testing.T) {
	failure := errors.New("read failed")
	idx := &recheckIndex{}
	for i := range 3 {
		idx.add(fmt.Sprint("orphan-", i), map[string]string{"doc_id": missingID})
	}
	idx.listed = func(call int) {
		if call == 2 {
			idx.listErr = failure
		}
	}
	result, err := reconcile(t.Context(), idx, nil, idx.deleteNamespace, noDocuments, withoutPause, options{Apply: true, Limit: 10, Page: 1}, &bytes.Buffer{})
	require.ErrorIs(t, err, failure)
	require.Equal(t, 2, result.OrphanVectors)
	require.Equal(t, []string{"vector:orphan-0", "vector:orphan-1"}, result.Sample)
	require.Empty(t, idx.deleted)
}

// The deleted counts must follow the acknowledgments, not the selection.
func TestReconcileCountsAcknowledgedDeletions(t *testing.T) {
	failure := errors.New("delete failed")
	released := errors.New("admission was not paused until the end")
	const otherID = "00000000-0000-4000-8000-000000000003"
	for _, tc := range []struct {
		name                         string
		failAt                       int // the delete request that fails, counting vectors and then namespaces
		pause                        admissionPauser
		want                         error
		vectors, namespaces, skipped int
	}{
		{"every request succeeds", 0, withoutPause, nil, 1000, 2, 1},
		{"the first vectors fail", 1, withoutPause, failure, 0, 0, 1},
		{"the last vectors fail", 2, withoutPause, failure, 999, 0, 1},
		{"the first namespace fails", 3, withoutPause, failure, 1000, 0, 1},
		{"the last namespace fails", 4, withoutPause, failure, 1000, 1, 1},
		{"the pause ends with an error after the deletion", 0, func(ctx context.Context, work func(context.Context) error) error {
			return errors.Join(work(ctx), released)
		}, released, 999, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idx := &recheckIndex{}
			idx.add("completed later", map[string]string{"doc_id": storedID})
			for i := range 1000 {
				idx.add(fmt.Sprint("orphan-", i), map[string]string{"doc_id": missingID})
			}
			idx.counts = map[string]uint32{missingID: 1, otherID: 1}
			states := map[string]documentState{}
			idx.listed = func(call int) {
				if call == 2 {
					states[storedID] = documentState{Status: "completed"}
				}
			}
			requests := 0
			request := func() error {
				requests++
				if requests == tc.failAt {
					return failure
				}
				return nil
			}
			idx.deleteHook = func([]string) error { return request() }
			lookup := func(context.Context, []string) (map[string]documentState, error) { return maps.Clone(states), nil }
			result, err := reconcile(t.Context(), idx, nil, func(context.Context, string) error { return request() }, lookup, tc.pause,
				options{Apply: true, Limit: 2000, Page: 1000}, &bytes.Buffer{})
			require.ErrorIs(t, err, tc.want)
			require.Equal(t, 1001, result.OrphanVectors)
			require.Equal(t, 2, result.OrphanNamespaces)
			require.Equal(t, tc.vectors, result.DeletedVectors)
			require.Equal(t, tc.namespaces, result.DeletedNamespaces)
			require.Equal(t, tc.skipped, result.SkippedVectors)
		})
	}
}
