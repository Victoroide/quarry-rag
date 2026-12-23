package handler

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// pausedBody signals its first read and returns the body only when resumed.
type pausedBody struct {
	started chan struct{}
	resume  chan error
	body    io.Reader
	begun   bool
}

func pauseBody(r *http.Request) *pausedBody {
	paused := &pausedBody{started: make(chan struct{}), resume: make(chan error, 1), body: r.Body}
	r.Body = paused
	return paused
}

func (b *pausedBody) Read(p []byte) (int, error) {
	if !b.begun {
		b.begun = true
		close(b.started)
		if err := <-b.resume; err != nil {
			return 0, err
		}
	}
	return b.body.Read(p)
}

func (b *pausedBody) Close() error { return nil }

func TestOwnedUploadsOfOnePrincipalUseEverySlot(t *testing.T) {
	h := newOwnedHarness(t, WithUploadLimiter(extractor.NewLimiter(2, 0)))
	first := ownedUpload(t, false, []byte(ownedBody))
	paused := pauseBody(first)
	done := make(chan *httptest.ResponseRecorder)
	go func() { done <- h.serve(first) }()
	<-paused.started
	rec := h.serve(ownedUpload(t, false, []byte(ownedBody)))
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	paused.resume <- nil
	require.Equal(t, http.StatusAccepted, (<-done).Code)
}

func TestOwnedUploadShareIsPerPrincipal(t *testing.T) {
	h := newOwnedHarness(t, WithUploadLimiter(extractor.NewLimiter(3, 0)))
	expires := time.Now().Add(time.Minute)
	other := domain.Principal{ID: h.principal.ID, TenantID: uuid.NewString()}
	rec := h.serveAs(ownedUpload(t, false, []byte(ownedBody)), other, expires)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	paused := make([]*pausedBody, 2)
	done := make(chan *httptest.ResponseRecorder)
	for i := range paused {
		r := ownedUpload(t, false, []byte(ownedBody))
		paused[i] = pauseBody(r)
		go func() { done <- h.serveAs(r, h.principal, expires) }()
		<-paused[i].started
	}

	over := ownedUpload(t, false, []byte(ownedBody))
	unread := pauseBody(over)
	unread.resume <- nil
	rec = h.serve(over)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Equal(t, "5", rec.Header().Get("Retry-After"))
	require.JSONEq(t, `{"error":"busy","message":"too many concurrent uploads"}`, rec.Body.String())
	require.False(t, unread.begun, "the body of a refused upload is not read")

	rec = h.serveAs(ownedUpload(t, false, []byte(ownedBody)), other, expires)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	require.Len(t, h.store.accepted, 2)
	require.Equal(t, other, h.store.accepted[1].Owner.Principal)

	for _, body := range paused {
		body.resume <- nil
		require.Equal(t, http.StatusAccepted, (<-done).Code)
	}
}

func TestOwnedUploadShareIsReleased(t *testing.T) {
	h := newOwnedHarness(t, WithUploadLimiter(extractor.NewLimiter(2, 0)))
	upload := func() *http.Request { return ownedUpload(t, false, []byte(ownedBody)) }
	other := domain.Principal{ID: uuid.NewString(), TenantID: h.principal.TenantID}
	require.Equal(t, http.StatusAccepted, h.serveAs(upload(), other, time.Now().Add(time.Minute)).Code)
	for _, tc := range []struct {
		name string
		run  func(t *testing.T)
	}{
		{"success", func(t *testing.T) {
			require.Equal(t, http.StatusAccepted, h.serve(upload()).Code)
		}},
		{"refused", func(t *testing.T) {
			h.store.forbidden = true
			defer func() { h.store.forbidden = false }()
			require.Equal(t, http.StatusForbidden, h.serve(upload()).Code)
		}},
		{"unreadable body", func(t *testing.T) {
			r := upload()
			pauseBody(r).resume <- errors.New("connection reset")
			require.Equal(t, http.StatusBadRequest, h.serve(r).Code)
		}},
		{"canceled request", func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			r := upload().WithContext(ctx)
			body := pauseBody(r)
			done := make(chan int, 1)
			go func() { done <- h.serve(r).Code }()
			<-body.started
			cancel()
			body.resume <- context.Canceled
			require.Equal(t, http.StatusBadRequest, <-done)
		}},
		{"panic", func(t *testing.T) {
			h.store.onAccept = func(int) { panic("acceptance") }
			defer func() { h.store.onAccept = nil }()
			require.Panics(t, func() { h.serve(upload()) })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.run(t)
			rec := h.serve(upload())
			require.Equal(t, http.StatusAccepted, rec.Code, "the next upload has its share again: %s", rec.Body.String())
		})
	}
}

func TestServiceUploadsUseEverySlot(t *testing.T) {
	handler := IngestHandler(nil, nil, nil, 20<<20, WithUploadLimiter(extractor.NewLimiter(2, 0)))
	serve := func(r *http.Request) int {
		rec := httptest.NewRecorder()
		handler(rec, r)
		return rec.Code
	}
	done := make(chan int)
	paused := make([]*pausedBody, 2)
	for i := range paused {
		r, body := uploadRequest(t)
		r.Body = io.NopCloser(bytes.NewReader(body.Bytes()))
		paused[i] = pauseBody(r)
		go func() { done <- serve(r) }()
		select {
		case <-paused[i].started:
		case code := <-done:
			t.Fatalf("upload %d was refused with %d", i+1, code)
		}
	}
	r, _ := uploadRequest(t)
	require.Equal(t, http.StatusServiceUnavailable, serve(r))
	for _, body := range paused {
		body.resume <- errors.New("connection reset")
		require.Equal(t, http.StatusBadRequest, <-done)
	}
}
