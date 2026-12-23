package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestDecodeGrantBatchNamesThePositionOfASyntaxError(t *testing.T) {
	const head = "{\n  \"batch_id\": \"10000000-0000-4000-8000-000000000001\",\n  \"expected_revision\": 0,\n"
	for _, tc := range []struct{ name, body, want string }{
		{"trailing comma in a list", head + "  \"tenants\": [\n    {\"tenant_id\": \"private\"},\n  ]\n}", "invalid grant batch JSON at line 6, column 3"},
		{"trailing comma in an object", "{\"batch_id\": \"private\",}", "invalid grant batch JSON at line 1, column 23"},
		{"characters before the error are counted, not bytes", "{\"añó\": private}", "invalid grant batch JSON at line 1, column 9"},
		{"incomplete input", head + "  \"tenants\": [", "invalid grant batch JSON at line 4, column 15: the input ends too early"},
		{"empty input", "", "invalid grant batch JSON at line 1, column 1: the input ends too early"},
		{"repeated field", "{\n\"private\":1,\n \"private\":2}", "invalid grant batch JSON at line 3, column 2: the field appears twice"},
		{"list instead of an object", "[\"private\"]", "invalid grant batch JSON: the batch must be one object"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeGrantBatch(strings.NewReader(tc.body))
			require.EqualError(t, err, tc.want)
		})
	}
}

