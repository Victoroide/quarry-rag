package postgres

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
)

// otherStoresTimeout limits the look at the other schemas. It only gives a hint, so a
// table that somebody has locked must not hold up a start.
const otherStoresTimeout = 3 * time.Second

// CorpusMigrator is a metadata schema that MigrateCorpus prepares.
type CorpusMigrator interface {
	OtherStores(ctx context.Context) ([]string, error)
	RunMigrations(ctx context.Context) error
	CheckMetadataCorpus(ctx context.Context) error
}

// MigrateCorpus applies the migrations and then verifies that the bound metadata schema
// holds the migrated corpus.
//
// Before that, it logs a warning if the migrations make a new, empty store although another
// schema of the database holds one with documents. Without this line, a change of
// DATABASE_SCHEMA looks as if all documents were gone. A look that fails says nothing, as
// for a login that may not read the other schema, and the migrations go on.
func MigrateCorpus(ctx context.Context, db CorpusMigrator) error {
	if schemas, err := db.OtherStores(ctx); err == nil && len(schemas) > 0 {
		slog.WarnContext(ctx, "a new, empty store is made in the schema of DATABASE_SCHEMA, and another schema of the database holds documents; to use them, stop this program and set DATABASE_SCHEMA to that schema",
			"schemas_with_documents", schemas)
	}
	if err := db.RunMigrations(ctx); err != nil {
		return err
	}
	return db.CheckMetadataCorpus(ctx)
}

// OtherStores names the schemas of this database that hold a store with documents, while
// the schema of this client has no store yet. Migrations would then make a new, empty one,
// for example after a change of DATABASE_SCHEMA. With a store, or without another one, it
// returns nothing.
//
// It needs no right: a schema that the login may not read is left out. And it reads only the
// catalog, never the other table. Another role can own that schema, and a row policy or a view
// of its making would run with the rights of this login. So the size of the table tells whether
// it has documents, and a table whose documents were all deleted can count until its vacuum.
func (c *Client) OtherStores(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, otherStoresTimeout)
	defer cancel()
	var empty bool
	// A store from before the migration history has the documents alone.
	if err := c.Pool.QueryRow(ctx, `SELECT to_regclass(format('%I.schema_migrations', current_schema())) IS NULL
		AND to_regclass(format('%I.documents', current_schema())) IS NULL`).Scan(&empty); err != nil {
		return nil, connectFailure(ctx, "look for a store", err)
	}
	if !empty {
		return nil, nil
	}
	rows, err := c.Pool.Query(ctx, `SELECT n.nspname::text
		FROM pg_catalog.pg_namespace n
		JOIN pg_catalog.pg_class d ON d.relnamespace = n.oid AND d.relname = 'documents' AND d.relkind = 'r'
		WHERE n.nspname <> current_schema()
		  AND has_schema_privilege(n.oid, 'USAGE')
		  AND has_any_column_privilege(d.oid, 'SELECT')
		  AND pg_catalog.pg_relation_size(d.oid) > 0
		  AND (SELECT count(*) FROM pg_catalog.pg_class o
		       WHERE o.relnamespace = n.oid AND o.relkind = 'r'
		         AND o.relname IN ('schema_migrations', 'document_fingerprints')) = 2
		ORDER BY n.nspname`)
	if err != nil {
		return nil, connectFailure(ctx, "look for other stores", err)
	}
	stores, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, connectFailure(ctx, "look for other stores", err)
	}
	return stores, nil
}
