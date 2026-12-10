package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Migration 048 replaces the vector_state trigger and adds registry triggers.
// These tests start from the schema that migration 047 leaves, where an open
// registry write can wait on the state row while the migration waits on it.

const (
	hostedBindingMigration    = 48
	activeBindingMigration    = 49
	activationSwitchMigration = 51
	contentionAdvice          = "pause conflicting metadata activity, then rerun migrations as the metadata schema owner"
)

// hostedBindingCorpus is one metadata schema migrated through 047.
type hostedBindingCorpus struct {
	dsn      string
	schema   string
	role     string
	owner    *Client
	observer *Client
}

// bindingSchemaClient connects with schema first on the search path. A
// non-empty role makes the session act as that role, the way the corpus owner
// runs migrations; the connection options apply before the switch.
func bindingSchemaClient(t testing.TB, dsn, schema, role, options string) *Client {
	t.Helper()
	address := dsn
	if options != "" {
		address = withFixtureOptions(t, dsn, options)
	}
	c, err := NewClient(t.Context(), address, func(cfg *pgxpool.Config) {
		if schema != "public" {
			cfg.ConnConfig.RuntimeParams["search_path"] = pgx.Identifier{schema}.Sanitize()
		}
		if role != "" {
			cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
				_, execErr := conn.Exec(ctx, "SET SESSION AUTHORIZATION "+pgx.Identifier{role}.Sanitize())
				return execErr
			}
		}
	})
	require.NoError(t, err)
	t.Cleanup(c.Pool.Close)
	return c
}

// newHostedBindingCorpus migrates one metadata schema through 047. A schema
// other than public gets its own owner role, as each corpus has in a shared
// database: earlier migrations probe information_schema, which lists only the
// tables a role can access, so one owner never sees another corpus's tables.
func newHostedBindingCorpus(t *testing.T, dsn, schema string) *hostedBindingCorpus {
	t.Helper()
	corpus := &hostedBindingCorpus{dsn: dsn, schema: schema}
	if schema != "public" {
		roles := newGrantRoles(t, dsn, "corpus_owner")
		corpus.role = roles.name("corpus_owner")
		grantExec(t, bindingSchemaClient(t, dsn, "public", "", ""), roles.sql(`CREATE EXTENSION IF NOT EXISTS pgcrypto;
			CREATE ROLE {corpus_owner};
			CREATE SCHEMA `+pgx.Identifier{schema}.Sanitize()+` AUTHORIZATION {corpus_owner}`))
	}
	corpus.owner = bindingSchemaClient(t, dsn, schema, corpus.role, "")
	corpus.observer = bindingSchemaClient(t, dsn, schema, corpus.role, "")
	applyMigrationPrefix(t, corpus.owner, 47)
	return corpus
}

// runner returns a migration login whose deadlock timeout is the given number
// of milliseconds, so the test controls which waiter PostgreSQL checks first.
func (c *hostedBindingCorpus) runner(t *testing.T, deadlockMillis int) *Client {
	t.Helper()
	return bindingSchemaClient(t, c.dsn, c.schema, c.role, fmt.Sprintf("deadlock_timeout=%d", deadlockMillis))
}

// maintenanceRole creates a role with the documented maintenance grants.
func (c *hostedBindingCorpus) maintenanceRole(t *testing.T) string {
	t.Helper()
	roles := newGrantRoles(t, c.dsn, "maintenance")
	grantExec(t, c.owner, roles.sql(`CREATE ROLE {maintenance}`))
	schema := pgx.Identifier{c.schema}.Sanitize()
	grantExec(t, c.owner, roles.sql(strings.ReplaceAll(`GRANT USAGE ON SCHEMA {schema} TO {maintenance};
		GRANT SELECT ON {schema}.documents, {schema}.chunks, {schema}.document_deletions,
			{schema}.ingest_jobs, {schema}.evaluation_fixtures, {schema}.document_pdf_extractions,
			{schema}.hosted_vector_revisions TO {maintenance};
		GRANT SELECT, INSERT, UPDATE ON {schema}.vector_generations TO {maintenance};
		GRANT SELECT, INSERT, UPDATE, DELETE ON {schema}.vector_generation_documents TO {maintenance};
		GRANT SELECT, UPDATE ON {schema}.vector_state TO {maintenance};
		GRANT EXECUTE ON FUNCTION {schema}.grant_catalog_document_tenant(uuid, uuid) TO {maintenance};
		GRANT EXECUTE ON FUNCTION {schema}.hosted_manifest_cutover_counts() TO {maintenance}`, "{schema}", schema)))
	return roles.name("maintenance")
}

