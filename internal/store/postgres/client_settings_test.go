package postgres

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestNewClientRejectsWrongCaseKeywordsBeforeConnecting(t *testing.T) {
	isolatePostgresEnv(t)

	tmpDir := t.TempDir()
	serviceFile := filepath.ToSlash(filepath.Join(tmpDir, "pg_service.conf"))

	var serviceBuf strings.Builder
	serviceBuf.WriteString("[svc]\nHOST=127.0.0.1\nPassword=fixture-secret\n")
	keywords := slices.Sorted(maps.Keys(connectionKeywords))
	for _, kw := range keywords {
		upper := strings.ToUpper(kw)
		fmt.Fprintf(&serviceBuf, "[kw_%s]\nhost=127.0.0.1\nsslmode=disable\n%s=fixture-secret\n", kw, upper)
	}
	settings := slices.Sorted(maps.Keys(serviceSettings))
	for _, setting := range settings {
		fmt.Fprintf(&serviceBuf, "[set_%s]\nhost=127.0.0.1\nsslmode=disable\n%s=fixture-secret\n", setting, strings.ToUpper(setting))
	}
	require.NoError(t, os.WriteFile(serviceFile, []byte(serviceBuf.String()), 0o600))

	type testCase struct {
		name string
		dsn  string
		want string
	}

	cases := []testCase{
		{
			name: "keyword_value",
			dsn:  "HOST=127.0.0.1 USER=app PASSWORD=fixture-secret DBNAME=rag sslmode=disable",
			want: wrongCaseKeywordError,
		},
		{
			name: "uri_password",
			dsn:  "postgres://app@127.0.0.1/rag?sslmode=disable&Password=fixture-secret",
			want: wrongCaseKeywordError,
		},
		{
			name: "uri_ssl_true",
			dsn:  "postgres://app@127.0.0.1/rag?SSL=true",
			want: wrongCaseKeywordError,
		},
		{
			name: "service_file",
			dsn:  "service=svc servicefile='" + serviceFile + "' sslmode=disable",
			want: wrongCaseKeywordError,
		},
		{
			name: "wrong_case_client_encoding",
			dsn:  "host=127.0.0.1 user=app dbname=rag sslmode=disable CLIENT_ENCODING=LATIN1",
			want: wrongCaseServiceError,
		},
	}

	for _, setting := range settings {
		title := strings.ToUpper(setting[:1]) + setting[1:]
		upper := strings.ToUpper(setting)
		cases = append(cases,
			testCase{
				name: "setting_keyword/" + setting,
				dsn:  "host=127.0.0.1 user=app dbname=rag sslmode=disable " + upper + "=fixture-secret",
				want: wrongCaseServiceError,
			},
			testCase{
				name: "setting_uri/" + setting,
				dsn:  "postgres://app@127.0.0.1/rag?sslmode=disable&" + title + "=fixture-secret",
				want: wrongCaseServiceError,
			},
			testCase{
				name: "setting_service/" + setting,
				dsn:  "service=set_" + setting + " servicefile='" + serviceFile + "'",
				want: wrongCaseServiceError,
			},
		)
	}

	for _, kw := range keywords {
		title := strings.ToUpper(kw[:1]) + kw[1:]
		upper := strings.ToUpper(kw)
		cases = append(cases,
			testCase{
				name: "keyword/" + kw,
				dsn:  "host=127.0.0.1 user=app dbname=rag sslmode=disable " + title + "=fixture-secret",
				want: wrongCaseKeywordError,
			},
			testCase{
				name: "uri/" + kw,
				dsn:  "postgres://app@127.0.0.1/rag?sslmode=disable&" + title + "=fixture-secret",
				want: wrongCaseKeywordError,
			},
			testCase{
				name: "service/" + kw,
				dsn:  "service=kw_" + kw + " servicefile='" + serviceFile + "'",
				want: wrongCaseKeywordError,
			},
			testCase{
				name: "keyword_upper/" + kw,
				dsn:  "host=127.0.0.1 user=app dbname=rag sslmode=disable " + upper + "=fixture-secret",
				want: wrongCaseKeywordError,
			},
		)
	}

	const schema = "Secret Schema"
	forbidden := []string{"fixture-secret", "rag", "app", "Secret"}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, mode := range []struct {
				name string
				call func(context.Context, func(string) (*pgxpool.Config, error), []Option) (*Client, error)
			}{
				{
					name: "newClient",
					call: func(ctx context.Context, parse func(string) (*pgxpool.Config, error), opts []Option) (*Client, error) {
						return newClient(ctx, tc.dsn, parse, opts)
					},
				},
				{
					name: "newBoundClient",
					call: func(ctx context.Context, parse func(string) (*pgxpool.Config, error), opts []Option) (*Client, error) {
						return newBoundClient(ctx, tc.dsn, schema, parse, opts)
					},
				},
			} {
				t.Run(mode.name, func(t *testing.T) {
					var dials, options atomic.Int32
					parse := func(dsn string) (*pgxpool.Config, error) {
						cfg, err := poolConfig(dsn)
						if err != nil {
							return nil, err
						}
						cfg.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
							dials.Add(1)
							return nil, errors.New("unexpected dial")
						}
						return cfg, nil
					}
					client, err := mode.call(t.Context(), parse, []Option{
						func(*pgxpool.Config) { options.Add(1) },
					})
					require.Nil(t, client)
					require.EqualError(t, err, tc.want)
					require.ErrorIs(t, err, ErrInvalidConfig)
					require.Zero(t, dials.Load(), "startup dialed before rejecting setting names")
					require.Zero(t, options.Load(), "options ran before rejecting setting names")
					for _, s := range forbidden {
						require.NotContains(t, err.Error(), s)
					}
				})
			}
		})
	}
}

