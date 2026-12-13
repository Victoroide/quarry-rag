package postgres

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// TestActivationBindsTheResolvedCorpus commits, without DATABASE_SCHEMA, a
// vector_state ahead of the corpus once activation holds the target lock. The
// shadow records a settled freeze for the target while the live generation
// stays active in it.
func TestActivationBindsTheResolvedCorpus(t *testing.T) {
	ctx := t.Context()
	target := pineconeGeneration("g2")
	f := newMetadataFixture(t, "corpus")
	_, err := f.owner.RegisterGeneration(ctx, target)
	require.NoError(t, err)
	require.NoError(t, f.owner.FreezeWriters(ctx, target.Name))
	require.NoError(t, f.owner.RecordVerification(ctx, target.Name, "digest", json.RawMessage(`{"passed":true}`)))
	tracer := &stagedStatementTracer{steps: []stagedStatement{{
		match: func(sql string) bool { return strings.HasSuffix(sql, "vector_generations WHERE name=$1 FOR UPDATE") },
		run: func(ctx context.Context) {
			grantExecContext(ctx, t, f.admin, f.roles.sql(counterfeitState))
			grantExecContext(ctx, t, f.admin, f.roles.sql(`UPDATE {writer}.vector_state SET frozen=TRUE,
				frozen_at=now()-interval '1 hour', freeze_generation=$1, legacy_host=''`), target.Name)
		},
	}}}
	require.NoError(t, f.login(t, "", WithQueryTracer(tracer)).ActivateGeneration(ctx, target.Name, "digest", 0))
	require.Equal(t, 1, tracer.fired(), "the target lock must stage the shadow")
	state, err := f.owner.VectorState(ctx)
	require.NoError(t, err)
	require.Equal(t, target.Name, state.Active, "the corpus whose state was locked serves the target")
	row, err := f.owner.Generation(ctx, target.Name)
	require.NoError(t, err)
	require.Equal(t, StateActive, row.State)
	var shadowActive string
	require.NoError(t, f.admin.Pool.QueryRow(ctx, f.roles.sql(`SELECT active_generation FROM {writer}.vector_state`)).Scan(&shadowActive))
	require.Equal(t, LegacyGeneration, shadowActive, "the shadow is never switched")
}

// requireFenceAvailable waits until a refused fence's session has ended and
// its generation lock can be taken again.
func requireFenceAvailable(t *testing.T, c *Client, name string) {
	t.Helper()
	require.Eventually(t, func() bool {
		fence, err := c.FenceGeneration(t.Context(), name)
		if err != nil {
			return false
		}
		fence.Close(t.Context())
		return true
	}, 5*time.Second, 20*time.Millisecond, "a refused fence must release its generation lock")
}

