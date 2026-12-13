package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// admissionRollbackLimit is the bound rollbackFencedWriterTx applies to every
// pool transaction that takes the database-wide admission lock outside the
// ingest and held-release paths.
const admissionRollbackLimit = 5 * time.Second

func legacyGenerationRecord(target string) Generation {
	return Generation{Name: LegacyGeneration, Store: "postgres", Target: target, Profile: generationProfile(), Origin: OriginAttested}
}

// admissionRollbackCase describes one operation that takes the admission lock.
// statement is the SQL text the caller is canceled in front of: the tracer
// pauses before the statement is dispatched, so only locks taken by earlier
// statements are held at the pause. state snapshots what the operation must
// leave unchanged. stateLockHeld says the vector_state row lock is already held
// at the pause.
type admissionRollbackCase struct {
	name, statement, prefix string
	stateLockHeld           bool
	call                    func(context.Context, *Client) error
	state                   func(context.Context, *testing.T, *pgx.Conn) string
	retry                   func(context.Context, *testing.T, *Client)
	prepare                 func(context.Context, *testing.T, *Client)
}

// requireVectorStateRowLock checks from a second session whether the vector_state
// row is locked by an open transaction.
func requireVectorStateRowLock(ctx context.Context, t *testing.T, observer *pgx.Conn, held bool) {
	t.Helper()
	var locked bool
	err := observer.QueryRow(ctx, `SELECT TRUE FROM vector_state FOR UPDATE NOWAIT`).Scan(&locked)
	if held {
		requireSQLState(t, err, "55P03")
		return
	}
	require.NoError(t, err)
	require.True(t, locked)
}

func scalarState(ctx context.Context, t *testing.T, observer *pgx.Conn, query string, args ...any) string {
	t.Helper()
	var state string
	require.NoError(t, observer.QueryRow(ctx, query, args...).Scan(&state))
	return state
}

// legacyRegistrationCase cancels RegisterGeneration in front of statement:
// before the vector_state row lock is requested, or after it is held.
func legacyRegistrationCase(name, statement, prefix string, stateLockHeld bool) admissionRollbackCase {
	return admissionRollbackCase{
		name: name, statement: statement, prefix: prefix, stateLockHeld: stateLockHeld,
		call: func(ctx context.Context, c *Client) error {
			_, err := c.RegisterGeneration(ctx, legacyGenerationRecord("chunk_vectors"))
			return err
		},
		state: func(ctx context.Context, t *testing.T, observer *pgx.Conn) string {
			return scalarState(ctx, t, observer, `SELECT COALESCE((SELECT to_jsonb(g)::text FROM vector_generations g WHERE name=$1),'absent')
				|| (SELECT to_jsonb(s)::text FROM vector_state s)`, LegacyGeneration)
		},
		retry: func(ctx context.Context, t *testing.T, c *Client) {
			registered, err := c.RegisterGeneration(ctx, legacyGenerationRecord("chunk_vectors"))
			require.NoError(t, err)
			require.Equal(t, LegacyGeneration, registered.Name)
			require.Equal(t, StateActive, registered.State)
			again, err := c.RegisterGeneration(ctx, legacyGenerationRecord("chunk_vectors"))
			require.NoError(t, err)
			require.Equal(t, registered, again)
		},
	}
}

