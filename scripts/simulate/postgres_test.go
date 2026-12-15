package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

const (
	databaseChild       = "QUARRY_SIMULATE_TEST_DATABASE_PROCESS"
	childGuideID        = "QUARRY_SIMULATE_TEST_GUIDE_ID"
	childReportID       = "QUARRY_SIMULATE_TEST_REPORT_ID"
	healthCheckSetting  = "pool_health_check_period"
	fixtureHost         = "127.0.0.1"
	fixtureUser         = "fixture_user_marker"
	fixturePassword     = "fixture-password"
	fixtureDatabase     = "fixture_database"
	openFailureResult   = "RESULT:   FAIL   could not open the PostgreSQL client"
	schemaFailureResult = "RESULT:   FAIL   could not bind DATABASE_SCHEMA"
	readFailureResult   = "RESULT:   FAIL   could not read the database settings from .env"
	nonpositiveDetail   = "postgres: configure pool: pool_health_check_period must be greater than zero"
	malformedDetail     = "postgres: configure pool: invalid pool_health_check_period"
	pingClosedDetail    = "postgres: ping: connection closed by the server"
	childWatchdog       = 10 * time.Second
	unreachablePort     = "1"
)

// TestVerifyDatabaseProcess is the subprocess entry point. It runs in a
// directory whose .env the parent wrote, because the child exits through
// os.Exit on a failed verification and would skip its own temporary
// directory cleanup. The parent tests inspect the child's output.
func TestVerifyDatabaseProcess(t *testing.T) {
	if os.Getenv(databaseChild) == "" {
		t.Skip("subprocess entry point")
	}
	if id := os.Getenv(childGuideID); id != "" {
		guideID = id
	}
	if id := os.Getenv(childReportID); id != "" {
		reportID = id
	}
	verifyConfiguredDatabase(t.Context())
	t.Fatal("verification returned")
}

type databaseRun struct {
	output   string
	exitCode int
}

func runVerifyDatabaseEnv(t *testing.T, content string, extraEnv ...string) databaseRun {
	t.Helper()
	executable, err := os.Executable()
	require.NoError(t, err)
	workDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workDir, ".env"), []byte(content), 0o600))
	watchdog, cancel := context.WithTimeout(t.Context(), childWatchdog)
	defer cancel()
	var output bytes.Buffer
	cmd := exec.CommandContext(watchdog, executable, "-test.run=^TestVerifyDatabaseProcess$") // #nosec G204 -- executable is the current test binary from os.Executable.
	cmd.Stdout = &output
	cmd.Stderr = &output
	cmd.Dir = workDir
	cmd.WaitDelay = time.Second
	cmd.Env = slices.DeleteFunc(cmd.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, "PG") ||
			strings.HasPrefix(entry, "DATABASE_SCHEMA=") ||
			strings.HasPrefix(entry, childGuideID+"=") ||
			strings.HasPrefix(entry, childReportID+"=")
	})
	cmd.Env = append(cmd.Env, databaseChild+"=1")
	cmd.Env = append(cmd.Env, extraEnv...)
	err = cmd.Run()
	require.NoError(t, watchdog.Err(), "verification exceeded its watchdog: %s", &output)
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "%s", &output)
	return databaseRun{output: output.String(), exitCode: exit.ExitCode()}
}

func runVerifyDatabase(t *testing.T, dsn string) databaseRun {
	t.Helper()
	return runVerifyDatabaseEnv(t, "DATABASE_URL="+dsn+"\n")
}

func requireCleanFailureWith(t *testing.T, run databaseRun, expectedResult string) {
	t.Helper()
	require.Equal(t, 1, run.exitCode, "%s", run.output)
	require.Contains(t, run.output, expectedResult)
	for _, forbidden := range []string{"panic:", "goroutine ", "WARNING: DATA RACE", fixturePassword} {
		require.NotContains(t, run.output, forbidden)
	}
}

func requireCleanFailure(t *testing.T, run databaseRun) {
	t.Helper()
	requireCleanFailureWith(t, run, openFailureResult)
}

func fixtureKeywordDSN(port, period string) string {
	dsn := "host=" + fixtureHost + " port=" + port + " user=" + fixtureUser + " password=" + fixturePassword +
		" dbname=" + fixtureDatabase + " sslmode=disable"
	if period != "" {
		dsn += " " + healthCheckSetting + "=" + period
	}
	return dsn
}

func fixtureURIDSN(port, period string) string {
	query := url.Values{"sslmode": {"disable"}}
	if period != "" {
		query.Set(healthCheckSetting, period)
	}
	dsn := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(fixtureUser, fixturePassword),
		Host:     net.JoinHostPort(fixtureHost, port),
		Path:     "/" + fixtureDatabase,
		RawQuery: query.Encode(),
	}
	return dsn.String()
}

var fixtureSyntaxes = []struct {
	name string
	dsn  func(port, period string) string
}{
	{"keyword", fixtureKeywordDSN},
	{"uri", fixtureURIDSN},
}

