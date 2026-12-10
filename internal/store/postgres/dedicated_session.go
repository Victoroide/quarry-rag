package postgres

import (
	"context"
	"crypto/tls"

	"github.com/jackc/pgx/v5"
)

// discardTransport closes the socket of a connection that pgx has already
// marked closed. pgx otherwise finishes such a connection asynchronously,
// and PostgreSQL keeps the session and its advisory locks until the socket
// closes.
func discardTransport(conn *pgx.Conn) {
	select {
	case <-conn.PgConn().CleanupDone():
		return
	default:
	}
	transport := conn.PgConn().Conn()
	if secure, ok := transport.(*tls.Conn); ok {
		// Closing the TLS connection can write a close notification.
		transport = secure.NetConn()
	}
	_ = transport.Close()
}

// endDedicatedSession ends a connection opened outside the pool. A healthy
// connection is closed gracefully within ctx. For a connection that pgx has
// already marked closed, the socket is closed at once, so PostgreSQL ends the
// session and releases its locks when it sees the connection close, instead of
// after pgx's asynchronous cleanup.
func endDedicatedSession(ctx context.Context, conn *pgx.Conn) {
	if conn.IsClosed() {
		discardTransport(conn)
		return
	}
	_ = conn.Close(ctx)
}

// endLostSession closes the socket of a dedicated connection that pgx has
// already marked closed. It does nothing for nil or healthy connections.
func endLostSession(conn *pgx.Conn) {
	if conn != nil && conn.IsClosed() {
		discardTransport(conn)
	}
}
