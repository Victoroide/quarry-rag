package api_test

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/grantse2e"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGrantsPostgresReportsACredentialThatExpiresInTheDatabase(t *testing.T) {
	f := grantse2e.New(t, "postgres", (*pgstore.Client).ActivateDeletion)
	docs := f.Seed(t)
	path := "/documents/" + docs.First.ID
	for _, route := range []struct {
		action, method, path string
		body                 []byte
	}{
		{"document_list", http.MethodGet, "/documents", nil},
		{"document_list", http.MethodGet, "/documents?limit=2", nil},
		{"document_status", http.MethodGet, path, nil},
		{"file_sign", http.MethodGet, path + "/file", nil},
		{"ingest", http.MethodPost, "/ingest", []byte(`{"content":"Synthetic content.","document_id":"` + docs.First.ID + `"}`)},
	} {
		t.Run(route.action+" "+route.path, func(t *testing.T) {
			token := f.Sign(t, f.Owner, grantse2e.Audience, 3*time.Second).Token
			tx, err := f.Admin.Pool.Begin(t.Context())
			require.NoError(t, err)
			defer func() { require.NoError(t, tx.Rollback(t.Context())) }()
			_, err = tx.Exec(t.Context(), "LOCK TABLE documents IN ACCESS EXCLUSIVE MODE")
			require.NoError(t, err)

			resp := f.Raw(t, 1, route.method, route.path, f.ServiceToken, token, route.body)
			grantse2e.RequireDenied(t, resp, http.StatusUnauthorized, "unauthorized", "invalid or missing credentials")
			requireExpiryRecord(t, f, resp, route.action)
		})
	}
}

// The canceled statement gives its connection up. Here another caller takes that
// place in the full pool, so the record has to wait longer than the answer does.
func TestGrantsPostgresRecordsAnExpiredCredentialWhenThePoolIsFull(t *testing.T) {
	f := grantse2e.New(t, "postgres", (*pgstore.Client).ActivateDeletion)
	f.Seed(t)
	token := f.Sign(t, f.Owner, grantse2e.Audience, 3*time.Second).Token
	tx, err := f.Admin.Pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback(t.Context())) }()
	_, err = tx.Exec(t.Context(), "LOCK TABLE documents IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)

	answer := make(chan grantse2e.Response, 1)
	go func() { answer <- f.Raw(t, 1, http.MethodGet, "/documents?limit=2", f.ServiceToken, token, nil) }()
	require.Eventually(t, func() bool {
		var waiting bool
		err := f.Admin.Pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%grant_catalog_list_documents%')`).Scan(&waiting)
		return err == nil && waiting
	}, 2*time.Second, 5*time.Millisecond, "the listing waits for the table")

	// One caller more than the pool has room for: the last one waits in line
	// before the record and gets the connection that the listing gives up.
	pool := f.Serving[1].Pool
	hold, release := context.WithCancel(t.Context())
	defer release()
	var callers sync.WaitGroup
	defer callers.Wait()
	defer release()
	for range pool.Config().MaxConns {
		callers.Go(func() {
			conn, err := pool.Acquire(hold)
			if err != nil {
				assert.ErrorIs(t, err, context.Canceled)
				return
			}
			<-hold.Done()
			conn.Release()
		})
	}

	resp := <-answer
	grantse2e.RequireDenied(t, resp, http.StatusUnauthorized, "unauthorized", "invalid or missing credentials")
	require.Equal(t, pool.Config().MaxConns, pool.Stat().TotalConns(), "the pool is full when the answer comes")
	release()
	requireExpiryRecord(t, f, resp, "document_list")
}

// requireExpiryRecord waits for the record, which can be stored after the answer.
func requireExpiryRecord(t *testing.T, f *grantse2e.Fixture, resp grantse2e.Response, action string) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var outcomes []string
		require.NoError(c, f.Auditor.Pool.QueryRow(t.Context(), `SELECT array_agg(outcome || '/' || reason)
			FROM grant_catalog_security_audit WHERE request_id=$1 AND action=$2`,
			resp.Header.Get("X-Request-ID"), action).Scan(&outcomes))
		require.Equal(c, []string{"deny/credential_expired"}, outcomes)
	}, 15*time.Second, 10*time.Millisecond)
}
