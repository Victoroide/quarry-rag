package client_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const syntheticRequestID = "0190aaaa-bbbb-7ccc-8ddd-eeeeffff0001"

func TestAPIErrorTextNamesTheRequest(t *testing.T) {
	for _, tc := range []struct {
		name       string
		requestID  string
		extraction string
		want       string
		absent     []string
	}{
		{name: "request ID", requestID: syntheticRequestID, want: "503 overloaded: too many concurrent queries (request " + syntheticRequestID + ")"},
		{name: "request ID and extraction code", requestID: syntheticRequestID, extraction: "no_text", want: "503 overloaded: too many concurrent queries (extraction code no_text, request " + syntheticRequestID + ")"},
		{name: "extraction code only", extraction: "no_text", want: "503 overloaded: too many concurrent queries (extraction code no_text)"},
		{name: "neither", want: "503 overloaded: too many concurrent queries"},
		{name: "an ID that is not an ID", requestID: "abc def [forged log line]", want: "503 overloaded: too many concurrent queries", absent: []string{"abc", "forged"}},
		{name: "an ID that is too long", requestID: strings.Repeat("a", 129), want: "503 overloaded: too many concurrent queries", absent: []string{"aaaa"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
				if tc.requestID != "" {
					w.Header()["X-Request-ID"] = []string{tc.requestID}
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				body := map[string]string{"error": "overloaded", "message": "too many concurrent queries", "code": tc.extraction}
				writeJSON(t, w, body)
			})
			_, err := c.Query(t.Context(), client.QueryRequest{Query: "synthetic question"})
			var apiErr *client.APIError
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, tc.want, apiErr.Error())
			for _, text := range tc.absent {
				assert.NotContains(t, apiErr.Error(), text)
			}
			assert.Equal(t, tc.requestID, apiErr.RequestID, "the field keeps the header as it came")
		})
	}
}

func TestAPIErrorTextHoldsNoCredential(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Request-ID", "id-synthetic-token")
		w.WriteHeader(http.StatusBadGateway)
		writeJSON(t, w, map[string]string{"error": "extraction", "message": "failed", "code": "code-synthetic-token"})
	})
	_, err := c.Query(t.Context(), client.QueryRequest{Query: "synthetic question"})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "synthetic-token")
}

func TestStreamErrorTextNamesTheRequest(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Request-ID", syntheticRequestID)
		_, err := io.WriteString(w, "event: context\ndata: {}\n\nevent: error\ndata: {\"error\":\"model_failed\",\"message\":\"request to the model provider failed\"}\n\n")
		assert.NoError(t, err)
	})
	err := c.QueryStream(t.Context(), client.QueryRequest{Query: "archive"}, func(client.Event) error { return nil })
	var streamErr *client.StreamError
	require.ErrorAs(t, err, &streamErr)
	assert.Equal(t, "model_failed: request to the model provider failed (request "+syntheticRequestID+")", streamErr.Error())
	assert.Equal(t, syntheticRequestID, streamErr.RequestID)
	assert.Equal(t, "model_failed: request to the model provider failed", (&client.StreamError{Code: "model_failed", Message: "request to the model provider failed"}).Error())
}

func TestResponseThatIsNotJSONNamesStatusAndType(t *testing.T) {
	const page = "<html><body>private proxy page for ticket 4711</body></html>"
	c := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Request-ID", syntheticRequestID)
		_, err := io.WriteString(w, page)
		assert.NoError(t, err)
	})
	_, err := c.GetDocument(t.Context(), "00000000-0000-4000-8000-000000000001")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "decode response: ", "the earlier text stays at the start")
	assert.True(t, strings.HasSuffix(err.Error(), "(status 200, content type text/html, request "+syntheticRequestID+")"), err.Error())
	assert.NotContains(t, err.Error(), "proxy page")
	assert.NotContains(t, err.Error(), "4711")
}

func TestResponseTextHoldsNoCredentialOrParameter(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; owner=synthetic-token; charset=utf-8")
		_, err := io.WriteString(w, "not json")
		assert.NoError(t, err)
	})
	_, err := c.Query(t.Context(), client.QueryRequest{Query: "synthetic question"})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "synthetic-token")
	assert.NotContains(t, err.Error(), "owner")
	assert.Contains(t, err.Error(), "content type text/html")
}

func TestResponseWithoutContentTypeIsNamed(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header()["Content-Type"] = nil
		_, err := io.WriteString(w, "{} {}")
		assert.NoError(t, err)
	})
	_, err := c.Query(t.Context(), client.QueryRequest{Query: "synthetic question"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "response contains trailing data")
	assert.Contains(t, err.Error(), "status 200")
}

func TestStreamWithAnotherContentTypeNamesStatusAndType(t *testing.T) {
	for _, tc := range []struct{ header, want string }{
		{"text/html; charset=utf-8", "content type text/html"},
		{"", "no usable content type"},
	} {
		c := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Request-ID", syntheticRequestID)
			if tc.header != "" {
				w.Header().Set("Content-Type", tc.header)
			} else {
				w.Header()["Content-Type"] = nil
			}
			_, err := io.WriteString(w, "<html>private page</html>")
			assert.NoError(t, err)
		})
		err := c.QueryStream(t.Context(), client.QueryRequest{Query: "archive"}, func(client.Event) error { return nil })
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected stream Content-Type", "the earlier text stays at the start")
		assert.Contains(t, err.Error(), "status 200")
		assert.Contains(t, err.Error(), tc.want)
		assert.Contains(t, err.Error(), syntheticRequestID)
		assert.NotContains(t, err.Error(), "private page")
	}
}

