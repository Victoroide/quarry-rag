package postgres

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/require"
)

const (
	dedicatedPrefix   = "postgres: connect: "
	pgconnImportPath  = "github.com/jackc/pgx/v5/pgconn"
	rejectedLoginCode = "28P01"
)

// dedicatedEntry is an operation that opens its own session outside the pool.
// called reports whether the operation reached the caller's work.
type dedicatedEntry struct {
	name   string
	prefix string
	run    func(ctx context.Context, client *Client, called *bool) error
}

func dedicatedEntries() []dedicatedEntry {
	return []dedicatedEntry{
		{"generation fence", dedicatedPrefix, func(ctx context.Context, client *Client, _ *bool) error {
			fence, err := client.FenceGeneration(ctx, "g1")
			if fence != nil {
				fence.Close(ctx)
			}
			return err
		}},
		{"writer barrier", dedicatedPrefix, func(ctx context.Context, client *Client, called *bool) error {
			return client.RunWriterOperation(ctx, domain.WriterOperationDelete, "t", func(context.Context) error {
				*called = true
				return nil
			})
		}},
		{"legacy deletion", "open legacy document deletion session: " + dedicatedPrefix, func(ctx context.Context, client *Client, called *bool) error {
			return client.WithLegacyDeletion(ctx, domain.DocumentID(uuid.NewString()), func(domain.LegacyDocumentStore) error {
				*called = true
				return nil
			})
		}},
		{"held release", "connect held release: " + dedicatedPrefix, func(ctx context.Context, client *Client, _ *bool) error {
			return client.releaseHeldWithSession(ctx, nil, false, domain.DocumentID(uuid.NewString()), uuid.NewString(), domain.DeleteOperations{})
		}},
	}
}

// dedicatedClient is a client whose pool never dials, so every connection the
// test sees is one that an operation opens outside the pool.
func dedicatedClient(t *testing.T, dsn string) *Client {
	t.Helper()
	return &Client{Pool: &Pool{Pool: lazyPool(t, dsn)}, writerSlots: make(chan struct{}, 1), legacy: legacySlots{limit: 1}}
}

// rejectedLogin answers every startup with a 28P01 whose message names the user.
func rejectedLogin(t *testing.T) *connectFake {
	t.Helper()
	return newConnectFake(t, startupError(pgproto3.ErrorResponse{
		Severity: "FATAL", Code: rejectedLoginCode, Message: "password authentication failed for user \"" + configTestUser + "\"",
	}))
}

// requireMessageFreeCode asserts that the SQLSTATE stays reachable without the
// server's message.
func requireMessageFreeCode(t *testing.T, err error, code string) {
	t.Helper()
	var server *pgconn.PgError
	require.ErrorAs(t, err, &server)
	require.Equal(t, code, server.Code)
	require.Empty(t, server.Message)
}

func TestDedicatedSessionsOmitConnectValues(t *testing.T) {
	rejected := rejectedLogin(t)
	refused := closedPort(t)
	for _, server := range []struct {
		name, port, want, code string
	}{
		{"rejected login", rejected.port, "server error SQLSTATE " + rejectedLoginCode, rejectedLoginCode},
		{"refused", refused, refusedClass, ""},
	} {
		for _, entry := range dedicatedEntries() {
			t.Run(server.name+"/"+entry.name, func(t *testing.T) {
				client := dedicatedClient(t, connectDSN(connectLoopback, server.port, "sslmode=disable connect_timeout=5"))
				ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
				defer cancel()

				// The second call shows that the first returned its writer or
				// legacy slot: with one slot it would otherwise wait or be refused.
				for attempt := range 2 {
					var called bool
					err := entry.run(ctx, client, &called)
					requireValueFreeStepFailure(t, err, entry.prefix, server.want, server.port)
					require.False(t, called, "attempt %d reached the work", attempt)
					if server.code != "" {
						requireMessageFreeCode(t, err, server.code)
					}
					require.Empty(t, client.writerSlots)
					require.Zero(t, client.legacy.active)
				}
			})
		}
	}
}

func TestConnectDedicatedJoinsHostClasses(t *testing.T) {
	isolatePostgresEnv(t)
	rejected := rejectedLogin(t)
	refused := closedPort(t)
	require.NotEqual(t, refused, rejected.port)
	config, err := pgx.ParseConfig(connectDSN(connectLoopback+","+connectLoopback, refused+","+rejected.port, "sslmode=disable"))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
	defer cancel()

	conn, err := connectDedicated(ctx, config)
	require.Nil(t, conn)
	requireValueFreeStepFailure(t, err, dedicatedPrefix, "connection refused; server error SQLSTATE "+rejectedLoginCode, refused, rejected.port)
	requireMessageFreeCode(t, err, rejectedLoginCode)
}

