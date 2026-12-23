package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/pinecone-io/go-pinecone/v5/pinecone"
	"github.com/stretchr/testify/require"
)

// steppedIndex records the reads and deletes of vectors in steps.
type steppedIndex struct {
	recheckIndex
	steps *[]string
}

func (f *steppedIndex) FetchVectors(ctx context.Context, ids []string) (*pinecone.FetchVectorsResponse, error) {
	*f.steps = append(*f.steps, "tags")
	return f.recheckIndex.FetchVectors(ctx, ids)
}

func (f *steppedIndex) DeleteVectorsById(ctx context.Context, ids []string) error { //nolint:revive // Match the SDK method name.
	*f.steps = append(*f.steps, fmt.Sprint("delete ", len(ids)))
	return f.recheckIndex.DeleteVectorsById(ctx, ids)
}

func TestReconcilePausesUploadsForEachDeleteOnly(t *testing.T) {
	for _, tc := range []struct {
		apply bool
		want  []string
	}{
		{false, []string{"tags", "documents", "tags", "documents"}},
		{true, []string{
			"tags", "documents", "tags", "documents",
			"tags", "pause", "documents", "delete 1000", "continue",
			"tags", "pause", "documents", "delete 1", "continue",
		}},
	} {
		t.Run(fmt.Sprint("apply=", tc.apply), func(t *testing.T) {
			var steps []string
			idx := &steppedIndex{steps: &steps}
			for i := range 1001 {
				idx.add(fmt.Sprint("orphan-", i), map[string]string{"doc_id": missingID})
			}
			lookup := func(context.Context, []string) (map[string]documentState, error) {
				steps = append(steps, "documents")
				return nil, nil
			}
			pause := func(ctx context.Context, work func(context.Context) error) error {
				steps = append(steps, "pause")
				defer func() { steps = append(steps, "continue") }()
				return work(ctx)
			}
			_, err := reconcile(t.Context(), idx, nil, idx.deleteNamespace, lookup, pause, options{Apply: tc.apply, Limit: 2000, Page: 1000}, &bytes.Buffer{})
			require.NoError(t, err)
			require.Equal(t, tc.want, steps)
		})
	}
}

func TestReconcileStopsWithoutAPause(t *testing.T) {
	busy := errors.New("admission is busy")
	idx := &recheckIndex{}
	idx.add("orphan", map[string]string{"doc_id": missingID})
	idx.counts = map[string]uint32{missingID: 1}
	_, err := reconcile(t.Context(), idx, nil, idx.deleteNamespace, noDocuments,
		func(context.Context, func(context.Context) error) error { return busy }, options{Apply: true, Limit: 10, Page: 10}, &bytes.Buffer{})
	require.ErrorIs(t, err, busy)
	require.Empty(t, idx.deleted)
	require.Empty(t, idx.namespaces)
}

func TestReconcileDoesNotPauseUploadsForMissingVectors(t *testing.T) {
	idx := &recheckIndex{}
	idx.add("orphan", map[string]string{"doc_id": missingID})
	lookup := func(context.Context, []string) (map[string]documentState, error) {
		idx.gone = true
		return nil, nil
	}
	pause := func(context.Context, func(context.Context) error) error {
		t.Error("uploads were paused without a vector to delete")
		return nil
	}
	result, err := reconcile(t.Context(), idx, nil, idx.deleteNamespace, lookup, pause, options{Apply: true, Limit: 10, Page: 10}, &bytes.Buffer{})
	require.NoError(t, err)
	require.Equal(t, 1, result.SkippedVectors)
}
