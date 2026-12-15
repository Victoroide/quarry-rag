package postgres

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// pooledRollbackLimit is the bound rollbackFencedWriterTx applies outside the
// ingest job transactions.
const pooledRollbackLimit = admissionRollbackLimit

// rollbackDiscard says how a connection whose rollback stalled leaves the pool.
type rollbackDiscard int

const (
	discardPooled    rollbackDiscard = iota // pgxpool receives and destroys the closed connection
	discardHijacked                         // the caller hijacks and closes it
	discardDedicated                        // the connection never belonged to the pool
)

type rollbackSubject struct {
	call  func(context.Context) error
	held  func(ctx context.Context, t *testing.T, observer *pgx.Conn, held bool)
	state func(context.Context, *testing.T, *pgx.Conn) string
	retry func(context.Context, *testing.T)
}

type stalledRollbackCase struct {
	name, statement, prefix string
	limit                   time.Duration
	discard                 rollbackDiscard
	database                func(*testing.T, pgx.QueryTracer) (*Client, *pgx.Conn, context.Context)
	setup                   func(context.Context, *testing.T, *Client) rollbackSubject
}

type refusalRow struct {
	name  string
	limit time.Duration
	setup func(context.Context, *testing.T, *Client, *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error))
}

type refusalGroup struct {
	name     string
	database func(*testing.T, pgx.QueryTracer) (*Client, *pgx.Conn, context.Context)
	rows     []refusalRow
}

func migrationRollbackDatabase(t *testing.T, tracer pgx.QueryTracer) (*Client, *pgx.Conn, context.Context) {
	t.Helper()
	c, err := NewClient(t.Context(), startTestDatabase(t), WithQueryTracer(tracer), configureIngestRollbackPool)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close(context.Background())) })
	observer, ctx := ingestRollbackObserver(t, c)
	return c, observer, ctx
}

func activatedRollbackDatabase(t *testing.T, tracer pgx.QueryTracer) (*Client, *pgx.Conn, context.Context) {
	t.Helper()
	c, observer, ctx := ingestRollbackDatabase(t, tracer)
	_, err := c.ActivateDeletion(ctx)
	require.NoError(t, err)
	return c, observer, ctx
}

func requireTryLock(ctx context.Context, t *testing.T, observer *pgx.Conn, query string, held bool, args ...any) {
	t.Helper()
	var acquired bool
	require.NoError(t, observer.QueryRow(ctx, query, args...).Scan(&acquired))
	require.Equal(t, !held, acquired)
}

func requireDocumentRowLock(ctx context.Context, t *testing.T, observer *pgx.Conn, id domain.DocumentID, held bool) {
	t.Helper()
	var lockedID string
	err := observer.QueryRow(ctx, `SELECT id::text FROM documents WHERE id=$1 FOR UPDATE NOWAIT`, string(id)).Scan(&lockedID)
	if held {
		requireSQLState(t, err, "55P03")
		return
	}
	require.NoError(t, err)
	require.Equal(t, string(id), lockedID)
}

func requireDDLLock(ctx context.Context, t *testing.T, observer *pgx.Conn, held bool) {
	t.Helper()
	var locked bool
	require.NoError(t, observer.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_locks l
		JOIN pg_database d ON d.oid = l.database
		JOIN pg_stat_activity a ON a.pid = l.pid
		WHERE d.datname = current_database() AND a.backend_type = 'client backend'
		  AND l.locktype = 'relation' AND l.mode = 'AccessExclusiveLock' AND l.granted
		  AND l.pid <> pg_backend_pid())`).Scan(&locked))
	require.Equal(t, held, locked)
}

func requireSnapshotHeld(ctx context.Context, t *testing.T, observer *pgx.Conn, held bool) {
	t.Helper()
	var active bool
	require.NoError(t, observer.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_stat_activity
		WHERE datname = current_database() AND backend_type = 'client backend'
		  AND pid <> pg_backend_pid() AND backend_xmin IS NOT NULL)`).Scan(&active))
	require.Equal(t, held, active)
	tx, err := observer.Begin(ctx)
	require.NoError(t, err)
	defer func() {
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_ = tx.Rollback(rbCtx)
	}()
	_, err = tx.Exec(ctx, `LOCK TABLE documents IN ACCESS EXCLUSIVE MODE NOWAIT`)
	if held {
		requireSQLState(t, err, "55P03")
		return
	}
	require.NoError(t, err)
}

func requireRollbackDiscard(ctx context.Context, t *testing.T, c *Client, observer *pgx.Conn, releaseTrace *ingestPoolReleaseTracer, discard rollbackDiscard, pid uint32) {
	t.Helper()
	switch discard {
	case discardPooled:
		require.Equal(t, pid, releaseTrace.closedPID.Load(), "rollback must release the closed connection before returning")
		requireRecoveredIngestPool(ctx, t, c, observer, pid, true)
	case discardHijacked:
		require.Zero(t, releaseTrace.closedPID.Load(), "hijacked connection must not be released to the pool")
		requireRecoveredIngestPool(ctx, t, c, observer, pid, true)
	case discardDedicated:
		requireBackendExit(ctx, t, observer, pid)
		require.Zero(t, c.Pool.Stat().AcquiredConns())
	default:
		t.Fatalf("unknown rollback discard mode %d", discard)
	}
}

const advisoryWaitQuery = `SELECT EXISTS (SELECT FROM pg_locks l
	JOIN pg_database d ON d.oid = l.database
	WHERE d.datname = current_database() AND l.locktype = 'advisory' AND NOT l.granted)`

func startAdvisoryWaiter(waitParent, pollCtx context.Context, t *testing.T, observer *pgx.Conn, call func(context.Context) error) func() {
	t.Helper()
	waitCtx, cancelWait := context.WithTimeout(waitParent, 20*time.Second)
	done := make(chan struct{})
	var waitErr error
	go func() {
		defer close(done)
		waitErr = call(waitCtx)
	}()
	t.Cleanup(func() {
		cancelWait()
		<-done
	})
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting bool
		require.NoError(t, observer.QueryRow(pollCtx, advisoryWaitQuery).Scan(&waiting))
		if waiting {
			break
		}
		select {
		case <-done:
			t.Fatalf("advisory lock waiter returned before waiting: %v", waitErr)
		case <-ticker.C:
		case <-pollCtx.Done():
			t.Fatal("advisory lock waiter did not block before the watchdog")
		}
	}
	return func() {
		t.Helper()
		releaseCtx, cancelRelease := context.WithTimeout(waitParent, 3*time.Second)
		defer cancelRelease()
		releaseTicker := time.NewTicker(10 * time.Millisecond)
		defer releaseTicker.Stop()
		for {
			var waiting bool
			require.NoError(t, observer.QueryRow(releaseCtx, advisoryWaitQuery).Scan(&waiting))
			if !waiting {
				break
			}
			select {
			case <-releaseTicker.C:
			case <-releaseCtx.Done():
				t.Fatal("advisory lock waiter stayed blocked after rollback returned")
			}
		}
		<-done
		require.NoError(t, waitErr)
	}
}

