package postgres

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

const (
	configTestUser     = "fixture_user_marker"
	configTestPassword = "fixture_password_marker"
	configTestDatabase = "fixture_database_marker"
	configTestHost     = "fixture-host-marker.invalid"
	configTestValue    = "fixture_value_marker"

	invalidSettingNameError   = configErrorPrefix + "invalid setting name; a connection URI must use the postgres or postgresql scheme"
	wrongCaseKeywordError     = configErrorPrefix + "invalid setting name; connection keywords are lowercase"
	wrongCaseServiceError     = configErrorPrefix + "invalid setting name; settings that the service also sets are lowercase"
	repeatedSettingError      = configErrorPrefix + "invalid setting name; a setting is repeated in a different case"
	badSettingServiceName     = "bad_setting_service"
	invalidKeywordValueDetail = "invalid keyword/value connection string"
)

// schemeURI is a connection URI with the given scheme and the fixture values.
func schemeURI(scheme, rawQuery string) string {
	base := scheme + "://" + configTestUser + ":" + configTestPassword + "@" + configTestHost + ":1/" + configTestDatabase
	if rawQuery == "" {
		return base
	}
	return base + "?" + rawQuery
}

var postgresEnvVars = []string{
	"PGHOST",
	"PGPORT",
	"PGDATABASE",
	"PGUSER",
	"PGPASSWORD",
	"PGPASSFILE",
	"PGSERVICE",
	"PGSERVICEFILE",
	"PGSSLMODE",
	"PGSSLCERT",
	"PGSSLKEY",
	"PGSSLROOTCERT",
	"PGSSLPASSWORD",
	"PGCONNECT_TIMEOUT",
	"PGTARGETSESSIONATTRS",
	"PGAPPNAME",
	"PGSSLCERTMODE",
	"PGSSLSNI",
	"PGSSLNEGOTIATION",
	"PGTZ",
	"PGOPTIONS",
	"PGMINPROTOCOLVERSION",
	"PGMAXPROTOCOLVERSION",
	"PGCHANNELBINDING",
	"PGREQUIREAUTH",
}

func isolatePostgresEnv(tb testing.TB) {
	tb.Helper()
	tb.Setenv("HOME", tb.TempDir())
	for _, name := range postgresEnvVars {
		tb.Setenv(name, "")
		require.NoError(tb, os.Unsetenv(name))
	}
}

type configErrorCase struct {
	name         string
	dsn          string
	want         string
	extraMarkers []string
}

func keywordConfigDSN(extra string) string {
	base := "host=" + configTestHost +
		" port=1" +
		" user=" + configTestUser +
		" password=" + configTestPassword +
		" dbname=" + configTestDatabase +
		" sslmode=disable"
	if extra == "" {
		return base
	}
	return base + " " + extra
}

func keywordConfigDSNWithoutSSL(extra string) string {
	base := "host=" + configTestHost +
		" port=1" +
		" user=" + configTestUser +
		" password=" + configTestPassword +
		" dbname=" + configTestDatabase
	if extra == "" {
		return base
	}
	return base + " " + extra
}

func uriConfigDSN(rawQuery string) string {
	base := "postgres://" + configTestUser + ":" + configTestPassword + "@" + configTestHost + ":1/" + configTestDatabase
	if rawQuery == "" {
		return base + "?sslmode=disable"
	}
	return base + "?sslmode=disable&" + rawQuery
}

func uriConfigDSNWithoutSSL(rawQuery string) string {
	base := "postgres://" + configTestUser + ":" + configTestPassword + "@" + configTestHost + ":1/" + configTestDatabase
	if rawQuery == "" {
		return base
	}
	return base + "?" + rawQuery
}

