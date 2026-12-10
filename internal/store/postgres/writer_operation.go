package postgres

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var (
	writerOperationSender       = sync.OnceValue(uuid.New)
	writerOperationProcessStart = time.Now()
)

func writerOperationProcessHost() string {
	host, err := os.Hostname()
	if err != nil {
		return ""
	}
	return sanitizeWriterProcessHost(host)
}

func sanitizeWriterProcessHost(host string) string {
	// The journal CHECK rejects control characters under the database's
	// locale, which can include line and paragraph separators; keep only
	// graphic text so a hostname never fails the reservation insert.
	if len(host) > 255 || !utf8.ValidString(host) || strings.ContainsFunc(host, func(r rune) bool { return !unicode.IsGraphic(r) }) {
		return ""
	}
	return host
}

const writerOperationCompletionTimeout = 5 * time.Second

// ErrWriterOperationsPending identifies the bounded set of reservations
// preventing a freeze. The count includes reservations beyond the sample.
type ErrWriterOperationsPending struct {
	Count        int64
	OperationIDs []uuid.UUID
}

func (e *ErrWriterOperationsPending) Error() string {
	return fmt.Sprintf("postgres: %d writer operations pending (sample %v); retry after settlement", e.Count, e.OperationIDs)
}

// WriterOperationFinishError reports an unconfirmed reservation finish.
// Operators can look up the exact operation in the journal.
type WriterOperationFinishError struct {
	OperationID uuid.UUID
	err         error
}

func (e *WriterOperationFinishError) Error() string {
	return "postgres: writer operation finish unconfirmed"
}

func (e *WriterOperationFinishError) Unwrap() error { return e.err }

// writerOperationSchema binds admission and freeze to the schema of the
// resolved vector_writer_state() gate and requires vector_state to resolve to
// that same schema. Both missing indicates a pre-016 legacy schema. With a
// bound metadata schema, both must resolve to it and anything else is refused.
func (c *Client) writerOperationSchema(ctx context.Context, tx pgx.Tx) (string, error) {
	var gate, state *string
	err := tx.QueryRow(ctx, `SELECT
		(SELECT n.nspname FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
			WHERE p.oid = to_regprocedure('vector_writer_state()')),
		(SELECT n.nspname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE c.oid = to_regclass('vector_state'))`).Scan(&gate, &state)
	if err != nil {
		return "", err
	}
	if c.metadataSchema != "" {
		if !c.resolvesMetadataSchema(gate, state) {
			return "", &metadataSchemaError{detail: "the writer gate or vector state resolves outside the metadata schema"}
		}
		return c.prefix, nil
	}
	if gate == nil && state == nil {
		return "", nil
	}
	if gate == nil || state == nil || *gate != *state {
		return "", errors.New("postgres: vector writer gate and state resolve to different schemas")
	}
	return pgx.Identifier{*gate}.Sanitize() + ".", nil
}

func writerOperationSupported(ctx context.Context, tx pgx.Tx, schema string) (bool, error) {
	if schema == "" {
		return false, nil
	}
	var getter, table, column, begin, mark, finish, drain bool
	err := tx.QueryRow(ctx, `SELECT to_regprocedure($1||'vector_writer_operations_enabled()') IS NOT NULL,
		to_regclass($1||'vector_writer_operations') IS NOT NULL,
		EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid=to_regclass($1||'vector_state')
			AND attname='writer_operations_enabled' AND NOT attisdropped),
		to_regprocedure($1||'vector_writer_operation_begin(uuid,uuid,text,text,text,text,integer,timestamptz)') IS NOT NULL,
		to_regprocedure($1||'vector_writer_operation_mark(uuid,uuid)') IS NOT NULL,
		to_regprocedure($1||'vector_writer_operation_finish(uuid,uuid)') IS NOT NULL,
		to_regprocedure($1||'vector_writer_operation_drain_status()') IS NOT NULL`, schema).
		Scan(&getter, &table, &column, &begin, &mark, &finish, &drain)
	if err != nil {
		return false, err
	}
	if getter != table || getter != column || getter != begin || getter != mark || getter != finish || getter != drain {
		return false, errors.New("postgres: incomplete writer operation schema")
	}
	return getter, nil
}

func requireWriterOperationPrivileges(ctx context.Context, tx pgx.Tx, schema string) error {
	var allowed bool
	if err := tx.QueryRow(ctx, `SELECT has_function_privilege($1||'vector_writer_operation_begin(uuid,uuid,text,text,text,text,integer,timestamptz)', 'EXECUTE')
		AND has_function_privilege($1||'vector_writer_operation_mark(uuid,uuid)', 'EXECUTE')
		AND has_function_privilege($1||'vector_writer_operation_finish(uuid,uuid)', 'EXECUTE')`, schema).
		Scan(&allowed); err != nil {
		return err
	}
	if !allowed {
		return errors.New("postgres: writer operation privileges are required")
	}
	return nil
}

func checkWriterOperationsDrained(ctx context.Context, tx pgx.Tx, schema string) error {
	var pending ErrWriterOperationsPending
	if err := tx.QueryRow(ctx, `SELECT pending_count, operation_ids FROM `+schema+`vector_writer_operation_drain_status()`).
		Scan(&pending.Count, &pending.OperationIDs); err != nil {
		return err
	}
	if pending.Count != 0 {
		return &pending
	}
	return nil
}