func TestVerifyDatabaseRejectsNonpositiveHealthCheckPeriod(t *testing.T) {
	for _, syntax := range fixtureSyntaxes {
		for _, period := range []string{"0s", "0", "-0s", "-1ns", "-1s"} {
			t.Run(syntax.name+"/"+period, func(t *testing.T) {
				run := runVerifyDatabase(t, syntax.dsn(unreachablePort, period))
				requireCleanFailure(t, run)
				require.Contains(t, run.output, nonpositiveDetail)
				require.NotContains(t, run.output, "postgres: ping:")
				for _, forbidden := range []string{fixtureHost, fixtureDatabase} {
					require.NotContains(t, run.output, forbidden)
				}
			})
		}
	}
}

func TestVerifyDatabaseRejectsMalformedHealthCheckPeriod(t *testing.T) {
	for _, syntax := range fixtureSyntaxes {
		for _, period := range []string{"broken", "4fortnights", "9223372036854775808ns"} {
			t.Run(syntax.name+"/"+period, func(t *testing.T) {
				run := runVerifyDatabase(t, syntax.dsn(unreachablePort, period))
				requireCleanFailure(t, run)
				require.Contains(t, run.output, malformedDetail)
				require.NotContains(t, run.output, "postgres: ping:")
				for _, forbidden := range []string{fixtureHost, fixtureDatabase, period} {
					require.NotContains(t, run.output, forbidden)
				}
			})
		}
	}
	t.Run("keyword/empty", func(t *testing.T) {
		run := runVerifyDatabase(t, fixtureKeywordDSN(unreachablePort, "")+" "+healthCheckSetting+"=''")
		requireCleanFailure(t, run)
		require.Contains(t, run.output, malformedDetail)
		require.NotContains(t, run.output, fixtureDatabase)
	})
	t.Run("uri/empty", func(t *testing.T) {
		run := runVerifyDatabase(t, fixtureURIDSN(unreachablePort, "")+"&"+healthCheckSetting+"=")
		requireCleanFailure(t, run)
		require.Contains(t, run.output, malformedDetail)
		require.NotContains(t, run.output, fixtureDatabase)
	})
}

// closingListener accepts loopback connections, records each dial, reads the
// initial startup bytes and closes the connection cleanly so a client that
// passes configuration fails at its first database round trip.
func closingListener(t *testing.T) (string, *atomic.Int64) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort(fixtureHost, "0"))
	require.NoError(t, err)
	var accepted atomic.Int64
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		buf := make([]byte, 1024)
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			accepted.Add(1)
			_ = conn.SetReadDeadline(time.Now().Add(time.Second))
			_, _ = conn.Read(buf)
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		wg.Wait()
	})
	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	return port, &accepted
}

func TestVerifyDatabaseAcceptsPositiveHealthCheckPeriod(t *testing.T) {
	port, accepted := closingListener(t)
	address := net.JoinHostPort(fixtureHost, port)
	for _, syntax := range fixtureSyntaxes {
		for _, period := range []string{"", "100ms", "2m"} {
			name := period
			if name == "" {
				name = "omitted"
			}
			t.Run(syntax.name+"/"+name, func(t *testing.T) {
				before := accepted.Load()
				run := runVerifyDatabase(t, syntax.dsn(port, period))
				requireCleanFailure(t, run)
				require.Greater(t, accepted.Load(), before, "client must dial %s", address)
				require.Contains(t, run.output, pingClosedDetail)
				require.NotContains(t, run.output, "configure pool")
				for _, forbidden := range []string{fixtureUser, fixtureDatabase, fixtureHost, address} {
					require.NotContains(t, run.output, forbidden)
				}
			})
		}
	}
}

func TestVerifyDatabaseUnquotesEnvFileValues(t *testing.T) {
	port, accepted := closingListener(t)
	uri := fixtureURIDSN(port, "")
	address := net.JoinHostPort(fixtureHost, port)
	for _, tc := range []struct {
		name    string
		content string
	}{
		{"double-quoted", "DATABASE_URL=\"" + uri + "\"\n"},
		{"single-quoted", "DATABASE_URL='" + uri + "'\n"},
		{"export-space", "export DATABASE_URL=\"" + uri + "\"\n"},
		{"export-tab", "export\tDATABASE_URL='" + uri + "'\n"},
		{"crlf", "OTHER=1\r\nDATABASE_URL=\"" + uri + "\"\r\n"},
		{"multi-line-other-value", "OTHER=\"first\nDATABASE_URL: x\"\nDATABASE_URL=\"" + uri + "\"\n"},
		{"multi-line-other-duplicate", "OTHER=\"first\nDATABASE_URL=evil\"\nDATABASE_URL=\"" + uri + "\"\n"},
		{"multi-line-other-bare-key", "OTHER=\"first\nDATABASE_URL\n\"\nDATABASE_URL=\"" + uri + "\"\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := accepted.Load()
			run := runVerifyDatabaseEnv(t, tc.content)
			requireCleanFailure(t, run)
			require.Greater(t, accepted.Load(), before, "client must dial the unquoted address %s", address)
			require.Contains(t, run.output, pingClosedDetail)
			require.NotContains(t, run.output, ".s.PGSQL")
			require.NotContains(t, run.output, "configure pool")
			for _, forbidden := range []string{fixtureUser, fixtureDatabase, fixtureHost, address} {
				require.NotContains(t, run.output, forbidden)
			}
		})
	}
	t.Run("quoted-nonpositive", func(t *testing.T) {
		run := runVerifyDatabaseEnv(t, "DATABASE_URL=\""+fixtureURIDSN(unreachablePort, "0s")+"\"\n")
		requireCleanFailure(t, run)
		require.Contains(t, run.output, nonpositiveDetail)
		require.NotContains(t, run.output, "postgres: ping:")
		require.NotContains(t, run.output, ".s.PGSQL")
	})
	t.Run("trailing-quote", func(t *testing.T) {
		run := runVerifyDatabaseEnv(t, "DATABASE_URL="+fixtureURIDSN(unreachablePort, "")+"\"\n")
		requireCleanFailure(t, run)
		require.NotContains(t, run.output, "postgres: ping:")
		require.NotContains(t, run.output, ".s.PGSQL")
	})
}