func TestStreamProtocolErrorsNameTheRequest(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       string
		is         error
	}{
		{"broken event", "event: context\ndata: {\n\n", "invalid query event JSON", nil},
		{"missing context", "event: done\ndata: {}\n\n", "query context event is missing", nil},
		{"early end", "event: context\ndata: {}\n\n", "read query stream: unexpected EOF", io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("X-Request-ID", syntheticRequestID)
				_, err := io.WriteString(w, tc.body)
				assert.NoError(t, err)
			})
			err := c.QueryStream(t.Context(), client.QueryRequest{Query: "archive"}, func(client.Event) error { return nil })
			require.Error(t, err)
			assert.True(t, strings.HasPrefix(err.Error(), tc.want), err.Error())
			assert.True(t, strings.HasSuffix(err.Error(), "(status 200, content type text/event-stream, request "+syntheticRequestID+")"), err.Error())
			if tc.is != nil {
				require.ErrorIs(t, err, tc.is)
			}
		})
	}
}

func TestStreamCallbackErrorIsReturnedUnchanged(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, err := io.WriteString(w, "event: context\ndata: {}\n\n")
		assert.NoError(t, err)
	})
	failed := errors.New("stop reading")
	err := c.QueryStream(t.Context(), client.QueryRequest{Query: "archive"}, func(client.Event) error { return failed })
	require.Equal(t, failed, err)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	err = c.QueryStream(canceled, client.QueryRequest{Query: "archive"}, func(client.Event) error { return nil })
	require.ErrorIs(t, err, context.Canceled)
}

func TestEmptyDocumentIDIsRefusedBeforeTheRequest(t *testing.T) {
	var calls atomic.Int32
	c := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNotFound)
	})
	const incarnation = "00000000-0000-4000-8000-000000000002"
	for name, call := range map[string]func() error{
		"GetDocument":                                  func() error { _, err := c.GetDocument(t.Context(), ""); return err },
		"GetDocumentWithPDFCoverage":                   func() error { _, err := c.GetDocumentWithPDFCoverage(t.Context(), ""); return err },
		"GetDocumentWithIndexVisibility":               func() error { _, err := c.GetDocumentWithIndexVisibility(t.Context(), ""); return err },
		"GetDocumentWithIndexVisibilityAndPDFCoverage": func() error { _, err := c.GetDocumentWithIndexVisibilityAndPDFCoverage(t.Context(), ""); return err },
		"GetDocumentWithOptions": func() error {
			_, err := c.GetDocumentWithOptions(t.Context(), "", client.DocumentOptions{})
			return err
		},
		"GetDocumentWithIncarnation":               func() error { _, err := c.GetDocumentWithIncarnation(t.Context(), ""); return err },
		"GetDocumentWithIncarnationAndPDFCoverage": func() error { _, err := c.GetDocumentWithIncarnationAndPDFCoverage(t.Context(), ""); return err },
		"DeleteDocument":                           func() error { _, err := c.DeleteDocument(t.Context(), ""); return err },
		"DeleteDocumentIncarnation":                func() error { _, err := c.DeleteDocumentIncarnation(t.Context(), "", incarnation); return err },
		"ReleaseHeldOfflineDeletion":               func() error { _, err := c.ReleaseHeldOfflineDeletion(t.Context(), "", incarnation); return err },
		"DocumentFileURL":                          func() error { _, err := c.DocumentFileURL(t.Context(), ""); return err },
		"DocumentText":                             func() error { _, err := c.DocumentText(t.Context(), ""); return err },
		"GetEvaluationFixture":                     func() error { _, err := c.GetEvaluationFixture(t.Context(), ""); return err },
		"DeleteEvaluationFixture":                  func() error { _, err := c.DeleteEvaluationFixture(t.Context(), ""); return err },
	} {
		t.Run(name, func(t *testing.T) {
			err := call()
			require.Error(t, err)
			var apiErr *client.APIError
			require.False(t, errors.As(err, &apiErr), "no request was sent, so there is no API error")
		})
	}
	assert.Zero(t, calls.Load(), "an empty ID must not reach the service")
	_, err := c.GetDocument(t.Context(), " ")
	var apiErr *client.APIError
	require.ErrorAs(t, err, &apiErr, "only an empty ID is refused by the client")
	assert.EqualValues(t, 1, calls.Load())
}

func TestResponseTextKeepsOnlyAPlainMediaType(t *testing.T) {
	for _, header := range []string{"text/ht*ml", "te*xt/html", strings.Repeat("a", 129) + "/html", "text/html/extra", "text"} {
		c := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", header)
			_, err := io.WriteString(w, "not json")
			assert.NoError(t, err)
		})
		_, err := c.Query(t.Context(), client.QueryRequest{Query: "synthetic question"})
		require.Error(t, err, header)
		assert.Contains(t, err.Error(), "no usable content type", header)
		assert.NotContains(t, err.Error(), "ht*ml", header)
		assert.NotContains(t, err.Error(), "aaaa", header)
	}
}
