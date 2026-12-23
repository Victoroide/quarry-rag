package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
)

func generationProfile() domain.EmbeddingProfile {
	return domain.EmbeddingProfile{
		Provider: domain.EmbeddingProviderBedrock, Model: "amazon.titan-embed-text-v2:0", ModelRevision: "2024-04",
		Dimensions: 3, Metric: domain.MetricCosine, ExtractionChunkVersion: "chunk-1",
	}
}

func stagingGeneration(name string) Generation {
	return Generation{Name: name, Store: "postgres", Target: VectorTable(name), Profile: generationProfile(), Origin: OriginRecorded}
}

func TestGenerationNamesAndTables(t *testing.T) {
	for _, name := range []string{"legacy", "g2", "next_gen_1", "a23456789012345678901234"} {
		require.True(t, ValidGenerationName(name), name)
	}
	for _, name := range []string{"", "2g", "G2", "g-2", "g 2", "a234567890123456789012345", "g;drop", "g\n"} {
		require.False(t, ValidGenerationName(name), name)
	}
	require.Equal(t, "chunk_vectors", VectorTable(LegacyGeneration))
	require.Equal(t, "chunk_vectors_g2", VectorTable("g2"))
}

func TestVectorStateDefaultsToOpenLegacy(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	state, err := c.VectorState(t.Context())
	require.NoError(t, err)
	require.Equal(t, VectorState{Active: LegacyGeneration}, state)
	require.NoError(t, c.WritersOpen(t.Context()))
}

const (
	activeCleanupFrozenConstraint = "vector_state_active_cleanup_frozen"
	activeCleanupSenderConstraint = "vector_state_active_cleanup_sender"
)

func requireActiveCleanupConstraint(t *testing.T, err error, constraint string) {
	t.Helper()
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "23514", pgErr.Code, pgErr.Message)
	require.Equal(t, constraint, pgErr.ConstraintName)
}

func TestMigrateActiveCleanupSender(t *testing.T) {
	parallelDatabaseTest(t)
	ctx := t.Context()
	ids := []string{"00000000000040008000000000000002", "00000000000040008000000000000001"}
	const oldReserve = `UPDATE vector_state SET active_cleanup_ids=$3, active_cleanup_reservation=gen_random_uuid()
		WHERE ` + activeCleanupEpoch + ` AND active_cleanup_reservation IS NULL RETURNING active_cleanup_reservation`
	const oldClear = `UPDATE vector_state SET active_cleanup_ids=NULL, active_cleanup_reservation=NULL
		WHERE ` + activeCleanupEpoch + ` AND active_cleanup_reservation=$3 AND active_cleanup_ids=$4`
	type fixture struct {
		client      *Client
		before      VectorState
		reservation uuid.UUID
	}
	var fixtures []fixture
	for range 2 {
		dsn := startTestDatabase(t)
		admin := migrationTestClient(t, dsn)
		grantExec(t, admin, `CREATE SCHEMA cleanup_migration`)
		client, err := NewClient(ctx, dsn, func(cfg *pgxpool.Config) {
			cfg.ConnConfig.RuntimeParams["search_path"] = "cleanup_migration,public"
		})
		require.NoError(t, err)
		t.Cleanup(client.Pool.Close)
		applyMigrationsExcept(t, client, 42)
		grantExec(t, admin, `CREATE TABLE public.vector_state (sentinel INTEGER)`)
		require.NoError(t, client.PinVectorGeneration(ctx, LegacyGeneration, "pinecone", "corpus", "corpus-host", generationProfile()))
		require.NoError(t, client.FreezeWriters(ctx, LegacyGeneration))
		state, err := client.VectorState(ctx)
		require.NoError(t, err)
		require.NotNil(t, state.FrozenAt)
		var reservation uuid.UUID
		require.NoError(t, client.Pool.QueryRow(ctx, oldReserve, state.Active, *state.FrozenAt, ids).Scan(&reservation))
		fixtures = append(fixtures, fixture{client, state, reservation})
	}
	readSender := func(f fixture) uuid.UUID {
		t.Helper()
		var sender, gotReservation uuid.UUID
		var gotIDs []string
		require.NoError(t, f.client.Pool.QueryRow(ctx, `SELECT active_cleanup_sender, active_cleanup_reservation,
			active_cleanup_ids FROM vector_state WHERE singleton`).Scan(&sender, &gotReservation, &gotIDs))
		require.Equal(t, f.reservation, gotReservation)
		require.Equal(t, ids, gotIDs)
		require.NotEqual(t, uuid.Nil, sender)
		return sender
	}
	require.NoError(t, fixtures[0].client.RunMigrations(ctx))
	_, err := fixtures[1].client.Pool.Exec(ctx, `SELECT active_cleanup_sender FROM vector_state`)
	requireSQLState(t, err, "42703")
	require.NoError(t, fixtures[1].client.RunMigrations(ctx))
	require.NotEqual(t, readSender(fixtures[0]), readSender(fixtures[1]))
	for _, f := range fixtures {
		sender := readSender(f)
		require.NoError(t, f.client.RunMigrations(ctx))
		require.Equal(t, sender, readSender(f))
		_, err := f.client.Pool.Exec(ctx, `SELECT active_cleanup_sender FROM public.vector_state`)
		requireSQLState(t, err, "42703")
		after, err := f.client.VectorState(ctx)
		require.NoError(t, err)
		require.Equal(t, f.before, after)
		require.NoError(t, f.client.PinExistingVectorGeneration(ctx, LegacyGeneration, "pinecone", "corpus", "corpus-host", generationProfile()))
		_, err = f.client.Pool.Exec(ctx, oldClear, after.Active, *after.FrozenAt, f.reservation, ids)
		requireActiveCleanupConstraint(t, err, activeCleanupSenderConstraint)
		require.ErrorContains(t, f.client.ThawWriters(ctx), "pending active vector cleanup")
		_, err = f.client.Pool.Exec(ctx, `UPDATE vector_state SET active_cleanup_sender=gen_random_uuid()`)
		requireSQLState(t, err, "55000")
		grantExec(t, f.client, `UPDATE vector_state SET active_cleanup_ids=NULL, active_cleanup_reservation=NULL, active_cleanup_sender=NULL`)
		_, err = f.client.Pool.Exec(ctx, oldReserve, after.Active, *after.FrozenAt, ids)
		requireActiveCleanupConstraint(t, err, activeCleanupSenderConstraint)
	}
}

func activeCleanupJournalClients(t *testing.T) (owner, operator, reader *Client) {
	t.Helper()
	dsn := startTestDatabase(t)
	admin := migrationTestClient(t, dsn)
	ctx := t.Context()
	roles := newGrantRoles(t, dsn, "cleanup_operator", "cleanup_reader")
	role := roles.name("cleanup_operator")
	grantExec(t, admin, roles.sql(`CREATE SCHEMA vector_maintenance;
		CREATE ROLE {cleanup_operator} LOGIN PASSWORD 'fixture-password';
		CREATE ROLE {cleanup_reader} LOGIN PASSWORD 'fixture-password'`))
	client := func(user string) *Client {
		c, err := NewClient(ctx, dsn, func(cfg *pgxpool.Config) {
			cfg.ConnConfig.RuntimeParams["search_path"] = "vector_maintenance,public"
			if user != "" {
				cfg.ConnConfig.User = user
				cfg.ConnConfig.Password = "fixture-password"
			}
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, c.Close(context.WithoutCancel(ctx))) })
		return c
	}
	owner, operator, reader = client(""), client(role), client(roles.name("cleanup_reader"))
	require.NoError(t, owner.RunMigrations(ctx))
	grantExec(t, owner, roles.sql(`GRANT USAGE ON SCHEMA vector_maintenance TO {cleanup_operator};
		GRANT SELECT, UPDATE ON vector_state TO {cleanup_operator};
		GRANT USAGE ON SCHEMA vector_maintenance TO {cleanup_reader};
		GRANT SELECT ON vector_state TO {cleanup_reader};
		GRANT SELECT ON vector_generations, ingest_jobs, document_deletions TO {cleanup_operator};
		GRANT EXECUTE ON FUNCTION vector_writer_state() TO {cleanup_operator}`))
	var allowed bool
	require.NoError(t, owner.Pool.QueryRow(ctx, `SELECT has_function_privilege($1, 'guard_active_cleanup_state()', 'EXECUTE')`, role).Scan(&allowed))
	require.False(t, allowed)
	return owner, operator, reader
}

func checkActiveCleanupJournalConstraints(t *testing.T, operator *Client, ids []string, sender uuid.UUID) {
	t.Helper()
	reservation, zero := uuid.New(), uuid.Nil
	for _, tc := range []struct {
		name        string
		ids         []string
		reservation *uuid.UUID
		sender      *uuid.UUID
		constraint  string
	}{
		{"ids_without_reservation", ids, nil, nil, activeCleanupFrozenConstraint},
		{"sender_without_reservation", nil, nil, &sender, activeCleanupSenderConstraint},
		{"reservation_without_sender", ids, &reservation, nil, activeCleanupSenderConstraint},
		{"zero_sender", ids, &reservation, &zero, activeCleanupSenderConstraint},
		{"missing_ids", nil, &reservation, &sender, activeCleanupFrozenConstraint},
		{"empty_ids", []string{}, &reservation, &sender, activeCleanupFrozenConstraint},
		{"oversize_ids", slices.Repeat(ids[:1], 1001), &reservation, &sender, activeCleanupFrozenConstraint},
		{"zero_reservation", ids, &zero, &sender, activeCleanupFrozenConstraint},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			tx, err := operator.Pool.Begin(ctx)
			require.NoError(t, err)
			defer func() { require.NoError(t, tx.Rollback(context.WithoutCancel(ctx))) }()
			_, err = tx.Exec(ctx, `UPDATE vector_state SET active_cleanup_ids=$1::text[],
				active_cleanup_reservation=$2::uuid, active_cleanup_sender=$3::uuid WHERE singleton`,
				tc.ids, tc.reservation, tc.sender)
			requireActiveCleanupConstraint(t, err, tc.constraint)
		})
	}
}

func TestFrozenActiveCleanupJournal(t *testing.T) {
	parallelDatabaseTest(t)
	const target, host = "corpus", "corpus-host"
	profile := generationProfile()
	ids := []string{"00000000000040008000000000000001", "00000000000040008000000000000002"}
	for _, generation := range []string{LegacyGeneration, "registered"} {
		t.Run(generation, func(t *testing.T) {
			ctx := t.Context()
			owner, operator, reader := activeCleanupJournalClients(t)
			sender := uuid.New()
			require.NoError(t, owner.PinVectorGeneration(ctx, LegacyGeneration, "pinecone", target, host, profile))
			if generation != LegacyGeneration {
				grantExec(t, owner, `INSERT INTO vector_generations(name,store,target,host,profile,profile_hash,profile_origin,state)
					VALUES($1,'pinecone',$2,$3,'{}',$4,'recorded','active')`, generation, target, host, profile.Hash())
				grantExec(t, owner, `UPDATE vector_state SET active_generation=$1, active_profile_hash=$2`, generation, profile.Hash())
			}
			grantExec(t, owner, insertRegistryRow, "other", "pinecone", "other-index", "other-host", "staging")
			require.NoError(t, owner.FreezeWriters(ctx, "other"))
			fence, err := operator.FenceGeneration(ctx, generation)
			require.NoError(t, err)
			defer fence.Close(ctx)
			_, err = fence.ReserveActiveCleanup(ctx, time.Now(), target, host, profile, ids, sender)
			require.Error(t, err)
			require.NoError(t, owner.ThawWriters(ctx))
			require.NoError(t, owner.FreezeWriters(ctx, generation))
			state, err := operator.VectorState(ctx)
			require.NoError(t, err)
			require.NotNil(t, state.FrozenAt)
			epoch := *state.FrozenAt
			_, err = owner.FenceGeneration(ctx, generation)
			require.ErrorContains(t, err, "another operation owns")
			quiet, err := operator.WriterQuiesce(ctx, domain.WriteRequestTimeout)
			require.NoError(t, err)
			require.False(t, quiet.Quiet())
			_, err = fence.ReserveActiveCleanup(ctx, epoch.Add(-time.Second), target, host, profile, ids, sender)
			require.Error(t, err)
			_, err = fence.ReserveActiveCleanup(ctx, epoch, target, "wrong-host", profile, ids, sender)
			require.Error(t, err)
			_, err = fence.ReserveActiveCleanup(ctx, epoch, target, host, profile, []string{}, sender)
			require.Error(t, err)
			_, err = fence.ReserveActiveCleanup(ctx, epoch, target, host, profile, ids, uuid.Nil)
			require.ErrorContains(t, err, "nonzero sender")
			checkActiveCleanupJournalConstraints(t, operator, ids, sender)
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			_, err = fence.ReserveActiveCleanup(canceled, epoch, target, host, profile, ids, sender)
			require.ErrorIs(t, err, context.Canceled)
			pending, err := fence.ActiveCleanupBatch(ctx, epoch)
			require.NoError(t, err, "a canceled reservation leaves the original fence usable")
			require.Nil(t, pending)
			reservation, err := fence.ReserveActiveCleanup(ctx, epoch, target, host, profile, ids, sender)
			require.NoError(t, err)
			require.NotEqual(t, uuid.Nil, reservation)
			_, err = reader.Pool.Exec(ctx, `UPDATE vector_state
				SET active_cleanup_ids=NULL, active_cleanup_reservation=NULL, active_cleanup_sender=NULL`)
			requireSQLState(t, err, "42501")
			_, err = fence.ReserveActiveCleanup(ctx, epoch, target, host, profile, ids, sender)
			require.Error(t, err)
			require.Error(t, fence.ClearActiveCleanup(ctx, epoch, reservation, ids[:1], sender))
			require.Error(t, fence.ClearActiveCleanup(ctx, epoch, reservation, []string{ids[1], ids[0]}, sender))
			require.Error(t, fence.ClearActiveCleanup(ctx, epoch, reservation, ids, uuid.New()))
			require.Error(t, fence.ClearActiveCleanup(ctx, epoch, reservation, ids, uuid.Nil))
			require.Error(t, fence.ClearActiveCleanup(ctx, epoch, uuid.Nil, ids, sender))
			require.Error(t, fence.ClearActiveCleanup(ctx, epoch.Add(-time.Second), reservation, ids, sender))
			require.ErrorIs(t, fence.ClearActiveCleanup(canceled, epoch, reservation, ids, sender), context.Canceled)
			want := ActiveCleanupBatch{Reservation: reservation, Sender: sender, IDs: ids}
			pending, err = fence.ActiveCleanupBatch(ctx, epoch)
			require.NoError(t, err)
			require.Equal(t, &want, pending)

			// Lose the session after reserving, as with a lost dispatch or checkpoint.
			fence.Close(ctx)
			_, err = fence.ReserveActiveCleanup(ctx, epoch, target, host, profile, ids, sender)
			require.Error(t, err)
			require.Error(t, fence.ClearActiveCleanup(ctx, epoch, reservation, ids, sender))
			require.ErrorContains(t, owner.ThawWriters(ctx), "pending active vector cleanup")
			for _, query := range []string{
				`UPDATE vector_state SET frozen=FALSE, frozen_at=NULL, freeze_generation=NULL`,
				`UPDATE vector_state SET active_cleanup_ids=NULL, active_cleanup_reservation=NULL, frozen=FALSE`,
				`UPDATE vector_state SET active_generation='other'`,
				`UPDATE vector_state SET frozen_at=clock_timestamp(), active_cleanup_ids=NULL, active_cleanup_reservation=NULL`,
				`UPDATE vector_state SET active_cleanup_ids=ARRAY['different-id']`,
				`UPDATE vector_state SET active_cleanup_reservation=gen_random_uuid()`,
				`UPDATE vector_state SET active_cleanup_ids=NULL`,
				`UPDATE vector_state SET active_cleanup_sender=NULL`,
				`UPDATE vector_state SET active_cleanup_sender=gen_random_uuid()`,
			} {
				_, err = operator.Pool.Exec(ctx, query)
				require.ErrorContains(t, err, "pending active vector cleanup")
			}
			// The binding guard runs before the cleanup guard and also refuses this.
			_, err = operator.Pool.Exec(ctx, `UPDATE vector_state SET legacy_host='other-host'`)
			requireActiveBindingRefusal(t, err)
			_, err = operator.Pool.Exec(ctx, `UPDATE vector_state SET active_cleanup_reservation=NULL`)
			requireSQLState(t, err, "23514")
			if generation != LegacyGeneration {
				_, err = owner.Pool.Exec(ctx, `UPDATE vector_generations SET host='other-host' WHERE name=$1`, generation)
				require.ErrorContains(t, err, "pending active vector cleanup")
			}
			recovery, err := operator.FenceGeneration(ctx, generation)
			require.NoError(t, err)
			defer recovery.Close(ctx)
			pending, err = recovery.ActiveCleanupBatch(ctx, epoch)
			require.NoError(t, err)
			require.Equal(t, &want, pending)
			require.NoError(t, recovery.ClearActiveCleanup(ctx, epoch, reservation, ids, sender))
			nextSender := uuid.New()
			newReservation, err := recovery.ReserveActiveCleanup(ctx, epoch, target, host, profile, ids, nextSender)
			require.NoError(t, err)
			require.NotEqual(t, reservation, newReservation)
			require.Error(t, recovery.ClearActiveCleanup(ctx, epoch, reservation, ids, sender))
			require.Error(t, recovery.ClearActiveCleanup(ctx, epoch, newReservation, ids, sender))
			require.NoError(t, recovery.ClearActiveCleanup(ctx, epoch, newReservation, ids, nextSender))
			pending, err = recovery.ActiveCleanupBatch(ctx, epoch)
			require.NoError(t, err)
			require.Nil(t, pending)
			recovery.Close(ctx)
			require.NoError(t, owner.ThawWriters(ctx))
		})
	}
}