func TestVerifyDatabaseRejectsAmbiguousEnvFileValues(t *testing.T) {
	uri := fixtureURIDSN(unreachablePort, "")
	for _, tc := range []struct {
		name       string
		content    string
		wantDetail string
	}{
		{
			name:       "unmatched-double-quote",
			content:    "DATABASE_URL=\"" + uri + "\n",
			wantDetail: ".env: line 1: DATABASE_URL has an unmatched quote",
		},
		{
			name:       "unmatched-single-quote",
			content:    "DATABASE_URL='" + uri + "\n",
			wantDetail: ".env: line 1: DATABASE_URL has an unmatched quote",
		},
		{
			name:       "mismatched-quotes",
			content:    "DATABASE_URL=\"" + uri + "'\n",
			wantDetail: ".env: line 1: DATABASE_URL has an unmatched quote",
		},
		{
			name:       "duplicate-key",
			content:    "DATABASE_URL=\"" + uri + "\"\nDATABASE_URL='" + uri + "'\n",
			wantDetail: ".env: line 2: DATABASE_URL is defined again (first on line 1)",
		},
		{
			name:       "space-before-equals",
			content:    "DATABASE_URL =\"" + uri + "\"\n",
			wantDetail: ".env: line 1: remove the spaces around DATABASE_URL=",
		},
		{
			name:       "space-after-equals",
			content:    "DATABASE_URL= \"" + uri + "\"\n",
			wantDetail: ".env: line 1: DATABASE_URL has a space after =",
		},
		{
			name:       "inline-comment",
			content:    "DATABASE_URL=" + uri + " # comment\n",
			wantDetail: ".env: line 1: DATABASE_URL has an inline comment",
		},
		{
			name:       "unquoted-dollar",
			content:    "DATABASE_URL=" + uri + "$ENV\n",
			wantDetail: `.env: line 1: DATABASE_URL contains $ or \, which env files expand; use single quotes`,
		},
		{
			name:       "double-quoted-backslash",
			content:    "DATABASE_URL=\"" + uri + "\\\"\n",
			wantDetail: `.env: line 1: DATABASE_URL contains $ or \, which env files expand; use single quotes`,
		},
		{
			name:       "nested-quotes",
			content:    "DATABASE_URL=\"'" + uri + "'\"\n",
			wantDetail: ".env: DATABASE_URL must start with a URL scheme or a connection keyword",
		},
		{
			name:       "colon",
			content:    "DATABASE_URL: " + uri + "\n",
			wantDetail: ".env: line 1: replace DATABASE_URL: with DATABASE_URL=",
		},
		{
			name:       "bom-colon",
			content:    byteOrderMark + "DATABASE_URL: " + uri + "\n",
			wantDetail: ".env: line 1: replace DATABASE_URL: with DATABASE_URL=",
		},
		{
			name:       "bare-key",
			content:    "OTHER=1\nDATABASE_URL\n",
			wantDetail: ".env: line 2: DATABASE_URL has no =",
		},
		{
			name:       "unclosed-other-quote",
			content:    "DATABASE_URL=" + uri + "\nOTHER=\"unclosed\n",
			wantDetail: ".env: line 2: a quoted value has no closing quote",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := runVerifyDatabaseEnv(t, tc.content)
			requireCleanFailureWith(t, run, readFailureResult)
			require.Contains(t, run.output, tc.wantDetail)
			require.NotContains(t, run.output, "postgres: ping:")
			require.NotContains(t, run.output, ".s.PGSQL")
		})
	}
}

func TestVerifyDatabaseReadsEnvFileAfterByteOrderMark(t *testing.T) {
	uri := fixtureURIDSN(unreachablePort, "")
	for _, tc := range []struct {
		name       string
		lineEnding string
	}{
		{name: "lf", lineEnding: "\n"},
		{name: "crlf", lineEnding: "\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := runVerifyDatabaseEnv(t, byteOrderMark+"DATABASE_URL="+uri+tc.lineEnding)
			requireCleanFailure(t, run)
			require.NotContains(t, run.output, "WARNING: DATABASE_URL not found")
		})
	}
}

