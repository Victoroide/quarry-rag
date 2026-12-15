package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrMetadataSchema reports that a connection or transaction does not resolve
// the configured metadata schema. The text never includes the schema name or
// connection values. It does not report connection failures, which match
// ErrConnect.
var ErrMetadataSchema = errors.New("postgres: metadata schema binding refused")

type metadataSchemaError struct {
	detail string
}

func (e *metadataSchemaError) Error() string {
	return ErrMetadataSchema.Error() + ": " + e.detail
}

func (e *metadataSchemaError) Is(target error) bool {
	return target == ErrMetadataSchema
}

const (
	currentSchemaQuery   = `SELECT pg_catalog.current_schema()`
	metadataProbeTimeout = 5 * time.Second
	corpusCheckStep      = "check the metadata corpus"
)

// NewClientWithSchema creates a client whose metadata access is bound to one
// named schema, however the login's search path is ordered. An empty schema
// behaves like NewClient and opens no extra connection.
//
// With a schema, every connection (pooled or dedicated) starts with that
// schema first in its search path, keeps the rest of the login's own path, and
// is refused when the schema is not the first usable one. Each pooled
// connection also rechecks the schema when it is handed out, at the cost of one
// round trip, and is closed when the schema no longer resolves first. The check
// replaces pgxpool's liveness ping of idle connections, unless an option sets
// ShouldPing or the configuration sets pool_ping_timeout. Options that prepare
// connections must set PrepareConn, which runs after that check.
func NewClientWithSchema(ctx context.Context, databaseURL, schema string, opts ...Option) (*Client, error) {
	return newBoundClient(ctx, databaseURL, schema, poolConfig, opts)
}

// NewCorpusClient is NewClientWithSchema for tools that never migrate: when a
// schema is bound it also requires that schema to hold a migrated corpus, and
// closes the pool when it does not.
func NewCorpusClient(ctx context.Context, databaseURL, schema string, opts ...Option) (*Client, error) {
	client, err := NewClientWithSchema(ctx, databaseURL, schema, opts...)
	if err != nil {
		return nil, err
	}
	if err = client.CheckMetadataCorpus(ctx); err != nil {
		client.Pool.Close()
		return nil, err
	}
	return client, nil
}

// MetadataSchema returns the bound schema, or an empty string when the schema
// is resolved through the search path.
func (c *Client) MetadataSchema() string {
	return c.metadataSchema
}

// metadataName qualifies a metadata object with the bound schema. It returns
// the bare name when no schema is bound.
func (c *Client) metadataName(object string) string {
	return c.prefix + object
}

// bindMetadataSchemaConfig puts schema first in the search path of every
// connection built from config. The login's own path is probed once, so
// role-level and database-level settings are kept.
func bindMetadataSchemaConfig(ctx context.Context, poolConfig *pgxpool.Config, schema string) error {
	if err := config.ValidateDatabaseSchema(schema); err != nil {
		return &configError{detail: "DATABASE_SCHEMA is invalid"}
	}
	probed, err := probeSearchPath(ctx, poolConfig.ConnConfig)
	if err != nil {
		return err
	}
	poolConfig.ConnConfig.RuntimeParams["search_path"] = metadataSearchPathValue(schema, probed)
	poolConfig.ConnConfig.AfterConnect = requireCurrentSchema(schema, poolConfig.ConnConfig.AfterConnect)
	poolConfig.PrepareConn = requirePooledSchema(schema, poolConfig.PrepareConn)
	if poolConfig.ShouldPing == nil && poolConfig.PingTimeout == 0 {
		// The schema check fails on a broken connection, which the pool then
		// replaces as after a failed ping, so the ping would only add a round
		// trip. A ping timeout keeps the ping: it bounds a stalled connection
		// separately from the caller's deadline.
		poolConfig.ShouldPing = skipLivenessPing
	}
	return nil
}

// skipLivenessPing disables pgxpool's liveness ping when the pooled schema
// check runs on every acquisition.
func skipLivenessPing(context.Context, pgxpool.ShouldPingParams) bool { return false }

