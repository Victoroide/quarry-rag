package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestMetadataSearchPathValue(t *testing.T) {
	for _, test := range []struct {
		name, schema, probed, want string
	}{
		{name: "empty login path", schema: "meta", probed: "", want: `"meta"`},
		{name: "whitespace only", schema: "meta", probed: "  ", want: `"meta"`},
		{name: "empty path as reported by the server", schema: "meta", probed: `""`, want: `"meta"`},
		{name: "default path", schema: "meta", probed: `"$user", public`, want: `"meta", "$user", public`},
		{name: "login path already starting with the schema", schema: "meta", probed: `"meta", public`, want: `"meta", "meta", public`},
		{name: "quote in the schema", schema: `Quote"d`, probed: "public", want: `"Quote""d", public`},
		{name: "mixed case and space", schema: "Mixed Metadata", probed: `"$user", public`, want: `"Mixed Metadata", "$user", public`},
		{name: "quote in the login path", schema: "meta", probed: `"odd""name", public`, want: `"meta", "odd""name", public`},
		{name: "surrounding whitespace is trimmed", schema: "meta", probed: " public ", want: `"meta", public`},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, metadataSearchPathValue(test.schema, test.probed))
		})
	}
}

func TestNewClientWithSchemaRejectsInvalidSchemaWithoutValue(t *testing.T) {
	const invalidName = "pg_reserved_schema"
	_, err := NewClientWithSchema(t.Context(), "host=127.0.0.1 port=1 connect_timeout=1", invalidName)
	require.ErrorIs(t, err, ErrInvalidConfig)
	require.NotContains(t, err.Error(), invalidName)
	require.ErrorContains(t, err, "DATABASE_SCHEMA")
}

func TestNewClientWithSchemaErrorsOmitValues(t *testing.T) {
	const (
		schema   = "Secret Schema"
		user     = "secret-user"
		password = "secret-password"
		database = "secret-database"
		host     = "127.0.0.1"
	)
	dsn := "postgres://" + user + ":" + password + "@" + host + ":1/" + database + "?sslmode=disable&connect_timeout=1"
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err := NewClientWithSchema(ctx, dsn, schema)
	require.ErrorIs(t, err, ErrMetadataSchema)
	for _, value := range []string{schema, user, password, database, host, "Secret"} {
		require.NotContains(t, err.Error(), value)
	}
}

func TestMetadataSchemaErrorMatchesSentinelOnly(t *testing.T) {
	err := &metadataSchemaError{detail: "detail"}
	require.ErrorIs(t, err, ErrMetadataSchema)
	require.NotErrorIs(t, err, ErrInvalidConfig)
	require.Equal(t, ErrMetadataSchema.Error()+": detail", err.Error())
	require.False(t, strings.Contains(ErrMetadataSchema.Error(), "detail"))
}

func TestMetadataSchemaReadErrorMapsMissingSchemaCodes(t *testing.T) {
	for _, code := range []string{"42501", "3F000", "42883", "42P01"} {
		mapped := metadataSchemaReadError(&pgconn.PgError{Code: code, Message: `permission denied for schema "Secret Schema"`})
		require.ErrorIs(t, mapped, ErrMetadataSchema, code)
		require.NotContains(t, mapped.Error(), "Secret", code)
	}
	other := &pgconn.PgError{Code: "57014", Message: "canceling statement"}
	require.Same(t, other, metadataSchemaReadError(other))
	plain := errors.New("plain")
	require.Equal(t, plain, metadataSchemaReadError(plain))
}

func TestWrapGateReadKeepsBindingRefusals(t *testing.T) {
	refusal := &metadataSchemaError{detail: "refused"}
	require.Same(t, error(refusal), wrapGateRead(refusal))
	wrapped := wrapGateRead(errors.New("boom"))
	require.ErrorContains(t, wrapped, "postgres: read vector state: boom")
	require.NotErrorIs(t, wrapped, ErrMetadataSchema)
}

func TestResolvesMetadataSchema(t *testing.T) {
	client := &Client{metadataSchema: "Mixed Metadata"}
	same, other := "Mixed Metadata", "mixed metadata"
	require.True(t, client.resolvesMetadataSchema(&same, &same))
	require.False(t, client.resolvesMetadataSchema(&same, &other), "state in another schema")
	require.False(t, client.resolvesMetadataSchema(&other, &same), "gate in another schema")
	require.False(t, client.resolvesMetadataSchema(nil, &same), "unresolved gate")
	require.False(t, client.resolvesMetadataSchema(&same, nil), "unresolved state")
	require.False(t, client.resolvesMetadataSchema(nil, nil), "neither resolves")
}

func TestRequireCurrentSchemaRunsExistingHookFirst(t *testing.T) {
	var order []string
	hookErr := errors.New("existing hook refused")
	hook := requireCurrentSchema("meta", func(context.Context, *pgconn.PgConn) error {
		order = append(order, "existing")
		return hookErr
	})
	// The existing hook's failure ends the chain before the schema is read, so
	// no connection is needed.
	require.ErrorIs(t, hook(t.Context(), nil), hookErr)
	require.Equal(t, []string{"existing"}, order)
}

func TestMetadataNameQualifiesOnlyWhenBound(t *testing.T) {
	require.Equal(t, "vector_state", (&Client{}).metadataName("vector_state"))
	bound := &Client{GenerationLedger: GenerationLedger{prefix: `"Mixed Metadata".`}, metadataSchema: "Mixed Metadata"}
	require.Equal(t, `"Mixed Metadata".vector_state`, bound.metadataName("vector_state"))
	require.Equal(t, "Mixed Metadata", bound.MetadataSchema())
	require.Empty(t, (&Client{}).MetadataSchema())
	require.NoError(t, (&Client{}).CheckMetadataCorpus(t.Context()), "an unbound client needs no query")
}

func TestNewClientWithSchemaKeepsPoolOptionValidation(t *testing.T) {
	_, err := NewClientWithSchema(t.Context(), "host=127.0.0.1 port=1", "meta", func(config *pgxpool.Config) {
		config.HealthCheckPeriod = 0
	})
	require.ErrorIs(t, err, ErrInvalidConfig)
}
