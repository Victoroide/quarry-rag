package postgres

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func pineconeGeneration(name string) Generation {
	return Generation{Name: name, Store: "pinecone", Target: "quarry-" + name, Host: "host-" + name, Profile: generationProfile(), Origin: OriginRecorded}
}

type admittedFixture struct {
	id          domain.DocumentID
	receipt     string
	incarnation string
}

// admitFixture reserves a fixture bound to the given store identity and leaves
// its ingestion job pending.
func admitFixture(t *testing.T, c *Client, identity string) admittedFixture {
	t.Helper()
	return admitFixtureContext(t.Context(), t, c, identity)
}

func admitFixtureContext(ctx context.Context, t *testing.T, c *Client, identity string) admittedFixture {
	t.Helper()
	f := admittedFixture{id: fixtureShapedID(), receipt: uuid.NewString()}
	accepted, err := c.AcceptDocument(ctx, fixtureRequest(f.id, f.receipt, identity))
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, accepted.Outcome)
	f.incarnation = accepted.Incarnation
	return f
}

func completeFixture(t *testing.T, c *Client, f admittedFixture, identity string) {
	t.Helper()
	job, err := c.ClaimJobForFixtureStore(t.Context(), "worker", time.Minute, 3, identity)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, f.id, job.Document.ID)
	done, err := c.CompleteJob(t.Context(), *job, nil, domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, done)
}

func deleteFixture(t *testing.T, c *Client, f admittedFixture, identity string) string {
	t.Helper()
	return deleteFixtureContext(t.Context(), t, c, f, identity)
}

func deleteFixtureContext(ctx context.Context, t *testing.T, c *Client, f admittedFixture, identity string) string {
	t.Helper()
	state, err := c.DeleteEvaluationFixture(ctx, f.id, f.receipt, f.incarnation, identity, func(context.Context) error { return nil })
	require.NoError(t, err)
	return state
}

