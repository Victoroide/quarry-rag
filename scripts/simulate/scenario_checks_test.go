package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/api/handler"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// exitSignal replaces the process exit while a scenario runs under test.
type exitSignal struct{ code int }

// canned is one answer of the fake service: a status and body, or an error.
type canned struct {
	status int
	body   string
	err    error
	// readErr makes reading the body fail after the status line.
	readErr error
}

// failingBody returns its text, then the stated error.
type failingBody struct {
	text string
	err  error
	read bool
}

func (b *failingBody) Read(p []byte) (int, error) {
	if b.read {
		return 0, b.err
	}
	b.read = true
	return copy(p, b.text), nil
}

func (b *failingBody) Close() error { return nil }

// fakeService answers each "METHOD /path" with its canned reply and counts the
// requests it received. A request it has no answer for fails the test.
func fakeService(t *testing.T, answers map[string]canned) (transport ingestTransport, counts map[string]int) {
	t.Helper()
	counts = map[string]int{}
	return func(r *http.Request) (*http.Response, error) {
		key := r.Method + " " + r.URL.Path
		counts[key]++
		answer, found := answers[key]
		if !found {
			t.Errorf("unexpected request %s", key)
			return nil, errors.New("unexpected request " + key)
		}
		if answer.err != nil {
			return nil, answer.err
		}
		body := io.NopCloser(strings.NewReader(answer.body))
		if answer.readErr != nil {
			body = &failingBody{text: answer.body, err: answer.readErr}
		}
		return &http.Response{StatusCode: answer.status, Body: body}, nil
	}, counts
}

// runScenario runs one scenario against transport with the process exit
// replaced, and returns its single recorded result and whether it exited.
func runScenario(t *testing.T, transport ingestTransport, scenario func()) (scenarioResult, bool) {
	t.Helper()
	originalTransport, originalExit := http.DefaultTransport, exitProcess
	originalGuide, originalReport := guideID, reportID
	originalPassed, originalTotal, originalResults := passed, total, results
	t.Cleanup(func() {
		http.DefaultTransport, exitProcess = originalTransport, originalExit
		guideID, reportID = originalGuide, originalReport
		passed, total, results = originalPassed, originalTotal, originalResults
	})
	http.DefaultTransport = transport
	exitProcess = func(code int) { panic(exitSignal{code}) }
	passed, total, results = 0, 0, nil

	exited := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(exitSignal); !ok {
					panic(r)
				}
				exited = true
			}
		}()
		scenario()
	}()
	require.Len(t, results, 1)
	return results[0], exited
}

func TestDeleteScenarioRequiresTheFollowUpQuery(t *testing.T) {
	guide := uuid.NewString()
	other := uuid.NewString()
	deleteKey := "DELETE /documents/" + guide
	fileKey := "GET /documents/" + guide + "/file"
	deleted := canned{status: http.StatusOK, body: `{"deleted":true,"doc_id":"` + guide + `"}`}
	noFile := canned{status: http.StatusNotFound, body: `{"error":"not_found","message":"no file stored"}`}

	for _, tc := range []struct {
		name       string
		query      canned
		wantPass   bool
		wantReason []string
	}{
		{"other documents only", canned{status: 200, body: `{"answer":"a","chunks_used":1,"scored_chunks":[{"doc_id":"` + other + `","doc_type":"reference"}]}`}, true, nil},
		{"no chunks", canned{status: 200, body: `{"answer":"a","chunks_used":0,"scored_chunks":[]}`}, true, nil},
		{"deleted document still returned", canned{status: 200, body: `{"scored_chunks":[{"doc_id":"` + other + `"},{"doc_id":"` + guide + `"}]}`}, false, []string{"still in scored_chunks after delete", guide}},
		{"server error", canned{status: 500, body: `{"error":"internal error"}`}, false, []string{"post-delete query status=500, expected 200"}},
		{"forbidden", canned{status: 403, body: `{"error":"forbidden"}`}, false, []string{"post-delete query status=403, expected 200"}},
		{"transport error", canned{err: errors.New("connection reset")}, false, []string{"post-delete query failed", "connection reset"}},
		{"body read error wins over status", canned{status: 500, body: `{"error":`, readErr: errors.New("stream broken")}, false, []string{"post-delete query failed", "stream broken"}},
		{"scored chunks object", canned{status: 200, body: `{"scored_chunks":{"doc_id":"` + guide + `"}}`}, false, []string{"post-delete query status=200 body does not decode"}},
		{"not json", canned{status: 200, body: `upstream proxy page`}, false, []string{"post-delete query status=200 body does not decode"}},
		{"empty body", canned{status: 200}, false, []string{"post-delete query status=200 body does not decode"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport, counts := fakeService(t, map[string]canned{
				deleteKey:     deleted,
				fileKey:       noFile,
				"POST /query": tc.query,
			})
			result, exited := runScenario(t, transport, func() {
				guideID = guide
				scenario11()
			})
			require.Equal(t, 1, counts["POST /query"], "exactly one post-delete query")
			require.Equal(t, tc.wantPass, result.pass, "reason %q", result.reason)
			require.Equal(t, !tc.wantPass, exited)
			for _, want := range tc.wantReason {
				require.Contains(t, result.reason, want)
			}
			if tc.wantPass {
				require.Empty(t, result.reason)
			}
		})
	}
}

