package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

const (
	// nonASCIIContent has a two-byte, a three-byte and two more three-byte
	// characters, so a wrong client encoding changes both the byte count and
	// the digest.
	nonASCIIContent = "é€日本"
	latin1Option    = "client_encoding=LATIN1"
)

func openEncodingClient(t *testing.T, dsn string) *Client {
	t.Helper()
	client, err := NewClient(t.Context(), dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close(context.Background())) })
	return client
}

func showClientEncoding(t *testing.T, q queryRower) string {
	t.Helper()
	var encoding string
	require.NoError(t, q.QueryRow(t.Context(), `SHOW client_encoding`).Scan(&encoding))
	return encoding
}

// requireServerSeesGoBytes inserts a document with non-ASCII content and
// asserts that the server stores the bytes Go sent: the byte count and the
// UTF-8 digest, which the visibility and fingerprint code compare, equal Go's.
func requireServerSeesGoBytes(t *testing.T, client *Client) {
	t.Helper()
	ctx := t.Context()
	id := domain.DocumentID(uuid.NewString())
	require.NoError(t, client.InsertDocument(ctx, domain.Document{ID: id, Content: nonASCIIContent}))
	var (
		octets int
		digest string
		read   string
	)
	require.NoError(t, client.Pool.QueryRow(ctx,
		`SELECT octet_length(content), encode(sha256(convert_to(content, 'UTF8')), 'hex'), content FROM documents WHERE id = $1`,
		string(id)).Scan(&octets, &digest, &read))
	sum := sha256.Sum256([]byte(nonASCIIContent))
	require.Equal(t, len(nonASCIIContent), octets)
	require.Equal(t, hex.EncodeToString(sum[:]), digest)
	require.Equal(t, nonASCIIContent, read)
}

// requireUnpinnedSessionIs asserts that a session which sends no client
// encoding takes want, so that a test of the override starts from a default
// that differs from UTF8.
func requireUnpinnedSessionIs(t *testing.T, dsn, want string) {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), dsn)
	require.NoError(t, err)
	defer func() { _ = conn.Close(context.WithoutCancel(t.Context())) }()
	require.Equal(t, want, showClientEncoding(t, conn))
}

func TestClientEncodingOverridesDatabaseDefault(t *testing.T) {
	ctx := t.Context()
	dsn := pgtest.Sibling(t, startTestDatabase(t))
	admin := openEncodingClient(t, dsn)
	require.NoError(t, admin.RunMigrations(ctx))
	var database string
	require.NoError(t, admin.Pool.QueryRow(ctx, `SELECT current_database()`).Scan(&database))
	_, err := admin.Pool.Exec(ctx, "ALTER DATABASE "+pgx.Identifier{database}.Sanitize()+" SET client_encoding = 'LATIN1'")
	require.NoError(t, err)

	requireUnpinnedSessionIs(t, dsn, "LATIN1")

	client := openEncodingClient(t, dsn)
	require.Equal(t, "UTF8", showClientEncoding(t, client.Pool))
	requireServerSeesGoBytes(t, client)
}

func TestClientEncodingOverridesRoleDefault(t *testing.T) {
	ctx := t.Context()
	dsn := pgtest.Sibling(t, startTestDatabase(t))
	admin := openEncodingClient(t, dsn)
	require.NoError(t, admin.RunMigrations(ctx))
	var database string
	require.NoError(t, admin.Pool.QueryRow(ctx, `SELECT current_database()`).Scan(&database))

	role := pgtest.Role(t, dsn, "encoding_login")
	quotedRole := pgx.Identifier{role}.Sanitize()
	for _, statement := range []string{
		"CREATE ROLE " + quotedRole + " LOGIN PASSWORD '" + configTestPassword + "'",
		"ALTER ROLE " + quotedRole + " SET client_encoding = 'LATIN1'",
		"GRANT CONNECT ON DATABASE " + pgx.Identifier{database}.Sanitize() + " TO " + quotedRole,
		"GRANT USAGE ON SCHEMA public TO " + quotedRole,
		"GRANT ALL ON ALL TABLES IN SCHEMA public TO " + quotedRole,
	} {
		_, err := admin.Pool.Exec(ctx, statement)
		require.NoError(t, err, statement)
	}

	base := admin.Pool.Config().ConnConfig
	loginDSN := fmt.Sprintf("host=%s port=%d dbname=%s user=%s password=%s sslmode=disable",
		base.Host, base.Port, database, role, configTestPassword)
	requireUnpinnedSessionIs(t, loginDSN, "LATIN1")
	login := openEncodingClient(t, loginDSN)
	require.Equal(t, "UTF8", showClientEncoding(t, login.Pool))
	requireServerSeesGoBytes(t, login)
}

