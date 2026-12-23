package handler

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api/middleware"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

const (
	readTimeoutMessage = "request body not received within HTTP_READ_TIMEOUT; send it faster or ask the operator to raise HTTP_READ_TIMEOUT"
	// serverReadTimeout is the read timeout of the real servers of these tests.
	serverReadTimeout = 400 * time.Millisecond
	// slowBodyDelay is longer than that, so a body that waits this long is late.
	slowBodyDelay = 3 * serverReadTimeout
)

// lateBody returns its first half at once and its second half after a delay.
type lateBody struct {
	first, second []byte
	delay         time.Duration
}

func (b *lateBody) Read(p []byte) (int, error) {
	if len(b.first) == 0 {
		if len(b.second) == 0 {
			return 0, io.EOF
		}
		time.Sleep(b.delay)
		b.first, b.second = b.second, nil
	}
	n := copy(p, b.first)
	b.first = b.first[n:]
	return n, nil
}

// request describes a request that the real server of a test receives.
type request struct {
	contentType string
	body        []byte
}

func jsonRequestBody(body string) request { return request{"application/json", []byte(body)} }

func formBody(t *testing.T, data []byte, fields ...uploadPart) request {
	t.Helper()
	r := ownedUpload(t, true, data, fields...)
	body, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	return request{r.Header.Get("Content-Type"), body}
}

// answer is what a server replied.
type answer struct {
	status int
	body   string
}

// send posts the request to the server, with its second half late by the delay.
func (q request) send(t *testing.T, server *httptest.Server, path string, delay time.Duration) answer {
	t.Helper()
	half := len(q.body) / 2
	body := &lateBody{first: q.body[:half], second: q.body[half:], delay: delay}
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+path, body)
	require.NoError(t, err)
	r.ContentLength = int64(len(q.body))
	r.Header.Set("Content-Type", q.contentType)
	resp, err := server.Client().Do(r)
	require.NoError(t, err)
	defer func() { require.NoError(t, resp.Body.Close()) }()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return answer{resp.StatusCode, string(data)}
}

// startServer starts a real server whose read timeout is short.
func startServer(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(h)
	server.Config.ReadTimeout = serverReadTimeout
	server.Start()
	t.Cleanup(server.Close)
	return server
}

// ingestServers serves POST /ingest in service mode and in grants mode.
func ingestServers(t *testing.T, check func(t *testing.T, server *httptest.Server, accepted func() int)) {
	t.Helper()
	t.Run("service", func(t *testing.T) {
		store := &validationAcceptStore{}
		check(t, startServer(t, validationIngestHandler(store)), func() int { return len(store.accepted) })
	})
	t.Run("grants", func(t *testing.T) {
		owned := newOwnedHarness(t)
		grants := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			subject := middleware.VerifiedSubject{Principal: owned.principal, ExpiresAt: time.Now().Add(time.Minute)}
			owned.handler(w, r.WithContext(middleware.ContextWithSubject(r.Context(), subject)))
		})
		check(t, startServer(t, grants), func() int { return len(owned.store.accepted) })
	})
}

func TestSlowRequestBodiesAreAnsweredWithATimeout(t *testing.T) {
	file := []byte(strings.Repeat("A document that arrives late. ", 40))
	json := `{"content":"` + strings.Repeat("A document that arrives late. ", 40) + `"}`
	for _, tc := range []struct {
		name string
		body func(*testing.T) request
	}{
		{"a JSON document", func(*testing.T) request { return jsonRequestBody(json) }},
		{"a form", func(t *testing.T) request { return formBody(t, file) }},
	} {
		t.Run("ingest "+tc.name, func(t *testing.T) {
			ingestServers(t, func(t *testing.T, server *httptest.Server, accepted func() int) {
				late := tc.body(t).send(t, server, "/ingest", slowBodyDelay)
				require.Equal(t, http.StatusRequestTimeout, late.status)
				require.JSONEq(t, `{"error":"timeout","message":"`+readTimeoutMessage+`"}`, late.body)
				require.Zero(t, accepted(), "a body that did not arrive is never accepted")

				inTime := tc.body(t).send(t, server, "/ingest", 0)
				require.Equal(t, http.StatusAccepted, inTime.status, inTime.body)
				require.Equal(t, 1, accepted())
			})
		})
	}
	t.Run("query", func(t *testing.T) {
		query := jsonRequestBody(`{"query":"` + strings.Repeat("a late question ", 20) + `"}`)
		server := startServer(t, validationQueryHandler(10))
		late := query.send(t, server, "/query", slowBodyDelay)
		require.Equal(t, http.StatusRequestTimeout, late.status)
		require.JSONEq(t, `{"error":"timeout","message":"`+readTimeoutMessage+`"}`, late.body)

		inTime := query.send(t, server, "/query", 0)
		require.Equal(t, http.StatusOK, inTime.status, inTime.body)
	})
}

