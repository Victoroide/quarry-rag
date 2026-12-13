package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"strings"
	"testing"

	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

type envFileValueCase struct {
	name      string
	input     string
	wantValue string
	wantFound bool
	wantErr   string
}

func envFileValueCases() []envFileValueCase {
	uri := fixtureURIDSN(unreachablePort, "")
	keywordWithQuotes := "host=" + fixtureHost + " port=" + unreachablePort + " user=fixture password='a " + fixturePassword + "' dbname=" + fixtureDatabase
	return []envFileValueCase{
		{
			name:      "plain",
			input:     "DATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "double_quoted",
			input:     "DATABASE_URL=\"" + uri + "\"\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "single_quoted",
			input:     "DATABASE_URL='" + uri + "'\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "export_space",
			input:     "export DATABASE_URL=\"" + uri + "\"\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "export_tab",
			input:     "export\tDATABASE_URL='" + uri + "'\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "export_mixed_whitespace",
			input:     "export \t DATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "crlf",
			input:     "OTHER=1\r\nDATABASE_URL=\"" + uri + "\"\r\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "comments_and_blank_lines",
			input:     "\n# DATABASE_URL=ignored\n  # another comment\n\n  DATABASE_URL=\"" + uri + "\"  \n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "prefix_and_suffix_collisions_ignored",
			input:     "DATABASE_URL_OLD=old\nXDATABASE_URL=other\nexport_DATABASE_URL=extra\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "only_other_keys",
			input:     "DATABASE_URL_OLD=" + uri + "\nXDATABASE_URL=" + uri + "\nNO_EQUALS_LINE\n",
			wantValue: "",
			wantFound: false,
		},
		{
			name:      "unrelated_key_invalid_syntax_ignored",
			input:     "OTHER=\"unmatched\nBAD=$EXPANDED\nDATABASE_URL=\"" + uri + "\"\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "empty_file",
			input:     "",
			wantValue: "",
			wantFound: false,
		},
		{
			name:      "empty_unquoted",
			input:     "DATABASE_URL=\n",
			wantValue: "",
			wantFound: true,
		},
		{
			name:      "empty_double_quoted",
			input:     "DATABASE_URL=\"\"\n",
			wantValue: "",
			wantFound: true,
		},
		{
			name:      "empty_single_quoted",
			input:     "DATABASE_URL=''\n",
			wantValue: "",
			wantFound: true,
		},
		{
			name:      "unquoted_keyword_with_inner_quotes",
			input:     "DATABASE_URL=" + keywordWithQuotes + "\n",
			wantValue: keywordWithQuotes,
			wantFound: true,
		},
		{
			name:      "trailing_quote_only_passed_unchanged",
			input:     "DATABASE_URL=" + uri + "\"\n",
			wantValue: uri + "\"",
			wantFound: true,
		},
		{
			name:      "inner_double_quote_after_outer_pair_removed",
			input:     "DATABASE_URL=\"a\"b\"\n",
			wantValue: "a\"b",
			wantFound: true,
		},
		{
			name:      "inner_single_quote_after_outer_pair_removed",
			input:     "DATABASE_URL='a'b'\n",
			wantValue: "a'b",
			wantFound: true,
		},
		{
			name:      "single_quoted_keeps_dollar_and_backslash",
			input:     "DATABASE_URL='" + uri + "$VAR\\n'\n",
			wantValue: uri + "$VAR\\n",
			wantFound: true,
		},
		{
			name:      "double_quoted_keeps_hash_after_space",
			input:     "DATABASE_URL=\"" + uri + " # kept\"\n",
			wantValue: uri + " # kept",
			wantFound: true,
		},
		{
			name:      "single_quoted_keeps_hash_after_tab",
			input:     "DATABASE_URL='" + uri + "\t# kept'\n",
			wantValue: uri + "\t# kept",
			wantFound: true,
		},
		{
			name:      "unquoted_hash_without_preceding_space_kept",
			input:     "DATABASE_URL=" + uri + "#kept\n",
			wantValue: uri + "#kept",
			wantFound: true,
		},
		{
			name:    "duplicate_key",
			input:   "OTHER=1\nDATABASE_URL=\"" + uri + "\"\nOTHER_TWO=2\nexport DATABASE_URL='" + uri + "'\n",
			wantErr: "line 4: DATABASE_URL is defined again (first on line 2)",
		},
		{
			name:    "duplicate_after_empty_definition",
			input:   "DATABASE_URL=\nDATABASE_URL=" + uri + "\n",
			wantErr: "line 2: DATABASE_URL is defined again (first on line 1)",
		},
		{
			name:    "unmatched_leading_double_quote",
			input:   "DATABASE_URL=\"" + uri + "\n",
			wantErr: "line 1: DATABASE_URL has an unmatched quote",
		},
		{
			name:    "unmatched_leading_single_quote",
			input:   "DATABASE_URL='" + uri + "\n",
			wantErr: "line 1: DATABASE_URL has an unmatched quote",
		},
		{
			name:    "mismatched_double_then_single_quote",
			input:   "DATABASE_URL=\"" + uri + "'\n",
			wantErr: "line 1: DATABASE_URL has an unmatched quote",
		},
		{
			name:    "mismatched_single_then_double_quote",
			input:   "DATABASE_URL='" + uri + "\"\n",
			wantErr: "line 1: DATABASE_URL has an unmatched quote",
		},
		{
			name:    "lone_double_quote",
			input:   "OTHER=" + fixturePassword + "\nDATABASE_URL=\"\n",
			wantErr: "line 2: DATABASE_URL has an unmatched quote",
		},
		{
			name:    "lone_single_quote",
			input:   "OTHER=" + fixturePassword + "\nDATABASE_URL='\n",
			wantErr: "line 2: DATABASE_URL has an unmatched quote",
		},
		{
			name:    "quoted_value_followed_by_comment",
			input:   "DATABASE_URL=\"" + uri + "\" # comment\n",
			wantErr: "line 1: DATABASE_URL has an unmatched quote",
		},
		{
			name:    "unquoted_dollar",
			input:   "DATABASE_URL=" + uri + "$ENV\n",
			wantErr: `line 1: DATABASE_URL contains $ or \, which env files expand; use single quotes`,
		},
		{
			name:    "unquoted_backslash",
			input:   "DATABASE_URL=" + uri + "\\x\n",
			wantErr: `line 1: DATABASE_URL contains $ or \, which env files expand; use single quotes`,
		},
		{
			name:    "double_quoted_dollar",
			input:   "DATABASE_URL=\"" + uri + "${ENV}\"\n",
			wantErr: `line 1: DATABASE_URL contains $ or \, which env files expand; use single quotes`,
		},
		{
			name:    "double_quoted_backslash",
			input:   "DATABASE_URL=\"" + uri + "\\\"\n",
			wantErr: `line 1: DATABASE_URL contains $ or \, which env files expand; use single quotes`,
		},
		{
			name:    "unquoted_inline_space_comment",
			input:   "DATABASE_URL=" + uri + " # comment\n",
			wantErr: "line 1: DATABASE_URL has an inline comment",
		},
		{
			name:    "unquoted_inline_tab_comment",
			input:   "DATABASE_URL=" + uri + "\t# comment\n",
			wantErr: "line 1: DATABASE_URL has an inline comment",
		},
		{
			name:    "space_before_equals",
			input:   "DATABASE_URL =" + uri + "\n",
			wantErr: "line 1: remove the spaces around DATABASE_URL=",
		},
		{
			name:    "spaces_around_equals",
			input:   "DATABASE_URL = " + uri + "\n",
			wantErr: "line 1: remove the spaces around DATABASE_URL=",
		},
		{
			name:    "tab_before_equals",
			input:   "DATABASE_URL\t=" + uri + "\n",
			wantErr: "line 1: remove the spaces around DATABASE_URL=",
		},
		{
			name:    "export_space_before_equals",
			input:   "export DATABASE_URL =" + uri + "\n",
			wantErr: "line 1: remove the spaces around DATABASE_URL=",
		},
		{
			name:    "space_after_equals",
			input:   "DATABASE_URL= " + uri + "\n",
			wantErr: "line 1: DATABASE_URL has a space after =",
		},
		{
			name:    "tab_after_equals",
			input:   "DATABASE_URL=\t\"" + uri + "\"\n",
			wantErr: "line 1: DATABASE_URL has a space after =",
		},
	}
}

