package worker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// refusedDial is the error of a connection to a port that nothing listens at.
func refusedDial(t *testing.T) error {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	_, err = (&net.Dialer{}).DialContext(t.Context(), "tcp", address)
	require.Error(t, err)
	return err
}

func claimLogLines(logs *telemetryLogBuffer, message string) []string {
	var lines []string
	for line := range strings.SplitSeq(logs.String(), "\n") {
		if strings.Contains(line, `"msg":"`+message+`"`) {
			lines = append(lines, line)
		}
	}
	return lines
}

func TestClaimLogWritesOneLinePerIntervalWhileTheDatabaseIsAway(t *testing.T) {
	logs := captureTelemetryLogs(t)
	now := time.Unix(1_000, 0)
	log := &claimLog{now: func() time.Time { return now }}
	away := fmt.Errorf("postgres: connect: %w", refusedDial(t))
	ctx := t.Context()

	log.failed(ctx, away)
	for range 5 {
		log.failed(ctx, away)
	}
	require.Len(t, claimLogLines(logs, "claim ingestion job"), 1, "only the first failure of an outage is written at once")

	now = now.Add(claimFailureLogInterval - time.Second)
	log.failed(ctx, away)
	require.Len(t, claimLogLines(logs, "claim ingestion job"), 1)

	now = now.Add(time.Second)
	log.failed(ctx, away)
	lines := claimLogLines(logs, "claim ingestion job")
	require.Len(t, lines, 2)
	require.Contains(t, lines[0], `"suppressed":0`)
	require.Contains(t, lines[1], `"suppressed":6`)

	log.worked(ctx)
	log.worked(ctx)
	recovered := claimLogLines(logs, "claim ingestion job works again")
	require.Len(t, recovered, 1, "one line when the claim works again")
	require.Contains(t, recovered[0], `"suppressed":0`)

	now = now.Add(claimFailureLogInterval)
	log.failed(ctx, away)
	require.Len(t, claimLogLines(logs, "claim ingestion job"), 3, "a new outage writes its first failure at once")
}

func TestClaimLogKeepsItsIntervalWhenClaimsFailAndWorkInTurn(t *testing.T) {
	logs := captureTelemetryLogs(t)
	now := time.Unix(1_000, 0)
	log := &claimLog{now: func() time.Time { return now }}
	for range 60 {
		for range 5 {
			log.failed(t.Context(), domain.ErrStoreUnreachable)
			log.worked(t.Context())
		}
		now = now.Add(time.Second)
	}
	lines := claimLogLines(logs, "claim ingestion job")
	require.Len(t, lines, 6, "one line for each interval of a minute")
	require.Contains(t, lines[5], `"suppressed":49`)
	require.Len(t, claimLogLines(logs, "claim ingestion job works again"), 6)
}

func TestClaimLogReportsSuppressedFailuresWhenTheDatabaseReturns(t *testing.T) {
	logs := captureTelemetryLogs(t)
	log := &claimLog{now: func() time.Time { return time.Unix(1_000, 0) }}
	away := fmt.Errorf("claim: %w", domain.ErrStoreUnreachable)
	for range 4 {
		log.failed(t.Context(), away)
	}
	log.worked(t.Context())
	recovered := claimLogLines(logs, "claim ingestion job works again")
	require.Len(t, recovered, 1)
	require.Contains(t, recovered[0], `"suppressed":3`)
}

func TestClaimLogDoesNotHideOtherErrors(t *testing.T) {
	logs := captureTelemetryLogs(t)
	log := &claimLog{now: func() time.Time { return time.Unix(1_000, 0) }}
	ctx := context.Background()
	log.failed(ctx, fmt.Errorf("outage: %w", refusedDial(t)))
	others := []error{
		errors.New("claim failed"),
		&pgconn.PgError{Code: "42P01", Message: "relation missing"},
		&pgconn.PgError{Code: "42P01", Message: "relation missing"},
		context.Canceled,
	}
	for _, err := range others {
		log.failed(ctx, err)
	}
	require.Len(t, claimLogLines(logs, "claim ingestion job"), 1+len(others), "each other error is written, also during an outage")
}

// claimFailureStore fails every claim with err until it is cleared.
type claimFailureStore struct {
	*leaseTestStore
	err    atomic.Pointer[error]
	claims atomic.Int64
}

func (s *claimFailureStore) ClaimJob(context.Context, string, time.Duration, int) (*domain.Job, error) {
	s.claims.Add(1)
	if err := s.err.Load(); err != nil {
		return nil, *err
	}
	return nil, nil
}

func TestWorkersShareTheClaimLog(t *testing.T) {
	logs := captureTelemetryLogs(t)
	store := &claimFailureStore{leaseTestStore: leaseStore(0)}
	failure := fmt.Errorf("postgres: connect: %w", refusedDial(t))
	store.err.Store(&failure)
	w := New(store, nil, nil, Options{Workers: 3, PollInterval: 5 * time.Millisecond})
	w.Start(t.Context())
	t.Cleanup(w.Shutdown)

	require.Eventually(t, func() bool { return store.claims.Load() >= 30 }, 10*time.Second, 5*time.Millisecond)
	require.Len(t, claimLogLines(logs, "claim ingestion job"), 1, "three workers write one line for the server")

	store.err.Store(nil)
	require.Eventually(t, func() bool { return len(claimLogLines(logs, "claim ingestion job works again")) == 1 }, 10*time.Second, 5*time.Millisecond)
	w.Shutdown()
	require.Len(t, claimLogLines(logs, "claim ingestion job works again"), 1)
}
