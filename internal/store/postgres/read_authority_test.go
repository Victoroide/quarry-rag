package postgres

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// statementTracer records the text of every statement a client sends.
type statementTracer struct {
	mu         sync.Mutex
	statements []string
}

func (s *statementTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statements = append(s.statements, data.SQL)
	return ctx
}

func (*statementTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// take returns the statements recorded since the last call and forgets them.
func (s *statementTracer) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.statements
	s.statements = nil
	return out
}

// tracedClient opens a second client on the database of c that records its statements.
func tracedClient(t *testing.T, c *Client) (*Client, *statementTracer) {
	t.Helper()
	tracer := &statementTracer{}
	traced, err := NewClient(t.Context(), c.Pool.Config().ConnString(), WithQueryTracer(tracer))
	require.NoError(t, err)
	t.Cleanup(traced.Pool.Close)
	return traced, tracer
}

func TestReadScopeSQLOrdersOnlyKeptListings(t *testing.T) {
	for _, relation := range []string{"grant_catalog_readable_documents", "grant_catalog_document_set_readable"} {
		check := readScopeSQL(relation, "", false)
		require.NotContains(t, check, "ORDER BY")
		require.True(t, strings.HasSuffix(strings.TrimSpace(check), "LIMIT $6"))
		listing := readScopeSQL(relation, "", true)
		require.Contains(t, listing, "ORDER BY g.document_id\nLIMIT $6")
		require.Equal(t, check, strings.Replace(listing, "\nORDER BY g.document_id", "", 1), "only the order differs")
		unlabeled := strings.Replace(check, "\n  AND ($4='' OR g.collection=$4) AND ($5='' OR g.doc_type=$5)", "", 1)
		require.Equal(t, strings.Replace(unlabeled, "LIMIT $6", "LIMIT $4", 1), anyReadableSQL(relation), "only the label condition differs")
	}
}

func TestDeriveReadScopeOrdersOnlyMaterializedListings(t *testing.T) {
	f := newRetrievalFixture(t)
	ctx := t.Context()
	traced, tracer := tracedClient(t, f.c)
	reader := GrantReader{Pool: traced.Pool}
	listing := func(req domain.ReadScopeRequest) (domain.ReadScope, string) {
		t.Helper()
		tracer.take()
		scope, err := reader.DeriveReadScope(ctx, f.owner, req)
		require.NoError(t, err)
		var found []string
		for _, statement := range tracer.take() {
			if strings.Contains(statement, "FROM grant_catalog_readable_documents g") {
				found = append(found, statement)
			}
		}
		require.Len(t, found, 1)
		return scope, found[0]
	}

	check, statement := listing(domain.ReadScopeRequest{})
	require.NotContains(t, statement, "ORDER BY")
	require.False(t, check.Empty)
	require.Nil(t, check.Documents)

	kept, statement := listing(domain.ReadScopeRequest{Membership: 5})
	require.Contains(t, statement, "ORDER BY g.document_id")
	// Canonical UUID text sorts in the byte order PostgreSQL compares uuid by.
	want := []string{f.own, f.shared}
	slices.Sort(want)
	ids := make([]string, 0, len(kept.Documents))
	for _, doc := range kept.Documents {
		ids = append(ids, doc.ID)
	}
	require.Equal(t, want, ids, "a kept listing stays in document order")

	empty, statement := listing(domain.ReadScopeRequest{DocType: "report"})
	require.NotContains(t, statement, "ORDER BY")
	require.True(t, empty.Empty, "an unordered check still reports an empty scope")
}

// plannerSettingsSQL reads every planner setting that a check or a candidate
// count may change.
const plannerSettingsSQL = `SELECT concat_ws(' ', current_setting('enable_hashjoin'), current_setting('enable_mergejoin'),
 current_setting('enable_seqscan'), current_setting('jit'), current_setting('max_parallel_workers_per_gather'),
 current_setting('plan_cache_mode'))`

// plannedStatement is a statement and the planner settings it ran under.
type plannedStatement struct {
	sql, settings string
	args          []any
}

// plannerSettingsTracer records the planner settings each statement runs under.
type plannerSettingsTracer struct {
	statements []plannedStatement
	err        error
	// started runs before a statement is sent and ended after it finishes.
	started, ended func(sql string)
}

type plannedStatementKey struct{}