func TestVerifyDatabaseSkipsWithoutDatabaseURL(t *testing.T) {
	originalPassed, originalTotal, originalResults := passed, total, results
	t.Cleanup(func() { passed, total, results = originalPassed, originalTotal, originalResults })
	for name, content := range map[string]*string{
		"no_env_file":           nil,
		"without_variable":      ptr("OTHER_SETTING=value\n"),
		"empty_variable":        ptr("DATABASE_URL=\n"),
		"empty_double_quoted":   ptr("DATABASE_URL=\"\"\n"),
		"empty_single_quoted":   ptr("DATABASE_URL=''\n"),
		"commented_variable":    ptr("# DATABASE_URL=" + fixtureKeywordDSN(unreachablePort, "0s") + "\n"),
		"schema_without_url":    ptr("DATABASE_SCHEMA=\"Corpus A\"\n"),
		"schema_with_empty_url": ptr("DATABASE_URL=\nDATABASE_SCHEMA=\"Corpus A\"\n"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			if content != nil {
				require.NoError(t, os.WriteFile(".env", []byte(*content), 0o600))
			}
			verifyConfiguredDatabase(t.Context())
			require.Equal(t, originalTotal, total)
			require.Equal(t, originalPassed, passed)
			require.Len(t, results, len(originalResults))
		})
	}
}

func ptr(value string) *string { return &value }

func TestVerifyDatabaseReadsCompletedDocuments(t *testing.T) {
	originalPassed, originalTotal, originalResults := passed, total, results
	originalGuide, originalReport := guideID, reportID
	t.Cleanup(func() {
		passed, total, results = originalPassed, originalTotal, originalResults
		guideID, reportID = originalGuide, originalReport
	})
	base := pgtest.Start(t)
	setup, err := pgstore.NewClient(t.Context(), base)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, setup.Close(context.Background())) })
	require.NoError(t, setup.RunMigrations(t.Context()))
	guideID, reportID = uuid.NewString(), uuid.NewString()
	for id, docType := range map[string]string{guideID: "reference", reportID: "report"} {
		require.NoError(t, setup.InsertDocument(t.Context(), domain.Document{
			ID:       domain.DocumentID(id),
			Metadata: map[string]any{"doc_type": docType},
		}))
		require.NoError(t, setup.UpdateDocumentStatus(t.Context(), domain.DocumentID(id), "completed"))
	}
	address, err := url.Parse(base)
	require.NoError(t, err)
	query := address.Query()
	query.Set(healthCheckSetting, "2m")
	address.RawQuery = query.Encode()

	t.Run("unquoted", func(t *testing.T) {
		verifyDatabase(t.Context(), databaseSettings{url: address.String()})
		require.Equal(t, originalTotal, total, "verification reported a failed scenario")
		require.Equal(t, originalPassed, passed)
	})
	t.Run("double_quoted_env", func(t *testing.T) {
		t.Chdir(t.TempDir())
		require.NoError(t, os.WriteFile(".env", []byte("DATABASE_URL=\""+address.String()+"\"\n"), 0o600))
		verifyConfiguredDatabase(t.Context())
		require.Equal(t, originalTotal, total, "verification reported a failed scenario")
		require.Equal(t, originalPassed, passed)
	})
	t.Run("single_quoted_env", func(t *testing.T) {
		t.Chdir(t.TempDir())
		require.NoError(t, os.WriteFile(".env", []byte("DATABASE_URL='"+address.String()+"'\n"), 0o600))
		verifyConfiguredDatabase(t.Context())
		require.Equal(t, originalTotal, total, "verification reported a failed scenario")
		require.Equal(t, originalPassed, passed)
	})
}

