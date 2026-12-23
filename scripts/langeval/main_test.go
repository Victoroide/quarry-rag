package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLanguageMatchesQuestion(t *testing.T) {
	for _, tt := range []struct {
		language, answer string
		want             bool
	}{
		{"en", "The archive is available for research and provides the following documents.", true},
		{"es", "Los documentos del archivo contienen información sobre los sistemas disponibles.", true},
		{"en", "Los documentos del archivo contienen información sobre los sistemas disponibles.", false},
		{"es", "The archive is available for research and provides the following documents.", false},
		{"en", "", false},
	} {
		if got := languageMatches(tt.language, tt.answer); got != tt.want {
			t.Errorf("%s: %q got %v", tt.language, tt.answer, got)
		}
	}
}

func TestPercentileIsNearestRank(t *testing.T) {
	ascending := func(n int) []int64 {
		values := make([]int64, n)
		for i := range values {
			values[i] = int64(i + 1)
		}
		return values
	}
	for _, tt := range []struct {
		n    int
		p    float64
		want int64
	}{
		{15, 0.95, 15},
		{15, 0.50, 8},
		{20, 0.95, 19},
		{4, 0.50, 2},
		{100, 0.95, 95},
		{1, 0.95, 1},
		{1, 0.50, 1},
		{2, 0.95, 2},
		{0, 0.95, 0},
	} {
		require.Equal(t, tt.want, percentile(ascending(tt.n), tt.p), "n=%d p=%v", tt.n, tt.p)
	}
}

func TestLatencyStatsCountOnlyAnsweredQueries(t *testing.T) {
	results := []result{
		{HTTPStatus: 200, LatencyMS: 100},
		{HTTPStatus: 200, LatencyMS: 300},
		{HTTPStatus: 0, LatencyMS: 1, Err: "connection refused"},
		{HTTPStatus: 401, LatencyMS: 2, Err: "HTTP 401"},
		{HTTPStatus: 500, LatencyMS: 3},
	}
	avg, p50, p95 := latencyStats(results)
	require.Equal(t, [3]int64{200, 100, 300}, [3]int64{avg, p50, p95})
	avg, p50, p95 = latencyStats(results[2:])
	require.Equal(t, [3]int64{0, 0, 0}, [3]int64{avg, p50, p95})
}

func TestSelectQueries(t *testing.T) {
	all, err := selectQueries("")
	require.NoError(t, err)
	require.Len(t, all, len(evalSet))

	slow, err := selectQueries("slow")
	require.NoError(t, err)
	require.Len(t, slow, len(slowSet))

	some, err := selectQueries("Q13, Q01,Q13")
	require.NoError(t, err)
	require.Equal(t, []string{"Q01", "Q13"}, []string{some[0].ID, some[1].ID})

	for _, filter := range []string{"Q99", "Q01,Q99", "q01", "Q01,,Q02", ","} {
		_, err := selectQueries(filter)
		require.ErrorContains(t, err, "unknown query ID", filter)
	}
}

