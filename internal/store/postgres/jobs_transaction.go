package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

const ingestTxRollbackTimeout = 3 * time.Second

// rollbackIngestTx rolls back an ingest admission or job transaction within
// ingestTxRollbackTimeout, on a context that keeps the caller's values but not
// its cancellation. A rollback that PostgreSQL does not confirm in time closes
// the connection, and the server releases the transaction's locks when that
// session ends.
func rollbackIngestTx(ctx context.Context, tx pgx.Tx) {
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ingestTxRollbackTimeout)
	defer cancel()
	_ = tx.Rollback(rollbackCtx)
}