func TestClientEncodingSurvivesReset(t *testing.T) {
	ctx := t.Context()
	client := openEncodingClient(t, pgtest.Sibling(t, startTestDatabase(t)))
	conn, err := client.Pool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	for _, statement := range []string{"RESET client_encoding", "RESET ALL"} {
		_, err = conn.Exec(ctx, statement)
		require.NoError(t, err, statement)
		require.Equal(t, "UTF8", showClientEncoding(t, conn), statement)
	}
}

func TestClientEncodingRefusesExplicitLatin1(t *testing.T) {
	dsn := withFixtureOptions(t, pgtest.Sibling(t, startTestDatabase(t)), latin1Option)
	client, err := NewClient(t.Context(), dsn)
	require.Nil(t, client)
	require.EqualError(t, err, clientEncodingError)
	require.ErrorIs(t, err, ErrInvalidConfig)
	require.NotErrorIs(t, err, ErrConnect)

	client, err = NewClientWithSchema(t.Context(), dsn, "quarry")
	require.Nil(t, client)
	require.EqualError(t, err, clientEncodingError)
}

func TestClientEncodingAcceptsExplicitAlias(t *testing.T) {
	for _, alias := range []string{"utf-8", "unicode", "UTF8"} {
		t.Run(alias, func(t *testing.T) {
			client := openEncodingClient(t, withFixtureOptions(t, pgtest.Sibling(t, startTestDatabase(t)), "client_encoding="+alias))
			require.Equal(t, "UTF8", showClientEncoding(t, client.Pool))
		})
	}
}

func TestClientEncodingOptionsCannotOverride(t *testing.T) {
	ctx := t.Context()
	dsn := withFixtureOptions(t, pgtest.Sibling(t, startTestDatabase(t)), "options=-c%20client_encoding%3DLATIN1")
	client := openEncodingClient(t, dsn)
	require.Equal(t, "UTF8", showClientEncoding(t, client.Pool))

	dedicated, err := pgx.ConnectConfig(ctx, client.Pool.Config().ConnConfig)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dedicated.Close(context.WithoutCancel(ctx)) })
	require.Equal(t, "UTF8", showClientEncoding(t, dedicated))
}

func TestEvidenceVisibilityOnLatin1DatabaseByDefault(t *testing.T) {
	ctx := t.Context()
	c := openEncodingClient(t, pgtest.SiblingLatin1(t, startTestDatabase(t)))
	require.NoError(t, c.RunMigrations(ctx))
	var serverEncoding string
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT current_setting('server_encoding')`).Scan(&serverEncoding))
	require.Equal(t, "LATIN1", serverEncoding)
	require.Equal(t, "UTF8", showClientEncoding(t, c.Pool))
	docID := domain.DocumentID(uuid.NewString())
	require.NoError(t, c.InsertDocument(ctx, domain.Document{ID: docID}))
	require.NoError(t, c.UpdateDocumentStatus(ctx, docID, "completed"))
	visibility := Visibility{Pool: c.Pool}

	for i, word := range []string{"cafe", "café"} {
		t.Run(word, func(t *testing.T) {
			ch := domain.Chunk{ID: domain.ChunkID(uuid.NewString()), DocumentID: docID, Index: i, Text: word}
			require.NoError(t, c.InsertChunks(t.Context(), []domain.Chunk{ch}))
			var stored string
			require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT text FROM chunks WHERE id=$1`, string(ch.ID)).Scan(&stored))
			require.Equal(t, word, stored)
			visible, err := visibility.VisibleEvidence(t.Context(), []domain.ScoredChunk{{Chunk: ch}})
			require.NoError(t, err)
			require.Len(t, visible, 1)
			require.Equal(t, word, visible[0].Chunk.Text)
		})
	}

	// PostgreSQL converts correctly but cannot store what the server encoding
	// cannot represent.
	err := c.InsertChunks(ctx, []domain.Chunk{{ID: domain.ChunkID(uuid.NewString()), DocumentID: docID, Index: 9, Text: "日本"}})
	var server *pgconn.PgError
	require.ErrorAs(t, err, &server)
	require.Equal(t, "22P05", server.Code)
}