// answerServer serves every query with the given answer, except for the IDs in
// refused, which it recognizes by their text, and counts the requests.
func answerServer(t *testing.T, answer string, refused ...string) (string, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var in struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		for _, text := range refused {
			if in.Query == text {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"internal","message":"model unavailable"}`))
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"answer": answer, "mode": "local", "chunks_used": 2})
	}))
	t.Cleanup(server.Close)
	return server.URL, &requests
}

func deadAddress(t *testing.T) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	return "http://" + address
}

func execute(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = run(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestRunFailsWhenTheServiceIsStopped(t *testing.T) {
	dir := t.TempDir()
	code, stdout, stderr := execute(t, "-tag", "after", "-set", "Q01,Q02", "-base", deadAddress(t), "-out", dir)
	require.Equal(t, 1, code)
	require.Contains(t, stderr, "[after] Q01: ")
	require.Contains(t, stderr, "[after] Q02: ")
	require.Contains(t, stderr, "connect")
	require.Contains(t, stderr, "no query was answered")
	require.Contains(t, stdout, "Failed=2")
	require.Contains(t, stdout, "Grounded=not measured")
	require.NoFileExists(t, filepath.Join(dir, "eval-after.json"), "an empty run must not replace a stored report")
}

func TestRunKeepsTheStoredReportWhenNothingIsAnswered(t *testing.T) {
	dir := t.TempDir()
	url, _ := answerServer(t, "Los documentos del archivo contienen información sobre los sistemas disponibles.")
	code, _, _ := execute(t, "-tag", "baseline", "-set", "Q01", "-base", url, "-out", dir)
	require.Zero(t, code)
	stored, err := loadReport(filepath.Join(dir, "eval-baseline.json"))
	require.NoError(t, err)

	code, _, _ = execute(t, "-tag", "baseline", "-set", "Q01", "-base", deadAddress(t), "-out", dir)
	require.Equal(t, 1, code)
	after, err := loadReport(filepath.Join(dir, "eval-baseline.json"))
	require.NoError(t, err)
	require.Equal(t, stored, after)
}

func TestRunNamesTheStatusAndMessageOfARefusal(t *testing.T) {
	dir := t.TempDir()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized","message":"invalid or missing credentials"}`))
	}))
	t.Cleanup(server.Close)
	code, _, stderr := execute(t, "-set", "Q01", "-base", server.URL, "-out", dir)
	require.Equal(t, 1, code)
	require.Contains(t, stderr, "HTTP 401 unauthorized: invalid or missing credentials")
}

func TestRunReportsARedirectAsTheAnswer(t *testing.T) {
	var forwarded atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { forwarded.Add(1) }))
	t.Cleanup(other.Close)
	named := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	t.Cleanup(named.Close)
	code, _, stderr := execute(t, "-set", "Q01", "-base", named.URL+"/", "-out", t.TempDir())
	require.Equal(t, 1, code)
	require.Contains(t, stderr, "Q01: HTTP 307")
	require.Zero(t, forwarded.Load())
}

func TestRunFailsWhenTheAnswerDoesNotDecode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("<html>gateway</html>"))
	}))
	t.Cleanup(server.Close)
	code, _, stderr := execute(t, "-set", "Q01", "-base", server.URL, "-out", t.TempDir())
	require.Equal(t, 1, code)
	require.Contains(t, stderr, "decode response")
}

func TestRunFailsWhenEveryAnswerIsEmpty(t *testing.T) {
	url, _ := answerServer(t, "")
	dir := t.TempDir()
	code, _, stderr := execute(t, "-set", "Q01,Q02", "-base", url, "-out", dir)
	require.Equal(t, 1, code)
	require.Contains(t, stderr, "no query was answered")
}

func TestRunWritesTheReportOfAPartialFailureAndFails(t *testing.T) {
	dir := t.TempDir()
	url, _ := answerServer(t, "Los documentos del archivo contienen información sobre los sistemas disponibles.", evalSet[1].Q)
	code, stdout, stderr := execute(t, "-tag", "partial", "-set", "Q01,Q02,Q03", "-base", url, "-out", dir)
	require.Equal(t, 1, code)
	require.Contains(t, stderr, "[partial] Q02: HTTP 500 internal: model unavailable")
	require.Contains(t, stderr, "1 of 3 queries failed")
	require.Contains(t, stdout, "Report written to")
	stored, err := loadReport(filepath.Join(dir, "eval-partial.json"))
	require.NoError(t, err)
	require.Equal(t, 3, stored.N)
	require.Equal(t, 2, stored.OK)
	require.Equal(t, 1, stored.Failed)
}

func TestRunSucceedsWhenEveryQueryIsAnswered(t *testing.T) {
	dir := t.TempDir()
	url, requests := answerServer(t, "Los documentos del archivo contienen información sobre los sistemas disponibles.")
	code, stdout, stderr := execute(t, "-tag", "after", "-set", "slow", "-base", url, "-out", dir)
	require.Zero(t, code, stderr)
	require.EqualValues(t, len(slowSet), requests.Load())
	require.Contains(t, stdout, "Failed=0")
	require.NoFileExists(t, filepath.Join(dir, "eval-run.json"))
	require.FileExists(t, filepath.Join(dir, "eval-after.json"))
}