func TestRegisterGenerationIsIdempotentAndFailsClosed(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	first, err := c.RegisterGeneration(t.Context(), stagingGeneration("g2"))
	require.NoError(t, err)
	require.Equal(t, StateStaging, first.State)
	require.Equal(t, generationProfile().Hash(), first.Profile.Hash())
	again, err := c.RegisterGeneration(t.Context(), stagingGeneration("g2"))
	require.NoError(t, err)
	require.Equal(t, first.State, again.State)

	drifted := stagingGeneration("g2")
	drifted.Profile.ModelRevision = "2025-01"
	_, err = c.RegisterGeneration(t.Context(), drifted)
	require.ErrorIs(t, err, ErrGenerationDrift)
	moved := stagingGeneration("g2")
	moved.Target = "chunk_vectors_elsewhere"
	_, err = c.RegisterGeneration(t.Context(), moved)
	require.ErrorIs(t, err, ErrGenerationDrift)

	sameTarget := stagingGeneration("g3")
	sameTarget.Target = VectorTable("g2")
	_, err = c.RegisterGeneration(t.Context(), sameTarget)
	require.ErrorIs(t, err, ErrGenerationDrift)

	for _, bad := range []Generation{
		func() Generation { g := stagingGeneration("G2"); return g }(),
		func() Generation { g := stagingGeneration("g4"); g.Store = "memory"; return g }(),
		func() Generation { g := stagingGeneration("g4"); g.Target = ""; return g }(),
		func() Generation { g := stagingGeneration("g4"); g.Profile.Metric = "dotproduct"; return g }(),
		func() Generation { g := stagingGeneration("g4"); g.Origin = "guessed"; return g }(),
	} {
		_, err = c.RegisterGeneration(t.Context(), bad)
		require.Error(t, err)
	}
	missing, err := c.Generation(t.Context(), "absent")
	require.NoError(t, err)
	require.Nil(t, missing)
}

func TestAttestedLegacyGenerationIsActive(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	legacy := Generation{Name: LegacyGeneration, Store: "postgres", Target: VectorTable(LegacyGeneration), Profile: generationProfile(), Origin: OriginAttested}
	got, err := c.RegisterGeneration(t.Context(), legacy)
	require.NoError(t, err)
	require.Equal(t, StateActive, got.State)
	require.Equal(t, OriginAttested, got.Origin)
}

func TestFreezeWritersResolvesStateBeforeReadingIt(t *testing.T) {
	dsn := startTestDatabase(t)
	admin := migrationTestClient(t, dsn)
	require.NoError(t, admin.RunMigrations(t.Context()))
	// Only pg_catalog on the path: neither the gate nor the state resolves.
	hidden := migrationTestClient(t, dsn, writerFixtureSearchPath("pg_catalog"))
	err := hidden.FreezeWriters(t.Context(), "next")
	require.ErrorContains(t, err, "postgres: vector writer state is unavailable")
	require.NotContains(t, err.Error(), "read vector state")
	state, err := admin.VectorState(t.Context())
	require.NoError(t, err)
	require.False(t, state.Frozen)
}

func TestFreezeGatesAdmissionClaimsAndDeletes(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	queued := jobsAccept(t, c, "queued before the freeze")
	require.NoError(t, c.FreezeWriters(t.Context(), "g2"))
	require.NoError(t, c.FreezeWriters(t.Context(), "g2"), "repeating a freeze for the same generation is idempotent")
	require.ErrorContains(t, c.FreezeWriters(t.Context(), "g3"), "already frozen")

	require.ErrorIs(t, c.WritersOpen(t.Context()), domain.ErrWritersFrozen)
	accepted, err := c.AcceptDocument(t.Context(), jobsRequest("rejected while frozen"))
	require.NoError(t, err)
	require.Equal(t, domain.AcceptFrozen, accepted.Outcome)
	var documents int
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT count(*) FROM documents`).Scan(&documents))
	require.Equal(t, 1, documents, "a frozen admission stores nothing")
	job, err := c.ClaimJob(t.Context(), "worker", time.Minute, 5)
	require.NoError(t, err)
	require.Nil(t, job, "a frozen queue yields no work")
	fixtureID, receipt := fixtureShapedID(), uuid.NewString()
	_, err = c.ReconcileEvaluationFixture(t.Context(), fixtureID, receipt)
	require.ErrorIs(t, err, domain.ErrWritersFrozen)
	_, err = c.DeleteEvaluationFixture(t.Context(), fixtureID, receipt, uuid.NewString(), "pinecone:bound", func(context.Context) error {
		t.Fatal("a frozen fixture deletion must not sweep vectors")
		return nil
	})
	require.ErrorIs(t, err, domain.ErrWritersFrozen)

	require.NoError(t, c.ThawWriters(t.Context()))
	require.NoError(t, c.WritersOpen(t.Context()))
	job, err = c.ClaimJob(t.Context(), "worker", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, queued, job.Document.ID)
}

func TestFreezeGatesOwnedAcceptanceAndTenantClaims(t *testing.T) {
	parallelDatabaseTest(t)
	c, _ := vectorDatabase(t)
	ctx := t.Context()
	f := provisionOwnedFixture(t, c)
	reservedID, reservedInc := f.reserve(t, f.owner, "")
	newReq := ownedRequest(f.owner, "", "owned before freeze")
	reservedReq := suppliedOwnedRequest(f.owner, "", "reserved before freeze", reservedID, reservedInc)

	require.NoError(t, c.FreezeWriters(ctx, "g2"))
	for _, req := range []domain.AcceptRequest{newReq, reservedReq} {
		res, err := c.AcceptDocument(ctx, req)
		require.NoError(t, err)
		require.Equal(t, domain.AcceptFrozen, res.Outcome)
	}
	require.Equal(t, storeCounts{}, f.counts(t), "frozen owned acceptance stores nothing and binds no owner")
	var resState string
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT state FROM grant_catalog_document_reservations WHERE document_id=$1`, reservedID).Scan(&resState))
	require.Equal(t, "pending", resState)

	require.NoError(t, c.ThawWriters(ctx))
	require.Equal(t, domain.AcceptAccepted, f.accept(t, newReq).Outcome)
	require.Equal(t, domain.AcceptAccepted, f.accept(t, reservedReq).Outcome)

	require.NoError(t, c.FreezeWriters(ctx, "g2"))
	frozenJob, err := c.ClaimJob(ctx, "worker", time.Minute, 5)
	require.NoError(t, err)
	require.Nil(t, frozenJob, "frozen queue yields no owned jobs")

	staged, err := CreateGenerationVectorStore(ctx, c, 3, "g2")
	require.NoError(t, err)
	verifiedGeneration(t, c, "g2", "digest")
	require.NoError(t, c.ActivateGeneration(ctx, "g2", "digest", 0))
	require.NoError(t, c.ThawWriters(ctx))

	// Legacy-pinned client must refuse both owned acceptance and claiming the owned job.
	_, err = c.AcceptDocument(ctx, ownedRequest(f.owner, "", "mismatched generation"))
	require.ErrorIs(t, err, domain.ErrGenerationMismatch)
	_, err = c.ClaimJob(ctx, "worker", time.Minute, 5)
	require.ErrorIs(t, err, domain.ErrGenerationMismatch)

	staged.RouteCompletion()
	require.NoError(t, c.PinVectorGeneration(ctx, "g2", "postgres", VectorTable("g2"), "", generationProfile()))
	claimed, err := c.ClaimJob(ctx, "worker", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.Equal(t, f.tenant, claimed.Tenant)

	ch := chunkFor(claimed.Document.ID, 0)
	ch.Embedding = []float32{1, 0, 0}
	done, err := c.CompleteJob(ctx, *claimed, []domain.Chunk{ch}, domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, done)

	var inG2 int
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT count(*) FROM chunk_vectors_g2 WHERE document_id=$1`, string(claimed.Document.ID)).Scan(&inG2))
	require.Equal(t, 1, inG2)
	row, found := f.ownership(t, string(claimed.Document.ID), claimed.Incarnation)
	require.True(t, found)
	require.True(t, row.ready)
}

func TestFreezeWaitsForAdmissionsInFlight(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	tx, err := c.Pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock($1)`, ingestAdmissionLock)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- c.FreezeWriters(t.Context(), "g2") }()
	waitForAdvisoryKey(t.Context(), t, c, ingestAdmissionLock)
	require.NoError(t, tx.Commit(t.Context()))
	require.NoError(t, <-done)
}