func (p *plannerSettingsTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	// The physical connection reads the settings without calling this tracer again.
	results, err := conn.PgConn().Exec(context.WithoutCancel(ctx), plannerSettingsSQL).ReadAll()
	if err != nil {
		p.err = err
	} else {
		p.statements = append(p.statements, plannedStatement{sql: data.SQL, settings: string(results[0].Rows[0][0]), args: data.Args})
	}
	if p.started != nil {
		p.started(data.SQL)
	}
	return context.WithValue(ctx, plannedStatementKey{}, data.SQL)
}

func (p *plannerSettingsTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if sql, ok := ctx.Value(plannedStatementKey{}).(string); ok && p.ended != nil {
		p.ended(sql)
	}
}

// singleConnection opens a client on the database of c whose only connection
// records the planner settings of its statements. session returns that
// connection's backend and its settings outside any transaction.
func singleConnection(t *testing.T, c *Client) (client *Client, tracer *plannerSettingsTracer, session func() (backend int, settings string)) {
	t.Helper()
	tracer = &plannerSettingsTracer{}
	client, err := NewClient(t.Context(), c.Pool.Config().ConnString(), WithQueryTracer(tracer),
		func(cfg *pgxpool.Config) { cfg.MaxConns = 1 })
	require.NoError(t, err)
	t.Cleanup(client.Pool.Close)
	return client, tracer, func() (backend int, settings string) {
		t.Helper()
		require.NoError(t, client.Pool.QueryRow(t.Context(), `SELECT pg_backend_pid(), s.v FROM (`+plannerSettingsSQL+` AS v) s`).Scan(&backend, &settings))
		return backend, settings
	}
}

func TestDeriveReadScopeStopsEarlyOnlyForEmptinessChecks(t *testing.T) {
	f := newRetrievalFixture(t)
	set := f.createSet(t, f.owner, "settings", f.own)
	client, tracer, session := singleConnection(t, f.c)
	backend, initial := session()
	workers := strings.Fields(initial)[4]
	require.NotEqual(t, "0", workers, "the check without labels must have something to change")
	reader := GrantReader{Pool: client.Pool}
	for _, tc := range []struct {
		name     string
		req      domain.ReadScopeRequest
		settings string
	}{
		{"any document", domain.ReadScopeRequest{}, "off off off off 0 auto"},
		{"any listed document", domain.ReadScopeRequest{DocumentIDs: []string{f.own}}, "off off off off 0 auto"},
		{"any document of a type", domain.ReadScopeRequest{DocType: "guide"}, "off off off off " + workers + " auto"},
		{"any document of a collection", domain.ReadScopeRequest{Collection: "team"}, "off off off off " + workers + " auto"},
		{"a kept listing", domain.ReadScopeRequest{Membership: 5}, initial},
		{"any document of a set", domain.ReadScopeRequest{DocumentSetID: set.ID}, initial},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracer.statements = nil
			_, err := reader.DeriveReadScope(t.Context(), f.owner, tc.req)
			require.NoError(t, err)
			require.NoError(t, tracer.err)
			var listings []string
			for _, statement := range tracer.statements {
				if strings.Contains(statement.sql, "SELECT g.document_id::text, g.incarnation::text") {
					listings = append(listings, statement.settings)
				}
			}
			require.Equal(t, []string{tc.settings}, listings)
			after, settings := session()
			require.Equal(t, backend, after, "the request must reuse the connection")
			require.Equal(t, initial, settings, "the settings must end with the request")
		})
	}
}

func TestEmptinessCheckFollowsRevocationAndPrincipalState(t *testing.T) {
	f := newRetrievalFixture(t)
	reader := f.addPrincipal(t, "reader")
	empty := func() bool {
		t.Helper()
		scope, err := f.reader.DeriveReadScope(t.Context(), reader, domain.ReadScopeRequest{})
		require.NoError(t, err)
		require.Nil(t, scope.Documents)
		return scope.Empty
	}
	require.True(t, empty(), "a principal without documents or grants reads nothing")
	f.grantRead(t, f.owner, f.own, reader, true)
	f.grantRead(t, f.peer, f.shared, reader, true)
	require.False(t, empty())
	f.grantRead(t, f.owner, f.own, reader, false)
	require.False(t, empty(), "one grant is left")
	f.grantRead(t, f.peer, f.shared, reader, false)
	require.True(t, empty(), "the last grant is revoked")
	f.setEnabled(t, reader, "reader", false)
	_, err := f.reader.DeriveReadScope(t.Context(), reader, domain.ReadScopeRequest{})
	require.ErrorIs(t, err, domain.ErrReadDenied)
}

// addPrincipal enables one more principal in the fixture's first tenant.
func (f *ownedFixture) addPrincipal(t *testing.T, subject string) domain.Principal {
	t.Helper()
	p := domain.Principal{ID: uuid.NewString(), TenantID: f.tenant}
	f.setEnabled(t, p, subject, true)
	return p
}