func configErrorCases(tmpDir, existingServiceFile string) []configErrorCase {
	missingCert := filepath.ToSlash(filepath.Join(tmpDir, configTestValue+".crt"))
	missingService := filepath.ToSlash(filepath.Join(tmpDir, configTestValue+".conf"))
	existingService := filepath.ToSlash(existingServiceFile)
	escapedMissingCert := url.QueryEscape(missingCert)
	escapedMissingService := url.QueryEscape(missingService)
	escapedExistingService := url.QueryEscape(existingService)

	var cases []configErrorCase
	addBoth := func(name, kwExtra, uriQuery, wantDetail string) {
		cases = append(cases,
			configErrorCase{
				name: "keyword/" + name,
				dsn:  keywordConfigDSN(kwExtra),
				want: configErrorPrefix + wantDetail,
			},
			configErrorCase{
				name: "uri/" + name,
				dsn:  uriConfigDSN(uriQuery),
				want: configErrorPrefix + wantDetail,
			},
		)
	}

	addBoth("health_malformed", "pool_health_check_period="+configTestValue, "pool_health_check_period="+configTestValue, "invalid pool_health_check_period")
	addBoth("health_empty", "pool_health_check_period=''", "pool_health_check_period=", "invalid pool_health_check_period")
	addBoth("health_overflow", "pool_health_check_period=9223372036854775808ns", "pool_health_check_period=9223372036854775808ns", "invalid pool_health_check_period")

	addBoth("pool_max_conns", "pool_max_conns="+configTestValue, "pool_max_conns="+configTestValue, "invalid pool_max_conns")
	addBoth("pool_max_conns_zero", "pool_max_conns=0", "pool_max_conns=0", "invalid pool_max_conns")
	addBoth("pool_min_conns", "pool_min_conns="+configTestValue, "pool_min_conns="+configTestValue, "invalid pool_min_conns")
	addBoth("pool_min_idle_conns", "pool_min_idle_conns="+configTestValue, "pool_min_idle_conns="+configTestValue, "invalid pool_min_idle_conns")
	addBoth("pool_max_conn_lifetime", "pool_max_conn_lifetime="+configTestValue, "pool_max_conn_lifetime="+configTestValue, "invalid pool_max_conn_lifetime")
	addBoth("pool_max_conn_lifetime_jitter", "pool_max_conn_lifetime_jitter="+configTestValue, "pool_max_conn_lifetime_jitter="+configTestValue, "invalid pool_max_conn_lifetime_jitter")
	addBoth("pool_max_conn_idle_time", "pool_max_conn_idle_time="+configTestValue, "pool_max_conn_idle_time="+configTestValue, "invalid pool_max_conn_idle_time")
	addBoth("pool_ping_timeout", "pool_ping_timeout="+configTestValue, "pool_ping_timeout="+configTestValue, "invalid pool_ping_timeout")

	addBoth("conn_statement_cache_capacity", "statement_cache_capacity="+configTestValue, "statement_cache_capacity="+configTestValue, "invalid statement_cache_capacity")
	addBoth("conn_description_cache_capacity", "description_cache_capacity="+configTestValue, "description_cache_capacity="+configTestValue, "invalid description_cache_capacity")
	addBoth("conn_default_query_exec_mode", "default_query_exec_mode="+configTestValue, "default_query_exec_mode="+configTestValue, "invalid default_query_exec_mode")

	cases = append(cases,
		configErrorCase{
			name: "keyword/port",
			dsn: "host=" + configTestHost +
				" port=" + configTestValue +
				" user=" + configTestUser +
				" password=" + configTestPassword +
				" dbname=" + configTestDatabase +
				" sslmode=disable",
			want: configErrorPrefix + "invalid port",
		},
		configErrorCase{
			name:         "uri/port",
			dsn:          "postgres://a@" + configTestUser + ":sec_marker:ret_marker@" + configTestHost + "/" + configTestDatabase + "?sslmode=disable",
			want:         configErrorPrefix + "invalid port",
			extraMarkers: []string{"sec_marker", "ret_marker"},
		},
		configErrorCase{
			name: "keyword/host_port_lists",
			dsn: "host=" + configTestHost + ",other-host-marker.invalid" +
				" port=1,2,3" +
				" user=" + configTestUser +
				" password=" + configTestPassword +
				" dbname=" + configTestDatabase +
				" sslmode=disable",
			want:         configErrorPrefix + "invalid host and port lists",
			extraMarkers: []string{"other-host-marker.invalid"},
		},
		configErrorCase{
			name:         "uri/host_port_lists",
			dsn:          "postgres://" + configTestUser + ":" + configTestPassword + "@" + configTestHost + ",other-host-marker.invalid/" + configTestDatabase + "?port=1,2,3&sslmode=disable",
			want:         configErrorPrefix + "invalid host and port lists",
			extraMarkers: []string{"other-host-marker.invalid"},
		},
	)

	addBoth("connect_timeout", "connect_timeout="+configTestValue, "connect_timeout="+configTestValue, "invalid connect_timeout")
	addBoth("sslcertmode", "sslcertmode="+configTestValue, "sslcertmode="+configTestValue, "invalid sslcertmode")
	addBoth("target_session_attrs", "target_session_attrs="+configTestValue, "target_session_attrs="+configTestValue, "invalid target_session_attrs")
	addBoth("channel_binding", "channel_binding="+configTestValue, "channel_binding="+configTestValue, "invalid channel_binding")
	addBoth("require_auth", "require_auth="+configTestValue, "require_auth="+configTestValue, "invalid require_auth")
	addBoth("min_protocol_version", "min_protocol_version="+configTestValue, "min_protocol_version="+configTestValue, "invalid min_protocol_version")
	addBoth("max_protocol_version", "max_protocol_version="+configTestValue, "max_protocol_version="+configTestValue, "invalid max_protocol_version")
	addBoth("protocol_range", "min_protocol_version=3.2 max_protocol_version=3.0", "min_protocol_version=3.2&max_protocol_version=3.0", "invalid protocol version range")

	cases = append(cases,
		configErrorCase{name: "scheme/uppercase", dsn: schemeURI("Postgres", "sslmode=disable"), want: invalidSettingNameError},
		configErrorCase{name: "scheme/all_caps", dsn: schemeURI("POSTGRESQL", "sslmode=disable"), want: invalidSettingNameError},
		configErrorCase{name: "scheme/misspelled", dsn: schemeURI("postgress", "sslmode=disable"), want: invalidSettingNameError},
		configErrorCase{name: "scheme/short", dsn: schemeURI("pg", "sslmode=disable"), want: invalidSettingNameError},
		configErrorCase{name: "scheme/leading_space", dsn: " " + schemeURI("postgres", "sslmode=disable"), want: invalidSettingNameError},
		configErrorCase{name: "scheme/misspelled_no_query", dsn: schemeURI("postgress", ""), want: configErrorPrefix + invalidKeywordValueDetail},
		configErrorCase{name: "keyword/invalid_setting_name", dsn: keywordConfigDSN("1abc=2"), want: invalidSettingNameError},
		configErrorCase{name: "uri/invalid_setting_name", dsn: uriConfigDSN("Foo%20Bar=1"), want: invalidSettingNameError},
		configErrorCase{
			name: "keyword/service_invalid_setting_name",
			dsn:  keywordConfigDSN("service=" + badSettingServiceName + " servicefile='" + existingService + "'"),
			want: invalidSettingNameError,
		},
		configErrorCase{
			name: "uri/service_invalid_setting_name",
			dsn:  uriConfigDSN("service=" + badSettingServiceName + "&servicefile=" + escapedExistingService),
			want: invalidSettingNameError,
		},
		configErrorCase{
			name: "keyword/tls_mode",
			dsn:  keywordConfigDSNWithoutSSL("sslmode=" + configTestValue),
			want: configErrorPrefix + "invalid TLS settings",
		},
		configErrorCase{
			name: "uri/tls_mode",
			dsn:  uriConfigDSNWithoutSSL("sslmode=" + configTestValue),
			want: configErrorPrefix + "invalid TLS settings",
		},
		configErrorCase{
			name: "keyword/tls_root_missing",
			dsn:  keywordConfigDSNWithoutSSL("sslmode=verify-full sslrootcert='" + missingCert + "'"),
			want: configErrorPrefix + "invalid TLS settings",
		},
		configErrorCase{
			name: "uri/tls_root_missing",
			dsn:  uriConfigDSNWithoutSSL("sslmode=verify-full&sslrootcert=" + escapedMissingCert),
			want: configErrorPrefix + "invalid TLS settings",
		},
		configErrorCase{
			name: "keyword/service_file_missing",
			dsn:  keywordConfigDSN("service=" + configTestValue + " servicefile='" + missingService + "'"),
			want: configErrorPrefix + "invalid service settings",
		},
		configErrorCase{
			name: "uri/service_file_missing",
			dsn:  uriConfigDSN("service=" + configTestValue + "&servicefile=" + escapedMissingService),
			want: configErrorPrefix + "invalid service settings",
		},
		configErrorCase{
			name: "keyword/service_name_missing",
			dsn:  keywordConfigDSN("service=" + configTestValue + " servicefile='" + existingService + "'"),
			want: configErrorPrefix + "invalid service settings",
		},
		configErrorCase{
			name: "uri/service_name_missing",
			dsn:  uriConfigDSN("service=" + configTestValue + "&servicefile=" + escapedExistingService),
			want: configErrorPrefix + "invalid service settings",
		},
		configErrorCase{
			name: "uri/uri_user",
			dsn:  "postgres://" + configTestUser + "%ZZ:" + configTestPassword + "@" + configTestHost + ":1/" + configTestDatabase + "?sslmode=disable",
			want: configErrorPrefix + "invalid connection URI",
		},
		configErrorCase{
			name: "uri/uri_host",
			dsn:  "postgres://" + configTestUser + ":" + configTestPassword + "@" + configTestHost + "%ZZ:1/" + configTestDatabase + "?sslmode=disable",
			want: configErrorPrefix + "invalid connection URI",
		},
		configErrorCase{
			name: "uri/uri_database",
			dsn:  "postgres://" + configTestUser + ":" + configTestPassword + "@" + configTestHost + ":1/" + configTestDatabase + "%ZZ?sslmode=disable",
			want: configErrorPrefix + "invalid connection URI",
		},
		configErrorCase{
			name: "uri/uri_query",
			dsn:  uriConfigDSN("application_name=" + configTestValue + "%ZZ"),
			want: configErrorPrefix + "invalid connection URI",
		},
		configErrorCase{
			name: "keyword/keyword_unterminated_quote",
			dsn:  "host=" + configTestHost + " user=" + configTestUser + " dbname=" + configTestDatabase + " password='" + configTestPassword,
			want: configErrorPrefix + "invalid keyword/value connection string",
		},
		configErrorCase{
			name: "keyword/keyword_missing_equals",
			dsn:  keywordConfigDSN(configTestValue),
			want: configErrorPrefix + "invalid keyword/value connection string",
		},
		configErrorCase{
			name: "keyword/nul_keyword",
			dsn:  keywordConfigDSN("application_name=" + configTestValue + "\x00"),
			want: configErrorPrefix + "invalid keyword/value connection string",
		},
		configErrorCase{
			name: "uri/nul_uri",
			dsn:  uriConfigDSN("application_name=" + configTestValue + "\x00"),
			want: configErrorPrefix + "invalid connection URI",
		},
	)

	return cases
}

