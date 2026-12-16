package postgres

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// publishedAccessViews holds the access relations exactly as they were
// published: grant_catalog_document_access by 011_grant_catalog.sql,
// grant_catalog_readable_documents by 026_authorized_retrieval.sql and
// grant_catalog_document_set_readable by 031_document_sets.sql. The bodies are
// copied verbatim. Created with the published_access schema first on the
// search path, the copies read one another and the live catalog tables.
const publishedAccessViews = `
CREATE VIEW grant_catalog_document_access AS
WITH rights AS (
    SELECT tenant_id, document_id, incarnation, principal_id, TRUE AS is_owner, TRUE AS can_download
    FROM grant_catalog_document_ownership
    UNION ALL
    SELECT tenant_id, document_id, incarnation, principal_id, FALSE, can_download
    FROM grant_catalog_document_grants WHERE can_read
)
SELECT o.tenant_id, r.principal_id, o.document_id, o.incarnation, o.collection, TRUE AS can_read,
       bool_or(r.can_download) AS can_download, bool_or(r.is_owner) AS is_owner
FROM rights r
JOIN grant_catalog_active_principals p USING (tenant_id, principal_id)
JOIN grant_catalog_document_ownership o USING (tenant_id, document_id, incarnation)
JOIN documents d ON d.id = o.document_id AND COALESCE(d.incarnation, d.id) = o.incarnation
    AND d.collection = o.collection AND d.grant_catalog_assigned
WHERE o.ready
GROUP BY o.tenant_id, r.principal_id, o.document_id, o.incarnation, o.collection;

CREATE VIEW grant_catalog_readable_documents AS
SELECT a.tenant_id, a.principal_id, a.document_id, a.incarnation, a.collection, d.doc_type
FROM grant_catalog_document_access a
JOIN documents d ON d.id = a.document_id AND COALESCE(d.incarnation, d.id) = a.incarnation
    AND d.status = 'completed';

CREATE VIEW grant_catalog_document_set_readable AS
SELECT s.set_id, s.tenant_id, s.owner_principal_id AS principal_id, m.document_id, m.incarnation, g.collection, g.doc_type
FROM grant_catalog_document_sets_live s
JOIN grant_catalog_document_set_members m ON m.set_id = s.set_id AND m.tenant_id = s.tenant_id
JOIN grant_catalog_readable_documents g ON g.tenant_id = s.tenant_id AND g.principal_id = s.owner_principal_id
    AND g.document_id = m.document_id AND g.incarnation = m.incarnation;
`

var accessRelations = []string{
	"grant_catalog_document_access", "grant_catalog_readable_documents", "grant_catalog_document_set_readable",
}

// TestGrantCatalogAccessViewsMatchPublishedDefinitions compares the installed
// access relations with the published definitions on randomized catalogs,
// before and after the catalog changes.
func TestGrantCatalogAccessViewsMatchPublishedDefinitions(t *testing.T) {
	parallelDatabaseTest(t)
	ctx := t.Context()
	c := migrationTestClient(t, startTestDatabase(t))
	require.NoError(t, c.RunMigrations(ctx))
	installPublishedAccessViews(ctx, t, c)
	for _, seed := range []uint64{1, 7, 42, 99, 314, 2718, 65537, 1 << 40} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			f := seedAccessCatalog(ctx, t, c, seed)
			f.requireSameRows(ctx, t)
			f.requireSameSetCreation(ctx, t)
			f.mutate(ctx, t)
			f.requireSameRows(ctx, t)
			f.requireSameSetCreation(ctx, t)
		})
	}
}

