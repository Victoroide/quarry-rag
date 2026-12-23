// Lightweight evaluation harness comparing query outputs against a fixed
// representative set. Measures question-language compliance, latency, and
// chunk usage. Designed to be run before and after changes to detect
// regressions without committing anything.
//
//	go run ./scripts/langeval         (runs full eval set)
//	go run ./scripts/langeval -tag baseline   (writes report tagged "baseline")
//	go run ./scripts/langeval -tag after      (writes report tagged "after")
//	go run ./scripts/langeval -compare baseline,after
//
// The command exits with 0 when the run completed and every query was answered,
// with 1 when a query failed or no query was answered, and with 2 for a
// mistake in the arguments or a report that cannot be read or written.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const defaultBaseURL = "http://localhost:8081"

type query struct {
	ID       string   // short identifier
	Q        string   // query text
	Lang     string   // expected answer language
	Category string   // common | domain | ambiguous | edge | latency-stress | english-bias-risk
	MustHave []string // substrings the answer should contain; a query without any is not measured for grounding
}

// Representative questions cover lookups, comparisons and language matching.
var evalSet = []query{
	{ID: "Q01", Q: "¿Qué documentos describen Python?", Lang: "es", Category: "common"},
	{ID: "Q02", Q: "¿Qué informes hay disponibles?", Lang: "es", Category: "common"},
	{ID: "Q03", Q: "Resume los temas de los documentos disponibles.", Lang: "es", Category: "common"},
	{ID: "Q04", Q: "¿Qué sistemas describe la guía del archivo?", Lang: "es", Category: "domain"},
	{ID: "Q05", Q: "¿Qué informes coinciden con los temas de la guía del archivo?", Lang: "es", Category: "domain"},
	{ID: "Q06", Q: "¿Cuántos años de operación describe la guía?", Lang: "es", Category: "domain"},
	{ID: "Q07", Q: "Cuéntame más.", Lang: "es", Category: "ambiguous"},
	{ID: "Q08", Q: "Mejores opciones", Lang: "es", Category: "ambiguous"},
	{ID: "Q09", Q: "asdfghjkl 1234", Lang: "en", Category: "edge"},
	{ID: "Q10", Q: "?", Lang: "en", Category: "edge"},
	{ID: "Q11", Q: "Comparar todos los documentos con todos los informes, listando para cada uno los tres temas más afines.", Lang: "es", Category: "latency-stress"},
	{ID: "Q12", Q: "Which documents describe Python and Go? Please list them.", Lang: "en", Category: "language-matching"},
	{ID: "Q13", Q: "Tell me about the archive reference guide.", Lang: "en", Category: "language-matching"},
	{ID: "Q14", Q: "List all incident reports and their recovery procedures.", Lang: "en", Category: "language-matching"},
	{ID: "Q15", Q: "¿Qué documento tiene más información sobre el archivo?", Lang: "es", Category: "language-matching"},
}

type queryResp struct {
	Answer        string           `json:"answer"`
	Mode          string           `json:"mode"`
	ChunksUsed    int              `json:"chunks_used"`
	ContextChunks int              `json:"context_chunks"`
	ContextTokens int              `json:"context_tokens"`
	EarlyExit     bool             `json:"early_exit"`
	StageTimings  map[string]int64 `json:"stage_timings_ms"`
	TokenUsage    struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
		TotalTokens  int `json:"total_tokens"`
	} `json:"token_usage"`
	ScoredChunks []struct {
		DocID   string  `json:"doc_id"`
		DocType string  `json:"doc_type"`
		Score   float64 `json:"score"`
		Text    string  `json:"text"`
	} `json:"scored_chunks"`
}

type result struct {
	ID               string           `json:"id"`
	Category         string           `json:"category"`
	Query            string           `json:"query"`
	HTTPStatus       int              `json:"http_status"`
	LatencyMS        int64            `json:"latency_ms"`
	ChunksUsed       int              `json:"chunks_used"`
	ContextChunks    int              `json:"context_chunks"`
	ContextTokens    int              `json:"context_tokens"`
	EarlyExit        bool             `json:"early_exit"`
	Mode             string           `json:"mode"`
	InTokens         int              `json:"in_tokens"`
	OutTokens        int              `json:"out_tokens"`
	LanguageOK       bool             `json:"language_ok"`
	ExpectedLanguage string           `json:"expected_language"`
	IsSpanish        bool             `json:"is_spanish"`
	MixedLang        bool             `json:"mixed_lang"`
	SpanishPct       float64          `json:"spanish_word_pct"`
	Grounded         bool             `json:"grounded"`
	GroundedChecked  bool             `json:"grounded_checked,omitempty"`
	Empty            bool             `json:"empty"`
	Err              string           `json:"err,omitempty"`
	StageTimings     map[string]int64 `json:"stage_timings_ms,omitempty"`
	Answer           string           `json:"answer"`
}

