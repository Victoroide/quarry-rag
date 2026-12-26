package postgres

import (
	"context"
	"crypto/sha256"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"regexp"
	"slices"
	"sort"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	sqlStateDeadlockDetected = "40P01"
	sqlStateLockNotAvailable = "55P03"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

type migration struct {
	version  int
	name     string
	sql      string
	checksum string
}

func loadMigrations(files fs.FS) ([]migration, error) {
	entries, err := fs.ReadDir(files, "migrations")
	if err != nil {
		return nil, fmt.Errorf("read migrations: %w", err)
	}
	pattern := regexp.MustCompile(`^(\d{3})_[a-z0-9_]+\.sql$`)
	versions := make(map[int]bool, len(entries))
	migrations := make([]migration, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		parts := pattern.FindStringSubmatch(name)
		if entry.IsDir() || parts == nil {
			return nil, fmt.Errorf("invalid migration name %q", name)
		}
		version, err := strconv.Atoi(parts[1])
		if err != nil {
			return nil, fmt.Errorf("parse migration version %q: %w", name, err)
		}
		if versions[version] {
			return nil, fmt.Errorf("duplicate migration version %03d", version)
		}
		versions[version] = true
		body, err := fs.ReadFile(files, "migrations/"+name)
		if err != nil {
			return nil, fmt.Errorf("read migration %q: %w", name, err)
		}
		migrations = append(migrations, migration{
			version: version, name: name, sql: string(body), checksum: fmt.Sprintf("%x", sha256.Sum256(body)),
		})
	}
	sort.Slice(migrations, func(i, j int) bool { return migrations[i].version < migrations[j].version })
	return migrations, nil
}

// RunMigrations applies the missing embedded migrations in ascending order, each in a
// transaction of its own under an advisory lock. After an error the finished ones stay,
// and the next run continues with the one that failed. A database without a history gets
// all of them in one transaction, so an error leaves nothing behind.
// A database that another release migrated further is not refused, so a WARN line
// names both versions.
func (c *Client) RunMigrations(ctx context.Context) error {
	var newest migrationVersions
	if err := c.runMigrations(ctx, &newest); err != nil {
		return fmt.Errorf("postgres: run migrations: %w", err)
	}
	slog.InfoContext(ctx, "postgres migrations applied")
	if newest.applied > newest.known {
		slog.WarnContext(ctx, "database schema is newer than this server; it runs on the migrations it knows",
			"newest_applied_migration", newest.applied, "newest_known_migration", newest.known)
	}
	return nil
}

// migrationVersions are the newest migration of the history and the newest one
// that this server embeds.
type migrationVersions struct{ applied, known int }

func (c *Client) runMigrations(ctx context.Context, versions *migrationVersions) error {
	migrations, err := loadMigrations(migrationFiles)
	if err != nil {
		return err
	}
	if len(migrations) > 0 {
		versions.known = migrations[len(migrations)-1].version
	}
	conn, err := c.Pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration connection: %w", err)
	}
	defer conn.Release()
	for {
		remaining, nextErr := applyNextMigrations(ctx, conn, migrations, versions)
		if nextErr != nil {
			return nextErr
		}
		if remaining == 0 {
			return nil
		}
	}
}