// beginMaintenance opens a transaction that acts as the maintenance role. The
// deadlock timeout is set first because the restricted role cannot change it.
func (c *hostedBindingCorpus) beginMaintenance(ctx context.Context, t *testing.T, role, deadlockTimeout string) pgx.Tx {
	t.Helper()
	tx, err := c.owner.Pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
	_, err = tx.Exec(ctx, `SELECT set_config('deadlock_timeout', $1, TRUE)`, deadlockTimeout)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, "SET LOCAL ROLE "+pgx.Identifier{role}.Sanitize())
	require.NoError(t, err)
	return tx
}

// registerLegacyAsMaintenance performs the complete registration in one
// transaction, as an operator does when retrying it.
func (c *hostedBindingCorpus) registerLegacyAsMaintenance(ctx context.Context, t *testing.T, role string) {
	t.Helper()
	tx := c.beginMaintenance(ctx, t, role, "1s")
	_, err := tx.Exec(ctx, registerLegacyPinecone)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	c.requireLegacyRegistration(ctx, t, "pinecone")
}

func (c *hostedBindingCorpus) requireLegacyRegistration(ctx context.Context, t *testing.T, want string) {
	t.Helper()
	var stores []string
	rows, err := c.observer.Pool.Query(ctx, `SELECT store FROM vector_generations WHERE name='legacy'`)
	require.NoError(t, err)
	stores, err = pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	if want == "" {
		require.Empty(t, stores)
		return
	}
	require.Equal(t, []string{want}, stores)
}

// state returns the migration history, with application times, and the shape
// of the objects migration 048 changes. It uses a session of its own. Function
// privileges are listed relative to the function owner, so corpora that have
// different owner roles compare equal when they hold the same privileges.
func (c *hostedBindingCorpus) state(ctx context.Context, t *testing.T) (history, shape string) {
	t.Helper()
	require.NoError(t, c.observer.Pool.QueryRow(ctx, `SELECT
		(SELECT COALESCE(jsonb_agg(jsonb_build_array(version, name, checksum, applied_at) ORDER BY version), '[]'::jsonb)::text
			FROM schema_migrations),
		jsonb_build_array(
			(SELECT COALESCE(jsonb_agg(jsonb_build_array(c.relname, t.tgname, replace(pg_get_triggerdef(t.oid, TRUE), quote_ident(current_schema()) || '.', ''))
					ORDER BY c.relname, t.tgname), '[]'::jsonb)
				FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace
				WHERE NOT t.tgisinternal AND n.nspname = current_schema()),
			(SELECT COALESCE(jsonb_agg(jsonb_build_array(p.proname, p.prosrc, p.prosecdef, p.provolatile, p.proconfig, acl.privileges)
					ORDER BY p.proname), '[]'::jsonb)
				FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
				CROSS JOIN LATERAL (
					SELECT COALESCE(jsonb_agg(jsonb_build_array(r.grantor, r.grantee, r.privilege_type, r.is_grantable)
							ORDER BY r.grantor, r.grantee, r.privilege_type), '[]'::jsonb) AS privileges
					FROM (SELECT CASE WHEN a.grantor = p.proowner THEN 'owner' ELSE a.grantor::regrole::text END AS grantor,
							CASE WHEN a.grantee = p.proowner THEN 'owner' WHEN a.grantee = 0 THEN 'public' ELSE a.grantee::regrole::text END AS grantee,
							a.privilege_type, a.is_grantable
						FROM aclexplode(COALESCE(p.proacl, acldefault('f', p.proowner))) a) r) acl
				WHERE n.nspname = current_schema() AND (p.proname LIKE 'guard\_hosted\_manifest\_%'
					OR p.proname IN ('require_hosted_manifest_drain', 'lock_vector_binding_state', 'guard_active_vector_binding')))
		)::text`).Scan(&history, &shape))
	return history, shape
}