func TestFreezeWaitsForABlockedJobClaim(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	id := jobsAccept(t, c, "queued before freezing")
	_, err := c.RegisterGeneration(t.Context(), Generation{Name: "g2", Store: "postgres", Target: VectorTable("g2"), Profile: generationProfile(), Origin: OriginRecorded})
	require.NoError(t, err)
	tx, err := c.Pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(t.Context(), "LOCK TABLE ingest_jobs IN SHARE MODE")
	require.NoError(t, err)
	var holder int
	require.NoError(t, tx.QueryRow(t.Context(), "SELECT pg_backend_pid()").Scan(&holder))
	type claim struct {
		job *domain.Job
		err error
	}
	claimed := make(chan claim, 1)
	go func() {
		job, claimErr := c.ClaimJob(t.Context(), "old-replica", time.Minute, 3)
		claimed <- claim{job, claimErr}
	}()
	require.Eventually(t, func() bool {
		var waiting bool
		queryErr := c.Pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
 WHERE datname=current_database() AND $1 = ANY(pg_blocking_pids(pid)) AND query LIKE '%UPDATE ingest_jobs j SET state=%')`, holder).Scan(&waiting)
		return queryErr == nil && waiting
	}, 5*time.Second, 10*time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	require.Error(t, c.FreezeWriters(ctx, "g2"), "freeze cannot publish while the lease update is blocked")
	state, err := c.VectorState(t.Context())
	require.NoError(t, err)
	require.False(t, state.Frozen)
	require.NoError(t, tx.Commit(t.Context()))
	got := <-claimed
	require.NoError(t, got.err)
	require.NotNil(t, got.job)
	require.Equal(t, id, got.job.Document.ID)
	require.NoError(t, c.FreezeWriters(t.Context(), "g2"))
	quiet, err := c.WriterQuiesce(t.Context(), 0)
	require.NoError(t, err)
	require.Equal(t, 1, quiet.RunningJobs)
	require.NoError(t, c.RecordVerification(t.Context(), "g2", "digest", json.RawMessage(`{}`)))
	require.ErrorContains(t, c.ActivateGeneration(t.Context(), "g2", "digest", 0), "1 in-flight jobs")
	require.NoError(t, c.FailJob(t.Context(), *got.job, "finished"))
	require.NoError(t, c.ActivateGeneration(t.Context(), "g2", "digest", 0))
}

func TestQuiesceCountsRunningLeases(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	jobsAccept(t, c, "claimed before the freeze")
	job, err := c.ClaimJob(t.Context(), "worker", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	status, err := c.WriterQuiesce(t.Context(), 0)
	require.NoError(t, err)
	require.False(t, status.Frozen)
	require.NoError(t, c.FreezeWriters(t.Context(), "g2"))
	status, err = c.WriterQuiesce(t.Context(), 0)
	require.NoError(t, err)
	require.True(t, status.Frozen)
	require.Equal(t, 1, status.RunningJobs)
	require.False(t, status.Quiet())
	require.NoError(t, c.FailJob(t.Context(), *job, "stop"))
	status, err = c.WriterQuiesce(t.Context(), 0)
	require.NoError(t, err)
	require.True(t, status.Quiet())
	status, err = c.WriterQuiesce(t.Context(), time.Hour)
	require.NoError(t, err)
	require.False(t, status.Quiet(), "the settling window has not elapsed")
	firstID := uuid.NewString()
	_, err = c.Pool.Exec(t.Context(), `INSERT INTO document_deletions(document_id,incarnation,kind,vector_mode) VALUES($1,$2,'quarantine','local')`, firstID, uuid.NewString())
	require.NoError(t, err)
	status, err = c.WriterQuiesce(t.Context(), 0)
	require.NoError(t, err)
	require.Equal(t, 1, status.OpenDeletions)
	require.Equal(t, []string{firstID}, status.OpenDeletionIDs)
	require.False(t, status.Quiet())

	legacyID := uuid.NewString()
	_, err = c.Pool.Exec(t.Context(), `INSERT INTO document_deletions(document_id,incarnation,kind,vector_mode) VALUES($1,$2,'legacy_reservation','legacy')`, legacyID, uuid.NewString())
	require.NoError(t, err)
	status, err = c.WriterQuiesce(t.Context(), 0)
	require.NoError(t, err)
	require.Equal(t, 2, status.OpenDeletions)
	wantIDs := []string{firstID, legacyID}
	slices.Sort(wantIDs)
	require.Equal(t, wantIDs, status.OpenDeletionIDs)
	require.False(t, status.Quiet())
	_, err = c.Pool.Exec(t.Context(), `UPDATE document_deletions SET finalized=TRUE WHERE document_id=$1`, legacyID)
	require.NoError(t, err)
	status, err = c.WriterQuiesce(t.Context(), 0)
	require.NoError(t, err)
	require.Equal(t, 1, status.OpenDeletions)
	require.Equal(t, []string{firstID}, status.OpenDeletionIDs)
}

func TestReplicaOnAnotherGenerationCannotWrite(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	jobsAccept(t, c, "queued")
	c.SetVectorGeneration("g2")
	require.ErrorIs(t, c.WritersOpen(t.Context()), domain.ErrGenerationMismatch)
	_, err := c.AcceptDocument(t.Context(), jobsRequest("refused"))
	require.ErrorIs(t, err, domain.ErrGenerationMismatch)
	job, err := c.ClaimJob(t.Context(), "worker", time.Minute, 5)
	require.ErrorIs(t, err, domain.ErrGenerationMismatch)
	require.Nil(t, job)
	c.SetVectorGeneration(LegacyGeneration)
	require.NoError(t, c.WritersOpen(t.Context()))
}

func TestPinVectorGeneration(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	want := generationProfile()
	pin := func(generation, store, target string, profile domain.EmbeddingProfile) error {
		return c.PinVectorGeneration(t.Context(), generation, store, target, "", profile)
	}
	require.NoError(t, pin(LegacyGeneration, "postgres", "chunk_vectors", want), "an unregistered legacy target is accepted")
	require.ErrorIs(t, pin("g2", "postgres", VectorTable("g2"), want), domain.ErrGenerationMismatch, "g2 is not active")

	legacy := Generation{Name: LegacyGeneration, Store: "postgres", Target: "chunk_vectors", Profile: want, Origin: OriginAttested}
	_, err := c.RegisterGeneration(t.Context(), legacy)
	require.NoError(t, err)
	require.NoError(t, pin(LegacyGeneration, "postgres", "chunk_vectors", want))
	require.ErrorIs(t, pin(LegacyGeneration, "pinecone", "chunk_vectors", want), ErrGenerationDrift)
	require.ErrorIs(t, pin(LegacyGeneration, "postgres", "chunk_vectors_g2", want), ErrGenerationDrift)
	for name, mutate := range map[string]func(*domain.EmbeddingProfile){
		"provider":   func(p *domain.EmbeddingProfile) { p.Provider = domain.EmbeddingProviderOpenAI },
		"model":      func(p *domain.EmbeddingProfile) { p.Model = "other-model" },
		"dimensions": func(p *domain.EmbeddingProfile) { p.Dimensions = 4 },
		"revision":   func(p *domain.EmbeddingProfile) { p.ModelRevision = "other-revision" },
		"text":       func(p *domain.EmbeddingProfile) { p.ExtractionChunkVersion = "other-text" },
	} {
		drifted := want
		mutate(&drifted)
		require.ErrorIs(t, pin(LegacyGeneration, "postgres", "chunk_vectors", drifted), ErrGenerationDrift, name)
	}
}

func TestPinMaintenanceVectorGeneration(t *testing.T) {
	parallelDatabaseTest(t)
	c, _ := vectorDatabase(t)
	ctx := t.Context()
	want := generationProfile()

	// Existing-binding mode refuses even when chunk_vectors exists, keeping Pinecone maintenance strict.
	require.ErrorIs(t, c.PinExistingVectorGeneration(ctx, LegacyGeneration, "postgres", "chunk_vectors", "", want), ErrGenerationDrift)
	require.ErrorIs(t, c.PinCleanupVectorGeneration(ctx, LegacyGeneration, "pinecone", "corpus", "corpus-host", want), ErrGenerationDrift)

	state, err := c.VectorState(ctx)
	require.NoError(t, err)
	require.Empty(t, state.LegacyStore)

	// Cleanup mode binds legacy postgres/chunk_vectors once the physical table exists.
	require.NoError(t, c.PinCleanupVectorGeneration(ctx, LegacyGeneration, "postgres", "chunk_vectors", "", want))
	state, err = c.VectorState(ctx)
	require.NoError(t, err)
	require.Equal(t, "postgres", state.LegacyStore)
	require.Equal(t, "chunk_vectors", state.LegacyTarget)

	// Once bound to postgres, Pinecone existing-binding maintenance refuses drift.
	require.ErrorIs(t, c.PinExistingVectorGeneration(ctx, LegacyGeneration, "pinecone", "corpus", "corpus-host", want), ErrGenerationDrift)
}

func verifiedGeneration(t *testing.T, c *Client, name, digest string) {
	t.Helper()
	_, err := c.RegisterGeneration(t.Context(), stagingGeneration(name))
	require.NoError(t, err)
	require.NoError(t, c.FreezeWriters(t.Context(), name))
	require.NoError(t, c.RecordVerification(t.Context(), name, digest, json.RawMessage(`{"passed":true}`)))
}

func TestActivationRequiresFrozenVerifiedMatchingCorpus(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	_, err := c.RegisterGeneration(t.Context(), stagingGeneration("g2"))
	require.NoError(t, err)
	require.ErrorContains(t, c.ActivateGeneration(t.Context(), "g2", "digest", 0), "frozen")
	require.ErrorContains(t, c.RecordVerification(t.Context(), "g2", "digest", json.RawMessage(`{}`)), "frozen")

	require.NoError(t, c.FreezeWriters(t.Context(), "g3"))
	require.ErrorContains(t, c.RecordVerification(t.Context(), "g2", "digest", json.RawMessage(`{}`)), "frozen for")
	require.NoError(t, c.ThawWriters(t.Context()))

	require.NoError(t, c.FreezeWriters(t.Context(), "g2"))
	require.ErrorContains(t, c.ActivateGeneration(t.Context(), "g2", "digest", 0), "verified")
	require.NoError(t, c.RecordVerification(t.Context(), "g2", "digest", json.RawMessage(`{"passed":true}`)))
	require.ErrorContains(t, c.ActivateGeneration(t.Context(), "g2", "other-digest", 0), "corpus changed")
	require.ErrorContains(t, c.ActivateGeneration(t.Context(), "g2", "digest", time.Hour), "settling")
	require.ErrorContains(t, c.ActivateGeneration(t.Context(), "absent", "digest", 0), "not registered")
	state, err := c.VectorState(t.Context())
	require.NoError(t, err)
	require.Equal(t, LegacyGeneration, state.Active)

	require.NoError(t, c.ActivateGeneration(t.Context(), "g2", "digest", 0))
	state, err = c.VectorState(t.Context())
	require.NoError(t, err)
	require.Equal(t, "g2", state.Active)
	require.True(t, state.Frozen, "activation keeps writers frozen until the operator resumes them")
	got, err := c.Generation(t.Context(), "g2")
	require.NoError(t, err)
	require.Equal(t, StateActive, got.State)
	require.ErrorContains(t, c.ActivateGeneration(t.Context(), "g2", "digest", 0), "already active")
}

func TestActivationBlockedByRunningLease(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	jobsAccept(t, c, "claimed")
	job, err := c.ClaimJob(t.Context(), "worker", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	verifiedGeneration(t, c, "g2", "digest")
	require.ErrorContains(t, c.ActivateGeneration(t.Context(), "g2", "digest", 0), "in-flight")
	require.NoError(t, c.FailJob(t.Context(), *job, "stop"))
	require.NoError(t, c.ActivateGeneration(t.Context(), "g2", "digest", 0))
}

const (
	holdPublication = 911001
	holdCompletion  = 911002
	holdActivation  = 911003
	holdRead        = 911004
)

// holdCompletions stops every completion twice: after it published the document
// but before it reads its job again, and at the commit. With renew, the job is
// still leased for the completion after the first stop, whatever other sessions
// see, as it is when the lease ends while the commit is on its way.
func holdCompletions(t *testing.T, c *Client, renew bool) {
	t.Helper()
	renewal := ""
	if renew {
		renewal = `UPDATE ingest_jobs SET lease_until=clock_timestamp()+interval '1 hour' WHERE document_id=NEW.id;`
	}
	grantExec(t, c, fmt.Sprintf(`CREATE FUNCTION hold_publication() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN PERFORM pg_advisory_xact_lock_shared(%d); %s RETURN NULL; END $$;
 CREATE FUNCTION hold_commit() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN PERFORM pg_advisory_xact_lock_shared(%d); RETURN NULL; END $$;
 CREATE TRIGGER hold_publication AFTER UPDATE ON documents
 FOR EACH ROW WHEN (NEW.status='completed') EXECUTE FUNCTION hold_publication();
 CREATE CONSTRAINT TRIGGER hold_commit AFTER UPDATE ON documents
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.status='completed') EXECUTE FUNCTION hold_commit()`,
		holdPublication, renewal, holdCompletion))
}

// holdPoint closes one stop of holdCompletions and returns the function that opens it.
func holdPoint(ctx context.Context, t *testing.T, c *Client, key int) (open func()) {
	t.Helper()
	conn, err := pgx.ConnectConfig(ctx, c.Pool.Config().ConnConfig)
	require.NoError(t, err)
	open = sync.OnceFunc(func() { _ = conn.Close(context.WithoutCancel(ctx)) })
	t.Cleanup(open)
	_, err = conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, key)
	require.NoError(t, err)
	return open
}

// waitForHeld returns once a session waits at the stop.
func waitForHeld(ctx context.Context, t *testing.T, c *Client, key int) {
	t.Helper()
	require.Eventually(t, func() bool {
		var waiting bool
		err := c.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND NOT granted AND objid=$1
			AND database=(SELECT oid FROM pg_database WHERE datname=current_database()))`, key).Scan(&waiting)
		return err == nil && waiting
	}, 20*time.Second, 10*time.Millisecond, "no session waits at stop %d", key)
}

type completionResult struct {
	completed bool
	err       error
}

func completeInBackground(ctx context.Context, c *Client, job domain.Job, chunks []domain.Chunk) <-chan completionResult {
	result := make(chan completionResult, 1)
	go func() {
		completed, err := c.CompleteJob(ctx, job, chunks, domain.IndexObservation{})
		result <- completionResult{completed, err}
	}()
	return result
}

func TestActivationRefusesACompletionThatCommitsAfterItsLease(t *testing.T) {
	for _, manifested := range []bool{false, true} {
		t.Run(fmt.Sprintf("manifested=%t", manifested), func(t *testing.T) {
			c := manifestDatabase(t)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			id := jobsAccept(t, c, "completed late")
			claimed, err := c.ClaimJob(ctx, "worker", time.Hour, 5)
			require.NoError(t, err)
			require.NotNil(t, claimed)
			job, chunks := *claimed, []domain.Chunk(nil)
			if manifested {
				attempt := persistManifestAttempt(t, c, id, job)
				job, chunks = attempt.job, attempt.chunks(id, "completed late")
			}
			generation := stagingGeneration("g2")
			generation.Store, generation.Target, generation.Host = "pinecone", "new-index", "new-index-host"
			_, err = c.RegisterGeneration(ctx, generation)
			require.NoError(t, err)
			require.NoError(t, c.FreezeWriters(ctx, "g2"))
			require.NoError(t, c.RecordVerification(ctx, "g2", "digest", json.RawMessage(`{"passed":true}`)))

			holdCompletions(t, c, true)
			openPublication := holdPoint(ctx, t, c, holdPublication)
			openCommit := holdPoint(ctx, t, c, holdCompletion)
			result := completeInBackground(ctx, c, job, chunks)
			waitForHeld(ctx, t, c, holdPublication)
			expireJobLease(t, c, id)
			openPublication()
			waitForHeld(ctx, t, c, holdCompletion)

			// The commit is still on its way, so this answer did not wait for it.
			activationErr := c.ActivateGeneration(ctx, "g2", "digest", 0)
			state, err := c.VectorState(ctx)
			require.NoError(t, err)
			status := documentStatus(t, c, id)
			openCommit()
			completion := <-result
			require.NoError(t, completion.err)
			t.Logf("activation: %v, active generation: %s, document status at activation: %s; completed: %t, status after commit: %s",
				activationErr, state.Active, status, completion.completed, documentStatus(t, c, id))

			var refusal *ActivationQuiesceError
			require.ErrorAs(t, activationErr, &refusal)
			require.Equal(t, 1, refusal.Quiesce.RunningJobs)
			require.Equal(t, 1, refusal.Quiesce.UncommittedJobs)
			require.Equal(t, LegacyGeneration, state.Active)
			require.True(t, completion.completed)
			require.Equal(t, "completed", documentStatus(t, c, id))
			quiesce, err := c.WriterQuiesce(ctx, 0)
			require.NoError(t, err)
			require.True(t, quiesce.Quiet(), "the switch is possible again once the commit has returned")
		})
	}
}

