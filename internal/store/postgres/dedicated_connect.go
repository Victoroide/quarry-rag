package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// dedicatedConnectStep labels a failed connection opened outside the pool. It
// reads like a failed pooled connection.
const dedicatedConnectStep = "connect"

// connectDedicated opens a session outside the pool. A failure is reported by
// its classes and SQLSTATE codes only, as a failed ping is: the driver error
// names the user, database, host and address, and its configuration holds the
// password.
func connectDedicated(ctx context.Context, config *pgx.ConnConfig) (*pgx.Conn, error) {
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return nil, connectFailure(ctx, dedicatedConnectStep, err)
	}
	return conn, nil
}
