package postgres

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// addressFreeDial wraps dial so that the connections it opens report I/O
// failures without the local or server address. The driver returns these
// errors unchanged from statements, transactions and batches on open
// connections, and the server address comes from DATABASE_URL.
func addressFreeDial(dial pgconn.DialFunc) pgconn.DialFunc {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return addressFreeConn{Conn: conn}, nil
	}
}

// addressFreeConn removes the addresses from the *net.OpError values its
// connection returns. The error keeps its type, operation, network and cause,
// so errors.Is, errors.As, Timeout and pgconn.SafeToRetry see what they saw.
type addressFreeConn struct{ net.Conn }

func (c addressFreeConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	return n, withoutAddresses(err)
}

func (c addressFreeConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	return n, withoutAddresses(err)
}

func (c addressFreeConn) Close() error { return withoutAddresses(c.Conn.Close()) }

func (c addressFreeConn) SetDeadline(t time.Time) error {
	return withoutAddresses(c.Conn.SetDeadline(t))
}

func (c addressFreeConn) SetReadDeadline(t time.Time) error {
	return withoutAddresses(c.Conn.SetReadDeadline(t))
}

func (c addressFreeConn) SetWriteDeadline(t time.Time) error {
	return withoutAddresses(c.Conn.SetWriteDeadline(t))
}

// withoutAddresses returns the first *net.OpError in err's chain without its
// addresses. The standard library's connections return that error outermost,
// so nothing above it is dropped; any other error is returned unchanged.
func withoutAddresses(err error) error {
	var op *net.OpError
	if !errors.As(err, &op) || (op.Source == nil && op.Addr == nil) {
		return err
	}
	return &net.OpError{Op: op.Op, Net: op.Net, Err: op.Err}
}