// leasedJob freezes writers for g2 while a worker holds the only job, and
// verifies g2 for the digest "digest".
func leasedJob(t *testing.T, c *Client) domain.Job {
	t.Helper()
	jobsAccept(t, c, "leased")
	job, err := c.ClaimJob(t.Context(), "worker", time.Hour, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	verifiedGeneration(t, c, "g2", "digest")
	return *job
}

// requireNothingLeft proves that no path can still finish or renew the job.
func requireNothingLeft(t *testing.T, c *Client, job domain.Job, completion completionResult) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, completion.err)
	require.False(t, completion.completed, "a completion reads its lease again in the statement that removes the job")
	renewed, err := c.HeartbeatJob(ctx, job, time.Hour)
	require.NoError(t, err)
	require.False(t, renewed)
	require.ErrorIs(t, c.RetryJob(ctx, job, 0, "retry"), domain.ErrJobNotOwned)
	require.ErrorIs(t, c.FailJob(ctx, job, "stop"), domain.ErrJobNotOwned)
	claimed, err := c.ClaimJob(ctx, "recovery", time.Hour, 5)
	require.ErrorIs(t, err, domain.ErrGenerationMismatch)
	require.Nil(t, claimed)
	require.Equal(t, "processing", documentStatus(t, c, job.Document.ID))
}

func TestCompletionThatReadItsLeaseBeforeTheSwitchFailsAfterIt(t *testing.T) {
	c := jobsDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	job := leasedJob(t, c)
	holdCompletions(t, c, false)
	open := holdPoint(ctx, t, c, holdPublication)
	result := completeInBackground(ctx, c, job, nil)
	waitForHeld(ctx, t, c, holdPublication)
	expireJobLease(t, c, job.Document.ID)

	quiesce, err := c.WriterQuiesce(ctx, 0)
	require.NoError(t, err)
	require.Zero(t, quiesce.UncommittedJobs, "the completion has only read the job queue")
	require.NoError(t, c.ActivateGeneration(ctx, "g2", "digest", 0))
	open()
	requireNothingLeft(t, c, job, <-result)
}

func TestCompletionThatBeginsDuringTheSwitchFails(t *testing.T) {
	c := jobsDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	job := leasedJob(t, c)
	expireJobLease(t, c, job.Document.ID)
	grantExec(t, c, fmt.Sprintf(`CREATE FUNCTION hold_switch() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN PERFORM pg_advisory_xact_lock_shared(%d); RETURN NULL; END $$;
 CREATE CONSTRAINT TRIGGER hold_switch AFTER UPDATE ON vector_state
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION hold_switch()`, holdActivation))
	open := holdPoint(ctx, t, c, holdActivation)
	activated := make(chan error, 1)
	go func() { activated <- c.ActivateGeneration(ctx, "g2", "digest", 0) }()
	waitForHeld(ctx, t, c, holdActivation)

	completed, err := c.CompleteJob(ctx, job, nil, domain.IndexObservation{})
	renewed, renewErr := c.HeartbeatJob(ctx, job, time.Hour)
	open()
	require.NoError(t, <-activated)
	require.NoError(t, renewErr)
	require.False(t, renewed)
	requireNothingLeft(t, c, job, completionResult{completed, err})
}

func TestActivationRefusesAPreparedCompletion(t *testing.T) {
	if testing.Short() {
		t.Skip("requires a Docker daemon for a server that allows prepared transactions")
	}
	c := migrationTestClient(t, pgtest.StartIsolated(t, testcontainers.WithCmd("postgres",
		"-c", "fsync=off", "-c", "max_prepared_transactions=1")))
	ctx := t.Context()
	require.NoError(t, c.RunMigrations(ctx))
	job := leasedJob(t, c)
	expireJobLease(t, c, job.Document.ID)
	conn, err := pgx.ConnectConfig(ctx, c.Pool.Config().ConnConfig)
	require.NoError(t, err)
	for _, statement := range []string{`BEGIN`, `DELETE FROM ingest_jobs`, `PREPARE TRANSACTION 'completion'`} {
		_, err = conn.Exec(ctx, statement)
		require.NoError(t, err)
	}
	require.NoError(t, conn.Close(ctx), "a prepared transaction outlives its session")

	require.ErrorContains(t, c.ActivateGeneration(ctx, "g2", "digest", 0), "1 in-flight jobs (1 with an open transaction)")
	_, err = c.Pool.Exec(ctx, `ROLLBACK PREPARED 'completion'`)
	require.NoError(t, err)
	require.NoError(t, c.ActivateGeneration(ctx, "g2", "digest", 0))
}

// openTransaction leaves a transaction with the given statements open until
// the returned function commits it.
func openTransaction(ctx context.Context, t *testing.T, config *pgx.ConnConfig, statements ...string) (commit func()) {
	t.Helper()
	conn, err := pgx.ConnectConfig(ctx, config)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.WithoutCancel(ctx)) })
	for _, statement := range append([]string{`BEGIN`}, statements...) {
		_, err = conn.Exec(ctx, statement)
		require.NoError(t, err)
	}
	return func() {
		_, err := conn.Exec(ctx, `COMMIT`)
		require.NoError(t, err)
	}
}

