package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExitCode(t *testing.T) {
	var logs bytes.Buffer
	previous, writer, flags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() {
		slog.SetDefault(previous)
		log.SetOutput(writer)
		log.SetFlags(flags)
	})

	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{name: "success", want: 0},
		{name: "help", err: flag.ErrHelp, want: 0},
		{name: "wrapped help", err: fmt.Errorf("parse: %w", flag.ErrHelp), want: 0},
		{name: "failure", err: errors.New("write |1: broken pipe"), want: 1},
		{name: "not ready", err: errActivationNotReady, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			require.Equal(t, tc.want, exitCode(tc.err))
			if tc.want == 0 {
				require.Empty(t, logs.String())
				return
			}
			require.Contains(t, logs.String(), "msg=reindex")
			require.Contains(t, logs.String(), tc.err.Error())
		})
	}
}
