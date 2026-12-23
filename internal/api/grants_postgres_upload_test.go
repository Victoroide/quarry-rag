package api_test

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"testing"

	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/grantse2e"
	"github.com/stretchr/testify/require"
)

// PostgreSQL refuses a file name that is not UTF-8 every time, so the caller must
// learn that the request is wrong instead of being asked to repeat it.
func TestGrantsPostgresRefusesAFileNameThatIsNotUTF8(t *testing.T) {
	f := grantse2e.New(t, "postgres", (*pgstore.Client).ActivateDeletion)
	upload := func(name string) grantse2e.Response {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		part, err := mw.CreateFormFile("file", name)
		require.NoError(t, err)
		_, err = part.Write([]byte("A short note about the archive."))
		require.NoError(t, err)
		require.NoError(t, mw.Close())
		token := f.Sign(t, f.Owner, grantse2e.Audience, grantse2e.TokenLifetime).Token
		return f.Raw(t, 1, http.MethodPost, "/ingest", f.ServiceToken, token, body.Bytes(), func(r *http.Request) {
			r.Header.Set("Content-Type", mw.FormDataContentType())
		})
	}
	refused := upload("r\xe9sum\xe9.txt")
	require.Equal(t, http.StatusBadRequest, refused.Status, string(refused.Body))
	require.JSONEq(t, `{"error":"validation","message":"file name must be valid UTF-8"}`, string(refused.Body))
	accepted := upload("résumé.txt")
	require.Equal(t, http.StatusAccepted, accepted.Status, string(accepted.Body))
}
