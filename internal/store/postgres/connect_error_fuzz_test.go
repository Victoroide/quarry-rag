package postgres

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// connectClasses is every class a connection failure may name besides the
// server error classes, which carry a SQLSTATE.
var connectClasses = map[string]struct{}{
	classCanceled: {}, classTimedOut: {}, classServerError: {}, classTLS: {}, classAuth: {},
	classTargetSession: {}, classProtocol: {}, classDNS: {}, classRefused: {}, classClosed: {},
	classNetwork: {}, classFailed: {},
}

func FuzzConnectFailureText(f *testing.F) {
	for _, stage := range connectStages {
		f.Add(stage.stage)
	}
	f.Add("")
	f.Add(": ")
	f.Add("tls error")
	f.Add("28P01")
	f.Add("28p01")
	f.Add("28P01\n<script>")
	f.Add("failed to connect to `user=" + configTestUser + " database=" + configTestDatabase + "`: " + configTestHost)
	f.Add(strings.Repeat("a", 4096))

	f.Fuzz(func(t *testing.T, text string) {
		err := connectFailure(t.Context(), "ping", fmt.Errorf("%s: %w", text, errors.Join(
			fmt.Errorf("%s: %w", text, fmt.Errorf("%s", text)),
			&net.OpError{Op: "dial", Err: fmt.Errorf("%s", text)},
			&pgconn.PgError{Code: text, Message: text, Detail: text},
		)))
		const prefix = "postgres: ping: "
		message := err.Error()
		require.True(t, strings.HasPrefix(message, prefix), message)
		for class := range strings.SplitSeq(strings.TrimPrefix(message, prefix), "; ") {
			if code, ok := strings.CutPrefix(class, classServerError+" SQLSTATE "); ok {
				require.True(t, validSQLState(code), message)
				continue
			}
			_, known := connectClasses[class]
			require.True(t, known, "unexpected class %q in %q", class, message)
		}
		require.ErrorIs(t, err, ErrConnect)
		require.NotErrorAs(t, err, new(*pgconn.ConnectError))
		var server *pgconn.PgError
		if errors.As(err, &server) {
			require.Empty(t, server.Message)
			require.Empty(t, server.Detail)
			require.True(t, validSQLState(server.Code))
		}
	})
}
