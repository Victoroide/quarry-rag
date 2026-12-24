package postgres

import (
	"context"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/worker"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// requireWaitingJob checks that no lease is stored and that no attempt counts.
func requireWaitingJob(t *testing.T, c *Client, id string) {
	t.Helper()
	var state string
	var attempts int
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT state,attempts FROM ingest_jobs WHERE document_id=$1`, id).Scan(&state, &attempts))
	require.Equal(t, "pending", state)
	require.Zero(t, attempts)
}

func TestClaimThatEndsAtTheTenantLeavesNoLease(t *testing.T) {
	parallelDatabaseTest(t)
	f := newOwnedFixture(t)
	id := f.acceptOwned(t, f.owner, "", "")
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	trace := &writerFaultTrace{
		match:  func(sql string) bool { return strings.Contains(sql, "grant_catalog_document_tenant") },
		before: func(context.Context, *pgx.Conn) { stop() },
	}
	c := writerFaultClient(t, f.c, trace, nil)
	job, err := c.ClaimJob(ctx, "stopped", time.Minute, 5)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, job)
	requireWaitingJob(t, f.c, id)

	job, err = c.ClaimJob(t.Context(), "replacement", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, 1, job.Attempts)
	require.Equal(t, f.owner.TenantID, job.Tenant)
}

// heldReply sends a commit to the server and holds its answer until the stop, and then until the client gives up, or for
// a moment.
type heldReply struct {
	net.Conn
	commit, held          atomic.Bool
	sent, stopped, gaveUp chan struct{}
	once                  sync.Once
}

func (h *heldReply) Write(p []byte) (int, error) {
	n, err := h.Conn.Write(p)
	if h.commit.CompareAndSwap(true, false) {
		h.held.Store(true)
		close(h.sent)
	}
	return n, err
}

func (h *heldReply) Read(p []byte) (int, error) {
	if h.held.Load() {
		h.once.Do(func() {
			<-h.stopped
			select {
			case <-h.gaveUp:
			case <-time.After(500 * time.Millisecond):
			}
		})
	}
	return h.Conn.Read(p)
}

func (h *heldReply) SetDeadline(deadline time.Time) error {
	err := h.Conn.SetDeadline(deadline)
	if !deadline.IsZero() && h.held.Load() {
		select {
		case h.gaveUp <- struct{}{}:
		default:
		}
	}
	return err
}

func TestStopBetweenTheCommitOfAClaimAndItsAnswer(t *testing.T) {
	parallelDatabaseTest(t)
	owner := jobsDatabase(t)
	id := jobsAccept(t, owner, "stopped")
	sent, stopped, gaveUp := make(chan struct{}), make(chan struct{}), make(chan struct{}, 1)
	trace := &writerFaultTrace{
		match:  func(sql string) bool { return strings.EqualFold(sql, "commit") },
		before: func(_ context.Context, conn *pgx.Conn) { conn.PgConn().Conn().(*heldReply).commit.Store(true) },
	}
	c, err := NewClient(t.Context(), withFixtureOptions(t, owner.Pool.Config().ConnString(), "sslmode=disable"), func(config *pgxpool.Config) {
		config.ConnConfig.Tracer = trace
		dial := config.ConnConfig.DialFunc
		config.ConnConfig.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, dialErr := dial(ctx, network, address)
			if dialErr != nil {
				return nil, dialErr
			}
			return &heldReply{Conn: conn, sent: sent, stopped: stopped, gaveUp: gaveUp}, nil
		}
	})
	require.NoError(t, err)
	t.Cleanup(c.Pool.Close)

	w := worker.New(c, nil, nil, worker.Options{Owner: "stopped", Workers: 1, MaxAttempts: 5, Lease: time.Minute, JobTimeout: time.Minute, PollInterval: time.Minute})
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	w.Start(ctx)
	select {
	case <-sent:
	case <-time.After(30 * time.Second):
		t.Fatal("no claim was committed")
	}
	stop()
	close(stopped)
	w.Shutdown()
	requireWaitingJob(t, owner, string(id))
}