func installPublishedAccessViews(ctx context.Context, t *testing.T, c *Client) {
	t.Helper()
	require.NoError(t, pgx.BeginFunc(ctx, c.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `CREATE SCHEMA published_access`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('search_path', 'published_access, ' || quote_ident(current_schema()), true)`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, publishedAccessViews)
		return err
	}))
}

type accessDocument struct {
	id, incarnation, tenant string
}

type accessGrant struct {
	tenant, document, incarnation, principal string
}

type accessSet struct {
	id, tenant, owner string
}

// accessCatalog is one seed's tenants, principals, documents, grants and sets.
type accessCatalog struct {
	c          *Client
	rng        *rand.ChaCha8
	tenants    []string
	principals map[string][]string
	documents  []accessDocument
	grants     []accessGrant
	sets       []accessSet
}

func (f *accessCatalog) id() string {
	var u uuid.UUID
	binary.BigEndian.PutUint64(u[:8], f.rng.Uint64())
	binary.BigEndian.PutUint64(u[8:], f.rng.Uint64())
	u[6] = u[6]&0x0f | 0x40
	u[8] = u[8]&0x3f | 0x80
	return u.String()
}

// float draws a uniform value in [0, 1).
func (f *accessCatalog) float() float64 { return float64(f.rng.Uint64()>>11) / (1 << 53) }

func (f *accessCatalog) chance(p float64) bool { return f.float() < p }

// intN draws a uniform value in [0, n).
func (f *accessCatalog) intN(n int) int { return int(f.float() * float64(n)) }

func (f *accessCatalog) pick(values []string) string { return values[f.intN(len(values))] }

// shuffleWith permutes values in place (Fisher-Yates).
func shuffleWith[T any](f *accessCatalog, values []T) {
	for i := len(values) - 1; i > 0; i-- {
		j := f.intN(i + 1)
		values[i], values[j] = values[j], values[i]
	}
}

func (f *accessCatalog) exec(ctx context.Context, t *testing.T, statements ...func(tx pgx.Tx) error) {
	t.Helper()
	require.NoError(t, pgx.BeginFunc(ctx, f.c.Pool, func(tx pgx.Tx) error {
		for _, statement := range statements {
			if err := statement(tx); err != nil {
				return err
			}
		}
		return nil
	}))
}

func execStatement(ctx context.Context, sql string, args ...any) func(tx pgx.Tx) error {
	return func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	}
}

// seedAccessCatalog builds three tenants with six principals each and 300
// documents per tenant through the catalog tables, with every state the access
// relations distinguish: disabled principals, ownership that is not ready,
// unfinished documents, unassigned documents, collection and incarnation
// mismatches, legacy documents without an incarnation, owner self-grants,
// grants without read, and live, expired and disabled-owner sets.
func seedAccessCatalog(ctx context.Context, t *testing.T, c *Client, seed uint64) *accessCatalog {
	t.Helper()
	var key [32]byte
	binary.BigEndian.PutUint64(key[:], seed)
	f := &accessCatalog{c: c, rng: rand.NewChaCha8(key), principals: map[string][]string{}}
	var principalIDs, principalTenants []string
	var enabled []bool
	for range 3 {
		tenant := f.id()
		f.tenants = append(f.tenants, tenant)
		for i := range 6 {
			principal := f.id()
			f.principals[tenant] = append(f.principals[tenant], principal)
			principalIDs, principalTenants = append(principalIDs, principal), append(principalTenants, tenant)
			// The first principal of each tenant is enabled and the last is disabled.
			enabled = append(enabled, i == 0 || (i < 5 && f.chance(0.75)))
		}
	}

	var ids, incarnations, owners, tenants, statuses, docTypes, documentCollections, ownerCollections []string
	var ready, assigned []bool
	for _, tenant := range f.tenants {
		for range 300 {
			doc := accessDocument{id: f.id(), tenant: tenant}
			// Legacy documents have no incarnation of their own.
			incarnation := ""
			doc.incarnation = doc.id
			if !f.chance(0.1) {
				incarnation = f.id()
				doc.incarnation = incarnation
			}
			collection := f.pick([]string{"", "team"})
			documentCollection := collection
			if f.chance(0.05) {
				documentCollection = map[string]string{"": "team", "team": ""}[collection]
			}
			status := "completed"
			if f.chance(0.1) {
				status = f.pick([]string{"processing", "failed"})
			}
			f.documents = append(f.documents, doc)
			ids, incarnations, tenants = append(ids, doc.id), append(incarnations, incarnation), append(tenants, tenant)
			owners = append(owners, f.pick(f.principals[tenant]))
			statuses, docTypes = append(statuses, status), append(docTypes, f.pick([]string{"guide", "note"}))
			documentCollections, ownerCollections = append(documentCollections, documentCollection), append(ownerCollections, collection)
			ready, assigned = append(ready, !f.chance(0.1)), append(assigned, !f.chance(0.05))
		}
	}
	f.exec(ctx, t,
		execStatement(ctx, `INSERT INTO grant_catalog_tenants (tenant_id) SELECT unnest($1::text[]::uuid[])`, f.tenants),
		execStatement(ctx, `INSERT INTO grant_catalog_collections (tenant_id, collection)
SELECT t, c FROM unnest($1::text[]::uuid[]) t CROSS JOIN (VALUES (''), ('team')) v(c)`, f.tenants),
		execStatement(ctx, `INSERT INTO grant_catalog_principals (principal_id, tenant_id, issuer, subject, enabled)
SELECT p, t, 'access-fixture', p::text, e FROM unnest($1::text[]::uuid[], $2::text[]::uuid[], $3::boolean[]) u(p, t, e)`,
			principalIDs, principalTenants, enabled),
		execStatement(ctx, `INSERT INTO documents (id, incarnation, content, status, chunk_count, doc_type, collection)
SELECT id, NULLIF(inc, '')::uuid, 'access fixture', status, 1, doc_type, collection
FROM unnest($1::text[]::uuid[], $2::text[], $3::text[], $4::text[], $5::text[]) u(id, inc, status, doc_type, collection)`,
			ids, incarnations, statuses, docTypes, documentCollections),
		execStatement(ctx, `INSERT INTO grant_catalog_assigned_incarnations (document_id, incarnation)
SELECT document_id, incarnation FROM grant_catalog_source_documents WHERE document_id = ANY($1::text[]::uuid[])`, ids),
		execStatement(ctx, `INSERT INTO grant_catalog_document_ownership
(document_id, incarnation, tenant_id, principal_id, collection, source_version, ready)
SELECT u.id, s.incarnation, u.tenant, u.owner, u.collection, s.source_version, u.ready
FROM unnest($1::text[]::uuid[], $2::text[]::uuid[], $3::text[]::uuid[], $4::text[], $5::boolean[]) u(id, tenant, owner, collection, ready)
JOIN grant_catalog_source_documents s ON s.document_id = u.id`, ids, tenants, owners, ownerCollections, ready),
		execStatement(ctx, `UPDATE documents d SET grant_catalog_assigned = TRUE
FROM unnest($1::text[]::uuid[], $2::boolean[]) u(id, assigned) WHERE d.id = u.id AND u.assigned`, ids, assigned),
	)
	f.replaceIncarnations(ctx, t, 0.05, false)

	var g struct {
		tenants, documents, incarnations, principals []string
		read, download                               []bool
	}
	for _, doc := range f.documents {
		owner := owners[slices.Index(ids, doc.id)]
		candidates := slices.DeleteFunc(slices.Clone(f.principals[doc.tenant]), func(p string) bool { return p == owner })
		shuffleWith(f, candidates)
		grantees := candidates[:f.intN(4)]
		if f.chance(0.05) {
			grantees = append(grantees, owner)
		}
		for _, principal := range grantees {
			read := f.chance(0.8)
			g.tenants, g.documents, g.incarnations = append(g.tenants, doc.tenant), append(g.documents, doc.id), append(g.incarnations, doc.incarnation)
			g.principals, g.read, g.download = append(g.principals, principal), append(g.read, read), append(g.download, read && f.chance(0.5))
			f.grants = append(f.grants, accessGrant{doc.tenant, doc.id, doc.incarnation, principal})
		}
	}
	f.exec(ctx, t, execStatement(ctx, `INSERT INTO grant_catalog_document_grants
(tenant_id, document_id, incarnation, principal_id, can_read, can_download)
SELECT * FROM unnest($1::text[]::uuid[], $2::text[]::uuid[], $3::text[]::uuid[], $4::text[]::uuid[], $5::boolean[], $6::boolean[])`,
		g.tenants, g.documents, g.incarnations, g.principals, g.read, g.download))

	var setIDs, setTenants, setOwners, memberSets, memberTenants, memberDocuments, memberIncarnations []string
	var memberCounts []int32
	var expired []bool
	addSet := func(tenant, owner string, past bool) {
		set := accessSet{id: f.id(), tenant: tenant, owner: owner}
		var count int32
		documents := slices.Clone(f.tenantDocuments(tenant))
		shuffleWith(f, documents)
		for _, doc := range documents[:f.intN(41)] {
			memberSets, memberTenants = append(memberSets, set.id), append(memberTenants, tenant)
			memberDocuments, memberIncarnations = append(memberDocuments, doc.id), append(memberIncarnations, doc.incarnation)
			count++
		}
		f.sets = append(f.sets, set)
		setIDs, setTenants, setOwners = append(setIDs, set.id), append(setTenants, tenant), append(setOwners, owner)
		memberCounts, expired = append(memberCounts, count), append(expired, past)
	}
	for _, tenant := range f.tenants {
		for _, principal := range f.principals[tenant] {
			addSet(tenant, principal, false)
			addSet(tenant, principal, false)
		}
		addSet(tenant, f.principals[tenant][0], true)
	}
	f.exec(ctx, t,
		execStatement(ctx, `INSERT INTO grant_catalog_document_sets
(set_id, tenant_id, owner_principal_id, content_digest, member_count, created_at, expires_at)
SELECT id, tenant, owner, sha256(convert_to(id::text, 'UTF8')), members,
       CASE WHEN expired THEN now() - INTERVAL '2 hours' ELSE now() END,
       CASE WHEN expired THEN now() - INTERVAL '1 hour' ELSE now() + INTERVAL '1 hour' END
FROM unnest($1::text[]::uuid[], $2::text[]::uuid[], $3::text[]::uuid[], $4::integer[], $5::boolean[]) u(id, tenant, owner, members, expired)`,
			setIDs, setTenants, setOwners, memberCounts, expired),
		execStatement(ctx, `INSERT INTO grant_catalog_document_set_members (set_id, tenant_id, document_id, incarnation)
SELECT * FROM unnest($1::text[]::uuid[], $2::text[]::uuid[], $3::text[]::uuid[], $4::text[]::uuid[])`,
			memberSets, memberTenants, memberDocuments, memberIncarnations),
	)
	return f
}

func (f *accessCatalog) tenantDocuments(tenant string) []accessDocument {
	i := slices.Index(f.tenants, tenant)
	return f.documents[i*300 : (i+1)*300]
}

// replaceIncarnations moves the ownership of a fraction of the documents to a
// new incarnation while the documents row keeps its own, which is the state a
// replaced document passes through. Deleting the old ownership row removes its
// grants and set members. With readd, half of the moved documents get a grant
// and a set member at the new incarnation, which neither relation may list.
func (f *accessCatalog) replaceIncarnations(ctx context.Context, t *testing.T, fraction float64, readd bool) {
	t.Helper()
	var ids, next, grantTenants, grantDocuments, grantIncarnations, grantPrincipals []string
	var memberSets, memberTenants, memberDocuments, memberIncarnations []string
	for i := range f.documents {
		doc := &f.documents[i]
		if !f.chance(fraction) {
			continue
		}
		doc.incarnation = f.id()
		ids, next = append(ids, doc.id), append(next, doc.incarnation)
		f.grants = slices.DeleteFunc(f.grants, func(g accessGrant) bool { return g.document == doc.id })
		if readd && f.chance(0.5) {
			principal := f.pick(f.principals[doc.tenant])
			grantTenants, grantDocuments = append(grantTenants, doc.tenant), append(grantDocuments, doc.id)
			grantIncarnations, grantPrincipals = append(grantIncarnations, doc.incarnation), append(grantPrincipals, principal)
			f.grants = append(f.grants, accessGrant{doc.tenant, doc.id, doc.incarnation, principal})
			var sets []string
			for _, set := range f.sets {
				if set.tenant == doc.tenant {
					sets = append(sets, set.id)
				}
			}
			memberSets, memberTenants = append(memberSets, f.pick(sets)), append(memberTenants, doc.tenant)
			memberDocuments, memberIncarnations = append(memberDocuments, doc.id), append(memberIncarnations, doc.incarnation)
		}
	}
	f.exec(ctx, t,
		execStatement(ctx, `CREATE TEMP TABLE access_replaced ON COMMIT DROP AS
SELECT o.*, u.next AS next_incarnation
FROM grant_catalog_document_ownership o JOIN unnest($1::text[]::uuid[], $2::text[]::uuid[]) u(id, next) ON o.document_id = u.id`, ids, next),
		execStatement(ctx, `DELETE FROM grant_catalog_document_ownership o USING access_replaced r WHERE o.document_id = r.document_id`),
		execStatement(ctx, `INSERT INTO grant_catalog_assigned_incarnations (document_id, incarnation)
SELECT document_id, next_incarnation FROM access_replaced`),
		execStatement(ctx, `INSERT INTO grant_catalog_document_ownership
(document_id, incarnation, tenant_id, principal_id, collection, source_version, ready)
SELECT document_id, next_incarnation, tenant_id, principal_id, collection, source_version, ready FROM access_replaced`),
		execStatement(ctx, `INSERT INTO grant_catalog_document_grants
(tenant_id, document_id, incarnation, principal_id, can_read, can_download)
SELECT t, d, i, p, TRUE, FALSE FROM unnest($1::text[]::uuid[], $2::text[]::uuid[], $3::text[]::uuid[], $4::text[]::uuid[]) u(t, d, i, p)`,
			grantTenants, grantDocuments, grantIncarnations, grantPrincipals),
		execStatement(ctx, `INSERT INTO grant_catalog_document_set_members (set_id, tenant_id, document_id, incarnation)
SELECT * FROM unnest($1::text[]::uuid[], $2::text[]::uuid[], $3::text[]::uuid[], $4::text[]::uuid[])
ON CONFLICT DO NOTHING`, memberSets, memberTenants, memberDocuments, memberIncarnations),
	)
}

// mutate toggles 30% of the principals, deletes 20% of the grants, flips read on
// 10% of the rest, replaces 5% of the incarnations and withdraws readiness from
// 5% more documents.
func (f *accessCatalog) mutate(ctx context.Context, t *testing.T) {
	t.Helper()
	var toggled []string
	for _, tenant := range f.tenants {
		for _, principal := range f.principals[tenant] {
			if f.chance(0.3) {
				toggled = append(toggled, principal)
			}
		}
	}
	var deleted, flipped [4][]string
	kept := f.grants[:0]
	for _, g := range f.grants {
		target := (*[4][]string)(nil)
		switch draw := f.float(); {
		case draw < 0.2:
			target = &deleted
		case draw < 0.3:
			target = &flipped
			kept = append(kept, g)
		default:
			kept = append(kept, g)
		}
		if target != nil {
			for i, value := range []string{g.tenant, g.document, g.incarnation, g.principal} {
				target[i] = append(target[i], value)
			}
		}
	}
	f.grants = kept
	var unready []string
	for _, doc := range f.documents {
		if f.chance(0.05) {
			unready = append(unready, doc.id)
		}
	}
	f.exec(ctx, t,
		execStatement(ctx, `UPDATE grant_catalog_principals SET enabled = NOT enabled WHERE principal_id = ANY($1::text[]::uuid[])`, toggled),
		execStatement(ctx, `DELETE FROM grant_catalog_document_grants g
USING unnest($1::text[]::uuid[], $2::text[]::uuid[], $3::text[]::uuid[], $4::text[]::uuid[]) u(t, d, i, p)
WHERE (g.tenant_id, g.document_id, g.incarnation, g.principal_id) = (u.t, u.d, u.i, u.p)`,
			deleted[0], deleted[1], deleted[2], deleted[3]),
		execStatement(ctx, `UPDATE grant_catalog_document_grants g SET can_read = NOT g.can_read, can_download = FALSE
FROM unnest($1::text[]::uuid[], $2::text[]::uuid[], $3::text[]::uuid[], $4::text[]::uuid[]) u(t, d, i, p)
WHERE (g.tenant_id, g.document_id, g.incarnation, g.principal_id) = (u.t, u.d, u.i, u.p)`,
			flipped[0], flipped[1], flipped[2], flipped[3]),
	)
	f.replaceIncarnations(ctx, t, 0.05, true)
	f.exec(ctx, t, execStatement(ctx,
		`UPDATE grant_catalog_document_ownership SET ready = FALSE WHERE document_id = ANY($1::text[]::uuid[])`, unready))
}

// requireSameRows compares each live relation with its published definition in
// both directions, for the whole relation and for every filter a caller uses.
func (f *accessCatalog) requireSameRows(ctx context.Context, t *testing.T) {
	t.Helper()
	for _, relation := range accessRelations {
		require.Positive(t, requireSameAccessRows(ctx, t, f.c, relation, "TRUE"), relation)
	}
	var owners, readers, members int
	for _, tenant := range f.tenants {
		for _, principal := range f.principals[tenant] {
			const where = "tenant_id = $1 AND principal_id = $2"
			requireSameAccessRows(ctx, t, f.c, accessRelations[0], where, tenant, principal)
			requireSameAccessRows(ctx, t, f.c, accessRelations[1], where, tenant, principal)
		}
	}
	for _, set := range f.sets {
		members += requireSameAccessRows(ctx, t, f.c, accessRelations[2],
			"set_id = $1 AND tenant_id = $2 AND principal_id = $3", set.id, set.tenant, set.owner)
	}
	require.NoError(t, f.c.Pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE is_owner), count(*) FILTER (WHERE NOT is_owner)
FROM grant_catalog_document_access WHERE tenant_id = ANY($1::text[]::uuid[])`, f.tenants).Scan(&owners, &readers))
	// Every branch of the relations is exercised by this seed.
	require.Positive(t, owners)
	require.Positive(t, readers)
	require.Positive(t, members)
}

