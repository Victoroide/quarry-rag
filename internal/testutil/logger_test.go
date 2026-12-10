package testutil_test

import (
	"bytes"
	"log"
	"log/slog"
	"testing"
	"testing/synctest"

	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestSetDefaultLoggerRestoresLogOutput(t *testing.T) {
	origLogger, origWriter, origFlags := slog.Default(), log.Writer(), log.Flags()

	t.Run("restores original default values", func(t *testing.T) {
		var swapped bytes.Buffer
		t.Run("swap", func(t *testing.T) {
			testutil.SetDefaultLogger(t, slog.New(slog.NewTextHandler(&swapped, nil)))
			slog.Info("inside-slog")
			log.Print("inside-log")
			require.Equal(t, 0, log.Flags())
		})

		require.Same(t, origLogger, slog.Default())
		require.Equal(t, origWriter, log.Writer())
		require.Equal(t, origFlags, log.Flags())
		require.Contains(t, swapped.String(), "inside-slog")
		require.Contains(t, swapped.String(), "inside-log")
	})

	t.Run("routes subsequent logs back to the original writer", func(t *testing.T) {
		testutil.RestoreDefaultLogger(t)
		var original bytes.Buffer
		const customFlags = log.LstdFlags | log.Lmicroseconds
		log.SetOutput(&original)
		log.SetFlags(customFlags)

		beforeLogger, beforeWriter, beforeFlags := slog.Default(), log.Writer(), log.Flags()
		var swapped bytes.Buffer
		t.Run("swap", func(t *testing.T) {
			testutil.SetDefaultLogger(t, slog.New(slog.NewTextHandler(&swapped, nil)))
			slog.Info("swapped-slog")
			log.Print("swapped-log")
		})

		require.Same(t, beforeLogger, slog.Default())
		require.Equal(t, beforeWriter, log.Writer())
		require.Equal(t, beforeFlags, log.Flags())
		require.Empty(t, original.String())
		require.Contains(t, swapped.String(), "swapped-slog")
		require.Contains(t, swapped.String(), "swapped-log")

		swapped.Reset()
		slog.Error("after-restore-slog")
		log.Print("after-restore-log")
		require.Empty(t, swapped.String())
		require.Contains(t, original.String(), "after-restore-slog")
		require.Contains(t, original.String(), "after-restore-log")
	})

	require.Same(t, origLogger, slog.Default())
	require.Equal(t, origWriter, log.Writer())
	require.Equal(t, origFlags, log.Flags())
}

func TestSetDefaultLoggerRestoresNestedSwaps(t *testing.T) {
	testutil.RestoreDefaultLogger(t)
	var original bytes.Buffer
	const customFlags = log.LstdFlags | log.LUTC
	log.SetOutput(&original)
	log.SetFlags(customFlags)

	origLogger, origWriter, origFlags := slog.Default(), log.Writer(), log.Flags()
	var outerBuf, innerBuf bytes.Buffer

	t.Run("outer", func(t *testing.T) {
		outerLogger := slog.New(slog.NewTextHandler(&outerBuf, nil))
		testutil.SetDefaultLogger(t, outerLogger)

		t.Run("inner", func(t *testing.T) {
			innerLogger := slog.New(slog.NewTextHandler(&innerBuf, nil))
			testutil.SetDefaultLogger(t, innerLogger)
			slog.Info("inner-slog")
			log.Print("inner-log")
		})

		require.Same(t, outerLogger, slog.Default())
		require.Equal(t, 0, log.Flags())
		require.Contains(t, innerBuf.String(), "inner-slog")
		require.Contains(t, innerBuf.String(), "inner-log")
		require.Empty(t, outerBuf.String())

		innerBuf.Reset()
		slog.Info("outer-after-inner-slog")
		log.Print("outer-after-inner-log")
		require.Empty(t, innerBuf.String())
		require.Contains(t, outerBuf.String(), "outer-after-inner-slog")
		require.Contains(t, outerBuf.String(), "outer-after-inner-log")
	})

	require.Same(t, origLogger, slog.Default())
	require.Equal(t, origWriter, log.Writer())
	require.Equal(t, origFlags, log.Flags())
	require.Empty(t, original.String())

	outerBuf.Reset()
	innerBuf.Reset()
	slog.Error("after-outer-slog")
	log.Print("after-outer-log")
	require.Empty(t, outerBuf.String())
	require.Empty(t, innerBuf.String())
	require.Contains(t, original.String(), "after-outer-slog")
	require.Contains(t, original.String(), "after-outer-log")
}

func TestRestoreDefaultLoggerUndoesOutsideSwap(t *testing.T) {
	testutil.RestoreDefaultLogger(t)
	var original bytes.Buffer
	const customFlags = log.LstdFlags | log.Lshortfile
	log.SetOutput(&original)
	log.SetFlags(customFlags)

	origLogger, origWriter, origFlags := slog.Default(), log.Writer(), log.Flags()
	var outsideBuf bytes.Buffer

	t.Run("outside swap", func(t *testing.T) {
		testutil.RestoreDefaultLogger(t)
		slog.SetDefault(slog.New(slog.NewTextHandler(&outsideBuf, nil)))
		require.NotSame(t, origLogger, slog.Default())
		require.NotEqual(t, origWriter, log.Writer())
		require.Equal(t, 0, log.Flags())
		log.Print("outside-log")
	})

	require.Same(t, origLogger, slog.Default())
	require.Equal(t, origWriter, log.Writer())
	require.Equal(t, origFlags, log.Flags())
	require.Contains(t, outsideBuf.String(), "outside-log")
	require.Empty(t, original.String())

	outsideBuf.Reset()
	slog.Error("after-outside-slog")
	log.Print("after-outside-log")
	require.Empty(t, outsideBuf.String())
	require.Contains(t, original.String(), "after-outside-slog")
	require.Contains(t, original.String(), "after-outside-log")
}

func TestSetDefaultLoggerInsideBubble(t *testing.T) {
	testutil.RestoreDefaultLogger(t)
	var original bytes.Buffer
	log.SetOutput(&original)
	log.SetFlags(log.LstdFlags)

	origLogger, origWriter, origFlags := slog.Default(), log.Writer(), log.Flags()
	var bubbleBuf bytes.Buffer

	synctest.Test(t, func(t *testing.T) {
		testutil.SetDefaultLogger(t, slog.New(slog.NewTextHandler(&bubbleBuf, nil)))
		slog.Info("in-bubble-slog")
		log.Print("in-bubble-log")
	})

	require.Same(t, origLogger, slog.Default())
	require.Equal(t, origWriter, log.Writer())
	require.Equal(t, origFlags, log.Flags())
	require.Contains(t, bubbleBuf.String(), "in-bubble-slog")
	require.Contains(t, bubbleBuf.String(), "in-bubble-log")
	require.Empty(t, original.String())

	bubbleBuf.Reset()
	slog.Error("after-bubble-slog")
	log.Print("after-bubble-log")
	require.Empty(t, bubbleBuf.String())
	require.Contains(t, original.String(), "after-bubble-slog")
	require.Contains(t, original.String(), "after-bubble-log")
}