func TestNewClientConfigErrorsOmitConnectionValues(t *testing.T) {
	isolatePostgresEnv(t)

	tmpDir := t.TempDir()
	serviceFile := filepath.Join(tmpDir, "pg_service.conf")
	require.NoError(t, os.WriteFile(serviceFile, []byte("[other_service]\nhost=other.invalid\n["+badSettingServiceName+"]\nbad key=1\n"), 0o600))

	baseMarkers := []string{
		configTestUser,
		configTestPassword,
		configTestDatabase,
		configTestHost,
		configTestValue,
		tmpDir,
		filepath.ToSlash(tmpDir),
	}

	for _, tc := range configErrorCases(tmpDir, serviceFile) {
		t.Run(tc.name, func(t *testing.T) {
			var connects atomic.Int32
			client, err := NewClient(t.Context(), tc.dsn, func(config *pgxpool.Config) {
				config.BeforeConnect = func(context.Context, *pgx.ConnConfig) error {
					connects.Add(1)
					return errors.New("unexpected connect attempt")
				}
			})
			require.Nil(t, client)
			require.Zero(t, connects.Load())
			require.EqualError(t, err, tc.want)
			require.ErrorIs(t, err, ErrInvalidConfig)
			var parseErr *pgconn.ParseConfigError
			require.NotErrorAs(t, err, &parseErr)
			for _, marker := range append(baseMarkers, tc.extraMarkers...) {
				require.NotContains(t, err.Error(), marker)
			}
		})
	}
}