func TestGrantImportRefusalNamesTheEntry(t *testing.T) {
	databaseURL := startTestDatabase(t)
	owner := migrationTestClient(t, databaseURL)
	ctx := t.Context()
	require.NoError(t, owner.RunMigrations(ctx))
	roles := newGrantRoles(t, databaseURL, "refusal_operator")
	grantExec(t, owner, roles.sql(`CREATE ROLE {refusal_operator};
		GRANT SELECT (revision) ON grant_catalog_policy_revision TO {refusal_operator};
		GRANT EXECUTE ON FUNCTION grant_catalog_source_snapshot(uuid), grant_catalog_import_batch(text, boolean) TO {refusal_operator}`))
	operator := grantRoleClient(t, databaseURL, roles.sql("SET SESSION AUTHORIZATION {refusal_operator}"))

	f := newGrantFixture()
	grantExec(t, owner, `INSERT INTO documents(id,content,collection) VALUES ($1,'same text',''),($2,'same text','')`, f.document, f.otherDocument)
	_, err := importTestBatch(ctx, operator, f.initialBatch(t, owner, false), false)
	require.NoError(t, err)

	incarnation := grantIncarnation(t, owner, f.document)
	grant := func(principal, incarnation string) grantEntry {
		return grantEntry{"tenant_id": f.tenant, "principal_id": principal, "document_id": f.document, "incarnation": incarnation, "can_read": true, "can_download": false}
	}
	permission := func(collection string) grantEntry {
		return grantEntry{"tenant_id": f.tenant, "principal_id": f.owner, "collection": collection, "can_create": true}
	}
	unknown := uuid.NewString()
	unassigned := uuid.NewString()
	grantExec(t, owner, `INSERT INTO documents(id,content,collection) VALUES ($1,'same text','')`, unassigned)
	newTenant, newPrincipal := uuid.NewString(), uuid.NewString()
	var manyPrincipals, manyGrants []grantEntry
	for range 240 {
		id := uuid.NewString()
		manyPrincipals = append(manyPrincipals, grantPrincipal(f.tenant, id, "bulk "+id, true))
		manyGrants = append(manyGrants, grant(id, incarnation))
	}
	manyGrants[179]["incarnation"] = unknown

	for _, tc := range []struct {
		name    string
		entries map[string][]grantEntry
		want    string
	}{
		{"grant with another incarnation", map[string][]grantEntry{"grants": {grant(f.reader, incarnation), grant(f.creator, unknown), grant(f.owner, incarnation)}}, "invalid or conflicting grants entry 2: "},
		{"subject of another principal", map[string][]grantEntry{"principals": {
			grantPrincipal(f.tenant, f.reader, "owner", true), grantPrincipal(f.tenant, uuid.NewString(), "new", true), grantPrincipal(f.tenant, unknown, "Owner", true),
		}}, "invalid or conflicting principals entry 3: "},
		{"tenant that does not exist", map[string][]grantEntry{"collections": {{"tenant_id": unknown, "collection": ""}}}, "invalid or conflicting collections entry 1: "},
		{"collection that does not exist", map[string][]grantEntry{"create_permissions": {permission(""), permission("absent")}}, "invalid or conflicting create_permissions entry 2: "},
		{"old source version", map[string][]grantEntry{"assignments": {
			grantAssignment(t, owner, f.tenant, f.owner, f.document),
			{"tenant_id": f.otherTenant, "principal_id": f.stranger, "collection": "", "document_id": f.otherDocument, "source_version": strings.Repeat("0", 64)},
		}}, "invalid or conflicting assignments entry 2: "},
		{"reserved identifier", map[string][]grantEntry{"reservations": {
			{"tenant_id": f.tenant, "principal_id": f.owner, "collection": "", "document_id": uuid.NewString()},
			{"tenant_id": f.tenant, "principal_id": f.owner, "collection": "", "document_id": f.document},
		}}, "invalid or conflicting reservations entry 2: "},
		{"wrong principal and a grant that depends on it", map[string][]grantEntry{
			"principals": {grantPrincipal(f.tenant, unknown, "Owner", true)}, "grants": {grant(unknown, incarnation)},
		}, "invalid or conflicting principals entry 1: "},
		{"entries that depend on a new tenant", map[string][]grantEntry{
			"tenants":     {{"tenant_id": newTenant}},
			"principals":  {grantPrincipal(newTenant, newPrincipal, "new tenant", true)},
			"collections": {{"tenant_id": newTenant, "collection": "new"}},
			"create_permissions": {
				{"tenant_id": newTenant, "principal_id": newPrincipal, "collection": "new", "can_create": true},
				{"tenant_id": newTenant, "principal_id": newPrincipal, "collection": "absent", "can_create": true},
			},
		}, "invalid or conflicting create_permissions entry 2: "},
		{"grant that depends on a new assignment", map[string][]grantEntry{
			"assignments": {grantAssignment(t, owner, f.tenant, f.owner, unassigned)},
			"grants": {
				{"tenant_id": f.tenant, "principal_id": f.reader, "document_id": unassigned, "incarnation": grantIncarnation(t, owner, unassigned), "can_read": true, "can_download": false},
				{"tenant_id": f.tenant, "principal_id": f.reader, "document_id": f.document, "incarnation": incarnation, "can_read": false, "can_download": true},
			},
		}, "invalid or conflicting grants entry 2: "},
		{"one subject for two new principals", map[string][]grantEntry{"principals": {
			grantPrincipal(f.tenant, uuid.NewString(), "twice", true), grantPrincipal(f.tenant, uuid.NewString(), "twice", true),
		}}, "duplicate batch target: principals entry 2 names the same document, or the same issuer and subject, as an earlier entry"},
		{"one document for an assignment and a reservation", map[string][]grantEntry{
			"assignments":  {grantAssignment(t, owner, f.tenant, f.owner, f.document)},
			"reservations": {{"tenant_id": f.tenant, "principal_id": f.owner, "collection": "", "document_id": f.document}},
		}, "duplicate batch target: reservations entry 1 names the same document"},
		{"entry in a long batch", map[string][]grantEntry{"principals": manyPrincipals, "grants": manyGrants}, "invalid or conflicting grants entry 180: "},
	} {
		for _, dryRun := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/dry_run_%t", tc.name, dryRun), func(t *testing.T) {
				batch := testGrantBatch(1)
				for group, entries := range tc.entries {
					batch[group] = entries
				}
				_, err := importTestBatch(t.Context(), operator, batch, dryRun)
				require.ErrorContains(t, err, "grant import: "+tc.want)
				raw, marshalErr := json.Marshal(batch)
				require.NoError(t, marshalErr)
				requireNoBatchValue(t, err.Error(), raw)
				assertGrantRevision(t, owner, 1)
				assertGrantCount(t, owner, "policy_audit", 1)
			})
		}
	}

	t.Run("stale revision", func(t *testing.T) {
		for _, dryRun := range []bool{true, false} {
			batch := testGrantBatch(0)
			batch["tenants"] = []grantEntry{{"tenant_id": uuid.NewString()}}
			_, err := importTestBatch(t.Context(), operator, batch, dryRun)
			require.ErrorContains(t, err, "grant import: stale revision: expected_revision is 0 and the current revision is 1")
			assertGrantRevision(t, owner, 1)
		}
	})

	t.Run("a login that cannot read the revision keeps the plain message", func(t *testing.T) {
		grantExec(t, owner, roles.sql(`REVOKE SELECT (revision) ON grant_catalog_policy_revision FROM {refusal_operator}`))
		batch := testGrantBatch(0)
		batch["tenants"] = []grantEntry{{"tenant_id": uuid.NewString()}}
		_, err := importTestBatch(t.Context(), operator, batch, false)
		require.EqualError(t, err, "grant import: stale revision")
	})
}