type report struct {
	Tag        string    `json:"tag"`
	When       time.Time `json:"when"`
	BaseURL    string    `json:"base_url"`
	N          int       `json:"n"`
	OK         int       `json:"ok"`
	LanguageOK int       `json:"language_ok"`
	SpanishOK  int       `json:"spanish_ok"`
	Mixed      int       `json:"mixed"`
	GroundedOK int       `json:"grounded_ok"`
	// GroundedChecked counts the queries that name a required text. A report
	// of an older version has none, and its grounded_ok also counted queries
	// without a required text, so it is read as not measured.
	GroundedChecked int      `json:"grounded_checked"`
	Failed          int      `json:"failed"`
	P50LatMS        int64    `json:"p50_latency_ms"`
	P95LatMS        int64    `json:"p95_latency_ms"`
	AvgLatMS        int64    `json:"avg_latency_ms"`
	TotalInTok      int      `json:"total_in_tokens"`
	TotalOutTok     int      `json:"total_out_tokens"`
	Results         []result `json:"results"`
}

var (
	// spanishMarkers are diagnostic Spanish function words and connectives
	// that essentially never appear in English prose.
	spanishMarkers = regexp.MustCompile(`(?i)\b(en|de|para|con|los|las|una|que|por|sus|años|también|según|información|disponibles?|documentos?|informes?|empresa|requisitos|habilidades|experiencia|relevante|contexto|sobre|hay|cuáles?|qué|quién|donde|cómo|cuándo)\b`)

	// englishMarkers are diagnostic ENGLISH FUNCTION WORDS — words that
	// only occur in English sentences. Technology names like "Python" and "Go" are deliberately
	// excluded because they routinely appear inside Spanish prose
	// (technology names) and would otherwise produce
	// false-positive English drift detections.
	englishMarkers = regexp.MustCompile(`(?i)\b(the|with|and|for|years|systems|records|provided|context|based|answer|please|note|following|available|listed|requires?|required|is|are|was|were|been|being|to|of|that|this|these|those|which|who|how|when|where|while|though|because|since|but|however|also|therefore|thus|then|here)\b`)

	stripAccents = regexp.MustCompile(`[áéíóúñÁÉÍÓÚÑ¿¡]`)
)

// classifyLanguage looks at the answer and decides if it is purely Spanish,
// purely English, or mixed.  The heuristic is intentionally simple — it
// counts diagnostic word occurrences. We accept a small number of English
// proper nouns (technologies, names) since those are valid in Spanish prose.
func classifyLanguage(answer string) (isSpanish, mixed bool, spanishPct float64) {
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return false, false, 0
	}

	// Quick win: any Spanish accent / inverted punctuation → Spanish lead.
	hasAccent := stripAccents.MatchString(answer)

	esMatches := spanishMarkers.FindAllString(answer, -1)
	enMatches := englishMarkers.FindAllString(answer, -1)

	es := len(esMatches)
	en := len(enMatches)

	if es+en == 0 {
		// short answers like "Sí." or proper nouns only — accept if Spanish-ish.
		if hasAccent {
			return true, false, 1
		}
		// Otherwise: be conservative — count as not-Spanish.
		return false, false, 0
	}
	spanishPct = float64(es) / float64(es+en)
	// Heuristic thresholds:
	//   pure Spanish:   en == 0 or es/(es+en) >= 0.85
	//   pure English:   es == 0 and en >= 3
	//   mixed:          en >= 2 and es >= 2
	switch {
	case en == 0:
		return true, false, 1
	case spanishPct >= 0.85:
		return true, false, spanishPct
	case es == 0 && en >= 3:
		return false, false, 0
	case en >= 2 && es >= 2:
		return false, true, spanishPct
	default:
		// Some English noise but mostly Spanish.
		return spanishPct >= 0.7, en >= 2 && spanishPct < 0.9, spanishPct
	}
}

