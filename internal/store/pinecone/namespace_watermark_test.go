package pinecone

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type watermarkReply struct {
	status     int
	watermarks []string
	namespace  string
	hijack     bool
}

func watermarkServer(t *testing.T, reply watermarkReply, requests *atomic.Int32) *httptest.Server {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		assert.Equal(t, "/query", r.URL.Path)
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "2026-07", r.Header.Get("X-Pinecone-Api-Version"))
		var body map[string]any
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		assert.Equal(t, map[string]any{"namespace": "__default__", "vector": []any{1.0, 0.0, 0.0}, "topK": 1.0}, body,
			"the probe carries only the namespace, a non-zero vector of the index dimension and topK 1")
		if reply.hijack {
			conn, _, err := http.NewResponseController(w).Hijack()
			if assert.NoError(t, err) {
				_ = conn.Close()
			}
			return
		}
		for _, value := range reply.watermarks {
			w.Header().Add("x-pinecone-max-indexed-lsn", value)
		}
		if reply.status != 0 {
			w.WriteHeader(reply.status)
		}
		_, _ = fmt.Fprintf(w, `{"namespace":%q,"matches":[]}`, reply.namespace)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestNamespaceWatermark(t *testing.T) {
	for _, tt := range []struct {
		name      string
		reply     watermarkReply
		watermark uint64
		ok        bool
		throttled bool
		failed    bool
	}{
		{name: "watermark", reply: watermarkReply{watermarks: []string{"7"}, namespace: "__default__"}, watermark: 7, ok: true},
		{name: "zero watermark", reply: watermarkReply{watermarks: []string{"0"}, namespace: "__default__"}, ok: true},
		{name: "largest watermark", reply: watermarkReply{watermarks: []string{"18446744073709551615"}, namespace: "__default__"}, watermark: 18446744073709551615, ok: true},
		{name: "missing header", reply: watermarkReply{namespace: "__default__"}},
		{name: "duplicated header", reply: watermarkReply{watermarks: []string{"7", "7"}, namespace: "__default__"}},
		{name: "malformed header", reply: watermarkReply{watermarks: []string{"seven"}, namespace: "__default__"}},
		{name: "negative header", reply: watermarkReply{watermarks: []string{"-1"}, namespace: "__default__"}},
		{name: "overflowing header", reply: watermarkReply{watermarks: []string{"18446744073709551616"}, namespace: "__default__"}},
		{name: "other namespace", reply: watermarkReply{watermarks: []string{"7"}, namespace: "other"}},
		{name: "empty reply namespace", reply: watermarkReply{watermarks: []string{"7"}}},
		{name: "not found", reply: watermarkReply{status: http.StatusNotFound, watermarks: []string{"7"}, namespace: "__default__"}},
		{name: "gone", reply: watermarkReply{status: http.StatusGone, watermarks: []string{"7"}, namespace: "__default__"}},
		{name: "redirect", reply: watermarkReply{status: http.StatusTemporaryRedirect, watermarks: []string{"7"}, namespace: "__default__"}},
		{name: "throttled", reply: watermarkReply{status: http.StatusTooManyRequests, watermarks: []string{"7"}, namespace: "__default__"}, throttled: true, failed: true},
		{name: "server error", reply: watermarkReply{status: http.StatusInternalServerError, watermarks: []string{"7"}, namespace: "__default__"}, failed: true},
		{name: "unavailable", reply: watermarkReply{status: http.StatusServiceUnavailable, watermarks: []string{"7"}, namespace: "__default__"}, failed: true},
		{name: "connection dropped", reply: watermarkReply{hijack: true}, failed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var requests atomic.Int32
			c := visibilityClient(t, watermarkServer(t, tt.reply, &requests))
			c.dims = 3
			watermark, ok, err := c.NamespaceWatermark(t.Context(), "")
			require.Equal(t, int32(1), requests.Load(), "one query per read, never retried")
			require.Equal(t, tt.watermark, watermark)
			require.Equal(t, tt.ok, ok)
			if !tt.failed {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			require.Equal(t, tt.throttled, errors.Is(err, ErrWatermarkThrottled))
		})
	}
}

func TestNamespaceWatermarkKeepsNamedNamespace(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Namespace string `json:"namespace"`
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "tenant-a", body.Namespace)
		w.Header().Set("x-pinecone-max-indexed-lsn", "11")
		_, _ = fmt.Fprintf(w, `{"namespace":%q}`, body.Namespace)
	}))
	t.Cleanup(server.Close)
	c := visibilityClient(t, server)
	c.dims = 2
	watermark, ok, err := c.NamespaceWatermark(t.Context(), "tenant-a")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, uint64(11), watermark)
}

func TestNamespaceWatermarkWithoutPlaneOrDimension(t *testing.T) {
	var requests atomic.Int32
	server := watermarkServer(t, watermarkReply{watermarks: []string{"7"}, namespace: "__default__"}, &requests)
	for _, tt := range []struct {
		name   string
		client func() *Client
	}{
		{"no plane", func() *Client { return &Client{dims: 3, timeout: 1} }},
		{"no dimension", func() *Client { return visibilityClient(t, server) }},
		{"negative dimension", func() *Client { c := visibilityClient(t, server); c.dims = -1; return c }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			watermark, ok, err := tt.client().NamespaceWatermark(t.Context(), "ns")
			require.NoError(t, err)
			require.False(t, ok)
			require.Zero(t, watermark)
		})
	}
	require.Zero(t, requests.Load(), "nothing is sent without a plane and a dimension")
}

func TestNamespaceWatermarkHonorsCancellation(t *testing.T) {
	var requests atomic.Int32
	c := visibilityClient(t, watermarkServer(t, watermarkReply{watermarks: []string{"7"}, namespace: "__default__"}, &requests))
	c.dims = 3
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, ok, err := c.NamespaceWatermark(ctx, "")
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, ok)
	require.Zero(t, requests.Load())
}