func TestStoreSwitchRefusesFixturesBoundElsewhere(t *testing.T) {
	target := pineconeGeneration("g2")
	identity := domain.FixtureVectorIdentity(target.Store, target.Target, target.Host)
	require.NotEqual(t, "postgres", identity)

	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *Client) admittedFixture
	}{
		{"pending job", func(t *testing.T, c *Client) admittedFixture { return admitFixture(t, c, "postgres") }},
		{"completed fixture", func(t *testing.T, c *Client) admittedFixture {
			f := admitFixture(t, c, "postgres")
			completeFixture(t, c, f, "postgres")
			return f
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := jobsDatabase(t)
			_, err := c.RegisterGeneration(t.Context(), target)
			require.NoError(t, err)
			f := tc.setup(t, c)

			err = c.FreezeWriters(t.Context(), "g2")
			require.ErrorIs(t, err, ErrFixtureReceipts)
			state, err := c.VectorState(t.Context())
			require.NoError(t, err)
			require.False(t, state.Frozen, "the refusal precedes the freeze, so writers keep running")
			require.NoError(t, c.WritersOpen(t.Context()))

			require.Equal(t, domain.FixtureDeleted, deleteFixture(t, c, f, "postgres"), "the original receipt still cleans the fixture")
			require.NoError(t, c.FreezeWriters(t.Context(), "g2"))
			require.NoError(t, c.RecordVerification(t.Context(), "g2", "digest", json.RawMessage(`{"passed":true}`)))
			require.NoError(t, c.ActivateGeneration(t.Context(), "g2", "digest", 0))
			state, err = c.VectorState(t.Context())
			require.NoError(t, err)
			require.Equal(t, "g2", state.Active)
		})
	}

	t.Run("unknown legacy binding", func(t *testing.T) {
		c := jobsDatabase(t)
		_, err := c.RegisterGeneration(t.Context(), target)
		require.NoError(t, err)
		f := admitFixture(t, c, "postgres")
		_, err = c.Pool.Exec(t.Context(), `UPDATE evaluation_fixtures SET vector_identity=NULL WHERE document_id=$1`, string(f.id))
		require.NoError(t, err)
		require.ErrorIs(t, c.FreezeWriters(t.Context(), "g2"), ErrFixtureReceipts)
		require.Equal(t, domain.FixtureWrongStore, deleteFixture(t, c, f, "postgres"), "an unknown binding cannot be deleted by receipt")
		require.ErrorIs(t, c.FreezeWriters(t.Context(), "g2"), ErrFixtureReceipts)
	})

	t.Run("retired receipt", func(t *testing.T) {
		c := jobsDatabase(t)
		_, err := c.RegisterGeneration(t.Context(), target)
		require.NoError(t, err)
		status, err := c.ReconcileEvaluationFixture(t.Context(), fixtureShapedID(), uuid.NewString())
		require.NoError(t, err)
		require.Equal(t, domain.FixtureRetired, status.State)
		require.NoError(t, c.FreezeWriters(t.Context(), "g2"))
	})

	t.Run("same store", func(t *testing.T) {
		c := jobsDatabase(t)
		_, err := c.RegisterGeneration(t.Context(), stagingGeneration("g3"))
		require.NoError(t, err)
		admitFixture(t, c, "postgres")
		require.NoError(t, c.FreezeWriters(t.Context(), "g3"), "a PostgreSQL fixture stays serviceable on another PostgreSQL generation")
	})

	t.Run("matching Pinecone binding", func(t *testing.T) {
		c := jobsDatabase(t)
		_, err := c.RegisterGeneration(t.Context(), target)
		require.NoError(t, err)
		admitFixture(t, c, identity)
		require.NoError(t, c.FreezeWriters(t.Context(), "g2"))
	})

	for _, tc := range []struct {
		name        string
		ddl         string
		shadowState bool
		stranded    bool
		wantError   string
		wantIs      error
	}{
		{
			name:      "gate shadowed during fixture check",
			ddl:       counterfeitGate,
			wantError: "vector writer gate and state resolve to different schemas",
		},
		{
			name:        "state shadowed during fixture check",
			ddl:         counterfeitState,
			shadowState: true,
			wantError:   "vector writer gate and state resolve to different schemas",
		},
		{
			name:        "gate and state move together during fixture check",
			ddl:         counterfeitGate + ";\n" + counterfeitState,
			shadowState: true,
			wantError:   "vector writer schema changed during fixture check",
		},
		{
			name:      "gate disappears during fixture check",
			ddl:       `ALTER FUNCTION corpus.vector_writer_state() RENAME TO hidden_vector_writer_state`,
			wantError: "vector writer gate and state resolve to different schemas",
		},
		{
			name:      "state of another shape shadowed during fixture check",
			ddl:       `CREATE TABLE {writer}.vector_state (singleton boolean PRIMARY KEY DEFAULT TRUE); INSERT INTO {writer}.vector_state VALUES (TRUE); GRANT SELECT ON {writer}.vector_state TO {writer}`,
			wantError: "vector writer gate and state resolve to different schemas",
		},
		{
			name:        "shadowed state naming the target cannot hide stranded receipts",
			ddl:         counterfeitState,
			shadowState: true,
			stranded:    true,
			wantIs:      ErrFixtureReceipts,
		},
		{
			name:        "shadowed gate and state naming the target cannot hide stranded receipts",
			ddl:         counterfeitGate + ";\n" + counterfeitState,
			shadowState: true,
			stranded:    true,
			wantIs:      ErrFixtureReceipts,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMetadataFixture(t, "corpus")
			_, err := f.owner.RegisterGeneration(t.Context(), target)
			require.NoError(t, err)
			if tc.stranded {
				fixture := admitFixture(t, f.owner, "postgres")
				completeFixture(t, f.owner, fixture, "postgres")
				require.ErrorIs(t, f.owner.FreezeWriters(t.Context(), target.Name), ErrFixtureReceipts)
			}

			tracer := &stagedStatementTracer{steps: []stagedStatement{{
				// The first vector state read of a freeze is the fixture guard's.
				match: func(sql string) bool { return strings.HasPrefix(sql, "SELECT "+vectorStateColumns+" FROM ") },
				run: func(ctx context.Context) {
					// Commit DDL on the admin connection before the guard reads the state.
					grantExecContext(ctx, t, f.admin, f.roles.sql(tc.ddl))
					if tc.shadowState {
						// The shadow names the target as already active, so a guard that read it would skip the receipts.
						// The counterfeit table has no default for the host the state read scans.
						grantExecContext(ctx, t, f.admin, f.roles.sql(`UPDATE {writer}.vector_state SET active_generation=$1, legacy_host=''`), target.Name)
					}
				},
			}}}
			control := f.login(t, "", WithQueryTracer(tracer))
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			freezeErr := control.FreezeWriters(ctx, target.Name)
			require.Equal(t, 1, tracer.fired(), "the fixture guard's state read must trigger the DDL")
			state, err := f.owner.VectorState(t.Context())
			require.NoError(t, err)
			if tc.wantIs != nil {
				assert.ErrorIs(t, freezeErr, tc.wantIs)
			} else {
				assert.ErrorContains(t, freezeErr, tc.wantError)
			}
			require.False(t, state.Frozen)
		})
	}
}

