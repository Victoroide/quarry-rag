package postgres

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// abandonedConfigurationDeadline is the virtual time a bubble test lets pass
// before startup gives up on a configuration read.
const abandonedConfigurationDeadline = 100 * time.Millisecond

// startupProbe is a loopback port that no pool may ever dial while startup is
// canceled, with a counter of connection attempts made through its option.
type startupProbe struct {
	listener *net.TCPListener
	host     string
	port     string
	connects atomic.Int32
	options  atomic.Int32
}

func newStartupProbe(t *testing.T) *startupProbe {
	t.Helper()
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	host, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	return &startupProbe{listener: listener, host: host, port: port}
}

// dsn returns a connection string whose pool would dial at once if it started.
func (p *startupProbe) dsn(extra string) string {
	dsn := "host=" + p.host + " port=" + p.port + " user=fixture dbname=" + healthCheckTestDatabase +
		" pool_min_conns=1 pool_health_check_period=2m"
	if extra != "" {
		dsn += " " + extra
	}
	return dsn
}

// option counts calls and connection attempts.
func (p *startupProbe) option() Option {
	return func(config *pgxpool.Config) {
		p.options.Add(1)
		config.BeforeConnect = func(context.Context, *pgx.ConnConfig) error {
			p.connects.Add(1)
			return errors.New("unexpected connect attempt")
		}
	}
}

// requireIdle fails when an option ran, a pool tried to connect or a client
// reached the port.
func (p *startupProbe) requireIdle(t *testing.T) {
	t.Helper()
	require.Zero(t, p.options.Load(), "options ran for a canceled startup")
	require.Zero(t, p.connects.Load(), "a pool tried to connect")
	require.NoError(t, p.listener.SetDeadline(time.Now().Add(250*time.Millisecond)))
	conn, err := p.listener.Accept()
	if err == nil {
		_ = conn.Close()
		t.Fatal("a client reached the port")
	}
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
}

// isolatePostgresEnvironment makes pgx ignore the runner's PG* variables.
func isolatePostgresEnvironment(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"PGPASSWORD", "PGPASSFILE", "PGSERVICE", "PGSERVICEFILE", "PGSSLMODE", "PGSSLROOTCERT",
		"PGSSLCERT", "PGSSLKEY", "PGHOST", "PGPORT", "PGUSER", "PGDATABASE",
	} {
		t.Setenv(name, "")
	}
}

func TestNewClientCanceledBeforeConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(context.Context) (context.Context, context.CancelFunc)
		want error
		text string
	}{
		{"canceled", func(parent context.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(parent)
			cancel()
			return ctx, cancel
		}, context.Canceled, canceledConfigError},
		{"expired", func(parent context.Context) (context.Context, context.CancelFunc) {
			return context.WithDeadline(parent, time.Now().Add(-time.Second))
		}, context.DeadlineExceeded, expiredConfigError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := newStartupProbe(t)
			var parses atomic.Int32
			synctest.Test(t, func(t *testing.T) {
				ctx, stop := tc.end(t.Context())
				defer stop()
				client, err := newClient(ctx, probe.dsn(""), func(string) (*pgxpool.Config, error) {
					parses.Add(1)
					return nil, errors.New("unexpected parse")
				}, []Option{probe.option()})
				// Let any goroutine newClient started finish before counting.
				synctest.Wait()
				require.Nil(t, client)
				require.EqualError(t, err, tc.text)
				require.ErrorIs(t, err, tc.want)
				require.NotErrorIs(t, err, ErrInvalidConfig)
				require.Zero(t, parses.Load(), "configuration was read for a finished context")
			})
			probe.requireIdle(t)
		})
	}
}

// The bubble fails with a deadlock report when the goroutine that reads the
// configuration cannot exit after its read completes, which is what an
// unbuffered result channel would cause once nobody receives any more.
func TestNewClientAbandonedConfigurationExits(t *testing.T) {
	isolatePostgresEnvironment(t)
	probe := newStartupProbe(t)
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		ctx, cancel := context.WithTimeout(t.Context(), abandonedConfigurationDeadline)
		defer cancel()
		client, err := newClient(ctx, probe.dsn("sslmode=disable password="+healthCheckTestPassword),
			func(dsn string) (*pgxpool.Config, error) {
				<-release
				return poolConfig(dsn)
			}, []Option{probe.option()})
		require.Nil(t, client)
		require.EqualError(t, err, expiredConfigError)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		close(release)
		// The reader must send and exit although nobody receives any more.
		synctest.Wait()
	})
	probe.requireIdle(t)
}