// RunWriterOperation admits work under the legacy session barrier or, when
// enabled, commits a reservation that survives the loss of that session.
func (c *Client) RunWriterOperation(ctx context.Context, kind domain.WriterOperationKind, target string, work func(context.Context) error) error {
	return c.runWriterOperation(ctx, kind, target, c.gateWriterInSchema, func(ctx context.Context, guard pgx.Tx) error {
		if guard != nil && kind == domain.WriterOperationHeldRelease {
			// A freeze waiting for this guard holds the admission lock and can
			// occupy pooled connections, so the release must not need either.
			ctx = context.WithValue(ctx, heldReleaseGuardKey{}, heldReleaseGuard{client: c, tx: guard})
		}
		return work(ctx)
	})
}

func (c *Client) runWriterOperation(ctx context.Context, kind domain.WriterOperationKind, target string, check func(context.Context, pgx.Tx, string) error, work func(context.Context, pgx.Tx) error) error {
	var schema string
	guard, closeGuard, returnSlot, err := c.openWriterSession(ctx, func(ctx context.Context, tx pgx.Tx) error {
		resolved, err := c.writerOperationSchema(ctx, tx)
		if err != nil {
			return fmt.Errorf("postgres: resolve vector writer schema: %w", err)
		}
		schema = resolved
		return check(ctx, tx, schema)
	})
	if err != nil {
		return err
	}
	defer returnSlot()
	defer closeGuard()

	present, err := writerOperationSupported(ctx, guard, schema)
	if err != nil {
		return fmt.Errorf("postgres: check writer operation support: %w", err)
	}
	var enabled bool
	if present {
		if err = guard.QueryRow(ctx, `SELECT `+schema+`vector_writer_operations_enabled()`).Scan(&enabled); err != nil {
			return fmt.Errorf("postgres: check writer operation mode: %w", err)
		}
	}
	if !enabled {
		return work(ctx, guard)
	}
	if privilegeErr := requireWriterOperationPrivileges(ctx, guard, schema); privilegeErr != nil {
		return privilegeErr
	}
	op, sender := uuid.New(), writerOperationSender()
	generation := c.servingPin().generation
	var enrolled bool
	if err = guard.QueryRow(ctx, `SELECT `+schema+`vector_writer_operation_begin($1,$2,$3,$4,$5,$6,$7,$8)`,
		op, sender, generation, string(kind), target,
		writerOperationProcessHost(), os.Getpid(), writerOperationProcessStart.Truncate(time.Microsecond)).Scan(&enrolled); err != nil {
		return fmt.Errorf("postgres: register writer operation: %w", err)
	}
	if !enrolled {
		return errors.New("postgres: writer operation registration refused")
	}
	// Enrollment now holds the corpus lock even for held recovery. Recheck
	// the actual locked marker before committing to a configured mode.
	if modeErr := c.checkAuthzMode(ctx, guard, `SELECT `+schema+`grant_catalog_corpus_authz_mode()`); modeErr != nil {
		return modeErr
	}
	if err = guard.Commit(ctx); err != nil {
		return fmt.Errorf("postgres: confirm writer operation registration: %w", err)
	}
	closeGuard()

	state := externalWriterState{mark: func(ctx context.Context) error {
		return c.confirmWriterOperationChange(ctx, `SELECT `+schema+`vector_writer_operation_mark($1,$2)`, op, sender)
	}}
	defer state.close()
	workErr := ctx.Err()
	if workErr == nil {
		workCtx := context.WithValue(ctx, writerSQLSettlementKey{}, &state)
		workErr = work(domain.WithExternalWriterDispatch(workCtx, state.dispatch), nil)
	}
	if !state.close() {
		return workErr
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writerOperationCompletionTimeout)
	defer cancel()
	if err = c.confirmWriterOperationChange(finishCtx, `SELECT `+schema+`vector_writer_operation_finish($1,$2)`, op, sender); err != nil {
		finishErr := &WriterOperationFinishError{OperationID: op, err: err}
		if workErr != nil {
			return errors.Join(workErr, finishErr)
		}
		return finishErr
	}
	return workErr
}

var _ domain.WriterOperationRunner = (*Client)(nil)

func (c *Client) confirmWriterOperationChange(ctx context.Context, query string, op, sender uuid.UUID) error {
	begin := c.Pool.BeginTx
	if conn := c.removalSession(ctx); conn != nil {
		// A fixture-shaped ordinary deletion can hold the only pooled session
		// while its provider attempt records the committed dispatch mark.
		begin = conn.BeginTx
	}
	tx, err := begin(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer rollbackFencedWriterTx(ctx, tx)
	var changed bool
	if scanErr := tx.QueryRow(ctx, query, op, sender).Scan(&changed); scanErr != nil {
		return scanErr
	}
	if !changed {
		return errors.New("postgres: writer operation reservation missing")
	}
	return tx.Commit(ctx)
}

type externalWriterState struct {
	mu      sync.Mutex
	mark    func(context.Context) error
	markErr error
	active  int
	unknown bool
	closed  bool
}

func (s *externalWriterState) start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("postgres: writer operation ended before dispatch")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.mark != nil {
		s.markErr = s.mark(ctx)
		s.mark = nil
	}
	if s.markErr != nil {
		return fmt.Errorf("postgres: confirm writer operation dispatch: %w", s.markErr)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.active++
	return nil
}

func (s *externalWriterState) dispatch(ctx context.Context, send domain.ExternalWriterAttempt) error {
	if err := s.start(ctx); err != nil {
		return err
	}
	settled := false
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.active--
		s.unknown = s.unknown || !settled
	}()
	var err error
	settled, err = send(ctx)
	return err
}

func (s *externalWriterState) close() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return !s.unknown && s.active == 0 && s.markErr == nil
}