// requireMigrated checks that migrations 048 and 049 are recorded once with the
// embedded checksums and that the installed objects match control, the shape of
// a database that applied them without contention. Migration 049 replaces the
// registry triggers 048 installs, so the runner leaves only 049's set behind.
func (c *hostedBindingCorpus) requireMigrated(ctx context.Context, t *testing.T, control string) {
	t.Helper()
	for _, version := range []int{hostedBindingMigration, activeBindingMigration} {
		embedded := embeddedMigration(t, version)
		var versions, matching int
		require.NoError(t, c.observer.Pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE name=$2 AND checksum=$3)
			FROM schema_migrations WHERE version=$1`, version, embedded.name, embedded.checksum).Scan(&versions, &matching))
		require.Equal(t, 1, versions, "migration %03d history rows", version)
		require.Equal(t, 1, matching, "migration %03d name and checksum", version)
	}
	_, shape := c.state(ctx, t)
	require.Equal(t, control, shape)
	for name, want := range map[string]int{
		"hosted_manifest_cutover_guard": 1, "hosted_manifest_insert_recheck": 1,
		"vector_generations_lock_binding_state": 1, "vector_generations_guard_hosted_binding": 1,
		"vector_generations_fence_active_registration_insert": 1,
		"vector_generations_fence_active_registration_update": 1,
		// Replaced by migration 049.
		"hosted_manifest_legacy_registration_guard": 0, "hosted_manifest_legacy_registration_update_guard": 0,
		"hosted_manifest_legacy_registration_fence": 0, "hosted_manifest_legacy_registration_update_fence": 0,
	} {
		var installed int
		require.NoError(t, c.observer.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = current_schema() AND t.tgname = $1`, name).Scan(&installed))
		require.Equal(t, want, installed, name)
	}
}