func TestNewClientDiscardsConfigurationAfterCancellation(t *testing.T) {
	isolatePostgresEnvironment(t)
	for _, tc := range []struct {
		name  string
		parse func(dsn string) (*pgxpool.Config, error)
	}{
		{"success", poolConfig},
		{"parse error", func(string) (*pgxpool.Config, error) {
			_, err := pgxpool.ParseConfig("host=127.0.0.1 password=" + healthCheckTestPassword + " pool_max_conns=x")
			return nil, err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := newStartupProbe(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			client, err := newClient(ctx, probe.dsn("sslmode=disable password="+healthCheckTestPassword),
				func(dsn string) (*pgxpool.Config, error) {
					cancel()
					return tc.parse(dsn)
				}, []Option{probe.option()})
			require.Nil(t, client)
			require.EqualError(t, err, canceledConfigError)
			require.ErrorIs(t, err, context.Canceled)
			require.NotErrorIs(t, err, ErrInvalidConfig)
			probe.requireIdle(t)
		})
	}
}

func TestNewClientCancellationAfterOptions(t *testing.T) {
	isolatePostgresEnvironment(t)
	probe := newStartupProbe(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stopping := func(*pgxpool.Config) { cancel() }
	client, err := newClient(ctx, probe.dsn("sslmode=disable password="+healthCheckTestPassword), poolConfig,
		[]Option{probe.option(), stopping})
	require.Nil(t, client)
	require.EqualError(t, err, canceledConfigError)
	require.Zero(t, probe.connects.Load(), "a pool started after cancellation")
	require.EqualValues(t, 1, probe.options.Load())
}

func TestNewClientParseErrorUsesConfigurationError(t *testing.T) {
	isolatePostgresEnvironment(t)
	const dsn = "host=127.0.0.1 port=1 user=fixture password=" + healthCheckTestPassword + " pool_max_conns=x"
	_, parseErr := pgxpool.ParseConfig(dsn)
	require.Error(t, parseErr)
	probe := newStartupProbe(t)
	client, err := newClient(t.Context(), dsn, func(string) (*pgxpool.Config, error) {
		return nil, parseErr
	}, []Option{probe.option()})
	require.Nil(t, client)
	require.Equal(t, configurationError(parseErr), err)
	require.EqualError(t, err, "postgres: configure pool: invalid pool_max_conns")
	require.ErrorIs(t, err, ErrInvalidConfig)
	require.Zero(t, probe.options.Load())

	client, err = NewClient(t.Context(), dsn)
	require.Nil(t, client)
	require.EqualError(t, err, "postgres: configure pool: invalid pool_max_conns")
}

func TestNewClientLiveContextWaitsForConfiguration(t *testing.T) {
	isolatePostgresEnvironment(t)
	probe := newStartupProbe(t)
	release := make(chan struct{})
	parsed := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	type outcome struct {
		client *Client
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		client, err := newClient(ctx, probe.dsn("sslmode=disable password="+healthCheckTestPassword),
			func(dsn string) (*pgxpool.Config, error) {
				<-release
				defer close(parsed)
				return poolConfig(dsn)
			}, []Option{probe.option()})
		done <- outcome{client, err}
	}()
	select {
	case <-done:
		t.Fatal("startup returned before configuration was ready")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	got := <-done
	<-parsed
	require.Nil(t, got.client)
	require.ErrorContains(t, got.err, "postgres: ping:")
	require.NotContains(t, got.err.Error(), healthCheckTestPassword)
	require.EqualValues(t, 1, probe.options.Load())
}

func TestConnectFailureAgainstServer(t *testing.T) {
	isolatePostgresEnv(t)
	base, err := url.Parse(startTestDatabase(t))
	require.NoError(t, err)
	password, ok := base.User.Password()
	require.True(t, ok, "the test database connection string carries a password")
	user, database := base.User.Username(), strings.TrimPrefix(base.Path, "/")

	for _, tc := range []struct {
		name   string
		change func(*url.URL)
		want   string
	}{
		{"wrong password", func(u *url.URL) { u.User = url.UserPassword(user, password+"-wrong") }, "server error SQLSTATE 28P01"},
		{"missing database", func(u *url.URL) { u.Path = "/" + database + "_missing" }, "server error SQLSTATE 3D000"},
		{"not standby", func(u *url.URL) {
			query := u.Query()
			query.Set("target_session_attrs", "standby")
			u.RawQuery = query.Encode()
		}, "server rejected by target_session_attrs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			connection := *base
			tc.change(&connection)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			client, err := NewClient(ctx, connection.String())
			require.Nil(t, client)
			require.Equal(t, pingPrefix+tc.want, err.Error())
			require.ErrorIs(t, err, ErrConnect)
			require.NotErrorAs(t, err, new(*pgconn.ConnectError))
			for _, value := range []string{user, password, database, base.Hostname(), base.Port()} {
				require.NotContains(t, err.Error(), value)
				require.NotContains(t, fmt.Sprintf("%+v", err), value)
			}
			if strings.HasPrefix(tc.want, "server error") {
				var pgErr *pgconn.PgError
				require.ErrorAs(t, err, &pgErr)
				require.Empty(t, pgErr.Message)
			}
		})
	}
}
