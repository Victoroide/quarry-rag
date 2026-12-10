package postgres

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

const activeBindingMessage = "active vector binding cannot change in place"

func requireActiveBindingRefusal(t *testing.T, err error) {
	t.Helper()
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "55000", pgErr.Code)
	require.Equal(t, "active_vector_binding_guard", pgErr.ConstraintName)
	require.Equal(t, activeBindingMessage, pgErr.Message)
}

// activeBindingFixture holds the metadata owner and a login with the documented
// vector reindex grants on the registry and the singleton.
type activeBindingFixture struct {
	dsn            string
	owner, reindex *Client
}

func newActiveBindingFixture(t *testing.T) activeBindingFixture {
	t.Helper()
	dsn := startTestDatabase(t)
	owner := migrationTestClient(t, dsn)
	require.NoError(t, owner.RunMigrations(t.Context()))
	roles := newGrantRoles(t, dsn, "reindex")
	grantExec(t, owner, roles.sql(`CREATE ROLE {reindex};
		GRANT SELECT, INSERT, UPDATE ON vector_generations TO {reindex};
		GRANT SELECT, UPDATE ON vector_state TO {reindex}`))
	return activeBindingFixture{dsn: dsn, owner: owner, reindex: grantRoleClient(t, dsn, roles.sql(`SET ROLE {reindex}`))}
}

type bindingRoute struct{ name, store, target, host string }

func (r bindingRoute) other() bindingRoute {
	if r.store == "pinecone" {
		return bindingRoute{name: r.name, store: "postgres", target: "chunk_vectors_alt"}
	}
	return bindingRoute{name: r.name, store: "pinecone", target: "alt-index", host: "alt-host"}
}

const insertRegistryRow = `INSERT INTO vector_generations
	(name, store, target, host, profile, profile_hash, profile_origin, state, ever_active)
	VALUES ($1, $2, $3, $4, '{}', 'test', 'recorded', $5, $5 = 'active')`

// bindActiveRoute registers the route and makes it the active generation. The
// legacy name resolves directly, and any other name is activated by the
// singleton update that activation performs.
func bindActiveRoute(ctx context.Context, t *testing.T, c *Client, route bindingRoute, state string) {
	t.Helper()
	grantExecContext(ctx, t, c, insertRegistryRow, route.name, route.store, route.target, route.host, state)
	if route.name != LegacyGeneration {
		grantExecContext(ctx, t, c, updateCutoverGeneration, route.name)
	}
}

var bindingJournals = []string{"none", "writing", "active", "retired", "cleanup"}

func seedBindingJournal(ctx context.Context, t *testing.T, c *Client, journal string) {
	t.Helper()
	switch journal {
	case "none":
	case "writing":
		seedLegacyBindingManifest(ctx, t, c, "", "writing", "")
	case "active":
		seedLegacyBindingManifest(ctx, t, c, "north", "active", "")
	case "retired":
		seedLegacyBindingManifest(ctx, t, c, "south", "retired", "")
	case "cleanup":
		seedLegacyBindingManifest(ctx, t, c, "north", "retired", "pending")
	default:
		t.Fatalf("unknown journal %q", journal)
	}
}

