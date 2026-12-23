package client_test

import (
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResponseErrorKeepsTheCauseAndTheFields(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Request-ID", syntheticRequestID)
		_, err := io.WriteString(w, "<html>proxy</html>")
		assert.NoError(t, err)
	})
	_, err := c.GetDocument(t.Context(), "00000000-0000-4000-8000-000000000001")
	var responseErr *client.ResponseError
	require.ErrorAs(t, err, &responseErr)
	assert.Equal(t, http.StatusOK, responseErr.StatusCode)
	assert.Equal(t, "text/html", responseErr.ContentType)
	assert.Equal(t, syntheticRequestID, responseErr.RequestID)
	require.Error(t, responseErr.Unwrap())
	var apiErr *client.APIError
	assert.False(t, errors.As(err, &apiErr), "a success status is not an API error")
}

func TestResponseErrorTextWithoutDetails(t *testing.T) {
	assert.Equal(t, "cause (status 200, no usable content type)", (&client.ResponseError{StatusCode: 200, Err: errors.New("cause")}).Error())
	assert.Equal(t, "cause (status 502, content type text/html, request id-1)", (&client.ResponseError{StatusCode: 502, ContentType: "text/html", RequestID: "id-1", Err: errors.New("cause")}).Error())
}

func TestEmptyDocumentIDErrorIsRecognizable(t *testing.T) {
	c := newClient(t, func(http.ResponseWriter, *http.Request) { t.Error("an empty ID reached the service") })
	_, err := c.GetDocument(t.Context(), "")
	require.ErrorIs(t, err, client.ErrDocumentIDRequired)
	assert.Equal(t, "document ID is required", err.Error())
}
