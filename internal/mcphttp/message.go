package mcphttp

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// maxBodyBytes covers the longest text that the API accepts for ingestion and
// the message around it.
const maxBodyBytes = 8 << 20

// A message takes many times its size in memory, so bodies above largeBodyBytes
// are handled one at a time. That is far more text than a model writes into one
// tool call.
const (
	largeBodyBytes = 256 << 10
	largeBodySlots = 1
)

const (
	// maxValues is more than any message that the API accepts can hold. Decoded,
	// a value takes many times the bytes that it has in the body.
	maxValues = 100_000
	// maxDepth is also more than any such message has.
	maxDepth = 32
)

// readMessage reads content, the body of r. It returns the body if that is one
// JSON-RPC request or notification, or writes the refusal and reports false. The
// SDK would quote the addresses of the connection when a body does not arrive,
// so it gets only complete bodies.
func readMessage(w http.ResponseWriter, r *http.Request, content io.ReadCloser) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, content, maxBodyBytes))
	var tooLarge *http.MaxBytesError
	var network net.Error
	switch {
	case errors.Is(err, errLargeBodies):
		overloaded(w, "too many concurrent large MCP requests")
		return nil, false
	case errors.As(err, &tooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, "validation", "request body exceeds maximum size")
		return nil, false
	case errors.As(err, &network) && network.Timeout():
		writeError(w, http.StatusRequestTimeout, "timeout", "request body not received in time")
		return nil, false
	case err != nil:
		writeError(w, http.StatusBadRequest, "validation", "request body could not be read")
		return nil, false
	}
	// The API refuses such text, but the SDK would replace its bytes on the way.
	if !utf8.Valid(body) {
		writeError(w, http.StatusBadRequest, "validation", "request body must be valid UTF-8")
		return nil, false
	}
	if bytes.HasPrefix(bytes.TrimLeft(body, " \t\r\n"), []byte("[")) {
		writeError(w, http.StatusBadRequest, "validation", "batches are not supported; send one message per request")
		return nil, false
	}
	switch values, depth := valuesIn(body); {
	case values > maxValues:
		writeError(w, http.StatusRequestEntityTooLarge, "validation", "request body holds too many values")
		return nil, false
	case depth > maxDepth:
		writeError(w, http.StatusBadRequest, "validation", "request body is nested too deeply")
		return nil, false
	}
	// The decoder of the SDK ignores what follows the first value.
	message, err := jsonrpc.DecodeMessage(body)
	request, ok := message.(*jsonrpc.Request)
	if err != nil || !ok || !json.Valid(body) {
		writeError(w, http.StatusBadRequest, "validation", "request body must be one JSON-RPC request or notification")
		return nil, false
	}
	// Only a handshake may come without the version. The SDK would take another
	// message for one of version 2025-03-26, which is not supported.
	if r.Header.Get("MCP-Protocol-Version") == "" && request.Method != "initialize" {
		refuse(w, http.StatusBadRequest, request.ID, mcp.CodeHeaderMismatch, "MCP-Protocol-Version header is required")
		return nil, false
	}
	// A subscription would hold its slot for as long as the caller likes, and
	// the tools never change.
	if request.Method == "subscriptions/listen" {
		refuse(w, http.StatusNotFound, request.ID, jsonrpc.CodeMethodNotFound, "subscriptions are not supported")
		return nil, false
	}
	return body, true
}

var errLargeBodies = errors.New("no slot for a large body")

// largeBody takes a slot once more than largeBodyBytes have arrived, before it
// passes them on. release frees the slot.
type largeBody struct {
	io.ReadCloser
	slots chan struct{}
	read  int
	held  bool
}

func (b *largeBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.read += n
	if b.read > largeBodyBytes && !b.held {
		select {
		case b.slots <- struct{}{}:
			b.held = true
		default:
			return 0, errLargeBodies
		}
	}
	return n, err
}

func (b *largeBody) release() {
	if b.held {
		<-b.slots
	}
}

// valuesIn counts the values of JSON objects and arrays, and the levels that they
// are nested in, without decoding them.
func valuesIn(body []byte) (count, depth int) {
	quoted, level := false, 0
	for i := 0; i < len(body); i++ {
		switch c := body[i]; {
		case quoted && c == '\\':
			i++
		case c == '"':
			quoted = !quoted
		case quoted:
		case c == ',':
			count++
		case c == '[' || c == '{':
			count++
			level++
			depth = max(depth, level)
		case c == ']' || c == '}':
			level--
		}
	}
	return count, depth
}

// refuse answers a decoded message with a JSON-RPC error.
func refuse(w http.ResponseWriter, status int, id jsonrpc.ID, code int64, message string) {
	answer, err := jsonrpc.EncodeMessage(&jsonrpc.Response{ID: id, Error: &jsonrpc.Error{Code: code, Message: message}})
	if err != nil {
		writeError(w, status, "validation", message)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(answer)
}