func TestRunRefusesAnUnknownQueryIDWithoutAskingTheService(t *testing.T) {
	url, requests := answerServer(t, "answer")
	dir := t.TempDir()
	for _, set := range []string{"Q99", "Q01,Q99"} {
		code, stdout, stderr := execute(t, "-tag", "after", "-set", set, "-base", url, "-out", dir)
		require.Equal(t, 2, code, set)
		require.Contains(t, stderr, `unknown query ID "Q99"`)
		require.Empty(t, stdout)
	}
	require.Zero(t, requests.Load())
	require.NoFileExists(t, filepath.Join(dir, "eval-after.json"))
}

func TestRunRefusesFlagMistakes(t *testing.T) {
	code, _, _ := execute(t, "-nope")
	require.Equal(t, 2, code)
	code, _, stderr := execute(t, "extra")
	require.Equal(t, 2, code)
	require.Contains(t, stderr, "only flags")
	code, _, _ = execute(t, "-h")
	require.Zero(t, code)
}

func TestRescoreAndCompareRefuseAMissingTag(t *testing.T) {
	dir := t.TempDir()
	code, _, stderr := execute(t, "-rescore", "nothere", "-out", dir)
	require.Equal(t, 2, code)
	require.Contains(t, stderr, "load nothere")

	rescoreCode, _, rescoreErr := execute(t, "-rescore", "nothere", "-out", dir)
	compareCode, _, compareErr := execute(t, "-compare", "nothere,other", "-out", dir)
	require.Equal(t, compareCode, rescoreCode)
	require.Equal(t, strings.Contains(compareErr, "load nothere"), strings.Contains(rescoreErr, "load nothere"))

	url, _ := answerServer(t, "Los documentos del archivo contienen información sobre los sistemas disponibles.")
	code, _, _ = execute(t, "-tag", "kept", "-set", "Q01", "-base", url, "-out", dir)
	require.Zero(t, code)
	before, err := loadReport(filepath.Join(dir, "eval-kept.json"))
	require.NoError(t, err)
	code, _, stderr = execute(t, "-rescore", "kept,nothere", "-out", dir)
	require.Equal(t, 2, code)
	require.Contains(t, stderr, "load nothere")
	after, err := loadReport(filepath.Join(dir, "eval-kept.json"))
	require.NoError(t, err)
	require.Equal(t, before, after, "no report is rewritten when another tag is missing")
}

func TestRescoreRewritesTheStoredReport(t *testing.T) {
	dir := t.TempDir()
	url, _ := answerServer(t, "Los documentos del archivo contienen información sobre los sistemas disponibles.")
	code, _, _ := execute(t, "-tag", "kept", "-set", "Q01", "-base", url, "-out", dir)
	require.Zero(t, code)
	code, stdout, _ := execute(t, "-rescore", "kept", "-out", dir)
	require.Zero(t, code)
	require.Contains(t, stdout, "rescored kept: spanish=1/1")
}

func withEvalSet(t *testing.T, set []query) {
	t.Helper()
	original := evalSet
	evalSet = set
	t.Cleanup(func() { evalSet = original })
}

func TestGroundedCountsOnlyQueriesThatNameARequiredText(t *testing.T) {
	url, _ := answerServer(t, "Python is described in the guide.")
	withEvalSet(t, []query{
		{ID: "A1", Q: "first", Lang: "en", MustHave: []string{"python"}},
		{ID: "A2", Q: "second", Lang: "en", MustHave: []string{"python", "kubernetes"}},
		{ID: "A3", Q: "third", Lang: "en"},
	})
	var out, errOut bytes.Buffer
	rep := runEval(&out, &errOut, url, "t", evalSet)
	require.Equal(t, 2, rep.GroundedChecked)
	require.Equal(t, 1, rep.GroundedOK)
	require.True(t, rep.Results[0].Grounded)
	require.False(t, rep.Results[1].Grounded)
	require.False(t, rep.Results[2].Grounded)
	require.False(t, rep.Results[2].GroundedChecked)
	out.Reset()
	printRep(&out, rep)
	require.Contains(t, out.String(), "Grounded=1/2")
}