func TestQuiesceCountsOnlyOpenChangesOfItsOwnJobQueue(t *testing.T) {
	ctx := t.Context()
	dsn := startTestDatabase(t)
	setup, err := NewClient(ctx, dsn)
	require.NoError(t, err)
	require.NoError(t, setup.RunMigrations(ctx))
	job := leasedJob(t, setup)
	expireJobLease(t, setup, job.Document.ID)
	// A copy made from a template keeps the object identifiers of its source.
	source := setup.Pool.Config().ConnConfig.Database
	require.NoError(t, setup.Close(ctx))
	admin, err := pgx.Connect(ctx, pgtest.Sibling(t, dsn))
	require.NoError(t, err)
	copied := pgx.Identifier{source + "_copy"}.Sanitize()
	_, err = admin.Exec(ctx, `CREATE DATABASE `+copied+` TEMPLATE `+pgx.Identifier{source}.Sanitize())
	require.NoError(t, err)
	t.Cleanup(func() {
		_, dropErr := admin.Exec(context.WithoutCancel(ctx), `DROP DATABASE `+copied+` WITH (FORCE)`)
		require.NoError(t, dropErr)
		require.NoError(t, admin.Close(context.WithoutCancel(ctx)))
	})
	c, err := NewClient(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close(context.Background())) })
	own := c.Pool.Config().ConnConfig
	other := own.Copy()
	other.Database = source + "_copy"
	grantExec(t, c, `CREATE SCHEMA elsewhere; CREATE TABLE elsewhere.ingest_jobs (LIKE ingest_jobs)`)

	openTransaction(ctx, t, own, `SET TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY`, `LOCK TABLE ingest_jobs IN ACCESS SHARE MODE`, `SELECT * FROM ingest_jobs`)
	openTransaction(ctx, t, own, `INSERT INTO elsewhere.ingest_jobs SELECT * FROM ingest_jobs`)
	openTransaction(ctx, t, other, `UPDATE ingest_jobs SET attempts=attempts`)
	var sameTable int
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE relation='ingest_jobs'::regclass AND mode='RowExclusiveLock' AND granted
		AND database IN (SELECT oid FROM pg_database WHERE datname IN (current_database(),$1))`, other.Database).Scan(&sameTable))
	require.Equal(t, 1, sameTable, "the copy locks a table with the same identifier")
	quiesce, err := c.WriterQuiesce(ctx, 0)
	require.NoError(t, err)
	require.True(t, quiesce.Quiet(), "a backup, another schema and another database do not block the switch: %+v", quiesce)

	commit := openTransaction(ctx, t, own, `UPDATE ingest_jobs SET lease_until=clock_timestamp()+interval '1 hour'`)
	quiesce, err = c.WriterQuiesce(ctx, 0)
	require.NoError(t, err)
	require.Equal(t, 1, quiesce.RunningJobs, "a renewal that is not committed yet keeps the job alive")
	require.Equal(t, 1, quiesce.UncommittedJobs)
	require.EqualError(t, c.ActivateGeneration(ctx, "g2", "digest", 0),
		"postgres: 1 in-flight jobs (1 with an open transaction) and 0 open deletions must finish before activation")
	commit()
	quiesce, err = c.WriterQuiesce(ctx, 0)
	require.NoError(t, err)
	require.Equal(t, 1, quiesce.RunningJobs)
	require.Zero(t, quiesce.UncommittedJobs)
}

// TestCheckRefusesAChangeThatCommitsWhileItReadsTheJobs ends the change after
// the snapshot that the check reads the jobs with. That snapshot shows the ended
// lease, and the lock is gone, so only a lock read before it has seen the change.
func TestCheckRefusesAChangeThatCommitsWhileItReadsTheJobs(t *testing.T) {
	checks := map[string]func(context.Context, *Client) (Quiesce, error){
		"quiesce": func(ctx context.Context, c *Client) (Quiesce, error) { return c.WriterQuiesce(ctx, 0) },
		"readiness": func(ctx context.Context, c *Client) (Quiesce, error) {
			readiness, err := c.ReadActivationReadiness(ctx, "g2", 0)
			return readiness.Quiesce, err
		},
		"activation": func(ctx context.Context, c *Client) (Quiesce, error) {
			err := c.ActivateGeneration(ctx, "g2", "digest", 0)
			var refusal *ActivationQuiesceError
			if errors.As(err, &refusal) {
				return refusal.Quiesce, nil
			}
			return Quiesce{Frozen: true, Settled: true}, err
		},
	}
	for change, statement := range map[string]string{
		"completion": `DELETE FROM ingest_jobs`,
		"renewal":    `UPDATE ingest_jobs SET lease_until=clock_timestamp()+interval '1 hour'`,
	} {
		for name, check := range checks {
			t.Run(change+" during "+name, func(t *testing.T) {
				owner, _ := vectorDatabase(t)
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				reader, role := provisionReindexRole(t, owner)
				grantExec(t, owner, replaceReindexRole(readPublishedReindexGrantBlocks(t).base, role, ""))
				jobsAccept(t, owner, "leased")
				job, err := owner.ClaimJob(ctx, "worker", time.Hour, 5)
				require.NoError(t, err)
				require.NotNil(t, job)
				verifiedGeneration(t, owner, "g2", "digest")
				expireJobLease(t, owner, job.Document.ID)
				// The policy stops the reader at the first job, after its snapshot.
				grantExec(t, owner, fmt.Sprintf(`CREATE FUNCTION hold_read() RETURNS boolean LANGUAGE plpgsql VOLATILE AS $$
 BEGIN PERFORM pg_advisory_xact_lock_shared(%d); RETURN TRUE; END $$;
 ALTER TABLE ingest_jobs ENABLE ROW LEVEL SECURITY;
 CREATE POLICY hold_read ON ingest_jobs FOR SELECT TO %s USING (hold_read())`, holdRead, pgx.Identifier{role}.Sanitize()))
				open := holdPoint(ctx, t, owner, holdRead)
				commit := openTransaction(ctx, t, owner.Pool.Config().ConnConfig, statement)

				type answer struct {
					quiesce Quiesce
					err     error
				}
				answered := make(chan answer, 1)
				go func() {
					quiesce, checkErr := check(ctx, reader)
					answered <- answer{quiesce, checkErr}
				}()
				waitForHeld(ctx, t, owner, holdRead)
				commit()
				open()
				got := <-answered
				require.NoError(t, got.err)
				require.False(t, got.quiesce.Quiet(), "the check saw neither the change nor its lock: %+v", got.quiesce)
				require.Equal(t, 1, got.quiesce.UncommittedJobs)
				state, err := owner.VectorState(ctx)
				require.NoError(t, err)
				require.Equal(t, LegacyGeneration, state.Active)
			})
		}
	}
}

func TestQuiesceCountsAJobUntilItsLeaseHasSettled(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	ctx := t.Context()
	id := jobsAccept(t, c, "lease ended")
	job, err := c.ClaimJob(ctx, "worker", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.NoError(t, c.FreezeWriters(ctx, "g2"))
	_, err = c.Pool.Exec(ctx, `UPDATE vector_state SET frozen_at=NOW()-interval '3 hours'`)
	require.NoError(t, err)

	expireJobLease(t, c, id)
	status, err := c.WriterQuiesce(ctx, time.Hour)
	require.NoError(t, err)
	require.True(t, status.Settled)
	require.Equal(t, 1, status.RunningJobs, "the settling time after the lease has not passed")
	_, err = c.Pool.Exec(ctx, `UPDATE ingest_jobs SET lease_until=NOW()-interval '2 hours'`)
	require.NoError(t, err)
	status, err = c.WriterQuiesce(ctx, time.Hour)
	require.NoError(t, err)
	require.True(t, status.Quiet(), "an abandoned job blocks the switch for a limited time")
}

const insertCutoverManifest = `INSERT INTO hosted_vector_manifests
	(revision_id, document_id, incarnation, attempt, collection, id_prefix, vector_ids, chunk_ids, state)
	VALUES ($1, $2, $3, 1, $4, 'cutover', ARRAY['vector'], '{}', $5)`

const updateCutoverGeneration = `UPDATE vector_state SET active_generation=$1`

func requireCutoverRefusal(t *testing.T, err error) {
	t.Helper()
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "55000", pgErr.Code)
	require.Equal(t, "hosted_manifest_cutover_guard", pgErr.ConstraintName)
}

func TestHostedManifestCutoverGuard(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	ctx := t.Context()
	require.NoError(t, c.PinVectorGeneration(ctx, LegacyGeneration, "pinecone", "source", "source-host", generationProfile()))
	abandoned := jobsAccept(t, c, "abandoned hosted write")
	job, err := c.ClaimJob(ctx, "writer", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	grantExec(t, c, `UPDATE ingest_jobs SET lease_until=NOW()-interval '1 second' WHERE document_id=$1`, abandoned)
	failed := jobsAccept(t, c, "failed hosted write")
	grantExec(t, c, `UPDATE documents SET status='failed' WHERE id=$1`, failed)
	tagged, taggedIncarnation := uuid.NewString(), uuid.NewString()
	grantExec(t, c, `INSERT INTO documents(id, incarnation, content, scoped_vectors) VALUES($1,$2,'tagged write',TRUE)`, tagged, taggedIncarnation)
	verifiedGeneration(t, c, "g2", "digest")

	for _, tc := range []struct {
		name, manifest, cleanup, scope string
		doc, incarnation               string
		lease                          int
		want                           HostedManifestCutoverCounts
	}{
		{name: "untagged expired job while frozen", manifest: "writing", doc: string(abandoned), incarnation: job.Incarnation, want: HostedManifestCutoverCounts{Writing: 1}},
		{name: "tagged absent job", manifest: "writing", doc: tagged, incarnation: taggedIncarnation, scope: "classified", want: HostedManifestCutoverCounts{Writing: 1}},
		{name: "active", manifest: "active", want: HostedManifestCutoverCounts{Active: 1}},
		{name: "failed document without tombstone", manifest: "retired", doc: string(failed), want: HostedManifestCutoverCounts{Retired: 1}},
		{name: "pending", manifest: "retired", cleanup: "pending", want: HostedManifestCutoverCounts{Retired: 1, Cleanups: 1}},
		{name: "future verifying live lease", manifest: "retired", cleanup: "verifying", lease: 60, want: HostedManifestCutoverCounts{Retired: 1, Cleanups: 1}},
		{name: "unresolved expired lease", manifest: "retired", cleanup: "unresolved", lease: -60, want: HostedManifestCutoverCounts{Retired: 1, Cleanups: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subCtx := t.Context()
			rev, doc, incarnation := uuid.NewString(), tc.doc, tc.incarnation
			if doc == "" {
				doc = uuid.NewString()
			}
			if incarnation == "" {
				incarnation = doc
			}
			grantExec(t, c, insertCutoverManifest, rev, doc, incarnation, tc.scope, tc.manifest)
			defer func() {
				grantExec(t, c, `DELETE FROM hosted_vector_cleanups WHERE revision_id=$1`, rev)
				grantExec(t, c, `DELETE FROM hosted_vector_manifests WHERE revision_id=$1`, rev)
			}()
			if tc.cleanup != "" {
				grantExec(t, c, `INSERT INTO hosted_vector_cleanups
					(revision_id, document_id, incarnation, id_prefix, vector_ids, state,
					 next_attempt_at, lease_until, lease_owner, lease_token)
					VALUES ($1, $2, $3, 'cutover', ARRAY['vector'], $4, NOW()+interval '1 hour',
					NOW()+make_interval(secs=>NULLIF($5::int,0)), CASE WHEN $5 <> 0 THEN 'sweeper' END,
					CASE WHEN $5 <> 0 THEN gen_random_uuid() END)`, rev, doc, incarnation, tc.cleanup, tc.lease)
			}
			got, countErr := c.HostedManifestCutoverCounts(subCtx)
			require.NoError(t, countErr)
			require.Equal(t, tc.want, got)
			requireCutoverRefusal(t, c.ActivateGeneration(subCtx, "g2", "digest", 0))
			state, stateErr := c.VectorState(subCtx)
			require.NoError(t, stateErr)
			require.Equal(t, LegacyGeneration, state.Active)
			require.True(t, state.Frozen)
			target, generationErr := c.Generation(subCtx, "g2")
			require.NoError(t, generationErr)
			require.Equal(t, StateVerified, target.State)
		})
	}
	got, err := c.HostedManifestCutoverCounts(ctx)
	require.NoError(t, err)
	require.Empty(t, got)
	require.NoError(t, c.ActivateGeneration(ctx, "g2", "digest", 0))
}

func TestHostedManifestCutoverSerializesIntent(t *testing.T) {
	parallelDatabaseTest(t)
	for _, tc := range []struct {
		name                                 string
		switchFirst, cancel, legacy, unbound bool
		legacyFallback                       bool
	}{
		{name: "frozen insert before switch"},
		{name: "unbound source insert before switch", unbound: true},
		{name: "cancel switch", cancel: true},
		{name: "switch before insert with newly registered target", switchFirst: true},
		{name: "cancel insert", switchFirst: true, cancel: true},
		{name: "registered legacy rollback before insert", switchFirst: true, legacy: true},
		{name: "insert before legacy rollback", legacy: true},
		{name: "insert before rollback to legacy binding", legacy: true, legacyFallback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := jobsDatabase(t)
			ctx, stop := context.WithTimeout(t.Context(), 15*time.Second)
			defer stop()
			destination, source := "g2", LegacyGeneration
			if tc.legacy {
				destination, source = LegacyGeneration, "hosted"
				if tc.legacyFallback {
					grantExec(t, c, `UPDATE vector_state SET legacy_store='postgres', legacy_target='chunk_vectors'`)
				} else {
					_, err := c.RegisterGeneration(ctx, stagingGeneration(destination))
					require.NoError(t, err)
				}
				g := Generation{Name: source, Store: "pinecone", Target: "source", Host: "source-host", Profile: generationProfile(), Origin: OriginRecorded}
				_, err := c.RegisterGeneration(ctx, g)
				require.NoError(t, err)
				grantExec(t, c, updateCutoverGeneration, source)
			} else {
				if !tc.unbound {
					require.NoError(t, c.PinVectorGeneration(ctx, source, "pinecone", "source", "source-host", generationProfile()))
				}
				if !tc.switchFirst {
					_, err := c.RegisterGeneration(ctx, stagingGeneration(destination))
					require.NoError(t, err)
				}
			}
			require.NoError(t, c.FreezeWriters(ctx, destination))
			holder, err := c.Pool.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = holder.Rollback(context.WithoutCancel(ctx)) }()
			waiter, err := c.Pool.Acquire(ctx)
			require.NoError(t, err)
			defer waiter.Release()
			open, err := waiter.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
			require.NoError(t, err)
			defer func() { _ = open.Rollback(context.WithoutCancel(ctx)) }()
			// Establish an earlier snapshot in the already-open transaction.
			var prior string
			require.NoError(t, open.QueryRow(ctx, `SELECT active_generation FROM vector_state`).Scan(&prior))
			require.Equal(t, source, prior)
			type executor interface {
				Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
			}
			insert := func(ctx context.Context, conn executor) error {
				doc := uuid.NewString()
				_, insertErr := conn.Exec(ctx, insertCutoverManifest, uuid.NewString(), doc, doc, "", "writing")
				return insertErr
			}
			switchStore := func(ctx context.Context, conn executor) error {
				_, switchErr := conn.Exec(ctx, updateCutoverGeneration, destination)
				return switchErr
			}
			first, second := insert, switchStore
			if tc.switchFirst {
				first, second = switchStore, insert
				if !tc.legacy {
					g := stagingGeneration(destination)
					_, err = holder.Exec(ctx, `INSERT INTO vector_generations(name,store,target,profile,profile_hash,profile_origin)
						VALUES($1,$2,$3,'{}',$4,$5)`, g.Name, g.Store, g.Target, g.Profile.Hash(), g.Origin)
					require.NoError(t, err)
				}
			}
			require.NoError(t, first(ctx, holder))
			waitCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			pid, holderPID := waiter.Conn().PgConn().PID(), holder.Conn().PgConn().PID()
			done := make(chan error, 1)
			go func() {
				defer close(done)
				done <- second(waitCtx, open)
			}()
			defer func() {
				cancel()
				// The transaction and pool connection must outlive the query.
				for range done {
				}
			}()
			require.EventuallyWithT(t, func(collect *assert.CollectT) {
				var blocked bool
				require.NoError(collect, c.Pool.QueryRow(ctx, `SELECT $1=ANY(pg_blocking_pids($2))`,
					holderPID, pid).Scan(&blocked))
				require.True(collect, blocked)
			}, 5*time.Second, 10*time.Millisecond)
			if tc.cancel {
				cancel()
			} else {
				require.NoError(t, holder.Commit(ctx))
			}
			select {
			case err = <-done:
			case <-ctx.Done():
				t.Fatal("waiting statement did not return")
			}
			switch {
			case tc.cancel:
				require.ErrorIs(t, err, context.Canceled)
				require.NoError(t, holder.Rollback(ctx))
			case tc.switchFirst:
				require.ErrorContains(t, err, "PostgreSQL generation is active")
			default:
				requireCutoverRefusal(t, err)
			}
			state, err := c.VectorState(ctx)
			require.NoError(t, err)
			wantActive := source
			if tc.switchFirst && !tc.cancel {
				wantActive = destination
			}
			require.Equal(t, wantActive, state.Active)
			require.True(t, state.Frozen)
			counts, err := c.HostedManifestCutoverCounts(ctx)
			require.NoError(t, err)
			want := HostedManifestCutoverCounts{}
			if !tc.switchFirst && !tc.cancel {
				want.Writing = 1
			}
			require.Equal(t, want, counts)
		})
	}
}

func TestHostedManifestCutoverUpgrade(t *testing.T) {
	parallelDatabaseTest(t)
	ctx := t.Context()
	dsn := startTestDatabase(t)
	admin := migrationTestClient(t, dsn)
	grantExec(t, admin, `CREATE SCHEMA cutover; CREATE SCHEMA cutover_shadow`)
	c, err := NewClient(ctx, dsn, func(cfg *pgxpool.Config) {
		cfg.ConnConfig.RuntimeParams["search_path"] = "cutover,public"
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close(context.Background())) })
	applyMigrationsExcept(t, c, 47, 48, 49, activationSwitchMigration)
	require.NoError(t, c.PinVectorGeneration(ctx, LegacyGeneration, "pinecone", "source", "source-host", generationProfile()))
	verifiedGeneration(t, c, "g2", "digest")
	doc, rev := uuid.NewString(), uuid.NewString()
	grantExec(t, c, insertCutoverManifest, rev, doc, doc, "", "writing")
	_, err = c.HostedManifestCutoverCounts(ctx)
	require.ErrorContains(t, err, "apply migration 047")

	grantExec(t, c, updateCutoverGeneration, "g2")
	grantExec(t, c, updateCutoverGeneration, LegacyGeneration)
	require.NoError(t, c.RunMigrations(ctx))
	require.NoError(t, c.RunMigrations(ctx))
	grantExec(t, c, `CREATE TABLE cutover_shadow.vector_generations (name TEXT, store TEXT);
		CREATE TABLE cutover_shadow.hosted_vector_manifests (state TEXT);
		CREATE TABLE cutover_shadow.hosted_vector_cleanups ();
		CREATE FUNCTION cutover_shadow.hosted_manifest_cutover_counts()
			RETURNS TABLE(writing BIGINT, active BIGINT, retired BIGINT, cleanups BIGINT)
			LANGUAGE SQL AS 'SELECT 0::BIGINT, 0::BIGINT, 0::BIGINT, 0::BIGINT';
		CREATE FUNCTION cutover_shadow.vector_writer_state() RETURNS TABLE(store TEXT)
			LANGUAGE SQL AS 'SELECT ''pinecone''::TEXT'`)
	shadow, err := c.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = shadow.Rollback(ctx) }()
	_, err = shadow.Exec(ctx, `SET LOCAL search_path = cutover_shadow, cutover, public`)
	require.NoError(t, err)
	_, err = shadow.Exec(ctx, `UPDATE cutover.vector_state SET active_generation='g2'`)
	requireCutoverRefusal(t, err)
	require.NoError(t, shadow.Rollback(ctx))
	grantExec(t, c, `DELETE FROM hosted_vector_manifests WHERE revision_id=$1`, rev)

	tx, err := c.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, updateCutoverGeneration, LegacyGeneration)
	require.NoError(t, err, "a no-op is permitted")
	_, err = tx.Exec(ctx, updateCutoverGeneration, "g2")
	requireCutoverRefusal(t, err)
	require.ErrorContains(t, err, "READ COMMITTED")
	require.NoError(t, tx.Rollback(ctx))
	state, err := c.VectorState(ctx)
	require.NoError(t, err)
	require.Equal(t, LegacyGeneration, state.Active)
	require.True(t, state.Frozen)

	nonDefault, err := NewClient(ctx, c.Pool.Config().ConnString(), func(cfg *pgxpool.Config) {
		cfg.ConnConfig.RuntimeParams["search_path"] = "cutover,public"
		cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, nonDefault.Close(context.Background())) })
	require.NoError(t, nonDefault.ActivateGeneration(ctx, "g2", "digest", 0))
	shadow, err = c.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = shadow.Rollback(ctx) }()
	_, err = shadow.Exec(ctx, `SET LOCAL search_path = cutover_shadow, cutover, public`)
	require.NoError(t, err)
	_, err = shadow.Exec(ctx, strings.Replace(insertCutoverManifest, "INTO hosted_vector_manifests", "INTO cutover.hosted_vector_manifests", 1), rev, doc, doc, "", "writing")
	require.ErrorContains(t, err, "PostgreSQL generation is active")
	require.NoError(t, shadow.Rollback(ctx))
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = c.HostedManifestCutoverCounts(canceled)
	require.ErrorIs(t, err, context.Canceled)
}

func TestActivationRetiresThePreviousGenerationAndPinsReplicas(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	legacy := Generation{Name: LegacyGeneration, Store: "postgres", Target: "chunk_vectors", Profile: generationProfile(), Origin: OriginAttested}
	_, err := c.RegisterGeneration(t.Context(), legacy)
	require.NoError(t, err)
	verifiedGeneration(t, c, "g2", "digest")
	require.NoError(t, c.ActivateGeneration(t.Context(), "g2", "digest", 0))
	previous, err := c.Generation(t.Context(), LegacyGeneration)
	require.NoError(t, err)
	require.Equal(t, StateRetired, previous.State)

	require.NoError(t, c.ThawWriters(t.Context()))
	require.ErrorIs(t, c.WritersOpen(t.Context()), domain.ErrGenerationMismatch, "the legacy replica is pinned out")
	require.NoError(t, c.PinVectorGeneration(t.Context(), "g2", "postgres", VectorTable("g2"), "", generationProfile()))
	require.NoError(t, c.WritersOpen(t.Context()))
}

func TestCheckpointLedger(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	_, err := c.RegisterGeneration(t.Context(), stagingGeneration("g2"))
	require.NoError(t, err)
	doc := uuid.NewString()
	seen, err := c.GenerationCheckpoints(t.Context(), "g2", []string{doc})
	require.NoError(t, err)
	require.Empty(t, seen)

	recorded, err := c.BeginGenerationDocument(t.Context(), "g2", doc, []string{"b", "a"})
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b"}, recorded)
	seen, err = c.GenerationCheckpoints(t.Context(), "g2", []string{doc})
	require.NoError(t, err)
	require.Equal(t, Checkpoint{DocumentID: doc, ChunkIDs: []string{"a", "b"}}, seen[doc])

	// A second intent widens the possibly written set so that no key is forgotten.
	recorded, err = c.BeginGenerationDocument(t.Context(), "g2", doc, []string{"b", "c"})
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b", "c"}, recorded)
	seen, err = c.GenerationCheckpoints(t.Context(), "g2", []string{doc})
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b", "c"}, seen[doc].ChunkIDs)
	require.False(t, seen[doc].Complete)

	incarnation := uuid.NewString()
	require.NoError(t, c.CompleteGenerationDocument(t.Context(), "g2", doc, "rev-1", incarnation, []string{"b", "c"}, 1, 1))
	seen, err = c.GenerationCheckpoints(t.Context(), "g2", []string{doc})
	require.NoError(t, err)
	require.Equal(t, Checkpoint{DocumentID: doc, SourceRevision: "rev-1", Incarnation: incarnation, ChunkIDs: []string{"b", "c"}, Complete: true, Copied: 1, Embedded: 1}, seen[doc])

	complete, incomplete, err := c.CountGenerationDocuments(t.Context(), "g2")
	require.NoError(t, err)
	require.Equal(t, [2]int{1, 0}, [2]int{complete, incomplete})

	// The source never contained this document as completed, so its keys are orphaned.
	orphans, err := c.OrphanedGenerationDocuments(t.Context(), "g2", 10)
	require.NoError(t, err)
	require.Len(t, orphans, 1)
	require.Equal(t, doc, orphans[0].DocumentID)
	require.NoError(t, c.ForgetGenerationDocument(t.Context(), "g2", doc))
	orphans, err = c.OrphanedGenerationDocuments(t.Context(), "g2", 10)
	require.NoError(t, err)
	require.Empty(t, orphans)

	_, err = c.BeginGenerationDocument(t.Context(), "absent", doc, []string{"a"})
	require.Error(t, err)
	require.Error(t, c.CompleteGenerationDocument(t.Context(), "g2", doc, "rev", uuid.NewString(), []string{"a"}, 0, 0), "completion needs a prior intent")
	require.Error(t, c.CompleteGenerationDocument(t.Context(), "g2", doc, "rev", "", []string{"a"}, 0, 0), "completion records the observed incarnation")
}

func TestCheckpointWritesInvalidateVerificationAndRefuseLiveTargets(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	verifiedGeneration(t, c, "g2", "digest")
	doc := uuid.NewString()
	_, err := c.BeginGenerationDocument(t.Context(), "g2", doc, []string{"a"})
	require.NoError(t, err)
	got, err := c.Generation(t.Context(), "g2")
	require.NoError(t, err)
	require.Equal(t, StateStaging, got.State, "a write after verification invalidates it")
	require.Empty(t, got.CorpusDigest)
	require.ErrorContains(t, c.ActivateGeneration(t.Context(), "g2", "digest", 0), "verified")

	require.NoError(t, c.RecordVerification(t.Context(), "g2", "digest", json.RawMessage(`{}`)))
	require.NoError(t, c.ActivateGeneration(t.Context(), "g2", "digest", 0))
	_, err = c.BeginGenerationDocument(t.Context(), "g2", doc, []string{"a"})
	require.ErrorIs(t, err, ErrLiveTarget)
	require.ErrorIs(t, c.CompleteGenerationDocument(t.Context(), "g2", doc, "rev", uuid.NewString(), []string{"a"}, 0, 0), ErrLiveTarget)
	require.ErrorIs(t, c.ForgetGenerationDocument(t.Context(), "g2", doc), ErrLiveTarget)
}

func TestSourceCorpusRevisionsFollowStoredContent(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	insert := func(collection, docType, text string) string {
		id := uuid.NewString()
		_, err := c.Pool.Exec(t.Context(), `INSERT INTO documents(id,content,status,collection,doc_type,chunk_count) VALUES($1,'body','completed',$2,$3,1)`, id, collection, docType)
		require.NoError(t, err)
		_, err = c.Pool.Exec(t.Context(), `INSERT INTO chunks(id,document_id,chunk_index,text,token_count) VALUES($1,$2,0,$3,2)`, uuid.NewString(), id, text)
		require.NoError(t, err)
		return id
	}
	first := insert("a", "report", "first text")
	second := insert("b", "note", "second text")
	for _, status := range []string{"processing", "failed"} {
		_, err := c.Pool.Exec(t.Context(), `INSERT INTO documents(id,content,status) VALUES($1,'body',$2)`, uuid.NewString(), status)
		require.NoError(t, err)
	}
	page, err := c.DocumentRevisions(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, page, 2, "only completed documents are migrated")
	byID := map[string]DocumentRevision{}
	for _, d := range page {
		byID[d.ID] = d
		require.Len(t, d.Revision, 64)
	}
	require.Equal(t, "a", byID[first].Collection)
	require.Equal(t, "note", byID[second].DocType)
	require.Equal(t, 1, byID[first].Chunks)
	require.Equal(t, 1, byID[first].DeclaredChunks)
	var incarnation string
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT COALESCE(incarnation, id)::text FROM documents WHERE id=$1`, first).Scan(&incarnation))
	require.Equal(t, incarnation, byID[first].Incarnation)
	// Document identity is immutable, so a historical row is inserted without an incarnation.
	historical := uuid.NewString()
	_, err = c.Pool.Exec(t.Context(), `INSERT INTO documents(id,content,status,chunk_count,incarnation) VALUES($1,'body','completed',0,NULL)`, historical)
	require.NoError(t, err)
	page, err = c.DocumentRevisions(t.Context(), "", 10)
	require.NoError(t, err)
	for _, d := range page {
		if d.ID == historical {
			require.Equal(t, historical, d.Incarnation, "historical rows use their ID as the incarnation")
		}
	}
	_, err = c.Pool.Exec(t.Context(), `DELETE FROM documents WHERE id=$1`, historical)
	require.NoError(t, err)
	_, err = c.Pool.Exec(t.Context(), `UPDATE documents SET chunk_count=3 WHERE id=$1`, first)
	require.NoError(t, err)
	page, err = c.DocumentRevisions(t.Context(), "", 10)
	require.NoError(t, err)
	for _, d := range page {
		if d.ID == first {
			require.Equal(t, 3, d.DeclaredChunks)
			require.Equal(t, 1, d.Chunks, "an inconsistent count stays visible to the caller")
			require.Equal(t, byID[first].Revision, d.Revision, "the declared count does not change the stored content revision")
		}
	}

	limited, err := c.DocumentRevisions(t.Context(), "", 1)
	require.NoError(t, err)
	require.Len(t, limited, 1)
	rest, err := c.DocumentRevisions(t.Context(), limited[0].ID, 10)
	require.NoError(t, err)
	require.Len(t, rest, 1)
	require.NotEqual(t, limited[0].ID, rest[0].ID)

	before := byID[first].Revision
	for name, change := range map[string]string{
		"text":       `UPDATE chunks SET text='edited' WHERE document_id=$1`,
		"count":      `UPDATE chunks SET token_count=9 WHERE document_id=$1`,
		"collection": `UPDATE documents SET collection='z' WHERE id=$1`,
		"type":       `UPDATE documents SET doc_type='memo' WHERE id=$1`,
	} {
		t.Run(name, func(t *testing.T) {
			_, execErr := c.Pool.Exec(t.Context(), change, first)
			require.NoError(t, execErr)
			after, loadErr := c.DocumentRevisions(t.Context(), "", 10)
			require.NoError(t, loadErr)
			for _, d := range after {
				if d.ID == first {
					require.NotEqual(t, before, d.Revision)
					before = d.Revision
				}
			}
		})
	}

	t.Run("incarnation", func(t *testing.T) {
		// Recreating a document under the same UUID and with identical content still changes its revision.
		var chunkKey string
		require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT id::text FROM chunks WHERE document_id=$1`, first).Scan(&chunkKey))
		_, execErr := c.Pool.Exec(t.Context(), `DELETE FROM documents WHERE id=$1`, first)
		require.NoError(t, execErr)
		_, execErr = c.Pool.Exec(t.Context(), `INSERT INTO documents(id,content,status,collection,doc_type,chunk_count) VALUES($1,'body','completed','z','memo',1)`, first)
		require.NoError(t, execErr)
		_, execErr = c.Pool.Exec(t.Context(), `INSERT INTO chunks(id,document_id,chunk_index,text,token_count) VALUES($1,$2,0,'edited',9)`, chunkKey, first)
		require.NoError(t, execErr)
		after, loadErr := c.DocumentRevisions(t.Context(), "", 10)
		require.NoError(t, loadErr)
		for _, d := range after {
			if d.ID == first {
				require.NotEqual(t, before, d.Revision)
			}
		}
	})

	snapshot, err := c.LoadDocumentSnapshot(t.Context(), second)
	require.NoError(t, err)
	require.NotNil(t, snapshot)
	require.Equal(t, byID[second].Revision, snapshot.Revision)
	require.Equal(t, "note", snapshot.DocType)
	require.Len(t, snapshot.Chunks, 1)
	chunk := snapshot.Chunks[0]
	require.Len(t, chunk.ID, 32, "chunk keys use the stored undashed form")
	require.NotContains(t, string(chunk.ID), "-")
	require.Equal(t, "second text", chunk.Text)
	require.Equal(t, domain.DocumentID(second), chunk.DocumentID)

	_, err = c.Pool.Exec(t.Context(), `UPDATE documents SET status='failed' WHERE id=$1`, second)
	require.NoError(t, err)
	snapshot, err = c.LoadDocumentSnapshot(t.Context(), second)
	require.NoError(t, err)
	require.Nil(t, snapshot, "a document that is no longer completed has no snapshot")
}

func TestSourceCorpusIncludesTenantForOwnedDocuments(t *testing.T) {
	parallelDatabaseTest(t)
	f := newOwnedFixture(t)
	req := ownedRequest(f.owner, "team", "owned corpus text")
	require.Equal(t, domain.AcceptAccepted, f.accept(t, req).Outcome)
	job := f.claim(t)
	done, err := f.c.CompleteJob(t.Context(), *job, []domain.Chunk{chunkFor(req.Document.ID, 0)}, domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, done)

	unownedID := uuid.NewString()
	_, err = f.c.Pool.Exec(t.Context(), `INSERT INTO documents(id,content,status,collection,doc_type,chunk_count) VALUES($1,'unowned','completed','','note',1)`, unownedID)
	require.NoError(t, err)
	_, err = f.c.Pool.Exec(t.Context(), `INSERT INTO chunks(id,document_id,chunk_index,text,token_count) VALUES($1,$2,0,'text',1)`, uuid.NewString(), unownedID)
	require.NoError(t, err)

	page, err := f.c.DocumentRevisions(t.Context(), "", 10)
	require.NoError(t, err)
	byID := map[string]DocumentRevision{}
	for _, rev := range page {
		byID[rev.ID] = rev
	}
	require.Equal(t, f.tenant, byID[string(req.Document.ID)].TenantID)
	require.Empty(t, byID[unownedID].TenantID)
	snap, err := f.c.LoadDocumentSnapshot(t.Context(), string(req.Document.ID))
	require.NoError(t, err)
	require.NotNil(t, snap)
	require.Equal(t, f.tenant, snap.TenantID)

	beforeRev := byID[unownedID].Revision
	f.importBatch(t, func(b map[string]any) {
		b["assignments"] = []grantEntry{grantAssignment(t, f.c, f.tenant, f.owner.ID, unownedID)}
	})
	snap, err = f.c.LoadDocumentSnapshot(t.Context(), unownedID)
	require.NoError(t, err)
	require.NotNil(t, snap)
	require.Equal(t, f.tenant, snap.TenantID)
	require.NotEqual(t, beforeRev, snap.Revision, "assigning a document updates its source revision")
}

func TestSourceCorpusSkipsDocumentsBeingDeleted(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	var ids []string
	for i := range 3 {
		id := uuid.NewString()
		ids = append(ids, id)
		_, err := c.Pool.Exec(t.Context(), `INSERT INTO documents(id,content,status,chunk_count) VALUES($1,'body','completed',1)`, id)
		require.NoError(t, err)
		_, err = c.Pool.Exec(t.Context(), `INSERT INTO chunks(id,document_id,chunk_index,text,token_count) VALUES($1,$2,0,$3,1)`, uuid.NewString(), id, "text")
		require.NoError(t, err, i)
	}
	receipt := `INSERT INTO document_deletions(document_id,incarnation,kind,vector_mode,finalized,held) VALUES($1,$2,'quarantine','local',$3,$4)`
	_, err := c.Pool.Exec(t.Context(), receipt, ids[0], uuid.NewString(), false, false)
	require.NoError(t, err)
	_, err = c.Pool.Exec(t.Context(), receipt, ids[1], uuid.NewString(), true, true)
	require.NoError(t, err)
	page, err := c.DocumentRevisions(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, page, 1, "documents with an open or held deletion receipt are not migrated")
	require.Equal(t, ids[2], page[0].ID)
	for _, id := range ids[:2] {
		snapshot, loadErr := c.LoadDocumentSnapshot(t.Context(), id)
		require.NoError(t, loadErr)
		require.Nil(t, snapshot)
	}
	_, err = c.Pool.Exec(t.Context(), `UPDATE document_deletions SET finalized=TRUE, held=FALSE WHERE document_id=$1`, ids[0])
	require.NoError(t, err)
	page, err = c.DocumentRevisions(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, page, 2, "a finalized receipt no longer blocks the document")
}

func TestGateToleratesASchemaThatPredatesVectorState(t *testing.T) {
	parallelDatabaseTest(t)
	c := migrationTestClient(t, startTestDatabase(t))
	// Admission and claims need later migrations. Defer the vector state
	// and the migrations that depend on it until the upgrade.
	applyMigrationsExcept(t, c, 16, 33, 39, 41, 42, 45, 47, 48, 49, 50, activationSwitchMigration, settlementPagesMigration)
	require.NoError(t, c.WritersOpen(t.Context()), "no record can freeze writers before migration 016")
	require.NoError(t, c.RunWriterOperation(t.Context(), domain.WriterOperationReconcile, "scoped", func(context.Context) error {
		return nil
	}))
	accepted, err := c.AcceptDocument(t.Context(), jobsRequest("accepted before the generation records exist"))
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, accepted.Outcome)
	job, err := c.ClaimJob(t.Context(), "worker", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)

	c.SetAuthzMode("service")
	require.ErrorIs(t, c.WritersOpen(t.Context()), domain.ErrGenerationMismatch)
	_, err = c.AcceptDocument(t.Context(), jobsRequest("configured replica before vector state"))
	require.ErrorIs(t, err, domain.ErrGenerationMismatch)
	c.SetAuthzMode("")

	c.SetVectorGeneration("g2")
	require.ErrorIs(t, c.WritersOpen(t.Context()), domain.ErrGenerationMismatch, "a named generation cannot be served without its record")
	c.SetVectorGeneration(LegacyGeneration)

	require.NoError(t, c.RunMigrations(t.Context()))
	requireRecordedMigrations(t, c)
	require.NoError(t, c.FreezeWriters(t.Context(), "g2"))
	require.ErrorIs(t, c.WritersOpen(t.Context()), domain.ErrWritersFrozen)
}

func TestOrphansFollowSourceEligibility(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	_, err := c.RegisterGeneration(t.Context(), stagingGeneration("g2"))
	require.NoError(t, err)
	ids := map[string]string{}
	for _, name := range []string{"current", "failed", "deleting", "removed"} {
		id := uuid.NewString()
		ids[name] = id
		status := "completed"
		if name == "failed" {
			status = "failed"
		}
		if name != "removed" {
			_, err = c.Pool.Exec(t.Context(), `INSERT INTO documents(id,content,status) VALUES($1,'body',$2)`, id, status)
			require.NoError(t, err)
		}
		_, err = c.BeginGenerationDocument(t.Context(), "g2", id, []string{name})
		require.NoError(t, err)
	}
	_, err = c.Pool.Exec(t.Context(), `INSERT INTO document_deletions(document_id,incarnation,kind,vector_mode,held,finalized)
 VALUES($1,$2,'quarantine','local',TRUE,TRUE)`, ids["deleting"], uuid.NewString())
	require.NoError(t, err)
	_, err = c.RegisterGeneration(t.Context(), stagingGeneration("g3"))
	require.NoError(t, err)
	_, err = c.BeginGenerationDocument(t.Context(), "g3", ids["removed"], []string{"other-generation"})
	require.NoError(t, err)
	orphans, err := c.OrphanedGenerationDocuments(t.Context(), "g2", 10)
	require.NoError(t, err)
	var got []string
	for _, o := range orphans {
		got = append(got, o.ChunkIDs...)
	}
	require.ElementsMatch(t, []string{"failed", "deleting", "removed"}, got, "a completed document being deleted is not eligible either")
	count, err := c.CountOrphanedGenerationDocuments(t.Context(), "g2")
	require.NoError(t, err)
	require.Equal(t, len(orphans), count)
	require.Equal(t, 3, count)
}

func TestMissingDocumentsAreThoseWithoutACurrentCheckpoint(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	for _, name := range []string{"g2", "g3"} {
		_, err := c.RegisterGeneration(t.Context(), stagingGeneration(name))
		require.NoError(t, err)
	}
	ids := map[string]string{}
	for _, name := range []string{"current", "unstaged", "begun", "replaced", "unconfirmed", "other-generation", "failed", "deleting", "processing"} {
		id := uuid.NewString()
		ids[name] = id
		status := "completed"
		switch name {
		case "failed":
			status = "failed"
		case "processing":
			status = "processing"
		}
		_, err := c.Pool.Exec(t.Context(), `INSERT INTO documents(id,content,status) VALUES($1,'body',$2)`, id, status)
		require.NoError(t, err)
	}
	_, err := c.Pool.Exec(t.Context(), `INSERT INTO document_deletions(document_id,incarnation,kind,vector_mode,held,finalized)
 VALUES($1,$2,'quarantine','local',TRUE,TRUE)`, ids["deleting"], uuid.NewString())
	require.NoError(t, err)
	incarnation := func(name string) string {
		var out string
		require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT COALESCE(incarnation, id)::text FROM documents WHERE id=$1`, ids[name]).Scan(&out))
		return out
	}
	complete := func(generation, name, source string) {
		_, beginErr := c.BeginGenerationDocument(t.Context(), generation, ids[name], []string{name})
		require.NoError(t, beginErr)
		require.NoError(t, c.CompleteGenerationDocument(t.Context(), generation, ids[name], "revision", source, []string{name}, 0, 1))
	}
	complete("g2", "current", incarnation("current"))
	complete("g2", "failed", incarnation("failed"))
	complete("g3", "other-generation", incarnation("other-generation"))
	complete("g2", "replaced", uuid.NewString())
	complete("g2", "unconfirmed", incarnation("unconfirmed"))
	_, err = c.Pool.Exec(t.Context(), `UPDATE vector_generation_documents SET complete=FALSE WHERE generation='g2' AND document_id=$1`, ids["unconfirmed"])
	require.NoError(t, err)
	_, err = c.BeginGenerationDocument(t.Context(), "g2", ids["begun"], []string{"begun"})
	require.NoError(t, err)

	missing, err := c.CountMissingGenerationDocuments(t.Context(), "g2")
	require.NoError(t, err)
	require.Equal(t, 5, missing, "unstaged, begun, replaced, unconfirmed and the one that only another generation holds; ineligible documents never count")

	complete("g2", "replaced", incarnation("replaced"))
	complete("g2", "begun", incarnation("begun"))
	missing, err = c.CountMissingGenerationDocuments(t.Context(), "g2")
	require.NoError(t, err)
	require.Equal(t, 3, missing)
	missing, err = c.CountMissingGenerationDocuments(t.Context(), "g3")
	require.NoError(t, err)
	require.Equal(t, 5, missing, "a generation counts only its own checkpoints: six documents are eligible and g3 holds one")
}