func TestConnectDedicatedKeepsContextErrors(t *testing.T) {
	isolatePostgresEnv(t)

	t.Run("canceled", func(t *testing.T) {
		port := closedPort(t)
		config, err := pgx.ParseConfig(connectDSN(connectLoopback, port, "sslmode=disable"))
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		conn, err := connectDedicated(ctx, config)
		require.Nil(t, conn)
		requireValueFreeStepFailure(t, err, dedicatedPrefix, "canceled", port)
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("deadline", func(t *testing.T) {
		stalled := newConnectFake(t, silentServer)
		config, err := pgx.ParseConfig(connectDSN(connectLoopback, stalled.port, "sslmode=disable"))
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()

		conn, err := connectDedicated(ctx, config)
		require.Nil(t, conn)
		requireValueFreeStepFailure(t, err, dedicatedPrefix, timedOutText, stalled.port)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestConnectDedicatedKeepsSchemaRefusal(t *testing.T) {
	isolatePostgresEnv(t)
	accepted := newConnectFake(t, func(conn net.Conn) {
		backend := pgproto3.NewBackend(conn, conn)
		if _, err := backend.ReceiveStartupMessage(); err != nil {
			return
		}
		backend.Send(&pgproto3.AuthenticationOk{})
		backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		if backend.Flush() == nil {
			_, _ = io.Copy(io.Discard, conn)
		}
	})
	config, err := pgx.ParseConfig(connectDSN(connectLoopback, accepted.port, "sslmode=disable"))
	require.NoError(t, err)
	refusal := &metadataSchemaError{detail: "the schema is not usable"}
	config.AfterConnect = func(context.Context, *pgconn.PgConn) error { return refusal }
	ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
	defer cancel()

	conn, err := connectDedicated(ctx, config)
	require.Nil(t, conn)
	require.ErrorIs(t, err, ErrMetadataSchema)
	require.Equal(t, refusal.Error(), err.Error())
	require.NotErrorIs(t, err, ErrConnect)
	require.NotErrorAs(t, err, new(*pgconn.ConnectError))
	for _, value := range []string{configTestUser, configTestPassword, configTestDatabase, connectLoopback, accepted.port} {
		require.NotContains(t, fmt.Sprintf("%+v", err), value)
	}
}

func TestConnectDedicatedKeepsRetrySemantics(t *testing.T) {
	isolatePostgresEnv(t)
	stalled := newConnectFake(t, silentServer)
	refused := closedPort(t)
	require.NotEqual(t, refused, stalled.port)
	for _, tc := range []struct {
		name, dsn string
	}{
		{"refused", connectDSN(connectLoopback, refused, "sslmode=disable")},
		{"timed out", connectDSN(connectLoopback, stalled.port, "sslmode=disable connect_timeout=1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config, err := pgx.ParseConfig(tc.dsn)
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
			defer cancel()

			raw, rawErr := pgx.ConnectConfig(ctx, config.Copy())
			require.Nil(t, raw)
			require.ErrorAs(t, rawErr, new(*pgconn.ConnectError))
			conn, err := connectDedicated(ctx, config)
			require.Nil(t, conn)
			require.ErrorIs(t, err, ErrConnect)
			require.Equal(t, pgconn.SafeToRetry(rawErr), pgconn.SafeToRetry(err))
		})
	}
}

// TestDedicatedSessionConnectFailureAgainstServer refuses new sessions on the
// client's database, so the server's 55000 message names that database.
func TestDedicatedSessionConnectFailureAgainstServer(t *testing.T) {
	parallelDatabaseTest(t)
	fixture := startTestDatabase(t)
	sibling := pgtest.Sibling(t, fixture)
	ctx := t.Context()

	parsed, err := url.Parse(sibling)
	require.NoError(t, err)
	database := strings.TrimPrefix(parsed.Path, "/")
	admin, err := pgx.Connect(ctx, fixture)
	require.NoError(t, err)
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), connectDeadline)
		defer cancel()
		require.NoError(t, admin.Close(closeCtx))
	})
	role := pgtest.Role(t, fixture, "dedicated_login")
	_, err = admin.Exec(ctx, "CREATE ROLE "+pgx.Identifier{role}.Sanitize()+" LOGIN PASSWORD '"+configTestPassword+"'")
	require.NoError(t, err)
	_, err = admin.Exec(ctx, "GRANT CONNECT ON DATABASE "+pgx.Identifier{database}.Sanitize()+" TO "+pgx.Identifier{role}.Sanitize())
	require.NoError(t, err)

	host, port := parsed.Hostname(), parsed.Port()
	login, err := NewClient(ctx, fmt.Sprintf("host=%s port=%s dbname=%s user=%s password=%s sslmode=disable", host, port, database, role, configTestPassword))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, login.Close(context.Background())) })

	// Registered after the sibling and the admin session, so it runs before
	// the admin session closes and the fixture drops the sibling.
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), connectDeadline)
		defer cancel()
		_, alterErr := admin.Exec(cleanupCtx, "ALTER DATABASE "+pgx.Identifier{database}.Sanitize()+" WITH ALLOW_CONNECTIONS true")
		require.NoError(t, alterErr)
	})
	_, err = admin.Exec(ctx, "ALTER DATABASE "+pgx.Identifier{database}.Sanitize()+" WITH ALLOW_CONNECTIONS false")
	require.NoError(t, err)

	values := []string{database, role, host, port, configTestPassword}
	const want = "server error SQLSTATE 55000"

	_, err = login.FenceGeneration(ctx, "g1")
	requireValueFreeStepFailure(t, err, dedicatedPrefix, want, values...)
	requireMessageFreeCode(t, err, "55000")

	var called bool
	err = login.WithLegacyDeletion(ctx, domain.DocumentID(uuid.NewString()), func(domain.LegacyDocumentStore) error {
		called = true
		return nil
	})
	requireValueFreeStepFailure(t, err, "open legacy document deletion session: "+dedicatedPrefix, want, values...)
	requireMessageFreeCode(t, err, "55000")
	require.False(t, called)
}