// readableCatalog is a tenant whose owner owns every document. The reader has a
// grant on 10 of them, the stranger on none and four others on all.
type readableCatalog struct{ tenant, owner, reader, stranger string }

const readableCatalogDocuments = 5000

func seedReadableCatalog(t *testing.T, c *Client) readableCatalog {
	t.Helper()
	s := readableCatalog{tenant: uuid.NewString(), owner: uuid.NewString(), reader: uuid.NewString(), stranger: uuid.NewString()}
	grantees := []string{uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()}
	principals := append([]string{s.owner, s.reader, s.stranger}, grantees...)
	require.NoError(t, pgx.BeginFunc(t.Context(), c.Pool, func(tx pgx.Tx) error {
		for _, statement := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO grant_catalog_tenants (tenant_id) VALUES ($1)`, []any{s.tenant}},
			{`INSERT INTO grant_catalog_collections (tenant_id, collection) VALUES ($1, '')`, []any{s.tenant}},
			{`INSERT INTO grant_catalog_principals (principal_id, tenant_id, issuer, subject, enabled)
SELECT p, $2::uuid, 'plan-fixture', p::text, TRUE FROM unnest($1::text[]::uuid[]) p`, []any{principals, s.tenant}},
			{`CREATE TEMP TABLE plan_input ON COMMIT DROP AS
SELECT i AS ordinal, md5('plan document' || i)::uuid AS doc, md5('plan incarnation' || i)::uuid AS incarnation
FROM generate_series(1, $1::int) i`, []any{readableCatalogDocuments}},
			{`INSERT INTO documents (id, incarnation, content, status, chunk_count, doc_type, collection)
SELECT doc, incarnation, 'plan fixture', 'completed', 1, 'guide', '' FROM plan_input`, nil},
			{`INSERT INTO grant_catalog_assigned_incarnations (document_id, incarnation) SELECT doc, incarnation FROM plan_input`, nil},
			{`INSERT INTO grant_catalog_document_ownership
(document_id, incarnation, tenant_id, principal_id, collection, source_version, ready)
SELECT i.doc, i.incarnation, $1::uuid, $2::uuid, '', s.source_version, TRUE
FROM plan_input i JOIN grant_catalog_source_documents s ON s.document_id = i.doc AND s.incarnation = i.incarnation`,
				[]any{s.tenant, s.owner}},
			{`UPDATE documents SET grant_catalog_assigned = TRUE WHERE id IN (SELECT doc FROM plan_input)`, nil},
			{`INSERT INTO grant_catalog_document_grants (tenant_id, document_id, incarnation, principal_id, can_read, can_download)
SELECT $1::uuid, i.doc, i.incarnation, g, TRUE, FALSE FROM plan_input i CROSS JOIN unnest($2::text[]::uuid[]) g
UNION ALL
SELECT $1::uuid, doc, incarnation, $3::uuid, TRUE, FALSE FROM plan_input WHERE ordinal <= 10`, []any{s.tenant, grantees, s.reader}},
		} {
			if _, err := tx.Exec(t.Context(), statement.sql, statement.args...); err != nil {
				return err
			}
		}
		return nil
	}))
	_, err := c.Pool.Exec(t.Context(), `ANALYZE documents, grant_catalog_principals, grant_catalog_document_ownership, grant_catalog_document_grants`)
	require.NoError(t, err)
	return s
}

// requireStopsEarly plans and runs a statement under the settings of an early
// stop. The plan must not build or scan a whole catalog table, and the
// statement must read at most maxRead rows from ownership and documents.
func requireStopsEarly(t *testing.T, c *Client, serial bool, maxRead int64, query string, args ...any) {
	t.Helper()
	ctx := t.Context()
	tx, err := c.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	require.NoError(t, stopEarly(ctx, tx, serial))
	rows, err := tx.Query(ctx, "EXPLAIN "+query, args...)
	require.NoError(t, err)
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	plan := strings.Join(lines, "\n")
	require.NotRegexp(t, `Hash (\w+ )?Join|Merge (\w+ )?Join`, plan)
	require.NotRegexp(t, `Seq Scan on grant_catalog_(document_ownership|document_grants|principals)`, plan)
	read := rowsRead(ctx, t, tx, func() {
		_, execErr := tx.Exec(ctx, query, args...)
		require.NoError(t, execErr)
	})
	require.LessOrEqual(t, read, maxRead, plan)
}

func TestEmptinessCheckStopsAtTheFirstReadableDocument(t *testing.T) {
	parallelDatabaseTest(t)
	c := migrationTestClient(t, startTestDatabase(t))
	require.NoError(t, c.RunMigrations(t.Context()))
	s := seedReadableCatalog(t, c)
	unlabeled := anyReadableSQL("grant_catalog_readable_documents")
	labeled := readScopeSQL("grant_catalog_readable_documents", "", false)
	for name, principal := range map[string]string{"owner": s.owner, "reader": s.reader, "stranger": s.stranger} {
		t.Run(name, func(t *testing.T) {
			// One readable document is one ownership row and one document.
			requireStopsEarly(t, c, true, 20, unlabeled, s.tenant, principal, nil, 1)
			requireStopsEarly(t, c, false, 20, labeled, s.tenant, principal, nil, "", "guide", 1)
		})
	}
}

// cachedPlan returns the plan that the session of tx uses for a statement it
// has already prepared, and how many of its executions used a generic plan.
func cachedPlan(t *testing.T, tx pgx.Tx, statement plannedStatement) (plan string, generic int64) {
	t.Helper()
	var name string
	require.NoError(t, tx.QueryRow(t.Context(), `SELECT name, generic_plans FROM pg_prepared_statements WHERE statement=$1`,
		statement.sql).Scan(&name, &generic))
	values := make([]string, len(statement.args))
	for i, arg := range statement.args {
		values[i] = "NULL"
		if arg != nil {
			values[i] = fmt.Sprintf("'%v'", arg)
		}
	}
	rows, err := tx.Query(t.Context(), "EXPLAIN EXECUTE "+pgx.Identifier{name}.Sanitize()+"("+strings.Join(values, ", ")+")",
		pgx.QueryExecModeSimpleProtocol)
	require.NoError(t, err)
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return strings.Join(lines, "\n"), generic
}

// The server keeps one generic plan for each statement text and does not replace
// it when a planner setting changes. The checks with and without a label run
// under different settings, so neither may use the plan of the other.
func TestEmptinessCheckPlansDoNotDependOnTheirOrder(t *testing.T) {
	parallelDatabaseTest(t)
	c := migrationTestClient(t, startTestDatabase(t))
	require.NoError(t, c.RunMigrations(t.Context()))
	s := seedReadableCatalog(t, c)
	type check struct {
		name     string
		docType  string
		empty    bool
		parallel bool
	}
	anyDocument := check{name: "any document"}
	unmatched := check{name: "a type that matches nothing", docType: "absent", empty: true, parallel: true}
	for _, order := range [][]check{{anyDocument, unmatched}, {unmatched, anyDocument}} {
		t.Run(order[0].name+" first", func(t *testing.T) {
			ctx := t.Context()
			client, tracer, session := singleConnection(t, c)
			// Free workers make the planner use them wherever they are allowed.
			_, err := client.Pool.Exec(ctx, `SELECT set_config('parallel_setup_cost','0',false), set_config('parallel_tuple_cost','0',false),
 set_config('min_parallel_table_scan_size','0',false), set_config('min_parallel_index_scan_size','0',false)`)
			require.NoError(t, err)
			backend, _ := session()
			reader := GrantReader{Pool: client.Pool}
			for _, tc := range order {
				var last plannedStatement
				// The server considers a generic plan from the sixth execution on.
				for range 10 {
					tracer.statements = nil
					scope, deriveErr := reader.DeriveReadScope(ctx, domain.Principal{ID: s.owner, TenantID: s.tenant}, domain.ReadScopeRequest{DocType: tc.docType})
					require.NoError(t, deriveErr)
					require.NoError(t, tracer.err)
					require.Equal(t, tc.empty, scope.Empty, tc.name)
					last = tracer.statements[slices.IndexFunc(tracer.statements, func(statement plannedStatement) bool {
						return strings.Contains(statement.sql, "FROM grant_catalog_readable_documents g")
					})]
				}
				tx, beginErr := client.Pool.Begin(ctx)
				require.NoError(t, beginErr)
				require.NoError(t, stopEarly(ctx, tx, !tc.parallel))
				plan, generic := cachedPlan(t, tx, last)
				require.NoError(t, tx.Rollback(ctx))
				require.Positive(t, generic, "the server must have cached a plan for %s", tc.name)
				if tc.parallel {
					require.Contains(t, plan, "Workers Planned", tc.name)
				} else {
					require.NotContains(t, plan, "Workers Planned", tc.name)
				}
			}
			after, _ := session()
			require.Equal(t, backend, after, "both checks must share the connection")
		})
	}
}
