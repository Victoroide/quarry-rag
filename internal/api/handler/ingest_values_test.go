package handler

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestIngestIsBusyWhenItsRoomIsTaken(t *testing.T) {
	require.True(t, ingestValues.TryAcquire(maxIngestValueBytes))
	defer ingestValues.Release(maxIngestValueBytes)
	start := time.Now()
	ingestInBothModes(t, func(t *testing.T) *http.Request {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		t.Cleanup(cancel)
		return ownedJSON(t, `{"content":"`+ownedBody+`"}`).WithContext(ctx)
	}, func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, authorized int) {
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		require.JSONEq(t, `{"error":"busy","message":"too many concurrent ingestion requests"}`, rec.Body.String())
		require.Equal(t, "5", rec.Header().Get("Retry-After"))
		require.Empty(t, accepted)
		require.Zero(t, authorized)
	})
	require.Less(t, time.Since(start), ingestQueueTimeout, "a request without a client must not wait")
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		rec := httptest.NewRecorder()
		validationIngestHandler(&validationAcceptStore{})(rec, ownedJSON(t, `{"content":"a"}`))
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		require.Equal(t, 5*time.Second, time.Since(start))
	})
	// A refused body needs no room, and a query never does.
	rec := httptest.NewRecorder()
	validationIngestHandler(&validationAcceptStore{})(rec, ownedJSON(t, `{"other":1}`))
	requireLimitMessage(t, rec, `unknown field "other"`)
	rec = httptest.NewRecorder()
	validationQueryHandler(10)(rec, validationJSONRequest(t, "/query", `{"query":"a"}`))
	require.Equal(t, http.StatusOK, rec.Code)
}

// The largest request has room on its own, and every answer frees it.
func TestIngestRoomForOneRequest(t *testing.T) {
	metadata := `{"":[{"":1}` + strings.Repeat(`,{"":1}`, (rawMetadataLimit-14)/7) + `]}`
	require.LessOrEqual(t, len(metadata), rawMetadataLimit)
	for name, body := range map[string]string{
		"content":  `{"content":"` + strings.Repeat("a", domain.MaxContentBytes) + `"}`,
		"metadata": `{"content":"` + strings.Repeat("a", domain.MaxContentBytes) + `","metadata":` + metadata + `}`,
		"type":     `{"content":"` + strings.Repeat("a", 2000) + `","collection":1}`,
	} {
		t.Run(name, func(t *testing.T) {
			var req IngestRequest
			values, err := readJSONObject(strings.NewReader(body), &req)
			require.NoError(t, err)
			require.Less(t, values.size(), int64(maxIngestValueBytes)/2)
			allocated := allocatedBytes(func() { _ = values.decode(&req) })
			require.LessOrEqual(t, float64(allocated), 2*float64(values.size()))
			ingestInBothModes(t, func(t *testing.T) *http.Request { return ownedJSON(t, body) }, func(t *testing.T, rec *httptest.ResponseRecorder, _ []domain.AcceptRequest, _ int) {
				require.NotEqual(t, http.StatusServiceUnavailable, rec.Code)
				require.True(t, ingestValues.TryAcquire(maxIngestValueBytes), "room was not freed")
				ingestValues.Release(maxIngestValueBytes)
			})
		})
	}
}

// A client that has not sent its whole body takes no room from the others.
func TestUnfinishedBodiesTakeNoRoom(t *testing.T) {
	server := httptest.NewServer(validationIngestHandler(&validationAcceptStore{}))
	defer server.Close()
	body := `{"content":"` + strings.Repeat("a", domain.MaxContentBytes) + `"`
	var conns []net.Conn
	defer func() {
		for _, conn := range conns {
			_ = conn.Close()
		}
	}()
	for range 70 {
		conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", server.Listener.Addr().String())
		require.NoError(t, err)
		conns = append(conns, conn)
		_, err = fmt.Fprintf(conn, "POST /ingest HTTP/1.1\r\nHost: a\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body)+1, body)
		require.NoError(t, err)
	}
	time.Sleep(50 * time.Millisecond)
	require.True(t, ingestValues.TryAcquire(maxIngestValueBytes))
	ingestValues.Release(maxIngestValueBytes)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/ingest", strings.NewReader(body+"}"))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := server.Client().Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
}