func TestGenerationFenceBindsTheResolvedCorpus(t *testing.T) {
	t.Run("a state shadow is refused and the lock released", func(t *testing.T) {
		f := newMetadataFixture(t, "corpus")
		f.exec(t, counterfeitState)
		_, err := f.login(t, "").FenceGeneration(t.Context(), "g2")
		require.ErrorContains(t, err, "vector writer gate and state resolve to different schemas")
		requireFenceAvailable(t, f.owner, "g2")
	})
	t.Run("a schema without the writer gate keeps search path resolution", func(t *testing.T) {
		dsn := startTestDatabase(t)
		admin := migrationTestClient(t, dsn)
		require.NoError(t, admin.RunMigrations(t.Context()))
		// Only pg_catalog on the path: neither the gate nor the state resolves,
		// which admission also treats as a schema older than the gate.
		hidden := migrationTestClient(t, dsn, writerFixtureSearchPath("pg_catalog"))
		fence, err := hidden.FenceGeneration(t.Context(), "g2")
		require.NoError(t, err)
		defer fence.Close(t.Context())
		require.Empty(t, fence.prefix)
		_, err = fence.BeginVerification(t.Context())
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, "42P01", pgErr.Code, "no corpus resolves, so the operation still fails")
	})
	t.Run("cancellation during resolution releases the lock", func(t *testing.T) {
		f := newMetadataFixture(t, "corpus")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		tracer := &stagedStatementTracer{steps: []stagedStatement{{
			match: func(sql string) bool { return strings.Contains(sql, "to_regprocedure('vector_writer_state()')") },
			run:   func(context.Context) { cancel() },
		}}}
		_, err := f.login(t, "", WithQueryTracer(tracer)).FenceGeneration(ctx, "g2")
		require.ErrorIs(t, err, context.Canceled)
		requireFenceAvailable(t, f.owner, "g2")
	})
	t.Run("a bound fence keeps the metadata schema", func(t *testing.T) {
		f := newMetadataFixture(t, "Mixed Metadata")
		fence, err := f.login(t, "Mixed Metadata").FenceGeneration(t.Context(), "g2")
		require.NoError(t, err)
		defer fence.Close(t.Context())
		require.Equal(t, `"Mixed Metadata".`, fence.prefix)
	})
	t.Run("verification records and revokes approval in the corpus", func(t *testing.T) {
		ctx := t.Context()
		target := pineconeGeneration("g2")
		f := newMetadataFixture(t, "corpus")
		_, err := f.owner.RegisterGeneration(ctx, target)
		require.NoError(t, err)
		require.NoError(t, f.owner.FreezeWriters(ctx, target.Name))
		f.exec(t, shadowRegistryCopy)
		control := f.login(t, "")
		require.NoError(t, control.RecordVerification(ctx, target.Name, "digest", json.RawMessage(`{"passed":true}`)))
		row, err := f.owner.Generation(ctx, target.Name)
		require.NoError(t, err)
		require.Equal(t, StateVerified, row.State)
		f.exec(t, `UPDATE {writer}.vector_generations SET state='verified', corpus_digest='digest', verified_at=now() WHERE name='g2'`)
		fence, err := control.FenceGeneration(ctx, target.Name)
		require.NoError(t, err)
		_, err = fence.BeginVerification(ctx)
		fence.Close(ctx)
		require.NoError(t, err)
		row, err = f.owner.Generation(ctx, target.Name)
		require.NoError(t, err)
		require.Equal(t, StateStaging, row.State, "the corpus approval is revoked")
		var shadowState string
		require.NoError(t, f.admin.Pool.QueryRow(ctx, f.roles.sql(`SELECT state FROM {writer}.vector_generations WHERE name='g2'`)).Scan(&shadowState))
		require.Equal(t, StateVerified, shadowState)
	})
	t.Run("target writes mark the corpus registry", func(t *testing.T) {
		ctx := t.Context()
		target := pineconeGeneration("g2")
		f := newMetadataFixture(t, "corpus")
		_, err := f.owner.RegisterGeneration(ctx, target)
		require.NoError(t, err)
		f.exec(t, shadowRegistryCopy)
		fence, err := f.login(t, "").FenceGeneration(ctx, target.Name)
		require.NoError(t, err)
		defer fence.Close(ctx)
		require.NoError(t, fence.Write(ctx, func() error {
			row, rowErr := f.owner.Generation(ctx, target.Name)
			require.NoError(t, rowErr)
			require.True(t, row.PendingWrite, "the pending write is recorded in the corpus")
			return nil
		}))
		require.NoError(t, fence.RequireAcknowledged(ctx, uuid.Nil))
		row, err := f.owner.Generation(ctx, target.Name)
		require.NoError(t, err)
		require.False(t, row.PendingWrite)
		var shadowPending bool
		require.NoError(t, f.admin.Pool.QueryRow(ctx, f.roles.sql(`SELECT pending_write FROM {writer}.vector_generations WHERE name='g2'`)).Scan(&shadowPending))
		require.False(t, shadowPending)
	})
	t.Run("activation counts running jobs in the corpus", func(t *testing.T) {
		ctx := t.Context()
		f := newMetadataFixture(t, "corpus")
		accepted, err := f.owner.AcceptDocument(ctx, jobsRequest("running"))
		require.NoError(t, err)
		require.Equal(t, domain.AcceptAccepted, accepted.Outcome)
		job, err := f.owner.ClaimJob(ctx, "worker", time.Minute, 5)
		require.NoError(t, err)
		require.NotNil(t, job)
		_, err = f.owner.RegisterGeneration(ctx, stagingGeneration("g2"))
		require.NoError(t, err)
		require.NoError(t, f.owner.FreezeWriters(ctx, "g2"))
		require.NoError(t, f.owner.RecordVerification(ctx, "g2", "digest", json.RawMessage(`{"passed":true}`)))
		f.exec(t, `CREATE TABLE {writer}.ingest_jobs (LIKE corpus.ingest_jobs);
			CREATE TABLE {writer}.document_deletions (LIKE corpus.document_deletions);
			GRANT SELECT ON {writer}.ingest_jobs, {writer}.document_deletions TO {writer}`)
		var quiesceErr *ActivationQuiesceError
		require.ErrorAs(t, f.login(t, "").ActivateGeneration(ctx, "g2", "digest", 0), &quiesceErr)
		require.EqualValues(t, 1, quiesceErr.Quiesce.RunningJobs)
		state, err := f.owner.VectorState(ctx)
		require.NoError(t, err)
		require.Equal(t, LegacyGeneration, state.Active)
	})
}