// stagedStatement runs once, before the first statement matching it that a
// client sends after the previous step has run.
type stagedStatement struct {
	match func(string) bool
	run   func(context.Context)
}

// stagedStatementTracer stages DDL from another session at chosen points of a
// call. Steps run in order on the calling goroutine.
type stagedStatementTracer struct {
	steps []stagedStatement
	next  int
}

func (tr *stagedStatementTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if tr.next < len(tr.steps) && tr.steps[tr.next].match(data.SQL) {
		step := tr.steps[tr.next]
		tr.next++
		step.run(ctx)
	}
	return ctx
}

func (*stagedStatementTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// fired reports how many steps have run.
func (tr *stagedStatementTracer) fired() int { return tr.next }

func TestActivationRepeatsTheFixtureCheck(t *testing.T) {
	c := jobsDatabase(t)
	target := pineconeGeneration("g2")
	_, err := c.RegisterGeneration(t.Context(), target)
	require.NoError(t, err)
	f := admitFixture(t, c, domain.FixtureVectorIdentity(target.Store, target.Target, target.Host))
	require.NoError(t, c.FreezeWriters(t.Context(), "g2"))
	require.NoError(t, c.RecordVerification(t.Context(), "g2", "digest", json.RawMessage(`{"passed":true}`)))

	_, err = c.Pool.Exec(t.Context(), `UPDATE evaluation_fixtures SET vector_identity='postgres' WHERE document_id=$1`, string(f.id))
	require.NoError(t, err)
	require.ErrorIs(t, c.ActivateGeneration(t.Context(), "g2", "digest", 0), ErrFixtureReceipts)
	state, err := c.VectorState(t.Context())
	require.NoError(t, err)
	require.Equal(t, LegacyGeneration, state.Active, "a refused activation leaves the live generation unchanged")

	_, err = c.Pool.Exec(t.Context(), `UPDATE evaluation_fixtures SET active_document_id=NULL WHERE document_id=$1`, string(f.id))
	require.NoError(t, err)
	require.NoError(t, c.ActivateGeneration(t.Context(), "g2", "digest", 0))
}

// TestActivationFixtureCheckUsesTheLockedState stages, without DATABASE_SCHEMA,
// a vector_state in a schema ahead of the corpus between the activation's state
// lock and its fixture check. The shadow names the target as active, and it
// leaves the search path before the switch so the switch lands on the corpus.
func TestActivationFixtureCheckUsesTheLockedState(t *testing.T) {
	target := pineconeGeneration("g2")
	f := newMetadataFixture(t, "corpus")
	admitFixture(t, f.owner, "postgres")
	// The freeze precedes registration, so the fixture check of the freeze
	// passes and only activation can see the receipt the target would strand.
	require.NoError(t, f.owner.FreezeWriters(t.Context(), target.Name))
	_, err := f.owner.RegisterGeneration(t.Context(), target)
	require.NoError(t, err)
	require.NoError(t, f.owner.RecordVerification(t.Context(), target.Name, "digest", json.RawMessage(`{"passed":true}`)))
	require.ErrorIs(t, f.owner.ActivateGeneration(t.Context(), target.Name, "digest", 0), ErrFixtureReceipts, "the receipt is stranded before the shadow exists")

	tracer := &stagedStatementTracer{steps: []stagedStatement{
		{
			// The target lock follows the state lock and precedes the fixture check.
			match: func(sql string) bool {
				return strings.HasSuffix(sql, "vector_generations WHERE name=$1 FOR UPDATE")
			},
			run: func(ctx context.Context) {
				grantExecContext(ctx, t, f.admin, f.roles.sql(counterfeitState))
				// A settled freeze for the target, so only the fixture check can refuse.
				grantExecContext(ctx, t, f.admin, f.roles.sql(`UPDATE {writer}.vector_state SET active_generation=$1,
					frozen=TRUE, frozen_at=now()-interval '1 hour', freeze_generation=$1, legacy_host=''`), target.Name)
			},
		},
		{
			// Renaming the schema needs no lock on the shadow, which the session may hold.
			match: func(sql string) bool {
				return strings.HasPrefix(sql, "SELECT "+writerQuiesceColumns(quotedSchema("corpus")+"."))
			},
			run: func(ctx context.Context) {
				grantExecContext(ctx, t, f.admin, f.roles.sql(`ALTER SCHEMA {writer} RENAME TO {writer}_moved`))
			},
		},
	}}
	control := f.login(t, "", WithQueryTracer(tracer))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	activateErr := control.ActivateGeneration(ctx, target.Name, "digest", 0)
	require.Positive(t, tracer.fired(), "the target lock must stage the shadow")
	require.ErrorIs(t, activateErr, ErrFixtureReceipts)
	state, err := f.owner.VectorState(t.Context())
	require.NoError(t, err)
	require.Equal(t, LegacyGeneration, state.Active, "a refused activation leaves the corpus serving the live generation")
	generation, err := f.owner.Generation(t.Context(), target.Name)
	require.NoError(t, err)
	require.Equal(t, StateVerified, generation.State)
}

// shadowStateOfAnotherShape is a vector_state ahead of the corpus that has none
// of the state columns.
const shadowStateOfAnotherShape = `CREATE TABLE {writer}.vector_state (singleton boolean PRIMARY KEY DEFAULT TRUE);
	INSERT INTO {writer}.vector_state VALUES (TRUE); GRANT SELECT ON {writer}.vector_state TO {writer}`

// TestFreezeReportsTheLockedCorpusState commits, without DATABASE_SCHEMA, a
// vector_state ahead of the corpus while a freeze for another generation holds
// the corpus row. The refusal must describe the row the freeze locked.
func TestFreezeReportsTheLockedCorpusState(t *testing.T) {
	isLock := func(sql string) bool { return strings.Contains(sql, "vector_state s WHERE singleton FOR UPDATE") }
	isUpdate := func(sql string) bool {
		return strings.HasPrefix(sql, "UPDATE ") && strings.Contains(sql, "vector_state SET frozen=TRUE")
	}
	for _, tc := range []struct {
		name         string
		at           func(string) bool
		anotherShape bool
		barrier      bool
	}{
		{name: "state naming another freeze committed before the lock", at: isLock},
		{name: "state of another shape committed before the lock", at: isLock, anotherShape: true},
		{name: "state naming another freeze committed before the update", at: isUpdate},
		{name: "state of another shape committed before the update", at: isUpdate, anotherShape: true},
		{name: "state naming another freeze with the durable barrier enabled", at: isUpdate, barrier: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newMetadataFixture(t, "corpus")
			if tc.barrier {
				grantExec(t, f.owner, enableBarrier)
			}
			require.NoError(t, f.owner.FreezeWriters(ctx, "first"))
			before, err := f.owner.VectorState(ctx)
			require.NoError(t, err)
			tracer := &stagedStatementTracer{steps: []stagedStatement{{match: tc.at, run: func(ctx context.Context) {
				if tc.anotherShape {
					grantExecContext(ctx, t, f.admin, f.roles.sql(shadowStateOfAnotherShape))
					return
				}
				grantExecContext(ctx, t, f.admin, f.roles.sql(counterfeitState))
				grantExecContext(ctx, t, f.admin, f.roles.sql(`UPDATE {writer}.vector_state SET frozen=TRUE, frozen_at=now(), freeze_generation='shadow', legacy_host=''`))
			}}}}
			control := f.login(t, "", WithQueryTracer(tracer))
			require.EqualError(t, control.FreezeWriters(ctx, "second"), `postgres: writers are already frozen for generation "first"`)
			require.Equal(t, 1, tracer.fired(), "the staged DDL must commit during the freeze")
			after, err := f.owner.VectorState(ctx)
			require.NoError(t, err)
			require.Equal(t, before, after, "a refused freeze leaves the corpus state unchanged")
		})
	}
}

