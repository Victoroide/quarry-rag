package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

const foreignNamespace = "00000000-0000-4000-8000-0000000000f1"

// sharedIndex has known vectors of a stored document, unknown ones without a document and
// tracked ones, whose document is gone while the database still records their revision.
func sharedIndex(known, unknown, tracked int) (*recheckIndex, documentLookup) {
	const trackedID = "00000000-0000-4000-8000-0000000000f2"
	idx := &recheckIndex{}
	for i := range known {
		idx.add(fmt.Sprint("known-", i), map[string]string{"doc_id": storedID})
	}
	for i := range unknown {
		idx.add(fmt.Sprint("unknown-", i), map[string]string{"doc_id": missingID})
	}
	for i := range tracked {
		idx.add(fmt.Sprint("tracked-", i), map[string]string{"doc_id": trackedID, "revision_id": "revision"})
	}
	return idx, func(context.Context, []string) (map[string]documentState, error) {
		return map[string]documentState{
			storedID:  {Status: "completed"},
			trackedID: {TrackedRevisions: map[string]bool{"revision": true}},
		}, nil
	}
}

func TestReconcileStopsAtTheIndexOfAnotherInstallation(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		known, unknown, tracked int
		namespace               uint32
		warned                  bool
	}{
		{name: "half of the vectors are unknown", known: 50, unknown: 50},
		{name: "more than half are unknown", known: 50, unknown: 51, warned: true},
		{name: "an empty database", unknown: 100, warned: true},
		{name: "too few vectors to tell", unknown: 99},
		{name: "vectors that wait for their clean-up are known", unknown: 50, tracked: 60},
		{name: "a namespace of an unknown document", known: 50, namespace: 60, warned: true},
	} {
		for _, opts := range []options{
			{Limit: 1000, Page: 100},
			{Limit: 1000, Page: 100, Apply: true},
			{Limit: 1000, Page: 100, Apply: true, ConfirmIndexOwned: true},
		} {
			t.Run(fmt.Sprintf("%s apply=%t confirmed=%t", tc.name, opts.Apply, opts.ConfirmIndexOwned), func(t *testing.T) {
				idx, lookup := sharedIndex(tc.known, tc.unknown, tc.tracked)
				if tc.namespace > 0 {
					idx.counts = map[string]uint32{foreignNamespace: tc.namespace, "other": 1000}
				}
				store := &retiredStore{task: domain.VectorCleanupTask{RevisionID: "revision", DocumentID: storedID, VectorIDs: []string{"retired"}, State: "pending"}}
				result, err := reconcileRevisions(t.Context(), store, &stubbornVectors{}, idx, nil, idx.deleteNamespace, lookup, withoutPause, opts, sweepSettings{}, &bytes.Buffer{})

				require.Equal(t, tc.known+tc.unknown+tc.tracked+int(tc.namespace), result.Scanned)
				require.Equal(t, tc.unknown+int(tc.namespace), result.WithoutDocument)
				require.Equal(t, tc.unknown, result.OrphanVectors)
				if tc.warned {
					for _, part := range []string{"another installation", "DATABASE_URL", "DATABASE_SCHEMA", "-confirm-index-owned"} {
						require.Contains(t, result.Warning, part)
					}
				} else {
					require.Empty(t, result.Warning)
				}
				if tc.warned && opts.Apply && !opts.ConfirmIndexOwned {
					require.ErrorIs(t, err, errForeignIndex)
				} else {
					require.NoError(t, err)
				}
				if !opts.Apply || errors.Is(err, errForeignIndex) {
					require.Empty(t, store.abandonedAges, "no revision is retired")
					require.False(t, store.claimed, "no retired revision is swept")
					require.Empty(t, idx.deleted)
					require.Empty(t, idx.namespaces)
					return
				}
				require.True(t, store.claimed)
				require.Len(t, idx.deleted, tc.unknown)
				require.Equal(t, tc.namespace > 0, len(idx.namespaces) == 1)
			})
		}
	}
}

// Repeated runs with a small limit must not empty the index of another installation.
func TestASmallLimitDoesNotHideAnotherInstallation(t *testing.T) {
	for _, page := range []int{7, 100, 1000} {
		t.Run(fmt.Sprint("page=", page), func(t *testing.T) {
			idx, lookup := sharedIndex(0, 1000, 0)
			store := &retiredStore{}
			run := func(opts options) (report, error) {
				return reconcileRevisions(t.Context(), store, &stubbornVectors{}, idx, nil, idx.deleteNamespace, lookup, withoutPause, opts, sweepSettings{}, &bytes.Buffer{})
			}
			result, err := run(options{Apply: true, Limit: 50, Page: page})
			require.ErrorIs(t, err, errForeignIndex)
			require.Equal(t, 100, result.Scanned, "the scan reads no more than it needs")
			require.Equal(t, 50, result.OrphanVectors)
			require.Empty(t, idx.deleted)

			_, err = run(options{Apply: true, ConfirmIndexOwned: true, Limit: 50, Page: page})
			require.NoError(t, err)
			require.Len(t, idx.deleted, 50, "the limit still bounds the deletion")
		})
	}
}

// The sweep and the orphans share one limit, although the scan comes first.
func TestSweptVectorsLowerTheLimitOfTheOrphans(t *testing.T) {
	idx, lookup := sharedIndex(5, 4, 0)
	idx.counts = map[string]uint32{foreignNamespace: 1}
	store := &retiredStore{task: domain.VectorCleanupTask{RevisionID: "revision", DocumentID: storedID, VectorIDs: []string{"a", "b"}, State: "pending"}}
	result, err := reconcileRevisions(t.Context(), store, &stubbornVectors{}, idx, nil, idx.deleteNamespace, lookup, withoutPause,
		options{Apply: true, Limit: 5, Page: 5}, sweepSettings{}, &bytes.Buffer{})
	require.NoError(t, err)
	require.Equal(t, 2, result.SweptVectors)
	require.Equal(t, 3, result.OrphanVectors)
	require.Equal(t, []string{"unknown-0", "unknown-1", "unknown-2"}, idx.deleted)
	require.Zero(t, result.OrphanNamespaces)
	require.Empty(t, idx.namespaces)
}

func TestFailedScanDeletesNothing(t *testing.T) {
	failure := errors.New("read failed")
	store := &retiredStore{task: domain.VectorCleanupTask{RevisionID: "revision", VectorIDs: []string{"a"}, State: "pending"}}
	idx := &reconcileFakeIndex{statsErr: failure}
	result, err := reconcileRevisions(t.Context(), store, &stubbornVectors{}, idx, nil, idx.deleteNamespace, noDocuments, withoutPause,
		options{Apply: true, Limit: 10, Page: 5}, sweepSettings{}, &bytes.Buffer{})
	require.ErrorIs(t, err, failure)
	require.NotNil(t, result.Sample, "the report has a list, not null")
	require.Empty(t, store.abandonedAges)
	require.False(t, store.claimed)
}