func TestBrokenRequestBodiesKeepTheirAnswerWhenTheyAreInTime(t *testing.T) {
	ingestServers(t, func(t *testing.T, server *httptest.Server, accepted func() int) {
		broken := jsonRequestBody(`{"content":`).send(t, server, "/ingest", 0)
		require.Equal(t, http.StatusBadRequest, broken.status)
		require.JSONEq(t, `{"error":"validation","message":"invalid JSON body"}`, broken.body)

		form := request{"multipart/form-data; boundary=xyz", []byte("not a form")}.send(t, server, "/ingest", 0)
		require.Equal(t, http.StatusBadRequest, form.status)
		require.JSONEq(t, `{"error":"validation","message":"request body is not a valid multipart form"}`, form.body)
		require.Zero(t, accepted())
	})
}

// failingBody returns what it has, and then the error.
type failingBody struct {
	data []byte
	err  error
}

func (b *failingBody) Read(p []byte) (int, error) {
	if len(b.data) == 0 {
		return 0, b.err
	}
	n := copy(p, b.data)
	b.data = b.data[n:]
	return n, nil
}

func TestRequestBodyThatEndsEarlyKeepsItsAnswer(t *testing.T) {
	file := ownedUpload(t, true, []byte(ownedBody))
	whole, err := io.ReadAll(file.Body)
	require.NoError(t, err)
	formType := file.Header.Get("Content-Type")
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "the client left", err: io.ErrUnexpectedEOF},
		{name: "the connection was reset", err: errors.New("read tcp: connection reset by peer")},
		{name: "the request was canceled", err: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ingestInBothModes(t, func(t *testing.T) *http.Request {
				r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/ingest", &failingBody{data: []byte(`{"content":"a text`), err: tc.err})
				r.Header.Set("Content-Type", "application/json")
				return r
			}, func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, _ int) {
				requireAPIError(t, rec, http.StatusBadRequest, "validation", "invalid JSON body")
				require.Empty(t, accepted)
			})
			ingestInBothModes(t, func(t *testing.T) *http.Request {
				r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/ingest", &failingBody{data: whole[:len(whole)/2], err: tc.err})
				r.Header.Set("Content-Type", formType)
				return r
			}, func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, _ int) {
				requireAPIError(t, rec, http.StatusBadRequest, "validation", "request body is not a valid multipart form")
				require.Empty(t, accepted)
			})
		})
	}
}

// deadlineError is what a read that passes the deadline of its connection returns.
var deadlineError = &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}

// TestAStallAnywhereInABodyIsATimeout stops each body at every byte, so that the
// parsers meet the deadline in a field name, a part header and a boundary too.
func TestAStallAnywhereInABodyIsATimeout(t *testing.T) {
	form := formBody(t, []byte(ownedBody), uploadPart{"collection", "docs"})
	document := jsonRequestBody(`{"content":"` + ownedBody + `","metadata":{"a":[1,2]},"collection":"docs"}`)
	for _, tc := range []struct {
		name string
		path string
		body request
	}{{"form", "/ingest", form}, {"JSON", "/ingest", document}} {
		t.Run(tc.name, func(t *testing.T) {
			for stop := range len(tc.body.body) {
				ingestInBothModes(t, func(t *testing.T) *http.Request {
					r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.path, &failingBody{data: tc.body.body[:stop], err: deadlineError})
					r.Header.Set("Content-Type", tc.body.contentType)
					return r
				}, func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, _ int) {
					require.Equal(t, http.StatusRequestTimeout, rec.Code, "stopped at byte %d: %s", stop, rec.Body.String())
					requireAPIError(t, rec, http.StatusRequestTimeout, "timeout", readTimeoutMessage)
					require.Empty(t, accepted)
				})
			}
		})
	}
	t.Run("query", func(t *testing.T) {
		body := `{"query":"What is in the archive?","max_chunks":3,"collection":"docs"}`
		for stop := range len(body) {
			rec := httptest.NewRecorder()
			r := validationJSONRequest(t, "/query", "")
			r.Body = io.NopCloser(&failingBody{data: []byte(body[:stop]), err: deadlineError})
			validationQueryHandler(10)(rec, r)
			requireAPIError(t, rec, http.StatusRequestTimeout, "timeout", readTimeoutMessage)
		}
	})
}

func TestAnUploadThatIsTooLargeIsNotATimeout(t *testing.T) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", "notes.txt")
	require.NoError(t, err)
	_, err = part.Write(bytes.Repeat([]byte("x"), 2<<20))
	require.NoError(t, err)
	require.NoError(t, mw.Close())
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/ingest", &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	validationIngestHandler(&validationAcceptStore{})(rec, r)
	requireAPIError(t, rec, http.StatusRequestEntityTooLarge, "validation", "request body exceeds maximum upload size")
}