func TestVectorRowsMatchUsesPinnedGenerationTable(t *testing.T) {
	parallelDatabaseTest(t)
	c, legacy := vectorDatabase(t)
	ctx := t.Context()
	g2, err := CreateGenerationVectorStore(ctx, c, 3, "g2")
	require.NoError(t, err)
	docID := uuid.NewString()
	chunkID := uuid.NewString()
	_, err = c.Pool.Exec(ctx, `INSERT INTO documents(id,content,status,chunk_count) VALUES($1,'body','completed',1)`, docID)
	require.NoError(t, err)
	doc := BackfillDocument{DocumentID: docID, ChunkIDs: []string{chunkID}}
	require.NoError(t, legacy.Upsert(ctx, "", []domain.Chunk{{ID: domain.ChunkID(chunkID), DocumentID: domain.DocumentID(docID), Index: 0, Embedding: []float32{1, 0, 0}}}))

	matches, err := c.VectorRowsMatch(ctx, doc)
	require.NoError(t, err)
	require.True(t, matches)

	c.SetVectorGeneration("g2")
	matches, err = c.VectorRowsMatch(ctx, doc)
	require.NoError(t, err)
	require.False(t, matches, "active generation g2 must not read legacy chunk_vectors")

	require.NoError(t, g2.Upsert(ctx, "", []domain.Chunk{{ID: domain.ChunkID(chunkID), DocumentID: domain.DocumentID(docID), Index: 0, Embedding: []float32{1, 0, 0}}}))
	matches, err = c.VectorRowsMatch(ctx, doc)
	require.NoError(t, err)
	require.True(t, matches)
}