func TestWriterThawBindsTheResolvedCorpus(t *testing.T) {
	frozenVerified := func(t *testing.T) metadataFixture {
		t.Helper()
		f := newMetadataFixture(t, "corpus")
		_, err := f.owner.RegisterGeneration(t.Context(), pineconeGeneration("g2"))
		require.NoError(t, err)
		require.NoError(t, f.owner.FreezeWriters(t.Context(), "g2"))
		require.NoError(t, f.owner.RecordVerification(t.Context(), "g2", "digest", json.RawMessage(`{"passed":true}`)))
		return f
	}
	t.Run("thaw revokes verifications in the corpus", func(t *testing.T) {
		ctx := t.Context()
		f := frozenVerified(t)
		f.exec(t, shadowRegistryCopy)
		require.NoError(t, f.login(t, "").ThawWriters(ctx))
		state, err := f.owner.VectorState(ctx)
		require.NoError(t, err)
		require.False(t, state.Frozen)
		row, err := f.owner.Generation(ctx, "g2")
		require.NoError(t, err)
		require.Equal(t, StateStaging, row.State)
		var shadowState string
		require.NoError(t, f.admin.Pool.QueryRow(ctx, f.roles.sql(`SELECT state FROM {writer}.vector_generations WHERE name='g2'`)).Scan(&shadowState))
		require.Equal(t, StateVerified, shadowState)
	})
	t.Run("a state shadow is refused and the corpus stays frozen", func(t *testing.T) {
		ctx := t.Context()
		f := frozenVerified(t)
		f.exec(t, counterfeitState)
		require.ErrorContains(t, f.login(t, "").ThawWriters(ctx), "vector writer gate and state resolve to different schemas")
		state, err := f.owner.VectorState(ctx)
		require.NoError(t, err)
		require.True(t, state.Frozen)
	})
	t.Run("a state that moves before the fence is refused", func(t *testing.T) {
		ctx := t.Context()
		f := frozenVerified(t)
		tracer := &stagedStatementTracer{steps: []stagedStatement{{
			match: func(sql string) bool { return strings.Contains(sql, "pg_try_advisory_lock") },
			run:   func(ctx context.Context) { grantExecContext(ctx, t, f.admin, f.roles.sql(counterfeitState)) },
		}}}
		require.ErrorContains(t, f.login(t, "", WithQueryTracer(tracer)).ThawWriters(ctx), "vector writer gate and state resolve to different schemas")
		require.Equal(t, 1, tracer.fired())
		state, err := f.owner.VectorState(ctx)
		require.NoError(t, err)
		require.True(t, state.Frozen)
	})
}

// TestGenerationStatementsNameTheResolvedSchema runs a full generation cycle
// without DATABASE_SCHEMA and requires every statement that names the vector
// state, the generation registry, the fixtures, the jobs or the deletions to
// qualify it.
func TestGenerationStatementsNameTheResolvedSchema(t *testing.T) {
	ctx := t.Context()
	target := pineconeGeneration("g2")
	f := newMetadataFixture(t, "Mixed Metadata")
	_, err := f.owner.RegisterGeneration(ctx, target)
	require.NoError(t, err)
	tracer := &metadataStatementTracer{}
	control := f.login(t, "", WithQueryTracer(tracer))
	require.NoError(t, control.FreezeWriters(ctx, target.Name))
	fence, err := control.FenceGeneration(ctx, target.Name)
	require.NoError(t, err)
	require.NoError(t, fence.Write(ctx, func() error { return nil }))
	require.NoError(t, fence.RequireAcknowledged(ctx, uuid.Nil))
	frozenAt, err := fence.BeginVerification(ctx)
	require.NoError(t, err)
	require.NoError(t, fence.RecordVerification(ctx, frozenAt, "digest", json.RawMessage(`{"passed":true}`)))
	fence.Close(ctx)
	require.NoError(t, control.ActivateGeneration(ctx, target.Name, "digest", 0))
	require.NoError(t, control.ThawWriters(ctx))
	unqualified := regexp.MustCompile(`\b(FROM|UPDATE|INTO|JOIN)\s+(vector_state|vector_generations|evaluation_fixtures|ingest_jobs|document_deletions)\b`)
	statements := tracer.snapshot()
	require.NotEmpty(t, statements)
	for _, statement := range statements {
		require.NotRegexp(t, unqualified, statement)
	}
}