func TestConfigurationErrorClassifiesPinnedMessages(t *testing.T) {
	connStr := "user=" + configTestUser + " password=" + configTestPassword
	inner := errors.New("cause: " + configTestValue)
	markers := []string{configTestUser, configTestPassword, configTestValue}

	check := func(t *testing.T, err error, want string) {
		t.Helper()
		got := configurationError(err)
		require.EqualError(t, got, want)
		require.ErrorIs(t, got, ErrInvalidConfig)
		var parseErr *pgconn.ParseConfigError
		require.NotErrorAs(t, got, &parseErr)
		for _, marker := range markers {
			require.NotContains(t, got.Error(), marker)
		}
	}

	for i, row := range parseFailures {
		name := fmt.Sprintf("%s_%02d", strings.ReplaceAll(row.setting, "/", "_"), i)
		want := configErrorPrefix + "invalid " + row.setting
		msg := row.message
		if !row.static {
			msg += configTestValue
		}
		t.Run(name+"/no_inner", func(t *testing.T) {
			check(t, pgconn.NewParseConfigError(connStr, msg, nil), want)
		})
		t.Run(name+"/with_inner", func(t *testing.T) {
			check(t, pgconn.NewParseConfigError(connStr, msg, inner), want)
		})
		t.Run(name+"/wrapped", func(t *testing.T) {
			check(t, fmt.Errorf("wrap: %w", pgconn.NewParseConfigError(connStr, msg, inner)), want)
		})
		if row.static {
			t.Run(name+"/suffix_no_match", func(t *testing.T) {
				check(t, pgconn.NewParseConfigError(connStr, row.message+"_extra", inner), configErrorPrefix+invalidConfigDetail)
			})
		}
	}

	t.Run("unknown_message", func(t *testing.T) {
		check(t, pgconn.NewParseConfigError(connStr, "unrecognized "+configTestValue, inner), configErrorPrefix+invalidConfigDetail)
	})
	t.Run("unknown_message_nil_inner", func(t *testing.T) {
		check(t, pgconn.NewParseConfigError(connStr, "unrecognized "+configTestValue, nil), configErrorPrefix+invalidConfigDetail)
	})
	t.Run("non_pgx_error", func(t *testing.T) {
		check(t, errors.New("other failure: "+configTestValue), configErrorPrefix+invalidConfigDetail)
	})
	t.Run("typed_nil_parse_error", func(t *testing.T) {
		var typedNil *pgconn.ParseConfigError
		check(t, typedNil, configErrorPrefix+invalidConfigDetail)
	})
	t.Run("does_not_mutate_input", func(t *testing.T) {
		orig := pgconn.NewParseConfigError(connStr, "invalid port", nil)
		check(t, orig, configErrorPrefix+"invalid port")
		var parseErr *pgconn.ParseConfigError
		require.ErrorAs(t, orig, &parseErr)
		require.Equal(t, connStr, parseErr.ConnString)
	})
}

