package postgres

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// WriterSettlementCandidate is a journal row in start order. Blocking names
// the first reason the row cannot settle, and is empty when only the Pinecone
// watermarks remain to be checked. RequiredLSNs is parallel to Namespaces and
// holds the highest acknowledged request sequence number of each namespace;
// both are empty for a blocked row.
type WriterSettlementCandidate struct {
	OperationID  uuid.UUID
	SenderID     uuid.UUID
	Kind         string
	VectorStore  string
	VectorTarget string
	VectorHost   string
	// StartedAt is the journal start time; with OperationID it is the
	// position of the next page.
	StartedAt    time.Time
	Namespaces   []string
	RequiredLSNs []uint64
	Blocking     string
}

// Position returns the position that lists the rows after this one.
func (c WriterSettlementCandidate) Position() WriterSettlementPosition {
	return WriterSettlementPosition{StartedAt: c.StartedAt, OperationID: c.OperationID}
}

// WriterSettlementPosition is a place in the journal's start order, the
// last row of a page. The zero value is before the oldest row.
type WriterSettlementPosition struct {
	StartedAt   time.Time
	OperationID uuid.UUID
}

// ErrWriterSettlementUnavailable reports a schema without migrations 050 and
// 054 or a login without EXECUTE on the settlement functions.
var ErrWriterSettlementUnavailable = errors.New("postgres: writer settlement is unavailable")

// writerSettlementLimit is the most rows the candidates function returns.
const writerSettlementLimit = 1000

// beginWriterSettlement opens the READ COMMITTED transaction that settlement
// requires and checks, before any call, that both settlement functions exist
// in the bound schema and that this login may execute them.
func (c *Client) beginWriterSettlement(ctx context.Context) (pgx.Tx, string, error) {
	tx, err := c.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, "", err
	}
	schema, err := c.writerOperationSchema(ctx, tx)
	if err != nil {
		rollbackFencedWriterTx(ctx, tx)
		return nil, "", err
	}
	if schema == "" {
		rollbackFencedWriterTx(ctx, tx)
		return nil, "", fmt.Errorf("%w: the schema has no vector writer state", ErrWriterSettlementUnavailable)
	}
	const candidates, settle = "vector_writer_operation_settlement_candidates", "vector_writer_operation_settle"
	var candidatesFound, settleFound, candidatesAllowed, settleAllowed bool
	if err = tx.QueryRow(ctx, `SELECT c IS NOT NULL, s IS NOT NULL,
			COALESCE(has_function_privilege(c::oid, 'EXECUTE'), FALSE),
			COALESCE(has_function_privilege(s::oid, 'EXECUTE'), FALSE)
		FROM to_regprocedure($1) AS c, to_regprocedure($2) AS s`,
		schema+candidates+"(timestamp with time zone,uuid,integer)", schema+settle+"(uuid,uuid,text,text[],numeric[])").
		Scan(&candidatesFound, &settleFound, &candidatesAllowed, &settleAllowed); err != nil {
		rollbackFencedWriterTx(ctx, tx)
		return nil, "", err
	}
	var unavailable error
	switch {
	case !candidatesFound:
		unavailable = fmt.Errorf("%w: %s is missing; apply migration 054", ErrWriterSettlementUnavailable, candidates)
	case !settleFound:
		unavailable = fmt.Errorf("%w: %s is missing; apply migration 050", ErrWriterSettlementUnavailable, settle)
	case !candidatesAllowed:
		unavailable = fmt.Errorf("%w: EXECUTE on %s is required; run settlement as the metadata owner", ErrWriterSettlementUnavailable, candidates)
	case !settleAllowed:
		unavailable = fmt.Errorf("%w: EXECUTE on %s is required; run settlement as the metadata owner", ErrWriterSettlementUnavailable, settle)
	}
	if unavailable != nil {
		rollbackFencedWriterTx(ctx, tx)
		return nil, "", unavailable
	}
	return tx, schema, nil
}

