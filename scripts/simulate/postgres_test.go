package main

import (
	"bytes"
	"context"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const (
	databaseChild      = "QUARRY_SIMULATE_TEST_DATABASE_PROCESS"
	healthCheckSetting = "pool_health_check_period"
	fixtureHost        = "127.0.0.1"
	fixturePassword    = "fixture-password"
	fixtureDatabase    = "fixture_database"
	openFailureResult  = "RESULT:   FAIL   could not open the PostgreSQL client"
	nonpositiveDetail  = "postgres: configure pool: pool_health_check_period must be greater than zero"
	malformedDetail    = "postgres: configure pool: invalid pool_health_check_period"
	childWatchdog      = 10 * time.Second
	unreachablePort    = "1"
)

// TestVerifyDatabaseProcess is the subprocess entry point. It runs in a
// directory whose .env the parent wrote, because the child exits through
// os.Exit on a failed verification and would skip its own temporary
// directory cleanup. The parent tests inspect the child's output.
func TestVerifyDatabaseProcess(t *testing.T) {
	if os.Getenv(databaseChild) == "" {
		t.Skip("subprocess entry point")
	}
	verifyConfiguredDatabase(t.Context())
	t.Fatal("verification returned")
}

type databaseRun struct {
	output   string
	exitCode int
}

func runVerifyDatabaseEnv(t *testing.T, content string) databaseRun {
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
	cmd.Env = slices.DeleteFunc(cmd.Environ(), func(entry string) bool { return strings.HasPrefix(entry, "PG") })
	cmd.Env = append(cmd.Env, databaseChild+"=1")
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

func requireCleanFailure(t *testing.T, run databaseRun) {
	t.Helper()
	require.Equal(t, 1, run.exitCode, "%s", run.output)
	require.Contains(t, run.output, openFailureResult)
	for _, forbidden := range []string{"panic:", "goroutine ", "WARNING: DATA RACE", fixturePassword} {
		require.NotContains(t, run.output, forbidden)
	}
}

func fixtureKeywordDSN(port, period string) string {
	dsn := "host=" + fixtureHost + " port=" + port + " user=fixture password=" + fixturePassword +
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
		User:     url.UserPassword("fixture", fixturePassword),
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

// closingListener accepts loopback connections and closes each one at once, so
// a client that passes configuration fails at its first database round trip.
func closingListener(t *testing.T) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort(fixtureHost, "0"))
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
	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	return port
}

func TestVerifyDatabaseAcceptsPositiveHealthCheckPeriod(t *testing.T) {
	port := closingListener(t)
	for _, syntax := range fixtureSyntaxes {
		for _, period := range []string{"", "100ms", "2m"} {
			name := period
			if name == "" {
				name = "omitted"
			}
			t.Run(syntax.name+"/"+name, func(t *testing.T) {
				run := runVerifyDatabase(t, syntax.dsn(port, period))
				requireCleanFailure(t, run)
				require.Contains(t, run.output, "postgres: ping:")
				require.NotContains(t, run.output, "configure pool")
			})
		}
	}
}

func TestVerifyDatabaseSkipsWithoutDatabaseURL(t *testing.T) {
	originalPassed, originalTotal, originalResults := passed, total, results
	t.Cleanup(func() { passed, total, results = originalPassed, originalTotal, originalResults })
	for name, content := range map[string]*string{
		"no_env_file":        nil,
		"without_variable":   ptr("OTHER_SETTING=value\n"),
		"empty_variable":     ptr("DATABASE_URL=\n"),
		"commented_variable": ptr("# DATABASE_URL=" + fixtureKeywordDSN(unreachablePort, "0s") + "\n"),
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

	verifyDatabase(t.Context(), address.String())

	require.Equal(t, originalTotal, total, "verification reported a failed scenario")
	require.Equal(t, originalPassed, passed)
}
