package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

type countingBeginner struct {
	calls   int
	options pgx.TxOptions
	err     error
}

func (b *countingBeginner) BeginTx(_ context.Context, options pgx.TxOptions) (pgx.Tx, error) {
	b.calls++
	b.options = options
	return nil, b.err
}

func TestBeginSessionReturnsDoneContextFirst(t *testing.T) {
	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		session := &countingBeginner{}
		tx, err := beginSession(ctx, session, pgx.TxOptions{})
		require.Nil(t, tx)
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, session.calls)
	})

	t.Run("deadline exceeded", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		session := &countingBeginner{}
		tx, err := beginSession(ctx, session, pgx.TxOptions{})
		require.Nil(t, tx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Zero(t, session.calls)
	})

	t.Run("live context passes the options through", func(t *testing.T) {
		session := &countingBeginner{}
		want := pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly}
		_, err := beginSession(t.Context(), session, want)
		require.NoError(t, err)
		require.Equal(t, 1, session.calls)
		require.Equal(t, want.IsoLevel, session.options.IsoLevel)
		require.Equal(t, want.AccessMode, session.options.AccessMode)
	})

	t.Run("live context returns the begin error unchanged", func(t *testing.T) {
		sentinel := errors.New("begin refused")
		session := &countingBeginner{err: sentinel}
		_, err := beginSession(t.Context(), session, pgx.TxOptions{})
		require.Same(t, sentinel, err)
		require.Equal(t, 1, session.calls)
	})
}

func canceledContext(parent context.Context) context.Context {
	ctx, cancel := context.WithCancel(parent)
	cancel()
	return ctx
}

func generationLedgerRows(ctx context.Context, t *testing.T, c *Client, generation string) int {
	t.Helper()
	var rows int
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT count(*) FROM vector_generation_documents WHERE generation=$1`, generation).Scan(&rows))
	return rows
}

func requireFenceLockFree(ctx context.Context, t *testing.T, observer *Client, name string) {
	t.Helper()
	tx, err := observer.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var free bool
	require.NoError(t, tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1, hashtext($2))`, reindexLockNamespace, name).Scan(&free))
	require.True(t, free)
}

func TestGenerationFenceKeepsSessionOnCanceledCall(t *testing.T) {
	const name = "sb_fence"
	digest := "digest"
	report := json.RawMessage(`{}`)
	fenceCalls := []struct {
		name string
		call func(context.Context, *GenerationFence) error
	}{
		{name: "BeginVerification", call: func(ctx context.Context, f *GenerationFence) error {
			_, err := f.BeginVerification(ctx)
			return err
		}},
		{name: "RecordVerification", call: func(ctx context.Context, f *GenerationFence) error {
			return f.RecordVerification(ctx, time.Now(), digest, report)
		}},
		{name: "Activate", call: func(ctx context.Context, f *GenerationFence) error {
			return f.Activate(ctx, digest, 0)
		}},
	}
	ledgerCalls := []struct {
		name string
		call func(context.Context, GenerationLedger) error
	}{
		{name: "BeginGenerationDocument", call: func(ctx context.Context, l GenerationLedger) error {
			_, err := l.BeginGenerationDocument(ctx, name, uuid.NewString(), []string{"a"})
			return err
		}},
		{name: "CompleteGenerationDocument", call: func(ctx context.Context, l GenerationLedger) error {
			return l.CompleteGenerationDocument(ctx, name, uuid.NewString(), "rev", uuid.NewString(), []string{"a"}, 0, 0)
		}},
		{name: "ForgetGenerationDocument", call: func(ctx context.Context, l GenerationLedger) error {
			return l.ForgetGenerationDocument(ctx, name, uuid.NewString())
		}},
	}

	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	ctx := t.Context()
	_, err := c.RegisterGeneration(ctx, stagingGeneration(name))
	require.NoError(t, err)
	require.NoError(t, c.FreezeWriters(ctx, name))
	fence, err := c.FenceGeneration(ctx, name)
	require.NoError(t, err)
	t.Cleanup(func() { fence.Close(context.WithoutCancel(ctx)) })
	conn := fence.conn
	pid := conn.PgConn().PID()

	for _, tc := range fenceCalls {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorIs(t, tc.call(canceledContext(ctx), fence), context.Canceled)
			require.Same(t, conn, fence.conn)
			require.False(t, conn.IsClosed())
			require.Equal(t, pid, conn.PgConn().PID())
		})
	}

	ledger := fence.Ledger()
	rows := generationLedgerRows(ctx, t, c, name)
	for _, tc := range ledgerCalls {
		t.Run("ledger "+tc.name, func(t *testing.T) {
			require.ErrorIs(t, tc.call(canceledContext(ctx), ledger), context.Canceled)
			require.False(t, conn.IsClosed())
			require.Equal(t, rows, generationLedgerRows(ctx, t, c, name))
		})
	}

	t.Run("the session serves a later call", func(t *testing.T) {
		frozenAt, err := fence.BeginVerification(ctx)
		require.NoError(t, err)
		require.False(t, frozenAt.IsZero())
		require.False(t, conn.IsClosed())
	})

	t.Run("close releases the lock before returning", func(t *testing.T) {
		fence.Close(ctx)
		requireFenceLockFree(ctx, t, c, name)
	})
}

func TestPoolLedgerKeepsPoolOnCanceledCall(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	ctx := t.Context()
	const name = "sb_pool"
	_, err := c.RegisterGeneration(ctx, stagingGeneration(name))
	require.NoError(t, err)
	rows := generationLedgerRows(ctx, t, c, name)
	total := c.Pool.Stat().TotalConns()

	_, err = c.BeginGenerationDocument(canceledContext(ctx), name, uuid.NewString(), []string{"a"})
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, c.CompleteGenerationDocument(canceledContext(ctx), name, uuid.NewString(), "rev", uuid.NewString(), []string{"a"}, 0, 0), context.Canceled)
	require.ErrorIs(t, c.ForgetGenerationDocument(canceledContext(ctx), name, uuid.NewString()), context.Canceled)

	require.Zero(t, c.Pool.Stat().AcquiredConns())
	require.GreaterOrEqual(t, c.Pool.Stat().TotalConns(), total)
	require.Equal(t, rows, generationLedgerRows(ctx, t, c, name))
	_, err = c.BeginGenerationDocument(ctx, name, uuid.NewString(), []string{"a"})
	require.NoError(t, err)
}

func TestOrdinaryRemovalKeepsSessionOnCanceledBegin(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	ctx := t.Context()
	id := fixtureShapedID()

	var began error
	err := c.WithOrdinaryRemoval(ctx, id, func(removeCtx context.Context) error {
		cancelable, cancel := context.WithCancel(removeCtx)
		cancel()
		began = c.CheckLiveVectorRemoval(cancelable, &domain.Document{ID: id, Incarnation: string(id)})
		removal, ok := removeCtx.Value(removalKey{}).(removalConnection)
		require.True(t, ok)
		require.False(t, removal.conn.Conn().IsClosed())
		return nil
	})
	require.NoError(t, err)
	require.ErrorIs(t, began, context.Canceled)
	require.Zero(t, c.Pool.Stat().AcquiredConns())

	tx, err := c.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var free bool
	require.NoError(t, tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(`+fixtureDocumentLockKey+`)`, string(id)).Scan(&free))
	require.True(t, free, "the fixture lock is released before the call returns")
}