// applyNextMigrations applies the first missing migration and returns how many are
// still missing after it. A migration that waits for a table therefore holds no lock
// of an earlier one. The advisory lock ends with the transaction, so another server
// can apply the next migration: each transaction reads the history again, after it
// has the lock. That needs READ COMMITTED, because a snapshot from before the wait
// would not show what the other server applied.
//
// Without a history it applies all of them. No older replica uses such a database, and
// a table that another application has there stays as it was when a migration fails.
func applyNextMigrations(ctx context.Context, conn *pgxpool.Conn, migrations []migration, versions *migrationVersions) (remaining int, err error) {
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return 0, fmt.Errorf("begin migrations: %w", err)
	}
	defer rollbackFencedWriterTx(ctx, tx)
	if _, err = tx.Exec(ctx, `SET LOCAL statement_timeout = 0; SET LOCAL lock_timeout = 0`); err != nil {
		return 0, fmt.Errorf("disable migration timeouts: %w", err)
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, migrationLockID); err != nil {
		return 0, fmt.Errorf("lock migrations: %w", err)
	}
	// DDL and stored function search paths belong to the first metadata schema.
	// A lower-priority schema may contain another corpus's migration history.
	if err = bindMetadataSchema(ctx, tx); err != nil {
		return 0, fmt.Errorf("bind migrations to metadata schema: %w", err)
	}
	var hasHistory bool
	if err = tx.QueryRow(ctx, `SELECT to_regclass(format('%I.schema_migrations', current_schema())) IS NOT NULL`).Scan(&hasHistory); err != nil {
		return 0, fmt.Errorf("check migration history: %w", err)
	}
	if !hasHistory {
		if _, err = tx.Exec(ctx, `CREATE TABLE schema_migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			checksum TEXT NOT NULL,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`); err != nil {
			return 0, fmt.Errorf("create migration history: %w", err)
		}
	}
	rows, err := tx.Query(ctx, `SELECT version, checksum FROM schema_migrations`)
	if err != nil {
		return 0, fmt.Errorf("read migration history: %w", err)
	}
	applied, err := func() (map[int]string, error) {
		defer rows.Close()
		history := make(map[int]string)
		for rows.Next() {
			var version int
			var checksum string
			if scanErr := rows.Scan(&version, &checksum); scanErr != nil {
				return nil, scanErr
			}
			history[version] = checksum
			versions.applied = max(versions.applied, version)
		}
		return history, rows.Err()
	}()
	if err != nil {
		return 0, fmt.Errorf("read migration history: %w", err)
	}
	for _, migration := range migrations {
		if checksum, ok := applied[migration.version]; ok && checksum != migration.checksum {
			return 0, fmt.Errorf("migration %03d was modified after it was applied", migration.version)
		}
	}
	pending := slices.DeleteFunc(slices.Clone(migrations), func(m migration) bool {
		_, ok := applied[m.version]
		return ok
	})
	if len(pending) == 0 {
		if err = tx.Commit(ctx); err != nil {
			return 0, fmt.Errorf("commit migrations: %w", err)
		}
		return 0, nil
	}
	batch := pending
	if hasHistory {
		batch = pending[:1]
	}
	if _, err = tx.Exec(ctx, `SET LOCAL lock_timeout = '15s'`); err != nil {
		return 0, fmt.Errorf("set migration lock timeout: %w", err)
	}
	for _, next := range batch {
		if err = prepareLegacyMigration(ctx, tx, next.name); err != nil {
			return 0, migrationStepError("prepare", next.version, err)
		}
		if _, err = tx.Exec(ctx, next.sql); err != nil {
			return 0, migrationStepError("apply", next.version, err)
		}
		if _, err = tx.Exec(ctx, `INSERT INTO schema_migrations (version, name, checksum) VALUES ($1, $2, $3)`, next.version, next.name, next.checksum); err != nil {
			return 0, fmt.Errorf("record migration %03d: %w", next.version, err)
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit migration %03d: %w", batch[len(batch)-1].version, err)
	}
	return len(pending) - len(batch), nil
}

// migrationStepError reports a failed migration step. A deadlock or a lock
// timeout means other metadata activity held a lock the step needed.
// PostgreSQL rolled this migration back, so only the owner can retry it once
// that activity has stopped. Every other failure keeps the original text.
func migrationStepError(step string, version int, err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code == sqlStateDeadlockDetected || pgErr.Code == sqlStateLockNotAvailable) {
		return fmt.Errorf("%s migration %03d: pause conflicting metadata activity, then rerun migrations as the metadata schema owner: %w", step, version, err)
	}
	return fmt.Errorf("%s migration %03d: %w", step, version, err)
}

// The published column probes also see readable tables in other schemas.
// Ensure the local columns before executing the original, checksummed SQL.
func prepareLegacyMigration(ctx context.Context, tx pgx.Tx, name string) error {
	var statement string
	switch name {
	case "003_add_content_preview.sql":
		statement = `ALTER TABLE documents ADD COLUMN IF NOT EXISTS content_preview TEXT`
	case "004_add_doc_type.sql":
		statement = `ALTER TABLE documents ADD COLUMN IF NOT EXISTS doc_type TEXT NOT NULL DEFAULT 'candidate'`
	default:
		return nil
	}
	_, err := tx.Exec(ctx, statement)
	return err
}

func bindMetadataSchema(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `SELECT set_config('search_path', format('%I, pg_temp', current_schema()), true)`)
	return err
}
