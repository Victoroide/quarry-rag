package main

import (
	"testing"

	"github.com/Victoroide/quarry-rag/internal/config"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
)

// The command itself, not only reconcile, must hold the admission lock.
func TestReconcileCommandPausesUploads(t *testing.T) {
	pg, err := pgstore.NewClient(t.Context(), pgtest.Start(t))
	require.NoError(t, err)
	t.Cleanup(pg.Pool.Close)
	require.NoError(t, pg.RunMigrations(t.Context()))
	opts := options{Apply: true, Limit: 10, Page: 10}
	metadata := supersededWireMetadata(t, 0)
	var held []bool
	conn := supersededWireIndex(t, opts, func(method string, _ map[protowire.Number][]string) ([]byte, error) {
		switch method {
		case "/VectorService/List":
			return supersededWireList([]string{"untagged"}, "", ""), nil
		case "/VectorService/Fetch":
			return supersededWireFetch([]string{"untagged"}, "", nil, metadata), nil
		case supersededDeleteMethod:
			var locked bool
			queryErr := pg.Pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype='advisory' AND granted
				AND database=(SELECT oid FROM pg_database WHERE datname=current_database()))`).Scan(&locked)
			held = append(held, locked)
			return nil, queryErr
		}
		return nil, nil
	})
	require.NoError(t, reconcileIndex(t.Context(), &config.Config{}, conn, nil, pg, nil, nil, opts))
	require.Equal(t, []bool{true}, held)
}
