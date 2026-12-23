package main

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api/handler"
	"github.com/stretchr/testify/require"
)

// TestARequestThatOutlivesTheGracePeriodEndsWithTheStop takes the whole grace period of serve.
func TestARequestThatOutlivesTheGracePeriodEndsWithTheStop(t *testing.T) {
	t.Parallel()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	cause := make(chan error, 1)
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		stop()
		<-r.Context().Done()
		cause <- context.Cause(r.Context())
	})}
	go func() {
		req, _ := http.NewRequestWithContext(context.WithoutCancel(ctx), http.MethodGet, "http://"+listener.Addr().String(), http.NoBody)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	require.ErrorIs(t, serve(ctx, srv, listener, handler.NewProbes(nil, nil, nil, time.Minute), 0), context.DeadlineExceeded)
	require.ErrorIs(t, <-cause, errServiceStopping)
}
