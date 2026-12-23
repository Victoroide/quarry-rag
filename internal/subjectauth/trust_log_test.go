package subjectauth

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/credential"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
)

// trustLog collects the log lines of concurrent trust checks.
type trustLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *trustLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// take returns the lines since the last call, without their time.
func (l *trustLog) take(t *testing.T) []map[string]any {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	lines := []map[string]any{}
	for dec := json.NewDecoder(&l.buf); dec.More(); {
		var line map[string]any
		require.NoError(t, dec.Decode(&line))
		delete(line, "time")
		lines = append(lines, line)
	}
	l.buf.Reset()
	return lines
}

func captureTrustLog(t *testing.T) *trustLog {
	t.Helper()
	log := &trustLog{}
	testutil.SetDefaultLogger(t, slog.New(slog.NewJSONHandler(log, nil)))
	return log
}

func refusedLine(path, check string) map[string]any {
	return map[string]any{"level": "ERROR", "msg": "trust file refused", "path": path, "check": check}
}

func acceptedLine(path string) map[string]any {
	return map[string]any{"level": "INFO", "msg": "trust file accepted again", "path": path}
}

func TestTrustLogNamesFailedCheck(t *testing.T) {
	verifier, key, path := newFixtureVerifier(t)
	jwk := jose.JSONWebKey{Key: key.Public(), KeyID: "first"}
	valid := trustFixture(t, fixtureTime.Add(24*time.Hour), jwk)
	replaceTrust(t, path, valid)
	now := fixtureTime
	verifier.now = func() time.Time { return now }
	log := captureTrustLog(t)
	require.NoError(t, verifier.ValidateTrust())
	require.Empty(t, log.take(t), "the first load changes nothing for the operator")

	expired := refusedLine(path, "expired")
	expired["expires_at"] = "2026-11-25T15:59:00Z"
	for _, tc := range []struct {
		name    string
		want    map[string]any
		prepare func()
	}{
		{"missing", refusedLine(path, "file_missing"), func() { require.NoError(t, os.Remove(path)) }},
		{"directory", refusedLine(path, "file_type"), func() {
			require.NoError(t, os.Remove(path))
			require.NoError(t, os.Mkdir(path, 0o700))
		}},
		{"too large", refusedLine(path, "file_size"), func() { replaceTrust(t, path, make([]byte, maxTrustBytes+1)) }},
		{"not JSON", refusedLine(path, "format"), func() { replaceTrust(t, path, []byte(`{"keys":`)) }},
		{"no expiry", refusedLine(path, "expires_at"), func() { replaceTrust(t, path, []byte(`{"keys":[]}`)) }},
		{"duplicate key", refusedLine(path, "keys"), func() { replaceTrust(t, path, trustFixture(t, fixtureTime.Add(24*time.Hour), jwk, jwk)) }},
		{"expired", expired, func() { replaceTrust(t, path, trustFixture(t, fixtureTime.Add(-time.Minute), jwk)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now = now.Add(time.Minute)
			tc.prepare()
			for range 3 {
				require.ErrorIs(t, verifier.ValidateTrust(), ErrAuthorityUnavailable)
			}
			require.Equal(t, []map[string]any{tc.want}, log.take(t))

			now = now.Add(time.Minute)
			require.NoError(t, os.RemoveAll(path))
			replaceTrust(t, path, valid)
			for range 3 {
				require.NoError(t, verifier.ValidateTrust())
			}
			require.Equal(t, []map[string]any{acceptedLine(path)}, log.take(t))
		})
	}

	t.Run("unchanged file expires", func(t *testing.T) {
		now = fixtureTime.Add(24 * time.Hour)
		require.ErrorIs(t, verifier.ValidateTrust(), ErrAuthorityUnavailable)
		want := refusedLine(path, "expired")
		want["expires_at"] = "2026-11-26T16:00:00Z"
		require.Equal(t, []map[string]any{want}, log.take(t))

		now = now.Add(time.Minute)
		replaceTrust(t, path, trustFixture(t, now.Add(time.Hour), jwk))
		require.NoError(t, verifier.ValidateTrust())
		require.Equal(t, []map[string]any{acceptedLine(path)}, log.take(t), "the check that loads a new file reports it")
	})
}

func TestTrustLogIsLimited(t *testing.T) {
	verifier, _, path := newFixtureVerifier(t)
	valid, err := credential.ReadFile(path, maxTrustBytes, 0o022)
	require.NoError(t, err)
	now := fixtureTime
	verifier.now = func() time.Time { return now }
	log := captureTrustLog(t)
	require.NoError(t, verifier.ValidateTrust())

	var lines []map[string]any
	const seconds = 300
	for second := range seconds {
		now = fixtureTime.Add(time.Duration(second) * time.Second)
		if second%2 == 0 {
			require.NoError(t, os.Remove(path))
		} else {
			replaceTrust(t, path, valid)
		}
		var checks sync.WaitGroup
		for range 8 {
			checks.Go(func() { _ = verifier.ValidateTrust() })
		}
		checks.Wait()
		lines = append(lines, log.take(t)...)
	}
	require.NotEmpty(t, lines)
	require.LessOrEqual(t, len(lines), seconds/60)
}

// TestTrustLogReportsLastingChangeLater covers a change that comes too soon after
// a line: the first check after the minute reports it.
func TestTrustLogReportsLastingChangeLater(t *testing.T) {
	verifier, _, path := newFixtureVerifier(t)
	valid, err := credential.ReadFile(path, maxTrustBytes, 0o022)
	require.NoError(t, err)
	now := fixtureTime
	verifier.now = func() time.Time { return now }
	log := captureTrustLog(t)
	require.NoError(t, verifier.ValidateTrust())
	require.NoError(t, os.Remove(path))
	require.ErrorIs(t, verifier.ValidateTrust(), ErrAuthorityUnavailable)
	require.Equal(t, []map[string]any{refusedLine(path, "file_missing")}, log.take(t))

	// Another cause replaces the first one, so the operator is not left with the
	// name of a check that the file passes by now.
	replaceTrust(t, path, []byte(`{"keys":`))
	now = now.Add(59 * time.Second)
	require.ErrorIs(t, verifier.ValidateTrust(), ErrAuthorityUnavailable)
	require.Empty(t, log.take(t))
	now = now.Add(time.Second)
	require.ErrorIs(t, verifier.ValidateTrust(), ErrAuthorityUnavailable)
	require.Equal(t, []map[string]any{refusedLine(path, "format")}, log.take(t))

	replaceTrust(t, path, valid)
	now = now.Add(59 * time.Second)
	require.NoError(t, verifier.ValidateTrust())
	require.Empty(t, log.take(t))
	now = now.Add(time.Second)
	require.NoError(t, verifier.ValidateTrust())
	require.Equal(t, []map[string]any{acceptedLine(path)}, log.take(t))
}

func TestTrustLogStartsAfterFirstGoodLoad(t *testing.T) {
	verifier, _, path := newFixtureVerifier(t)
	valid, err := credential.ReadFile(path, maxTrustBytes, 0o022)
	require.NoError(t, err)
	log := captureTrustLog(t)
	require.NoError(t, os.Remove(path))
	require.ErrorIs(t, verifier.ValidateTrust(), ErrAuthorityUnavailable)
	replaceTrust(t, path, valid)
	require.NoError(t, verifier.ValidateTrust())
	require.Empty(t, log.take(t), "a failed start has its own message")
}

func TestTrustLogNamesMissingAuditRecord(t *testing.T) {
	verifier, key, path := newFixtureVerifier(t)
	var auditErr error
	verifier.trust.observer = func(TrustEvent) error { return auditErr }
	log := captureTrustLog(t)
	require.NoError(t, verifier.ValidateTrust())
	auditErr = errors.New("connection text that must stay out of the log")
	replaceTrust(t, path, trustFixture(t, fixtureTime.Add(2*time.Hour), jose.JSONWebKey{Key: key.Public(), KeyID: "second"}))
	require.ErrorIs(t, verifier.ValidateTrust(), ErrAuthorityUnavailable)
	require.Equal(t, []map[string]any{refusedLine(path, "audit_record")}, log.take(t))
}