func admissionRollbackCases() []admissionRollbackCase {
	quarantineID := domain.DocumentID(uuid.NewString())
	fixtureID, receipt := fixtureShapedID(), uuid.NewString()
	return []admissionRollbackCase{
		{
			name:      "quarantine",
			statement: `SELECT id::text FROM documents WHERE id=$1 FOR UPDATE`,
			prefix:    "check live document",
			call: func(ctx context.Context, c *Client) error {
				_, err := c.QuarantineDeletion(ctx, quarantineID, domain.QuarantineTarget{VectorMode: legacyVectors})
				return err
			},
			state: func(ctx context.Context, t *testing.T, observer *pgx.Conn) string {
				return scalarState(ctx, t, observer, `SELECT COALESCE((SELECT to_jsonb(r)::text FROM document_deletions r WHERE document_id=$1),'absent')`, quarantineID)
			},
			retry: func(ctx context.Context, t *testing.T, c *Client) {
				first, err := c.QuarantineDeletion(ctx, quarantineID, domain.QuarantineTarget{VectorMode: legacyVectors})
				require.NoError(t, err)
				require.Equal(t, "quarantine", first.Kind)
				require.Equal(t, "quarantined", first.Phase)
				again, err := c.QuarantineDeletion(ctx, quarantineID, domain.QuarantineTarget{VectorMode: legacyVectors})
				require.NoError(t, err)
				require.Equal(t, first, again)
			},
		},
		{
			name:      "freeze",
			statement: "SELECT " + vectorStateColumns + " FROM ", // the fixture guard's read through the resolved schema
			prefix:    "postgres: read vector state",
			call:      func(ctx context.Context, c *Client) error { return c.FreezeWriters(ctx, "g2") },
			state: func(ctx context.Context, t *testing.T, observer *pgx.Conn) string {
				return scalarState(ctx, t, observer, `SELECT to_jsonb(s)::text FROM vector_state s`)
			},
			retry: func(ctx context.Context, t *testing.T, c *Client) {
				require.NoError(t, c.FreezeWriters(ctx, "g2"))
				state, err := c.VectorState(ctx)
				require.NoError(t, err)
				require.True(t, state.Frozen)
				require.Equal(t, "g2", state.FreezeGeneration)
				require.NoError(t, c.ThawWriters(ctx))
			},
		},
		{
			name:      "evaluation fixture reconcile",
			statement: `SELECT active, frozen, profile_hash FROM vector_writer_state()`,
			prefix:    "postgres: read vector state",
			prepare:   func(ctx context.Context, t *testing.T, c *Client) { require.NoError(t, c.WritersOpen(ctx)) },
			call: func(ctx context.Context, c *Client) error {
				_, err := c.ReconcileEvaluationFixture(ctx, fixtureID, receipt)
				return err
			},
			state: func(ctx context.Context, t *testing.T, observer *pgx.Conn) string {
				return scalarState(ctx, t, observer, `SELECT COALESCE((SELECT to_jsonb(f)::text FROM evaluation_fixtures f WHERE document_id=$1),'absent')`, fixtureID)
			},
			retry: func(ctx context.Context, t *testing.T, c *Client) {
				status, err := c.ReconcileEvaluationFixture(ctx, fixtureID, receipt)
				require.NoError(t, err)
				require.Equal(t, domain.FixtureRetired, status.State)
				again, err := c.ReconcileEvaluationFixture(ctx, fixtureID, receipt)
				require.NoError(t, err)
				require.Equal(t, domain.FixtureRetired, again.State)
			},
		},
		legacyRegistrationCase("legacy generation registration",
			"SELECT "+vectorStateColumns+" FROM vector_state FOR UPDATE", "postgres: lock vector state", false),
		legacyRegistrationCase("legacy generation registration after the state lock",
			"INSERT INTO vector_generations(name", "postgres: register generation", true),
	}
}

func TestAdmissionLockRollbackDeadline(t *testing.T) {
	parallelDatabaseTest(t)
	for _, tc := range admissionRollbackCases() {
		t.Run(tc.name, func(t *testing.T) {
			releaseTrace := &ingestPoolReleaseTracer{}
			c, observer, ctx := ingestRollbackDatabase(t, releaseTrace)
			if tc.prepare != nil {
				tc.prepare(ctx, t, c)
			}
			before := tc.state(ctx, t, observer)

			var got error
			runCanceledRollbackWithin(ctx, t, c, observer, releaseTrace, admissionRollbackLimit, tc.statement, func(lockCtx context.Context) {
				requireIngestAdmissionLock(lockCtx, t, observer, true)
				if tc.stateLockHeld {
					requireVectorStateRowLock(lockCtx, t, observer, true)
				}
			}, func(opCtx context.Context) error {
				got = tc.call(opCtx, c)
				return got
			})
			require.ErrorContains(t, got, tc.prefix)

			requireIngestAdmissionLock(ctx, t, observer, false)
			requireVectorStateRowLock(ctx, t, observer, false)
			require.Equal(t, before, tc.state(ctx, t, observer), "the failed call leaves no receipt, fixture, generation or freeze behind")
			tc.retry(ctx, t, c)
		})
	}
}