func TestEnvFileValue(t *testing.T) {
	for _, tc := range envFileValueCases() {
		t.Run(tc.name, func(t *testing.T) {
			got, found, err := envFileValue([]byte(tc.input), "DATABASE_URL")
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				require.False(t, found)
				require.Empty(t, got)
				require.NotContains(t, err.Error(), fixturePassword)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantFound, found)
			require.Equal(t, tc.wantValue, got)
		})
	}
}

var envFileErrorPatterns = []*regexp.Regexp{
	regexp.MustCompile(`^line [1-9]\d*: remove the spaces around DATABASE_URL=$`),
	regexp.MustCompile(`^line [1-9]\d*: DATABASE_URL is defined again \(first on line [1-9]\d*\)$`),
	regexp.MustCompile(`^line [1-9]\d*: DATABASE_URL has a space after =$`),
	regexp.MustCompile(`^line [1-9]\d*: DATABASE_URL has an unmatched quote$`),
	regexp.MustCompile(`^line [1-9]\d*: DATABASE_URL contains \$ or \\, which env files expand; use single quotes$`),
	regexp.MustCompile(`^line [1-9]\d*: DATABASE_URL has an inline comment$`),
}

func requireKnownEnvFileError(t *testing.T, err error) {
	t.Helper()
	msg := err.Error()
	for _, pattern := range envFileErrorPatterns {
		if pattern.MatchString(msg) {
			return
		}
	}
	t.Fatalf("error %q did not match any fixed format", msg)
}

