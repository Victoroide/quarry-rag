package postgres

import (
	"context"
	"fmt"

	"github.com/Victoroide/quarry-rag/internal/domain"
)

// SchemaVersions reads the newest migration that the database holds and the newest
// one that this build embeds. It changes nothing and takes no lock: a database
// without a migration history, or without the metadata schema, has applied 0.
func (c *Client) SchemaVersions(ctx context.Context) (applied, known int, err error) {
	migrations, err := loadMigrations(migrationFiles)
	if err != nil {
		return 0, 0, err
	}
	if len(migrations) > 0 {
		known = migrations[len(migrations)-1].version
	}
	var history bool
	if err = c.Pool.QueryRow(ctx, `SELECT to_regclass(format('%I.schema_migrations', current_schema())) IS NOT NULL`).Scan(&history); err != nil {
		return 0, known, connectFailure(ctx, "read the migration history", err)
	}
	if !history {
		return 0, known, nil
	}
	if err = c.Pool.QueryRow(ctx, fmt.Sprintf(`SELECT COALESCE(max(version), 0) FROM %sschema_migrations`, c.prefix)).Scan(&applied); err != nil {
		return 0, known, connectFailure(ctx, "read the migration history", err)
	}
	return applied, known, nil
}

// CountFailedDocuments counts the documents whose processing ended with an error.
// It reads one table and writes nothing.
func (c *Client) CountFailedDocuments(ctx context.Context) (int64, error) {
	var failed int64
	if err := c.Pool.QueryRow(ctx, `SELECT count(*) FROM documents WHERE status = 'failed'`).Scan(&failed); err != nil {
		return 0, connectFailure(ctx, "count the failed documents", err)
	}
	return failed, nil
}

// VectorTableExists reports whether the vector table of a generation exists. It
// creates nothing, so a table that the server makes at its first start can be
// told from one that is damaged.
func (c *Client) VectorTableExists(ctx context.Context, generation string) (bool, error) {
	if !domain.ValidGenerationName(generation) {
		return false, fmt.Errorf("postgres: invalid vector generation %q", generation)
	}
	var exists bool
	if err := c.Pool.QueryRow(ctx, `SELECT to_regclass(format('%I.%I', current_schema(), $1::text)) IS NOT NULL`, domain.VectorTable(generation)).Scan(&exists); err != nil {
		return false, connectFailure(ctx, "look for the vector table", err)
	}
	return exists, nil
}

// ServedIndex names the vector index that the database serves. Its error is the one
// with which PinVectorGeneration refuses the start of a server with these settings:
// domain.ErrGenerationMismatch, ErrGenerationDrift or a GenerationProfileError. It
// only reads, and it takes no lock on the state.
func (c *Client) ServedIndex(ctx context.Context, generation, store, target string, configured domain.EmbeddingProfile) (string, error) {
	state, err := c.VectorState(ctx)
	if err != nil {
		return "", err
	}
	var recordedHash string
	if err = c.Pool.QueryRow(ctx, `SELECT active_profile_hash FROM `+c.prefix+`vector_state`).Scan(&recordedHash); err != nil {
		return state.Active, fmt.Errorf("postgres: read the recorded profile: %w", err)
	}
	registered, err := c.Generation(ctx, generation)
	if err != nil {
		return state.Active, err
	}
	return state.Active, compareServedIndex(state, registered, recordedHash, generation, store, target, configured)
}

// compareServedIndex compares the settings with what the database recorded. Before the
// first start nothing is recorded, and every index fits.
func compareServedIndex(state VectorState, registered *Generation, recordedHash, generation, store, target string, configured domain.EmbeddingProfile) error {
	if state.Active != generation {
		return domain.ErrGenerationMismatch
	}
	recordedStore, recordedTarget := state.LegacyStore, state.LegacyTarget
	if registered != nil {
		recordedStore, recordedTarget = registered.Store, registered.Target
	}
	if recordedStore != "" && (recordedStore != store || recordedTarget != target) {
		return ErrGenerationDrift
	}
	if registered != nil && recordedHash != "" && !registered.Profile.SameEmbeddingSpace(configured) {
		return &GenerationProfileError{Generation: generation, Recorded: recordedHash, Configured: configured.Hash(), Profile: &registered.Profile}
	}
	return nil
}
