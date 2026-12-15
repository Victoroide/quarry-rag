package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// sessionBeginner starts a transaction on a session or pool that outlives one call.
type sessionBeginner interface {
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}

// beginSession starts a transaction on a session that holds session locks or
// serves later calls. pgx ends a connection whose BEGIN fails without a server
// error, and a context that is already done fails BEGIN that way before
// anything is sent. Returning the context's error first keeps the session, so
// its owner can still release its locks before it closes.
func beginSession(ctx context.Context, session sessionBeginner, options pgx.TxOptions) (pgx.Tx, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return session.BeginTx(ctx, options)
}