// requirePending checks the schema is still at 047: nothing of 048 or 049 is
// recorded, because the runner applies both in one transaction.
func (c *hostedBindingCorpus) requirePending(ctx context.Context, t *testing.T, history, shape string) {
	t.Helper()
	gotHistory, gotShape := c.state(ctx, t)
	require.Equal(t, history, gotHistory, "migration history changed")
	require.Equal(t, shape, gotShape, "installed triggers or functions changed")
	var recorded int
	require.NoError(t, c.observer.Pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations WHERE version IN ($1, $2)`, hostedBindingMigration, activeBindingMigration).Scan(&recorded))
	require.Zero(t, recorded)
}

// requireGuarded proves the installed guards. The caller names the store of the
// registered legacy route, or "" when none is registered. Without one, work
// that is still outstanding blocks the first PostgreSQL binding and an empty
// journal permits it. A registered route is already effective, so migration 049
// refuses any other physical binding before the drain rules apply, whatever the
// journal holds, accepts only the registered identity, and still requires a
// drained journal before another PostgreSQL generation becomes active.
func (c *hostedBindingCorpus) requireGuarded(ctx context.Context, t *testing.T, registered string) {
	t.Helper()
	c.requireLegacyRegistration(ctx, t, registered)
	doc := uuid.NewString()
	grantExecContext(ctx, t, c.owner, insertCutoverManifest, uuid.NewString(), doc, doc, "", "writing")
	_, err := c.owner.Pool.Exec(ctx, bindLegacyPostgres)
	if registered == "" {
		requireLegacyBindRefusal(t, err)
	} else {
		requireActiveBindingRefusal(t, err)
	}
	var bound *string
	require.NoError(t, c.observer.Pool.QueryRow(ctx, `SELECT legacy_store FROM vector_state`).Scan(&bound))
	require.Nil(t, bound)
	grantExecContext(ctx, t, c.owner, `DELETE FROM hosted_vector_manifests`)
	want := "postgres"
	if registered == "" {
		grantExecContext(ctx, t, c.owner, bindLegacyPostgres)
	} else {
		// The empty journal does not make another route acceptable.
		_, err = c.owner.Pool.Exec(ctx, bindLegacyPostgres)
		requireActiveBindingRefusal(t, err)
		require.NoError(t, c.observer.Pool.QueryRow(ctx, `SELECT legacy_store FROM vector_state`).Scan(&bound))
		require.Nil(t, bound)
		want = registered
		grantExecContext(ctx, t, c.owner, `SELECT vector_bind_legacy('pinecone', 'source', 'source-host')`)
	}
	require.NoError(t, c.observer.Pool.QueryRow(ctx, `SELECT legacy_store FROM vector_state`).Scan(&bound))
	require.NotNil(t, bound)
	require.Equal(t, want, *bound)
	if registered != "" {
		c.requireDrainBeforeActivation(ctx, t)
	}
}

// requireDrainBeforeActivation proves that the drain rule still guards the
// activation of a separate PostgreSQL generation once the registered route is
// attested, and that a failed activation changes nothing.
func (c *hostedBindingCorpus) requireDrainBeforeActivation(ctx context.Context, t *testing.T) {
	t.Helper()
	grantExecContext(ctx, t, c.owner, insertRegistryRow, "g2", "postgres", "chunk_vectors_g2", "", "staging")
	doc := uuid.NewString()
	grantExecContext(ctx, t, c.owner, insertCutoverManifest, uuid.NewString(), doc, doc, "", "writing")
	_, err := c.owner.Pool.Exec(ctx, updateCutoverGeneration, "g2")
	requireCutoverRefusal(t, err)
	require.ErrorContains(t, err, "drain outstanding hosted manifest work on the original source before activating PostgreSQL")
	var active string
	require.NoError(t, c.observer.Pool.QueryRow(ctx, `SELECT active_generation FROM vector_state`).Scan(&active))
	require.Equal(t, "legacy", active)
}

// relationLock is one lock on a table of the corpus's own schema.
type relationLock struct {
	pid     uint32
	mode    string
	granted bool
}

// relationLocks reads the locks on a table of this corpus. The relation is
// resolved through the schema name, so another corpus's tables never match.
func (c *hostedBindingCorpus) relationLocks(ctx context.Context, table string) ([]relationLock, error) {
	rows, err := c.observer.Pool.Query(ctx, `SELECT l.pid, l.mode, l.granted FROM pg_locks l
		WHERE l.locktype='relation'
		AND l.database=(SELECT oid FROM pg_database WHERE datname=current_database())
		AND l.relation=to_regclass(format('%I.%I', $1::text, $2::text))::oid`, c.schema, table)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (relationLock, error) {
		var pid int32
		var lock relationLock
		err := row.Scan(&pid, &lock.mode, &lock.granted)
		lock.pid = uint32(pid) // #nosec G115 -- backend process IDs are positive
		return lock, err
	})
}

func (c *hostedBindingCorpus) blockers(ctx context.Context, pid uint32) ([]int32, error) {
	var blockers []int32
	err := c.observer.Pool.QueryRow(ctx, `SELECT pg_blocking_pids($1)`, pid).Scan(&blockers)
	return blockers, err
}

func blockedBy(blockers []int32, pid uint32) bool {
	for _, blocker := range blockers {
		if uint32(blocker) == pid { // #nosec G115 -- backend process IDs are positive
			return true
		}
	}
	return false
}

// migrationWaiting returns the backend that holds ACCESS EXCLUSIVE on the
// state table and waits for SHARE ROW EXCLUSIVE on the registry behind holder.
func (c *hostedBindingCorpus) migrationWaiting(ctx context.Context, holder uint32) (uint32, error) {
	registry, err := c.relationLocks(ctx, "vector_generations")
	if err != nil {
		return 0, err
	}
	var waiters []uint32
	for _, lock := range registry {
		if !lock.granted && lock.mode == "ShareRowExclusiveLock" {
			waiters = append(waiters, lock.pid)
		}
	}
	if len(waiters) != 1 {
		return 0, fmt.Errorf("registry has %d waiters for SHARE ROW EXCLUSIVE, want 1", len(waiters))
	}
	migration := waiters[0]
	state, err := c.relationLocks(ctx, "vector_state")
	if err != nil {
		return 0, err
	}
	exclusive := false
	for _, lock := range state {
		exclusive = exclusive || (lock.pid == migration && lock.granted && lock.mode == "AccessExclusiveLock")
	}
	if !exclusive {
		return 0, errors.New("migration does not hold ACCESS EXCLUSIVE on the state table")
	}
	blockers, err := c.blockers(ctx, migration)
	if err != nil {
		return 0, err
	}
	if !blockedBy(blockers, holder) {
		return 0, fmt.Errorf("migration is blocked by %v, want %d", blockers, holder)
	}
	return migration, nil
}

// registrationWaiting reports the second edge of the cycle: the registration
// waits for the state table that the migration holds.
func (c *hostedBindingCorpus) registrationWaiting(ctx context.Context, registration, migration uint32) error {
	state, err := c.relationLocks(ctx, "vector_state")
	if err != nil {
		return err
	}
	waiting := false
	for _, lock := range state {
		waiting = waiting || (lock.pid == registration && !lock.granted)
	}
	if !waiting {
		return errors.New("registration is not waiting for the state table")
	}
	for _, edge := range [][2]uint32{{registration, migration}, {migration, registration}} {
		blockers, err := c.blockers(ctx, edge[0])
		if err != nil {
			return err
		}
		if !blockedBy(blockers, edge[1]) {
			return fmt.Errorf("backend %d is blocked by %v, want %d", edge[0], blockers, edge[1])
		}
	}
	return nil
}

// requireSettled waits until no session of the database waits for a lock or
// stays idle inside a transaction.
func (c *hostedBindingCorpus) requireSettled(ctx context.Context, t *testing.T) {
	t.Helper()
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		var waiting, open int
		require.NoError(collect, c.observer.Pool.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM pg_locks l JOIN pg_stat_activity a ON a.pid=l.pid
				WHERE NOT l.granted AND a.datname=current_database()),
			(SELECT count(*) FROM pg_stat_activity
				WHERE datname=current_database() AND pid<>pg_backend_pid() AND state LIKE 'idle in transaction%')`).Scan(&waiting, &open))
		require.Zero(collect, waiting, "sessions waiting for locks")
		require.Zero(collect, open, "sessions left inside a transaction")
	}, 5*time.Second, 10*time.Millisecond)
}

