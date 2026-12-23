package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// storedMetadataNumbers is what the service stores and returns. Every number in
// it changes when a 64-bit floating point value holds it.
const storedMetadataNumbers = `{"order":1234567890123456789,"ratio":0.12345678901234567891,"one":1.0,"price":10.50,"scale":1E5,"negative":-1234567890123456789,` +
	`"nested":{"id":9007199254740993,"deeper":{"ratio":3.14159265358979323846}},"list":[12345678901234567890.5,1.50,{"id":1234567890123456789},[9007199254740993]]}`

// numbersAsStored lists the text that each number must have in the answer.
var numbersAsStored = []string{
	`"order":1234567890123456789`,
	`"ratio":0.12345678901234567891`,
	`"one":1.0`,
	`"price":10.50`,
	`"scale":1E5`,
	`"negative":-1234567890123456789`,
	`"id":9007199254740993`,
	`"ratio":3.14159265358979323846`,
	`12345678901234567890.5`,
	`1.50`,
	`"id":1234567890123456789`,
	`[9007199254740993]`,
}

// numberService answers document reads with the stored metadata as raw text, so
// the test does not round a number before the client reads it.
func numberService(t *testing.T) *httptest.Server {
	t.Helper()
	document := `{"document_id":"` + mcpDeleteID + `","doc_type":"guide","collection":"","status":"completed","chunk_count":1,"file_name":null,"file_type":null,"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z","completed_at":null,"metadata":` + storedMetadataNumbers + `}`
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body := document
		if r.URL.Path == "/documents" {
			body = `{"documents":[` + document + `],"count":1,"next_after":null}`
		}
		_, err := io.WriteString(w, body)
		assert.NoError(t, err)
	}))
	t.Cleanup(s.Close)
	return s
}

// wireCall sends one tools/call request over a pair of pipes, as a client that
// speaks the protocol does, and returns the bytes of the line that answers it.
// The library of the test client is not involved, so the bytes are the ones
// that any client receives.
func wireCall(t *testing.T, cfg config, name string, arguments map[string]any) []byte {
	t.Helper()
	server, err := newServer(cfg)
	require.NoError(t, err)
	toServer, fromClient := io.Pipe()
	toClient, fromServer := io.Pipe()
	ctx, cancel := context.WithCancel(t.Context())
	session, err := server.Connect(ctx, &mcp.IOTransport{Reader: toServer, Writer: fromServer}, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		cancel()
		_ = fromClient.Close()
		_ = session.Close()
	})
	lines := bufio.NewScanner(toClient)
	lines.Buffer(make([]byte, 1<<20), 1<<20)
	send := func(message any) {
		encoded, err := json.Marshal(message)
		require.NoError(t, err)
		_, err = fromClient.Write(append(encoded, '\n'))
		require.NoError(t, err)
	}
	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{
		"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "wire", "version": "1"},
	}})
	require.True(t, lines.Scan(), "initialize")
	send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": name, "arguments": arguments}})
	require.True(t, lines.Scan(), "tools/call")
	return append([]byte(nil), lines.Bytes()...)
}

// answerParts splits the answer of a tool into the text block and the
// structured content, both as the bytes that were sent.
func answerParts(t *testing.T, line []byte) (text string, structured []byte) {
	t.Helper()
	var response struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			Structured json.RawMessage `json:"structuredContent"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(line, &response), string(line))
	require.Len(t, response.Result.Content, 1, string(line))
	return response.Result.Content[0].Text, response.Result.Structured
}

func TestGetDocumentAnswerHoldsMetadataNumbersAsStored(t *testing.T) {
	s := numberService(t)
	cfg := config{baseURL: s.URL, token: "synthetic-token", timeout: time.Second}
	line := wireCall(t, cfg, "quarry_get_document", map[string]any{"document_id": mcpDeleteID, "include_metadata": true, "include_incarnation": true})

	text, structured := answerParts(t, line)
	require.NotEmpty(t, structured)
	for _, stored := range numbersAsStored {
		assert.Contains(t, text, stored, "the text block")
		assert.Contains(t, string(structured), stored, "the structured content")
		assert.Contains(t, string(line), stored, "the line that was sent")
	}
	assert.JSONEq(t, text, string(structured), "both blocks carry the same answer")
	for _, lost := range []string{"1234567890123456800", "0.12345678901234568", "12345678901234567000", "9007199254740992"} {
		assert.NotContains(t, string(line), lost)
	}

	// The answer is still one object that validates against the advertised
	// schema, so a client that checks it accepts it.
	var body map[string]any
	require.NoError(t, json.Unmarshal(structured, &body))
	assert.IsType(t, map[string]any{}, body["metadata"])
	assert.Equal(t, mcpDeleteID, body["document_id"])
}

func TestGetDocumentAnswerWithoutMetadataStaysAsItWas(t *testing.T) {
	s := numberService(t)
	cfg := config{baseURL: s.URL, token: "synthetic-token", timeout: time.Second}
	for _, arguments := range []map[string]any{
		{"document_id": mcpDeleteID},
		{"document_id": mcpDeleteID, "include_metadata": false},
	} {
		line := wireCall(t, cfg, "quarry_get_document", arguments)
		text, structured := answerParts(t, line)
		assert.NotContains(t, text, "metadata")
		assert.NotContains(t, string(structured), "metadata")
	}
}

// The listing never carries metadata, so the option changes nothing there.
func TestListDocumentsAnswerStaysWithoutMetadata(t *testing.T) {
	s := numberService(t)
	cfg := config{baseURL: s.URL, token: "synthetic-token", timeout: time.Second}
	line := wireCall(t, cfg, "quarry_list_documents", map[string]any{"include_incarnation": true})
	text, structured := answerParts(t, line)
	assert.NotContains(t, text, "metadata")
	assert.NotContains(t, string(structured), "metadata")
	assert.Contains(t, text, mcpDeleteID)
}