func TestNewCorpusClientRejectsInvalidSettingNames(t *testing.T) {
	isolatePostgresEnv(t)
	var options, connects atomic.Int32
	client, err := NewCorpusClient(t.Context(), schemeURI("Postgres", "sslmode=disable"), "corpus_schema", func(config *pgxpool.Config) {
		options.Add(1)
		config.BeforeConnect = func(context.Context, *pgx.ConnConfig) error {
			connects.Add(1)
			return errors.New("unexpected connect attempt")
		}
	})
	require.Nil(t, client)
	require.EqualError(t, err, invalidSettingNameError)
	require.ErrorIs(t, err, ErrInvalidConfig)
	require.Zero(t, options.Load(), "options ran before the settings were checked")
	require.Zero(t, connects.Load(), "the search path probe or the pool connected")
}

func TestNewClientAcceptsValidSettingNames(t *testing.T) {
	isolatePostgresEnv(t)
	t.Setenv("PGAPPNAME", "quarry_env_marker")
	t.Setenv("PGOPTIONS", "-c work_mem=8MB")
	explicit := map[string]string{
		"application_name": "a",
		"TimeZone":         "UTC",
		"options":          "-c work_mem=4MB",
		"my.custom":        "1",
		"quarry.probe$x":   "2",
		"_pq_.x":           "3",
		"\u00e9t\u00e9":    "4",
	}
	for _, tc := range []struct {
		name string
		dsn  string
		want map[string]string
	}{
		{"keyword", keywordConfigDSN("application_name=a TimeZone=UTC options='-c work_mem=4MB' my.custom=1 quarry.probe$x=2 _pq_.x=3 \u00e9t\u00e9=4"), explicit},
		{"uri", uriConfigDSN("application_name=a&TimeZone=UTC&options=-c%20work_mem%3D4MB&my.custom=1&quarry.probe%24x=2&_pq_.x=3&%C3%A9t%C3%A9=4"), explicit},
		{"environment", uriConfigDSN(""), map[string]string{"application_name": "quarry_env_marker", "options": "-c work_mem=8MB"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempted atomic.Pointer[pgx.ConnConfig]
			client, err := NewClient(t.Context(), tc.dsn, func(config *pgxpool.Config) {
				config.BeforeConnect = func(_ context.Context, cfg *pgx.ConnConfig) error {
					attempted.Store(cfg)
					return errors.New("stop before dialing")
				}
			})
			require.Nil(t, client)
			require.ErrorIs(t, err, ErrConnect)
			require.NotErrorIs(t, err, ErrInvalidConfig)
			cfg := attempted.Load()
			require.NotNil(t, cfg, "the settings did not reach the connect step")
			require.Subset(t, cfg.RuntimeParams, tc.want)
		})
	}
}