func TestPostDeleteQueryFailureReportsRequestErrorFirst(t *testing.T) {
	failure := postDeleteQueryFailure(&responseStatus{StatusCode: 500}, []byte(`{}`), errors.New("short read"), "doc")
	require.Contains(t, failure, "post-delete query failed")
	require.Contains(t, failure, "short read")
	require.Empty(t, postDeleteQueryFailure(&responseStatus{StatusCode: 200}, []byte(`{"scored_chunks":[]}`), nil, "doc"))
}

// undecodableQuery is a 200 query answer whose scored_chunks has the wrong JSON
// type while chunks_used and answer would satisfy the scenarios that use them.
const undecodableQuery = `{"answer":"The Cedar Archive guide covers Python and gRPC.","mode":"auto","chunks_used":2,"scored_chunks":{"doc_type":"other"}}`

func TestScenariosFailWhenTheBodyDoesNotDecode(t *testing.T) {
	guide, report := uuid.NewString(), uuid.NewString()
	query := canned{status: 200, body: undecodableQuery}
	for _, tc := range []struct {
		name     string
		scenario func()
		answers  map[string]canned
	}{
		{"health", scenario1, map[string]canned{"GET /health": {status: 200, body: `{"status":1}`}}},
		{"ingest reference", scenario2, map[string]canned{"POST /ingest": {status: 202, body: `{"document_id":7}`}}},
		{"ingest report", scenario3, map[string]canned{"POST /ingest": {status: 202, body: `{"document_id":7}`}}},
		{"filter reference", scenario5, map[string]canned{"POST /query": query}},
		{"filter report", scenario6, map[string]canned{"POST /query": query}},
		{"ranking", scenario7, map[string]canned{"POST /query": query}},
		{"related reports", scenario8, map[string]canned{"POST /query": query}},
		{"comparison", scenario9, map[string]canned{"POST /query": query}},
		{"delete", scenario11, map[string]canned{"DELETE /documents/" + guide: {status: 200, body: `{"deleted":"yes"}`}}},
		{"health state", scenario14, map[string]canned{"GET /health": {status: 200, body: `{"status":1}`}}},
		{"not json", scenario9, map[string]canned{"POST /query": {status: 200, body: `upstream proxy page`}}},
		{"empty", scenario5, map[string]canned{"POST /query": {status: 200}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport, _ := fakeService(t, tc.answers)
			result, exited := runScenario(t, transport, func() {
				guideID, reportID = guide, report
				tc.scenario()
			})
			require.True(t, exited)
			require.False(t, result.pass)
			require.Contains(t, result.reason, "status=")
			require.Contains(t, result.reason, "body does not decode")
		})
	}
}

// marshaled returns the JSON the server's own type produces.
func marshaled(t *testing.T, status int, v any) canned {
	t.Helper()
	body, err := json.Marshal(v)
	require.NoError(t, err)
	return canned{status: status, body: string(body)}
}