func TestVerifyDatabaseRejectsInvalidSchema(t *testing.T) {
	uri := fixtureURIDSN(unreachablePort, "")
	address := net.JoinHostPort(fixtureHost, unreachablePort)
	tooLong := "secret-" + strings.Repeat("a", 57)
	require.Len(t, tooLong, 64)
	for _, tc := range []struct {
		name       string
		content    string
		wantDetail string
		forbid     []string
	}{
		{
			name:       "pg_x",
			content:    "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA=pg_x\n",
			wantDetail: ".env: config: DATABASE_SCHEMA must not start with pg_",
			forbid:     []string{"pg_x"},
		},
		{
			name:       "user_placeholder",
			content:    "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA='$user'\n",
			wantDetail: ".env: config: DATABASE_SCHEMA must not be $user",
		},
		{
			name:       "unquoted_user_placeholder",
			content:    "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA=$user\n",
			wantDetail: `.env: line 2: DATABASE_SCHEMA contains $ or \, which env files expand; use single quotes`,
			forbid:     []string{"$user"},
		},
		{
			name:       "information_schema",
			content:    "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA=information_schema\n",
			wantDetail: ".env: config: DATABASE_SCHEMA must not be information_schema",
		},
		{
			name:       "64_bytes",
			content:    "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA=\"" + tooLong + "\"\n",
			wantDetail: ".env: config: DATABASE_SCHEMA must be at most 63 bytes",
			forbid:     []string{tooLong, "secret-"},
		},
		{
			name:       "trailing_space_inside_quotes",
			content:    "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA=\"secret-corpus \"\n",
			wantDetail: ".env: config: DATABASE_SCHEMA must not start or end with whitespace",
			forbid:     []string{"secret-corpus"},
		},
		{
			name:       "leading_space_inside_quotes",
			content:    "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA=\" secret-corpus\"\n",
			wantDetail: ".env: config: DATABASE_SCHEMA must not start or end with whitespace",
			forbid:     []string{"secret-corpus"},
		},
		{
			name:       "control_character",
			content:    "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA=\"secret\x01corpus\"\n",
			wantDetail: ".env: config: DATABASE_SCHEMA must not contain control characters",
			forbid:     []string{"secret", "corpus"},
		},
		{
			name:       "invalid_utf8",
			content:    "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA=\"secret\xffcorpus\"\n",
			wantDetail: ".env: config: DATABASE_SCHEMA must be valid UTF-8",
			forbid:     []string{"secret", "corpus"},
		},
		{
			name:       "duplicate_schema",
			content:    "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA=\"Secret One\"\nDATABASE_SCHEMA=\"Secret Two\"\n",
			wantDetail: ".env: line 3: DATABASE_SCHEMA is defined again (first on line 2)",
			forbid:     []string{"Secret One", "Secret Two"},
		},
		{
			name:       "unmatched_quote",
			content:    "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA=\"Secret One\n",
			wantDetail: ".env: line 2: DATABASE_SCHEMA has an unmatched quote",
			forbid:     []string{"Secret One"},
		},
		{
			name:       "schema_colon",
			content:    "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA: corpus_marker\n",
			wantDetail: ".env: line 2: replace DATABASE_SCHEMA: with DATABASE_SCHEMA=",
			forbid:     []string{"corpus_marker"},
		},
		{
			name:       "schema_bare_key",
			content:    "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA\n",
			wantDetail: ".env: line 2: DATABASE_SCHEMA has no =",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := runVerifyDatabaseEnv(t, tc.content)
			requireCleanFailureWith(t, run, readFailureResult)
			require.Contains(t, run.output, tc.wantDetail)
			for _, forbidden := range append([]string{
				"postgres: ping:",
				"cannot connect",
				".s.PGSQL",
				fixtureUser,
				fixturePassword,
				fixtureHost,
				address,
				fixtureDatabase,
				uri,
			}, tc.forbid...) {
				require.NotContains(t, run.output, forbidden)
			}
		})
	}
}

func TestVerifyDatabaseSchemaConnectFailureOmitsSchemaAndDSN(t *testing.T) {
	port, accepted := closingListener(t)
	uri := fixtureURIDSN(port, "")
	address := net.JoinHostPort(fixtureHost, port)
	const secretSchema = "Secret Corpus"
	unbound := runVerifyDatabaseEnv(t, "DATABASE_URL=\""+uri+"\"\n")
	before := accepted.Load()
	run := runVerifyDatabaseEnv(t, "DATABASE_URL=\""+uri+"\"\nDATABASE_SCHEMA=\""+secretSchema+"\"\n")
	requireCleanFailure(t, run)
	require.Greater(t, accepted.Load(), before, "client must dial the listener")
	require.Contains(t, run.output, pingClosedDetail)
	require.Equal(t, unbound.output, run.output, "a connection failure must read the same with and without DATABASE_SCHEMA")
	for _, forbidden := range []string{pgstore.ErrMetadataSchema.Error(), schemaFailureResult, secretSchema, fixtureUser, fixturePassword, fixtureHost, fixtureDatabase, address, uri} {
		require.NotContains(t, run.output, forbidden)
	}
}

func dsnWithSearchPath(t *testing.T, base, path string) string {
	t.Helper()
	parsed, err := url.Parse(base)
	require.NoError(t, err)
	param := "options=" + strings.ReplaceAll(url.QueryEscape("-c search_path="+path), "+", "%20")
	if parsed.RawQuery == "" {
		parsed.RawQuery = param
	} else {
		parsed.RawQuery += "&" + param
	}
	return parsed.String()
}

func seedDocuments(t *testing.T, client *pgstore.Client, docs map[string]string) {
	t.Helper()
	for id, docType := range docs {
		require.NoError(t, client.InsertDocument(t.Context(), domain.Document{
			ID:       domain.DocumentID(id),
			Metadata: map[string]any{"doc_type": docType},
		}))
		require.NoError(t, client.UpdateDocumentStatus(t.Context(), domain.DocumentID(id), "completed"))
	}
}

type boundCorpus struct {
	admin       *pgstore.Client
	dsn         string
	boundSchema string
	emptySchema string
	guideID     string
	reportID    string
}

