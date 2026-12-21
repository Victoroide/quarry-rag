//go:build unix

package postgres

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

type expiringContext struct {
	context.Context
}

func (c expiringContext) Err() error {
	if c.Context.Err() != nil {
		return context.DeadlineExceeded
	}
	return nil
}

func TestExpiringContext(t *testing.T) {
	base, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx := expiringContext{Context: base}

	require.NoError(t, ctx.Err())
	cancel()
	select {
	case <-ctx.Done():
	default:
		t.Fatal("Done remained open after cancellation")
	}
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
}