func TestFormatOpenDeletions(t *testing.T) {
	require.Empty(t, FormatOpenDeletions(0, nil))
	require.Empty(t, FormatOpenDeletions(1, nil))
	require.Empty(t, FormatOpenDeletions(0, []string{"a"}))
	require.Equal(t, " (a)", FormatOpenDeletions(1, []string{"a"}))
	require.Equal(t, " (a, b)", FormatOpenDeletions(2, []string{"a", "b"}))

	ids20 := make([]string, maxReportedOpenDeletions)
	for i := range ids20 {
		ids20[i] = fmt.Sprintf("id-%02d", i)
	}
	require.Equal(t, " ("+strings.Join(ids20, ", ")+", +5 more)", FormatOpenDeletions(25, ids20))

	emptyJSON, err := json.Marshal(Quiesce{Frozen: true, Settled: true})
	require.NoError(t, err)
	require.NotContains(t, string(emptyJSON), "open_deletion_ids")

	withIDsJSON, err := json.Marshal(Quiesce{Frozen: true, Settled: true, OpenDeletions: 1, OpenDeletionIDs: []string{"doc-1"}})
	require.NoError(t, err)
	require.Contains(t, string(withIDsJSON), `"open_deletion_ids":["doc-1"]`)
}

func TestActivationQuiesceErrorPrioritizesSettling(t *testing.T) {
	err := &ActivationQuiesceError{
		Quiesce: Quiesce{Frozen: true, RunningJobs: 3, OpenDeletions: 2},
		Window:  time.Minute,
	}
	require.EqualError(t, err, "postgres: the freeze is still settling; wait 1m0s after freezing")
}

func TestActivateRefusesAndNamesOpenDeletionReceipts(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	verifiedGeneration(t, c, "g2", "digest")

	openID := uuid.NewString()
	_, err := c.Pool.Exec(t.Context(), `INSERT INTO document_deletions(document_id,incarnation,kind,vector_mode) VALUES($1,$2,'qualified_intent','local')`, openID, uuid.NewString())
	require.NoError(t, err)

	err = c.ActivateGeneration(t.Context(), "g2", "digest", 0)
	var refusal *ActivationQuiesceError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, Quiesce{Frozen: true, Settled: true, OpenDeletions: 1, OpenDeletionIDs: []string{openID}}, refusal.Quiesce)
	require.Zero(t, refusal.Window)
	require.EqualError(t, err, fmt.Sprintf("postgres: 0 in-flight jobs and 1 open deletions (%s) must finish before activation", openID))

	_, err = c.Pool.Exec(t.Context(), `UPDATE document_deletions SET finalized=TRUE WHERE document_id=$1`, openID)
	require.NoError(t, err)
	require.NoError(t, c.ActivateGeneration(t.Context(), "g2", "digest", 0))
}

func TestQuiesceAndActivateBoundReportedOpenDeletionIDs(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	verifiedGeneration(t, c, "g2", "digest")

	ids := make([]string, 25)
	for i := range ids {
		ids[i] = uuid.NewString()
		_, err := c.Pool.Exec(t.Context(), `INSERT INTO document_deletions(document_id,incarnation,kind,vector_mode) VALUES($1,$2,'quarantine','local')`, ids[i], uuid.NewString())
		require.NoError(t, err)
	}
	slices.Sort(ids)

	q, err := c.WriterQuiesce(t.Context(), 0)
	require.NoError(t, err)
	require.Equal(t, 25, q.OpenDeletions)
	require.Len(t, q.OpenDeletionIDs, maxReportedOpenDeletions)
	require.Equal(t, ids[:maxReportedOpenDeletions], q.OpenDeletionIDs)
	require.Equal(t, " ("+strings.Join(ids[:maxReportedOpenDeletions], ", ")+", +5 more)", FormatOpenDeletions(q.OpenDeletions, q.OpenDeletionIDs))

	err = c.ActivateGeneration(t.Context(), "g2", "digest", 0)
	var refusal *ActivationQuiesceError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, q, refusal.Quiesce)
	require.EqualError(t, err, fmt.Sprintf("postgres: 0 in-flight jobs and 25 open deletions (%s, +5 more) must finish before activation", strings.Join(ids[:maxReportedOpenDeletions], ", ")))
	for _, omitted := range ids[maxReportedOpenDeletions:] {
		require.NotContains(t, err.Error(), omitted)
	}
}

func TestQuiesceIgnoresFinalizedHeldReceipts(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	verifiedGeneration(t, c, "g2", "digest")

	_, err := c.Pool.Exec(t.Context(), `INSERT INTO document_deletions(document_id,incarnation,kind,vector_mode,finalized,held) VALUES($1,$2,'quarantine','legacy',TRUE,TRUE)`, uuid.NewString(), uuid.NewString())
	require.NoError(t, err)

	q, err := c.WriterQuiesce(t.Context(), 0)
	require.NoError(t, err)
	require.Zero(t, q.OpenDeletions)
	require.Empty(t, q.OpenDeletionIDs)
	require.True(t, q.Quiet())
	require.NoError(t, c.ActivateGeneration(t.Context(), "g2", "digest", 0))
}

func TestUntaggedRevisionIsUnchanged(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	ctx := t.Context()
	docID := uuid.NewString()
	incID := uuid.NewString()
	chunkID := uuid.NewString()
	_, err := c.Pool.Exec(ctx, `INSERT INTO documents(id,incarnation,content,status,collection,doc_type,chunk_count) VALUES($1,$2,'body','completed','alpha','report',1)`, docID, incID)
	require.NoError(t, err)
	_, err = c.Pool.Exec(ctx, `INSERT INTO chunks(id,document_id,chunk_index,text,token_count) VALUES($1,$2,0,'hello world',2)`, chunkID, docID)
	require.NoError(t, err)

	revs, err := c.DocumentRevisions(ctx, "", 10)
	require.NoError(t, err)
	require.Len(t, revs, 1)
	rev := revs[0]
	require.False(t, rev.ScopedVectors)
	require.Empty(t, rev.VectorAttempt)
	require.False(t, rev.MutationPending)

	var want string
	err = c.Pool.QueryRow(ctx, `SELECT encode(sha256(convert_to(jsonb_build_array('v4', $1::text, 'report', 'alpha', '', '', 1,
		$2::text || ':0:2:' || encode(sha256(convert_to('hello world', 'UTF8')), 'hex'))::text, 'UTF8')), 'hex')`, incID, chunkID).Scan(&want)
	require.NoError(t, err)
	require.Equal(t, want, rev.Revision)
}