func boundCorpusFixture(t *testing.T) boundCorpus {
	t.Helper()
	base := pgtest.Start(t)
	admin, err := pgstore.NewClient(t.Context(), base)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, admin.Close(context.Background())) })

	const (
		boundSchema = "Corpus A"
		emptySchema = "Empty Corpus"
	)
	_, err = admin.Pool.Exec(t.Context(),
		"CREATE SCHEMA "+pgx.Identifier{boundSchema}.Sanitize()+"; CREATE SCHEMA "+pgx.Identifier{emptySchema}.Sanitize())
	require.NoError(t, err)

	decoy, err := pgstore.NewClientWithSchema(t.Context(), base, "public")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, decoy.Close(context.Background())) })
	require.NoError(t, decoy.RunMigrations(t.Context()))

	bound, err := pgstore.NewClientWithSchema(t.Context(), base, boundSchema)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, bound.Close(context.Background())) })
	require.NoError(t, bound.RunMigrations(t.Context()))

	guide, report := uuid.NewString(), uuid.NewString()
	seedDocuments(t, bound, map[string]string{guide: "reference", report: "report"})
	seedDocuments(t, decoy, map[string]string{guide: "report", report: "reference"})

	return boundCorpus{
		admin:       admin,
		dsn:         dsnWithSearchPath(t, base, "public"),
		boundSchema: boundSchema,
		emptySchema: emptySchema,
		guideID:     guide,
		reportID:    report,
	}
}

func TestVerifyDatabaseReadsBoundSchema(t *testing.T) {
	originalPassed, originalTotal, originalResults := passed, total, results
	originalGuide, originalReport := guideID, reportID
	t.Cleanup(func() {
		passed, total, results = originalPassed, originalTotal, originalResults
		guideID, reportID = originalGuide, originalReport
	})

	f := boundCorpusFixture(t)
	guideID, reportID = f.guideID, f.reportID
	docEnv := []string{childGuideID + "=" + f.guideID, childReportID + "=" + f.reportID}

	t.Run("bound", func(t *testing.T) {
		t.Chdir(t.TempDir())
		content := "DATABASE_URL=\"" + f.dsn + "\"\nDATABASE_SCHEMA=\"" + f.boundSchema + "\"\n"
		require.NoError(t, os.WriteFile(".env", []byte(content), 0o600))
		verifyConfiguredDatabase(t.Context())
		require.Equal(t, originalTotal, total, "verification reported a failed scenario")
		require.Equal(t, originalPassed, passed)
	})

	t.Run("byte_order_mark", func(t *testing.T) {
		content := byteOrderMark + "DATABASE_SCHEMA=\"" + f.boundSchema + "\"\nDATABASE_URL=\"" + f.dsn + "\"\n"
		run := runVerifyDatabaseEnv(t, content, docEnv...)
		require.Contains(t, run.output, "Postgres verification: PASSED")
		require.NotContains(t, run.output, "WARNING: DATABASE_URL not found")
		require.NotContains(t, run.output, "RESULT:   FAIL")
	})

	t.Run("unbound", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			content  string
			extraEnv []string
		}{
			{
				name:     "unset_ignores_process_env",
				content:  "DATABASE_URL=\"" + f.dsn + "\"\n",
				extraEnv: []string{"DATABASE_SCHEMA=" + f.boundSchema},
			},
			{
				name:     "empty_value",
				content:  "DATABASE_URL=\"" + f.dsn + "\"\nDATABASE_SCHEMA=\n",
				extraEnv: []string{"DATABASE_SCHEMA=" + f.boundSchema},
			},
			{
				name:    "empty_quoted",
				content: "DATABASE_URL=\"" + f.dsn + "\"\nDATABASE_SCHEMA=\"\"\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				env := append(slices.Clone(docEnv), tc.extraEnv...)
				run := runVerifyDatabaseEnv(t, tc.content, env...)
				requireCleanFailureWith(t, run, "RESULT:   FAIL   wrong doc_type")
				require.NotContains(t, run.output, f.boundSchema)
				require.NotContains(t, run.output, f.dsn)
			})
		}
	})

	t.Run("not-migrated", func(t *testing.T) {
		content := "DATABASE_URL=\"" + f.dsn + "\"\nDATABASE_SCHEMA=\"" + f.emptySchema + "\"\n"
		run := runVerifyDatabaseEnv(t, content, docEnv...)
		requireCleanFailureWith(t, run, schemaFailureResult)
		require.Contains(t, run.output, pgstore.ErrMetadataSchema.Error())
		require.Contains(t, run.output, "DATABASE_SCHEMA has no migration history; apply the migrations to it first")
		require.NotContains(t, run.output, f.emptySchema)
		require.NotContains(t, run.output, f.dsn)
	})

	t.Run("missing", func(t *testing.T) {
		const missingSchema = "Missing Corpus"
		content := "DATABASE_URL=\"" + f.dsn + "\"\nDATABASE_SCHEMA=\"" + missingSchema + "\"\n"
		run := runVerifyDatabaseEnv(t, content, docEnv...)
		requireCleanFailureWith(t, run, schemaFailureResult)
		require.Contains(t, run.output, pgstore.ErrMetadataSchema.Error())
		require.Contains(t, run.output, "the schema is not usable on a new connection")
		require.NotContains(t, run.output, missingSchema)
		require.NotContains(t, run.output, f.dsn)
	})

	t.Run("dropped-documents", func(t *testing.T) {
		_, err := f.admin.Pool.Exec(t.Context(), "DROP TABLE "+pgx.Identifier{f.boundSchema, "documents"}.Sanitize()+" CASCADE")
		require.NoError(t, err)
		content := "DATABASE_URL=\"" + f.dsn + "\"\nDATABASE_SCHEMA=\"" + f.boundSchema + "\"\n"
		run := runVerifyDatabaseEnv(t, content, docEnv...)
		requireCleanFailureWith(t, run, "RESULT:   FAIL   document query failed")
		require.Contains(t, run.output, "postgres: read: server error SQLSTATE 42P01")
		require.NotContains(t, run.output, "does not exist")
		require.NotContains(t, run.output, "wrong doc_type")
		require.NotContains(t, run.output, f.boundSchema)
		require.NotContains(t, run.output, f.dsn)
		require.NotContains(t, run.output, "document not found in DB")
		require.NotContains(t, run.output, "DB check retry")
		require.NotContains(t, run.output, "Waiting 10 more seconds")
	})
}

