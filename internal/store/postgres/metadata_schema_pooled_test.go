package postgres

import (
	"bytes"
	"context"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

const (
	renameSchema  = `ALTER SCHEMA "Mixed Metadata" RENAME TO "Renamed Metadata"`
	restoreSchema = `ALTER SCHEMA "Renamed Metadata" RENAME TO "Mixed Metadata"`
	revokeUsage   = `REVOKE USAGE ON SCHEMA "Mixed Metadata" FROM {writer}`
	grantUsage    = `GRANT USAGE ON SCHEMA "Mixed Metadata" TO {writer}`
)

// noLivenessPing leaves the schema check as the only statement that meets an
// idle connection.
func noLivenessPing(config *pgxpool.Config) {
	config.ShouldPing = func(context.Context, pgxpool.ShouldPingParams) bool { return false }
}

// pooledFixture is a migrated corpus with one real document, a counterfeit
// documents view in the writer login's own schema, and a bound writer pool.
type pooledFixture struct {
	metadataFixture
	realID domain.DocumentID
	writer *Client
}

func newPooledFixture(t *testing.T, opts ...Option) pooledFixture {
	t.Helper()
	f := newMetadataFixture(t, "Mixed Metadata")
	f.installCounterfeit(t, counterfeitDocuments)
	realID := domain.DocumentID(uuid.NewString())
	require.NoError(t, f.owner.InsertDocument(t.Context(), domain.Document{ID: realID, Content: "real content"}))
	writer := f.login(t, "Mixed Metadata", append([]Option{maxConnsOption(1)}, opts...)...)
	return pooledFixture{metadataFixture: f, realID: realID, writer: writer}
}

// warm uses the pool once and returns the backend of the connection it keeps.
func (f pooledFixture) warm(t *testing.T) int32 {
	t.Helper()
	doc, err := f.writer.GetDocument(t.Context(), f.realID)
	require.NoError(t, err)
	require.NotNil(t, doc)
	require.Equal(t, "real content", doc.Content)
	return backendPID(t, f.writer)
}

func backendPID(t *testing.T, client *Client) int32 {
	t.Helper()
	var pid int32
	require.NoError(t, client.Pool.QueryRow(t.Context(), `SELECT pg_backend_pid()`).Scan(&pid))
	return pid
}

func (f pooledFixture) requireBackendGone(t *testing.T, pid int32) {
	t.Helper()
	require.Eventually(t, func() bool {
		var sessions int
		err := f.admin.Pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE pid = $1`, pid).Scan(&sessions)
		return err == nil && sessions == 0
	}, 5*time.Second, 20*time.Millisecond, "the stale connection must be closed")
}

func (f pooledFixture) requireValueFree(t *testing.T, err error) {
	t.Helper()
	require.ErrorIs(t, err, ErrMetadataSchema)
	for _, value := range []string{"Mixed", "Renamed", f.writer.Pool.Config().ConnConfig.User, fixtureWriterPassword, f.admin.Pool.Config().ConnConfig.Database} {
		require.NotContains(t, err.Error(), value)
	}
}

func requireNoConnections(t *testing.T, client *Client) {
	t.Helper()
	require.Eventually(t, func() bool { return client.Pool.Stat().TotalConns() == 0 }, 5*time.Second, 20*time.Millisecond)
}

func TestPooledConnectionRefusesRenamedSchema(t *testing.T) {
	ctx := t.Context()
	f := newPooledFixture(t)
	pid := f.warm(t)
	f.exec(t, renameSchema)

	doc, err := f.writer.GetDocument(ctx, counterfeitDocumentID)
	f.requireValueFree(t, err)
	require.Nil(t, doc, "the counterfeit view in the login's own schema must not answer")
	f.requireBackendGone(t, pid)

	f.exec(t, restoreSchema)
	require.NotEqual(t, pid, f.warm(t), "the restored schema is served by a new connection")
}

func TestPooledConnectionRefusesRevokedUsage(t *testing.T) {
	ctx := t.Context()
	f := newPooledFixture(t)
	for _, operation := range []struct {
		name string
		run  func() error
	}{
		{"document read", func() error {
			doc, err := f.writer.GetDocument(ctx, counterfeitDocumentID)
			require.Nil(t, doc)
			return err
		}},
		{"scoped listing", func() error {
			page, err := f.writer.ListScopedDocumentsPage(ctx, domain.Principal{ID: uuid.NewString(), TenantID: uuid.NewString()}, "", 10, "", false)
			require.Empty(t, page.Documents)
			return err
		}},
		{"job claim", func() error {
			job, err := f.writer.ClaimJob(ctx, "worker", time.Minute, 3)
			require.Nil(t, job)
			return err
		}},
	} {
		f.exec(t, grantUsage)
		pid := f.warm(t)
		f.exec(t, revokeUsage)

		f.requireValueFree(t, operation.run())
		f.requireBackendGone(t, pid)
	}

	f.exec(t, grantUsage)
	f.warm(t)
}

func TestPooledConnectionRefusesRenamedSchemaConcurrently(t *testing.T) {
	ctx := t.Context()
	f := newPooledFixture(t, maxConnsOption(4))
	held := make([]*pgxpool.Conn, 0, 4)
	for range 4 {
		conn, err := f.writer.Pool.Acquire(ctx)
		require.NoError(t, err)
		held = append(held, conn)
	}
	for _, conn := range held {
		conn.Release()
	}
	require.EqualValues(t, 4, f.writer.Pool.Stat().TotalConns())
	f.exec(t, renameSchema)

	const callers = 8
	var wg sync.WaitGroup
	docs := make([]*domain.Document, callers)
	errs := make([]error, callers)
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			docs[i], errs[i] = f.writer.GetDocument(ctx, counterfeitDocumentID)
		}()
	}
	wg.Wait()
	for i := range callers {
		require.Nil(t, docs[i], "caller %d must not read the counterfeit", i)
		require.ErrorIs(t, errs[i], ErrMetadataSchema, "caller %d", i)
	}
	requireNoConnections(t, f.writer)
}

func TestPooledConnectionRefusesChangedSearchPath(t *testing.T) {
	ctx := t.Context()
	f := newPooledFixture(t)
	conn, err := f.writer.Pool.Acquire(ctx)
	require.NoError(t, err)
	var pid int32
	require.NoError(t, conn.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
	_, err = conn.Exec(ctx, `SET search_path = pg_catalog`)
	require.NoError(t, err)
	conn.Release()

	doc, err := f.writer.GetDocument(ctx, f.realID)
	f.requireValueFree(t, err)
	require.Nil(t, doc)
	f.requireBackendGone(t, pid)
	require.NotEqual(t, pid, f.warm(t), "the next call runs on a new connection")
}

// pooledReads logs in with schema and reads one document calls times. It returns
// the client and the statements those reads sent.
func pooledReads(t *testing.T, f metadataFixture, schema string, id domain.DocumentID, calls int) (client *Client, statements []string) {
	t.Helper()
	tracer := &metadataStatementTracer{}
	client = f.login(t, schema, maxConnsOption(1), noLivenessPing, WithQueryTracer(tracer))
	before := len(tracer.snapshot())
	for range calls {
		doc, err := client.GetDocument(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, doc)
	}
	return client, tracer.snapshot()[before:]
}

func TestPooledSchemaCheckRunsOncePerAcquire(t *testing.T) {
	f := newMetadataFixture(t, "Mixed Metadata")
	realID := domain.DocumentID(uuid.NewString())
	require.NoError(t, f.owner.InsertDocument(t.Context(), domain.Document{ID: realID, Content: "real content"}))
	const calls = 5

	bound, got := pooledReads(t, f, "Mixed Metadata", realID, calls)
	require.NotNil(t, bound.Pool.Config().PrepareConn)
	require.Len(t, got, 2*calls, strings.Join(got, "\n"))
	for i := range calls {
		require.Equal(t, currentSchemaQuery, got[2*i], "the check runs first")
		require.Contains(t, got[2*i+1], "FROM documents", "the operation follows its check")
	}

	unset, got := pooledReads(t, f, "", realID, calls)
	require.Nil(t, unset.Pool.Config().PrepareConn)
	require.Len(t, got, calls, strings.Join(got, "\n"))
	for _, statement := range got {
		require.NotContains(t, statement, "current_schema")
	}
}

func TestPooledSchemaCheckKeepsOptionHook(t *testing.T) {
	ctx := t.Context()
	var calls atomic.Int32
	f := newPooledFixture(t, func(config *pgxpool.Config) {
		config.PrepareConn = func(context.Context, *pgx.Conn) (bool, error) {
			calls.Add(1)
			return true, nil
		}
	})
	base := calls.Load()
	for range 3 {
		f.warm(t)
	}
	// Each warm call acquires twice: one read and one backend lookup.
	require.Equal(t, base+6, calls.Load(), "the option hook runs for every acquisition")

	f.exec(t, renameSchema)
	seen := calls.Load()
	doc, err := f.writer.GetDocument(ctx, counterfeitDocumentID)
	require.ErrorIs(t, err, ErrMetadataSchema)
	require.Nil(t, doc)
	require.Equal(t, seen, calls.Load(), "the option hook never sees a wrong-schema connection")
}

func TestPooledSchemaCheckHonorsCancellation(t *testing.T) {
	f := newMetadataFixture(t, "Mixed Metadata")
	realID := domain.DocumentID(uuid.NewString())
	require.NoError(t, f.owner.InsertDocument(t.Context(), domain.Document{ID: realID, Content: "real content"}))
	tracer := &cancelOnSchemaCheck{}
	client := f.login(t, "Mixed Metadata", maxConnsOption(1), noLivenessPing, WithQueryTracer(tracer))
	read := func(ctx context.Context) (*domain.Document, error) { return client.GetDocument(ctx, realID) }
	doc, err := read(t.Context())
	require.NoError(t, err)
	require.NotNil(t, doc)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	tracer.cancel.Store(&cancel)
	doc, err = read(ctx)
	tracer.cancel.Store(nil)
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, ErrMetadataSchema)
	require.Nil(t, doc)
	requireNoConnections(t, client)

	doc, err = read(t.Context())
	require.NoError(t, err, "the next call runs on a new connection")
	require.NotNil(t, doc)
}

// cancelOnSchemaCheck cancels the stored context when the pooled schema check
// starts.
type cancelOnSchemaCheck struct {
	cancel atomic.Pointer[context.CancelFunc]
}

func (c *cancelOnSchemaCheck) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if cancel := c.cancel.Load(); cancel != nil && data.SQL == currentSchemaQuery {
		(*cancel)()
	}
	return ctx
}

func (*cancelOnSchemaCheck) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestPooledSchemaCheckReplacesBrokenConnection(t *testing.T) {
	ctx := t.Context()
	f := newPooledFixture(t, noLivenessPing)
	pid := f.warm(t)
	_, err := f.admin.Pool.Exec(ctx, `SELECT pg_terminate_backend($1)`, pid)
	require.NoError(t, err)
	f.requireBackendGone(t, pid)

	doc, err := f.writer.GetDocument(ctx, f.realID)
	require.NoError(t, err, "a broken idle connection is replaced without refusing the caller")
	require.NotNil(t, doc)
	require.NotEqual(t, pid, backendPID(t, f.writer))
}

var pingWireMarker = []byte("-- ping\x00")

// countPings wraps ConnConfig.DialFunc so every write of pgx's simple-query
// liveness ping ("-- ping\x00") is counted on the wire.
func countPings(count *atomic.Int64) Option {
	return func(config *pgxpool.Config) {
		dial := config.ConnConfig.DialFunc
		if dial == nil {
			var d net.Dialer
			dial = d.DialContext
		}
		config.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dial(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return &pingCountingConn{Conn: conn, count: count}, nil
		}
	}
}

type pingCountingConn struct {
	net.Conn
	mu    sync.Mutex
	tail  []byte
	count *atomic.Int64
}

func (c *pingCountingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.scan(p[:n])
	} else if err != nil && len(p) > 0 {
		// Count an attempted ping even when the closed peer rejects the write.
		c.scan(p)
	}
	return n, err
}

func (c *pingCountingConn) scan(written []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	buf := make([]byte, len(c.tail)+len(written))
	copy(buf, c.tail)
	copy(buf[len(c.tail):], written)
	if matches := bytes.Count(buf, pingWireMarker); matches > 0 {
		c.count.Add(int64(matches))
		last := bytes.LastIndex(buf, pingWireMarker)
		buf = buf[last+len(pingWireMarker):]
	}
	keep := len(pingWireMarker) - 1
	if len(buf) > keep {
		buf = buf[len(buf)-keep:]
	}
	c.tail = append(c.tail[:0], buf...)
}

func TestPooledSchemaCheckReplacesBrokenConnectionWithoutPing(t *testing.T) {
	ctx := t.Context()
	var n atomic.Int64
	tracer := &metadataStatementTracer{}
	f := newPooledFixture(t, countPings(&n), WithQueryTracer(tracer))
	require.Equal(t, int64(1), n.Load(), "startup ping reaches the wire")
	n.Store(0)

	pid := f.warm(t)
	waitIdle(t, livenessPingIdleWait)

	before := len(tracer.snapshot())
	doc, err := f.writer.GetDocument(ctx, f.realID)
	require.NoError(t, err)
	require.NotNil(t, doc)
	require.Equal(t, "real content", doc.Content)
	got := tracer.snapshot()[before:]
	require.Len(t, got, 2, strings.Join(got, "\n"))
	require.Equal(t, currentSchemaQuery, got[0], "the check runs first on an idle connection")
	require.Contains(t, got[1], "FROM documents", "the operation follows its check")
	require.Equal(t, pid, backendPID(t, f.writer), "the healthy idle connection is reused")
	require.Zero(t, n.Load(), "an idle bound acquisition sends no liveness ping")

	_, err = f.admin.Pool.Exec(ctx, `SELECT pg_terminate_backend($1)`, pid)
	require.NoError(t, err)
	f.requireBackendGone(t, pid)
	waitIdle(t, livenessPingIdleWait)

	doc, err = f.writer.GetDocument(ctx, f.realID)
	require.NoError(t, err, "a broken idle connection is replaced without refusing the caller")
	require.NotNil(t, doc)
	require.Equal(t, "real content", doc.Content)
	require.NotEqual(t, pid, backendPID(t, f.writer))
	require.Zero(t, n.Load(), "replacing a broken idle connection sends no liveness ping")
}

func TestPooledSchemaCheckReplacesEveryBrokenIdleConnection(t *testing.T) {
	ctx := t.Context()
	var n atomic.Int64
	f := newPooledFixture(t, maxConnsOption(3), countPings(&n))
	require.Equal(t, int64(1), n.Load(), "startup ping reaches the wire")
	n.Store(0)

	held := make([]*pgxpool.Conn, 0, 3)
	oldPIDs := make(map[int32]struct{}, 3)
	for range 3 {
		conn, err := f.writer.Pool.Acquire(ctx)
		require.NoError(t, err)
		held = append(held, conn)
		var pid int32
		require.NoError(t, conn.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
		oldPIDs[pid] = struct{}{}
	}
	for _, conn := range held {
		conn.Release()
	}
	require.Len(t, oldPIDs, 3)
	require.EqualValues(t, 3, f.writer.Pool.Stat().TotalConns())

	for pid := range oldPIDs {
		_, err := f.admin.Pool.Exec(ctx, `SELECT pg_terminate_backend($1)`, pid)
		require.NoError(t, err)
	}
	for pid := range oldPIDs {
		f.requireBackendGone(t, pid)
	}
	waitIdle(t, livenessPingIdleWait)

	doc, err := f.writer.GetDocument(ctx, f.realID)
	require.NoError(t, err, "every broken idle connection is replaced without refusing the caller")
	require.NotNil(t, doc)
	require.Equal(t, "real content", doc.Content)
	require.Zero(t, n.Load(), "replacing every broken idle connection sends no liveness ping")

	newPID := backendPID(t, f.writer)
	require.NotContains(t, oldPIDs, newPID)
	require.Eventually(t, func() bool { return f.writer.Pool.Stat().TotalConns() == 1 }, 5*time.Second, 20*time.Millisecond)
}

func TestPooledSchemaCheckCoversHijackedConnections(t *testing.T) {
	ctx := t.Context()
	f := newPooledFixture(t)
	f.warm(t)
	f.exec(t, renameSchema)

	_, err := f.writer.ActivateDeletion(ctx)
	f.requireValueFree(t, err)
}

func TestPooledSchemaCheckIgnoresConformingStrings(t *testing.T) {
	ctx := t.Context()
	f := newMetadataFixture(t, "Mixed Metadata")
	f.installCounterfeit(t, counterfeitDocuments)
	realID := domain.DocumentID(uuid.NewString())
	require.NoError(t, f.owner.InsertDocument(ctx, domain.Document{ID: realID, Content: "real content"}))
	f.exec(t, `ALTER ROLE {writer} SET standard_conforming_strings = off`)

	writer := f.login(t, "Mixed Metadata", maxConnsOption(1))
	pf := pooledFixture{metadataFixture: f, realID: realID, writer: writer}

	var got string
	require.NoError(t, writer.Pool.QueryRow(ctx, `SELECT pg_catalog.current_setting('standard_conforming_strings')`).Scan(&got))
	require.Equal(t, "off", got)

	pid := backendPID(t, writer)
	for range 3 {
		doc, err := writer.GetDocument(ctx, realID)
		require.NoError(t, err)
		require.NotNil(t, doc)
		require.Equal(t, "real content", doc.Content)
		require.Equal(t, pid, backendPID(t, writer))
	}

	f.exec(t, renameSchema)
	doc, err := writer.GetDocument(ctx, counterfeitDocumentID)
	pf.requireValueFree(t, err)
	require.Nil(t, doc)
	pf.requireBackendGone(t, pid)
}

// A session with another client encoding never reaches the schema check: the
// connection is refused first, even while the schema would also be refused.
func TestPooledSchemaCheckNeverSeesAnotherClientEncoding(t *testing.T) {
	f := newMetadataFixture(t, "Mixed Metadata")
	login := func(config *pgxpool.Config) {
		config.ConnConfig.User = f.writer()
		config.ConnConfig.Password = fixtureWriterPassword
	}
	latin1 := func(config *pgxpool.Config) {
		config.ConnConfig.RuntimeParams["client_encoding"] = "LATIN1"
	}
	requireRefused := func(t *testing.T) {
		t.Helper()
		client, err := NewClientWithSchema(t.Context(), f.dsn, "Mixed Metadata",
			login, searchPathOption(`"$user",`+quotedSchema(f.schema)+`,public`), latin1)
		require.Nil(t, client)
		require.EqualError(t, err, configErrorPrefix+clientEncodingDetail)
		require.ErrorIs(t, err, ErrInvalidConfig)
		require.NotErrorIs(t, err, ErrMetadataSchema)
	}

	t.Run("usable schema", requireRefused)
	f.exec(t, renameSchema)
	t.Run("renamed schema", requireRefused)
}
