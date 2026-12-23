//go:build unix

package postgres

import (
	"context"
	"errors"
	"net/url"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// stalledConfiguration describes a startup whose configuration file is a named
// pipe without a writer. A nonzero env names the variable that points at it.
type stalledConfiguration struct {
	name string
	// dsn receives the pipe path and the probe's connection string.
	dsn func(fifo string, probe *startupProbe) string
	env string
	// schema binds the client to a named metadata schema when non-empty.
	schema string
	// canceled ends the context with cancel instead of a deadline.
	canceled bool
}

func stalledConfigurations() []stalledConfiguration {
	const password = "password=" + healthCheckTestPassword
	return []stalledConfiguration{
		{name: "keyword passfile", dsn: func(fifo string, p *startupProbe) string {
			return p.dsn("sslmode=disable passfile='" + fifo + "'")
		}},
		{name: "URI passfile", canceled: true, dsn: func(fifo string, p *startupProbe) string {
			query := url.Values{"sslmode": {"disable"}, "passfile": {fifo}, "pool_min_conns": {"1"}, "pool_health_check_period": {"2m"}}
			return (&url.URL{Scheme: "postgres", User: url.User("fixture"), Host: p.host + ":" + p.port,
				Path: "/" + healthCheckTestDatabase, RawQuery: query.Encode()}).String()
		}},
		{name: "inherited passfile", env: "PGPASSFILE", dsn: func(_ string, p *startupProbe) string {
			return p.dsn("sslmode=disable")
		}},
		{name: "service file", canceled: true, dsn: func(fifo string, p *startupProbe) string {
			return p.dsn("sslmode=disable " + password + " service=journal servicefile='" + fifo + "'")
		}},
		{name: "TLS trust file", dsn: func(fifo string, p *startupProbe) string {
			return p.dsn("sslmode=verify-full " + password + " sslrootcert='" + fifo + "'")
		}},
		{name: "TLS client key", canceled: true, dsn: func(fifo string, p *startupProbe) string {
			return p.dsn("sslmode=require " + password + " sslrootcert='' sslcert=client.crt sslkey='" + fifo + "'")
		}},
		{name: "bound schema passfile", schema: "meta", dsn: func(fifo string, p *startupProbe) string {
			return p.dsn("sslmode=disable passfile='" + fifo + "'")
		}},
	}
}

func TestNewClientStalledConfiguration(t *testing.T) {
	for _, tc := range stalledConfigurations() {
		t.Run(tc.name, func(t *testing.T) {
			isolatePostgresEnvironment(t)
			fifo := filepath.Join(t.TempDir(), "configuration")
			require.NoError(t, unix.Mkfifo(fifo, 0o600))
			if tc.env != "" {
				t.Setenv(tc.env, fifo)
			}
			probe := newStartupProbe(t)
			parsed := make(chan struct{})
			var ctx context.Context
			var cancel context.CancelFunc
			want, text := context.DeadlineExceeded, expiredConfigError
			if tc.canceled {
				ctx, cancel = context.WithCancel(t.Context())
				want, text = context.Canceled, canceledConfigError
			} else {
				base, stop := context.WithCancel(t.Context())
				ctx, cancel = expiringContext{Context: base}, stop
			}
			defer cancel()

			// End the context inside parse so newClient cannot see it expired before parsing starts.
			parse := func(dsn string) (*pgxpool.Config, error) {
				cancel()
				defer close(parsed)
				return poolConfig(dsn)
			}

			type started struct {
				client *Client
				err    error
			}
			done := make(chan started, 1)
			go func() {
				var got started
				if tc.schema != "" {
					got.client, got.err = newBoundClient(ctx, tc.dsn(fifo, probe), tc.schema, parse, []Option{probe.option()})
				} else {
					got.client, got.err = newClient(ctx, tc.dsn(fifo, probe), parse, []Option{probe.option()})
				}
				done <- got
			}()
			// The client ends with its context while the file is still unread: only
			// a client that waited for the file is still running at the guard.
			var (
				client *Client
				err    error
			)
			select {
			case got := <-done:
				client, err = got.client, got.err
			case <-time.After(hangGuard):
				releaseConfigurationReads(t, fifo, parsed)
				t.Fatal("the client waited for its configuration file instead of ending with its context")
			}
			require.Nil(t, client)
			require.EqualError(t, err, text)
			require.ErrorIs(t, err, want)
			require.NotErrorIs(t, err, ErrInvalidConfig)
			require.NotErrorIs(t, err, ErrMetadataSchema)
			select {
			case <-parsed:
				t.Fatal("configuration finished before its file was released")
			default:
			}

			releaseConfigurationReads(t, fifo, parsed)
			probe.requireIdle(t)
		})
	}
}

func TestNewClientStalledConfigurationConcurrent(t *testing.T) {
	isolatePostgresEnvironment(t)
	const callers = 8
	probe := newStartupProbe(t)
	type call struct {
		fifo   string
		parsed chan struct{}
		err    error
	}
	calls := make([]*call, callers)
	var started sync.WaitGroup
	for i := range calls {
		fifo := filepath.Join(t.TempDir(), "passfile")
		require.NoError(t, unix.Mkfifo(fifo, 0o600))
		calls[i] = &call{fifo: fifo, parsed: make(chan struct{})}
		started.Add(1)
		go func(c *call) {
			defer started.Done()
			base, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx := expiringContext{Context: base}
			// End the context inside this caller's parse so it cannot expire before parsing starts.
			_, c.err = newClient(ctx, probe.dsn("sslmode=disable passfile='"+c.fifo+"'"),
				func(dsn string) (*pgxpool.Config, error) {
					cancel()
					defer close(c.parsed)
					return poolConfig(dsn)
				}, []Option{probe.option()})
		}(calls[i])
	}
	done := make(chan struct{})
	go func() { started.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stalled startups outlived their deadlines")
	}
	for _, c := range calls {
		require.EqualError(t, c.err, expiredConfigError)
		require.ErrorIs(t, c.err, context.DeadlineExceeded)
		releaseConfigurationReads(t, c.fifo, c.parsed)
	}
	probe.requireIdle(t)
}

// releaseConfigurationReads unblocks every read of fifo until parsed closes.
// pgx parses a connection string twice, so one writer is not enough. It fails
// when parsing ended without a read of fifo.
func releaseConfigurationReads(t *testing.T, fifo string, parsed <-chan struct{}) {
	t.Helper()
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	opened := false
	for {
		fd, err := unix.Open(fifo, unix.O_WRONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		switch {
		case err == nil:
			opened = true
			_ = unix.Close(fd)
		case !errors.Is(err, unix.ENXIO):
			t.Fatalf("could not release the configuration reader: %v", err)
		}
		select {
		case <-parsed:
			require.True(t, opened, "the configuration file was never read")
			return
		case <-timeout.C:
			select {
			case <-parsed:
				require.True(t, opened, "the configuration file was never read")
				return
			default:
				t.Fatal("the configuration reader never finished")
			}
		case <-ticker.C:
		}
	}
}