func embeddedMigration(t testing.TB, version int) migration {
	t.Helper()
	migrations, err := loadMigrations(testMigrationFiles)
	require.NoError(t, err)
	for _, m := range migrations {
		if m.version == version {
			return m
		}
	}
	t.Fatalf("migration %03d is not embedded", version)
	return migration{}
}

// controlShape is the shape of a database that applied migrations 048 and 049
// without any contention.
func controlShape(t *testing.T) string {
	t.Helper()
	control := newHostedBindingCorpus(t, startTestDatabase(t), "public")
	require.NoError(t, control.owner.RunMigrations(t.Context()))
	_, shape := control.state(t.Context(), t)
	return shape
}

func requireContentionFailure(t *testing.T, err error, code string) {
	t.Helper()
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, code, pgErr.Code)
	require.ErrorContains(t, err, "apply migration 048: "+contentionAdvice)
}

func requireNoContentionAdvice(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	require.NotContains(t, err.Error(), contentionAdvice)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		require.NotContains(t, []string{"40P01", "55P03"}, pgErr.Code)
	}
}

// startMigration runs the migration in the background. The context bounds it.
func startMigration(ctx context.Context, c *Client) <-chan error {
	done := make(chan error, 1)
	go func() { done <- c.RunMigrations(ctx) }()
	return done
}

func receive(ctx context.Context, t *testing.T, done <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		t.Fatalf("%s did not finish", what)
		return nil
	}
}

func TestHostedBindingMigrationDeadlockMaintenanceRetry(t *testing.T) {
	parallelDatabaseTest(t)
	// PostgreSQL aborts the waiter whose deadlock timer fires on a cycle. Either
	// participant may lose, so each variant gives one a shorter timer and the
	// checks below follow whichever failed.
	for _, tc := range []struct {
		name                string
		migrationMillis     int
		registrationTimeout string
		favorsMigration     bool
	}{
		{name: "migration checks first", migrationMillis: 5000, registrationTimeout: "10s", favorsMigration: true},
		{name: "registration checks first", migrationMillis: 10000, registrationTimeout: "5s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parallelDatabaseTest(t)
			testHostedBindingDeadlock(t, tc.migrationMillis, tc.registrationTimeout, tc.favorsMigration)
		})
	}
}

