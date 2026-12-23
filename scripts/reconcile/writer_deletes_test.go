package main

import (
	"bytes"
	"context"
	"slices"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/pinecone-io/go-pinecone/v5/pinecone"
	"github.com/stretchr/testify/require"
)

// fakeWriterDeletes records the deletes routed to the journaled HTTP path.
type fakeWriterDeletes struct {
	ids        []string
	idSpaces   []string
	namespaces []string
	err        error
}

func (f *fakeWriterDeletes) DeleteIDs(_ context.Context, namespace string, ids []string) error {
	f.idSpaces = append(f.idSpaces, namespace)
	f.ids = append(f.ids, ids...)
	return f.err
}

func (f *fakeWriterDeletes) DeleteAll(_ context.Context, namespace string) error {
	f.namespaces = append(f.namespaces, namespace)
	return f.err
}

// guardedContext carries a writer dispatch, as an operation of the durable
// writer barrier does.
func guardedContext(ctx context.Context) context.Context {
	return domain.WithExternalWriterDispatch(ctx, func(ctx context.Context, _ domain.ExternalWriterTarget, attempt domain.ExternalWriterAttempt) error {
		_, err := attempt(ctx)
		return err
	})
}

func orphanNamespaceIndex() *reconcileFakeIndex {
	return &reconcileFakeIndex{refs: []vectorRef{{ID: "orphan"}}, counts: map[string]uint32{"00000000-0000-0000-0000-000000000001": 1}}
}

func noDocumentStates(context.Context, []string) (map[string]documentState, error) {
	return map[string]documentState{}, nil
}

func TestReconcileRoutesGuardedDeletes(t *testing.T) {
	const namespace = "00000000-0000-0000-0000-000000000001"
	for _, tt := range []struct {
		name    string
		guarded bool
		plane   bool
		routed  bool
	}{
		{"guarded with a delete plane", true, true, true},
		{"guarded without lsn mode", true, false, false},
		{"unguarded with a delete plane", false, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			if tt.guarded {
				ctx = guardedContext(ctx)
			}
			index := orphanNamespaceIndex()
			fake := new(fakeWriterDeletes)
			var writers writerDeletes
			if tt.plane {
				writers = fake
			}
			remove := namespaceDeleter(writers, index.deleteNamespace)
			_, err := reconcile(ctx, index, writers, remove, noDocumentStates, withoutPause, options{Apply: true, Limit: 10, Page: 10}, &bytes.Buffer{})
			require.NoError(t, err)
			if tt.routed {
				require.Equal(t, []string{"orphan"}, fake.ids)
				require.Equal(t, []string{""}, fake.idSpaces)
				require.Equal(t, []string{namespace}, fake.namespaces)
				require.Empty(t, index.deleted)
				require.Empty(t, index.namespaces)
				return
			}
			require.Empty(t, fake.ids)
			require.Empty(t, fake.namespaces)
			require.Equal(t, []string{"orphan"}, index.deleted)
			require.Equal(t, []string{namespace}, index.namespaces)
		})
	}
}

func TestReconcileRoutesSweepDeletes(t *testing.T) {
	fake := new(fakeWriterDeletes)
	client, err := pinecone.NewClient(pinecone.NewClientParams{ApiKey: "test-key"})
	require.NoError(t, err)
	// The connection dials lazily and no request may use it.
	conn, err := client.Index(pinecone.NewIndexConnParams{Host: "127.0.0.1:1"})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	checker := &indexChecker{conn: conn, writers: fake}
	require.NoError(t, checker.DeleteVectorIDs(guardedContext(t.Context()), "revision-space", []string{"a", "b"}))
	require.NoError(t, checker.DeleteVectorIDs(guardedContext(t.Context()), "", nil))
	require.Equal(t, []string{"revision-space"}, fake.idSpaces)
	require.Equal(t, []string{"a", "b"}, fake.ids)
}

func TestReconcileKeepsMetadataUpdatesOnTheSDK(t *testing.T) {
	index := &updateRecorder{}
	fake := new(fakeWriterDeletes)
	_, err := updateReconcileMetadata(guardedContext(t.Context()), index, &pinecone.UpdateVectorsByMetadataRequest{})
	require.NoError(t, err)
	require.Equal(t, 1, index.updates)
	require.Empty(t, slices.Concat(fake.ids, fake.namespaces))
}

type updateRecorder struct{ updates int }

func (r *updateRecorder) UpdateVectorsByMetadata(context.Context, *pinecone.UpdateVectorsByMetadataRequest) (*pinecone.UpdateVectorsByMetadataResponse, error) {
	r.updates++
	return &pinecone.UpdateVectorsByMetadataResponse{}, nil
}

func TestReconcileWriterDeletesSelection(t *testing.T) {
	serverless := &pinecone.Index{Host: "index.example", Spec: &pinecone.IndexSpec{Serverless: &pinecone.ServerlessSpec{}}}
	pod := &pinecone.Index{Host: "index.example", Spec: &pinecone.IndexSpec{Pod: &pinecone.PodSpec{}}}
	orphans := options{Apply: true}
	for _, tt := range []struct {
		name    string
		mode    string
		index   *pinecone.Index
		opts    options
		enabled bool
		failed  bool
	}{
		{"lsn orphan apply", "lsn", serverless, orphans, true, false},
		{"sample mode", "sample", serverless, orphans, false, false},
		{"dry run", "lsn", serverless, options{}, false, false},
		{"scoped backfill", "lsn", serverless, options{Apply: true, BackfillScoped: true}, false, false},
		{"collection backfill", "lsn", serverless, options{Apply: true, BackfillCollections: true}, false, false},
		{"canonical ids", "lsn", serverless, options{Apply: true, CanonicalDocumentIDs: true}, false, false},
		{"superseded", "lsn", serverless, options{Apply: true, SupersededUnrevisioned: true}, false, false},
		{"pod index", "lsn", pod, orphans, false, true},
		{"pod index without lsn", "sample", pod, orphans, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			writers, err := reconcileWriterDeletes(&config.Config{IndexVisibilityMode: tt.mode, PineconeAPIKey: "test-key"}, tt.index, tt.opts)
			if tt.failed {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			if tt.enabled {
				require.NotNil(t, writers)
			} else {
				require.True(t, writers == nil, "an unused plane must be a nil interface")
			}
		})
	}
}
