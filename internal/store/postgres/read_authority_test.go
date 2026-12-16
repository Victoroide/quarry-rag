package postgres

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// statementTracer records the text of every statement a client sends.
type statementTracer struct {
	mu         sync.Mutex
	statements []string
}

func (s *statementTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statements = append(s.statements, data.SQL)
	return ctx
}

func (*statementTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// take returns the statements recorded since the last call and forgets them.
func (s *statementTracer) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.statements
	s.statements = nil
	return out
}

// tracedClient opens a second client on the database of c that records its statements.
func tracedClient(t *testing.T, c *Client) (*Client, *statementTracer) {
	t.Helper()
	tracer := &statementTracer{}
	traced, err := NewClient(t.Context(), c.Pool.Config().ConnString(), WithQueryTracer(tracer))
	require.NoError(t, err)
	t.Cleanup(traced.Pool.Close)
	return traced, tracer
}

func TestReadScopeSQLOrdersOnlyKeptListings(t *testing.T) {
	for _, relation := range []string{"grant_catalog_readable_documents", "grant_catalog_document_set_readable"} {
		check := readScopeSQL(relation, "", false)
		require.NotContains(t, check, "ORDER BY")
		require.True(t, strings.HasSuffix(strings.TrimSpace(check), "LIMIT $6"))
		listing := readScopeSQL(relation, "", true)
		require.Contains(t, listing, "ORDER BY g.document_id\nLIMIT $6")
		require.Equal(t, check, strings.Replace(listing, "\nORDER BY g.document_id", "", 1), "only the order differs")
	}
}

func TestDeriveReadScopeOrdersOnlyMaterializedListings(t *testing.T) {
	f := newRetrievalFixture(t)
	ctx := t.Context()
	traced, tracer := tracedClient(t, f.c)
	reader := GrantReader{Pool: traced.Pool}
	listing := func(req domain.ReadScopeRequest) (domain.ReadScope, string) {
		t.Helper()
		tracer.take()
		scope, err := reader.DeriveReadScope(ctx, f.owner, req)
		require.NoError(t, err)
		var found []string
		for _, statement := range tracer.take() {
			if strings.Contains(statement, "FROM grant_catalog_readable_documents g") {
				found = append(found, statement)
			}
		}
		require.Len(t, found, 1)
		return scope, found[0]
	}

	check, statement := listing(domain.ReadScopeRequest{})
	require.NotContains(t, statement, "ORDER BY")
	require.False(t, check.Empty)
	require.Nil(t, check.Documents)

	kept, statement := listing(domain.ReadScopeRequest{Membership: 5})
	require.Contains(t, statement, "ORDER BY g.document_id")
	// Canonical UUID text sorts in the byte order PostgreSQL compares uuid by.
	want := []string{f.own, f.shared}
	slices.Sort(want)
	ids := make([]string, 0, len(kept.Documents))
	for _, doc := range kept.Documents {
		ids = append(ids, doc.ID)
	}
	require.Equal(t, want, ids, "a kept listing stays in document order")

	empty, statement := listing(domain.ReadScopeRequest{DocType: "report"})
	require.NotContains(t, statement, "ORDER BY")
	require.True(t, empty.Empty, "an unordered check still reports an empty scope")
}