func TestValidSettingName(t *testing.T) {
	for _, name := range []string{"a", "_", "TimeZone", "application_name", "x.y.z", "a$1", "\u00e9", "\xff", "_pq_.x", "x.y$", "myext.limit$2", "A1"} {
		require.True(t, validSettingName(name), "%q", name)
	}
	for _, name := range []string{
		"", ".", "a.", ".a", "a..b", "1a", "$a", "a.1b", "a.$b", "a-b", "a b", "a:b", "a/b", "a@b", "a?b", "a=b", "a\x00b", "a\tb",
		"Postgres://" + configTestUser + ":" + configTestPassword + "@" + configTestHost + ":1/" + configTestDatabase + "?sslmode",
	} {
		require.False(t, validSettingName(name), "%q", name)
	}
}

func TestCheckSettingNames(t *testing.T) {
	require.NoError(t, checkSettingNames(nil))
	require.NoError(t, checkSettingNames(map[string]string{}))
	require.NoError(t, checkSettingNames(map[string]string{"application_name": "x", "TimeZone": "UTC", "my.custom": ""}))
}

func TestCheckSettingNamesOmitsName(t *testing.T) {
	const bad = "bad name " + configTestValue
	for _, tc := range []struct {
		name   string
		params map[string]string
		want   string
		secret []string
	}{
		{
			name:   "invalid_identifier",
			params: map[string]string{"application_name": "x", "TimeZone": "UTC", bad: configTestPassword, "search_path": "public"},
			want:   invalidSettingNameError,
			secret: []string{bad, configTestValue, configTestPassword},
		},
		{
			name:   "wrong_case_keyword",
			params: map[string]string{"application_name": "x", "Password": configTestPassword, "TimeZone": "UTC"},
			want:   wrongCaseKeywordError,
			secret: []string{"Password", configTestPassword},
		},
		{
			name:   "wrong_case_service_setting",
			params: map[string]string{"application_name": "x", "Search_Path": configTestValue, "statement_timeout": "30000"},
			want:   wrongCaseServiceError,
			secret: []string{"Search_Path", configTestValue},
		},
		{
			name:   "repeated_setting",
			params: map[string]string{"TimeZone": configTestValue, "timezone": configTestPassword},
			want:   repeatedSettingError,
			secret: []string{"TimeZone", "timezone", configTestValue, configTestPassword},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Map iteration order is random; the outcome must not depend on it.
			for range 50 {
				err := checkSettingNames(tc.params)
				require.EqualError(t, err, tc.want)
				require.ErrorIs(t, err, ErrInvalidConfig)
				for _, s := range tc.secret {
					require.NotContains(t, err.Error(), s)
				}
			}
		})
	}
}

func TestCheckSettingNamesRejectsWrongCaseKeywords(t *testing.T) {
	const secret = "fixture-secret"
	for _, kw := range slices.Sorted(maps.Keys(connectionKeywords)) {
		spellings := []string{
			strings.ToUpper(kw),
			strings.ToUpper(kw[:1]) + kw[1:],
		}
		for _, spelling := range spellings {
			t.Run(spelling, func(t *testing.T) {
				err := checkSettingNames(map[string]string{spelling: secret})
				require.EqualError(t, err, wrongCaseKeywordError)
				require.ErrorIs(t, err, ErrInvalidConfig)
				require.NotContains(t, err.Error(), secret)
				require.NotContains(t, err.Error(), spelling)
			})
		}
	}
}

