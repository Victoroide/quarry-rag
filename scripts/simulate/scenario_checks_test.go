package main

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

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
func fakeService(t *testing.T, answers map[string]canned) (ingestTransport, map[string]int) {
	t.Helper()
	counts := map[string]int{}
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
		var body io.ReadCloser = io.NopCloser(strings.NewReader(answer.body))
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