func probeSearchPath(ctx context.Context, connConfig *pgx.ConnConfig) (string, error) {
	// The probe is set mode's first connection. It reports failures as the
	// unset-mode ping does, so the same failure reads the same in both modes.
	conn, err := pgx.ConnectConfig(ctx, connConfig.Copy())
	if err != nil {
		return "", connectFailure(ctx, "ping", err)
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), metadataProbeTimeout)
		defer cancel()
		_ = conn.Close(closeCtx)
	}()
	var probed string
	if err = conn.QueryRow(ctx, `SELECT pg_catalog.current_setting('search_path')`).Scan(&probed); err != nil {
		return "", connectFailure(ctx, "ping", err)
	}
	return probed, nil
}

// metadataSearchPathValue puts the schema first, ahead of the login's own path.
// An empty login path is reported by PostgreSQL as an empty quoted name, which
// is not a schema and is dropped.
func metadataSearchPathValue(schema, probed string) string {
	value := pgx.Identifier{schema}.Sanitize()
	if rest := strings.TrimSpace(probed); rest != "" && rest != `""` {
		value += ", " + rest
	}
	return value
}

// requireCurrentSchema refuses a connection whose first usable schema is not
// the metadata schema, for example because it is missing, renamed or not
// granted to the login. The existing hook runs first. A failure to read the
// schema is returned unchanged, so it is reported by class like any other
// connection failure.
func requireCurrentSchema(schema string, next pgconn.AfterConnectFunc) pgconn.AfterConnectFunc {
	return func(ctx context.Context, conn *pgconn.PgConn) error {
		if next != nil {
			if err := next(ctx, conn); err != nil {
				return err
			}
		}
		result := conn.ExecParams(ctx, currentSchemaQuery, nil, nil, nil, nil).Read()
		if result.Err != nil {
			// current_schema() cannot fail for a schema reason: a failed read is a
			// server, transport or context failure and is reported like any other
			// connection failure.
			return result.Err
		}
		if len(result.Rows) != 1 || len(result.Rows[0]) != 1 || result.Rows[0][0] == nil || string(result.Rows[0][0]) != schema {
			return &metadataSchemaError{detail: "DATABASE_SCHEMA is not the first usable schema; check that it exists and that the login has USAGE on it"}
		}
		return nil
	}
}

// requirePooledSchema refuses a pooled connection whose first usable schema is
// no longer the metadata schema, for example after a rename or a revoked USAGE.
// The check uses the extended protocol with the unnamed statement, as the
// connection check does, so it accepts every session that check accepts. The
// check runs before next, so next never sees such a connection. A refused
// connection is closed and the caller gets ErrMetadataSchema; a connection that
// cannot be checked is closed and replaced, as after a failed liveness ping.
func requirePooledSchema(schema string, next func(context.Context, *pgx.Conn) (bool, error)) func(context.Context, *pgx.Conn) (bool, error) {
	return func(ctx context.Context, conn *pgx.Conn) (bool, error) {
		var name *string
		if err := conn.QueryRow(ctx, currentSchemaQuery, pgx.QueryExecModeExec).Scan(&name); err != nil {
			// The interrupted connection is closed by the pool, and the caller
			// keeps the identity of its own cancellation.
			if ctxErr := ctx.Err(); ctxErr != nil {
				return false, ctxErr
			}
			return false, nil
		}
		if name == nil || *name != schema {
			return false, &metadataSchemaError{detail: "DATABASE_SCHEMA is no longer the first usable schema on a pooled connection; check that it exists and that the login has USAGE on it"}
		}
		if next == nil {
			return true, nil
		}
		return next(ctx, conn)
	}
}