// Tables placed in the writer login's own schema, ahead of the corpus, that a
// check reading through the search path would take for the corpus's own.
const (
	shadowFixtures = `CREATE TABLE {writer}.evaluation_fixtures (LIKE corpus.evaluation_fixtures);
		GRANT SELECT ON {writer}.evaluation_fixtures TO {writer}`
	shadowRegistry = `CREATE TABLE {writer}.vector_generations (LIKE corpus.vector_generations);
		GRANT SELECT, UPDATE ON {writer}.vector_generations TO {writer}`
	shadowRegistryCopy = shadowRegistry + `;
		INSERT INTO {writer}.vector_generations SELECT * FROM corpus.vector_generations`
)

func TestFreezeFixtureCheckReadsTheWriterCorpus(t *testing.T) {
	target := pineconeGeneration("g2")
	identity := domain.FixtureVectorIdentity(target.Store, target.Target, target.Host)
	const targetOnFixtureStore = shadowRegistryCopy + `;
		UPDATE {writer}.vector_generations SET store='postgres' WHERE name='g2'`
	for _, tc := range []struct {
		name        string
		ddl         string
		serviceable bool
	}{
		{name: "empty fixtures ahead of the corpus", ddl: shadowFixtures},
		{name: "registry without the target ahead of the corpus", ddl: shadowRegistry},
		{name: "registry binding the target to the fixture's store ahead of the corpus", ddl: targetOnFixtureStore},
		{name: "registry binding the target elsewhere cannot refuse a serviceable fixture", ddl: targetOnFixtureStore, serviceable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newMetadataFixture(t, "corpus")
			_, err := f.owner.RegisterGeneration(ctx, target)
			require.NoError(t, err)
			if tc.serviceable {
				admitFixture(t, f.owner, identity)
			} else {
				fixture := admitFixture(t, f.owner, "postgres")
				completeFixture(t, f.owner, fixture, "postgres")
			}
			f.exec(t, tc.ddl)
			freezeErr := f.login(t, "").FreezeWriters(ctx, target.Name)
			state, err := f.owner.VectorState(ctx)
			require.NoError(t, err)
			if tc.serviceable {
				require.NoError(t, freezeErr)
				require.True(t, state.Frozen)
				return
			}
			require.ErrorIs(t, freezeErr, ErrFixtureReceipts)
			require.False(t, state.Frozen, "the refusal precedes the freeze")
		})
	}
}