// runQuery sends one question. A failure to reach the service, a status other
// than 200 and an answer that does not decode are all errors, so the caller
// cannot mistake them for an empty answer.
func runQuery(baseURL, q string) (queryResp, int, time.Duration, error) {
	payload, _ := json.Marshal(map[string]any{"query": q, "mode": "auto"})
	req, err := http.NewRequestWithContext(context.Background(), "POST", baseURL+"/query", bytes.NewReader(payload))
	if err != nil {
		return queryResp{}, 0, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Service-Token", os.Getenv("SERVICE_TOKEN"))
	c := &http.Client{
		Timeout: 120 * time.Second,
		// A redirect is the answer of the service, and the report gives its status.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	t0 := time.Now()
	resp, err := c.Do(req)
	dur := time.Since(t0)
	if err != nil {
		return queryResp{}, 0, dur, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return queryResp{}, resp.StatusCode, dur, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return queryResp{}, resp.StatusCode, dur, statusError(resp.StatusCode, body)
	}
	var qr queryResp
	if err := json.Unmarshal(body, &qr); err != nil {
		return queryResp{}, resp.StatusCode, dur, fmt.Errorf("decode response: %w", err)
	}
	return qr, resp.StatusCode, dur, nil
}

// statusError names the status of a refused query and the message that the
// service gave, when it gave one.
func statusError(status int, body []byte) error {
	var apiErr struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &apiErr) != nil || (apiErr.Error == "" && apiErr.Message == "") {
		return fmt.Errorf("HTTP %d", status)
	}
	return fmt.Errorf("HTTP %d %s: %s", status, snippet(apiErr.Error, 40), snippet(apiErr.Message, 200))
}

// isGrounded reports whether the answer holds every required text. Only a
// query that names at least one required text is measured for grounding.
func isGrounded(answer string, must []string) bool {
	low := strings.ToLower(answer)
	for _, m := range must {
		if !strings.Contains(low, strings.ToLower(m)) {
			return false
		}
	}
	return true
}

// summarize answer so the report stays readable.
func snippet(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	// trim at rune boundary
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// percentile returns the nearest-rank percentile of sorted values, as
// scripts/evidenceeval counts it: the smallest value with at least p of the
// values at or below it.
func percentile(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	rank := int(math.Ceil(p * float64(len(sorted))))
	return sorted[min(max(rank, 1), len(sorted))-1]
}

// slowSet are the queries that drove p95 in earlier runs. Used to test
// tail-latency optimizations in isolation without paying the cost of
// the full set on every iteration.
var slowSet = []string{"Q11", "Q12", "Q13", "Q14", "Q15"}

// selectQueries returns the queries named by filter: all of them for an empty
// filter, the slow set for "slow", or the listed IDs in the order of the full
// set. An ID that no query has is an error, because a mistyped ID must not
// shrink a run or empty it.
func selectQueries(filter string) ([]query, error) {
	if filter == "" {
		return evalSet, nil
	}
	known := make(map[string]bool, len(evalSet))
	ids := make([]string, 0, len(evalSet))
	for _, q := range evalSet {
		known[q.ID] = true
		ids = append(ids, q.ID)
	}
	want := make(map[string]bool)
	var unknown []string
	if filter == "slow" {
		for _, id := range slowSet {
			want[id] = true
		}
	} else {
		for _, p := range strings.Split(filter, ",") {
			id := strings.TrimSpace(p)
			if !known[id] {
				unknown = append(unknown, fmt.Sprintf("%q", id))
				continue
			}
			want[id] = true
		}
	}
	if len(unknown) > 0 {
		return nil, fmt.Errorf("unknown query ID %s in -set; known IDs are %s, or \"slow\"", strings.Join(unknown, ", "), strings.Join(ids, ", "))
	}
	out := make([]query, 0, len(want))
	for _, q := range evalSet {
		if want[q.ID] {
			out = append(out, q)
		}
	}
	return out, nil
}

// answered reports whether the service completed the request.
func answered(r result) bool { return r.Err == "" && r.HTTPStatus == http.StatusOK }

// latencyStats returns the average, the median and the 95th percentile of the
// requests that the service completed. A refused or unreachable request has no
// service time, and counting it would make a failing run look fast.
func latencyStats(results []result) (avg, p50, p95 int64) {
	durations := make([]int64, 0, len(results))
	var sum int64
	for _, r := range results {
		if answered(r) {
			durations = append(durations, r.LatencyMS)
			sum += r.LatencyMS
		}
	}
	if len(durations) == 0 {
		return 0, 0, 0
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	return sum / int64(len(durations)), percentile(durations, 0.50), percentile(durations, 0.95)
}

func runEval(out, errOut io.Writer, baseURL, tag string, set []query) report {
	rep := report{
		Tag:     tag,
		When:    time.Now().UTC(),
		BaseURL: baseURL,
		N:       len(set),
	}
	for _, q := range set {
		_, _ = fmt.Fprintf(out, "[%s] %s  %s\n", tag, q.ID, snippet(q.Q, 70))
		qr, status, dur, err := runQuery(baseURL, q.Q)
		r := result{
			ID:            q.ID,
			Category:      q.Category,
			Query:         q.Q,
			HTTPStatus:    status,
			LatencyMS:     dur.Milliseconds(),
			ChunksUsed:    qr.ChunksUsed,
			ContextChunks: qr.ContextChunks,
			ContextTokens: qr.ContextTokens,
			EarlyExit:     qr.EarlyExit,
			Mode:          qr.Mode,
			InTokens:      qr.TokenUsage.InputTokens,
			OutTokens:     qr.TokenUsage.OutputTokens,
			StageTimings:  qr.StageTimings,
			Answer:        qr.Answer,
		}
		if err != nil {
			r.Err = err.Error()
			_, _ = fmt.Fprintf(errOut, "[%s] %s: %s\n", tag, q.ID, r.Err)
		}
		r.Empty = strings.TrimSpace(qr.Answer) == ""
		isSp, mixed, pct := classifyLanguage(qr.Answer)
		r.ExpectedLanguage = q.Lang
		r.LanguageOK = languageMatches(q.Lang, qr.Answer)
		r.IsSpanish = isSp
		r.MixedLang = mixed
		r.SpanishPct = pct
		r.GroundedChecked = len(q.MustHave) > 0
		r.Grounded = r.GroundedChecked && isGrounded(qr.Answer, q.MustHave)

		rep.Results = append(rep.Results, r)

		if !answered(r) {
			rep.Failed++
		}
		if answered(r) && !r.Empty {
			rep.OK++
		}
		if r.LanguageOK {
			rep.LanguageOK++
		}
		if r.IsSpanish {
			rep.SpanishOK++
		}
		if r.MixedLang {
			rep.Mixed++
		}
		if r.GroundedChecked {
			rep.GroundedChecked++
		}
		if r.Grounded {
			rep.GroundedOK++
		}
		rep.TotalInTok += r.InTokens
		rep.TotalOutTok += r.OutTokens

		_, _ = fmt.Fprintf(out, "  -> mode=%s chunks=%d latency=%dms spanish=%v mixed=%v pct=%.2f\n",
			r.Mode, r.ChunksUsed, r.LatencyMS, r.IsSpanish, r.MixedLang, r.SpanishPct)
	}
	rep.AvgLatMS, rep.P50LatMS, rep.P95LatMS = latencyStats(rep.Results)
	return rep
}

func writeReport(rep report, dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", err
	}
	fn := reportPath(dir, rep.Tag)
	return fn, writeReportFile(fn, rep)
}

func reportPath(dir, tag string) string {
	return filepath.Join(dir, fmt.Sprintf("eval-%s.json", tag))
}

func writeReportFile(fn string, rep report) error {
	//nolint:gosec // The output directory and report tag are supplied by the local operator.
	f, err := os.Create(fn)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	return enc.Encode(rep)
}

// loadReport reads a stored report. Counts that depend on how a run was
// measured are derived again from the stored results, so that a report of an
// older version compares with a new one: its latencies were taken over every
// query, with a different percentile rule, and its grounded count also held
// the queries that name no required text.
func loadReport(path string) (report, error) {
	var r report
	//nolint:gosec // Report paths are selected by the local operator.
	b, err := os.ReadFile(path)
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return r, err
	}
	if len(r.Results) > 0 {
		r.AvgLatMS, r.P50LatMS, r.P95LatMS = latencyStats(r.Results)
		r.Failed = 0
		for _, x := range r.Results {
			if !answered(x) {
				r.Failed++
			}
		}
	}
	if r.GroundedChecked == 0 {
		r.GroundedOK = 0
	}
	return r, nil
}

// groundedCell shows the grounded count of a report, or that it was not
// measured because no query of the run names a required text.
func groundedCell(r report) string {
	if r.GroundedChecked == 0 {
		return "not measured"
	}
	return fmt.Sprintf("%d/%d", r.GroundedOK, r.GroundedChecked)
}

func printRep(w io.Writer, r report) {
	_, _ = fmt.Fprintf(w, "\n══ %s ══════════════════════════════════════════════\n", r.Tag)
	_, _ = fmt.Fprintf(w, " N=%d  HTTP-OK=%d  Failed=%d  Language=%d/%d  Mixed=%d  Grounded=%s\n",
		r.N, r.OK, r.Failed, r.LanguageOK, r.N, r.Mixed, groundedCell(r))
	_, _ = fmt.Fprintf(w, " Latency avg=%dms  p50=%dms  p95=%dms (answered queries)\n", r.AvgLatMS, r.P50LatMS, r.P95LatMS)
	_, _ = fmt.Fprintf(w, " Tokens in=%d out=%d\n", r.TotalInTok, r.TotalOutTok)
	for _, x := range r.Results {
		marker := "OK "
		switch {
		case !answered(x):
			marker = "ERR!"
		case !x.LanguageOK:
			marker = "LANG!"
		case x.MixedLang:
			marker = "MIX"
		}
		shown := snippet(x.Answer, 90)
		if !answered(x) {
			shown = x.Err
		}
		_, _ = fmt.Fprintf(w, "  %s [%s] %s  %dms  chunks=%d  -> %s\n",
			marker, x.ID, snippet(x.Query, 50), x.LatencyMS, x.ChunksUsed, shown)
	}
}

func compare(w io.Writer, a, b report) {
	_, _ = fmt.Fprintf(w, "\n══ COMPARE %s -> %s ══════════════════════\n", a.Tag, b.Tag)
	_, _ = fmt.Fprintf(w, "                          %-12s  %-12s   delta\n", a.Tag, b.Tag)
	_, _ = fmt.Fprintf(w, "Spanish answers:           %-12d  %-12d   %+d\n", a.SpanishOK, b.SpanishOK, b.SpanishOK-a.SpanishOK)
	_, _ = fmt.Fprintf(w, "Mixed-language answers:    %-12d  %-12d   %+d\n", a.Mixed, b.Mixed, b.Mixed-a.Mixed)
	groundedDelta := "n/a"
	if a.GroundedChecked > 0 && a.GroundedChecked == b.GroundedChecked {
		groundedDelta = fmt.Sprintf("%+d", b.GroundedOK-a.GroundedOK)
	}
	_, _ = fmt.Fprintf(w, "Grounded answers:          %-12s  %-12s   %s\n", groundedCell(a), groundedCell(b), groundedDelta)
	_, _ = fmt.Fprintf(w, "Failed queries:            %-12d  %-12d   %+d\n", a.Failed, b.Failed, b.Failed-a.Failed)
	_, _ = fmt.Fprintf(w, "Avg latency ms:            %-12d  %-12d   %+d\n", a.AvgLatMS, b.AvgLatMS, b.AvgLatMS-a.AvgLatMS)
	_, _ = fmt.Fprintf(w, "p50 latency ms:            %-12d  %-12d   %+d\n", a.P50LatMS, b.P50LatMS, b.P50LatMS-a.P50LatMS)
	_, _ = fmt.Fprintf(w, "p95 latency ms:            %-12d  %-12d   %+d\n", a.P95LatMS, b.P95LatMS, b.P95LatMS-a.P95LatMS)
	_, _ = fmt.Fprintf(w, "Total input tokens:        %-12d  %-12d   %+d\n", a.TotalInTok, b.TotalInTok, b.TotalInTok-a.TotalInTok)
	_, _ = fmt.Fprintf(w, "Total output tokens:       %-12d  %-12d   %+d\n", a.TotalOutTok, b.TotalOutTok, b.TotalOutTok-a.TotalOutTok)

	// Per-query comparison
	bm := make(map[string]result, len(b.Results))
	for _, r := range b.Results {
		bm[r.ID] = r
	}
	_, _ = fmt.Fprintln(w, "\nPer-query language correctness:")
	for _, ar := range a.Results {
		br, ok := bm[ar.ID]
		if !ok {
			continue
		}
		marker := func(r result) string {
			if !r.IsSpanish {
				return "ES!"
			}
			if r.MixedLang {
				return "MIX"
			}
			return "es "
		}
		_, _ = fmt.Fprintf(w, "  %s: %s -> %s   lat=%dms->%dms  pct=%.2f->%.2f   %s\n",
			ar.ID, marker(ar), marker(br), ar.LatencyMS, br.LatencyMS, ar.SpanishPct, br.SpanishPct, snippet(ar.Query, 50))
	}
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run executes the command and returns its exit code: 0 for a complete run,
// 1 when a query failed or none was answered, and 2 for a mistake in the
// arguments or a report that cannot be read or written.
func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("langeval", flag.ContinueOnError)
	flags.SetOutput(stderr)
	tag := flags.String("tag", "run", "report tag (e.g. baseline, after)")
	baseURL := flags.String("base", defaultBaseURL, "service base URL")
	out := flags.String("out", "tmp_eval", "output directory")
	cmp := flags.String("compare", "", "comma-separated tag pair to compare (e.g. baseline,after)")
	rescore := flags.String("rescore", "", "comma-separated tag list to re-score with current classifier")
	set := flags.String("set", "", "subset to run (\"slow\" or comma-separated IDs like Q11,Q13). default: full set")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "langeval takes no arguments, only flags")
		return 2
	}

	switch {
	case *rescore != "":
		return rescoreTags(stdout, stderr, *out, *rescore)
	case *cmp != "":
		return compareTags(stdout, stderr, *out, *cmp)
	}

	queries, err := selectQueries(*set)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	rep := runEval(stdout, stderr, strings.TrimRight(*baseURL, "/"), *tag, queries)
	printRep(stdout, rep)
	if rep.OK == 0 {
		// A run that answered nothing must not replace the report of an earlier one.
		_, _ = fmt.Fprintf(stderr, "no query was answered (%d of %d failed); no report written\n", rep.Failed, rep.N)
		return 1
	}
	fn, err := writeReport(rep, *out)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "write", err)
		return 2
	}
	_, _ = fmt.Fprintf(stdout, "\nReport written to %s\n", fn)
	if rep.Failed > 0 {
		_, _ = fmt.Fprintf(stderr, "%d of %d queries failed\n", rep.Failed, rep.N)
		return 1
	}
	return 0
}