func FuzzEnvFileValue(f *testing.F) {
	for _, tc := range envFileValueCases() {
		f.Add(tc.input)
		if tc.wantValue != "" {
			f.Add(tc.wantValue)
		}
	}
	for _, extra := range []string{
		"",
		"value",
		"\"value\"",
		"'value'",
		"value # comment",
		"value\t# comment",
		"$VAR",
		`a\b`,
		"  padded  ",
		"line1\r\nline2",
	} {
		f.Add(extra)
	}

	f.Fuzz(func(t *testing.T, input string) {
		for _, candidate := range []string{input, "DATABASE_URL=" + input} {
			val1, found1, err1 := envFileValue([]byte(candidate), "DATABASE_URL")
			val2, found2, err2 := envFileValue([]byte(candidate), "DATABASE_URL")
			require.Equal(t, val1, val2)
			require.Equal(t, found1, found2)
			if err1 != nil {
				require.Error(t, err2)
				require.Equal(t, err1.Error(), err2.Error())
				require.False(t, found1)
				require.Empty(t, val1)
				requireKnownEnvFileError(t, err1)
			} else {
				require.NoError(t, err2)
			}
		}

		if !strings.ContainsAny(input, "'\"$\\#\r\n") && strings.TrimSpace(input) == input {
			for _, line := range []string{
				"DATABASE_URL=" + input,
				"DATABASE_URL=\"" + input + "\"",
				"DATABASE_URL='" + input + "'",
			} {
				val, found, err := envFileValue([]byte(line), "DATABASE_URL")
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, input, val)
			}
		}

		if !strings.ContainsAny(input, "'\r\n") {
			val, found, err := envFileValue([]byte("DATABASE_URL='"+input+"'"), "DATABASE_URL")
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, input, val)
		}
	})
}

