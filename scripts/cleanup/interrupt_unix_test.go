//go:build unix

package main

import (
	"bytes"
	"log/slog"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
)

// syncBuffer is a log destination that the watch writes to from its own goroutine.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestCtrlCCancelsTheWatchAndSaysWhatHappensNext(t *testing.T) {
	var logs syncBuffer
	testutil.SetDefaultLogger(t, slog.New(slog.NewTextHandler(&logs, nil)))

	interrupt, release := watchInterrupt()
	defer release()
	require.NoError(t, interrupt.Err())
	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGINT))
	select {
	case <-interrupt.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Ctrl-C did not reach the run")
	}
	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), "the present document is finished")
	}, 5*time.Second, 10*time.Millisecond)
}

func TestReleasingTheWatchSaysNothing(t *testing.T) {
	var logs syncBuffer
	testutil.SetDefaultLogger(t, slog.New(slog.NewTextHandler(&logs, nil)))

	_, release := watchInterrupt()
	release()
	time.Sleep(50 * time.Millisecond)
	require.Empty(t, logs.String())
}
