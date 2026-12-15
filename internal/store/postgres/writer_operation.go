package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strconv"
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

// ErrWriterOperationAttemptLimit reports that a single writer operation has
// exhausted the PostgreSQL INTEGER sequence range for attempt records.
var ErrWriterOperationAttemptLimit = fmt.Errorf("postgres: writer operation reached the attempt limit of %d; split the run", math.MaxInt32)

var errWriterReservationMissing = errors.New("postgres: writer operation reservation missing")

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
func (c *Client) writerOperationSchema(ctx context.Context, q queryRower) (string, error) {
	var gate, state *string
	err := q.QueryRow(ctx, `SELECT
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

// writerAttemptRoutines are the journal functions that record provider
// evidence, in the order a missing grant is reported.
var writerAttemptRoutines = []struct{ name, signature string }{
	{"vector_writer_operation_attempt", "(uuid,uuid,integer,text,text)"},
	{"vector_writer_operation_attempt_reply", "(uuid,uuid,integer,text,numeric,text)"},
	{"vector_writer_operation_release", "(uuid,uuid,boolean)"},
}

// writerAttemptsSupported reports whether the schema records provider
// attempts. A schema that has only some of the pieces is refused, because a
// partial migration cannot prove what a sender did.
func writerAttemptsSupported(ctx context.Context, tx pgx.Tx, schema string) (bool, error) {
	var table, column, attempt, reply, release bool
	err := tx.QueryRow(ctx, `SELECT to_regclass($1||'vector_writer_operation_attempts') IS NOT NULL,
		EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid=to_regclass($1||'vector_writer_operations')
			AND attname='released_at' AND NOT attisdropped),
		to_regprocedure($1||'vector_writer_operation_attempt(uuid,uuid,integer,text,text)') IS NOT NULL,
		to_regprocedure($1||'vector_writer_operation_attempt_reply(uuid,uuid,integer,text,numeric,text)') IS NOT NULL,
		to_regprocedure($1||'vector_writer_operation_release(uuid,uuid,boolean)') IS NOT NULL`, schema).
		Scan(&table, &column, &attempt, &reply, &release)
	if err != nil {
		return false, err
	}
	if table != column || table != attempt || table != reply || table != release {
		return false, errors.New("postgres: incomplete writer attempt schema")
	}
	return table, nil
}

func requireWriterOperationPrivileges(ctx context.Context, tx pgx.Tx, schema string, attempts bool) error {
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
	if !attempts {
		return nil
	}
	// The barrier must never silently fall back to unrecorded attempts, so a
	// login that predates the attempt grants is refused by name.
	for _, routine := range writerAttemptRoutines {
		if err := tx.QueryRow(ctx, `SELECT has_function_privilege($1, 'EXECUTE')`,
			schema+routine.name+routine.signature).Scan(&allowed); err != nil {
			return err
		}
		if !allowed {
			return fmt.Errorf("postgres: writer attempt privileges are required: EXECUTE on %s", routine.name)
		}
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
	attempts, err := writerAttemptsSupported(ctx, guard, schema)
	if err != nil {
		return fmt.Errorf("postgres: check writer attempt support: %w", err)
	}
	if privilegeErr := requireWriterOperationPrivileges(ctx, guard, schema, attempts); privilegeErr != nil {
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

	state := externalWriterState{}
	if attempts {
		state.register = func(ctx context.Context, seq int, target domain.ExternalWriterTarget) error {
			var namespace *string
			if target.Provider == domain.ExternalWriterProviderPinecone {
				namespace = &target.Namespace
			}
			return c.confirmWriterOperationChange(ctx, `SELECT `+schema+`vector_writer_operation_attempt($1,$2,$3,$4,$5)`,
				op, sender, seq, target.Provider, namespace)
		}
		state.reply = func(ctx context.Context, seq int, provider string, reply domain.ExternalWriterReply) error {
			outcome := "unconfirmed"
			switch reply.Outcome {
			case domain.ExternalWriterNotSent, domain.ExternalWriterRejected:
				outcome = "rejected"
			case domain.ExternalWriterAcknowledged:
				outcome = "acknowledged"
			}
			var lsn, requestID *string
			if outcome == "acknowledged" && provider == domain.ExternalWriterProviderPinecone && reply.HasLSN {
				value := strconv.FormatUint(reply.RequestLSN, 10)
				lsn = &value
			}
			if provider == domain.ExternalWriterProviderS3 && domain.ValidWriterRequestID(reply.RequestID) {
				requestID = &reply.RequestID
			}
			return c.confirmWriterOperationChange(ctx,
				`SELECT `+schema+`vector_writer_operation_attempt_reply($1,$2,$3,$4,$5::text::numeric,$6)`,
				op, sender, seq, outcome, lsn, requestID)
		}
	} else {
		state.mark = func(ctx context.Context) error {
			return c.confirmWriterOperationChange(ctx, `SELECT `+schema+`vector_writer_operation_mark($1,$2)`, op, sender)
		}
	}
	defer state.close()
	workErr := ctx.Err()
	if workErr == nil {
		workCtx := context.WithValue(ctx, writerSQLSettlementKey{}, &state)
		workErr = work(domain.WithExternalWriterDispatch(workCtx, state.dispatch), nil)
	}
	settled := state.close()
	if !settled {
		if attempts {
			// Declare that no further attempt follows, so settlement may judge the
			// recorded evidence, and then mark any attempt whose registration
			// commit failed as rejected. A failed release leaves the unreleased
			// row for the manual procedure and does not change the work's result.
			releaseErr, rejectErr := state.releaseThenReject(ctx, func(ctx context.Context) error {
				return c.releaseWriterOperation(ctx, schema, op, sender, state.sqlUnconfirmed())
			})
			if releaseErr != nil {
				slog.WarnContext(context.WithoutCancel(ctx), "writer operation release unconfirmed", "operation_id", op, "error", releaseErr)
			} else if rejectErr != nil && !errors.Is(rejectErr, errWriterReservationMissing) {
				slog.WarnContext(context.WithoutCancel(ctx), "writer attempt rejection unconfirmed", "operation_id", op, "error", rejectErr)
			}
		}
		return workErr
	}
	completionCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writerOperationCompletionTimeout)
	defer cancel()
	if err = c.confirmWriterOperationChange(completionCtx, `SELECT `+schema+`vector_writer_operation_finish($1,$2)`, op, sender); err != nil {
		if attempts {
			if releaseErr := c.releaseWriterOperation(ctx, schema, op, sender, false); releaseErr != nil && !errors.Is(releaseErr, errWriterReservationMissing) {
				slog.WarnContext(context.WithoutCancel(ctx), "writer operation release unconfirmed", "operation_id", op, "error", releaseErr)
			}
		}
		finishErr := &WriterOperationFinishError{OperationID: op, err: err}
		if workErr != nil {
			return errors.Join(workErr, finishErr)
		}
		return finishErr
	}
	return workErr
}

var _ domain.WriterOperationRunner = (*Client)(nil)

// releaseWriterOperation declares that the sender makes no further attempt
// for op, on its own completion deadline and without the caller's cancellation.
func (c *Client) releaseWriterOperation(ctx context.Context, schema string, op, sender uuid.UUID, sqlUnconfirmed bool) error {
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writerOperationCompletionTimeout)
	defer cancel()
	return c.confirmWriterOperationChange(releaseCtx,
		`SELECT `+schema+`vector_writer_operation_release($1,$2,$3)`, op, sender, sqlUnconfirmed)
}

func (c *Client) confirmWriterOperationChange(ctx context.Context, query string, args ...any) error {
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
	if scanErr := tx.QueryRow(ctx, query, args...).Scan(&changed); scanErr != nil {
		return scanErr
	}
	if !changed {
		return errWriterReservationMissing
	}
	return tx.Commit(ctx)
}

// externalWriterState tracks the provider attempts of one enrolled operation.
// With register and reply it journals every attempt; with only mark it keeps
// the earlier behavior of a single dispatch mark.
type externalWriterState struct {
	mu sync.Mutex
	// journalMu serializes journal writes, so that a fixture-shaped removal
	// session, which is a single connection, never carries two at once.
	// It is taken after mu, and never the other way around.
	journalMu      sync.Mutex
	mark           func(context.Context) error
	register       func(ctx context.Context, seq int, target domain.ExternalWriterTarget) error
	reply          func(ctx context.Context, seq int, provider string, reply domain.ExternalWriterReply) error
	markErr        error
	seq            int
	unsent         int
	unsentProvider string
	active         int
	// unsettled is set when an attempt may still take effect or its evidence
	// is not recorded. acknowledged is set for a Pinecone mutation that
	// cannot be confirmed in process.
	unsettled    bool
	acknowledged bool
	sqlUnknown   bool
	closed       bool
}

func (s *externalWriterState) start(ctx context.Context, target domain.ExternalWriterTarget) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, errors.New("postgres: writer operation ended before dispatch")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if s.markErr == nil {
		switch {
		case s.register != nil:
			if s.seq >= math.MaxInt32 {
				s.markErr = ErrWriterOperationAttemptLimit
			} else {
				s.seq++
				s.journalMu.Lock()
				s.markErr = s.register(ctx, s.seq, target)
				s.journalMu.Unlock()
				if s.markErr != nil {
					s.unsent = s.seq
					s.unsentProvider = target.Provider
				}
			}
		case s.mark != nil:
			s.markErr = s.mark(ctx)
			s.mark = nil
		}
	}
	if s.markErr != nil {
		if errors.Is(s.markErr, ErrWriterOperationAttemptLimit) {
			return 0, s.markErr
		}
		return 0, fmt.Errorf("postgres: confirm writer operation dispatch: %w", s.markErr)
	}
	s.active++
	return s.seq, nil
}

func (s *externalWriterState) dispatch(ctx context.Context, target domain.ExternalWriterTarget, send domain.ExternalWriterAttempt) error {
	seq, err := s.start(ctx, target)
	if err != nil {
		return err
	}
	// A panic or an invalid reply leaves the attempt unconfirmed.
	reply := domain.ExternalWriterReply{Outcome: domain.ExternalWriterUnconfirmed}
	defer func() { s.finish(ctx, seq, target, reply) }()
	if err = ctx.Err(); err != nil {
		// The attempt is recorded and was never sent: its reply says so.
		reply = domain.ExternalWriterReply{Outcome: domain.ExternalWriterNotSent}
		return err
	}
	reply, err = send(ctx)
	return err
}

// finish records the reply of an attempt and classifies it for the closing
// decision. The reply write never depends on the caller's cancellation, and a
// reply that cannot be recorded leaves the attempt pending.
func (s *externalWriterState) finish(ctx context.Context, seq int, target domain.ExternalWriterTarget, reply domain.ExternalWriterReply) {
	if reply.Outcome < domain.ExternalWriterNotSent || reply.Outcome > domain.ExternalWriterUnconfirmed {
		reply = domain.ExternalWriterReply{Outcome: domain.ExternalWriterUnconfirmed}
	}
	var replyErr error
	if s.reply != nil {
		replyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writerOperationCompletionTimeout)
		s.journalMu.Lock()
		replyErr = s.reply(replyCtx, seq, target.Provider, reply)
		s.journalMu.Unlock()
		cancel()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active--
	switch {
	case replyErr != nil:
		s.unsettled = true
	case reply.Outcome == domain.ExternalWriterNotSent || reply.Outcome == domain.ExternalWriterRejected:
	case reply.Outcome == domain.ExternalWriterAcknowledged && target.Provider == domain.ExternalWriterProviderS3:
	case reply.Outcome == domain.ExternalWriterAcknowledged:
		s.acknowledged = true
	default:
		s.unsettled = true
	}
}

// close ends dispatching and reports whether every attempt and SQL reply is
// settled in process, so the reservation can be finished.
func (s *externalWriterState) close() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return !s.unsettled && !s.acknowledged && !s.sqlUnknown && s.active == 0 && s.markErr == nil
}

func (s *externalWriterState) sqlUnconfirmed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sqlUnknown
}

// rejectUnsent records the attempt whose registration failed as rejected:
// it was never sent. The runner calls it only after the operation was
// released, whose row lock waits for a registration commit in flight.
func (s *externalWriterState) rejectUnsent(ctx context.Context) error {
	s.mu.Lock()
	seq, provider, reply := s.unsent, s.unsentProvider, s.reply
	s.mu.Unlock()
	if seq == 0 || reply == nil {
		return nil
	}
	replyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writerOperationCompletionTimeout)
	defer cancel()
	s.journalMu.Lock()
	defer s.journalMu.Unlock()
	return reply(replyCtx, seq, provider, domain.ExternalWriterReply{Outcome: domain.ExternalWriterNotSent})
}

// releaseThenReject releases the operation and, only once that succeeded,
// records the attempt whose registration failed as rejected.
func (s *externalWriterState) releaseThenReject(ctx context.Context, release func(context.Context) error) (releaseErr, rejectErr error) {
	if err := release(ctx); err != nil {
		return err, nil
	}
	return nil, s.rejectUnsent(ctx)
}