func TestDocumentsTable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		schema string
		want   string
	}{
		{name: "empty", schema: "", want: "documents"},
		{name: "plain", schema: "plain", want: `"plain"."documents"`},
		{name: "space_and_capitals", schema: "Corpus A", want: `"Corpus A"."documents"`},
		{name: "embedded_quote", schema: `Quote"d`, want: `"Quote""d"."documents"`},
		{name: "uppercase", schema: "UPPER", want: `"UPPER"."documents"`},
		{name: "multibyte", schema: "métadonnées", want: `"métadonnées"."documents"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, documentsTable(tc.schema))
		})
	}
}

func TestSanitizeDatabaseError(t *testing.T) {
	isolatePostgresEnv(t)

	ctx := t.Context()
	forbiddenValues := []string{fixtureUser, fixturePassword, fixtureDatabase, fixtureHost, net.JoinHostPort(fixtureHost, unreachablePort), "db.example.test", "5432", "Corpus A", "does not exist"}
	requireValueFree := func(t *testing.T, err error) {
		t.Helper()
		for _, rendered := range []string{err.Error(), fmt.Sprintf("%v", err), fmt.Sprintf("%+v", err)} {
			for _, forbidden := range forbiddenValues {
				require.NotContains(t, rendered, forbidden)
			}
		}
	}

	require.NoError(t, sanitizeDatabaseError(ctx, nil))
	require.Equal(t, pgx.ErrNoRows, sanitizeDatabaseError(ctx, pgx.ErrNoRows))
	scanErr := nullDocTypeError()
	require.Equal(t, scanErr, sanitizeDatabaseError(ctx, scanErr))

	t.Run("statement_error_keeps_only_sqlstate", func(t *testing.T) {
		pgErr := &pgconn.PgError{Code: "42P01", Message: `relation "Corpus A".documents does not exist`}
		sanitized := sanitizeDatabaseError(ctx, pgErr)
		require.EqualError(t, sanitized, "postgres: read: server error SQLSTATE 42P01")
		require.ErrorIs(t, sanitized, pgstore.ErrConnect)
		var kept *pgconn.PgError
		require.ErrorAs(t, sanitized, &kept)
		require.Equal(t, "42P01", kept.Code)
		require.Empty(t, kept.Message)
		requireValueFree(t, sanitized)
		require.EqualError(t, sanitizeDatabaseError(ctx, fmt.Errorf("wrap: %w", pgErr)), sanitized.Error())
	})

	t.Run("server_message_with_a_host", func(t *testing.T) {
		pgErr := &pgconn.PgError{Severity: "FATAL", Code: "08006", Message: "could not reach db.example.test:5432"}
		sanitized := sanitizeDatabaseError(ctx, pgErr)
		require.EqualError(t, sanitized, "postgres: read: server error SQLSTATE 08006")
		requireValueFree(t, sanitized)
	})

	t.Run("invalid_sqlstate_is_dropped", func(t *testing.T) {
		for _, code := range []string{"8006", "080066", "08oo6", "0800 ", "X'; --", ""} {
			sanitized := sanitizeDatabaseError(ctx, &pgconn.PgError{Code: code, Message: "db.example.test:5432"})
			require.EqualError(t, sanitized, "postgres: read: server error", code)
			require.ErrorIs(t, sanitized, pgstore.ErrConnect, code)
			require.NotErrorAs(t, sanitized, new(*pgconn.PgError), code)
			require.NotContains(t, sanitized.Error(), "SQLSTATE", code)
			requireValueFree(t, sanitized)
		}
	})

	t.Run("joined_server_errors_collapse", func(t *testing.T) {
		sanitized := sanitizeDatabaseError(ctx, errors.Join(
			&pgconn.PgError{Code: "57P01", Message: "host db.example.test"},
			&pgconn.PgError{Code: "57P01"},
		))
		require.EqualError(t, sanitized, "postgres: read: server error SQLSTATE 57P01")
		requireValueFree(t, sanitized)
	})

	refused := refusedConnectError(t)
	config, err := pgconn.ParseConfig(fixtureURIDSN(unreachablePort, ""))
	require.NoError(t, err)
	config.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		return nil, &pgconn.PgError{Code: "57P03", Message: fixtureDatabase + " is starting up"}
	}
	_, rejected := pgconn.ConnectConfig(ctx, config)
	require.ErrorAs(t, rejected, new(*pgconn.ConnectError))
	require.ErrorAs(t, rejected, new(*pgconn.PgError))

	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"refused", refused, "postgres: read: connection refused"},
		{"rejected", rejected, "postgres: read: server error SQLSTATE 57P03"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			safeErr := sanitizeDatabaseError(ctx, tc.err)
			require.EqualError(t, safeErr, tc.want)
			require.ErrorIs(t, safeErr, pgstore.ErrConnect)
			require.NotErrorAs(t, safeErr, new(*pgconn.ConnectError))
			requireValueFree(t, safeErr)
		})
	}

	require.EqualError(t, sanitizeDatabaseError(ctx, readNetworkError()), "postgres: read: connection closed by the server")
}

func TestDatabaseOpenFailureReason(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{
			name: "metadata_schema_sentinel",
			err:  pgstore.ErrMetadataSchema,
			want: "could not bind DATABASE_SCHEMA",
		},
		{
			name: "wrapped_metadata_schema",
			err:  fmt.Errorf("postgres: check the metadata corpus: %w", pgstore.ErrMetadataSchema),
			want: "could not bind DATABASE_SCHEMA",
		},
		{
			name: "deadline_joined_metadata_schema",
			err:  errors.Join(pgstore.ErrMetadataSchema, context.DeadlineExceeded),
			want: "could not bind DATABASE_SCHEMA",
		},
		{
			name: "connect_failure",
			err:  errors.New(pingClosedDetail),
			want: "could not open the PostgreSQL client",
		},
		{
			name: "connect_class",
			err:  fmt.Errorf("postgres: ping: %w", pgstore.ErrConnect),
			want: "could not open the PostgreSQL client",
		},
		{
			name: "deadline_exceeded",
			err:  context.DeadlineExceeded,
			want: "could not open the PostgreSQL client",
		},
		{
			name: "corpus_check_connection_failure",
			err:  pgstore.ConnectionFailure(context.Background(), "check the metadata corpus", readNetworkError()),
			want: "could not open the PostgreSQL client",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, databaseOpenFailureReason(tc.err))
		})
	}
}

func TestLoadDatabaseSettings(t *testing.T) {
	uri := fixtureURIDSN(unreachablePort, "")
	address := net.JoinHostPort(fixtureHost, unreachablePort)
	for _, tc := range []struct {
		name      string
		content   string
		envSchema string
		want      databaseSettings
		wantErr   string
		forbid    []string
	}{
		{
			name:    "double_quoted_schema",
			content: "DATABASE_URL=\"" + uri + "\"\nDATABASE_SCHEMA=\"Corpus A\"\n",
			want:    databaseSettings{url: uri, schema: "Corpus A"},
		},
		{
			name:    "single_quoted_schema",
			content: "DATABASE_URL='" + uri + "'\nDATABASE_SCHEMA='Corpus A'\n",
			want:    databaseSettings{url: uri, schema: "Corpus A"},
		},
		{
			name:    "export_schema",
			content: "DATABASE_URL=" + uri + "\nexport DATABASE_SCHEMA=\"Corpus A\"\n",
			want:    databaseSettings{url: uri, schema: "Corpus A"},
		},
		{
			name:    "empty_schema",
			content: "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA=\n",
			want:    databaseSettings{url: uri},
		},
		{
			name:    "empty_quoted_schema",
			content: "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA=\"\"\n",
			want:    databaseSettings{url: uri},
		},
		{
			name:      "ignores_process_env_schema",
			content:   "DATABASE_URL=" + uri + "\n",
			envSchema: "Corpus A",
			want:      databaseSettings{url: uri},
		},
		{
			name:    "schema_without_url_skips",
			content: "DATABASE_SCHEMA=\"Corpus A\"\n",
			want:    databaseSettings{},
		},
		{
			name:    "invalid_schema_with_empty_url_skips",
			content: "DATABASE_URL=\nDATABASE_SCHEMA=pg_bad\n",
			want:    databaseSettings{},
		},
		{
			name:    "duplicate_schema",
			content: "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA=\"Secret One\"\nDATABASE_SCHEMA=\"Secret Two\"\n",
			wantErr: ".env: line 3: DATABASE_SCHEMA is defined again (first on line 2)",
			forbid:  []string{"Secret One", "Secret Two"},
		},
		{
			name:    "invalid_schema_omits_value",
			content: "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA=pg_secret\n",
			wantErr: ".env: config: DATABASE_SCHEMA must not start with pg_",
			forbid:  []string{"pg_secret", "secret"},
		},
		{
			name:    "unmatched_quote_schema",
			content: "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA=\"Secret One\n",
			wantErr: ".env: line 2: DATABASE_SCHEMA has an unmatched quote",
			forbid:  []string{"Secret One"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("DATABASE_SCHEMA", tc.envSchema)
			require.NoError(t, os.WriteFile(".env", []byte(tc.content), 0o600))
			got, err := loadDatabaseSettings()
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				require.Equal(t, databaseSettings{}, got)
				for _, secret := range append([]string{
					fixtureUser,
					fixturePassword,
					fixtureHost,
					address,
					fixtureDatabase,
					uri,
				}, tc.forbid...) {
					require.NotContains(t, err.Error(), secret)
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestDSNWithSearchPath(t *testing.T) {
	isolatePostgresEnv(t)

	for _, base := range []string{
		"postgres://fixture:fixture-password@127.0.0.1:5432/fixture_database",
		"postgres://fixture:fixture-password@127.0.0.1:5432/fixture_database?sslmode=disable",
	} {
		dsn := dsnWithSearchPath(t, base, "public")
		cfg, err := pgxpool.ParseConfig(dsn)
		require.NoError(t, err)
		require.Equal(t, "-c search_path=public", cfg.ConnConfig.RuntimeParams["options"])
	}
}