func TestCheckSettingNamesRejectsWrongCaseServiceSettings(t *testing.T) {
	const secret = "fixture-secret"
	for _, name := range []string{"Statement_Timeout", "STATEMENT_TIMEOUT", "Client_Encoding", "CLIENT_ENCODING", "Search_Path", "SEARCH_PATH"} {
		t.Run(name, func(t *testing.T) {
			err := checkSettingNames(map[string]string{name: secret})
			require.EqualError(t, err, wrongCaseServiceError)
			require.ErrorIs(t, err, ErrInvalidConfig)
			require.NotContains(t, err.Error(), secret)
			require.NotContains(t, err.Error(), name)
		})
	}
}

// A startup parameter the service defaults but does not list would meet another
// spelling from the connection settings only as a repeated setting.
func TestServiceSettingsListEveryDefaultedStartupParameter(t *testing.T) {
	isolatePostgresEnv(t)
	config, err := poolConfig(keywordConfigDSN(""))
	require.NoError(t, err)
	// The connection string sets no startup parameter, so each one is a default.
	require.NotEmpty(t, config.ConnConfig.RuntimeParams)
	for name := range config.ConnConfig.RuntimeParams {
		require.Contains(t, serviceSettings, name)
	}
}

func TestCheckSettingNamesRejectsRepeatedSettings(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params map[string]string
	}{
		{"timezone", map[string]string{"TimeZone": "UTC", "timezone": "Asia/Tokyo"}},
		{"work_mem", map[string]string{"work_mem": "4MB", "WORK_MEM": "8MB"}},
		{"qualified", map[string]string{"a.B": "1", "a.b": "2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkSettingNames(tc.params)
			require.EqualError(t, err, repeatedSettingError)
			require.ErrorIs(t, err, ErrInvalidConfig)
			for k, v := range tc.params {
				require.NotContains(t, err.Error(), k)
				require.NotContains(t, err.Error(), v)
			}
		})
	}
}

func TestCheckSettingNamesAcceptsValidSpellings(t *testing.T) {
	valid := []string{
		"TimeZone",
		"DateStyle",
		"application_name",
		"options",
		"my.custom",
		"statement_timeout",
		"client_encoding",
		"search_path",
		"ssl",
		"HO\u017fT",
		"\u212aRBSPN",
	}
	combined := make(map[string]string, len(valid))
	for _, name := range valid {
		combined[name] = "1"
		t.Run(name, func(t *testing.T) {
			require.NoError(t, checkSettingNames(map[string]string{name: "1"}))
		})
	}
	require.NoError(t, checkSettingNames(combined))
}

func TestCheckSettingNamesPriorityIsStable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params map[string]string
		want   string
	}{
		{
			name:   "invalid_over_all",
			params: map[string]string{"1bad": "x", "HOST": "h", "Statement_Timeout": "1", "TimeZone": "UTC", "timezone": "X"},
			want:   invalidSettingNameError,
		},
		{
			name:   "keyword_over_service_and_repeated",
			params: map[string]string{"HOST": "h", "TimeZone": "UTC", "timezone": "X", "Statement_Timeout": "1"},
			want:   wrongCaseKeywordError,
		},
		{
			name:   "service_over_repeated",
			params: map[string]string{"Statement_Timeout": "1", "statement_timeout": "30000", "TimeZone": "UTC", "timezone": "X"},
			want:   wrongCaseServiceError,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 200 {
				err := checkSettingNames(tc.params)
				require.EqualError(t, err, tc.want)
				require.ErrorIs(t, err, ErrInvalidConfig)
			}
		})
	}
}