func TestActiveBindingRejectsRegistryShadowAndRewrite(t *testing.T) {
	parallelDatabaseTest(t)

	t.Run("registry row shadows a recorded physical binding", func(t *testing.T) {
		parallelDatabaseTest(t)
		for _, physical := range []bindingRoute{
			{name: LegacyGeneration, store: "pinecone", target: "source", host: "source-host"},
			{name: LegacyGeneration, store: "postgres", target: "chunk_vectors"},
		} {
			journals := bindingJournals
			if physical.store == "postgres" {
				// A PostgreSQL route cannot journal hosted work.
				journals = []string{"none"}
			}
			for _, journal := range journals {
				t.Run(physical.store+" with "+journal+" journal", func(t *testing.T) {
					parallelDatabaseTest(t)
					f := newActiveBindingFixture(t)
					ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
					defer cancel()
					seedBindingJournal(ctx, t, f.owner, journal)
					grantExecContext(ctx, t, f.owner, `SELECT vector_bind_legacy($1, $2, $3)`, physical.store, physical.target, physical.host)
					shadow := physical.other()
					// An inactive generation may take any route until it is renamed.
					renamed := shadow
					renamed.target += "_r"
					if renamed.host != "" {
						renamed.host += "-r"
					}
					grantExecContext(ctx, t, f.owner, insertRegistryRow, "shadow", renamed.store, renamed.target, renamed.host, "staging")
					insert := func(state, conflict string) string {
						return fmt.Sprintf(`INSERT INTO vector_generations
							(name, store, target, host, profile, profile_hash, profile_origin, state)
							VALUES ('legacy', '%s', '%s', '%s', '{}', 'test', 'recorded', '%s') %s`,
							shadow.store, shadow.target, shadow.host, state, conflict)
					}
					statements := map[string]string{
						"default":            insert("staging", ""),
						"verified":           insert("verified", ""),
						"active":             insert("active", ""),
						"retired":            insert("retired", ""),
						"conflict on name":   insert("active", `ON CONFLICT (name) DO NOTHING`),
						"conflict on target": insert("active", `ON CONFLICT (store, target) DO NOTHING`),
						"upsert on name":     insert("active", `ON CONFLICT (name) DO UPDATE SET store = EXCLUDED.store, target = EXCLUDED.target, host = EXCLUDED.host`),
						"rename":             `UPDATE vector_generations SET name = 'legacy' WHERE name = 'shadow'`,
						"merge insert": fmt.Sprintf(`MERGE INTO vector_generations AS t USING (SELECT 'legacy' AS name) AS s ON t.name = s.name
							WHEN NOT MATCHED THEN INSERT (name, store, target, host, profile, profile_hash, profile_origin, state)
							VALUES (s.name, '%s', '%s', '%s', '{}', 'test', 'recorded', 'active')`, shadow.store, shadow.target, shadow.host),
					}
					before := vectorBindingSnapshot(ctx, t, f.owner.Pool)
					for name, statement := range statements {
						_, err := f.reindex.Pool.Exec(ctx, statement)
						requireActiveBindingRefusal(t, err)
						require.Equal(t, before, vectorBindingSnapshot(ctx, t, f.owner.Pool), name)
					}
				})
			}
		}
	})

	t.Run("registered active route cannot be rewritten", func(t *testing.T) {
		parallelDatabaseTest(t)
		type variant struct {
			route          bindingRoute
			state, journal string
		}
		var variants []variant
		for _, route := range []bindingRoute{
			{name: LegacyGeneration, store: "pinecone", target: "source", host: "source-host"},
			{name: "g2", store: "pinecone", target: "g2-index", host: "g2-host"},
		} {
			for _, journal := range bindingJournals {
				variants = append(variants, variant{route: route, state: "active", journal: journal})
			}
			// The guard does not depend on the row's mutable state.
			for _, state := range []string{"staging", "verified", "retired"} {
				variants = append(variants, variant{route: route, state: state, journal: "writing"})
			}
		}
		for _, state := range []string{"active", "staging"} {
			variants = append(variants,
				variant{route: bindingRoute{name: LegacyGeneration, store: "postgres", target: "chunk_vectors"}, state: state, journal: "none"},
				variant{route: bindingRoute{name: "g2", store: "postgres", target: "chunk_vectors_g2"}, state: state, journal: "none"})
		}
		for _, v := range variants {
			t.Run(fmt.Sprintf("%s %s %s with %s journal", v.route.name, v.route.store, v.state, v.journal), func(t *testing.T) {
				parallelDatabaseTest(t)
				f := newActiveBindingFixture(t)
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				bindActiveRoute(ctx, t, f.owner, v.route, v.state)
				grantExecContext(ctx, t, f.owner, insertRegistryRow, "spare", "postgres", "chunk_vectors_spare", "", "staging")
				seedBindingJournal(ctx, t, f.owner, v.journal)
				other := v.route.other()
				type statement struct {
					name, sql string
					owner     bool
				}
				statements := []statement{
					{name: "switch store", sql: fmt.Sprintf(`UPDATE vector_generations SET store = '%s', target = '%s', host = '%s' WHERE name = '%s'`,
						other.store, other.target, other.host, v.route.name)},
					{name: "target only", sql: fmt.Sprintf(`UPDATE vector_generations SET target = target || '_x' WHERE name = '%s'`, v.route.name)},
					{name: "rename", sql: fmt.Sprintf(`UPDATE vector_generations SET name = 'renamed' WHERE name = '%s'`, v.route.name)},
					{name: "upsert", sql: fmt.Sprintf(`INSERT INTO vector_generations
						(name, store, target, host, profile, profile_hash, profile_origin)
						VALUES ('%s', '%s', '%s', '%s', '{}', 'test', 'recorded')
						ON CONFLICT (name) DO UPDATE SET store = EXCLUDED.store, target = EXCLUDED.target, host = EXCLUDED.host`,
						v.route.name, other.store, other.target, other.host)},
					{name: "bulk update", sql: `UPDATE vector_generations SET target = target || '_bulk'`},
					{name: "merge update", sql: fmt.Sprintf(`MERGE INTO vector_generations AS t USING (SELECT '%s' AS name) AS s ON t.name = s.name
						WHEN MATCHED THEN UPDATE SET store = '%s', target = '%s', host = '%s'`,
						v.route.name, other.store, other.target, other.host)},
					{name: "merge delete", sql: fmt.Sprintf(`MERGE INTO vector_generations AS t USING (SELECT '%s' AS name) AS s ON t.name = s.name
						WHEN MATCHED THEN DELETE`, v.route.name), owner: true},
					{name: "owner delete", sql: fmt.Sprintf(`DELETE FROM vector_generations WHERE name = '%s'`, v.route.name), owner: true},
					{name: "owner bulk delete", sql: `DELETE FROM vector_generations`, owner: true},
				}
				if v.route.store == "pinecone" {
					statements = append(statements, statement{name: "host only",
						sql: fmt.Sprintf(`UPDATE vector_generations SET host = 'other-host' WHERE name = '%s'`, v.route.name)})
				}
				before := vectorBindingSnapshot(ctx, t, f.owner.Pool)
				var routeBefore [3]string
				require.NoError(t, f.owner.Pool.QueryRow(ctx, `SELECT store, target, host FROM vector_writer_state()`).
					Scan(&routeBefore[0], &routeBefore[1], &routeBefore[2]))
				for _, tc := range statements {
					client := f.reindex
					if tc.owner {
						client = f.owner
					}
					_, err := client.Pool.Exec(ctx, tc.sql)
					requireActiveBindingRefusal(t, err)
					require.Equal(t, before, vectorBindingSnapshot(ctx, t, f.owner.Pool), tc.name)
				}
				var routeAfter [3]string
				require.NoError(t, f.owner.Pool.QueryRow(ctx, `SELECT store, target, host FROM vector_writer_state()`).
					Scan(&routeAfter[0], &routeAfter[1], &routeAfter[2]))
				require.Equal(t, routeBefore, routeAfter)
			})
		}
	})

	t.Run("a physical binding takes precedence over an unrelated inactive row", func(t *testing.T) {
		parallelDatabaseTest(t)
		f := newActiveBindingFixture(t)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		grantExecContext(ctx, t, f.owner, `SELECT vector_bind_legacy('pinecone', 'source', 'source-host')`)
		// The shadow of an inactive generation is allowed. Only the active name is a route.
		_, err := f.reindex.Pool.Exec(ctx, insertRegistryRow, "g2", "postgres", "chunk_vectors_g2", "", "staging")
		require.NoError(t, err)
		_, err = f.reindex.Pool.Exec(ctx, `UPDATE vector_generations SET target = 'chunk_vectors_g3' WHERE name = 'g2'`)
		require.NoError(t, err)
		var store string
		require.NoError(t, f.owner.Pool.QueryRow(ctx, `SELECT store FROM vector_writer_state()`).Scan(&store))
		require.Equal(t, "pinecone", store)
	})

	t.Run("an unrelated rename and delete keep working", func(t *testing.T) {
		parallelDatabaseTest(t)
		f := newActiveBindingFixture(t)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		grantExecContext(ctx, t, f.owner, `SELECT vector_bind_legacy('pinecone', 'source', 'source-host')`)
		route := effectiveBindingRoute(ctx, t, f.owner)
		base := vectorBindingSnapshot(ctx, t, f.owner.Pool)
		grantExecContext(ctx, t, f.owner, insertRegistryRow, "g2", "postgres", "chunk_vectors_g2", "", "staging")
		registered := vectorBindingSnapshot(ctx, t, f.owner.Pool)
		_, err := f.reindex.Pool.Exec(ctx, `UPDATE vector_generations SET name = 'g5' WHERE name = 'g2'`)
		require.NoError(t, err)
		require.Equal(t, route, effectiveBindingRoute(ctx, t, f.owner))
		// The registry snapshot lists the row by name, so only the rename itself
		// may differ from the registered state.
		require.Equal(t, strings.ReplaceAll(registered, `"name": "g2"`, `"name": "g5"`),
			vectorBindingSnapshot(ctx, t, f.owner.Pool), "an inactive rename leaves the active binding alone")
		_, err = f.owner.Pool.Exec(ctx, `DELETE FROM vector_generations WHERE name = 'g5'`)
		require.NoError(t, err)
		require.Equal(t, route, effectiveBindingRoute(ctx, t, f.owner))
		require.Equal(t, base, vectorBindingSnapshot(ctx, t, f.owner.Pool), "an inactive delete restores the bound state")
	})
}

