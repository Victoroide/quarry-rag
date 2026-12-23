package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/logctx"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// GrantsActivationResult reports the corpus policy revision and idempotent replay
// state of a corpus cutover command.
type GrantsActivationResult struct {
	AuthzMode     string `json:"authz_mode"`
	Revision      int64  `json:"revision"`
	DryRun        bool   `json:"dry_run"`
	AlreadyActive bool   `json:"already_active"`
}

var (
	_ domain.CorpusModeReader      = (*Client)(nil)
	_ domain.SecurityAuditRecorder = (*Client)(nil)
)

// SetAuthzMode configures the expected corpus authorization mode enforced on
// database gates and publication.
func (c *Client) SetAuthzMode(mode string) {
	c.authzMode.Store(&mode)
}

func (c *Client) configuredAuthzMode() string {
	if p := c.authzMode.Load(); p != nil {
		return *p
	}
	return ""
}

// corpusAuthzModeQuery reads the corpus mode from the bound metadata schema.
func (c *Client) corpusAuthzModeQuery() string {
	return `SELECT ` + c.metadataName(`grant_catalog_corpus_authz_mode()`)
}

// sharedCorpusAuthzModeQuery reads the corpus mode and holds its marker in
// share mode until the transaction ends.
func (c *Client) sharedCorpusAuthzModeQuery() string {
	return `SELECT ` + c.metadataName(`grant_catalog_corpus_authz_mode_shared()`)
}

// CorpusAuthzMode returns the active authorization mode recorded on the corpus.
// A missing or unrecognized marker fails closed.
func (c *Client) CorpusAuthzMode(ctx context.Context) (string, error) {
	return readCorpusAuthzMode(ctx, c.Pool, c.corpusAuthzModeQuery())
}

func readCorpusAuthzMode(ctx context.Context, q queryRower, query string) (string, error) {
	var mode *string
	readErr := q.QueryRow(ctx, query).Scan(&mode)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if readErr != nil {
		return "", fmt.Errorf("postgres: read corpus authz mode: %w", readErr)
	}
	if mode == nil || (*mode != "service" && *mode != "grants") {
		return "", errors.New("postgres: corpus authz mode marker is missing or invalid")
	}
	return *mode, nil
}

func (c *Client) checkAuthzMode(ctx context.Context, q queryRower, query string) error {
	expected := c.configuredAuthzMode()
	if expected == "" {
		return nil
	}
	actual, err := readCorpusAuthzMode(ctx, q, query)
	if err != nil {
		return err
	}
	if actual != expected {
		return fmt.Errorf("%w: replica configured for %q, corpus is %q", domain.ErrAuthzModeMismatch, expected, actual)
	}
	return nil
}

// checkWriterAuthzMode holds the corpus marker in share mode until tx ends.
func (c *Client) checkWriterAuthzMode(ctx context.Context, tx pgx.Tx) error {
	return c.checkAuthzMode(ctx, tx, c.sharedCorpusAuthzModeQuery())
}

// ActivateGrants transitions the corpus authorization mode marker to grants
// inside an operator-only transaction, advancing the policy revision and
// recording the cutover audit event.
func (c *Client) ActivateGrants(ctx context.Context, dryRun bool) (GrantsActivationResult, error) {
	ctx, cancel := context.WithTimeout(ctx, GrantImportTimeout)
	defer cancel()
	options := pgx.TxOptions{IsoLevel: pgx.ReadCommitted}
	if dryRun {
		options = pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	}
	result := GrantsActivationResult{AuthzMode: "grants", DryRun: dryRun}
	err := withBoundedTx(ctx, c.Pool.BeginTx, options, func(tx pgx.Tx) error {
		if _, setupErr := tx.Exec(ctx, `SET LOCAL lock_timeout = '5s'; SET LOCAL statement_timeout = '25s'`); setupErr != nil {
			return setupErr
		}
		if schemaErr := bindMetadataSchema(ctx, tx); schemaErr != nil {
			return schemaErr
		}
		return callCatalog(ctx, tx, func() error {
			return tx.QueryRow(ctx, `SELECT resulting_revision, already_active FROM grant_catalog_activate_grants($1)`, dryRun).
				Scan(&result.Revision, &result.AlreadyActive)
		}, explainSchema)
	})
	if err != nil {
		return GrantsActivationResult{}, grantActivationError(err)
	}
	return result, nil
}

func grantActivationError(err error) error {
	var postgresErr *pgconn.PgError
	if errors.As(err, &postgresErr) {
		switch postgresErr.Code {
		case "QG007":
			return errors.New("grants activation: writer operations must drain before corpus cutover")
		case "QG006":
			return errors.New("grants activation: checkpointed document deletion must be activated first")
		case "QG001", "QG004", "QG005":
			return fmt.Errorf("grants activation: %s", refusalMessage(err, postgresErr))
		default:
			return fmt.Errorf("grants activation failed (SQLSTATE %s)", postgresErr.Code)
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("grants activation interrupted: %w", err)
	}
	return errors.New("grants activation interrupted before confirmation")
}

// auditStatementLimit bounds how long one audit statement holds a connection.
// A caller can wait longer than this for the connection itself.
const auditStatementLimit = 2 * time.Second

// RecordSecurityAudit persists a bounded security audit event using the
// owner-defined audit entry point.
func (c *Client) RecordSecurityAudit(ctx context.Context, event domain.SecurityAuditEvent) error {
	conn, err := c.Pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("postgres: record security audit: %w", err)
	}
	defer conn.Release()
	statementCtx, cancel := context.WithTimeout(ctx, auditStatementLimit)
	defer cancel()
	return recordSecurityAuditTx(statementCtx, conn, event)
}

type auditExecer interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

const securityAuditSelectExpr = `grant_catalog_record_security_audit($1,$2::uuid,$3::uuid,$4,$5,$6,$7,$8::uuid,$9::uuid)`

func securityAuditArgs(ctx context.Context, event domain.SecurityAuditEvent) []any {
	requestID := event.RequestID
	if requestID == "" {
		requestID = logctx.RequestID(ctx)
	}
	if len(requestID) > 128 {
		requestID = requestID[:128]
	}
	reason := event.Reason
	if len(reason) > 128 {
		reason = reason[:128]
	}
	if reason == "" {
		reason = event.Outcome
	}
	return []any{
		requestID,
		nullableAuditUUID(event.TenantID),
		nullableAuditUUID(event.PrincipalID),
		event.PolicyRevision,
		event.Action,
		event.Outcome,
		reason,
		nullableAuditUUID(event.DocumentID),
		nullableAuditUUID(event.Incarnation),
	}
}

func recordSecurityAuditTx(ctx context.Context, db auditExecer, event domain.SecurityAuditEvent) error {
	_, err := db.Exec(ctx, `SELECT `+securityAuditSelectExpr, securityAuditArgs(ctx, event)...)
	if err != nil {
		return fmt.Errorf("postgres: record security audit: %w", err)
	}
	return nil
}

func nullableAuditUUID(raw string) *string {
	if raw == "" {
		return nil
	}
	parsed, err := uuid.Parse(raw)
	if err != nil || parsed == uuid.Nil {
		return nil
	}
	canonical := parsed.String()
	return &canonical
}