// requireNoBatchValue checks that a message repeats no identifier or label of the batch.
func requireNoBatchValue(t *testing.T, message string, raw []byte) {
	t.Helper()
	var batch map[string]any
	require.NoError(t, json.Unmarshal(raw, &batch))
	for group, body := range batch {
		entries, ok := body.([]any)
		if !ok {
			continue
		}
		for _, entry := range entries {
			for field, value := range entry.(map[string]any) {
				if text, isText := value.(string); isText && text != "" {
					require.NotContains(t, message, text, "%s %s", group, field)
				}
			}
		}
	}
}

func TestGrantCatalogRefusalNamesTheSchemaCommands(t *testing.T) {
	databaseURL := startTestDatabase(t)
	admin := migrationTestClient(t, databaseURL)
	ctx := t.Context()
	roles := newGrantRoles(t, databaseURL, "schema_catalog_owner", "schema_catalog_operator")
	grantExec(t, admin, roles.sql(`CREATE EXTENSION IF NOT EXISTS pgcrypto;
		CREATE ROLE {schema_catalog_owner}; CREATE ROLE {schema_catalog_operator};
		GRANT USAGE, CREATE ON SCHEMA public TO {schema_catalog_owner};
		GRANT USAGE ON SCHEMA public TO {schema_catalog_operator}`))
	owner := grantRoleClient(t, databaseURL, roles.sql("SET SESSION AUTHORIZATION {schema_catalog_owner}"))
	require.NoError(t, owner.RunMigrations(ctx))
	grantExec(t, owner, roles.sql(`GRANT EXECUTE ON FUNCTION grant_catalog_import_batch(text, boolean), grant_catalog_activate_grants(boolean) TO {schema_catalog_operator}`))
	operator := grantRoleClient(t, databaseURL, roles.sql("SET SESSION AUTHORIZATION {schema_catalog_operator}"))
	batch := testGrantBatch(0)
	batch["tenants"] = []grantEntry{{"tenant_id": uuid.NewString()}}

	refused := func(want string) {
		t.Helper()
		for _, dryRun := range []bool{true, false} {
			_, err := importTestBatch(ctx, operator, batch, dryRun)
			require.EqualError(t, err, "grant import: "+want)
			_, err = operator.ActivateGrants(ctx, dryRun)
			require.EqualError(t, err, "grants activation: "+want)
		}
	}
	const rule = "catalog schema must restrict CREATE to its owner: "
	refused(rule + roles.sql(`as a database administrator run ALTER SCHEMA public OWNER TO {schema_catalog_owner}`))

	grantExec(t, admin, roles.sql(`GRANT CREATE ON SCHEMA public TO PUBLIC, {schema_catalog_operator}`))
	refused(rule + roles.sql(`as a database administrator run REVOKE CREATE ON SCHEMA public FROM PUBLIC, {schema_catalog_operator}; ALTER SCHEMA public OWNER TO {schema_catalog_owner}`))

	grantExec(t, admin, roles.sql(`ALTER SCHEMA public OWNER TO {schema_catalog_owner}`))
	refused(rule + roles.sql(`as the schema owner run REVOKE CREATE ON SCHEMA public FROM PUBLIC, {schema_catalog_operator}`))

	grantExec(t, owner, roles.sql(`REVOKE CREATE ON SCHEMA public FROM PUBLIC, {schema_catalog_operator}`))
	_, err := importTestBatch(context.WithoutCancel(ctx), operator, batch, true)
	require.NoError(t, err)
}