func TestGroundedIsNotMeasuredWithoutRequiredTexts(t *testing.T) {
	url, _ := answerServer(t, "Los documentos del archivo contienen información sobre los sistemas disponibles.")
	var out, errOut bytes.Buffer
	rep := runEval(&out, &errOut, url, "t", evalSet)
	require.Zero(t, rep.GroundedChecked)
	require.Zero(t, rep.GroundedOK)
	out.Reset()
	printRep(&out, rep)
	require.Contains(t, out.String(), "Grounded=not measured")
}

func TestGroundedFailsWhenAQueryThatNamesATextIsNotAnswered(t *testing.T) {
	withEvalSet(t, []query{{ID: "A1", Q: "first", Lang: "en", MustHave: []string{"python"}}})
	var out, errOut bytes.Buffer
	rep := runEval(&out, &errOut, deadAddress(t), "t", evalSet)
	require.Equal(t, 1, rep.GroundedChecked)
	require.Zero(t, rep.GroundedOK)
}

// olderReport is a report as the version before the honest counts stored it:
// every query counted as grounded, and the percentile taken one rank too low.
const olderReport = `{
  "tag": "old", "when": "2026-05-15T00:00:00Z", "base_url": "http://localhost:8081",
  "n": 4, "ok": 4, "language_ok": 4, "spanish_ok": 4, "mixed": 0, "grounded_ok": 4,
  "p50_latency_ms": 200, "p95_latency_ms": 300, "avg_latency_ms": 250,
  "total_in_tokens": 10, "total_out_tokens": 20,
  "results": [
    {"id": "Q01", "query": "a", "http_status": 200, "latency_ms": 100, "grounded": true, "language_ok": true, "is_spanish": true, "answer": "x"},
    {"id": "Q02", "query": "b", "http_status": 200, "latency_ms": 200, "grounded": true, "language_ok": true, "is_spanish": true, "answer": "x"},
    {"id": "Q03", "query": "c", "http_status": 200, "latency_ms": 300, "grounded": true, "language_ok": true, "is_spanish": true, "answer": "x"},
    {"id": "Q04", "query": "d", "http_status": 200, "latency_ms": 400, "grounded": true, "language_ok": true, "is_spanish": true, "answer": "x"}
  ]
}`

func TestAnOlderReportIsReadAndComparedHonestly(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "eval-old.json"), []byte(olderReport), 0o600))
	old, err := loadReport(filepath.Join(dir, "eval-old.json"))
	require.NoError(t, err)
	require.Zero(t, old.GroundedOK)
	require.Zero(t, old.GroundedChecked)
	require.Equal(t, "not measured", groundedCell(old))
	require.EqualValues(t, 400, old.P95LatMS, "the nearest rank of four values is the slowest")
	require.EqualValues(t, 200, old.P50LatMS)
	require.EqualValues(t, 250, old.AvgLatMS)

	url, _ := answerServer(t, "Los documentos del archivo contienen información sobre los sistemas disponibles.")
	code, _, _ := execute(t, "-tag", "new", "-set", "Q01,Q02,Q03,Q04", "-base", url, "-out", dir)
	require.Zero(t, code)
	code, stdout, _ := execute(t, "-compare", "old,new", "-out", dir)
	require.Zero(t, code)
	require.Regexp(t, `Grounded answers:\s+not measured\s+not measured\s+n/a`, stdout)
	require.Contains(t, stdout, "Failed queries:")
}

func TestCompareShowsTheGroundedDeltaOnlyForTheSameQueries(t *testing.T) {
	var out bytes.Buffer
	compare(&out, report{Tag: "a", GroundedOK: 1, GroundedChecked: 2}, report{Tag: "b", GroundedOK: 2, GroundedChecked: 2})
	require.Regexp(t, `Grounded answers:\s+1/2\s+2/2\s+\+1`, out.String())
	out.Reset()
	compare(&out, report{Tag: "a", GroundedOK: 1, GroundedChecked: 2}, report{Tag: "b", GroundedOK: 1, GroundedChecked: 1})
	require.Regexp(t, `Grounded answers:\s+1/2\s+1/1\s+n/a`, out.String())
	out.Reset()
	compare(&out, report{Tag: "a", GroundedOK: 5}, report{Tag: "b", GroundedOK: 1, GroundedChecked: 1})
	require.Regexp(t, `Grounded answers:\s+not measured\s+1/1\s+n/a`, out.String())
}