func TestTaggedRevisionFollowsPublishedAttempt(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	ctx := t.Context()
	docID := uuid.NewString()
	incID := uuid.NewString()
	att1 := uuid.NewString()
	att2 := uuid.NewString()
	_, err := c.Pool.Exec(ctx, `INSERT INTO documents(id,incarnation,content,status,collection,doc_type,chunk_count,scoped_vectors,vector_attempt) VALUES($1,$2,'body','completed','alpha','report',1,TRUE,$3)`, docID, incID, att1)
	require.NoError(t, err)
	_, err = c.Pool.Exec(ctx, `INSERT INTO chunks(id,document_id,chunk_index,text,token_count) VALUES($1,$2,0,'tagged chunk',2)`, uuid.NewString(), docID)
	require.NoError(t, err)

	revs, err := c.DocumentRevisions(ctx, "", 10)
	require.NoError(t, err)
	require.Len(t, revs, 1)
	require.True(t, revs[0].ScopedVectors)
	require.Equal(t, att1, revs[0].VectorAttempt)
	require.False(t, revs[0].MutationPending)

	total, unresolved, err := c.TaggedVectorDocuments(ctx)
	require.NoError(t, err)
	require.Equal(t, [2]int{1, 0}, [2]int{total, unresolved})

	_, err = c.Pool.Exec(ctx, `UPDATE documents SET vector_attempt=$2 WHERE id=$1`, docID, att2)
	require.NoError(t, err)
	after, err := c.DocumentRevisions(ctx, "", 10)
	require.NoError(t, err)
	require.Len(t, after, 1)
	require.Equal(t, att2, after[0].VectorAttempt)
	require.NotEqual(t, revs[0].Revision, after[0].Revision)

	_, err = c.Pool.Exec(ctx, `UPDATE documents SET vector_mutation_pending=TRUE WHERE id=$1`, docID)
	require.NoError(t, err)
	pendingRevs, err := c.DocumentRevisions(ctx, "", 10)
	require.NoError(t, err)
	require.True(t, pendingRevs[0].MutationPending)
	total, unresolved, err = c.TaggedVectorDocuments(ctx)
	require.NoError(t, err)
	require.Equal(t, [2]int{1, 1}, [2]int{total, unresolved})

	_, err = c.Pool.Exec(ctx, `UPDATE documents SET vector_mutation_pending=FALSE, vector_attempt=NULL WHERE id=$1`, docID)
	require.NoError(t, err)
	total, unresolved, err = c.TaggedVectorDocuments(ctx)
	require.NoError(t, err)
	require.Equal(t, [2]int{1, 1}, [2]int{total, unresolved})
}

func TestUnexpectedTaggedKeys(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	ctx := t.Context()
	doc1, inc1, att1 := uuid.NewString(), uuid.NewString(), uuid.NewString()
	doc2, inc2, att2 := uuid.NewString(), uuid.NewString(), uuid.NewString()
	untaggedID, untaggedInc, untaggedAtt := uuid.NewString(), uuid.NewString(), uuid.NewString()
	delID, delInc, delAtt := uuid.NewString(), uuid.NewString(), uuid.NewString()
	chunk1 := uuid.New()
	chunk2 := uuid.New()
	chunkUntagged := uuid.New()
	chunkDel := uuid.New()
	chunk1Hex := fmt.Sprintf("%x", chunk1[:])
	chunk2Hex := fmt.Sprintf("%x", chunk2[:])
	chunkUntaggedHex := fmt.Sprintf("%x", chunkUntagged[:])
	chunkDelHex := fmt.Sprintf("%x", chunkDel[:])

	_, err := c.Pool.Exec(ctx, `INSERT INTO documents(id,incarnation,content,status,chunk_count,scoped_vectors,vector_attempt) VALUES
		($1,$2,'b','completed',1,TRUE,$3),
		($4,$5,'b','completed',1,TRUE,$6),
		($7,$8,'b','completed',1,FALSE,$9),
		($10,$11,'b','completed',1,TRUE,$12)`,
		doc1, inc1, att1,
		doc2, inc2, att2,
		untaggedID, untaggedInc, untaggedAtt,
		delID, delInc, delAtt)
	require.NoError(t, err)
	_, err = c.Pool.Exec(ctx, `INSERT INTO chunks(id,document_id,chunk_index,text,token_count) VALUES
		($1,$2,0,'c1',1), ($3,$4,0,'c2',1), ($5,$6,0,'cu',1), ($7,$8,0,'cd',1)`,
		chunk1.String(), doc1, chunk2.String(), doc2, chunkUntagged.String(), untaggedID, chunkDel.String(), delID)
	require.NoError(t, err)
	_, err = c.Pool.Exec(ctx, `INSERT INTO document_deletions(document_id,incarnation,kind,vector_mode) VALUES($1,$2,'quarantine','revision')`, delID, delInc)
	require.NoError(t, err)

	validKey := doc1 + "/" + inc1 + "/" + att1 + "/" + chunk1Hex
	staleAttemptKey := doc1 + "/" + inc1 + "/" + att2 + "/" + chunk1Hex
	staleIncKey := doc1 + "/" + inc2 + "/" + att1 + "/" + chunk1Hex
	otherChunkKey := doc1 + "/" + inc1 + "/" + att1 + "/" + chunk2Hex
	untaggedKey := untaggedID + "/" + untaggedInc + "/" + untaggedAtt + "/" + chunkUntaggedHex
	deletingKey := delID + "/" + delInc + "/" + delAtt + "/" + chunkDelHex
	malformedDocKey := "not-a-uuid/" + inc1 + "/" + att1 + "/" + chunk1Hex
	dashedChunkKey := doc1 + "/" + inc1 + "/" + att1 + "/" + chunk1.String()

	keys := []TaggedVectorKey{
		{Key: validKey, DocumentID: doc1, Revision: inc1, Attempt: att1, ChunkID: chunk1Hex},
		{Key: staleAttemptKey, DocumentID: doc1, Revision: inc1, Attempt: att2, ChunkID: chunk1Hex},
		{Key: staleIncKey, DocumentID: doc1, Revision: inc2, Attempt: att1, ChunkID: chunk1Hex},
		{Key: otherChunkKey, DocumentID: doc1, Revision: inc1, Attempt: att1, ChunkID: chunk2Hex},
		{Key: untaggedKey, DocumentID: untaggedID, Revision: untaggedInc, Attempt: untaggedAtt, ChunkID: chunkUntaggedHex},
		{Key: deletingKey, DocumentID: delID, Revision: delInc, Attempt: delAtt, ChunkID: chunkDelHex},
		{Key: malformedDocKey, DocumentID: "not-a-uuid", Revision: inc1, Attempt: att1, ChunkID: chunk1Hex},
		{Key: dashedChunkKey, DocumentID: doc1, Revision: inc1, Attempt: att1, ChunkID: chunk1.String()},
	}
	extra, err := c.UnexpectedTaggedKeys(ctx, keys)
	require.NoError(t, err)
	require.Equal(t, []string{staleAttemptKey, staleIncKey, otherChunkKey, untaggedKey, deletingKey, malformedDocKey, dashedChunkKey}, extra)

	malformedOnly, err := c.UnexpectedTaggedKeys(ctx, []TaggedVectorKey{{Key: malformedDocKey, DocumentID: "not-a-uuid", Revision: inc1, Attempt: att1, ChunkID: chunk1Hex}})
	require.NoError(t, err)
	require.Equal(t, []string{malformedDocKey}, malformedOnly)

	emptyExtra, err := c.UnexpectedTaggedKeys(ctx, nil)
	require.NoError(t, err)
	require.Empty(t, emptyExtra)
}

func TestManifestedDocumentKeepsManifestKeys(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	ctx := t.Context()
	docID, incID, attempt, revID := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	chunk := uuid.New()
	chunkHex := fmt.Sprintf("%x", chunk[:])
	_, err := c.Pool.Exec(ctx, `INSERT INTO documents(id,incarnation,content,status,collection,doc_type,chunk_count,scoped_vectors,vector_attempt) VALUES($1,$2,'body','completed','alpha','report',1,TRUE,$3)`, docID, incID, attempt)
	require.NoError(t, err)
	_, err = c.Pool.Exec(ctx, `INSERT INTO chunks(id,document_id,chunk_index,text,token_count) VALUES($1,$2,0,'manifested chunk',2)`, chunk.String(), docID)
	require.NoError(t, err)

	tagged, err := c.DocumentRevisions(ctx, "", 10)
	require.NoError(t, err)
	require.Len(t, tagged, 1)
	require.Empty(t, tagged[0].ActiveRevisionID)
	taggedKey := docID + "/" + incID + "/" + attempt + "/" + chunkHex
	extra, err := c.UnexpectedTaggedKeys(ctx, []TaggedVectorKey{{Key: taggedKey, DocumentID: docID, Revision: incID, Attempt: attempt, ChunkID: chunkHex}})
	require.NoError(t, err)
	require.Empty(t, extra)

	_, err = c.Pool.Exec(ctx, `INSERT INTO hosted_vector_manifests(revision_id,document_id,incarnation,attempt,id_prefix,vector_ids,chunk_ids,state)
		VALUES($1,$2,$3,1,$4,ARRAY[$5::text],ARRAY[$6::uuid],'active')`, revID, docID, incID, docID+"#"+revID+"#", docID+"#"+revID+"#0", chunk.String())
	require.NoError(t, err)
	_, err = c.Pool.Exec(ctx, `INSERT INTO hosted_vector_revisions(document_id,incarnation,active_revision_id) VALUES($1,$2,$3)`, docID, incID, revID)
	require.NoError(t, err)

	manifested, err := c.DocumentRevisions(ctx, "", 10)
	require.NoError(t, err)
	require.Len(t, manifested, 1)
	require.Equal(t, revID, manifested[0].ActiveRevisionID)
	require.NotEqual(t, tagged[0].Revision, manifested[0].Revision)
	var want string
	err = c.Pool.QueryRow(ctx, `SELECT encode(sha256(convert_to(jsonb_build_array('v4', $1::text, 'report', 'alpha', '', $3::text, 1,
		$2::text || ':0:2:' || encode(sha256(convert_to('manifested chunk', 'UTF8')), 'hex'))::text, 'UTF8')), 'hex')`, incID, chunk.String(), revID).Scan(&want)
	require.NoError(t, err)
	require.Equal(t, want, manifested[0].Revision, "a manifested document hashes like an untagged one, whatever its tagged marker")

	total, unresolved, err := c.TaggedVectorDocuments(ctx)
	require.NoError(t, err)
	require.Equal(t, [2]int{0, 0}, [2]int{total, unresolved})
	extra, err = c.UnexpectedTaggedKeys(ctx, []TaggedVectorKey{{Key: taggedKey, DocumentID: docID, Revision: incID, Attempt: attempt, ChunkID: chunkHex}})
	require.NoError(t, err)
	require.Equal(t, []string{taggedKey}, extra)
}

func TestUnexpectedChunkKeysFollowsDocumentFormat(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	ctx := t.Context()
	taggedID, taggedInc, taggedAtt := uuid.NewString(), uuid.NewString(), uuid.NewString()
	untaggedID, untaggedInc := uuid.NewString(), uuid.NewString()
	taggedChunk, untaggedChunk, orphanChunk := uuid.New(), uuid.New(), uuid.New()
	taggedKey := fmt.Sprintf("%x", taggedChunk[:])
	untaggedKey := fmt.Sprintf("%x", untaggedChunk[:])
	orphanKey := fmt.Sprintf("%x", orphanChunk[:])

	_, err := c.Pool.Exec(ctx, `INSERT INTO documents(id,incarnation,content,status,chunk_count,scoped_vectors,vector_attempt) VALUES
		($1,$2,'b','completed',1,TRUE,$3),
		($4,$5,'b','completed',1,FALSE,NULL)`, taggedID, taggedInc, taggedAtt, untaggedID, untaggedInc)
	require.NoError(t, err)
	_, err = c.Pool.Exec(ctx, `INSERT INTO chunks(id,document_id,chunk_index,text,token_count) VALUES
		($1,$2,0,'t',1), ($3,$4,0,'u',1)`, taggedChunk.String(), taggedID, untaggedChunk.String(), untaggedID)
	require.NoError(t, err)

	manifestedID, manifestedInc, manifestedRev := uuid.NewString(), uuid.NewString(), uuid.NewString()
	manifestedChunk := uuid.New()
	manifestedBare := fmt.Sprintf("%x", manifestedChunk[:])
	manifestedKey := manifestedID + "#" + manifestedRev + "#0"
	_, err = c.Pool.Exec(ctx, `INSERT INTO documents(id,incarnation,content,status,chunk_count,scoped_vectors,vector_attempt) VALUES($1,$2,'b','completed',1,TRUE,$3)`, manifestedID, manifestedInc, uuid.NewString())
	require.NoError(t, err)
	_, err = c.Pool.Exec(ctx, `INSERT INTO chunks(id,document_id,chunk_index,text,token_count) VALUES($1,$2,0,'m',1)`, manifestedChunk.String(), manifestedID)
	require.NoError(t, err)
	_, err = c.Pool.Exec(ctx, `INSERT INTO hosted_vector_manifests(revision_id,document_id,incarnation,attempt,id_prefix,vector_ids,chunk_ids,state)
		VALUES($1,$2,$3,1,$4,ARRAY[$5::text],ARRAY[$6::uuid],'active')`, manifestedRev, manifestedID, manifestedInc, manifestedID+"#"+manifestedRev+"#", manifestedKey, manifestedChunk.String())
	require.NoError(t, err)
	_, err = c.Pool.Exec(ctx, `INSERT INTO hosted_vector_revisions(document_id,incarnation,active_revision_id) VALUES($1,$2,$3)`, manifestedID, manifestedInc, manifestedRev)
	require.NoError(t, err)

	keys := []string{taggedKey, untaggedKey, orphanKey, "not-a-chunk-key", manifestedBare, manifestedKey}
	hosted, err := c.UnexpectedChunkKeys(ctx, keys, true)
	require.NoError(t, err)
	require.Equal(t, []string{taggedKey, orphanKey, "not-a-chunk-key", manifestedBare}, hosted, "a hosted target keeps a tagged document only under its tagged keys and a manifested one only under its manifest keys")

	relational, err := c.UnexpectedChunkKeys(ctx, keys, false)
	require.NoError(t, err)
	require.Equal(t, []string{orphanKey, "not-a-chunk-key", manifestedBare, manifestedKey}, relational, "a PostgreSQL target holds tagged documents under the bare key")
}
