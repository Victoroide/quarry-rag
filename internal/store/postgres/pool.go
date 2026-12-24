package postgres

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Pool is the client's connection pool. A failure to open a new connection is
// reported by class, like a startup failure, and never with the host, port,
// user, database or password; all other errors pass through unchanged. The
// driver dials lazily inside every method that acquires a connection, so each
// of those methods is overridden here.
type Pool struct {
	*pgxpool.Pool
	broadSearches connectionShare
	rowRights     atomic.Pointer[rowRights]
}

const (
	pooledConnectStep = "connect"
	pooledPingStep    = "ping"
)

// redactConnect replaces a failure to open a pooled connection; any other
// error is returned unchanged.
func redactConnect(ctx context.Context, step string, err error) error {
	var connect *pgconn.ConnectError
	if err == nil || !errors.As(err, &connect) {
		return err
	}
	return connectFailure(ctx, step, err)
}

// Acquire returns a connection from the pool.
func (p *Pool) Acquire(ctx context.Context) (*pgxpool.Conn, error) {
	conn, err := p.Pool.Acquire(ctx)
	return conn, redactConnect(ctx, pooledConnectStep, err)
}

// AcquireFunc runs f on a connection from the pool.
func (p *Pool) AcquireFunc(ctx context.Context, f func(*pgxpool.Conn) error) error {
	conn, err := p.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	return f(conn)
}

// Exec runs a statement on a pooled connection.
func (p *Pool) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tag, err := p.Pool.Exec(ctx, sql, args...)
	return tag, redactConnect(ctx, pooledConnectStep, err)
}

// Query runs a query on a pooled connection. A failure to start it is also reported by the returned rows.
func (p *Pool) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	rows, err := p.Pool.Query(ctx, sql, args...)
	if failure := redactConnect(ctx, pooledConnectStep, err); failure != nil {
		return failedRows{err: failure}, failure
	}
	return rows, nil
}

// QueryRow runs a query on a pooled connection and reports a connection failure from Scan.
func (p *Pool) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return connectRow{ctx: ctx, row: p.Pool.QueryRow(ctx, sql, args...)}
}

// SendBatch sends a batch on a pooled connection.
func (p *Pool) SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	return connectBatch{ctx: ctx, results: p.Pool.SendBatch(ctx, b)}
}

// Begin starts a transaction on a pooled connection.
func (p *Pool) Begin(ctx context.Context) (pgx.Tx, error) {
	return p.BeginTx(ctx, pgx.TxOptions{})
}

// BeginTx starts a transaction with options on a pooled connection.
func (p *Pool) BeginTx(ctx context.Context, options pgx.TxOptions) (pgx.Tx, error) {
	tx, err := p.Pool.BeginTx(ctx, options)
	if failure := redactConnect(ctx, pooledConnectStep, err); failure != nil {
		return nil, failure
	}
	return tx, nil
}

// CopyFrom copies rows into a table on a pooled connection.
func (p *Pool) CopyFrom(ctx context.Context, table pgx.Identifier, columns []string, src pgx.CopyFromSource) (int64, error) {
	copied, err := p.Pool.CopyFrom(ctx, table, columns, src)
	return copied, redactConnect(ctx, pooledConnectStep, err)
}

// Ping checks that the pool can reach the database. A failure to connect is reported as a failed ping.
func (p *Pool) Ping(ctx context.Context) error {
	return redactConnect(ctx, pooledPingStep, p.Pool.Ping(ctx))
}

// connectRow redacts the error that a row reports when its connection could
// not be opened.
type connectRow struct {
	ctx context.Context
	row pgx.Row
}

func (r connectRow) Scan(dest ...any) error {
	return redactConnect(r.ctx, pooledConnectStep, r.row.Scan(dest...))
}

// connectBatch redacts the errors that a batch reports when its connection
// could not be opened.
type connectBatch struct {
	ctx     context.Context
	results pgx.BatchResults
}

func (b connectBatch) Exec() (pgconn.CommandTag, error) {
	tag, err := b.results.Exec()
	return tag, redactConnect(b.ctx, pooledConnectStep, err)
}

func (b connectBatch) Query() (pgx.Rows, error) {
	rows, err := b.results.Query()
	if failure := redactConnect(b.ctx, pooledConnectStep, err); failure != nil {
		return failedRows{err: failure}, failure
	}
	return rows, nil
}

func (b connectBatch) QueryRow() pgx.Row {
	return connectRow{ctx: b.ctx, row: b.results.QueryRow()}
}

func (b connectBatch) Close() error {
	return redactConnect(b.ctx, pooledConnectStep, b.results.Close())
}

// Tx passes through: a transaction that a batch begins is already open.
func (b connectBatch) Tx() pgx.Tx { return b.results.Tx() }

// failedRows is the rows value of a query that could not start.
type failedRows struct{ err error }

func (failedRows) Close()                                       {}
func (r failedRows) Err() error                                 { return r.err }
func (failedRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (failedRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (failedRows) Next() bool                                   { return false }
func (r failedRows) Scan(...any) error                          { return r.err }
func (r failedRows) Values() ([]any, error)                     { return nil, r.err }
func (failedRows) RawValues() [][]byte                          { return nil }
func (failedRows) Conn() *pgx.Conn                              { return nil }
func (failedRows) TypeMap() *pgtype.Map                         { return nil }
