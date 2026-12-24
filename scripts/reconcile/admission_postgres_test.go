package main

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/stretchr/testify/require"
)

// An upload that arrives while a delete request is on its way must not be accepted
// before the answer, because it writes the same vector IDs again.
func TestReconcileKeepsUploadsOutDuringADelete(t *testing.T) {
	for _, tc := range []struct {
		name, id string
		outcome  domain.AcceptOutcome
	}{
		{"failed document", storedID, domain.AcceptRequeued},
		{"missing document", missingID, domain.AcceptAccepted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pg, err := pgstore.NewClient(t.Context(), pgtest.Start(t))
			require.NoError(t, err)
			t.Cleanup(pg.Pool.Close)
			require.NoError(t, pg.RunMigrations(t.Context()))
			upload := func(id string) (domain.AcceptResult, error) {
				return pg.AcceptDocument(context.WithoutCancel(t.Context()), domain.AcceptRequest{
					Document:    domain.Document{ID: domain.DocumentID(id), Content: "synthetic"},
					Fingerprint: "synthetic", CallerSupplied: true, MaxPending: 10,
				})
			}
			_, err = upload(storedID)
			require.NoError(t, err)
			_, err = pg.Pool.Exec(t.Context(), `WITH ended AS (DELETE FROM ingest_jobs) UPDATE documents SET status='failed'`)
			require.NoError(t, err)

			type answer struct {
				result domain.AcceptResult
				err    error
			}
			accepted := make(chan answer, 1)
			idx := &recheckIndex{}
			idx.add("untagged", map[string]string{"doc_id": tc.id})
			idx.deleteHook = func([]string) error {
				go func() {
					result, acceptErr := upload(tc.id)
					accepted <- answer{result, acceptErr}
				}()
				deadline := time.Now().Add(3 * time.Second)
				for time.Now().Before(deadline) {
					select {
					case got := <-accepted:
						accepted <- got
						t.Errorf("the upload was accepted before the delete request was answered: %+v", got)
						return nil
					default:
					}
					var waiting bool
					if queryErr := pg.Pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype='advisory' AND NOT granted
						AND database=(SELECT oid FROM pg_database WHERE datname=current_database()))`).Scan(&waiting); queryErr != nil {
						return queryErr
					}
					if waiting {
						return nil
					}
				}
				t.Error("the upload neither waited nor finished")
				return nil
			}
			lookup := func(ctx context.Context, ids []string) (map[string]documentState, error) {
				return lookupDocuments(ctx, pg, ids, true)
			}
			_, err = reconcile(t.Context(), idx, nil, idx.deleteNamespace, lookup, pg.WithAdmissionPaused, options{Apply: true, Limit: 10, Page: 10}, &bytes.Buffer{})
			require.NoError(t, err)
			got := <-accepted
			require.NoError(t, got.err)
			require.Equal(t, tc.outcome, got.result.Outcome, "the upload continues after the deletion")
		})
	}
}
