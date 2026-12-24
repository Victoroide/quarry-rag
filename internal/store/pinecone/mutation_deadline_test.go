package pinecone

import (
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/outage"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// upsertUntilDeadline writes with a time limit of half a second over connections of dial.
func upsertUntilDeadline(t *testing.T, dial func(context.Context) (net.Conn, error)) error {
	t.Helper()
	fixture := newGRPCWriteFixture(t, grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return dial(ctx) }),
		grpc.WithConnectParams(grpc.ConnectParams{MinConnectTimeout: 20 * time.Second}))
	fixture.driver.client.timeout = 500 * time.Millisecond
	err := fixture.driver.Upsert(domain.TrackVectorMutation(t.Context()), "", testChunks(1, 2, 10))
	require.Equal(t, codes.DeadlineExceeded, status.Code(err), err)
	require.True(t, outage.Away(err))
	return err
}

func unanswered(ctx context.Context) (net.Conn, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// http2Server accepts one connection, passes each request header to serve and never answers by itself.
func http2Server(t *testing.T, serve func(framer *http2.Framer, streamID uint32)) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		if _, readErr := io.ReadFull(conn, make([]byte, len(http2.ClientPreface))); readErr != nil {
			return
		}
		framer := http2.NewFramer(conn, conn)
		if framer.WriteSettings() != nil {
			return
		}
		for {
			frame, readErr := framer.ReadFrame()
			if readErr != nil {
				return
			}
			if header, ok := frame.(*http2.HeadersFrame); ok {
				serve(framer, header.StreamID)
			}
		}
	}()
	return listener.Addr().String()
}

func TestAWriteThatFoundNoConnectionWasNotSent(t *testing.T) {
	require.False(t, domain.VectorMutationUncertain(upsertUntilDeadline(t, unanswered)))
}

func TestAWriteWithoutAnAnswerStaysUncertain(t *testing.T) {
	var headers atomic.Int32
	address := http2Server(t, func(*http2.Framer, uint32) { headers.Add(1) })
	err := upsertUntilDeadline(t, func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", address)
	})
	require.EqualValues(t, 1, headers.Load())
	require.True(t, domain.VectorMutationUncertain(err), "the server has the header")
}

func TestARepeatedWriteKeepsTheHeaderOfItsFirstAttempt(t *testing.T) {
	var headers, dials atomic.Int32
	address := http2Server(t, func(framer *http2.Framer, _ uint32) {
		headers.Add(1)
		// The server says that it processed no stream. gRPC then repeats the request by itself, but only over
		// another connection, and none is made.
		_ = framer.WriteGoAway(0, http2.ErrCodeNo, nil)
	})
	err := upsertUntilDeadline(t, func(ctx context.Context) (net.Conn, error) {
		if dials.Add(1) > 1 {
			return unanswered(ctx)
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", address)
	})
	require.EqualValues(t, 1, headers.Load())
	require.Greater(t, dials.Load(), int32(1), "gRPC tried another connection")
	require.True(t, domain.VectorMutationUncertain(err), "the first attempt sent its header")
}