type countingQuerier struct {
	db    rowQuerier
	calls int
}

func (q *countingQuerier) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	q.calls++
	return q.db.QueryRow(ctx, sql, args...)
}

func documentCheckAdmin(t *testing.T) (admin *pgstore.Client, base string) {
	t.Helper()
	base = pgtest.Start(t)
	admin, err := pgstore.NewClient(t.Context(), base)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, admin.Close(context.Background())) })
	require.NoError(t, admin.RunMigrations(t.Context()))
	return admin, base
}

func documentCheckClient(ctx context.Context, t *testing.T, base string) *pgstore.Client {
	t.Helper()
	client, err := pgstore.NewCorpusClient(ctx, base, "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close(context.WithoutCancel(ctx))) })
	return client
}

func insertCheckDocument(ctx context.Context, t *testing.T, admin *pgstore.Client, id, status string) {
	t.Helper()
	_, err := admin.Pool.Exec(ctx,
		"INSERT INTO documents (id, content, status, doc_type) VALUES ($1, '', $2, 'reference')", id, status)
	require.NoError(t, err)
}

const documentCheckQuery = "SELECT status, doc_type FROM documents WHERE id = $1"

func TestDocumentCheckAgainstPostgres(t *testing.T) {
	admin, base := documentCheckAdmin(t)
	client := documentCheckClient(t.Context(), t, base)

	for _, name := range []string{"missing_row", "appears_during_wait", "pending_then_completed"} {
		t.Run(name, func(t *testing.T) {
			id := uuid.NewString()
			db := &countingQuerier{db: client.Pool}
			var out bytes.Buffer
			check := documentCheck{db: db, query: documentCheckQuery, out: &out}
			switch name {
			case "missing_row":
				check.wait = func(context.Context) error { return nil }
			case "appears_during_wait":
				check.wait = func(ctx context.Context) error {
					insertCheckDocument(ctx, t, admin, id, "completed")
					return nil
				}
			case "pending_then_completed":
				insertCheckDocument(t.Context(), t, admin, id, "pending")
				check.wait = func(ctx context.Context) error {
					_, err := admin.Pool.Exec(ctx, "UPDATE documents SET status = 'completed' WHERE id = $1", id)
					require.NoError(t, err)
					return nil
				}
			}
			failure := check.verify(t.Context(), id, "reference")
			require.Equal(t, 2, db.calls)
			if name == "missing_row" {
				require.Equal(t, &checkFailure{reason: "document not found in DB", detail: "no rows in result set"}, failure)
				require.Contains(t, out.String(), "DB check retry for "+id+": ERROR no rows in result set")
				return
			}
			require.Nil(t, failure)
			if name == "pending_then_completed" {
				require.Contains(t, out.String(), "DB retry: id="+id+" status=completed doc_type=reference")
			}
		})
	}

	t.Run("refresh_connection_lost", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		address, err := url.Parse(base)
		require.NoError(t, err)
		proxyAddress, cut := forwardingProxy(t, address.Host)
		address.Host = proxyAddress
		proxyClient := documentCheckClient(ctx, t, address.String())

		id := uuid.NewString()
		insertCheckDocument(ctx, t, admin, id, "pending")
		db := &countingQuerier{db: proxyClient.Pool}
		var out bytes.Buffer
		check := documentCheck{db: db, query: documentCheckQuery, out: &out, wait: func(context.Context) error {
			cut()
			return nil
		}}
		failure := check.verify(ctx, id, "reference")
		require.NotNil(t, failure)
		require.Equal(t, "document query failed", failure.reason)
		require.True(t, strings.HasPrefix(failure.detail, "postgres: read: "), "%q", failure.detail)
		require.Equal(t, 2, db.calls)
		require.Contains(t, out.String(), "DB retry for "+id+": ERROR "+failure.detail)
		require.NotContains(t, out.String(), "DB retry: id=")
		_, proxyPort, err := net.SplitHostPort(proxyAddress)
		require.NoError(t, err)
		for _, forbidden := range []string{proxyAddress, proxyPort, strings.TrimPrefix(address.Path, "/"), "failed to connect", "user=", fixtureHost} {
			require.NotContains(t, failure.detail, forbidden)
			// Document IDs are printed independently of errors and can contain the port digits.
			require.NotContains(t, strings.ReplaceAll(out.String(), id, "<id>"), forbidden)
		}
	})
}

