package api_test

import (
	"net/http"
	"testing"
	"time"

	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/grantse2e"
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
			var outcomes []string
			require.NoError(t, f.Auditor.Pool.QueryRow(t.Context(), `SELECT array_agg(outcome || '/' || reason)
				FROM grant_catalog_security_audit WHERE request_id=$1 AND action=$2`,
				resp.Header.Get("X-Request-ID"), route.action).Scan(&outcomes))
			require.Equal(t, []string{"deny/credential_expired"}, outcomes)
		})
	}
}