func TestActiveBindingLegacyPhysicalAndAttestationRetries(t *testing.T) {
	parallelDatabaseTest(t)

	t.Run("a recorded physical tuple is immutable", func(t *testing.T) {
		parallelDatabaseTest(t)
		for _, physical := range []bindingRoute{
			{store: "pinecone", target: "source", host: "source-host"},
			{store: "postgres", target: "chunk_vectors"},
		} {
			t.Run(physical.store, func(t *testing.T) {
				parallelDatabaseTest(t)
				f := newActiveBindingFixture(t)
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				grantExecContext(ctx, t, f.owner, insertRegistryRow, "g2", "pinecone", "g2-index", "g2-host", "staging")
				grantExecContext(ctx, t, f.owner, `SELECT vector_bind_legacy($1, $2, $3)`, physical.store, physical.target, physical.host)
				other := physical.other()
				before := vectorBindingSnapshot(ctx, t, f.owner.Pool)
				for name, statement := range map[string]string{
					"rewrite store": fmt.Sprintf(`UPDATE vector_state SET legacy_store = '%s', legacy_target = '%s', legacy_host = '%s'`,
						other.store, other.target, other.host),
					"target only":  `UPDATE vector_state SET legacy_target = legacy_target || '_x'`,
					"clear":        `UPDATE vector_state SET legacy_store = NULL, legacy_target = NULL, legacy_host = ''`,
					"mixed switch": `UPDATE vector_state SET active_generation = 'g2', legacy_target = legacy_target || '_x'`,
					"mixed clear":  `UPDATE vector_state SET active_generation = 'g2', legacy_store = NULL, legacy_target = NULL, legacy_host = ''`,
				} {
					_, err := f.reindex.Pool.Exec(ctx, statement)
					requireActiveBindingRefusal(t, err)
					require.Equal(t, before, vectorBindingSnapshot(ctx, t, f.owner.Pool), name)
				}
				if physical.store == "pinecone" {
					_, err := f.reindex.Pool.Exec(ctx, `UPDATE vector_state SET legacy_host = 'other-host'`)
					requireActiveBindingRefusal(t, err)
					require.Equal(t, before, vectorBindingSnapshot(ctx, t, f.owner.Pool))
				}
				// Same values and unrelated state changes remain valid.
				for _, statement := range []string{
					`UPDATE vector_state SET legacy_store = legacy_store, legacy_target = legacy_target, legacy_host = legacy_host`,
					`UPDATE vector_state SET active_generation = active_generation`,
					`UPDATE vector_state SET frozen = frozen`,
				} {
					_, err := f.reindex.Pool.Exec(ctx, statement)
					require.NoError(t, err, statement)
				}
				require.Equal(t, before, vectorBindingSnapshot(ctx, t, f.owner.Pool))
			})
		}

		t.Run("an unbound tuple cannot be set while another generation is active", func(t *testing.T) {
			parallelDatabaseTest(t)
			f := newActiveBindingFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			bindActiveRoute(ctx, t, f.owner, bindingRoute{name: "g2", store: "pinecone", target: "g2-index", host: "g2-host"}, "active")
			before := vectorBindingSnapshot(ctx, t, f.owner.Pool)
			_, err := f.reindex.Pool.Exec(ctx, `UPDATE vector_state SET legacy_store = 'pinecone', legacy_target = 'source', legacy_host = 'source-host'`)
			requireActiveBindingRefusal(t, err)
			_, err = f.owner.Pool.Exec(ctx, `SELECT vector_bind_legacy('pinecone', 'source', 'source-host')`)
			require.NoError(t, err, "the binder only binds while legacy is active")
			require.Equal(t, before, vectorBindingSnapshot(ctx, t, f.owner.Pool))
		})
	})

	t.Run("a physical tuple must match an existing registry row", func(t *testing.T) {
		parallelDatabaseTest(t)
		f := newActiveBindingFixture(t)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		grantExecContext(ctx, t, f.owner, insertRegistryRow, LegacyGeneration, "pinecone", "source", "source-host", "active")
		before := vectorBindingSnapshot(ctx, t, f.owner.Pool)
		for name, statement := range map[string]string{
			"other store":  `UPDATE vector_state SET legacy_store = 'postgres', legacy_target = 'chunk_vectors', legacy_host = ''`,
			"other target": `UPDATE vector_state SET legacy_store = 'pinecone', legacy_target = 'other', legacy_host = 'source-host'`,
			"other host":   `UPDATE vector_state SET legacy_store = 'pinecone', legacy_target = 'source', legacy_host = 'other-host'`,
			"binder store": `SELECT vector_bind_legacy('postgres', 'chunk_vectors', '')`,
			"binder host":  `SELECT vector_bind_legacy('pinecone', 'source', 'other-host')`,
		} {
			_, err := f.owner.Pool.Exec(ctx, statement)
			requireActiveBindingRefusal(t, err)
			require.Equal(t, before, vectorBindingSnapshot(ctx, t, f.owner.Pool), name)
		}
		grantExecContext(ctx, t, f.owner, `SELECT vector_bind_legacy('pinecone', 'source', 'source-host')`)
		state, err := f.owner.VectorState(ctx)
		require.NoError(t, err)
		require.Equal(t, "pinecone", state.LegacyStore)
		require.Equal(t, "source-host", state.LegacyHost)
		grantExecContext(ctx, t, f.owner, `SELECT vector_bind_legacy('pinecone', 'source', 'source-host')`)
	})

	t.Run("first Pinecone binding and attestation with outstanding hosted work", func(t *testing.T) {
		parallelDatabaseTest(t)
		for _, order := range []string{"bind then attest", "attest then bind"} {
			t.Run(order, func(t *testing.T) {
				parallelDatabaseTest(t)
				c := jobsDatabase(t)
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				seedBindingJournal(ctx, t, c, "writing")
				journal := legacyBindingJournal(ctx, t, c)
				legacy := Generation{Name: LegacyGeneration, Store: "pinecone", Target: "source", Host: "source-host",
					Profile: generationProfile(), Origin: OriginAttested}
				bind := func() {
					require.NoError(t, c.PinVectorGeneration(ctx, LegacyGeneration, "pinecone", "source", "source-host", legacy.Profile))
				}
				attest := func() {
					_, err := c.RegisterGeneration(ctx, legacy)
					require.NoError(t, err)
				}
				if order == "bind then attest" {
					bind()
					attest()
				} else {
					attest()
					bind()
				}
				// Retries and exact no-ops keep the route and the journal.
				bind()
				attest()
				for _, statement := range []string{
					`UPDATE vector_state SET legacy_store = legacy_store, legacy_target = legacy_target, legacy_host = legacy_host`,
					`UPDATE vector_generations SET name = name, store = store, target = target, host = host`,
					`INSERT INTO vector_generations (name, store, target, host, profile, profile_hash, profile_origin)
						VALUES ('legacy', 'pinecone', 'source', 'source-host', '{}', 'other', 'recorded') ON CONFLICT (name) DO NOTHING`,
					`INSERT INTO vector_generations (name, store, target, host, profile, profile_hash, profile_origin)
						VALUES ('legacy', 'postgres', 'chunk_vectors', '', '{}', 'other', 'recorded') ON CONFLICT (name) DO NOTHING`,
				} {
					grantExecContext(ctx, t, c, statement)
				}
				state, err := c.VectorState(ctx)
				require.NoError(t, err)
				require.Equal(t, "pinecone", state.LegacyStore)
				require.Equal(t, "source", state.LegacyTarget)
				got, err := c.Generation(ctx, LegacyGeneration)
				require.NoError(t, err)
				require.Equal(t, "pinecone", got.Store)
				require.Equal(t, journal, legacyBindingJournal(ctx, t, c))
				require.NoError(t, insertBindingManifest(ctx, c.Pool), "hosted writers continue on the unchanged route")
			})
		}
	})

	t.Run("PostgreSQL binding and attestation retries", func(t *testing.T) {
		parallelDatabaseTest(t)
		for _, order := range []string{"bind then attest", "attest then bind"} {
			t.Run(order, func(t *testing.T) {
				parallelDatabaseTest(t)
				c := jobsDatabase(t)
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				legacy := Generation{Name: LegacyGeneration, Store: "postgres", Target: "chunk_vectors", Profile: generationProfile(), Origin: OriginAttested}
				bind := func() {
					require.NoError(t, c.PinVectorGeneration(ctx, LegacyGeneration, "postgres", "chunk_vectors", "", legacy.Profile))
				}
				attest := func() {
					_, err := c.RegisterGeneration(ctx, legacy)
					require.NoError(t, err)
				}
				if order == "bind then attest" {
					bind()
					attest()
				} else {
					attest()
					bind()
				}
				bind()
				attest()
				before := vectorBindingSnapshot(ctx, t, c.Pool)
				for _, statement := range []string{
					`UPDATE vector_state SET legacy_store = legacy_store`,
					`UPDATE vector_generations SET store = store, target = target`,
					insertLegacyPostgres + ` ON CONFLICT (name) DO NOTHING`,
					upsertLegacyPostgres,
				} {
					grantExecContext(ctx, t, c, statement)
				}
				require.Equal(t, before, vectorBindingSnapshot(ctx, t, c.Pool))
				// Switching the same route to Pinecone is a rewrite, not a retry.
				_, err := c.Pool.Exec(ctx, `UPDATE vector_generations SET store = 'pinecone', target = 'source', host = 'source-host' WHERE name = 'legacy'`)
				requireActiveBindingRefusal(t, err)
			})
		}
	})

	t.Run("concurrent duplicate registrations with conflicting ignored values", func(t *testing.T) {
		parallelDatabaseTest(t)
		c := jobsDatabase(t)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		grantExecContext(ctx, t, c, `SELECT vector_bind_legacy('pinecone', 'source', 'source-host')`)
		holder, err := c.Pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = holder.Rollback(context.WithoutCancel(ctx)) }()
		waiter, err := c.Pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = waiter.Rollback(context.WithoutCancel(ctx)) }()
		holderPID, waiterPID := holder.Conn().PgConn().PID(), waiter.Conn().PgConn().PID()
		_, err = holder.Exec(ctx, registerLegacyPinecone+` ON CONFLICT (name) DO NOTHING`)
		require.NoError(t, err)
		waitCtx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			defer close(done)
			// Neither the store nor the target matches the first transaction's row.
			_, execErr := waiter.Exec(waitCtx, insertLegacyPostgres+` ON CONFLICT (name) DO NOTHING`)
			done <- execErr
		}()
		defer func() {
			stop()
			for range done {
			}
		}()
		waitForLegacyBindingLock(ctx, t, c, holderPID, waiterPID)
		require.NoError(t, holder.Commit(ctx))
		select {
		case err = <-done:
			require.NoError(t, err)
		case <-ctx.Done():
			t.Fatal("duplicate registration did not return")
		}
		require.NoError(t, waiter.Commit(ctx))
		requireBindingLocksReleased(ctx, t, c, holderPID, waiterPID)
		got, err := c.Generation(ctx, LegacyGeneration)
		require.NoError(t, err)
		require.Equal(t, "pinecone", got.Store)
		require.Equal(t, "source", got.Target)
	})

	t.Run("staging and ordinary activation still work", func(t *testing.T) {
		parallelDatabaseTest(t)
		c := jobsDatabase(t)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		legacy := Generation{Name: LegacyGeneration, Store: "pinecone", Target: "source", Host: "source-host",
			Profile: generationProfile(), Origin: OriginAttested}
		require.NoError(t, c.PinVectorGeneration(ctx, LegacyGeneration, "pinecone", "source", "source-host", legacy.Profile))
		_, err := c.RegisterGeneration(ctx, legacy)
		require.NoError(t, err)
		verifiedGeneration(t, c, "g2", "digest")
		require.NoError(t, c.ActivateGeneration(ctx, "g2", "digest", 0))
		state, err := c.VectorState(ctx)
		require.NoError(t, err)
		require.Equal(t, "g2", state.Active)
		// Generation-based rollback returns to the unchanged legacy route.
		grantExecContext(ctx, t, c, updateCutoverGeneration, LegacyGeneration)
		var store, target string
		require.NoError(t, c.Pool.QueryRow(ctx, `SELECT store, target FROM vector_writer_state()`).Scan(&store, &target))
		require.Equal(t, "pinecone", store)
		require.Equal(t, "source", target)
	})

	t.Run("cleanup reservation guards still refuse route edits", func(t *testing.T) {
		parallelDatabaseTest(t)
		f := newActiveBindingFixture(t)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		grantExecContext(ctx, t, f.owner, `SELECT vector_bind_legacy('pinecone', 'source', 'source-host')`)
		grantExecContext(ctx, t, f.owner, insertRegistryRow, LegacyGeneration, "pinecone", "source", "source-host", "active")
		grantExecContext(ctx, t, f.owner, insertRegistryRow, "other", "pinecone", "other-index", "other-host", "staging")
		grantExecContext(ctx, t, f.owner, `UPDATE vector_state SET frozen = TRUE, frozen_at = clock_timestamp(),
			freeze_generation = active_generation, active_cleanup_ids = ARRAY['vector'],
			active_cleanup_reservation = gen_random_uuid(), active_cleanup_sender = gen_random_uuid()`)
		before := vectorBindingSnapshot(ctx, t, f.owner.Pool)
		_, err := f.owner.Pool.Exec(ctx, `UPDATE vector_generations SET host = 'other-host' WHERE name = 'legacy'`)
		require.ErrorContains(t, err, "pending active vector cleanup")
		_, err = f.owner.Pool.Exec(ctx, `UPDATE vector_state SET active_generation = 'other'`)
		require.ErrorContains(t, err, "pending active vector cleanup")
		require.Equal(t, before, vectorBindingSnapshot(ctx, t, f.owner.Pool))
	})
}

