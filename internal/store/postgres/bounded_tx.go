package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// withBoundedTx runs fn in a transaction and commits it, as pgx.BeginTxFunc
// does, but rolls back with rollbackFencedWriterTx, so a canceled or expired
// caller still sends ROLLBACK within its own deadline and keeps the connection.
func withBoundedTx(ctx context.Context, begin func(context.Context, pgx.TxOptions) (pgx.Tx, error), options pgx.TxOptions, fn func(pgx.Tx) error) error {
	tx, err := begin(ctx, options)
	if err != nil {
		return err
	}
	defer rollbackFencedWriterTx(ctx, tx)
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
