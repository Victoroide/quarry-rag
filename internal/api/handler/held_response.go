package handler

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/Victoroide/quarry-rag/internal/tracing"
)

// heldResponse keeps the response of an upload until the handler knows whether
// an object has to be removed afterwards. Headers go straight to the wrapped
// writer, so a handler sets them as usual.
type heldResponse struct {
	http.ResponseWriter
	code int
	body bytes.Buffer
}

// WriteHeader records the first status only, as net/http does.
func (h *heldResponse) WriteHeader(code int) {
	if h.code == 0 {
		h.code = code
	}
}

func (h *heldResponse) Write(p []byte) (int, error) {
	h.WriteHeader(http.StatusOK)
	return h.body.Write(p)
}

// send writes the held response. Nothing is written when the handler recorded
// no status. When more work follows, the response also goes out at once and
// complete: its length lets the client stop reading, and closing the connection
// keeps the client's next request from waiting for that work.
func (h *heldResponse) send(ctx context.Context, moreWork bool) {
	if h.code == 0 {
		return
	}
	if moreWork {
		h.Header().Set("Content-Length", strconv.Itoa(h.body.Len()))
		h.Header().Set("Connection", "close")
	}
	h.ResponseWriter.WriteHeader(h.code)
	_, err := h.ResponseWriter.Write(h.body.Bytes())
	if err == nil && moreWork {
		err = http.NewResponseController(h.ResponseWriter).Flush()
	}
	if err != nil {
		slog.ErrorContext(ctx, "write upload response", "error", tracing.ErrorForTelemetry(ctx, err))
	}
}
