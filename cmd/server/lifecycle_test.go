package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api/handler"
	"github.com/Victoroide/quarry-rag/internal/config"
	s3store "github.com/Victoroide/quarry-rag/internal/store/s3"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestMainLogsFatalErrorsAsSingleErrorJSONLine(t *testing.T) {
	const child = "QUARRY_TEST_FATAL_JSON_CHILD"
	if os.Getenv(child) == "1" {
		startWithoutArguments()
		return
	}

	unreachable := (&url.URL{
		Scheme:   "postgres",
		Host:     "127.0.0.1:1",
		Path:     "/startup",
		RawQuery: "sslmode=disable&connect_timeout=2",
	}).String()

	cases := []struct {
		name       string
		env        map[string]string
		wantSubstr string
	}{
		{
			name: "service configuration error",
			env: map[string]string{
				"AUTHZ_MODE":  "service",
				"SERVER_PORT": "0",
			},
			wantSubstr: "SERVER_PORT",
		},
		{
			name: "grants configuration error",
			env: map[string]string{
				"AUTHZ_MODE":           "grants",
				"INGEST_CONTENT_DEDUP": "collection",
			},
			wantSubstr: "INGEST_CONTENT_DEDUP",
		},
		{
			name: "service postgres error at default log level",
			env: map[string]string{
				"AUTHZ_MODE":   "service",
				"DATABASE_URL": unreachable,
				"LOG_LEVEL":    "info",
			},
			wantSubstr: "startup: postgres:",
		},
		{
			name: "service postgres error at error log level",
			env: map[string]string{
				"AUTHZ_MODE":   "service",
				"DATABASE_URL": unreachable,
				"LOG_LEVEL":    "error",
			},
			wantSubstr: "startup: postgres:",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			configureFatalStartupTest(t)
			t.Setenv("SERVICE_TOKEN", "0123456789abcdef0123456789abcdef")
			for key, value := range tc.env {
				t.Setenv(key, value)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := testBinaryCommand(ctx, t, "TestMainLogsFatalErrorsAsSingleErrorJSONLine")
			cmd.Env = append(os.Environ(), child+"=1")
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			var exit *exec.ExitError
			require.ErrorAs(t, cmd.Run(), &exit)
			require.Equal(t, 1, exit.ExitCode(), stderr.String())

			lines := nonEmptyLines(stderr.String())
			require.NotEmpty(t, lines, "expected at least one JSON log line on stderr")
			var fatalRecords []struct {
				Level string `json:"level"`
				Msg   string `json:"msg"`
			}
			for _, line := range lines {
				var rec struct {
					Level string `json:"level"`
					Msg   string `json:"msg"`
				}
				require.NoError(t, json.Unmarshal([]byte(line), &rec), "stderr line must be valid JSON: %q", line)
				if strings.HasPrefix(rec.Msg, "server error: ") {
					fatalRecords = append(fatalRecords, rec)
				}
			}
			require.Len(t, fatalRecords, 1, "expected exactly one fatal JSON line, stderr=%s", stderr.String())
			require.Equal(t, "ERROR", fatalRecords[0].Level, "stderr=%s", stderr.String())
			require.Contains(t, fatalRecords[0].Msg, tc.wantSubstr)
		})
	}
}

func TestServeLogsShutdownSignal(t *testing.T) {
	var buf bytes.Buffer
	testutil.SetDefaultLogger(t, slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: handler.LivenessHandler()}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, srv, listener, handler.NewProbes(nil, nil, nil, time.Minute), 0)
	}()
	cancel()
	require.NoError(t, <-done)

	lines := nonEmptyLines(buf.String())
	require.NotEmpty(t, lines, "expected a shutdown log line")
	var foundSignal bool
	for _, line := range lines {
		var rec struct {
			Level string `json:"level"`
			Msg   string `json:"msg"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &rec), "log line must be JSON: %q", line)
		if strings.Contains(strings.ToLower(rec.Msg), "shutdown") {
			foundSignal = true
		}
	}
	require.True(t, foundSignal, "expected shutdown signal log line, got: %s", buf.String())
}

func TestOpenFileStoreStartupDecisions(t *testing.T) {
	isolateAWS := func(t *testing.T) {
		t.Helper()
		dir := t.TempDir()
		for _, key := range []string{
			"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN",
			"AWS_PROFILE", "AWS_DEFAULT_PROFILE", "AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_S3",
		} {
			t.Setenv(key, "")
		}
		t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
		t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
		t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	}

	t.Run("unconfigured bucket warns and returns nil", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
		client, err := openFileStore(t.Context(), logger, &config.Config{})
		require.NoError(t, err)
		require.Nil(t, client)
		require.Contains(t, buf.String(), "S3_BUCKET is not set")
	})

	t.Run("broken AWS profile stops startup", func(t *testing.T) {
		isolateAWS(t)
		t.Setenv("AWS_PROFILE", "missing-profile-unit")
		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
		client, err := openFileStore(t.Context(), logger, &config.Config{
			S3Bucket:       "configured-bucket",
			AWSRegion:      "us-east-1",
			AWSMaxAttempts: 1,
		})
		require.Error(t, err)
		require.Nil(t, client)
		require.Contains(t, err.Error(), "missing-profile-unit")
	})

	for _, status := range []int{http.StatusNotFound, http.StatusForbidden} {
		t.Run("bucket "+http.StatusText(status)+" stops startup", func(t *testing.T) {
			isolateAWS(t)
			s3Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
			}))
			defer s3Server.Close()
			t.Setenv("AWS_ENDPOINT_URL_S3", s3Server.URL)
			var buf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
			client, err := openFileStore(t.Context(), logger, &config.Config{
				S3Bucket:       "configured-bucket",
				AWSRegion:      "us-east-1",
				AWSAccessKeyID: "synthetic-access",
				AWSSecretKey:   "synthetic-secret",
				AWSMaxAttempts: 1,
			})
			require.ErrorIs(t, err, s3store.ErrBucketUnavailable)
			require.Nil(t, client)
		})
	}

	t.Run("transient bucket error warns and keeps client", func(t *testing.T) {
		isolateAWS(t)
		s3Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer s3Server.Close()
		t.Setenv("AWS_ENDPOINT_URL_S3", s3Server.URL)
		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
		client, err := openFileStore(t.Context(), logger, &config.Config{
			S3Bucket:       "configured-bucket",
			AWSRegion:      "us-east-1",
			AWSAccessKeyID: "synthetic-access",
			AWSSecretKey:   "synthetic-secret",
			AWSMaxAttempts: 1,
		})
		require.NoError(t, err)
		require.NotNil(t, client)
		require.Contains(t, buf.String(), "S3 bucket verification failed")
	})

	t.Run("reachable bucket succeeds without warning", func(t *testing.T) {
		isolateAWS(t)
		s3Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer s3Server.Close()
		t.Setenv("AWS_ENDPOINT_URL_S3", s3Server.URL)
		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
		client, err := openFileStore(t.Context(), logger, &config.Config{
			S3Bucket:       "configured-bucket",
			AWSRegion:      "us-east-1",
			AWSAccessKeyID: "synthetic-access",
			AWSSecretKey:   "synthetic-secret",
			AWSMaxAttempts: 1,
		})
		require.NoError(t, err)
		require.NotNil(t, client)
		require.Empty(t, buf.String())
	})
}

func nonEmptyLines(s string) []string {
	var out []string
	for line := range strings.SplitSeq(s, "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}
