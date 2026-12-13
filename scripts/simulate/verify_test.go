package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

var postgresConfigEnvVars = []string{
	"PGHOST", "PGPORT", "PGDATABASE", "PGUSER", "PGPASSWORD", "PGPASSFILE",
	"PGSERVICE", "PGSERVICEFILE", "PGSSLMODE", "PGSSLCERT", "PGSSLKEY",
	"PGSSLROOTCERT", "PGSSLPASSWORD", "PGCONNECT_TIMEOUT", "PGTARGETSESSIONATTRS",
	"PGAPPNAME", "PGSSLCERTMODE", "PGSSLSNI", "PGSSLNEGOTIATION", "PGTZ",
	"PGOPTIONS", "PGMINPROTOCOLVERSION", "PGMAXPROTOCOLVERSION", "PGCHANNELBINDING",
	"PGREQUIREAUTH",
}

func isolatePostgresEnv(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	for _, name := range postgresConfigEnvVars {
		t.Setenv(name, "")
		require.NoError(t, os.Unsetenv(name))
	}
}

func TestIsolatePostgresEnvClearsInheritedSettings(t *testing.T) {
	// No sslmode: the default applies unless an inherited setting changes it.
	fixture := (&url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(fixtureUser, fixturePassword),
		Host:   net.JoinHostPort(fixtureHost, "5432"),
		Path:   "/" + fixtureDatabase,
	}).String()
	for _, name := range postgresConfigEnvVars {
		t.Setenv(name, "quarry-invalid")
	}
	_, err := pgxpool.ParseConfig(fixture)
	require.Error(t, err, "the inherited settings must break parsing before isolation")

	isolatePostgresEnv(t)
	for _, name := range postgresConfigEnvVars {
		_, set := os.LookupEnv(name)
		require.False(t, set, name)
	}
	cfg, err := pgxpool.ParseConfig(fixture)
	require.NoError(t, err)
	require.Equal(t, fixtureHost, cfg.ConnConfig.Host)
	require.Equal(t, uint16(5432), cfg.ConnConfig.Port)
	// The default sslmode=prefer tries TLS first and then one plain fallback, so
	// no inherited PGSSLMODE applies.
	require.NotNil(t, cfg.ConnConfig.TLSConfig)
	require.Len(t, cfg.ConnConfig.Fallbacks, 1)
	require.Nil(t, cfg.ConnConfig.Fallbacks[0].TLSConfig)
}

type scanStep struct {
	values []string
	err    error
}

func (s scanStep) Scan(dest ...any) error {
	for i, value := range s.values {
		*dest[i].(*string) = value
	}
	return s.err
}

type fakeQuerier struct {
	t     *testing.T
	steps []scanStep
	calls int
	ids   []string
}

func (q *fakeQuerier) QueryRow(_ context.Context, _ string, args ...any) pgx.Row {
	q.t.Helper()
	require.Less(q.t, q.calls, len(q.steps), "unexpected query")
	q.ids = append(q.ids, args[0].(string))
	step := q.steps[q.calls]
	q.calls++
	return step
}

type waitRecorder struct {
	calls int
	err   error
}

func (w *waitRecorder) wait(context.Context) error {
	w.calls++
	return w.err
}

func refusedConnectError(t *testing.T) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := pgconn.Connect(ctx, fixtureURIDSN(unreachablePort, ""))
	require.ErrorAs(t, err, new(*pgconn.ConnectError))
	return err
}

func readNetworkError() error {
	return fmt.Errorf("failed to receive message: %w", &net.OpError{
		Op: "read", Net: "tcp",
		Source: &net.TCPAddr{IP: net.ParseIP(fixtureHost), Port: 50000},
		Addr:   &net.TCPAddr{IP: net.ParseIP(fixtureHost), Port: 5432},
		Err:    syscall.ECONNRESET,
	})
}

func nullDocTypeError() pgx.ScanArgError {
	return pgx.ScanArgError{ColumnIndex: 1, FieldName: "doc_type", Err: errors.New("cannot scan NULL into *string")}
}

