package postgres

import "github.com/jackc/pgx/v5"

// endLostSession closes the socket of a dedicated connection that pgx has
// already marked closed. It does nothing for nil or healthy connections.
func endLostSession(conn *pgx.Conn) {
	if conn != nil && conn.IsClosed() {
		discardTransport(conn)
	}
}