// WriterSettlementCandidates lists at most limit journal rows after the
// position, and never more than 1000, in start order with their blocking
// reason and, for rows without one, the sequence numbers the pinned host must
// have indexed. The zero position lists from the oldest row; the last row's
// Position lists the next page.
func (c *Client) WriterSettlementCandidates(ctx context.Context, after WriterSettlementPosition, limit int) ([]WriterSettlementCandidate, error) {
	tx, schema, err := c.beginWriterSettlement(ctx)
	if err != nil {
		return nil, err
	}
	defer rollbackFencedWriterTx(ctx, tx)
	limit = min(max(limit, 0), writerSettlementLimit)
	var afterStarted *time.Time
	var afterOperation *uuid.UUID
	if !after.StartedAt.IsZero() || after.OperationID != uuid.Nil {
		afterStarted, afterOperation = &after.StartedAt, &after.OperationID
	}
	rows, err := tx.Query(ctx, `SELECT operation_id, sender_id, kind, vector_store, vector_target, COALESCE(vector_host, ''),
		started_at, namespaces, namespace_lsns::text[], COALESCE(blocking, '')
		FROM `+schema+`vector_writer_operation_settlement_candidates($1::timestamptz, $2::uuid, $3)`, afterStarted, afterOperation, limit)
	if err != nil {
		return nil, fmt.Errorf("postgres: list writer settlement candidates: %w", err)
	}
	defer rows.Close()
	var candidates []WriterSettlementCandidate
	for rows.Next() {
		var candidate WriterSettlementCandidate
		var lsns []string
		if err = rows.Scan(&candidate.OperationID, &candidate.SenderID, &candidate.Kind, &candidate.VectorStore,
			&candidate.VectorTarget, &candidate.VectorHost, &candidate.StartedAt, &candidate.Namespaces, &lsns, &candidate.Blocking); err != nil {
			return nil, fmt.Errorf("postgres: read writer settlement candidate: %w", err)
		}
		if len(lsns) != len(candidate.Namespaces) {
			return nil, fmt.Errorf("postgres: writer settlement candidate %s lists %d namespaces and %d sequence numbers",
				candidate.OperationID, len(candidate.Namespaces), len(lsns))
		}
		candidate.RequiredLSNs = make([]uint64, len(lsns))
		for i, lsn := range lsns {
			if candidate.RequiredLSNs[i], err = strconv.ParseUint(lsn, 10, 64); err != nil {
				return nil, fmt.Errorf("postgres: writer settlement candidate %s has an invalid sequence number: %w", candidate.OperationID, err)
			}
		}
		candidates = append(candidates, candidate)
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres: list writer settlement candidates: %w", err)
	}
	return candidates, nil
}

// SettleWriterOperation removes a released journal row when the database,
// under the row lock, confirms every settlement condition again. host is the
// pinned index host the watermarks were read from, and watermarks maps each
// Pinecone namespace to the indexed sequence number read there. It reports
// false, with nothing changed, when any condition fails.
func (c *Client) SettleWriterOperation(ctx context.Context, operation, sender uuid.UUID, host string, watermarks map[string]uint64) (bool, error) {
	tx, schema, err := c.beginWriterSettlement(ctx)
	if err != nil {
		return false, err
	}
	defer rollbackFencedWriterTx(ctx, tx)
	namespaces := slices.Sorted(maps.Keys(watermarks))
	values := make([]string, len(namespaces))
	for i, namespace := range namespaces {
		values[i] = strconv.FormatUint(watermarks[namespace], 10)
	}
	if namespaces == nil {
		// An empty array, not NULL: the function refuses NULL arrays.
		namespaces = []string{}
	}
	var settled bool
	if err = tx.QueryRow(ctx, `SELECT `+schema+`vector_writer_operation_settle($1, $2, NULLIF($3, ''), $4::text[], $5::text[]::numeric[])`,
		operation, sender, host, namespaces, values).Scan(&settled); err != nil {
		return false, fmt.Errorf("postgres: settle writer operation %s: %w", operation, err)
	}
	if !settled {
		return false, nil
	}
	if err = tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("postgres: commit writer operation %s settlement: %w", operation, err)
	}
	return true, nil
}