// requireSameSetCreation creates a set as each active principal. Creation must
// accept exactly the documents the published readable relation lists for that
// principal, at the incarnation it lists, and must reject the whole set for any
// other document. Every attempt rolls back.
func (f *accessCatalog) requireSameSetCreation(ctx context.Context, t *testing.T) {
	t.Helper()
	var accepted, granted, rejected int
	for _, tenant := range f.tenants {
		for _, principal := range f.principals[tenant] {
			var active bool
			require.NoError(t, f.c.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM grant_catalog_active_principals
WHERE tenant_id = $1 AND principal_id = $2)`, tenant, principal).Scan(&active))
			if !active {
				continue
			}
			rows, err := f.c.Pool.Query(ctx, `SELECT r.document_id::text || ' ' || r.incarnation::text
FROM published_access.grant_catalog_readable_documents r WHERE r.tenant_id = $1 AND r.principal_id = $2 ORDER BY 1`, tenant, principal)
			require.NoError(t, err)
			readable, err := pgx.CollectRows(rows, pgx.RowTo[string])
			require.NoError(t, err)
			ids := make([]string, len(readable))
			for i, row := range readable {
				ids[i], _, _ = strings.Cut(row, " ")
			}
			members, err := f.createSet(ctx, tenant, principal, ids)
			require.NoError(t, err)
			require.Equal(t, readable, members, "members of a set created by %s", principal)
			accepted += len(members)
			var throughGrants int
			require.NoError(t, f.c.Pool.QueryRow(ctx, `SELECT count(*) FROM published_access.grant_catalog_readable_documents r
JOIN published_access.grant_catalog_document_access a USING (tenant_id, principal_id, document_id, incarnation)
WHERE r.tenant_id = $1 AND r.principal_id = $2 AND NOT a.is_owner`, tenant, principal).Scan(&throughGrants))
			granted += throughGrants

			// Unknown, foreign, unfinished and unreadable documents, sampled.
			unreadable := []string{f.id()}
			for _, doc := range f.documents {
				if !slices.Contains(ids, doc.id) {
					unreadable = append(unreadable, doc.id)
				}
			}
			shuffleWith(f, unreadable)
			for _, doc := range unreadable[:8] {
				_, err := f.createSet(ctx, tenant, principal, append(slices.Clone(ids[:min(len(ids), 1)]), doc))
				requireSQLState(t, err, "QD004")
				rejected++
			}
		}
	}
	require.Positive(t, accepted)
	require.Positive(t, granted)
	require.Positive(t, rejected)
}

// createSet creates a set, lists its members as document and incarnation, and
// rolls the creation back.
func (f *accessCatalog) createSet(ctx context.Context, tenant, owner string, documents []string) ([]string, error) {
	tx, err := f.c.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var set string
	err = tx.QueryRow(ctx, `SELECT result_set::text
FROM grant_catalog_create_document_set($1::uuid, $2::uuid, 60, NULL, $3::text[]::uuid[], 100000)`,
		tenant, owner, documents).Scan(&set)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT document_id::text || ' ' || incarnation::text
FROM grant_catalog_document_set_members WHERE set_id = $1::uuid ORDER BY 1`, set)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func requireSameAccessRows(ctx context.Context, t *testing.T, c *Client, relation, where string, args ...any) int {
	t.Helper()
	var live, missing, extra int
	require.NoError(t, c.Pool.QueryRow(ctx, fmt.Sprintf(`SELECT
  (SELECT count(*) FROM %[1]s WHERE %[2]s),
  (SELECT count(*) FROM (SELECT * FROM published_access.%[1]s WHERE %[2]s EXCEPT ALL SELECT * FROM %[1]s WHERE %[2]s) x),
  (SELECT count(*) FROM (SELECT * FROM %[1]s WHERE %[2]s EXCEPT ALL SELECT * FROM published_access.%[1]s WHERE %[2]s) x)`,
		relation, where), args...).Scan(&live, &missing, &extra))
	require.Zero(t, missing, "%s rows missing where %s", relation, where)
	require.Zero(t, extra, "%s rows added where %s", relation, where)
	return live
}

// explainedPlan is the part of a PostgreSQL EXPLAIN (ANALYZE, BUFFERS, FORMAT
// JSON) node that the plan-shape assertions read.
type explainedPlan struct {
	Node        string          `json:"Node Type"`
	GroupKey    []string        `json:"Group Key"`
	SortKey     []string        `json:"Sort Key"`
	SharedHit   int64           `json:"Shared Hit Blocks"`
	SharedRead  int64           `json:"Shared Read Blocks"`
	TempWritten int64           `json:"Temp Written Blocks"`
	Rows        float64         `json:"Actual Rows"`
	Plans       []explainedPlan `json:"Plans"`
}

func (p explainedPlan) walk(visit func(node explainedPlan, root bool), root bool) {
	visit(p, root)
	for _, child := range p.Plans {
		child.walk(visit, false)
	}
}

func explainAnalyzed(ctx context.Context, t *testing.T, c *Client, query string, args ...any) explainedPlan {
	t.Helper()
	var doc []byte
	require.NoError(t, c.Pool.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+query, args...).Scan(&doc))
	var plans []struct{ Plan explainedPlan }
	require.NoError(t, json.Unmarshal(doc, &plans))
	require.Len(t, plans, 1)
	// The plan is printed only when an assertion on it fails.
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("%s\nshared buffers %d", doc, plans[0].Plan.SharedHit+plans[0].Plan.SharedRead)
		}
	})
	return plans[0].Plan
}