// permittedDirectConnects names the functions that may call the driver's
// connect functions: connectDedicated, which every session outside the pool
// uses, and the probe that opens the first connection of DATABASE_SCHEMA mode,
// which reports its own failures by class.
var permittedDirectConnects = map[string]bool{"connectDedicated": true, "probeSearchPath": true}

// directConnects returns each use of a driver connect function outside the
// permitted functions, and how many uses inside them were found.
func directConnects(fset *token.FileSet, files []*ast.File) (violations []string, permitted int) {
	connects := map[string][]string{
		pgxImportPath:    {"Connect", "ConnectConfig", "ConnectWithOptions"},
		pgconnImportPath: {"Connect", "ConnectConfig", "ConnectWithOptions"},
	}
	for _, file := range files {
		qualified := make(map[string]map[string]bool)
		dotted := make(map[string]bool)
		for path, names := range connects {
			local := importName(file, path)
			switch local {
			case "", "_":
			case ".":
				for _, name := range names {
					dotted[name] = true
				}
			default:
				if qualified[local] == nil {
					qualified[local] = make(map[string]bool)
				}
				for _, name := range names {
					qualified[local][name] = true
				}
			}
		}
		for _, decl := range file.Decls {
			allowed := false
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil {
				allowed = permittedDirectConnects[fn.Name.Name]
			}
			// The name after a selector's dot is a field or method, never a
			// dot-imported function.
			selected := make(map[*ast.Ident]bool)
			ast.Inspect(decl, func(n ast.Node) bool {
				var use string
				switch node := n.(type) {
				case *ast.SelectorExpr:
					selected[node.Sel] = true
					if x, ok := node.X.(*ast.Ident); ok && qualified[x.Name][node.Sel.Name] {
						use = x.Name + "." + node.Sel.Name
					}
				case *ast.Ident:
					if dotted[node.Name] && !selected[node] {
						use = node.Name
					}
				}
				switch {
				case use == "":
				case allowed:
					permitted++
				default:
					violations = append(violations, fmt.Sprintf("%s: %s bypasses connectDedicated, whose error omits connection values",
						fset.Position(n.Pos()), use))
				}
				return true
			})
		}
	}
	return violations, permitted
}

func TestDedicatedConnectsUseTheRedactingHelper(t *testing.T) {
	fset, files := parsePackageSources(t)
	violations, permitted := directConnects(fset, files)
	require.Empty(t, violations)
	require.Positive(t, permitted, "the scan found no permitted connect, so it cannot have checked the package")
}

func TestDirectConnectScanFindsBypasses(t *testing.T) {
	const source = `package postgres

import (
	db "github.com/jackc/pgx/v5"
	. "github.com/jackc/pgx/v5/pgconn"
)

var dial = db.ConnectConfig

func connectDedicated() { _, _ = db.ConnectConfig(nil, nil) }

func (c *Client) connectDedicated() { _, _ = db.Connect(nil, "") }

func open() { _, _ = ConnectWithOptions(nil, "", ParseConfigOptions{}) }
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "bypass.go", source, 0)
	require.NoError(t, err)
	violations, permitted := directConnects(fset, []*ast.File{file})
	require.Equal(t, 1, permitted)
	require.Len(t, violations, 3)
	for i, want := range []string{"bypass.go:8:12: db.ConnectConfig", "bypass.go:12:46: db.Connect", "bypass.go:14:22: ConnectWithOptions"} {
		require.True(t, strings.HasPrefix(violations[i], want), violations[i])
	}
}