func TestActiveBindingFirstPostgresStillRequiresEmptyJournal(t *testing.T) {
	parallelDatabaseTest(t)
	const clearJournal = `DELETE FROM hosted_vector_cleanups; DELETE FROM hosted_vector_manifests`
	for _, route := range []struct {
		name, setup, statement string
		reindex                bool
	}{
		{name: "binder", statement: bindLegacyPostgres},
		{name: "registration", statement: insertLegacyPostgres, reindex: true},
		{name: "registered upsert", statement: upsertLegacyPostgres, reindex: true},
		{name: "rename", reindex: true, setup: `INSERT INTO vector_generations
			(name, store, target, profile, profile_hash, profile_origin)
			VALUES ('g2', 'postgres', 'chunk_vectors', '{}', 'test', 'recorded')`,
			statement: `UPDATE vector_generations SET name = 'legacy' WHERE name = 'g2'`},
	} {
		t.Run(route.name, func(t *testing.T) {
			parallelDatabaseTest(t)
			for _, class := range []struct{ name, journal string }{
				{name: "writing", journal: "writing"},
				{name: "active", journal: "active"},
				{name: "retired", journal: "retired"},
				{name: "pending cleanup", journal: "cleanup"},
				{name: "empty", journal: "none"},
			} {
				t.Run(class.name, func(t *testing.T) {
					parallelDatabaseTest(t)
					f := newActiveBindingFixture(t)
					ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
					defer cancel()
					if route.setup != "" {
						grantExecContext(ctx, t, f.owner, route.setup)
					}
					seedBindingJournal(ctx, t, f.owner, class.journal)
					client := f.owner
					if route.reindex {
						client = f.reindex
					}
					before := vectorBindingSnapshot(ctx, t, f.owner.Pool)
					if class.journal != "none" {
						_, err := client.Pool.Exec(ctx, route.statement)
						requireLegacyBindRefusal(t, err)
						require.Equal(t, before, vectorBindingSnapshot(ctx, t, f.owner.Pool))
						grantExecContext(ctx, t, f.owner, clearJournal)
					}
					for _, level := range []pgx.TxIsoLevel{pgx.RepeatableRead, pgx.Serializable} {
						tx, err := client.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: level})
						require.NoError(t, err)
						_, err = tx.Exec(ctx, route.statement)
						requireCutoverRefusal(t, err)
						require.ErrorContains(t, err, "first PostgreSQL legacy binding requires READ COMMITTED")
						require.NoError(t, tx.Rollback(ctx))
					}
					_, err := client.Pool.Exec(ctx, route.statement)
					require.NoError(t, err)
					var store string
					require.NoError(t, f.owner.Pool.QueryRow(ctx, `SELECT store FROM vector_writer_state()`).Scan(&store))
					require.Equal(t, "postgres", store)
					requireLegacyBindingSQLState(t, insertBindingManifest(ctx, f.owner.Pool), "55000")
				})
			}
		})
	}

	t.Run("an unrelated corpus journal never blocks or drains", func(t *testing.T) {
		parallelDatabaseTest(t)
		dsn := startTestDatabase(t)
		admin := migrationTestClient(t, dsn)
		grantExec(t, admin, `CREATE SCHEMA "Corpus North"; CREATE SCHEMA "Corpus South"`)
		corpus := func(schema string) *Client {
			c, err := NewClient(t.Context(), dsn, func(cfg *pgxpool.Config) {
				cfg.ConnConfig.RuntimeParams["search_path"] = schema
			})
			require.NoError(t, err)
			t.Cleanup(c.Pool.Close)
			require.NoError(t, c.RunMigrations(t.Context()))
			return c
		}
		north, south := corpus(`"Corpus North"`), corpus(`"Corpus South"`)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		seedBindingJournal(ctx, t, north, "writing")
		northBefore := vectorBindingSnapshot(ctx, t, north.Pool)
		_, err := north.Pool.Exec(ctx, bindLegacyPostgres)
		requireLegacyBindRefusal(t, err)

		grantExecContext(ctx, t, south, bindLegacyPostgres)
		require.Equal(t, northBefore, vectorBindingSnapshot(ctx, t, north.Pool))
		southState, err := south.VectorState(ctx)
		require.NoError(t, err)
		require.Equal(t, "postgres", southState.LegacyStore)
		northState, err := north.VectorState(ctx)
		require.NoError(t, err)
		require.Empty(t, northState.LegacyStore)
		counts, err := north.HostedManifestCutoverCounts(ctx)
		require.NoError(t, err)
		require.Equal(t, HostedManifestCutoverCounts{Writing: 1}, counts)
	})

	t.Run("generation activation and hosted inserts keep their rules", func(t *testing.T) {
		parallelDatabaseTest(t)
		f := newActiveBindingFixture(t)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		grantExecContext(ctx, t, f.owner, `SELECT vector_bind_legacy('pinecone', 'source', 'source-host')`)
		grantExecContext(ctx, t, f.owner, insertRegistryRow, "g2", "postgres", "chunk_vectors_g2", "", "staging")
		seedBindingJournal(ctx, t, f.owner, "writing")
		_, err := f.reindex.Pool.Exec(ctx, updateCutoverGeneration, "g2")
		requireCutoverRefusal(t, err)
		require.ErrorContains(t, err, "before activating PostgreSQL")
		grantExecContext(ctx, t, f.owner, clearJournal)
		tx, err := f.reindex.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
		require.NoError(t, err)
		_, err = tx.Exec(ctx, updateCutoverGeneration, "g2")
		requireCutoverRefusal(t, err)
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, activationIsolationMessage, pgErr.Message)
		require.NoError(t, tx.Rollback(ctx))
		_, err = f.reindex.Pool.Exec(ctx, updateCutoverGeneration, "g2")
		require.NoError(t, err)
		err = insertBindingManifest(ctx, f.owner.Pool)
		requireLegacyBindingSQLState(t, err, "55000")
		require.ErrorContains(t, err, "PostgreSQL generation is active")
	})
}