// rowsRead returns the rows that run reads from ownership and documents in tx.
// The pg_stat_xact read counters are not reset when a transaction ends: they
// hold every read the backend made since it last flushed its statistics, which
// happens at most once a second and only between transactions. So the
// difference of two readings inside one transaction counts run's reads alone.
func rowsRead(ctx context.Context, t *testing.T, tx pgx.Tx, run func()) int64 {
	t.Helper()
	backendReads := func() int64 {
		var read int64
		require.NoError(t, tx.QueryRow(ctx, `SELECT COALESCE(sum(seq_tup_read + COALESCE(idx_tup_fetch, 0)), 0)
FROM pg_stat_xact_user_tables
WHERE relid IN ('grant_catalog_document_ownership'::regclass, 'documents'::regclass)`).Scan(&read))
		return read
	}
	before := backendReads()
	run()
	return backendReads() - before
}

// countRowsRead runs a query in its own transaction and returns its row count
// and the rows it read from ownership and documents.
func countRowsRead(ctx context.Context, t *testing.T, c *Client, query string, args ...any) (found int, read int64) {
	t.Helper()
	tx, err := c.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	read = rowsRead(ctx, t, tx, func() {
		rows, err := tx.Query(ctx, query, args...)
		require.NoError(t, err)
		for rows.Next() {
			found++
		}
		require.NoError(t, rows.Err())
	})
	return found, read
}