func TestDocumentCheck(t *testing.T) {
	isolatePostgresEnv(t)

	const (
		id                = "guide"
		waitLine          = "Waiting 10 more seconds..."
		checkRetry        = "DB check retry for guide: ERROR "
		refreshRetry      = "DB retry for guide: ERROR "
		refreshOK         = "DB retry: id=guide "
		missing           = "document not found in DB"
		queryFailed       = "document query failed"
		canceled          = "verification canceled"
		wrongType         = "wrong doc_type"
		operatorStop      = "operator stop"
		connectionRefused = "postgres: read: connection refused"
		serverError       = "postgres: read: server error SQLSTATE "
	)
	completed := scanStep{values: []string{"completed", "reference"}}
	otherType := scanStep{values: []string{"completed", "report"}}
	pending := scanStep{values: []string{"pending", "reference"}}
	absent := scanStep{err: pgx.ErrNoRows}
	noRows := pgx.ErrNoRows.Error()
	relationErr := &pgconn.PgError{Code: "42P01", Message: `relation "Corpus A".documents does not exist`}
	leaky := &pgconn.PgError{Code: "08006", Message: "could not reach db.example.test:5432"}
	shutdown := scanStep{err: &pgconn.PgError{Code: "57P01"}}
	partial := scanStep{values: []string{"completed"}, err: nullDocTypeError()}
	partialDetail := "can't scan into dest[1] (col: doc_type): cannot scan NULL into *string"
	refused := scanStep{err: refusedConnectError(t)}
	connectionValues := []string{fixtureUser, fixturePassword, fixtureDatabase, fixtureHost,
		net.JoinHostPort(fixtureHost, unreachablePort), "failed to connect", "user="}

	tests := []struct {
		name              string
		steps             []scanStep
		waits             int
		stopOnWait        bool
		stopOnRefreshRead bool
		expired           bool
		reason, detail    string
		contains, omits   []string
	}{
		{
			name: "completed_first_read", steps: []scanStep{completed},
			contains: []string{"DB: id=guide status=completed doc_type=reference (expected=reference)"},
			omits:    []string{"retry", waitLine},
		},
		{
			name: "missing_then_found", steps: []scanStep{absent, completed}, waits: 1,
			contains: []string{waitLine}, omits: []string{checkRetry, refreshRetry, refreshOK},
		},
		{
			name: "missing_after_retry", steps: []scanStep{absent, absent}, waits: 1,
			reason: missing, detail: noRows, contains: []string{checkRetry + noRows}, omits: []string{refreshRetry, refreshOK},
		},
		{
			name: "first_read_query_error", steps: []scanStep{{err: relationErr}},
			reason: queryFailed, detail: serverError + "42P01",
			contains: []string{"DB check for guide: ERROR " + serverError + "42P01"},
			omits:    []string{waitLine, "retry", "Corpus A", "does not exist"},
		},
		{
			name: "first_read_permission_denied", steps: []scanStep{{err: &pgconn.PgError{Code: "42501"}}},
			reason: queryFailed, detail: serverError + "42501", omits: []string{waitLine, "retry"},
		},
		{
			name: "server_message_redacted", steps: []scanStep{{err: leaky}},
			reason: queryFailed, detail: serverError + "08006",
			contains: []string{"DB check for guide: ERROR " + serverError + "08006"},
			omits:    []string{"db.example.test", ":5432", "could not reach", waitLine, "retry"},
		},
		{
			name: "invalid_sqlstate_dropped", steps: []scanStep{{err: &pgconn.PgError{Code: "08006 db.example.test", Message: "x"}}},
			reason: queryFailed, detail: "postgres: read: server error",
			omits: []string{"db.example.test", "SQLSTATE", waitLine, "retry"},
		},
		{
			name: "retry_query_error", steps: []scanStep{absent, shutdown}, waits: 1,
			reason: queryFailed, detail: serverError + "57P01",
			contains: []string{checkRetry}, omits: []string{refreshRetry, refreshOK},
		},
		{
			name: "canceled_missing_wait", steps: []scanStep{absent}, waits: 1, stopOnWait: true,
			reason: canceled, detail: operatorStop, contains: []string{waitLine}, omits: []string{"retry"},
		},
		{
			name: "deadline_during_read", steps: []scanStep{{err: context.DeadlineExceeded}}, expired: true,
			reason: canceled, detail: "context deadline exceeded", omits: []string{waitLine, "retry"},
		},
		{
			name: "wrong_doc_type", steps: []scanStep{otherType},
			reason: wrongType, detail: "doc_type=report expected=reference", omits: []string{waitLine, "retry"},
		},
		{
			name: "connect_error_redacted", steps: []scanStep{refused},
			reason: queryFailed, detail: connectionRefused,
			contains: []string{connectionRefused}, omits: connectionValues,
		},
		{
			name: "network_error_redacted", steps: []scanStep{{err: readNetworkError()}},
			reason: queryFailed, detail: "postgres: read: connection closed by the server",
			omits: []string{fixtureHost, "5432", "50000", waitLine, "retry"},
		},
		{
			name: "pending_then_completed", steps: []scanStep{pending, completed}, waits: 1,
			contains: []string{waitLine, refreshOK + "status=completed doc_type=reference"}, omits: []string{checkRetry, refreshRetry},
		},
		{
			name: "missing_then_pending_then_completed", steps: []scanStep{absent, pending, completed}, waits: 2,
			contains: []string{waitLine, refreshOK + "status=completed doc_type=reference"}, omits: []string{checkRetry, refreshRetry},
		},
		{
			name: "refresh_uses_new_type", steps: []scanStep{pending, otherType}, waits: 1,
			reason: wrongType, detail: "doc_type=report expected=reference",
			contains: []string{refreshOK + "status=completed doc_type=report"}, omits: []string{checkRetry, refreshRetry},
		},
		{
			name: "still_pending", steps: []scanStep{pending, {values: []string{"processing", "reference"}}}, waits: 1,
			reason: "document not completed after waiting", detail: "status=processing",
			contains: []string{refreshOK + "status=processing doc_type=reference"}, omits: []string{checkRetry, refreshRetry},
		},
		{
			name: "refresh_query_error", steps: []scanStep{pending, shutdown}, waits: 1,
			reason: queryFailed, detail: serverError + "57P01",
			contains: []string{refreshRetry}, omits: []string{checkRetry, refreshOK, "not completed"},
		},
		{
			name: "refresh_server_message_redacted", steps: []scanStep{pending, {err: leaky}}, waits: 1,
			reason: queryFailed, detail: serverError + "08006",
			contains: []string{refreshRetry + serverError + "08006"},
			omits:    []string{"db.example.test", ":5432", "could not reach", checkRetry, refreshOK},
		},
		{
			name: "refresh_partial_scan", steps: []scanStep{pending, partial}, waits: 1,
			reason: queryFailed, detail: partialDetail, contains: []string{refreshRetry}, omits: []string{checkRetry, refreshOK},
		},
		{
			name: "refresh_partial_scan_after_other_type", steps: []scanStep{{values: []string{"pending", "report"}}, partial}, waits: 1,
			reason: queryFailed, detail: partialDetail, contains: []string{refreshRetry}, omits: []string{checkRetry, refreshOK},
		},
		{
			name: "first_read_partial_scan", steps: []scanStep{partial},
			reason: queryFailed, detail: partialDetail, omits: []string{waitLine, "retry", "status=completed"},
		},
		{
			name: "refresh_missing", steps: []scanStep{pending, absent}, waits: 1,
			reason: missing, detail: noRows, contains: []string{refreshRetry + noRows}, omits: []string{checkRetry, refreshOK},
		},
		{
			name: "refresh_connect_error_redacted", steps: []scanStep{pending, refused}, waits: 1,
			reason: queryFailed, detail: connectionRefused,
			contains: []string{refreshRetry + connectionRefused}, omits: connectionValues,
		},
		{
			name: "canceled_status_wait", steps: []scanStep{pending}, waits: 1, stopOnWait: true,
			reason: canceled, detail: operatorStop, contains: []string{waitLine}, omits: []string{"retry"},
		},
		{
			name: "canceled_during_refresh_read", steps: []scanStep{pending, {err: context.Canceled}}, waits: 1, stopOnRefreshRead: true,
			reason: canceled, detail: operatorStop, contains: []string{refreshRetry + operatorStop}, omits: []string{checkRetry, refreshOK},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			if tc.expired {
				deadlineCtx, stop := context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer stop()
				ctx = deadlineCtx
			}

			var out bytes.Buffer
			db := &fakeQuerier{t: t, steps: tc.steps}
			var recorder waitRecorder
			check := documentCheck{db: db, out: &out, wait: func(waitCtx context.Context) error {
				if tc.stopOnWait {
					cancel(errors.New(operatorStop))
					recorder.err = waitFor(waitCtx, time.Hour)
				}
				if tc.stopOnRefreshRead {
					cancel(errors.New(operatorStop))
				}
				return recorder.wait(waitCtx)
			}}
			failure := check.verify(ctx, id, "reference")
			if tc.reason == "" {
				require.Nil(t, failure)
			} else {
				require.Equal(t, &checkFailure{reason: tc.reason, detail: tc.detail}, failure)
			}
			require.Equal(t, len(tc.steps), db.calls, "reads")
			require.Equal(t, tc.waits, recorder.calls, "waits")
			for _, queriedID := range db.ids {
				require.Equal(t, id, queriedID)
			}
			for _, want := range tc.contains {
				require.Contains(t, out.String(), want)
			}
			for _, forbidden := range tc.omits {
				require.NotContains(t, out.String(), forbidden)
				if failure != nil {
					require.NotContains(t, failure.detail, forbidden)
				}
			}
			if !errors.Is(tc.steps[0].err, pgx.ErrNoRows) || len(tc.steps) < 2 || tc.steps[1].err == nil {
				require.NotContains(t, out.String(), checkRetry)
			}
		})
	}
}

func TestWaitFor(t *testing.T) {
	t.Run("elapsed", func(t *testing.T) {
		require.NoError(t, waitFor(t.Context(), time.Millisecond))
	})
	t.Run("canceled_with_cause", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(t.Context())
		cause := errors.New("stop")
		cancel(cause)
		require.ErrorIs(t, waitFor(ctx, time.Hour), cause)
	})
	t.Run("deadline", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		require.ErrorIs(t, waitFor(ctx, time.Hour), context.DeadlineExceeded)
	})
}