func testHostedBindingDeadlock(t *testing.T, migrationMillis int, registrationTimeout string, favorsMigration bool) {
	t.Helper()
	control := controlShape(t)
	corpus := newHostedBindingCorpus(t, startTestDatabase(t), "public")
	role := corpus.maintenanceRole(t)
	migrator := corpus.runner(t, migrationMillis)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	history, shape := corpus.state(ctx, t)

	// The registration session holds ROW EXCLUSIVE on the registry before the
	// migration starts, and has not touched the state table.
	registration := corpus.beginMaintenance(ctx, t, role, registrationTimeout)
	registrationPID := registration.Conn().PgConn().PID()
	_, err := registration.Exec(ctx, `LOCK TABLE vector_generations IN ROW EXCLUSIVE MODE`)
	require.NoError(t, err)

	migrationDone := startMigration(ctx, migrator)
	firstEdge := make(chan struct{})
	registrationDone := make(chan error, 1)
	go func() {
		select {
		case <-firstEdge:
		case <-ctx.Done():
			registrationDone <- ctx.Err()
			return
		}
		// A cleanup-binding trigger asks for the state table on this insert.
		_, execErr := registration.Exec(ctx, registerLegacyPinecone)
		registrationDone <- execErr
	}()

	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		_, waitErr := corpus.migrationWaiting(ctx, registrationPID)
		require.NoError(collect, waitErr)
	}, 5*time.Second, 10*time.Millisecond)
	migrationPID, err := corpus.migrationWaiting(ctx, registrationPID)
	require.NoError(t, err)
	close(firstEdge)
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		require.NoError(collect, corpus.registrationWaiting(ctx, registrationPID, migrationPID))
	}, 4*time.Second, 10*time.Millisecond)

	var migrationErr, registrationErr error
	var migrationVictim bool
	select {
	case migrationErr = <-migrationDone:
		// A registration victim also releases its locks, so the migration can
		// return first; it is the victim only when it failed.
		migrationVictim = migrationErr != nil
		registrationErr = receive(ctx, t, registrationDone, "registration")
	case registrationErr = <-registrationDone:
		// A migration victim releases its locks when it rolls back, which lets
		// the registration succeed at about the time the migration returns, so
		// the arrival order does not name the victim. The registration is the
		// victim only when it failed.
		migrationVictim = registrationErr == nil
		migrationErr = receive(ctx, t, migrationDone, "migration")
	case <-ctx.Done():
		t.Fatal("the lock cycle was not resolved")
	}
	t.Logf("deadlock victim: migration=%t (timer favored migration=%t)", migrationVictim, favorsMigration)

	if migrationVictim {
		requireContentionFailure(t, migrationErr, "40P01")
		require.NoError(t, registrationErr)
		// Nothing of the attempt remains, even while the registration is open.
		corpus.requirePending(ctx, t, history, shape)
		require.NoError(t, registration.Commit(ctx))
		corpus.requireLegacyRegistration(ctx, t, "pinecone")
		corpus.requireSettled(ctx, t)
		corpus.requirePending(ctx, t, history, shape)
		require.NoError(t, migrator.RunMigrations(ctx))
	} else {
		requireLegacyBindingSQLState(t, registrationErr, "40P01")
		require.NoError(t, registration.Rollback(ctx))
		require.NoError(t, migrationErr)
		corpus.requireLegacyRegistration(ctx, t, "")
		// The registration lost, so check its state and retry all of it.
		corpus.registerLegacyAsMaintenance(ctx, t, role)
	}
	corpus.requireSettled(ctx, t)
	corpus.requireMigrated(ctx, t, control)
	corpus.requireGuarded(ctx, t, "pinecone")
}

