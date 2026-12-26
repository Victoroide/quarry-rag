package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
)

func TestRunWithoutTheAnswerToItsClaim(t *testing.T) {
	owner := newDatabase(t)
	for name, taken := range map[string]bool{"the upload is due again": false, "another run keeps the upload": true} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, owner, strings.ReplaceAll(name, " ", "-"), false)
			stageUnlinked(t, r, 1)
			var upload string
			require.NoError(t, owner.Pool.QueryRow(t.Context(), `SELECT id::text FROM source_uploads WHERE bucket=$1`, r.bucket.name).Scan(&upload))
			var answer *pgtest.HeldAnswer
			c, err := pgstore.NewClient(t.Context(), owner.Pool.Config().ConnString(), func(config *pgxpool.Config) {
				answer = pgtest.HoldAnswer(config, func(sql string) bool { return strings.Contains(sql, "UPDATE source_uploads u SET state='claimed'") })
			})
			require.NoError(t, err)
			t.Cleanup(c.Pool.Close)
			run := func(c *pgstore.Client) func(context.Context) error {
				return func(ctx context.Context) error {
					report, runErr := reconcileSourceUploads(ctx, c, r.bucket, r.bucket.name, applyOptions())
					if runErr == nil && report.Examined != 1 {
						return errors.New("the upload was not claimed")
					}
					return runErr
				}
			}
			pgtest.LostClaim{
				Run:    run(c),
				Again:  run(owner),
				Table:  "source_uploads",
				Key:    "id",
				Row:    upload,
				Column: "claim",
			}.RequireCleared(t, owner.Pool.Pool, answer, taken)
		})
	}
}