func TestNewClientRejectsRepeatedSettingFromEnvironment(t *testing.T) {
	isolatePostgresEnv(t)
	t.Setenv("PGTZ", "UTC")

	const dsn = "host=127.0.0.1 user=app dbname=rag sslmode=disable TimeZone=Asia/Tokyo"
	const schema = "Secret Schema"

	for _, mode := range []struct {
		name string
		call func(context.Context, func(string) (*pgxpool.Config, error)) (*Client, error)
	}{
		{
			name: "newClient",
			call: func(ctx context.Context, parse func(string) (*pgxpool.Config, error)) (*Client, error) {
				return newClient(ctx, dsn, parse, nil)
			},
		},
		{
			name: "newBoundClient",
			call: func(ctx context.Context, parse func(string) (*pgxpool.Config, error)) (*Client, error) {
				return newBoundClient(ctx, dsn, schema, parse, nil)
			},
		},
	} {
		t.Run(mode.name, func(t *testing.T) {
			var dials atomic.Int32
			parse := func(url string) (*pgxpool.Config, error) {
				cfg, err := poolConfig(url)
				if err != nil {
					return nil, err
				}
				cfg.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
					dials.Add(1)
					return nil, errors.New("unexpected dial")
				}
				return cfg, nil
			}
			client, err := mode.call(t.Context(), parse)
			require.Nil(t, client)
			require.EqualError(t, err, repeatedSettingError)
			require.ErrorIs(t, err, ErrInvalidConfig)
			require.Zero(t, dials.Load())
			for _, s := range []string{"UTC", "Asia/Tokyo", "TimeZone", "timezone", "Secret"} {
				require.NotContains(t, err.Error(), s)
			}
		})
	}
}

func TestNewClientKeepsEnvironmentSettings(t *testing.T) {
	isolatePostgresEnv(t)
	t.Setenv("PGAPPNAME", "quarry-test")
	t.Setenv("PGOPTIONS", "-c work_mem=4MB")
	t.Setenv("PGTZ", "UTC")

	// The listener stays open and drops every connection at once, so the
	// port cannot be taken by another process and no server answers.
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	host, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)

	dsn := "host=" + host + " port=" + port + " dbname=rag sslmode=disable"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	client, err := NewClient(ctx, dsn)
	require.Nil(t, client)
	require.ErrorIs(t, err, ErrConnect)
	require.NotErrorIs(t, err, ErrInvalidConfig)
}

func TestServerMatchesSettingNamesInAnyCase(t *testing.T) {
	isolatePostgresEnv(t)
	cfg, err := pgx.ParseConfig(startTestDatabase(t))
	require.NoError(t, err)
	cfg.RuntimeParams["Statement_Timeout"] = "1234"

	conn, err := pgx.ConnectConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		_ = conn.Close(closeCtx)
	})

	var got string
	require.NoError(t, conn.QueryRow(t.Context(), "SHOW statement_timeout").Scan(&got))
	require.Equal(t, "1234ms", got)
}