func TestActivationFixtureCheckReadsTheWriterCorpus(t *testing.T) {
	target := pineconeGeneration("g2")
	for _, tc := range []struct{ name, ddl string }{
		{"empty fixtures ahead of the corpus", shadowFixtures},
		{"registry without the target ahead of the corpus", shadowRegistry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newMetadataFixture(t, "corpus")
			admitFixture(t, f.owner, "postgres")
			// The freeze precedes registration, so only activation can see the
			// receipt the target would strand.
			require.NoError(t, f.owner.FreezeWriters(ctx, target.Name))
			_, err := f.owner.RegisterGeneration(ctx, target)
			require.NoError(t, err)
			require.NoError(t, f.owner.RecordVerification(ctx, target.Name, "digest", json.RawMessage(`{"passed":true}`)))
			f.exec(t, tc.ddl)
			require.ErrorIs(t, f.login(t, "").ActivateGeneration(ctx, target.Name, "digest", 0), ErrFixtureReceipts)
			state, err := f.owner.VectorState(ctx)
			require.NoError(t, err)
			require.Equal(t, LegacyGeneration, state.Active)
			row, err := f.owner.Generation(ctx, target.Name)
			require.NoError(t, err)
			require.Equal(t, StateVerified, row.State)
		})
	}
}