func TestAdmissionLockRollbackOnRefusal(t *testing.T) {
	parallelDatabaseTest(t)
	freezeG2 := func(ctx context.Context, t *testing.T, c *Client) { require.NoError(t, c.FreezeWriters(ctx, "g2")) }
	for _, tc := range []struct {
		name string
		// setup prepares the refusal and returns the call that must fail.
		setup  func(context.Context, *testing.T, *Client) func(context.Context) error
		assert func(*testing.T, error)
	}{
		{
			name: "quarantine of a live document",
			setup: func(ctx context.Context, t *testing.T, c *Client) func(context.Context) error {
				accepted, err := c.AcceptDocument(ctx, jobsRequest("live document refuses quarantine"))
				require.NoError(t, err)
				require.Equal(t, domain.AcceptAccepted, accepted.Outcome)
				return func(ctx context.Context) error {
					_, err := c.QuarantineDeletion(ctx, accepted.DocumentID, domain.QuarantineTarget{VectorMode: legacyVectors})
					return err
				}
			},
			assert: func(t *testing.T, err error) { require.ErrorIs(t, err, domain.ErrDocumentExists) },
		},
		{
			name: "reconcile while frozen",
			setup: func(ctx context.Context, t *testing.T, c *Client) func(context.Context) error {
				freezeG2(ctx, t, c)
				return func(ctx context.Context) error {
					_, err := c.ReconcileEvaluationFixture(ctx, fixtureShapedID(), uuid.NewString())
					return err
				}
			},
			assert: func(t *testing.T, err error) { require.ErrorIs(t, err, domain.ErrWritersFrozen) },
		},
		{
			name: "freeze for another generation while frozen",
			setup: func(ctx context.Context, t *testing.T, c *Client) func(context.Context) error {
				freezeG2(ctx, t, c)
				return func(ctx context.Context) error { return c.FreezeWriters(ctx, "g3") }
			},
			assert: func(t *testing.T, err error) { require.ErrorContains(t, err, "already frozen") },
		},
		{
			name: "registration drift",
			setup: func(ctx context.Context, t *testing.T, c *Client) func(context.Context) error {
				_, err := c.RegisterGeneration(ctx, legacyGenerationRecord("chunk_vectors"))
				require.NoError(t, err)
				return func(ctx context.Context) error {
					_, err := c.RegisterGeneration(ctx, legacyGenerationRecord("chunk_vectors_other"))
					return err
				}
			},
			assert: func(t *testing.T, err error) { require.ErrorIs(t, err, ErrGenerationDrift) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, observer, ctx := ingestRollbackDatabase(t, ingestTxTracer{})
			refused := tc.setup(ctx, t, c)

			trace := &ingestTxTrace{}
			opCtx := context.WithValue(ctx, ingestTraceKey{}, trace)
			tc.assert(t, refused(opCtx))
			requirePromptRollbackWithin(opCtx, t, c, observer, trace, admissionRollbackLimit)
			require.Zero(t, trace.commits)
			requireIngestAdmissionLock(ctx, t, observer, false)
		})
	}
}

// admissionCalls lists the four operations that take the admission lock, each
// with an argument set that fails only after the transaction begins.
func admissionCalls() map[string]func(context.Context, *Client) error {
	return map[string]func(context.Context, *Client) error{
		"quarantine": func(ctx context.Context, c *Client) error {
			_, err := c.QuarantineDeletion(ctx, domain.DocumentID(uuid.NewString()), domain.QuarantineTarget{VectorMode: legacyVectors})
			return err
		},
		"freeze": func(ctx context.Context, c *Client) error { return c.FreezeWriters(ctx, "g2") },
		"reconcile": func(ctx context.Context, c *Client) error {
			_, err := c.ReconcileEvaluationFixture(ctx, fixtureShapedID(), uuid.NewString())
			return err
		},
		"registration": func(ctx context.Context, c *Client) error {
			_, err := c.RegisterGeneration(ctx, legacyGenerationRecord("chunk_vectors"))
			return err
		},
	}
}

func TestAdmissionLockRollbackSkipsFailedBegin(t *testing.T) {
	parallelDatabaseTest(t)
	c, observer, ctx := ingestRollbackDatabase(t, ingestTxTracer{})
	for name, call := range admissionCalls() {
		t.Run(name, func(t *testing.T) {
			trace := &ingestTxTrace{}
			canceled, cancel := context.WithCancel(context.WithValue(ctx, ingestTraceKey{}, trace))
			cancel()
			require.ErrorIs(t, call(canceled, c), context.Canceled)
			require.Empty(t, trace.rollbacks)
			require.Zero(t, trace.commits)
			require.Zero(t, c.Pool.Stat().AcquiredConns())
			requireIngestAdmissionLock(ctx, t, observer, false)
		})
	}
}

func TestAdmissionLockValidationSkipsBegin(t *testing.T) {
	parallelDatabaseTest(t)
	c, observer, ctx := ingestRollbackDatabase(t, ingestTxTracer{})
	for _, tc := range []struct {
		name, want string
		call       func(context.Context, *Client) error
	}{
		{"quarantine UUID", "invalid document UUID", func(ctx context.Context, c *Client) error {
			_, err := c.QuarantineDeletion(ctx, "not-a-uuid", domain.QuarantineTarget{VectorMode: legacyVectors})
			return err
		}},
		{"quarantine vector mode", "invalid quarantine vector mode", func(ctx context.Context, c *Client) error {
			_, err := c.QuarantineDeletion(ctx, domain.DocumentID(uuid.NewString()), domain.QuarantineTarget{VectorMode: "bogus"})
			return err
		}},
		{"freeze generation", "invalid generation name", func(ctx context.Context, c *Client) error { return c.FreezeWriters(ctx, "G2!") }},
		{"registration literal", "invalid generation name", func(ctx context.Context, c *Client) error {
			_, err := c.RegisterGeneration(ctx, Generation{})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trace := &ingestTxTrace{}
			opCtx := context.WithValue(ctx, ingestTraceKey{}, trace)
			acquired := c.Pool.Stat().AcquireCount()
			require.ErrorContains(t, tc.call(opCtx, c), tc.want)
			require.Equal(t, acquired, c.Pool.Stat().AcquireCount(), "validation fails before a connection is taken")
			require.Empty(t, trace.rollbacks)
			require.Zero(t, trace.commits)
			requireIngestAdmissionLock(ctx, t, observer, false)
		})
	}
}