func TestHostedBindingMigrationLockTimeoutHintAndAtomicRetry(t *testing.T) {
	parallelDatabaseTest(t)
	control := controlShape(t)
	corpus := newHostedBindingCorpus(t, startTestDatabase(t), "public")
	runner := corpus.runner(t, 1000)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	history, shape := corpus.state(ctx, t)

	// A registry writer holds ROW EXCLUSIVE and never asks for the state
	// table, so the migration waits on one side only until its lock timeout.
	blocker, err := corpus.owner.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = blocker.Rollback(context.WithoutCancel(ctx)) }()
	blockerPID := blocker.Conn().PgConn().PID()
	_, err = blocker.Exec(ctx, `LOCK TABLE vector_generations IN ROW EXCLUSIVE MODE`)
	require.NoError(t, err)

	migrationDone := startMigration(ctx, runner)
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		_, waitErr := corpus.migrationWaiting(ctx, blockerPID)
		require.NoError(collect, waitErr)
	}, 5*time.Second, 10*time.Millisecond)
	blockers, err := corpus.blockers(ctx, blockerPID)
	require.NoError(t, err)
	require.Empty(t, blockers, "the blocker must not wait for the migration")

	requireContentionFailure(t, receive(ctx, t, migrationDone, "migration"), "55P03")
	corpus.requirePending(ctx, t, history, shape)
	require.NoError(t, blocker.Rollback(ctx))
	corpus.requireSettled(ctx, t)

	require.NoError(t, runner.RunMigrations(ctx))
	corpus.requireMigrated(ctx, t, control)
	applied, appliedShape := corpus.state(ctx, t)
	require.NotEqual(t, history, applied)
	corpus.requireGuarded(ctx, t, "")

	require.NoError(t, runner.RunMigrations(ctx))
	again, againShape := corpus.state(ctx, t)
	require.Equal(t, applied, again, "history or application times changed")
	require.Equal(t, appliedShape, againShape)
}