type pineconeRace struct {
	name                string
	bindFirst, rollback bool
	isolation           pgx.TxIsoLevel
}

func registerLegacyPineconeStatement(ctx context.Context, db bindingExecutor) error {
	_, err := db.Exec(ctx, registerLegacyPinecone)
	return err
}

// testPineconeRegistrationRace races a first Pinecone registration of the
// legacy name with a hosted manifest insert. Both orders must serialize on the
// singleton, and a stale snapshot must fail instead of seeing the old route.
func testPineconeRegistrationRace(t *testing.T, tc pineconeRace) {
	t.Helper()
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	holder, err := c.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = holder.Rollback(context.WithoutCancel(ctx)) }()
	waiter, err := c.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: tc.isolation})
	require.NoError(t, err)
	defer func() { _ = waiter.Rollback(context.WithoutCancel(ctx)) }()
	holderPID, waiterPID := holder.Conn().PgConn().PID(), waiter.Conn().PgConn().PID()
	var prior *string
	require.NoError(t, waiter.QueryRow(ctx, `SELECT legacy_store FROM vector_state`).Scan(&prior))
	require.Nil(t, prior)

	first, second := insertBindingManifest, registerLegacyPineconeStatement
	if tc.bindFirst {
		first, second = registerLegacyPineconeStatement, insertBindingManifest
	}
	require.NoError(t, first(ctx, holder))
	waitCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- second(waitCtx, waiter)
	}()
	defer func() {
		stop()
		for range done {
		}
	}()
	waitForLegacyBindingLock(ctx, t, c, holderPID, waiterPID)
	if tc.rollback {
		require.NoError(t, holder.Rollback(ctx))
	} else {
		require.NoError(t, holder.Commit(ctx))
	}
	select {
	case err = <-done:
	case <-ctx.Done():
		t.Fatal("waiting statement did not return")
	}
	stale := tc.bindFirst && !tc.rollback && tc.isolation != ""
	wantRegistered, wantWriting := !tc.bindFirst || !tc.rollback, int64(1)
	switch {
	case stale:
		requireLegacyBindingSQLState(t, err, "40001")
		require.NoError(t, waiter.Rollback(ctx))
		wantWriting = 0
	default:
		require.NoError(t, err)
		require.NoError(t, waiter.Commit(ctx))
		if !tc.bindFirst && tc.rollback {
			wantWriting = 0
		}
	}
	requireBindingLocksReleased(ctx, t, c, holderPID, waiterPID)
	got, err := c.Generation(ctx, LegacyGeneration)
	require.NoError(t, err)
	require.Equal(t, wantRegistered, got != nil)
	counts, err := c.HostedManifestCutoverCounts(ctx)
	require.NoError(t, err)
	require.Equal(t, HostedManifestCutoverCounts{Writing: wantWriting}, counts)
	if stale {
		// A fresh transaction resolves the route after the registration.
		require.NoError(t, insertBindingManifest(ctx, c.Pool))
		counts, err = c.HostedManifestCutoverCounts(ctx)
		require.NoError(t, err)
		require.Equal(t, HostedManifestCutoverCounts{Writing: 1}, counts)
	}
}