func TestDocumentCheckRedactsServerMessage(t *testing.T) {
	admin, base := documentCheckAdmin(t)
	client := documentCheckClient(t.Context(), t, base)
	// The function raises a server error whose message names an address, as a
	// proxy or a foreign data wrapper can, without touching any table.
	_, err := admin.Pool.Exec(t.Context(), `CREATE FUNCTION simulate_message_probe(text) RETURNS TABLE(status text, doc_type text)
		LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION USING ERRCODE = '08006', MESSAGE = 'could not reach db.example.test:5432'; END $$`)
	require.NoError(t, err)

	var out bytes.Buffer
	check := documentCheck{
		db:    client.Pool,
		query: "SELECT status, doc_type FROM simulate_message_probe($1)",
		out:   &out,
		wait:  func(context.Context) error { t.Fatal("a server error is not retried"); return nil },
	}
	failure := check.verify(t.Context(), "probe", "reference")
	require.Equal(t, &checkFailure{reason: "document query failed", detail: "postgres: read: server error SQLSTATE 08006"}, failure)
	require.Contains(t, out.String(), "DB check for probe: ERROR postgres: read: server error SQLSTATE 08006")
	for _, forbidden := range []string{"db.example.test", ":5432", "could not reach"} {
		require.NotContains(t, out.String(), forbidden)
		require.NotContains(t, failure.detail, forbidden)
	}
}

func TestDocumentCheckRefreshNullDocType(t *testing.T) {
	admin, base := documentCheckAdmin(t)
	client := documentCheckClient(t.Context(), t, base)
	_, err := admin.Pool.Exec(t.Context(), "ALTER TABLE documents ALTER COLUMN doc_type DROP NOT NULL")
	require.NoError(t, err)
	id := uuid.NewString()
	insertCheckDocument(t.Context(), t, admin, id, "pending")

	var out bytes.Buffer
	check := documentCheck{db: client.Pool, query: documentCheckQuery, out: &out, wait: func(ctx context.Context) error {
		_, updateErr := admin.Pool.Exec(ctx, "UPDATE documents SET status = 'completed', doc_type = NULL WHERE id = $1", id)
		require.NoError(t, updateErr)
		return nil
	}}
	failure := check.verify(t.Context(), id, "reference")
	require.NotNil(t, failure)
	require.Equal(t, "document query failed", failure.reason)
	require.Contains(t, failure.detail, "col: doc_type")
	require.Contains(t, failure.detail, "cannot scan NULL into *string")
	require.NotContains(t, out.String(), "DB retry: id=")
}

// forwardingProxy relays PostgreSQL traffic until cut closes all streams.
func forwardingProxy(t *testing.T, target string) (address string, cut func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", net.JoinHostPort(fixtureHost, "0"))
	if err != nil {
		cancel()
		t.Fatal(err)
	}

	var mu sync.Mutex
	var workers sync.WaitGroup
	connections := make(map[net.Conn]struct{})
	track := func(conn net.Conn) bool {
		mu.Lock()
		defer mu.Unlock()
		if ctx.Err() != nil {
			_ = conn.Close()
			return false
		}
		connections[conn] = struct{}{}
		return true
	}
	untrack := func(conn net.Conn) {
		_ = conn.Close()
		mu.Lock()
		delete(connections, conn)
		mu.Unlock()
	}
	workers.Go(func() {
		for {
			inbound, acceptErr := listener.Accept()
			if acceptErr != nil || !track(inbound) {
				return
			}
			workers.Go(func() {
				defer untrack(inbound)
				upstream, dialErr := (&net.Dialer{}).DialContext(ctx, "tcp", target)
				if dialErr != nil || !track(upstream) {
					return
				}
				defer untrack(upstream)
				var reply sync.WaitGroup
				reply.Go(func() {
					_, _ = io.Copy(inbound, upstream)
					_ = inbound.Close()
				})
				_, _ = io.Copy(upstream, inbound)
				_ = upstream.Close()
				reply.Wait()
			})
		}
	})
	var once sync.Once
	cut = func() {
		once.Do(func() {
			cancel()
			_ = listener.Close()
			mu.Lock()
			for conn := range connections {
				_ = conn.Close()
			}
			mu.Unlock()
			workers.Wait()
		})
	}
	t.Cleanup(cut)
	return listener.Addr().String(), cut
}