func TestHostedBindingMigrationOtherErrorsKeepClassification(t *testing.T) {
	parallelDatabaseTest(t)

	t.Run("canceled while blocked", func(t *testing.T) {
		parallelDatabaseTest(t)
		control := controlShape(t)
		corpus := newHostedBindingCorpus(t, startTestDatabase(t), "public")
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		history, shape := corpus.state(ctx, t)
		blocker, err := corpus.owner.Pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = blocker.Rollback(context.WithoutCancel(ctx)) }()
		_, err = blocker.Exec(ctx, `LOCK TABLE vector_generations IN ROW EXCLUSIVE MODE`)
		require.NoError(t, err)

		runCtx, stop := context.WithCancel(ctx)
		defer stop()
		done := startMigration(runCtx, corpus.runner(t, 1000))
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			_, waitErr := corpus.migrationWaiting(ctx, blocker.Conn().PgConn().PID())
			require.NoError(collect, waitErr)
		}, 5*time.Second, 10*time.Millisecond)
		stop()
		err = receive(ctx, t, done, "canceled migration")
		requireNoContentionAdvice(t, err)
		var pgErr *pgconn.PgError
		if !errors.Is(err, context.Canceled) {
			require.ErrorAs(t, err, &pgErr)
			require.Equal(t, "57014", pgErr.Code)
		}
		require.NoError(t, blocker.Rollback(ctx))
		corpus.requireSettled(ctx, t)
		corpus.requirePending(ctx, t, history, shape)
		require.NoError(t, corpus.owner.RunMigrations(ctx))
		corpus.requireMigrated(ctx, t, control)
	})

	t.Run("already applied", func(t *testing.T) {
		parallelDatabaseTest(t)
		corpus := newHostedBindingCorpus(t, startTestDatabase(t), "public")
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		require.NoError(t, corpus.owner.RunMigrations(ctx))
		history, shape := corpus.state(ctx, t)
		require.NoError(t, corpus.owner.RunMigrations(ctx))
		again, againShape := corpus.state(ctx, t)
		require.Equal(t, history, again)
		require.Equal(t, shape, againShape)
	})

	t.Run("insufficient privilege", func(t *testing.T) {
		parallelDatabaseTest(t)
		dsn := startTestDatabase(t)
		corpus := newHostedBindingCorpus(t, dsn, "public")
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		roles := newGrantRoles(t, dsn, "limited")
		grantExec(t, corpus.owner, roles.sql(`CREATE ROLE {limited}; GRANT USAGE ON SCHEMA public TO {limited};
			GRANT SELECT ON schema_migrations TO {limited}`))
		limited := grantRoleClient(t, dsn, roles.sql(`SET ROLE {limited}`))
		history, shape := corpus.state(ctx, t)
		err := limited.RunMigrations(ctx)
		requireNoContentionAdvice(t, err)
		requireLegacyBindingSQLState(t, err, "42501")
		require.ErrorContains(t, err, "apply migration 048: ")
		corpus.requirePending(ctx, t, history, shape)
	})

	t.Run("modified checksum", func(t *testing.T) {
		parallelDatabaseTest(t)
		corpus := newHostedBindingCorpus(t, startTestDatabase(t), "public")
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		require.NoError(t, corpus.owner.RunMigrations(ctx))
		grantExecContext(ctx, t, corpus.owner, `UPDATE schema_migrations SET checksum='changed' WHERE version=$1`, hostedBindingMigration)
		err := corpus.owner.RunMigrations(ctx)
		requireNoContentionAdvice(t, err)
		require.ErrorContains(t, err, "migration 048 was modified after it was applied")
		var pgErr *pgconn.PgError
		require.False(t, errors.As(err, &pgErr))
	})

	t.Run("concurrent owner invocations", func(t *testing.T) {
		parallelDatabaseTest(t)
		control := controlShape(t)
		corpus := newHostedBindingCorpus(t, startTestDatabase(t), "public")
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()
		runners := []*Client{corpus.runner(t, 1000), corpus.runner(t, 1000)}
		errs := make([]error, len(runners))
		var wg sync.WaitGroup
		for i, runner := range runners {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = runner.RunMigrations(ctx)
			}()
		}
		wg.Wait()
		for _, err := range errs {
			require.NoError(t, err)
		}
		corpus.requireMigrated(ctx, t, control)
	})

	t.Run("corpora migrate one at a time", func(t *testing.T) {
		parallelDatabaseTest(t)
		control := controlShape(t)
		dsn := startTestDatabase(t)
		first := newHostedBindingCorpus(t, dsn, "corpus_first")
		second := newHostedBindingCorpus(t, dsn, "corpus_second")
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()
		firstHistory, firstShape := first.state(ctx, t)
		secondHistory, secondShape := second.state(ctx, t)

		blocker, err := first.owner.Pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = blocker.Rollback(context.WithoutCancel(ctx)) }()
		_, err = blocker.Exec(ctx, `LOCK TABLE vector_generations IN ROW EXCLUSIVE MODE`)
		require.NoError(t, err)
		firstDone := startMigration(ctx, first.runner(t, 1000))
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			_, waitErr := first.migrationWaiting(ctx, blocker.Conn().PgConn().PID())
			require.NoError(collect, waitErr)
		}, 5*time.Second, 10*time.Millisecond)

		// The other corpus waits on the database-wide migration lock without
		// touching its own tables, and its relations show no activity.
		secondDone := startMigration(ctx, second.runner(t, 1000))
		waitForAdvisoryKey(ctx, t, first.observer, migrationLockID)
		for _, table := range []string{"vector_state", "vector_generations"} {
			locks, err := second.relationLocks(ctx, table)
			require.NoError(t, err)
			for _, lock := range locks {
				require.True(t, lock.granted, "%s lock of the waiting corpus", table)
				require.NotEqual(t, "AccessExclusiveLock", lock.mode, table)
			}
		}
		second.requirePending(ctx, t, secondHistory, secondShape)

		require.NoError(t, blocker.Rollback(ctx))
		require.NoError(t, receive(ctx, t, firstDone, "first corpus migration"))
		require.NoError(t, receive(ctx, t, secondDone, "second corpus migration"))
		first.requireMigrated(ctx, t, control)
		second.requireMigrated(ctx, t, control)
		firstApplied, firstAppliedShape := first.state(ctx, t)
		require.NotEqual(t, firstHistory, firstApplied)
		require.NotEqual(t, firstShape, firstAppliedShape)
	})
}