func TestConnectionKeywordsAreConsumedByPgx(t *testing.T) {
	isolatePostgresEnv(t)
	tmpDir := t.TempDir()
	serviceFile := filepath.ToSlash(filepath.Join(tmpDir, "pg_service.conf"))
	require.NoError(t, os.WriteFile(serviceFile, []byte("[svc]\nhost=127.0.0.1\n"), 0o600))
	passFile := filepath.ToSlash(filepath.Join(tmpDir, "pgpass"))
	require.NoError(t, os.WriteFile(passFile, nil, 0o600))

	samples := []struct {
		key string
		dsn string
	}{
		{"host", "host=127.0.0.1 sslmode=disable"},
		{"port", "port=5432 sslmode=disable"},
		{"database", "database=rag sslmode=disable"},
		{"user", "user=app sslmode=disable"},
		{"password", "password=" + configTestValue + " sslmode=disable"},
		{"passfile", "passfile='" + passFile + "' sslmode=disable"},
		{"connect_timeout", "connect_timeout=5 sslmode=disable"},
		{"sslmode", "sslmode=disable"},
		{"sslkey", "sslmode=disable sslkey=unused"},
		{"sslcert", "sslmode=disable sslcert=unused"},
		{"sslcertmode", "sslmode=disable sslcertmode=allow"},
		{"sslrootcert", "sslmode=disable sslrootcert=unused"},
		{"sslnegotiation", "sslmode=disable sslnegotiation=postgres"},
		{"sslpassword", "sslmode=disable sslpassword=" + configTestValue},
		{"sslsni", "sslmode=disable sslsni=0"},
		{"krbspn", "krbspn=postgres/example sslmode=disable"},
		{"krbsrvname", "krbsrvname=postgres sslmode=disable"},
		{"target_session_attrs", "target_session_attrs=any sslmode=disable"},
		{"service", "service=svc servicefile='" + serviceFile + "' sslmode=disable"},
		{"servicefile", "service=svc servicefile='" + serviceFile + "' sslmode=disable"},
		{"min_protocol_version", "min_protocol_version=3.0 sslmode=disable"},
		{"max_protocol_version", "max_protocol_version=3.0 sslmode=disable"},
		{"channel_binding", "channel_binding=prefer sslmode=disable"},
		{"require_auth", "require_auth=scram-sha-256 sslmode=disable"},
		{"dbname", "dbname=x sslmode=disable"},
		{"ssl", "postgres://h/db?ssl=true"},
		{"statement_cache_capacity", "statement_cache_capacity=16 sslmode=disable"},
		{"description_cache_capacity", "description_cache_capacity=16 sslmode=disable"},
		{"default_query_exec_mode", "default_query_exec_mode=exec sslmode=disable"},
		{"pool_max_conns", "pool_max_conns=4 sslmode=disable"},
		{"pool_min_conns", "pool_min_conns=1 sslmode=disable"},
		{"pool_min_idle_conns", "pool_min_idle_conns=1 sslmode=disable"},
		{"pool_max_conn_lifetime", "pool_max_conn_lifetime=1m sslmode=disable"},
		{"pool_max_conn_idle_time", "pool_max_conn_idle_time=1m sslmode=disable"},
		{"pool_health_check_period", "pool_health_check_period=30s sslmode=disable"},
		{"pool_max_conn_lifetime_jitter", "pool_max_conn_lifetime_jitter=5s sslmode=disable"},
		{"pool_ping_timeout", "pool_ping_timeout=5s sslmode=disable"},
	}

	covered := make(map[string]struct{}, len(samples))
	for _, sample := range samples {
		covered[sample.key] = struct{}{}
		t.Run(sample.key, func(t *testing.T) {
			cfg, err := poolConfig(sample.dsn)
			require.NoError(t, err)
			require.NotContains(t, cfg.ConnConfig.RuntimeParams, sample.key, "pgx no longer consumes %q", sample.key)
		})
	}
	require.Equal(t, connectionKeywords, covered, "samples must match connectionKeywords exactly")
}

func TestConnectionKeywordsPinnedToPgxVersion(t *testing.T) {
	const (
		modulePath  = "github.com/jackc/pgx/v5"
		wantVersion = "v5.13.0"
	)
	raw, err := os.ReadFile("../../../go.mod")
	require.NoError(t, err)

	var found string
	inRequire := false
	for line := range strings.SplitSeq(string(raw), "\n") {
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = line[:idx]
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if fields[0] == "require" {
			if len(fields) >= 2 && fields[1] == "(" {
				inRequire = true
				continue
			}
			if len(fields) >= 3 && fields[1] == modulePath {
				found = fields[2]
				break
			}
			continue
		}
		if inRequire {
			if fields[0] == ")" {
				inRequire = false
				continue
			}
			if len(fields) >= 2 && fields[0] == modulePath {
				found = fields[1]
				break
			}
		}
	}
	require.Equal(t, wantVersion, found,
		"pgx version changed in go.mod: re-derive connectionKeywords from pgconn notRuntimeParams, pgx ParseConfig and pgxpool ParseConfig, and re-verify parseFailures messages")
}