// TestGrantCatalogSetReadablePlanReadsOnlyMembers checks that a document-set
// query starts from the set's members, that set creation starts from the
// requested documents and that unrestricted reads neither sort nor group the
// documents a principal may read.
func TestGrantCatalogSetReadablePlanReadsOnlyMembers(t *testing.T) {
	parallelDatabaseTest(t)
	ctx := t.Context()
	c := migrationTestClient(t, startTestDatabase(t))
	require.NoError(t, c.RunMigrations(ctx))
	tenant, otherTenant := uuid.NewString(), uuid.NewString()
	owner, peer, outsider := uuid.NewString(), uuid.NewString(), uuid.NewString()
	single, large := uuid.NewString(), uuid.NewString()
	require.NoError(t, pgx.BeginFunc(ctx, c.Pool, func(tx pgx.Tx) error {
		for _, statement := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO grant_catalog_tenants (tenant_id) VALUES ($1), ($2)`, []any{tenant, otherTenant}},
			{`INSERT INTO grant_catalog_collections (tenant_id, collection) VALUES ($1, ''), ($2, '')`, []any{tenant, otherTenant}},
			{`INSERT INTO grant_catalog_principals (principal_id, tenant_id, issuer, subject, enabled)
VALUES ($1, $4, 'plan-fixture', 'owner', TRUE), ($2, $4, 'plan-fixture', 'peer', TRUE), ($3, $5, 'plan-fixture', 'outsider', TRUE)`,
				[]any{owner, peer, outsider, tenant, otherTenant}},
			{`CREATE TEMP TABLE plan_input ON COMMIT DROP AS
SELECT i AS ordinal, md5('document' || i)::uuid AS doc, md5('incarnation' || i)::uuid AS incarnation
FROM generate_series(0, 19999) i`, nil},
			{`INSERT INTO documents (id, incarnation, content, status, chunk_count, doc_type, collection)
SELECT doc, incarnation, 'plan fixture', 'completed', 1, 'guide', '' FROM plan_input`, nil},
			{`INSERT INTO grant_catalog_assigned_incarnations (document_id, incarnation) SELECT doc, incarnation FROM plan_input`, nil},
			{`INSERT INTO grant_catalog_document_ownership
(document_id, incarnation, tenant_id, principal_id, collection, source_version, ready)
SELECT i.doc, i.incarnation, CASE WHEN i.ordinal % 4 = 3 THEN $2::uuid ELSE $1::uuid END,
       CASE i.ordinal % 4 WHEN 3 THEN $5::uuid WHEN 2 THEN $4::uuid ELSE $3::uuid END, '', s.source_version, TRUE
FROM plan_input i JOIN grant_catalog_source_documents s ON s.document_id = i.doc AND s.incarnation = i.incarnation`,
				[]any{tenant, otherTenant, owner, peer, outsider}},
			{`UPDATE documents SET grant_catalog_assigned = TRUE WHERE id IN (SELECT doc FROM plan_input)`, nil},
			{`INSERT INTO grant_catalog_document_sets
(set_id, tenant_id, owner_principal_id, content_digest, member_count, created_at, expires_at)
VALUES ($1, $3, $4, sha256('single'), 1, now(), now() + INTERVAL '1 hour'),
       ($2, $3, $4, sha256('large'), 10000, now(), now() + INTERVAL '1 hour')`, []any{single, large, tenant, owner}},
			{`INSERT INTO grant_catalog_document_set_members (set_id, tenant_id, document_id, incarnation)
SELECT $1::uuid, $3::uuid, doc, incarnation FROM plan_input WHERE ordinal = 0
UNION ALL
SELECT $2::uuid, $3::uuid, doc, incarnation FROM plan_input WHERE ordinal % 4 IN (0, 1)`, []any{single, large, tenant}},
		} {
			if _, err := tx.Exec(ctx, statement.sql, statement.args...); err != nil {
				return err
			}
		}
		return nil
	}))
	_, err := c.Pool.Exec(ctx, `ANALYZE documents, grant_catalog_principals, grant_catalog_document_ownership,
grant_catalog_document_grants, grant_catalog_document_sets, grant_catalog_document_set_members`)
	require.NoError(t, err)

	noSortOrGrouping := func(t *testing.T, plan explainedPlan) {
		t.Helper()
		plan.walk(func(node explainedPlan, _ bool) {
			require.Zero(t, node.TempWritten, node.Node)
			require.False(t, node.Node == "Aggregate" && len(node.GroupKey) > 0, "grouped aggregate %v", node.GroupKey)
			require.False(t, node.Node == "Sort" && slices.ContainsFunc(node.SortKey, func(key string) bool {
				return strings.Contains(key, "document_id")
			}), "sort on %v", node.SortKey)
		}, true)
	}

	t.Run("single member set", func(t *testing.T) {
		const query = `SELECT count(*) FROM grant_catalog_document_set_readable
WHERE tenant_id = $1 AND principal_id = $2 AND set_id = $3`
		var count int
		require.NoError(t, c.Pool.QueryRow(ctx, query, tenant, owner, single).Scan(&count))
		require.Equal(t, 1, count)
		plan := explainAnalyzed(ctx, t, c, query, tenant, owner, single)
		require.LessOrEqual(t, plan.SharedHit+plan.SharedRead, int64(100))
		plan.walk(func(node explainedPlan, root bool) {
			require.NotEqual(t, "Sort", node.Node)
			require.True(t, root || node.Node != "Aggregate", "aggregate below the root count")
		}, true)
		noSortOrGrouping(t, plan)
	})

	t.Run("candidate lookup in a large set", func(t *testing.T) {
		rows, err := c.Pool.Query(ctx, `SELECT document_id::text FROM grant_catalog_document_set_members
WHERE set_id = $1 ORDER BY document_id LIMIT 50`, large)
		require.NoError(t, err)
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		require.Len(t, ids, 50)
		join, args, ok := authorizedJoin([]any{ids}, &domain.AuthorizedScope{
			TenantID: tenant, PrincipalID: owner, DocumentSet: &domain.DocumentSetRef{ID: large},
		}, 0)
		require.True(t, ok)
		plan := explainAnalyzed(ctx, t, c, `SELECT d.id FROM documents d`+join+`
WHERE d.id = ANY($1::text[]::uuid[]) AND d.status = 'completed'`, args...)
		require.InDelta(t, 50, plan.Rows, 0)
		require.LessOrEqual(t, plan.SharedHit+plan.SharedRead, int64(2000))
		noSortOrGrouping(t, plan)
	})

	// The member check runs inside the creation function, where EXPLAIN cannot
	// reach, so the transaction's own table statistics count the rows it read.
	t.Run("set creation", func(t *testing.T) {
		rows, err := c.Pool.Query(ctx, `SELECT document_id::text FROM grant_catalog_document_ownership
WHERE tenant_id = $1 AND principal_id = $2 ORDER BY document_id LIMIT 20`, tenant, owner)
		require.NoError(t, err)
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		require.Len(t, ids, 20)
		tx, err := c.Pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		read := rowsRead(ctx, t, tx, func() {
			var members int
			require.NoError(t, tx.QueryRow(ctx, `SELECT result_members
FROM grant_catalog_create_document_set($1::uuid, $2::uuid, 60, NULL, $3::text[]::uuid[], 100000)`, tenant, owner, ids).Scan(&members))
			require.Equal(t, 20, members)
		})
		// A few rows per member (ownership, document and the members' foreign
		// key); the owner alone may read 10,000 documents.
		require.LessOrEqual(t, read, int64(200))
	})

	// Reads made earlier by the same backend stay in its statistics until the
	// next flush; a full scan earlier in the same transaction stands in for
	// them deterministically and must not count toward a later statement.
	t.Run("reads are counted per statement", func(t *testing.T) {
		tx, err := c.Pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		scanned := rowsRead(ctx, t, tx, func() {
			var documents int
			require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM documents WHERE content = 'plan fixture'`).Scan(&documents))
			require.Equal(t, 20000, documents)
		})
		require.GreaterOrEqual(t, scanned, int64(20000))
		read := rowsRead(ctx, t, tx, func() {
			var found int
			require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM documents WHERE id = md5('document0')::uuid`).Scan(&found))
			require.Equal(t, 1, found)
		})
		require.LessOrEqual(t, read, int64(10))
	})

	// Search hits, previews and document allowlists name their documents. The
	// access relation must be read for those documents only: the owner alone
	// may read 10,000.
	t.Run("candidate documents", func(t *testing.T) {
		rows, err := c.Pool.Query(ctx, `SELECT document_id::text FROM grant_catalog_document_ownership
WHERE tenant_id = $1 AND principal_id IN ($2, $3) ORDER BY document_id LIMIT 200`, tenant, owner, peer)
		require.NoError(t, err)
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		require.Len(t, ids, 200)
		var readable int
		require.NoError(t, c.Pool.QueryRow(ctx, `SELECT count(*) FROM grant_catalog_document_ownership
WHERE document_id = ANY($1::uuid[]) AND principal_id = $2`, ids, owner).Scan(&readable))
		require.Positive(t, readable)
		require.Less(t, readable, len(ids))
		const hits = `FROM unnest($1::uuid[]) WITH ORDINALITY AS hit(doc_id, ord)
JOIN documents d ON d.id=hit.doc_id AND d.status='completed'`
		const listed = ` WHERE d.id = ANY($1::uuid[]) AND d.status = 'completed'`
		subject := &domain.Principal{TenantID: tenant, ID: owner}
		readableHits, readableArgs := readableJoin(subject, "", []any{ids}, 1)
		setHits, setArgs := readableJoin(subject, large, []any{ids}, 1)
		allowlist, allowlistArgs, ok := authorizedJoin([]any{ids}, &domain.AuthorizedScope{TenantID: tenant, PrincipalID: owner}, 1)
		require.True(t, ok)
		for _, tc := range []struct {
			name, query string
			args        []any
		}{
			{"hits", `SELECT d.id ` + hits + readableHits, readableArgs},
			{"listed documents", `SELECT d.id FROM documents d` + readableHits + listed, readableArgs},
			{"hits in a set", `SELECT d.id ` + hits + setHits, setArgs},
			{"document allowlist", `SELECT d.id FROM documents d` + allowlist + listed, allowlistArgs},
		} {
			t.Run(tc.name, func(t *testing.T) {
				found, read := countRowsRead(ctx, t, c, tc.query, tc.args...)
				require.Equal(t, readable, found)
				// A few rows per candidate.
				require.LessOrEqual(t, read, int64(10*len(ids)))
			})
		}
	})

	t.Run("readable documents", func(t *testing.T) {
		const query = `SELECT count(*) FROM grant_catalog_readable_documents WHERE tenant_id = $1 AND principal_id = $2`
		var count int
		require.NoError(t, c.Pool.QueryRow(ctx, query, tenant, owner).Scan(&count))
		require.Equal(t, 10000, count)
		noSortOrGrouping(t, explainAnalyzed(ctx, t, c, query, tenant, owner))
	})
}