// CheckMetadataCorpus verifies that the bound schema holds a migrated corpus
// for this connection: its migration history, vector state and writer gate.
// It does nothing when no schema is bound. A failed read reports
// ErrMetadataSchema when the server says the schema is missing, unreadable or
// not migrated, and otherwise its failure classes and SQLSTATE codes, matching
// ErrConnect, as a failed ping does.
func (c *Client) CheckMetadataCorpus(ctx context.Context) error {
	if c.metadataSchema == "" {
		return nil
	}
	var current, history, state, gate bool
	if err := c.Pool.QueryRow(ctx, `SELECT pg_catalog.current_schema() = $1,
		pg_catalog.to_regclass($2) IS NOT NULL,
		pg_catalog.to_regclass($3) IS NOT NULL,
		pg_catalog.to_regprocedure($4) IS NOT NULL`,
		c.metadataSchema, c.metadataName("schema_migrations"), c.metadataName("vector_state"), c.metadataName("vector_writer_state()")).
		Scan(&current, &history, &state, &gate); err != nil {
		return corpusCheckFailure(ctx, err)
	}
	switch {
	case !current:
		return &metadataSchemaError{detail: "DATABASE_SCHEMA is not the first usable schema"}
	case !history:
		return &metadataSchemaError{detail: "DATABASE_SCHEMA has no migration history; apply the migrations to it first"}
	case !state || !gate:
		return &metadataSchemaError{detail: "DATABASE_SCHEMA is not a migrated corpus; apply the migrations to it first"}
	}
	return nil
}

// metadataSchemaReadError maps the server errors that mean the bound schema is
// missing, unreadable or not migrated to ErrMetadataSchema, so that the text
// carries no schema name. Other errors are returned unchanged.
func metadataSchemaReadError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "42501", "3F000", "42883", "42P01":
			return &metadataSchemaError{detail: "the metadata schema is missing, not migrated or not granted to the login; check its existence, USAGE and EXECUTE"}
		}
	}
	return err
}

// corpusCheckFailure maps a failed corpus check. A statement error that means
// the bound schema is missing, unreadable or not migrated becomes
// ErrMetadataSchema, and a binding refusal keeps its own value-free text. Any
// other failure, including a failed replacement connection that arrives
// already reported by class, is reduced to its failure classes and SQLSTATE
// codes as a failed ping is, so the text never carries a server message or
// connection values.
func corpusCheckFailure(ctx context.Context, err error) error {
	var connectErr *pgconn.ConnectError
	if !errors.Is(err, ErrMetadataSchema) && !errors.Is(err, ErrConnect) && !errors.As(err, &connectErr) {
		if mapped := metadataSchemaReadError(err); errors.Is(mapped, ErrMetadataSchema) {
			return fmt.Errorf("postgres: %s: %w", corpusCheckStep, mapped)
		}
	}
	return connectFailure(ctx, corpusCheckStep, err)
}

// wrapGateRead labels a failed gate read, leaving binding refusals as they are.
func wrapGateRead(err error) error {
	if errors.Is(err, ErrMetadataSchema) {
		return err
	}
	return fmt.Errorf("postgres: read vector state: %w", err)
}

// readWriterGate reads the writer gate from the schema prefix. With a bound
// schema it also reads the namespaces that the unqualified gate and state
// resolve to and refuses when either differs from the bound schema, so a
// search-path change in the session cannot move admission or freeze elsewhere.
// The check shares the gate statement and adds no round trip.
func (c *Client) readWriterGate(ctx context.Context, q queryRower, prefix, columns string, dest ...any) error {
	if c.metadataSchema == "" {
		return q.QueryRow(ctx, `SELECT `+columns+` FROM `+prefix+`vector_writer_state()`).Scan(dest...)
	}
	var gate, state *string
	err := q.QueryRow(ctx, `SELECT `+columns+`,
		(SELECT n.nspname FROM pg_catalog.pg_proc p JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
			WHERE p.oid = pg_catalog.to_regprocedure('vector_writer_state()')),
		(SELECT n.nspname FROM pg_catalog.pg_class r JOIN pg_catalog.pg_namespace n ON n.oid = r.relnamespace
			WHERE r.oid = pg_catalog.to_regclass('vector_state'))
		FROM `+prefix+`vector_writer_state()`).Scan(append(dest, &gate, &state)...)
	if err != nil {
		return metadataSchemaReadError(err)
	}
	if !c.resolvesMetadataSchema(gate, state) {
		return &metadataSchemaError{detail: "the writer gate or vector state resolves outside the metadata schema"}
	}
	return nil
}

// resolvesMetadataSchema reports whether both resolved namespaces are the
// bound schema. A missing object never matches.
func (c *Client) resolvesMetadataSchema(gate, state *string) bool {
	return gate != nil && state != nil && *gate == c.metadataSchema && *state == c.metadataSchema
}