func rescoreTags(stdout, stderr io.Writer, dir, tags string) int {
	type stored struct {
		path string
		rep  report
	}
	var reports []stored
	for _, t := range strings.Split(tags, ",") {
		t = strings.TrimSpace(t)
		path := reportPath(dir, t)
		r, err := loadReport(path)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "load", t, err)
			return 2
		}
		reports = append(reports, stored{path, r})
	}
	for _, s := range reports {
		r := s.rep
		r.SpanishOK = 0
		r.LanguageOK = 0
		r.Mixed = 0
		for i, x := range r.Results {
			isSp, mx, pct := classifyLanguage(x.Answer)
			r.Results[i].LanguageOK = languageMatches(x.ExpectedLanguage, x.Answer)
			if r.Results[i].LanguageOK {
				r.LanguageOK++
			}
			r.Results[i].IsSpanish = isSp
			r.Results[i].MixedLang = mx
			r.Results[i].SpanishPct = pct
			if isSp {
				r.SpanishOK++
			}
			if mx {
				r.Mixed++
			}
		}
		if err := writeReportFile(s.path, r); err != nil {
			_, _ = fmt.Fprintln(stderr, "rescore write", r.Tag, err)
			return 2
		}
		_, _ = fmt.Fprintf(stdout, "rescored %s: spanish=%d/%d mixed=%d\n", r.Tag, r.SpanishOK, r.N, r.Mixed)
	}
	return 0
}

func compareTags(stdout, stderr io.Writer, dir, tags string) int {
	parts := strings.Split(tags, ",")
	if len(parts) != 2 {
		_, _ = fmt.Fprintln(stderr, "compare needs two tags, e.g. -compare baseline,after")
		return 2
	}
	a, err := loadReport(reportPath(dir, parts[0]))
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "load", parts[0], err)
		return 2
	}
	b, err := loadReport(reportPath(dir, parts[1]))
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "load", parts[1], err)
		return 2
	}
	compare(stdout, a, b)
	return 0
}

func languageMatches(language, answer string) bool {
	if strings.TrimSpace(answer) == "" {
		return false
	}
	spanish, mixed, _ := classifyLanguage(answer)
	if language == "es" {
		return spanish && !mixed
	}
	if language == "en" {
		return !spanish && !mixed && englishMarkers.MatchString(answer)
	}
	return false
}
