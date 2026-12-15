package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

type commitFaultGate struct {
	blocked     chan struct{}
	release     chan struct{}
	releaseOnce sync.Once
	watchdog    <-chan struct{}
}

func (g *commitFaultGate) releaseRead() {
	g.releaseOnce.Do(func() { close(g.release) })
}

type commitFaultConn struct {
	net.Conn
	armed atomic.Bool
	gate  *commitFaultGate
}

func (c *commitFaultConn) Read(p []byte) (int, error) {
	if c.armed.CompareAndSwap(true, false) {
		select {
		case c.gate.blocked <- struct{}{}:
		default:
		}
		select {
		case <-c.gate.release:
		case <-c.gate.watchdog:
		}
		_ = c.Close()
		return 0, net.ErrClosed
	}
	return c.Conn.Read(p)
}

func lostCommitDeps(t *testing.T, h *harness, after string) (deps, *appliedStepTracer, *commitFaultGate) {
	t.Helper()
	watchdogCtx, stopWatchdog := context.WithTimeout(context.WithoutCancel(t.Context()), appliedStepTestTimeout)
	t.Cleanup(stopWatchdog)

	gate := &commitFaultGate{
		blocked:  make(chan struct{}, 1),
		release:  make(chan struct{}),
		watchdog: watchdogCtx.Done(),
	}
	tr := newAppliedStepTracer(after, "commit", func(_ context.Context, conn *pgx.Conn) error {
		transport := conn.PgConn().Conn()
		if secure, ok := transport.(*tls.Conn); ok {
			transport = secure.NetConn()
		}
		faultConn, ok := transport.(*commitFaultConn)
		if !ok {
			return fmt.Errorf("unexpected transport %T", transport)
		}
		faultConn.armed.Store(true)
		return nil
	})

	wrapDial := func(cfg *pgxpool.Config) {
		dial := cfg.ConnConfig.DialFunc
		if dial == nil {
			dial = (&net.Dialer{}).DialContext
		}
		cfg.ConnConfig.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
			raw, err := dial(ctx, network, address)
			if err != nil {
				return nil, err
			}
			return &commitFaultConn{Conn: raw, gate: gate}, nil
		}
	}

	traced, err := pgstore.NewClient(t.Context(), h.deps.pg.Pool.Config().ConnString(), pgstore.WithQueryTracer(tr), wrapDial)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, traced.Close(context.Background())) })
	tr.arm()

	d := h.deps
	d.pg = traced
	return d, tr, gate
}

type lostCommitResult struct {
	out string
	err error
}

func startLostCommitRun(ctx context.Context, t *testing.T, d deps, apply options, gate *commitFaultGate) (result <-chan lostCommitResult, waitBlocked func()) {
	t.Helper()
	ch := make(chan lostCommitResult, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		out, err := runTraced(ctx, d, apply)
		ch <- lostCommitResult{out: out, err: err}
	}()
	t.Cleanup(func() {
		gate.releaseRead()
		<-done
	})
	return ch, func() {
		select {
		case <-gate.blocked:
		case <-gate.watchdog:
			t.Fatal("verification did not enter the commit reply read fault")
		}
	}
}

func requireNoDSNLeak(t *testing.T, f *fixture, err error) {
	t.Helper()
	cfg := f.pg.Pool.Config().ConnConfig
	if cfg.Password != "" {
		require.NotContains(t, err.Error(), cfg.Password)
	}
	if cfg.Host != "" {
		require.NotContains(t, err.Error(), cfg.Host)
	}
}