func TestActiveBindingSerializesRegistrationAndWriters(t *testing.T) {
	parallelDatabaseTest(t)

	t.Run("first Pinecone registration and hosted inserts", func(t *testing.T) {
		parallelDatabaseTest(t)
		for _, tc := range []pineconeRace{
			{name: "journal first commits"},
			{name: "journal first rolls back", rollback: true},
			{name: "registration first commits", bindFirst: true},
			{name: "registration first rolls back", bindFirst: true, rollback: true},
			{name: "stale repeatable read after registration", bindFirst: true, isolation: pgx.RepeatableRead},
			{name: "stale serializable after registration", bindFirst: true, isolation: pgx.Serializable},
			{name: "repeatable read after rolled back registration", bindFirst: true, rollback: true, isolation: pgx.RepeatableRead},
		} {
			t.Run(tc.name, func(t *testing.T) {
				testPineconeRegistrationRace(t, tc)
			})
		}
	})

	// Another session may move an inactive row's target after a transaction
	// took its snapshot, and that edit takes no lock the older snapshot would
	// fail on. The registration checks must not trust the older snapshot to
	// show that the target is still taken.
	t.Run("a stale snapshot cannot skip the identity checks", func(t *testing.T) {
		parallelDatabaseTest(t)
		const insertLegacy = `INSERT INTO vector_generations (name, store, target, profile, profile_hash, profile_origin, state)
			VALUES ('legacy', 'postgres', 'chunk_vectors_g2', '{}', 'test', 'recorded', 'active')`
		forms := []struct{ name, statement string }{
			{"insert", insertLegacy},
			{"insert on conflict target", insertLegacy + ` ON CONFLICT (store, target) DO NOTHING`},
			{"insert on conflict name", insertLegacy + ` ON CONFLICT (name) DO NOTHING`},
			{"merge insert", `MERGE INTO vector_generations AS t USING (SELECT 'legacy' AS name) AS s ON t.name = s.name
				WHEN NOT MATCHED THEN INSERT (name, store, target, profile, profile_hash, profile_origin, state)
				VALUES (s.name, 'postgres', 'chunk_vectors_g2', '{}', 'test', 'recorded', 'active')`},
			{"rename", `UPDATE vector_generations SET name = 'legacy', target = 'chunk_vectors_g2' WHERE name = 'g4'`},
			{"rename with store", `UPDATE vector_generations SET name = 'legacy', store = 'postgres', target = 'chunk_vectors_g2' WHERE name = 'g4'`},
			{"merge rename", `MERGE INTO vector_generations AS t USING (SELECT 'g4' AS name) AS s ON t.name = s.name
				WHEN MATCHED THEN UPDATE SET name = 'legacy', target = 'chunk_vectors_g2'`},
		}
		// The other session moves the inactive row off the target that the stale
		// snapshot still sees, by changing the target alone or the store as well.
		moves := []struct{ name, statement string }{
			{"target move", `UPDATE vector_generations SET target = 'chunk_vectors_g3' WHERE name = 'g2'`},
			{"store move", `UPDATE vector_generations SET store = 'pinecone', target = 'g2-index', host = 'g2-host' WHERE name = 'g2'`},
		}
		for _, bound := range []bool{true, false} {
			for _, level := range []pgx.TxIsoLevel{pgx.RepeatableRead, pgx.Serializable, pgx.ReadCommitted} {
				for _, move := range moves {
					if level == pgx.ReadCommitted && move.name != "target move" {
						continue
					}
					for _, form := range forms {
						// A READ COMMITTED transaction sees the moved target and so
						// reaches the checks without a stale shortcut. It is the control.
						t.Run(fmt.Sprintf("bound=%t %s %s %s", bound, level, move.name, form.name), func(t *testing.T) {
							parallelDatabaseTest(t)
							f := newActiveBindingFixture(t)
							ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
							defer cancel()
							if bound {
								grantExecContext(ctx, t, f.owner, `SELECT vector_bind_legacy('pinecone', 'source', 'source-host')`)
							}
							seedBindingJournal(ctx, t, f.owner, "writing")
							grantExecContext(ctx, t, f.owner, insertRegistryRow, "g2", "postgres", "chunk_vectors_g2", "", "staging")
							grantExecContext(ctx, t, f.owner, insertRegistryRow, "g4", "postgres", "chunk_vectors_g4", "", "staging")
							route := effectiveBindingRoute(ctx, t, f.owner)
							tx, err := f.reindex.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: level})
							require.NoError(t, err)
							defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
							var n int
							require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM vector_generations`).Scan(&n)) // fixes the snapshot
							// A READ COMMITTED session moves the inactive row after the snapshot.
							_, err = f.reindex.Pool.Exec(ctx, move.statement)
							require.NoError(t, err)
							before := vectorBindingSnapshot(ctx, t, f.owner.Pool)
							_, err = tx.Exec(ctx, form.statement)
							if bound {
								requireActiveBindingRefusal(t, err)
							} else {
								requireCutoverRefusal(t, err)
								if level == pgx.ReadCommitted {
									require.ErrorContains(t, err, "drain outstanding hosted manifest work")
								} else {
									require.ErrorContains(t, err, "first PostgreSQL legacy binding requires READ COMMITTED")
								}
							}
							require.NoError(t, tx.Rollback(ctx))
							require.Equal(t, route, effectiveBindingRoute(ctx, t, f.owner))
							require.Equal(t, before, vectorBindingSnapshot(ctx, t, f.owner.Pool))
						})
					}
				}
			}
		}
	})

	// The physical tuple may rely on a registered legacy row seen by an older
	// snapshot only because that row cannot change while it is active.
	t.Run("a registered legacy row cannot move under a stale physical binding", func(t *testing.T) {
		parallelDatabaseTest(t)
		for _, level := range []pgx.TxIsoLevel{pgx.RepeatableRead, pgx.Serializable} {
			for _, change := range []struct {
				name, statement string
				owner           bool
			}{
				{name: "rename", statement: `UPDATE vector_generations SET name = 'renamed' WHERE name = 'legacy'`},
				{name: "store", statement: `UPDATE vector_generations SET store = 'pinecone', target = 'source', host = 'source-host' WHERE name = 'legacy'`},
				{name: "delete", statement: `DELETE FROM vector_generations WHERE name = 'legacy'`, owner: true},
			} {
				t.Run(fmt.Sprintf("%s %s", level, change.name), func(t *testing.T) {
					parallelDatabaseTest(t)
					f := newActiveBindingFixture(t)
					ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
					defer cancel()
					bindActiveRoute(ctx, t, f.owner, bindingRoute{name: LegacyGeneration, store: "postgres", target: "chunk_vectors"}, "active")
					tx, err := f.owner.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: level})
					require.NoError(t, err)
					defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
					var n int
					require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM vector_generations`).Scan(&n)) // fixes the snapshot
					client := f.reindex
					if change.owner {
						client = f.owner
					}
					before := vectorBindingSnapshot(ctx, t, f.owner.Pool)
					_, err = client.Pool.Exec(ctx, change.statement)
					requireActiveBindingRefusal(t, err)
					require.Equal(t, before, vectorBindingSnapshot(ctx, t, f.owner.Pool))
					_, err = tx.Exec(ctx, `SELECT vector_bind_legacy('postgres', 'chunk_vectors', '')`)
					require.NoError(t, err)
					require.NoError(t, tx.Commit(ctx))
					require.Equal(t, [3]string{"postgres", "chunk_vectors", ""}, effectiveBindingRoute(ctx, t, f.owner))
				})
			}
		}
	})

	t.Run("a single statement cannot bind PostgreSQL and journal hosted work", func(t *testing.T) {
		parallelDatabaseTest(t)
		const manifestInsert = `INSERT INTO hosted_vector_manifests
			(revision_id, document_id, incarnation, attempt, id_prefix, vector_ids, chunk_ids)
			SELECT gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), 1, `
		const manifestIDs = `, ARRAY['vector'], '{}'::uuid[]`
		for _, tc := range []struct{ name, setup, statement string }{
			{name: "registration", statement: `WITH binding AS (
				INSERT INTO vector_generations (name, store, target, profile, profile_hash, profile_origin, state)
				VALUES ('legacy', 'postgres', 'chunk_vectors', '{}', 'test', 'recorded', 'active') RETURNING name
			) ` + manifestInsert + `name` + manifestIDs + ` FROM binding`},
			{name: "rename", setup: `INSERT INTO vector_generations (name, store, target, profile, profile_hash, profile_origin)
				VALUES ('g2', 'postgres', 'chunk_vectors', '{}', 'test', 'recorded')`,
				statement: `WITH binding AS (UPDATE vector_generations SET name = 'legacy' WHERE name = 'g2' RETURNING name
			) ` + manifestInsert + `name` + manifestIDs + ` FROM binding`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				parallelDatabaseTest(t)
				c := jobsDatabase(t)
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				if tc.setup != "" {
					grantExecContext(ctx, t, c, tc.setup)
				}
				before := vectorBindingSnapshot(ctx, t, c.Pool)
				_, err := c.Pool.Exec(ctx, tc.statement)
				requireLegacyBindingSQLState(t, err, "55000")
				require.ErrorContains(t, err, "PostgreSQL generation is active")
				require.Equal(t, before, vectorBindingSnapshot(ctx, t, c.Pool))
			})
		}
	})

	// A pending activation holds the singleton. A direct binding edit waits at
	// statement entry, before it can lock a registry row, and then evaluates
	// the route that activation committed.
	for _, tc := range []struct {
		name, statement string
		incoming        bool
		cancel          bool
	}{
		{name: "edit of the incoming route", statement: `UPDATE vector_generations SET host = 'moved-host' WHERE name = 'g2'`, incoming: true},
		{name: "edit of the outgoing route", statement: `UPDATE vector_generations SET host = 'moved-host' WHERE name = 'legacy'`},
		{name: "canceled edit of the outgoing route", statement: `UPDATE vector_generations SET host = 'moved-host' WHERE name = 'legacy'`, cancel: true},
	} {
		t.Run("activation versus "+tc.name, func(t *testing.T) {
			parallelDatabaseTest(t)
			f := newActiveBindingFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			grantExecContext(ctx, t, f.owner, insertRegistryRow, LegacyGeneration, "pinecone", "source", "source-host", "active")
			grantExecContext(ctx, t, f.owner, insertRegistryRow, "g2", "pinecone", "g2-index", "g2-host", "verified")
			holder, err := f.owner.Pool.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = holder.Rollback(context.WithoutCancel(ctx)) }()
			waiter, err := f.reindex.Pool.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = waiter.Rollback(context.WithoutCancel(ctx)) }()
			holderPID, waiterPID := holder.Conn().PgConn().PID(), waiter.Conn().PgConn().PID()
			_, err = holder.Exec(ctx, updateCutoverGeneration, "g2")
			require.NoError(t, err)
			waitCtx, stop := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() {
				defer close(done)
				_, execErr := waiter.Exec(waitCtx, tc.statement)
				done <- execErr
			}()
			defer func() {
				stop()
				for range done {
				}
			}()
			waitForLegacyBindingLock(ctx, t, f.owner, holderPID, waiterPID)
			// A third session can lock the registry rows, so the waiting
			// statement has not reached them.
			var rows int
			require.NoError(t, f.owner.Pool.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM vector_generations FOR UPDATE NOWAIT) r`).Scan(&rows))
			require.Equal(t, 2, rows)
			if tc.cancel {
				stop()
				select {
				case err = <-done:
					require.ErrorIs(t, err, context.Canceled)
				case <-ctx.Done():
					t.Fatal("canceled edit did not return")
				}
				// A canceled query can leave an aborted transaction or a closed connection.
				_ = waiter.Rollback(ctx)
				require.NoError(t, holder.Commit(ctx))
				requireBindingLocksReleased(ctx, t, f.owner, holderPID, waiterPID)
				// The canceled edit left nothing behind, and the retry sees the new active route.
				var host string
				require.NoError(t, f.owner.Pool.QueryRow(ctx, `SELECT host FROM vector_generations WHERE name = 'legacy'`).Scan(&host))
				require.Equal(t, "source-host", host)
				_, err = f.reindex.Pool.Exec(ctx, tc.statement)
				require.NoError(t, err)
				return
			}
			require.NoError(t, holder.Commit(ctx))
			select {
			case err = <-done:
			case <-ctx.Done():
				t.Fatal("waiting edit did not return")
			}
			if tc.incoming {
				requireActiveBindingRefusal(t, err)
				require.NoError(t, waiter.Rollback(ctx))
				var host string
				require.NoError(t, f.owner.Pool.QueryRow(ctx, `SELECT host FROM vector_generations WHERE name = 'g2'`).Scan(&host))
				require.Equal(t, "g2-host", host)
			} else {
				require.NoError(t, err)
				require.NoError(t, waiter.Commit(ctx))
				var host string
				require.NoError(t, f.owner.Pool.QueryRow(ctx, `SELECT host FROM vector_generations WHERE name = 'legacy'`).Scan(&host))
				require.Equal(t, "moved-host", host)
			}
			requireBindingLocksReleased(ctx, t, f.owner, holderPID, waiterPID)
			var active string
			require.NoError(t, f.owner.Pool.QueryRow(ctx, `SELECT active FROM vector_writer_state()`).Scan(&active))
			require.Equal(t, "g2", active)
		})
	}
}

var activeBindingFunctions = []string{
	"guard_hosted_manifest_cutover", "lock_vector_binding_state", "guard_active_vector_binding", "require_hosted_manifest_drain",
}

func bindingTriggerNames(ctx context.Context, t *testing.T, c *Client) string {
	t.Helper()
	var names string
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT coalesce(string_agg(tgname, ',' ORDER BY tgname), '')
		FROM pg_trigger WHERE NOT tgisinternal
		AND tgrelid IN (to_regclass('vector_state'), to_regclass('vector_generations'))`).Scan(&names))
	return names
}

