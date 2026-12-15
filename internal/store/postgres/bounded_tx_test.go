package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

type boundedTxContextKey struct{}

type fakeBoundedTx struct {
	pgx.Tx
	commitErr   error
	rollbackErr error

	commitCalls       int
	commitCtxErr      error
	rollbackCalls     int
	rollbackCtxErr    error
	rollbackHasBound  bool
	rollbackDeadline  time.Time
	rollbackStartedAt time.Time
	rollbackValue     any
}

func (f *fakeBoundedTx) Commit(ctx context.Context) error {
	f.commitCalls++
	f.commitCtxErr = ctx.Err()
	return f.commitErr
}

func (f *fakeBoundedTx) Rollback(ctx context.Context) error {
	f.rollbackCalls++
	f.rollbackStartedAt = time.Now()
	f.rollbackCtxErr = ctx.Err()
	f.rollbackDeadline, f.rollbackHasBound = ctx.Deadline()
	f.rollbackValue = ctx.Value(boundedTxContextKey{})
	return f.rollbackErr
}

func requireBoundedFakeRollback(t *testing.T, tx *fakeBoundedTx, wantValue string) {
	t.Helper()
	require.Equal(t, 1, tx.rollbackCalls)
	require.NoError(t, tx.rollbackCtxErr)
	require.True(t, tx.rollbackHasBound)
	remaining := tx.rollbackDeadline.Sub(tx.rollbackStartedAt)
	require.Positive(t, remaining)
	require.LessOrEqual(t, remaining, 5*time.Second)
	require.Equal(t, wantValue, tx.rollbackValue)
}

func TestWithBoundedTx(t *testing.T) {
	t.Run("begin error", func(t *testing.T) {
		errBegin := errors.New("begin failed")
		wantOpts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
		var gotOpts pgx.TxOptions
		fnCalled := false

		err := withBoundedTx(t.Context(), func(_ context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
			gotOpts = opts
			return nil, errBegin
		}, wantOpts, func(pgx.Tx) error {
			fnCalled = true
			return nil
		})
		require.ErrorIs(t, err, errBegin)
		require.Equal(t, wantOpts, gotOpts)
		require.False(t, fnCalled)
	})

	t.Run("fn error with canceled caller", func(t *testing.T) {
		errFn := errors.New("statement failed")
		tx := &fakeBoundedTx{}
		ctx, cancel := context.WithCancel(context.WithValue(t.Context(), boundedTxContextKey{}, "fn-error"))
		defer cancel()

		err := withBoundedTx(ctx, func(context.Context, pgx.TxOptions) (pgx.Tx, error) {
			return tx, nil
		}, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(pgx.Tx) error {
			cancel()
			return errFn
		})
		require.ErrorIs(t, err, errFn)
		require.Zero(t, tx.commitCalls)
		requireBoundedFakeRollback(t, tx, "fn-error")
	})

	t.Run("fn error with expired caller deadline", func(t *testing.T) {
		errFn := errors.New("deadline exceeded")
		tx := &fakeBoundedTx{}
		ctx, cancel := context.WithDeadline(context.WithValue(t.Context(), boundedTxContextKey{}, "expired"), time.Now().Add(-time.Second))
		defer cancel()

		err := withBoundedTx(ctx, func(context.Context, pgx.TxOptions) (pgx.Tx, error) {
			return tx, nil
		}, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(pgx.Tx) error {
			return errFn
		})
		require.ErrorIs(t, err, errFn)
		require.Zero(t, tx.commitCalls)
		requireBoundedFakeRollback(t, tx, "expired")
	})

	t.Run("fn panic propagates after bounded rollback", func(t *testing.T) {
		tx := &fakeBoundedTx{}
		ctx, cancel := context.WithCancel(context.WithValue(t.Context(), boundedTxContextKey{}, "panic"))
		defer cancel()

		require.PanicsWithValue(t, "tx panic", func() {
			_ = withBoundedTx(ctx, func(context.Context, pgx.TxOptions) (pgx.Tx, error) {
				return tx, nil
			}, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(pgx.Tx) error {
				cancel()
				panic("tx panic")
			})
		})
		require.Zero(t, tx.commitCalls)
		requireBoundedFakeRollback(t, tx, "panic")
	})

	t.Run("commit error rolls back on bounded context", func(t *testing.T) {
		errCommit := errors.New("commit failed")
		tx := &fakeBoundedTx{commitErr: errCommit}
		ctx, cancel := context.WithCancel(context.WithValue(t.Context(), boundedTxContextKey{}, "commit-error"))
		defer cancel()

		err := withBoundedTx(ctx, func(context.Context, pgx.TxOptions) (pgx.Tx, error) {
			return tx, nil
		}, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(pgx.Tx) error {
			cancel()
			return nil
		})
		require.ErrorIs(t, err, errCommit)
		require.Equal(t, 1, tx.commitCalls)
		require.ErrorIs(t, tx.commitCtxErr, context.Canceled)
		requireBoundedFakeRollback(t, tx, "commit-error")
	})

	t.Run("commit succeeds and ignores ErrTxClosed rollback", func(t *testing.T) {
		tx := &fakeBoundedTx{rollbackErr: pgx.ErrTxClosed}
		ctx := context.WithValue(t.Context(), boundedTxContextKey{}, "commit-ok")

		err := withBoundedTx(ctx, func(context.Context, pgx.TxOptions) (pgx.Tx, error) {
			return tx, nil
		}, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(pgx.Tx) error {
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, 1, tx.commitCalls)
		require.NoError(t, tx.commitCtxErr)
		requireBoundedFakeRollback(t, tx, "commit-ok")
	})
}