func TestVerifyApplyUnconfirmedCommits(t *testing.T) {
	t.Run("revocation-reply-lost", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		d, tr, gate := lostCommitDeps(t, h, sqlBeginVerification)
		ctx, cancel := context.WithTimeout(t.Context(), appliedStepTestTimeout)
		defer cancel()

		result, waitBlocked := startLostCommitRun(ctx, t, d, apply, gate)
		waitBlocked()
		require.Eventually(t, func() bool {
			row, err := f.pg.Generation(ctx, "g2")
			return err == nil && row != nil && row.State == pgstore.StateStaging &&
				row.CorpusDigest == "" && row.VerifiedAt == nil && string(row.Verification) == "null"
		}, 5*time.Second, 20*time.Millisecond, "PostgreSQL must commit the revocation before the reply is dropped")
		gate.releaseRead()

		res := <-result
		tr.requireInjected(t)
		require.Error(t, res.err)
		require.True(t, strings.HasPrefix(res.err.Error(), `generation "g2": the commit that revokes any earlier approval was not confirmed`), res.err.Error())
		require.ErrorContains(t, res.err, "check target.state in inventory before relying on it")
		require.ErrorIs(t, res.err, pgstore.ErrGenerationCommitUnconfirmed)
		requireNoDSNLeak(t, f, res.err)
		require.Empty(t, res.out)
		requireApprovalCleared(t, f, pgstore.StateStaging)
	})

	t.Run("canceled-before-begin-commit", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		before := approvalEvidence(t, f)
		ctx, cancel := context.WithTimeout(t.Context(), appliedStepTestTimeout)
		defer cancel()
		tr := newAppliedStepTracer(sqlBeginVerification, "commit", injectCancel(cancel))

		out, err := runTraced(ctx, tracedDeps(t, h, tr), apply)
		tr.requireInjected(t)
		requireBareApplyError(t, err, out)
		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, pgstore.ErrGenerationCommitUnconfirmed)
		require.NotContains(t, err.Error(), "may already")
		requireStillApproved(t, f, before)
	})

	t.Run("record-reply-lost", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		d, tr, gate := lostCommitDeps(t, h, sqlRecordVerification)
		ctx, cancel := context.WithTimeout(t.Context(), appliedStepTestTimeout)
		defer cancel()

		result, waitBlocked := startLostCommitRun(ctx, t, d, apply, gate)
		waitBlocked()
		require.Eventually(t, func() bool {
			row, err := f.pg.Generation(ctx, "g2")
			return err == nil && row != nil && row.State == pgstore.StateVerified &&
				row.CorpusDigest != "" && row.VerifiedAt != nil && string(row.Verification) != "null"
		}, 5*time.Second, 20*time.Millisecond, "PostgreSQL must commit the approval before the reply is dropped")
		gate.releaseRead()

		res := <-result
		tr.requireInjected(t)
		require.Error(t, res.err)
		require.True(t, strings.HasPrefix(res.err.Error(), `generation "g2" passed verification and any earlier approval was revoked, but the commit that records the result was not confirmed`), res.err.Error())
		require.ErrorContains(t, res.err, "check target.state in inventory before relying on it")
		require.ErrorIs(t, res.err, pgstore.ErrGenerationCommitUnconfirmed)
		requireNoDSNLeak(t, f, res.err)
		require.Empty(t, res.out)
		approvalEvidence(t, f)
	})

	t.Run("canceled-before-record-commit", func(t *testing.T) {
		h, f, apply := approvedGeneration(t)
		ctx, cancel := context.WithTimeout(t.Context(), appliedStepTestTimeout)
		defer cancel()
		tr := newAppliedStepTracer(sqlRecordVerification, "commit", injectCancel(cancel))

		out, err := runTraced(ctx, tracedDeps(t, h, tr), apply)
		tr.requireInjected(t)
		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, pgstore.ErrGenerationCommitUnconfirmed)
		require.ErrorContains(t, err, `generation "g2" passed verification and any earlier approval was revoked, but the result could not be recorded: `)
		require.NotContains(t, err.Error(), "may already")
		require.Empty(t, out)
		requireApprovalCleared(t, f, pgstore.StateStaging)
	})
}

func TestVerificationUnconfirmedErrors(t *testing.T) {
	t.Parallel()
	cause := fmt.Errorf("%w: %w", pgstore.ErrGenerationCommitUnconfirmed, pgconn.ErrConnClosed)

	revocation := verificationRevocationUnconfirmedError("g2", cause)
	require.ErrorIs(t, revocation, cause)
	require.ErrorIs(t, revocation, pgstore.ErrGenerationCommitUnconfirmed)
	require.ErrorIs(t, revocation, pgconn.ErrConnClosed)
	require.NotErrorIs(t, revocation, errNotVerified)
	require.EqualError(t, revocation, `generation "g2": the commit that revokes any earlier approval was not confirmed, so the approval may already be revoked; check target.state in inventory before relying on it: `+cause.Error())
	for _, secret := range []string{"password", "host=", "user=", "sslmode"} {
		require.NotContains(t, revocation.Error(), secret)
	}

	record := verificationRecordUnconfirmedError("g2", cause)
	require.ErrorIs(t, record, cause)
	require.ErrorIs(t, record, pgstore.ErrGenerationCommitUnconfirmed)
	require.ErrorIs(t, record, pgconn.ErrConnClosed)
	require.NotErrorIs(t, record, errNotVerified)
	require.EqualError(t, record, `generation "g2" passed verification and any earlier approval was revoked, but the commit that records the result was not confirmed, so the result may already be recorded; check target.state in inventory before relying on it: `+cause.Error())
	for _, secret := range []string{"password", "host=", "user=", "sslmode"} {
		require.NotContains(t, record.Error(), secret)
	}

	// Ensure unrelated causes are also preserved.
	plain := errors.New("connection reset")
	require.ErrorIs(t, verificationRevocationUnconfirmedError("g3", plain), plain)
	require.ErrorIs(t, verificationRecordUnconfirmedError("g3", plain), plain)
}
