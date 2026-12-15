package postgres

import (
	"context"

	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// clientEncoding is the only client encoding the service can use. Its
	// text parameters and results are UTF-8, and the server-side digests and
	// byte counts compare against UTF-8 bytes.
	clientEncoding = "UTF8"

	clientEncodingDetail = "client_encoding is not UTF8 on a new connection; set it to UTF8 or remove it from the connection settings"
)

// requireUTF8Session refuses a connection whose session does not report the
// UTF8 client encoding. The service sends and reads text as UTF-8, and
// PostgreSQL converts text between the client encoding and the database
// encoding, so any other client encoding corrupts non-ASCII text on the
// server. The check reads the parameter the server reports at startup and adds
// no round trip. next runs only for an accepted session.
func requireUTF8Session(next pgconn.AfterConnectFunc) pgconn.AfterConnectFunc {
	return func(ctx context.Context, conn *pgconn.PgConn) error {
		if conn.ParameterStatus("client_encoding") != clientEncoding {
			return &configError{detail: clientEncodingDetail}
		}
		if next == nil {
			return nil
		}
		return next(ctx, conn)
	}
}
