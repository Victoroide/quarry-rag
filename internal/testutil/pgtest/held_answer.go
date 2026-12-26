package pgtest

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// HeldAnswer is the answer of PostgreSQL to one statement that a client waits for.
type HeldAnswer struct {
	match          func(sql string) bool
	found          atomic.Bool
	sent, released chan struct{}
	gaveUp         chan struct{}
	limit          time.Duration // How long a released answer waits for the client to give up.
}

// HoldAnswer makes the connections of config hold the answer to the first statement that match selects.
func HoldAnswer(config *pgxpool.Config, match func(sql string) bool) *HeldAnswer {
	a := &HeldAnswer{match: match, sent: make(chan struct{}), released: make(chan struct{}), gaveUp: make(chan struct{}, 1)}
	conn := config.ConnConfig
	conn.TLSConfig, conn.Fallbacks, conn.Tracer = nil, nil, a // The type of a message can be read only without TLS.
	dial := conn.DialFunc
	conn.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		c, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return &heldConn{Conn: c, answer: a}, nil
	}
	return a
}

// Sent is closed when the statement was sent.
func (a *HeldAnswer) Sent() <-chan struct{} { return a.sent }

// Release lets the answer through once the client has given up, or after a moment.
func (a *HeldAnswer) Release() { a.releaseWithin(500 * time.Millisecond) }

func (a *HeldAnswer) releaseWithin(limit time.Duration) {
	a.limit = limit
	close(a.released)
}

// TraceQueryStart finds the statement and its connection.
func (a *HeldAnswer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if a.match(data.SQL) && a.found.CompareAndSwap(false, true) {
		conn.PgConn().Conn().(*heldConn).next.Store(true)
	}
	return ctx
}

// TraceQueryEnd completes the tracer.
func (*HeldAnswer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

type heldConn struct {
	net.Conn
	answer     *HeldAnswer
	next, held atomic.Bool
	once       sync.Once
}

func (c *heldConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	// Query or Bind runs the statement. A message before them only prepares it.
	if len(p) > 0 && (p[0] == 'Q' || p[0] == 'B') && c.next.CompareAndSwap(true, false) {
		c.held.Store(true)
		close(c.answer.sent)
	}
	return n, err
}

func (c *heldConn) Read(p []byte) (int, error) {
	if c.held.Load() {
		c.once.Do(func() {
			<-c.answer.released
			select {
			case <-c.answer.gaveUp:
			case <-time.After(c.answer.limit):
			}
		})
	}
	return c.Conn.Read(p)
}

func (c *heldConn) SetDeadline(deadline time.Time) error {
	err := c.Conn.SetDeadline(deadline)
	if !deadline.IsZero() && c.held.Load() {
		select {
		case c.answer.gaveUp <- struct{}{}:
		default:
		}
	}
	return err
}