func buildTestVectorManifest(job domain.Job) domain.VectorManifest {
	revision := uuid.NewString()
	chunkID := uuid.NewString()
	return domain.VectorManifest{
		RevisionID:  revision,
		DocumentID:  job.Document.ID,
		Incarnation: job.Incarnation,
		Attempt:     job.Attempts,
		LeaseToken:  job.LeaseToken,
		IDPrefix:    domain.RevisionVectorPrefix(job.Document.ID, revision),
		VectorIDs:   []string{domain.FormatRevisionVectorID(job.Document.ID, revision, 0)},
		ChunkIDs:    []string{chunkID},
	}
}

func storedIncarnationContext(ctx context.Context, t *testing.T, c *Client, id domain.DocumentID) string {
	t.Helper()
	var incarnation string
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT COALESCE(incarnation,id)::text FROM documents WHERE id=$1`, string(id)).Scan(&incarnation))
	return incarnation
}

func acceptRollbackDocument(ctx context.Context, t *testing.T, c *Client, content string, scoped, withSource bool) liveDocument {
	t.Helper()
	req := jobsRequest(content)
	req.CallerSupplied, req.SupportsScopedVectors = true, scoped
	doc := liveDocument{id: req.Document.ID}
	if withSource {
		doc.key = "source/" + string(doc.id) + "/" + uuid.NewString()
		req.Document.S3Key = &doc.key
	}
	result, err := c.AcceptDocument(ctx, req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, result.Outcome)
	doc.incarnation = storedIncarnationContext(ctx, t, c, doc.id)
	return doc
}

func acceptRollbackJobDoc(ctx context.Context, t *testing.T, c *Client, content string) domain.DocumentID {
	t.Helper()
	r, err := c.AcceptDocument(ctx, jobsRequest(content))
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, r.Outcome)
	return r.DocumentID
}

func completedRollbackDocument(ctx context.Context, t *testing.T, c *Client) domain.DocumentID {
	t.Helper()
	id := domain.DocumentID(uuid.NewString())
	require.NoError(t, c.InsertDocument(ctx, domain.Document{ID: id}))
	require.NoError(t, c.UpdateDocumentStatus(ctx, id, "completed"))
	return id
}

func tableExistsContext(ctx context.Context, t *testing.T, c *Client, table string) bool {
	t.Helper()
	var exists bool
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists))
	return exists
}

func documentAndReceiptState(ctx context.Context, t *testing.T, observer *pgx.Conn, id domain.DocumentID) string {
	t.Helper()
	return scalarState(ctx, t, observer, `SELECT jsonb_build_object(
		'document', (SELECT to_jsonb(d) FROM documents d WHERE id=$1),
		'receipt', (SELECT to_jsonb(r) FROM document_deletions r WHERE document_id=$1)
	)::text`, string(id))
}

func setupDeletionIntentRollback(ctx context.Context, t *testing.T, c *Client) (liveDocument, rollbackSubject) {
	t.Helper()
	_, err := c.ActivateDeletion(ctx)
	require.NoError(t, err)
	doc := acceptRollbackDocument(ctx, t, c, "deletion intent rollback", false, false)
	rec := newDeletionRecorder()
	return doc, rollbackSubject{
		call: func(opCtx context.Context) error {
			return c.DeleteWithCleanup(opCtx, doc.id, rec.ops(doc.incarnation))
		},
		held: func(checkCtx context.Context, t *testing.T, observer *pgx.Conn, held bool) {
			t.Helper()
			requireDocumentRowLock(checkCtx, t, observer, doc.id, held)
			requireTryLock(checkCtx, t, observer, `SELECT pg_try_advisory_xact_lock_shared(`+documentIntentLockKey+`)`, held, string(doc.id))
		},
		state: func(checkCtx context.Context, t *testing.T, observer *pgx.Conn) string {
			return documentAndReceiptState(checkCtx, t, observer, doc.id)
		},
		retry: func(retryCtx context.Context, t *testing.T) {
			require.NoError(t, c.DeleteWithCleanup(retryCtx, doc.id, rec.ops(doc.incarnation)))
			exists, existsErr := c.DocumentExists(retryCtx, doc.id)
			require.NoError(t, existsErr)
			require.False(t, exists)
		},
	}
}

func deletionIntentStallCase() stalledRollbackCase {
	return stalledRollbackCase{
		name:      "deletion intent",
		statement: "SELECT document_deletion_active()",
		prefix:    "postgres: read deletion activation",
		limit:     pooledRollbackLimit,
		discard:   discardPooled,
		database:  ingestRollbackDatabase,
		setup: func(ctx context.Context, t *testing.T, c *Client) rollbackSubject {
			_, subj := setupDeletionIntentRollback(ctx, t, c)
			return subj
		},
	}
}

func deletionActivationStallCase() stalledRollbackCase {
	return stalledRollbackCase{
		name:      "deletion activation",
		statement: "UPDATE document_deletion_activation",
		prefix:    "postgres: activate deletion",
		limit:     pooledRollbackLimit,
		discard:   discardHijacked,
		database:  ingestRollbackDatabase,
		setup: func(_ context.Context, _ *testing.T, c *Client) rollbackSubject {
			return rollbackSubject{
				call: func(opCtx context.Context) error {
					_, err := c.ActivateDeletion(opCtx)
					return err
				},
				held: func(checkCtx context.Context, t *testing.T, observer *pgx.Conn, held bool) {
					t.Helper()
					requireTryLock(checkCtx, t, observer, `SELECT pg_try_advisory_xact_lock_shared($1)`, held, DeletionActivationLockID)
				},
				state: func(checkCtx context.Context, t *testing.T, observer *pgx.Conn) string {
					return scalarState(checkCtx, t, observer, `SELECT to_jsonb(a)::text FROM document_deletion_activation a`)
				},
				retry: func(retryCtx context.Context, t *testing.T) {
					first, err := c.ActivateDeletion(retryCtx)
					require.NoError(t, err)
					require.False(t, first.AlreadyActive)
					second, err := c.ActivateDeletion(retryCtx)
					require.NoError(t, err)
					require.True(t, second.AlreadyActive)
					require.Equal(t, first.ActivatedAt, second.ActivatedAt)
				},
			}
		},
	}
}

func legacyCleanupReservationStallCase() stalledRollbackCase {
	return stalledRollbackCase{
		name:      "legacy cleanup reservation",
		statement: "FROM document_deletions WHERE document_id=$1 FOR UPDATE",
		prefix:    "read legacy cleanup reservation",
		limit:     pooledRollbackLimit,
		discard:   discardDedicated,
		database:  ingestRollbackDatabase,
		setup: func(ctx context.Context, t *testing.T, c *Client) rollbackSubject {
			id := acceptRollbackJobDoc(ctx, t, c, "legacy cleanup reservation rollback")
			var discarded atomic.Bool
			return rollbackSubject{
				call: func(opCtx context.Context) error {
					return c.WithLegacyDeletion(opCtx, id, func(store domain.LegacyDocumentStore) error {
						_, err := store.PrepareLegacyDeletion(opCtx, id, domain.LegacyDeletionSpec{})
						discarded.Store(store.(*legacyDeletion).conn == nil)
						return err
					})
				},
				held: func(checkCtx context.Context, t *testing.T, observer *pgx.Conn, held bool) {
					t.Helper()
					requireDocumentRowLock(checkCtx, t, observer, id, held)
					requireTryLock(checkCtx, t, observer, `SELECT pg_try_advisory_xact_lock($1)`, held, DeletionActivationLockID)
				},
				state: func(checkCtx context.Context, t *testing.T, observer *pgx.Conn) string {
					return documentAndReceiptState(checkCtx, t, observer, id)
				},
				retry: func(retryCtx context.Context, t *testing.T) {
					require.True(t, discarded.Load())
					wantIncarnation := storedIncarnationContext(retryCtx, t, c, id)
					var target domain.LegacyDeletionTarget
					require.NoError(t, c.WithLegacyDeletion(retryCtx, id, func(store domain.LegacyDocumentStore) error {
						var err error
						target, err = store.PrepareLegacyDeletion(retryCtx, id, domain.LegacyDeletionSpec{})
						return err
					}))
					require.Equal(t, wantIncarnation, target.Incarnation)
				},
			}
		},
	}
}

func startupMigrationStallCase() stalledRollbackCase {
	return stalledRollbackCase{
		name:      "startup migration",
		statement: "INSERT INTO schema_migrations (version, name, checksum)",
		prefix:    "postgres: run migrations: record migration 001",
		limit:     pooledRollbackLimit,
		discard:   discardPooled,
		database:  migrationRollbackDatabase,
		setup: func(_ context.Context, _ *testing.T, c *Client) rollbackSubject {
			return rollbackSubject{
				call: func(opCtx context.Context) error {
					return c.RunMigrations(opCtx)
				},
				held: func(checkCtx context.Context, t *testing.T, observer *pgx.Conn, held bool) {
					t.Helper()
					requireTryLock(checkCtx, t, observer, `SELECT pg_try_advisory_xact_lock($1)`, held, migrationLockID)
					requireDDLLock(checkCtx, t, observer, held)
				},
				state: func(checkCtx context.Context, t *testing.T, observer *pgx.Conn) string {
					return scalarState(checkCtx, t, observer, `SELECT COALESCE(to_regclass('schema_migrations')::text,'absent') || '/' || COALESCE(to_regclass('documents')::text,'absent')`)
				},
				retry: func(retryCtx context.Context, t *testing.T) {
					require.NoError(t, c.RunMigrations(retryCtx))
					migrations, err := loadMigrations(migrationFiles)
					require.NoError(t, err)
					var applied int
					require.NoError(t, c.Pool.QueryRow(retryCtx, `SELECT count(*) FROM schema_migrations`).Scan(&applied))
					require.Equal(t, len(migrations), applied)
				},
			}
		},
	}
}

func vectorTableSetupStallCase() stalledRollbackCase {
	return stalledRollbackCase{
		name:      "vector table setup",
		statement: "SELECT atttypmod, atttypid=to_regtype('vector')",
		prefix:    "postgres: initialize vectors",
		limit:     pooledRollbackLimit,
		discard:   discardPooled,
		database:  vectorRollbackDatabase,
		setup: func(_ context.Context, _ *testing.T, c *Client) rollbackSubject {
			return rollbackSubject{
				call: func(opCtx context.Context) error {
					_, err := CreateGenerationVectorStore(opCtx, c, 3, "g2")
					return err
				},
				held: func(checkCtx context.Context, t *testing.T, observer *pgx.Conn, held bool) {
					t.Helper()
					requireTryLock(checkCtx, t, observer, `SELECT pg_try_advisory_xact_lock($1)`, held, migrationLockID)
					requireDDLLock(checkCtx, t, observer, held)
				},
				state: func(checkCtx context.Context, t *testing.T, observer *pgx.Conn) string {
					return scalarState(checkCtx, t, observer, `SELECT COALESCE(to_regclass('chunk_vectors_g2')::text,'absent')`)
				},
				retry: func(retryCtx context.Context, t *testing.T) {
					store, err := CreateGenerationVectorStore(retryCtx, c, 3, "g2")
					require.NoError(t, err)
					require.NotNil(t, store)
					require.True(t, tableExistsContext(retryCtx, t, c, "chunk_vectors_g2"))
				},
			}
		},
	}
}

func snapshotReadStallCase() stalledRollbackCase {
	return stalledRollbackCase{
		name:      "snapshot read",
		statement: "SELECT replace(id::text, '-', '')",
		prefix:    "postgres: load chunks of document",
		limit:     pooledRollbackLimit,
		discard:   discardPooled,
		database:  ingestRollbackDatabase,
		setup: func(ctx context.Context, t *testing.T, c *Client) rollbackSubject {
			id := completedRollbackDocument(ctx, t, c)
			return rollbackSubject{
				call: func(opCtx context.Context) error {
					_, err := c.LoadDocumentSnapshotBounded(opCtx, string(id), math.MaxInt, math.MaxInt64)
					return err
				},
				held: requireSnapshotHeld,
				state: func(checkCtx context.Context, t *testing.T, observer *pgx.Conn) string {
					return scalarState(checkCtx, t, observer, `SELECT to_jsonb(d)::text FROM documents d WHERE id=$1`, string(id))
				},
				retry: func(retryCtx context.Context, t *testing.T) {
					snapshot, err := c.LoadDocumentSnapshotBounded(retryCtx, string(id), math.MaxInt, math.MaxInt64)
					require.NoError(t, err)
					require.NotNil(t, snapshot)
					require.Equal(t, string(id), snapshot.ID)
				},
			}
		},
	}
}

func ingestVectorManifestStallCase() stalledRollbackCase {
	return stalledRollbackCase{
		name:      "ingest vector manifest",
		statement: "INSERT INTO hosted_vector_manifests",
		prefix:    "postgres: insert vector manifest",
		limit:     ingestTxRollbackTimeout,
		discard:   discardPooled,
		database:  ingestRollbackDatabase,
		setup: func(ctx context.Context, t *testing.T, c *Client) rollbackSubject {
			c.EnableHostedVectorManifests(true)
			job := acceptIngestRollbackJob(ctx, t, c, jobsRequest("ingest vector manifest rollback"))
			m := buildTestVectorManifest(*job)
			return rollbackSubject{
				call: func(opCtx context.Context) error {
					return c.PersistVectorManifest(opCtx, *job, m)
				},
				held: func(checkCtx context.Context, t *testing.T, observer *pgx.Conn, held bool) {
					t.Helper()
					requireDocumentRowLock(checkCtx, t, observer, job.Document.ID, held)
				},
				state: func(checkCtx context.Context, t *testing.T, observer *pgx.Conn) string {
					return scalarState(checkCtx, t, observer, `SELECT jsonb_build_object(
						'document', (SELECT to_jsonb(d) FROM documents d WHERE id=$1),
						'manifests', (SELECT count(*) FROM hosted_vector_manifests WHERE document_id=$1)
					)::text`, string(job.Document.ID))
				},
				retry: func(retryCtx context.Context, t *testing.T) {
					require.NoError(t, c.PersistVectorManifest(retryCtx, *job, m))
					stored, err := c.GetVectorManifest(retryCtx, m.RevisionID)
					require.NoError(t, err)
					require.NotNil(t, stored)
				},
			}
		},
	}
}

func stalledRollbackCases() []stalledRollbackCase {
	return []stalledRollbackCase{
		deletionIntentStallCase(),
		deletionActivationStallCase(),
		legacyCleanupReservationStallCase(),
		startupMigrationStallCase(),
		vectorTableSetupStallCase(),
		snapshotReadStallCase(),
		ingestVectorManifestStallCase(),
	}
}

func TestTransactionRollbackDeadline(t *testing.T) {
	parallelDatabaseTest(t)
	for _, tc := range stalledRollbackCases() {
		t.Run(tc.name, func(t *testing.T) {
			parallelDatabaseTest(t)
			releaseTrace := &ingestPoolReleaseTracer{}
			c, observer, ctx := tc.database(t, releaseTrace)
			subj := tc.setup(ctx, t, c)
			before := subj.state(ctx, t, observer)
			releaseTrace.closedPID.Store(0)

			var got error
			rollback := runStalledRollback(ctx, t, observer, tc.limit, tc.statement, func(lockCtx context.Context) {
				subj.held(lockCtx, t, observer, true)
			}, func(opCtx context.Context) error {
				got = subj.call(opCtx)
				return got
			})
			require.ErrorContains(t, got, tc.prefix)
			requireRollbackDiscard(ctx, t, c, observer, releaseTrace, tc.discard, rollback.pid)
			subj.held(ctx, t, observer, false)
			require.Equal(t, before, subj.state(ctx, t, observer), "the failed call leaves no database state change behind")
			subj.retry(ctx, t)
		})
	}
}

func TestTransactionRollbackReleasesWaiters(t *testing.T) {
	parallelDatabaseTest(t)

	t.Run("same document deletion", func(t *testing.T) {
		parallelDatabaseTest(t)
		tc := deletionIntentStallCase()
		releaseTrace := &ingestPoolReleaseTracer{}
		c, observer, ctx := tc.database(t, releaseTrace)
		doc, subj := setupDeletionIntentRollback(ctx, t, c)
		other := otherConnection(t, c)
		waiterRec := newDeletionRecorder()
		releaseTrace.closedPID.Store(0)

		var await func()
		var got error
		rollback := runStalledRollback(ctx, t, observer, tc.limit, tc.statement, func(lockCtx context.Context) {
			subj.held(lockCtx, t, observer, true)
			await = startAdvisoryWaiter(ctx, lockCtx, t, observer, func(waitCtx context.Context) error {
				return other.DeleteWithCleanup(waitCtx, doc.id, waiterRec.ops(doc.incarnation))
			})
		}, func(opCtx context.Context) error {
			got = subj.call(opCtx)
			return got
		})
		require.ErrorContains(t, got, tc.prefix)
		requireRollbackDiscard(ctx, t, c, observer, releaseTrace, tc.discard, rollback.pid)
		await()
		exists, err := other.DocumentExists(ctx, doc.id)
		require.NoError(t, err)
		require.False(t, exists)
	})

	t.Run("legacy cleanup behind activation", func(t *testing.T) {
		parallelDatabaseTest(t)
		tc := deletionActivationStallCase()
		releaseTrace := &ingestPoolReleaseTracer{}
		c, observer, ctx := tc.database(t, releaseTrace)
		subj := tc.setup(ctx, t, c)
		other := otherConnection(t, c)
		var ran atomic.Bool
		releaseTrace.closedPID.Store(0)

		var await func()
		var got error
		rollback := runStalledRollback(ctx, t, observer, tc.limit, tc.statement, func(lockCtx context.Context) {
			subj.held(lockCtx, t, observer, true)
			await = startAdvisoryWaiter(ctx, lockCtx, t, observer, func(waitCtx context.Context) error {
				return other.WithLegacyDeletion(waitCtx, domain.DocumentID(uuid.NewString()), func(domain.LegacyDocumentStore) error {
					ran.Store(true)
					return nil
				})
			})
		}, func(opCtx context.Context) error {
			got = subj.call(opCtx)
			return got
		})
		require.ErrorContains(t, got, tc.prefix)
		requireRollbackDiscard(ctx, t, c, observer, releaseTrace, tc.discard, rollback.pid)
		await()
		require.True(t, ran.Load())
		active, err := other.DeletionActive(ctx)
		require.NoError(t, err)
		require.False(t, active)
		subj.held(ctx, t, observer, false)
	})

	t.Run("second startup migration", func(t *testing.T) {
		parallelDatabaseTest(t)
		tc := startupMigrationStallCase()
		releaseTrace := &ingestPoolReleaseTracer{}
		c, observer, ctx := tc.database(t, releaseTrace)
		subj := tc.setup(ctx, t, c)
		other := otherConnection(t, c)
		releaseTrace.closedPID.Store(0)

		var await func()
		var got error
		rollback := runStalledRollback(ctx, t, observer, tc.limit, tc.statement, func(lockCtx context.Context) {
			subj.held(lockCtx, t, observer, true)
			await = startAdvisoryWaiter(ctx, lockCtx, t, observer, func(waitCtx context.Context) error {
				return other.RunMigrations(waitCtx)
			})
		}, func(opCtx context.Context) error {
			got = subj.call(opCtx)
			return got
		})
		require.ErrorContains(t, got, tc.prefix)
		requireRollbackDiscard(ctx, t, c, observer, releaseTrace, tc.discard, rollback.pid)
		await()
		migrations, err := loadMigrations(migrationFiles)
		require.NoError(t, err)
		var applied int
		require.NoError(t, other.Pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&applied))
		require.Equal(t, len(migrations), applied)
		subj.held(ctx, t, observer, false)
	})
}

func refusalGroups() []refusalGroup {
	principal := domain.Principal{TenantID: uuid.NewString(), ID: uuid.NewString()}
	return []refusalGroup{
		{
			name:     "plain",
			database: ingestRollbackDatabase,
			rows:     plainRefusalRows(principal),
		},
		{
			name:     "activated",
			database: activatedRollbackDatabase,
			rows: []refusalRow{
				{
					name:  "beginDeletion",
					limit: pooledRollbackLimit,
					setup: func(ctx context.Context, t *testing.T, c *Client, _ *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error)) {
						doc := acceptRollbackDocument(ctx, t, c, "refused bare deletion", false, false)
						rec := newDeletionRecorder()
						return c, func(opCtx context.Context) error {
								return c.DeleteWithCleanup(opCtx, doc.id, rec.ops(""))
							}, func(t *testing.T, err error) {
								require.ErrorIs(t, err, domain.ErrDeletionPreconditionRequired)
							}
					},
				},
			},
		},
		{
			name:     "migration",
			database: ingestRollbackDatabase,
			rows: []refusalRow{
				{
					name:  "runMigrations",
					limit: pooledRollbackLimit,
					setup: func(ctx context.Context, t *testing.T, c *Client, observer *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error)) {
						_, err := observer.Exec(ctx, `UPDATE schema_migrations SET checksum='tampered' WHERE version=1`)
						require.NoError(t, err)
						return c, func(opCtx context.Context) error {
								return c.RunMigrations(opCtx)
							}, func(t *testing.T, err error) {
								require.ErrorContains(t, err, "was modified after it was applied")
							}
					},
				},
			},
		},
		{
			name:     "vector",
			database: vectorRollbackDatabase,
			rows:     vectorRefusalRows(),
		},
	}
}

func plainRefusalRows(principal domain.Principal) []refusalRow {
	return []refusalRow{
		{
			name:  "InsertChunks",
			limit: pooledRollbackLimit,
			setup: func(_ context.Context, _ *testing.T, c *Client, _ *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error)) {
				chunk := domain.Chunk{
					ID:         domain.ChunkID(uuid.NewString()),
					DocumentID: domain.DocumentID(uuid.NewString()),
					Index:      0,
					Text:       "orphan chunk",
					TokenCount: 2,
				}
				return c, func(opCtx context.Context) error {
						return c.InsertChunks(opCtx, []domain.Chunk{chunk})
					}, func(t *testing.T, err error) {
						require.ErrorContains(t, err, "postgres: insert chunk")
						requireSQLState(t, err, "23503")
					}
			},
		},
		{
			name:  "CheckLiveVectorRemoval",
			limit: pooledRollbackLimit,
			setup: func(_ context.Context, _ *testing.T, c *Client, _ *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error)) {
				id := domain.DocumentID(uuid.NewString())
				return c, func(opCtx context.Context) error {
						return c.CheckLiveVectorRemoval(opCtx, &domain.Document{ID: id, Incarnation: string(id)})
					}, func(t *testing.T, err error) {
						require.ErrorIs(t, err, domain.ErrLiveVectorMutation)
					}
			},
		},
		{
			name:  "CheckLiveVectorRemoval removal session",
			limit: pooledRollbackLimit,
			setup: func(_ context.Context, _ *testing.T, c *Client, _ *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error)) {
				f := fixtureShapedID()
				return c, func(opCtx context.Context) error {
						return c.WithOrdinaryRemoval(opCtx, f, func(ctx context.Context) error {
							return c.CheckLiveVectorRemoval(ctx, &domain.Document{ID: f, Incarnation: string(f)})
						})
					}, func(t *testing.T, err error) {
						require.ErrorIs(t, err, domain.ErrLiveVectorMutation)
					}
			},
		},
		{
			name:  "DocumentRevisions",
			limit: pooledRollbackLimit,
			setup: func(_ context.Context, _ *testing.T, c *Client, _ *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error)) {
				return c, func(opCtx context.Context) error {
						_, err := c.DocumentRevisions(opCtx, "", 10)
						return err
					}, func(t *testing.T, err error) {
						require.NoError(t, err)
					}
			},
		},
		{
			name:  "LoadDocumentSnapshotBounded",
			limit: pooledRollbackLimit,
			setup: func(ctx context.Context, t *testing.T, c *Client, _ *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error)) {
				id := completedRollbackDocument(ctx, t, c)
				var snap *DocumentSnapshot
				return c, func(opCtx context.Context) error {
						var err error
						snap, err = c.LoadDocumentSnapshotBounded(opCtx, string(id), math.MaxInt, math.MaxInt64)
						return err
					}, func(t *testing.T, err error) {
						require.NoError(t, err)
						require.NotNil(t, snap)
					}
			},
		},
		{
			name:  "finalizeDeletion",
			limit: pooledRollbackLimit,
			setup: func(_ context.Context, _ *testing.T, c *Client, _ *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error)) {
				randomID := domain.DocumentID(uuid.NewString())
				return c, func(opCtx context.Context) error {
						return c.finalizeDeletion(opCtx, randomID, uuid.NewString(), uuid.NewString())
					}, func(t *testing.T, err error) {
						require.ErrorIs(t, err, domain.ErrDeletionBusy)
					}
			},
		},
		{
			name:  "WithDocumentFile",
			limit: pooledRollbackLimit,
			setup: func(_ context.Context, t *testing.T, c *Client, _ *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error)) {
				randomID := domain.DocumentID(uuid.NewString())
				var found bool
				return c, func(opCtx context.Context) error {
						var err error
						found, err = c.WithDocumentFile(opCtx, randomID, func(context.Context, string) error {
							t.Error("sign must not run for a missing document")
							return nil
						})
						return err
					}, func(t *testing.T, err error) {
						require.NoError(t, err)
						require.False(t, found)
					}
			},
		},
		{
			name:  "WithDocumentFile callback error",
			limit: pooledRollbackLimit,
			setup: func(ctx context.Context, t *testing.T, c *Client, _ *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error)) {
				doc := acceptRollbackDocument(ctx, t, c, "signed source error", false, true)
				errSign := errors.New("presign failed")
				var found bool
				return c, func(opCtx context.Context) error {
						var err error
						found, err = c.WithDocumentFile(opCtx, doc.id, func(context.Context, string) error {
							return errSign
						})
						return err
					}, func(t *testing.T, err error) {
						require.ErrorIs(t, err, errSign)
						require.False(t, found)
					}
			},
		},
		{
			name:  "WithScopedDocumentFile",
			limit: pooledRollbackLimit,
			setup: func(_ context.Context, t *testing.T, c *Client, _ *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error)) {
				randomID := domain.DocumentID(uuid.NewString())
				var res domain.ScopedFileResult
				return c, func(opCtx context.Context) error {
						var err error
						res, err = c.WithScopedDocumentFile(opCtx, principal, randomID, func(context.Context, string) error {
							t.Error("sign must not run when grant catalog is inactive")
							return nil
						})
						return err
					}, func(t *testing.T, err error) {
						require.NoError(t, err)
						require.False(t, res.Active)
					}
			},
		},
		{
			name:  "BeginScopedDeletion",
			limit: pooledRollbackLimit,
			setup: func(_ context.Context, _ *testing.T, c *Client, _ *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error)) {
				randomID := domain.DocumentID(uuid.NewString())
				return c, func(opCtx context.Context) error {
						_, _, err := c.BeginScopedDeletion(opCtx, principal, time.Now().Add(time.Minute), randomID, domain.DeleteOperations{})
						return err
					}, func(t *testing.T, err error) {
						require.ErrorIs(t, err, domain.ErrForbidden)
					}
			},
		},
		{
			name:  "ActivateDeletion",
			limit: pooledRollbackLimit,
			setup: func(ctx context.Context, t *testing.T, c *Client, _ *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error)) {
				roles := newGrantRoles(t, c.Pool.Config().ConnString(), "activation_rollback")
				role := roles.name("activation_rollback")
				ident := pgx.Identifier{role}.Sanitize()
				grantExecContext(ctx, t, c, `CREATE ROLE `+ident)
				grantExecContext(ctx, t, c, `GRANT USAGE ON SCHEMA public TO `+ident)
				grantExecContext(ctx, t, c, `GRANT SELECT ON document_deletion_activation TO `+ident)
				limited := roleClientContext(ctx, t, c, role)
				return limited, func(opCtx context.Context) error {
						_, err := limited.ActivateDeletion(opCtx)
						return err
					}, func(t *testing.T, err error) {
						require.ErrorContains(t, err, "run it with the schema owner")
					}
			},
		},
		{
			name:  "ListScopedDocumentsPage",
			limit: pooledRollbackLimit,
			setup: func(_ context.Context, _ *testing.T, c *Client, _ *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error)) {
				var page domain.ScopedDocumentPage
				return c, func(opCtx context.Context) error {
						var err error
						page, err = c.ListScopedDocumentsPage(opCtx, principal, "", 10, "", false)
						return err
					}, func(t *testing.T, err error) {
						require.NoError(t, err)
						require.False(t, page.Active)
					}
			},
		},
		{
			name:  "GetScopedDocumentSummary",
			limit: pooledRollbackLimit,
			setup: func(_ context.Context, _ *testing.T, c *Client, _ *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error)) {
				randomID := domain.DocumentID(uuid.NewString())
				var summary domain.ScopedDocumentSummary
				return c, func(opCtx context.Context) error {
						var err error
						summary, err = c.GetScopedDocumentSummary(opCtx, principal, randomID, false)
						return err
					}, func(t *testing.T, err error) {
						require.NoError(t, err)
						require.False(t, summary.Active)
					}
			},
		},
		{
			name:  "DeriveReadScope",
			limit: pooledRollbackLimit,
			setup: func(_ context.Context, _ *testing.T, c *Client, _ *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error)) {
				return c, func(opCtx context.Context) error {
						_, err := GrantReader{Pool: c.Pool}.DeriveReadScope(opCtx, principal, domain.ReadScopeRequest{})
						return err
					}, func(t *testing.T, err error) {
						require.ErrorIs(t, err, domain.ErrReadDenied)
					}
			},
		},
		{
			name:  "PersistVectorManifest",
			limit: ingestTxRollbackTimeout,
			setup: func(ctx context.Context, t *testing.T, c *Client, _ *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error)) {
				c.EnableHostedVectorManifests(true)
				job := acceptIngestRollbackJob(ctx, t, c, jobsRequest("stale manifest claim"))
				stale := *job
				stale.LeaseToken = uuid.NewString()
				m := buildTestVectorManifest(stale)
				return c, func(opCtx context.Context) error {
						return c.PersistVectorManifest(opCtx, stale, m)
					}, func(t *testing.T, err error) {
						require.ErrorIs(t, err, domain.ErrJobNotOwned)
					}
			},
		},
		{
			name:  "claimJobVectorMutation",
			limit: ingestTxRollbackTimeout,
			setup: func(ctx context.Context, t *testing.T, c *Client, _ *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error)) {
				job := acceptIngestRollbackJob(ctx, t, c, jobsRequest("stale vector mutation claim"))
				stale := *job
				stale.LeaseToken = uuid.NewString()
				return c, func(opCtx context.Context) error {
						return c.claimJobVectorMutation(opCtx, stale, uuid.NewString(), time.Now().Add(time.Minute), false)
					}, func(t *testing.T, err error) {
						require.ErrorIs(t, err, domain.ErrJobNotOwned)
					}
			},
		},
		{
			name:  "VerifyEvaluationEvidence",
			limit: pooledRollbackLimit,
			setup: func(_ context.Context, _ *testing.T, c *Client, _ *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error)) {
				var ok bool
				return c, func(opCtx context.Context) error {
						var err error
						ok, err = Visibility{Pool: c.Pool, Collection: "default"}.VerifyEvaluationEvidence(opCtx, uuid.NewString(), []string{uuid.NewString()}, nil)
						return err
					}, func(t *testing.T, err error) {
						require.NoError(t, err)
						require.False(t, ok)
					}
			},
		},
		{
			name:  "ActivateGrants",
			limit: pooledRollbackLimit,
			setup: func(_ context.Context, _ *testing.T, c *Client, _ *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error)) {
				return c, func(opCtx context.Context) error {
						_, err := c.ActivateGrants(opCtx, false)
						return err
					}, func(t *testing.T, err error) {
						require.EqualError(t, err, "grants activation: checkpointed document deletion must be activated first")
					}
			},
		},
		{
			name:  "CreateDocumentSet",
			limit: pooledRollbackLimit,
			setup: func(_ context.Context, _ *testing.T, c *Client, _ *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error)) {
				req := DocumentSetRequest{
					TenantID:    uuid.NewString(),
					OwnerID:     uuid.NewString(),
					DocumentIDs: []string{uuid.NewString()},
					MaxMembers:  10,
				}
				return c, func(opCtx context.Context) error {
						_, err := c.CreateDocumentSet(opCtx, req)
						return err
					}, func(t *testing.T, err error) {
						require.ErrorContains(t, err, "document set")
						require.NotErrorIs(t, err, context.Canceled)
					}
			},
		},
	}
}

func vectorRefusalRows() []refusalRow {
	return []refusalRow{
		{
			name:  "initVectors",
			limit: pooledRollbackLimit,
			setup: func(_ context.Context, _ *testing.T, c *Client, _ *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error)) {
				return c, func(opCtx context.Context) error {
						_, err := CreateGenerationVectorStore(opCtx, c, 4, LegacyGeneration)
						return err
					}, func(t *testing.T, err error) {
						require.ErrorContains(t, err, "embedding dimension mismatch")
					}
			},
		},
		{
			name:  "VectorStore.Upsert",
			limit: pooledRollbackLimit,
			setup: func(ctx context.Context, t *testing.T, c *Client, _ *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error)) {
				v, err := OpenGenerationVectorStore(ctx, c, 3, LegacyGeneration)
				require.NoError(t, err)
				docID := completedRollbackDocument(ctx, t, c)
				return c, func(opCtx context.Context) error {
						return v.Upsert(opCtx, "", []domain.Chunk{{
							ID:         domain.ChunkID(uuid.NewString()),
							DocumentID: docID,
							Text:       "zero embedding",
							TokenCount: 1,
							Embedding:  []float32{0, 0, 0},
						}})
					}, func(t *testing.T, err error) {
						require.ErrorContains(t, err, "cosine embedding must be nonzero")
					}
			},
		},
		{
			name:  "QueryFilteredDetailed",
			limit: pooledRollbackLimit,
			setup: func(ctx context.Context, t *testing.T, c *Client, _ *pgx.Conn) (*Client, func(context.Context) error, func(*testing.T, error)) {
				v, err := OpenGenerationVectorStore(ctx, c, 3, LegacyGeneration)
				require.NoError(t, err)
				return c, func(opCtx context.Context) error {
						_, _, queryErr := v.QueryFilteredDetailed(opCtx, []float32{1, 0, 0}, 5, domain.VectorFilter{})
						return queryErr
					}, func(t *testing.T, err error) {
						require.NoError(t, err)
					}
			},
		},
	}
}

func TestTransactionRollbackOnRefusal(t *testing.T) {
	parallelDatabaseTest(t)
	for _, group := range refusalGroups() {
		t.Run(group.name, func(t *testing.T) {
			parallelDatabaseTest(t)
			c, observer, ctx := group.database(t, ingestTxTracer{})
			for _, row := range group.rows {
				t.Run(row.name, func(t *testing.T) {
					client, call, assert := row.setup(ctx, t, c, observer)
					trace := &ingestTxTrace{}
					opCtx := context.WithValue(ctx, ingestTraceKey{}, trace)
					assert(t, call(opCtx))
					requirePromptRollbackWithin(opCtx, t, client, observer, trace, row.limit)
					require.Zero(t, trace.commits)
				})
			}
		})
	}
}

func TestTransactionRollbackSkipsFailedBegin(t *testing.T) {
	parallelDatabaseTest(t)
	for _, group := range refusalGroups() {
		t.Run(group.name, func(t *testing.T) {
			parallelDatabaseTest(t)
			c, observer, ctx := group.database(t, ingestTxTracer{})
			for _, row := range group.rows {
				t.Run(row.name, func(t *testing.T) {
					client, call, _ := row.setup(ctx, t, c, observer)
					trace := &ingestTxTrace{}
					canceled, cancel := context.WithCancel(context.WithValue(ctx, ingestTraceKey{}, trace))
					cancel()
					require.ErrorIs(t, call(canceled), context.Canceled)
					require.Empty(t, trace.rollbacks)
					require.Zero(t, trace.commits)
					require.Zero(t, client.Pool.Stat().AcquiredConns())
				})
			}
		})
	}
}

func TestTransactionRollbackSkippedAfterCommit(t *testing.T) {
	parallelDatabaseTest(t)
	c, _, ctx := ingestRollbackDatabase(t, ingestTxTracer{})
	for _, tc := range []struct {
		name  string
		setup func(context.Context, *testing.T) func(context.Context) error
	}{
		{
			name: "InsertChunks",
			setup: func(setupCtx context.Context, t *testing.T) func(context.Context) error {
				docID := completedRollbackDocument(setupCtx, t, c)
				chunk := domain.Chunk{
					ID:         domain.ChunkID(uuid.NewString()),
					DocumentID: docID,
					Index:      0,
					Text:       "committed chunk",
					TokenCount: 2,
				}
				return func(opCtx context.Context) error {
					return c.InsertChunks(opCtx, []domain.Chunk{chunk})
				}
			},
		},
		{
			name: "PersistVectorManifest",
			setup: func(setupCtx context.Context, t *testing.T) func(context.Context) error {
				c.EnableHostedVectorManifests(true)
				job := acceptIngestRollbackJob(setupCtx, t, c, jobsRequest("commit manifest"))
				m := buildTestVectorManifest(*job)
				return func(opCtx context.Context) error {
					return c.PersistVectorManifest(opCtx, *job, m)
				}
			},
		},
		{
			name: "claimJobVectorMutation",
			setup: func(setupCtx context.Context, t *testing.T) func(context.Context) error {
				job := acceptIngestRollbackJob(setupCtx, t, c, jobsRequest("commit vector mutation"))
				return func(opCtx context.Context) error {
					return c.claimJobVectorMutation(opCtx, *job, uuid.NewString(), time.Now().Add(time.Minute), false)
				}
			},
		},
		{
			name: "RunMigrations",
			setup: func(_ context.Context, _ *testing.T) func(context.Context) error {
				return func(opCtx context.Context) error {
					return c.RunMigrations(opCtx)
				}
			},
		},
		{
			name: "ActivateDeletion",
			setup: func(_ context.Context, _ *testing.T) func(context.Context) error {
				return func(opCtx context.Context) error {
					_, err := c.ActivateDeletion(opCtx)
					return err
				}
			},
		},
		{
			name: "DeleteWithCleanup",
			setup: func(setupCtx context.Context, t *testing.T) func(context.Context) error {
				doc := acceptRollbackDocument(setupCtx, t, c, "commit deletion", false, false)
				rec := newDeletionRecorder()
				return func(opCtx context.Context) error {
					return c.DeleteWithCleanup(opCtx, doc.id, rec.ops(doc.incarnation))
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := tc.setup(ctx, t)
			trace := &ingestTxTrace{}
			opCtx := context.WithValue(ctx, ingestTraceKey{}, trace)
			require.NoError(t, call(opCtx))
			require.GreaterOrEqual(t, trace.commits, 1)
			require.Empty(t, trace.rollbacks)
		})
	}
}

func TestInsertChunksRollsBackAfterCancellation(t *testing.T) {
	parallelDatabaseTest(t)
	c, observer, ctx := ingestRollbackDatabase(t, ingestTxTracer{})
	docID := completedDocument(t, c)
	chunks := []domain.Chunk{
		{ID: domain.ChunkID(uuid.NewString()), DocumentID: docID, Index: 0, Text: "first chunk", TokenCount: 2},
		{ID: domain.ChunkID(uuid.NewString()), DocumentID: docID, Index: 1, Text: "second chunk", TokenCount: 2},
	}

	watchdog, stopWatchdog := context.WithCancel(context.WithoutCancel(ctx))
	stopWatchdog()
	parent, cancel := context.WithCancel(ctx)
	defer cancel()
	trace := &ingestTxTrace{
		statement:       "INSERT INTO chunks",
		cancelOperation: cancel,
		operationPaused: make(chan ingestQueryObservation, 1),
		watchdog:        watchdog,
	}
	opCtx := context.WithValue(parent, ingestTraceKey{}, trace)
	err := c.InsertChunks(opCtx, chunks)
	require.ErrorIs(t, err, context.Canceled)
	requirePromptRollbackWithin(ctx, t, c, observer, trace, pooledRollbackLimit)
	require.Zero(t, trace.commits)

	var stored int
	require.NoError(t, observer.QueryRow(ctx, `SELECT count(*) FROM chunks WHERE document_id=$1`, string(docID)).Scan(&stored))
	require.Zero(t, stored)
}

func TestLegacyReservationRollback(t *testing.T) {
	parallelDatabaseTest(t)

	for _, tc := range []struct {
		name   string
		done   func(context.Context) (context.Context, context.CancelFunc)
		wanted error
	}{
		{
			name: "canceled before begin",
			done: func(parent context.Context) (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(parent)
				cancel()
				return ctx, cancel
			},
			wanted: context.Canceled,
		},
		{
			name: "deadline before begin",
			done: func(parent context.Context) (context.Context, context.CancelFunc) {
				return context.WithDeadline(parent, time.Now().Add(-time.Second))
			},
			wanted: context.DeadlineExceeded,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parallelDatabaseTest(t)
			c, observer, ctx := ingestRollbackDatabase(t, ingestTxTracer{})
			id := jobsAccept(t, c, "legacy "+tc.name)
			wantIncarnation := storedIncarnation(t, c, id)
			trace := &ingestTxTrace{}
			done, cancel := tc.done(context.WithValue(ctx, ingestTraceKey{}, trace))
			defer cancel()
			err := c.WithLegacyDeletion(ctx, id, func(store domain.LegacyDocumentStore) error {
				session := store.(*legacyDeletion)
				conn := session.conn
				require.NotNil(t, conn)

				_, prepErr := store.PrepareLegacyDeletion(done, id, domain.LegacyDeletionSpec{})
				require.ErrorIs(t, prepErr, tc.wanted)
				require.Same(t, conn, session.conn)
				require.False(t, conn.IsClosed(), "a done context must not end the session")

				target, nextErr := store.PrepareLegacyDeletion(ctx, id, domain.LegacyDeletionSpec{})
				require.NoError(t, nextErr)
				require.Equal(t, wantIncarnation, target.Incarnation)
				return prepErr
			})
			require.ErrorIs(t, err, tc.wanted)
			require.Empty(t, trace.rollbacks)
			require.Zero(t, trace.commits)
			require.Zero(t, c.Pool.Stat().AcquiredConns())
			requireTryLock(ctx, t, observer, `SELECT pg_try_advisory_xact_lock($1)`, false, DeletionActivationLockID)
		})
	}

	t.Run("refusal keeps the session", func(t *testing.T) {
		parallelDatabaseTest(t)
		c, _, ctx := ingestRollbackDatabase(t, ingestTxTracer{})
		id := jobsAccept(t, c, "legacy refusal keeps session")
		wantIncarnation := storedIncarnation(t, c, id)
		err := c.WithLegacyDeletion(ctx, id, func(store domain.LegacyDocumentStore) error {
			session := store.(*legacyDeletion)
			conn := session.conn
			require.NotNil(t, conn)

			trace := &ingestTxTrace{}
			opCtx := context.WithValue(ctx, ingestTraceKey{}, trace)
			_, prepErr := store.PrepareLegacyDeletion(opCtx, domain.DocumentID(uuid.NewString()), domain.LegacyDeletionSpec{})
			require.ErrorIs(t, prepErr, domain.ErrDocumentNotFound)
			requireRollbackWithin(opCtx, t, trace, pooledRollbackLimit)
			require.NoError(t, trace.rollbackErr)
			require.Equal(t, "ROLLBACK", trace.rollbackTag)
			require.Zero(t, trace.commits)
			require.Same(t, conn, session.conn)
			require.False(t, session.conn.IsClosed())

			target, nextErr := store.PrepareLegacyDeletion(ctx, id, domain.LegacyDeletionSpec{})
			require.NoError(t, nextErr)
			require.Equal(t, wantIncarnation, target.Incarnation)
			return nil
		})
		require.NoError(t, err)
	})

	t.Run("lost commit discards the session", func(t *testing.T) {
		parallelDatabaseTest(t)
		dsn := startTestDatabase(t)
		owner := migrationTestClient(t, dsn)
		require.NoError(t, owner.RunMigrations(t.Context()))
		socket, trace := activationFaultFixture(t, "commit", activationLoseRead)
		client := activationFaultClient(t, dsn, trace, nil)
		id := jobsAccept(t, owner, "legacy lost commit")

		runCtx, cancelRun := context.WithCancel(t.Context())
		var conn atomic.Pointer[pgx.Conn]
		var discarded atomic.Bool
		result := make(chan error, 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			result <- client.WithLegacyDeletion(context.WithValue(runCtx, activationSocketKey{}, socket), id, func(store domain.LegacyDocumentStore) error {
				session := store.(*legacyDeletion)
				conn.Store(session.conn)
				_, prepErr := store.PrepareLegacyDeletion(runCtx, id, domain.LegacyDeletionSpec{})
				discarded.Store(session.conn == nil)
				return prepErr
			})
		}()
		t.Cleanup(func() {
			cancelRun()
			socket.stopWatchdog()
			<-done
			if c := conn.Load(); c != nil && c.IsClosed() {
				<-c.PgConn().CleanupDone()
			}
		})

		started := awaitActivationSocket(t, socket)
		close(socket.releaseRead)
		err := activationResult(t, result, started.Add(5*time.Second))
		require.Error(t, err)
		require.True(t, discarded.Load())
		socket.stopWatchdog()
	})
}
