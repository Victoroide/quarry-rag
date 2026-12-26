package cleanup

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
)

type failingObjects struct{ err error }

func (o failingObjects) Delete(context.Context, string) error { return o.err }

func TestReservationWithoutTheAnswerToItsCommit(t *testing.T) {
	dsn := pgtest.Start(t)
	connect := func(t *testing.T, options ...pgstore.Option) *pgstore.Client {
		t.Helper()
		c, err := pgstore.NewClient(t.Context(), dsn, options...)
		require.NoError(t, err)
		t.Cleanup(c.Pool.Close)
		return c
	}
	owner := connect(t)
	require.NoError(t, owner.RunMigrations(t.Context()))
	targets := Targets{SourceBucket: "originals"}
	insert := func(t *testing.T) domain.DocumentID {
		t.Helper()
		id := domain.DocumentID(uuid.NewString())
		key := "documents/" + string(id)
		require.NoError(t, owner.InsertDocument(t.Context(), domain.Document{ID: id, S3Key: &key}))
		return id
	}
	claim := func(c *pgstore.Client, id domain.DocumentID) pgtest.LostClaim {
		remove := func(c *pgstore.Client) func(context.Context) error {
			return func(ctx context.Context) error {
				return RemoveLegacy(ctx, c, nil, &recordingObjects{}, targets, id)
			}
		}
		return pgtest.LostClaim{
			Run:    remove(c),
			Again:  remove(owner),
			Table:  "document_deletions",
			Key:    "document_id",
			Row:    string(id),
			Column: "claim",
		}
	}
	for name, taken := range map[string]bool{"the reservation is free again": false, "another one keeps the reservation": true} {
		t.Run(name, func(t *testing.T) {
			var answer *pgtest.HeldAnswer
			c := connect(t, func(config *pgxpool.Config) {
				answer = pgtest.HoldAnswer(config, func(sql string) bool { return strings.EqualFold(sql, "commit") })
			})
			claim(c, insert(t)).RequireCleared(t, owner.Pool.Pool, answer, taken)
		})
	}
	t.Run("the commit of the first reservation still runs", func(t *testing.T) {
		claim(connect(t, pgtest.KeepCommits), insert(t)).RequireClearedAfterCommit(t, owner.Pool.Pool)
	})
	interrupted := func(t *testing.T) domain.DocumentID {
		t.Helper()
		id := insert(t)
		unavailable := failingObjects{errors.New("the bucket is not available")}
		require.ErrorIs(t, RemoveLegacy(t.Context(), owner, nil, unavailable, targets, id), unavailable.err)
		return id
	}
	t.Run("the commit of a resumed reservation still runs", func(t *testing.T) {
		claim(connect(t, pgtest.KeepCommits), interrupted(t)).RequireClearedAfterCommit(t, owner.Pool.Pool)
	})
	t.Run("the commit of a reservation without its document still runs", func(t *testing.T) {
		id := interrupted(t)
		_, err := owner.Pool.Exec(t.Context(), `DELETE FROM documents WHERE id=$1`, string(id))
		require.NoError(t, err)
		claim(connect(t, pgtest.KeepCommits), id).RequireClearedAfterCommit(t, owner.Pool.Pool)
	})
}

func TestReleaseHeldWhileTheCommitOfItsClaimRuns(t *testing.T) {
	dsn := pgtest.Start(t)
	connect := func(options ...pgstore.Option) *pgstore.Client {
		c, err := pgstore.NewClient(t.Context(), dsn, options...)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, c.Close(context.Background())) })
		return c
	}
	owner := connect()
	require.NoError(t, owner.RunMigrations(t.Context()))
	id, incarnation := uuid.NewString(), uuid.NewString()
	// Only the source object of this deletion is left to remove.
	_, err := owner.Pool.Exec(t.Context(), `INSERT INTO document_deletions
		(document_id,incarnation,kind,vector_mode,vector_index,source_bucket,source_key,step,held)
		VALUES ($1,$2,'legacy_reservation','legacy','retired-index','originals','document-source',2,TRUE)`, id, incarnation)
	require.NoError(t, err)

	objects := &recordingObjects{}
	release := func(c *pgstore.Client) func(context.Context) error {
		cleaner := &Cleaner{metadata: c, objects: objects, targets: Targets{SourceBucket: "originals", VectorIndex: "retired-index"}}
		return func(ctx context.Context) error { return cleaner.ReleaseHeld(ctx, id, incarnation) }
	}
	pgtest.LostClaim{
		Run:    release(connect(pgtest.KeepCommits)),
		Again:  release(owner),
		Table:  "document_deletions",
		Key:    "document_id",
		Row:    id,
		Column: "claim",
	}.RequireClearedAfterCommit(t, owner.Pool.Pool)
	require.Equal(t, []string{"document-source"}, objects.keys, "only the repeated release removes the source")
}