// serverQuery fills every optional field of the server's query response.
func serverQuery(t *testing.T, answer string, used int, chunks ...handler.ScoredChunkResponse) canned {
	t.Helper()
	rerank := 0.5
	for i := range chunks {
		chunks[i].Pages = []int{1, 2}
		chunks[i].RerankScore = &rerank
		chunks[i].Kind, chunks[i].Quality = "body", "high"
		chunks[i].TableIDs, chunks[i].RowIDs = []string{"t1"}, []string{"r1"}
		chunks[i].Excerpt, chunks[i].Truncated = i+1, true
	}
	return marshaled(t, 200, handler.QueryResponse{
		FinishReason:     "stop",
		Answer:           answer,
		Mode:             "auto",
		ChunksUsed:       used,
		ContextChunks:    used,
		ContextTokens:    100,
		CountMethod:      "estimate",
		ModelInputTokens: 120,
		EarlyExit:        true,
		StageTimings:     map[string]int64{"retrieve": 3},
		TokenUsage:       domain.TokenUsage{InputTokens: 1, OutputTokens: 2, TotalTokens: 3},
		ScoredChunks:     chunks,
		Citations:        []handler.CitationResponse{{Excerpt: 1, DocID: chunks0ID(chunks), Verified: true, Overlap: 0.9}},
		CitationCoverage: &handler.CitationCoverage{Sentences: 1, CitedSentences: 1},
	})
}

func chunks0ID(chunks []handler.ScoredChunkResponse) string {
	if len(chunks) == 0 {
		return ""
	}
	return chunks[0].DocID
}

func TestScenariosAcceptServerResponseBodies(t *testing.T) {
	guide, report, other := uuid.NewString(), uuid.NewString(), uuid.NewString()
	healthy := marshaled(t, 200, handler.HealthStatus{Status: "ok", Pinecone: "ok", Postgres: "ok", Neon: "ok", S3: "ok"})
	accepted := marshaled(t, 202, handler.IngestResponse{DocumentID: guide, Status: "processing"})
	chunk := func(id, docType string, score float64) handler.ScoredChunkResponse {
		return handler.ScoredChunkResponse{DocID: id, DocType: docType, Score: score, Text: "text"}
	}
	for _, tc := range []struct {
		name     string
		scenario func()
		answers  map[string]canned
	}{
		{"health", scenario1, map[string]canned{"GET /health": healthy}},
		{"ingest reference", scenario2, map[string]canned{"POST /ingest": accepted}},
		{"ingest report", scenario3, map[string]canned{"POST /ingest": accepted}},
		{"filter reference", scenario5, map[string]canned{"POST /query": serverQuery(t, "answer", 1, chunk(guide, "reference", 0.9))}},
		{"filter report", scenario6, map[string]canned{"POST /query": serverQuery(t, "answer", 1, chunk(report, "report", 0.9))}},
		{"ranking", scenario7, map[string]canned{"POST /query": serverQuery(t, "answer", 2, chunk(guide, "reference", 0.9), chunk(other, "reference", 0.4))}},
		{"related reports", scenario8, map[string]canned{"POST /query": serverQuery(t, "answer", 1, chunk(report, "report", 0.9))}},
		{"comparison", scenario9, map[string]canned{"POST /query": serverQuery(t, "answer", 2, chunk(guide, "reference", 0.9), chunk(report, "report", 0.8))}},
		{"delete", scenario11, map[string]canned{
			"DELETE /documents/" + guide:        marshaled(t, 200, handler.DeleteResponse{Deleted: true, DocID: guide}),
			"GET /documents/" + guide + "/file": marshaled(t, 404, handler.APIError{Error: "not_found", Message: "no file stored"}),
			"POST /query":                       serverQuery(t, "answer", 1, chunk(other, "reference", 0.7)),
		}},
		{"health state", scenario14, map[string]canned{"GET /health": healthy}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport, _ := fakeService(t, tc.answers)
			result, exited := runScenario(t, transport, func() {
				guideID, reportID = guide, report
				tc.scenario()
			})
			require.False(t, exited)
			require.True(t, result.pass, "reason %q", result.reason)
		})
	}
}