func effectiveBindingRoute(ctx context.Context, t *testing.T, c *Client) [3]string {
	t.Helper()
	var route [3]string
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT store, target, host FROM vector_writer_state()`).Scan(&route[0], &route[1], &route[2]))
	return route
}

func TestActiveBindingMigrationGrantsAndScopes(t *testing.T) {
	parallelDatabaseTest(t)
	dsn := startTestDatabase(t)
	roles := newGrantRoles(t, dsn, "service", "reindex")
	admin := migrationTestClient(t, dsn)
	type allocator struct {
		name, schema, plain string
		client              *Client
		snapshot            string
		route               [3]string
	}
	allocators := []*allocator{
		{name: "registered", schema: `"Bound Registered"`, plain: "Bound Registered"},
		{name: "physical", schema: `"Bound Physical"`, plain: "Bound Physical"},
		{name: "unbound", schema: `"Unbound Work"`, plain: "Unbound Work"},
		{name: "drift", schema: `"Drift Work"`, plain: "Drift Work"},
	}
	grantExec(t, admin, roles.sql(`CREATE ROLE {service}; CREATE ROLE {reindex}`))
	grantExec(t, admin, `CREATE SCHEMA shadow;
		CREATE TABLE shadow.vector_state (singleton BOOLEAN, active_generation TEXT, legacy_store TEXT);
		INSERT INTO shadow.vector_state VALUES (TRUE, 'legacy', 'pinecone');
		CREATE TABLE shadow.vector_generations (name TEXT PRIMARY KEY);
		INSERT INTO shadow.vector_generations VALUES ('legacy');
		CREATE FUNCTION shadow.hosted_manifest_cutover_counts()
			RETURNS TABLE(writing BIGINT, active BIGINT, retired BIGINT, cleanups BIGINT)
			LANGUAGE SQL AS 'SELECT 0::BIGINT, 0::BIGINT, 0::BIGINT, 0::BIGINT';
		CREATE FUNCTION shadow.require_hosted_manifest_drain(TEXT, BOOLEAN) RETURNS VOID
			LANGUAGE plpgsql AS 'BEGIN END'`)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	for _, a := range allocators {
		grantExec(t, admin, `CREATE SCHEMA `+a.schema)
		client, err := NewClient(ctx, dsn, func(cfg *pgxpool.Config) {
			cfg.ConnConfig.RuntimeParams["search_path"] = a.schema
		})
		require.NoError(t, err)
		t.Cleanup(client.Pool.Close)
		a.client = client
		applyMigrationPrefix(t, client, 48)
		switch a.name {
		case "registered":
			grantExecContext(ctx, t, client, insertRegistryRow, LegacyGeneration, "pinecone", "source", "source-host", "active")
		case "physical":
			grantExecContext(ctx, t, client, `SELECT vector_bind_legacy('pinecone', 'source', 'source-host')`)
			seedBindingJournal(ctx, t, client, "writing")
		case "unbound":
			seedLegacyBindingManifest(ctx, t, client, "north", "retired", "unresolved")
		case "drift":
			// Migration 048 accepts a registry route that disagrees with the physical binding.
			grantExecContext(ctx, t, client, `SELECT vector_bind_legacy('pinecone', 'source', 'source-host')`)
			seedBindingJournal(ctx, t, client, "writing")
			grantExecContext(ctx, t, client, insertRegistryRow, LegacyGeneration, "postgres", "chunk_vectors", "", "active")
		}
		grantExec(t, admin, roles.sql(`GRANT USAGE ON SCHEMA `+a.schema+`, shadow TO {service}, {reindex};
			GRANT SELECT, INSERT, UPDATE ON `+a.schema+`.vector_generations TO {reindex};
			GRANT SELECT, UPDATE ON `+a.schema+`.vector_state TO {reindex};
			GRANT SELECT ON `+a.schema+`.vector_generations, `+a.schema+`.vector_state TO {service}`))
		a.snapshot = vectorBindingSnapshot(ctx, t, client.Pool)
		a.route = effectiveBindingRoute(ctx, t, client)
	}

	// Lock contention fails the migration as a whole.
	unbound := allocators[2]
	holder, err := unbound.client.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = holder.Rollback(context.WithoutCancel(ctx)) }()
	_, err = holder.Exec(ctx, `LOCK TABLE vector_generations IN ROW SHARE MODE`)
	require.NoError(t, err)
	triggers := bindingTriggerNames(ctx, t, unbound.client)
	requireSQLState(t, unbound.client.RunMigrations(ctx), "55P03")
	var version int
	require.NoError(t, unbound.client.Pool.QueryRow(ctx, `SELECT max(version) FROM schema_migrations`).Scan(&version))
	require.Equal(t, 48, version)
	require.Equal(t, triggers, bindingTriggerNames(ctx, t, unbound.client))
	var present bool
	require.NoError(t, unbound.client.Pool.QueryRow(ctx, `SELECT to_regprocedure('lock_vector_binding_state()') IS NOT NULL`).Scan(&present))
	require.False(t, present)
	require.NoError(t, holder.Rollback(ctx))

	for _, a := range allocators {
		require.NoError(t, a.client.RunMigrations(ctx))
		require.NoError(t, a.client.RunMigrations(ctx))
		requireRecordedMigrations(t, a.client)
	}
	for _, a := range allocators {
		t.Run("upgrade "+a.name, func(t *testing.T) {
			require.Equal(t, a.snapshot, vectorBindingSnapshot(ctx, t, a.client.Pool), "the upgrade leaves routes and journal rows in place")
			require.Equal(t, a.route, effectiveBindingRoute(ctx, t, a.client))

			var functions, executable int
			require.NoError(t, a.client.Pool.QueryRow(ctx, `SELECT count(*),
					count(*) FILTER (WHERE has_function_privilege('public', p.oid, 'EXECUTE')
						OR has_function_privilege($2::name, p.oid, 'EXECUTE')
						OR has_function_privilege($3::name, p.oid, 'EXECUTE'))
				FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
				WHERE n.nspname = $1 AND p.proname = ANY($4)`,
				a.plain, roles.name("service"), roles.name("reindex"), activeBindingFunctions).Scan(&functions, &executable))
			require.Equal(t, len(activeBindingFunctions), functions)
			require.Zero(t, executable)
			var granted int
			require.NoError(t, a.client.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_proc p
				JOIN pg_namespace n ON n.oid = p.pronamespace
				CROSS JOIN LATERAL aclexplode(coalesce(p.proacl, acldefault('f', p.proowner))) acl
				WHERE n.nspname = $1 AND p.proname = ANY($2) AND acl.grantee <> p.proowner`,
				a.plain, activeBindingFunctions).Scan(&granted))
			require.Zero(t, granted)
		})
	}

	service := grantRoleClient(t, dsn, roles.sql(`SET ROLE {service}`))
	reindex := grantRoleClient(t, dsn, roles.sql(`SET ROLE {reindex}`))
	for _, a := range allocators {
		t.Run("denied operations "+a.name, func(t *testing.T) {
			for _, login := range []*Client{service, reindex} {
				for _, statement := range []string{
					`SELECT ` + a.schema + `.guard_active_vector_binding()`,
					`SELECT ` + a.schema + `.lock_vector_binding_state()`,
					`SELECT ` + a.schema + `.guard_hosted_manifest_cutover()`,
					`SELECT ` + a.schema + `.require_hosted_manifest_drain('x', TRUE)`,
					`ALTER TABLE ` + a.schema + `.vector_generations DISABLE TRIGGER vector_generations_guard_hosted_binding`,
					`ALTER TABLE ` + a.schema + `.vector_state DISABLE TRIGGER hosted_manifest_cutover_guard`,
					`DROP TRIGGER vector_generations_lock_binding_state ON ` + a.schema + `.vector_generations`,
					`TRUNCATE ` + a.schema + `.vector_state`,
					`DELETE FROM ` + a.schema + `.vector_generations`,
				} {
					_, execErr := login.Pool.Exec(ctx, statement)
					requireSQLState(t, execErr, "42501")
				}
			}
			require.Equal(t, a.snapshot, vectorBindingSnapshot(ctx, t, a.client.Pool))
			// The documented grants still cover unrelated registry writes.
			_, execErr := reindex.Pool.Exec(ctx, `INSERT INTO `+a.schema+`.vector_generations
				(name, store, target, host, profile, profile_hash, profile_origin)
				VALUES ('g2', 'pinecone', 'g2-index', 'g2-host', '{}', 'test', 'recorded')`)
			require.NoError(t, execErr)
		})
	}

	// Neither a temporary table nor a lower-priority schema can stand in for the
	// metadata schema the guard was installed in.
	for _, tc := range []struct {
		name      *allocator
		statement string
		refusal   func(*testing.T, error)
	}{
		{name: allocators[2], refusal: requireLegacyBindRefusal, statement: `INSERT INTO "Unbound Work".vector_generations
			(name, store, target, profile, profile_hash, profile_origin, state)
			VALUES ('legacy', 'postgres', 'chunk_vectors', '{}', 'test', 'recorded', 'active')`},
		{name: allocators[1], refusal: requireActiveBindingRefusal, statement: `INSERT INTO "Bound Physical".vector_generations
			(name, store, target, profile, profile_hash, profile_origin, state)
			VALUES ('legacy', 'postgres', 'chunk_vectors', '{}', 'test', 'recorded', 'active')`},
		{name: allocators[0], refusal: requireActiveBindingRefusal, statement: `UPDATE "Bound Registered".vector_generations
			SET store = 'postgres', target = 'chunk_vectors', host = '' WHERE name = 'legacy'`},
		{name: allocators[3], refusal: requireActiveBindingRefusal, statement: `UPDATE "Drift Work".vector_generations
			SET store = 'pinecone', target = 'source', host = 'source-host' WHERE name = 'legacy'`},
	} {
		t.Run("lookalike schemas "+tc.name.name, func(t *testing.T) {
			tx, err := reindex.Pool.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
			_, err = tx.Exec(ctx, `CREATE TEMP TABLE vector_state (singleton BOOLEAN, active_generation TEXT, legacy_store TEXT);
				INSERT INTO pg_temp.vector_state VALUES (TRUE, 'legacy', 'pinecone');
				SET LOCAL search_path = pg_temp, shadow, `+tc.name.schema+`, pg_catalog`)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, tc.statement)
			tc.refusal(t, err)
			require.NoError(t, tx.Rollback(ctx))
		})
	}

	// A replica pinned before the upgrade keeps working, and a separate staged
	// generation can replace and then restore the route.
	t.Run("stable pins and generation rollback", func(t *testing.T) {
		physical := allocators[1].client
		profile := generationProfile()
		require.NoError(t, physical.PinVectorGeneration(ctx, LegacyGeneration, "pinecone", "source", "source-host", profile))
		require.NoError(t, physical.WritersOpen(ctx))
		_, err := physical.RegisterGeneration(ctx, Generation{Name: LegacyGeneration, Store: "pinecone", Target: "source",
			Host: "source-host", Profile: profile, Origin: OriginAttested})
		require.NoError(t, err)
		_, err = physical.RegisterGeneration(ctx, Generation{Name: "g3", Store: "pinecone", Target: "g3-index",
			Host: "g3-host", Profile: profile, Origin: OriginRecorded})
		require.NoError(t, err)
		grantExecContext(ctx, t, physical, updateCutoverGeneration, "g3")
		require.ErrorIs(t, physical.WritersOpen(ctx), domain.ErrGenerationMismatch)
		grantExecContext(ctx, t, physical, updateCutoverGeneration, LegacyGeneration)
		require.NoError(t, physical.WritersOpen(ctx))
		require.Equal(t, allocators[1].route, effectiveBindingRoute(ctx, t, physical))
		require.NoError(t, physical.PinVectorGeneration(ctx, LegacyGeneration, "pinecone", "source", "source-host", profile))
	})
}
