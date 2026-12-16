package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

const (
	recallOptIn        = "QUARRY_DOCUMENT_SET_RECALL"
	recallCorpusPath   = "QUARRY_DOCUMENT_SET_RECALL_CORPUS"
	recallQueryPath    = "QUARRY_DOCUMENT_SET_RECALL_QUERIES"
	recallOutputPath   = "QUARRY_DOCUMENT_SET_RECALL_REPORT"
	recallCellBudget   = 5 * time.Minute
	recallOracleBudget = 5 * time.Minute
	recallHeadroom     = 15 * time.Minute
	recallMeasurements = recallQueryRows - 1
)

var recallKs = []int{5, 10, 50}
var recallThresholds = []int{0, 100, 1_000, 10_000, 100_000}

// recallBudget leaves headroom before the test binary's deadline for cleanup
// and publication. A run without a deadline is refused, because the
// evaluation would otherwise have no bound.
func recallBudget(deadline time.Time, ok bool, now time.Time) (time.Duration, error) {
	if !ok {
		return 0, errors.New("the recall evaluation needs an explicit -timeout, as the development guide shows")
	}
	budget := deadline.Sub(now) - recallHeadroom
	if budget <= 0 {
		return 0, fmt.Errorf("the -timeout leaves no budget after the %s headroom, use the value from the development guide", recallHeadroom)
	}
	return budget, nil
}

type recallPaths struct{ corpus, queries, report string }

func getRecallPaths(lookup func(string) string) (paths recallPaths, enabled bool, err error) {
	if lookup(recallOptIn) != "1" {
		return paths, false, nil
	}
	paths = recallPaths{lookup(recallCorpusPath), lookup(recallQueryPath), lookup(recallOutputPath)}
	if paths.corpus == "" || paths.queries == "" {
		return paths, true, errors.New("both recall input paths must be specified")
	}
	return paths, true, nil
}

func TestDocumentSetRecallReport(t *testing.T) {
	paths, enabled, err := getRecallPaths(os.Getenv)
	if !enabled {
		t.Skip("set QUARRY_DOCUMENT_SET_RECALL=1 to evaluate document-set recall")
	}
	require.NoError(t, err)
	started := time.Now()
	deadline, hasDeadline := t.Deadline()
	budget, err := recallBudget(deadline, hasDeadline, started)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), budget)
	defer cancel()

	embeddings := make([][]float32, 0, recallQueryRows)
	queries, err := readRecallFile(ctx, paths.queries, recallQueryRows, func(_ int, _ [32]byte, embedding []float32) error {
		embeddings = append(embeddings, embedding)
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, absentRecallDestination(paths.report))

	var container recallContainerInfo
	dsn := pgtest.StartVector(t, &container)
	var f *recallFixture
	var seed recallSeed
	withRecallSetupDeadline(ctx, func(setup context.Context) {
		f = newRecallFixture(setup, t, dsn, recallDimensions)
		_, dropErr := f.owner.Pool.Exec(setup, "DROP INDEX "+pgx.Identifier{f.hnswName()}.Sanitize())
		require.NoError(t, dropErr)
		loaded, seedErr := seedRecallCorpus(setup, f, paths.corpus, recallCorpusRows)
		require.NoError(t, seedErr)
		seed = loaded
	})
	info, err := recallEnvironment(ctx, f, container)
	require.NoError(t, err)
	require.NoError(t, matchRecallInputs(seed.load, queries))
	var selections []recallSelection
	withRecallSetupDeadline(ctx, func(setup context.Context) {
		selections = seed.makeSelections(setup, t, embeddings[0])
	})
	report := recallReport{Version: 2, Corpus: seed.load, Queries: queries, Environment: info,
		K: slices.Clone(recallKs), Thresholds: slices.Clone(recallThresholds)}
	err = completeRecallReport(ctx, paths.report, &report, func(report *recallReport) error {
		return evaluateRecallReport(ctx, t, started, seed, selections, embeddings[1:], report)
	})
	require.NoError(t, err)
	t.Logf("recommended exact-scope threshold: %d eligible chunks (%s: %d candidate cells, %d with a verified HNSW baseline, "+
		"%d fully verified, %d of %d baseline samples verified)", report.Cutoff, report.Reason, report.Candidates,
		report.VerifiedBaselines, report.FullBaselines, report.VerifiedBaselineSamples, report.BaselineSamples)
}

func TestDocumentSetRecallSeedBatches(t *testing.T) {
	dsn := pgtest.StartVector(t)
	ctx := t.Context()
	f := newRecallFixture(ctx, t, dsn, recallDimensions)

	const count = recallDocumentBatchSize + 4
	dir := t.TempDir()
	path := filepath.Join(dir, "corpus.jsonl")
	principals := []domain.Principal{f.ownership.owner, f.ownership.owner, f.ownership.peer, f.ownership.outsider}
	want := make(map[domain.Principal][]domain.ReadableDocument, 3)
	wantChunks := make([]string, 0, count)
	var input strings.Builder
	input.WriteString(recallTestHeader())
	for ordinal := range count {
		key := fmt.Sprintf("document-%d", ordinal)
		input.WriteByte('\n')
		input.WriteString(recallTestRecord(key))
		hash := sha256.Sum256([]byte(key))
		p := principals[ordinal%4]
		want[p] = append(want[p], domain.ReadableDocument{
			ID:          recallID("document", hash).String(),
			Incarnation: recallID("incarnation", hash).String(),
		})
		wantChunks = append(wantChunks, recallID("chunk", hash).String())
	}
	require.NoError(t, os.WriteFile(path, []byte(input.String()), 0o600))

	seed, err := seedRecallCorpus(ctx, f, path, count)
	require.NoError(t, err)
	require.Equal(t, count, seed.indexed)

	var assignedCount int
	require.NoError(t, f.owner.Pool.QueryRow(ctx, "SELECT count(*) FROM documents WHERE grant_catalog_assigned").Scan(&assignedCount))
	require.Equal(t, count, assignedCount)

	rows, err := f.owner.Pool.Query(ctx, `
SELECT v.chunk_id FROM chunk_vectors v
JOIN recall_input i ON i.doc = v.document_id
ORDER BY v.ctid`)
	require.NoError(t, err)
	gotChunks, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Equal(t, wantChunks, gotChunks, "chunk_vectors physical order matches input ordinals")

	var firstXmin, lastInBatchXmin, nextBatchXmin string
	require.NoError(t, f.owner.Pool.QueryRow(ctx, `
SELECT d.xmin::text FROM documents d JOIN recall_input i ON i.doc = d.id WHERE i.ordinal = 0`).Scan(&firstXmin))
	require.NoError(t, f.owner.Pool.QueryRow(ctx, `
SELECT d.xmin::text FROM documents d JOIN recall_input i ON i.doc = d.id WHERE i.ordinal = $1`, recallDocumentBatchSize-1).Scan(&lastInBatchXmin))
	require.NoError(t, f.owner.Pool.QueryRow(ctx, `
SELECT d.xmin::text FROM documents d JOIN recall_input i ON i.doc = d.id WHERE i.ordinal = $1`, recallDocumentBatchSize).Scan(&nextBatchXmin))
	require.Equal(t, firstXmin, lastInBatchXmin, "rows in the same batch share one transaction")
	require.NotEqual(t, firstXmin, nextBatchXmin, "subsequent document batch commits in a new transaction")

	reader := GrantReader{Pool: f.serving.Pool}
	for principal, documents := range want {
		scope, scopeErr := reader.DeriveReadScope(ctx, principal, domain.ReadScopeRequest{Membership: count})
		require.NoError(t, scopeErr)
		require.False(t, scope.Exceeded)
		require.ElementsMatch(t, documents, scope.Documents)
	}

	require.NoError(t, seed.addMultiplicity(ctx))
	wantMultiplicity := count + (count-2)/10 + 1
	require.Equal(t, wantMultiplicity, seed.indexed)
	var indexed int
	require.NoError(t, f.owner.Pool.QueryRow(ctx, "SELECT count(*) FROM chunk_vectors").Scan(&indexed))
	require.Equal(t, wantMultiplicity, indexed)
}

func evaluateRecallReport(ctx context.Context, t *testing.T, started time.Time, seed recallSeed, selections []recallSelection, vectors [][]float32, report *recallReport) error {
	t.Helper()
	for _, label := range []string{"one_chunk", "synthetic_extra_chunk"} {
		if label == "synthetic_extra_chunk" {
			setup, cancel := context.WithTimeout(ctx, 30*time.Minute)
			err := seed.addMultiplicity(setup)
			cancel()
			if err != nil {
				return err
			}
		}
		layout, err := evaluateRecallLayout(ctx, seed, selections, vectors, label, t.Logf, started)
		if err != nil {
			return fmt.Errorf("layout %s: %w", label, err)
		}
		report.Layouts = append(report.Layouts, layout)
		for _, index := range layout.Indexes {
			t.Logf("%s %s: %d indexed chunks, %d cells, %d verified ANN observations, %s build, %d bytes, plan classes %v, ANN status %s",
				label, index.Method, layout.Indexed, len(index.Cells), index.VerifiedANN, index.BuildTime, index.Bytes,
				index.PlanClasses, index.ANNStatus)
			logRecallSample(t, label, index)
		}
	}
	return nil
}

func completeRecallReport(ctx context.Context, path string, report *recallReport, evaluate func(*recallReport) error) error {
	if err := evaluate(report); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	report.recallRecommendation = recommendRecallThreshold(report.thresholdEvidence())
	return publishRecallReport(ctx, path, *report)
}

func logRecallSample(t *testing.T, layout string, index recallIndexReport) {
	t.Helper()
	for _, cell := range index.Cells {
		// Show both sample shapes at the 0.1% and 50% member ratios.
		if cell.K != 50 || (cell.Set.Members != 200 && cell.Set.Members != 100_000) {
			continue
		}
		if cell.ANN == nil || cell.ANN.Iteration == "off" ||
			(index.Method == "hnsw" && cell.ANN.Search != 40) ||
			(index.Method == "ivfflat" && cell.ANN.Search != 1) {
			continue
		}
		for _, path := range []string{index.Method, recallNonANN, recallUnavailable, "unknown"} {
			count := cell.Paths[path]
			if count == 0 {
				continue
			}
			p95 := "unavailable"
			if latency := cell.ByPath[path].P95; latency != nil {
				p95 = latency.Round(time.Microsecond).String()
			}
			line := fmt.Sprintf("%s %s %s forced=%t class=%s path=%s members=%d eligible=%d samples=%d p95=%s",
				layout, index.Method, cell.Set.Label, cell.ANN.Forced, cell.PlanClass, path, cell.Set.Members, cell.Set.Eligible, count, p95)
			// Recall is ANN recall only on the index path.
			if path == index.Method {
				strict := "unavailable"
				if mean := cell.meanStrict(path); mean != nil {
					strict = fmt.Sprintf("%.3f", *mean)
				}
				line += " strict_recall@50=" + strict
			}
			t.Log(line)
		}
	}
}

type recallReport struct {
	Version     int            `json:"version"`
	Corpus      recallInput    `json:"corpus"`
	Queries     recallInput    `json:"queries"`
	Environment recallRunInfo  `json:"environment"`
	K           []int          `json:"k"`
	Thresholds  []int          `json:"configured_thresholds"`
	Layouts     []recallLayout `json:"layouts"`
	recallRecommendation
}

type recallLayout struct {
	Label   string              `json:"layout"`
	Indexed int                 `json:"indexed_chunks"`
	Indexes []recallIndexReport `json:"indexes"`
}

type recallIndexReport struct {
	Method       string         `json:"method"`
	Name         string         `json:"index_name"`
	BuildTime    time.Duration  `json:"build_time_ns"`
	Bytes        int64          `json:"index_bytes"`
	Options      map[string]int `json:"index_options"`
	VerifiedANN  int            `json:"verified_ann_samples"`
	PlanTimeouts int            `json:"plan_timeout_samples"`
	PlanClasses  map[string]int `json:"plan_class_counts"`
	ANNStatus    string         `json:"ann_plan_status"`
	Cells        []recallCell   `json:"cells"`
}

// Plan classes describe the plans of a cell's completed samples. Timed-out
// samples have no observed plan and do not change the class.
const (
	recallPlanANN         = "ann"
	recallPlanExact       = "exact"
	recallPlanMixed       = "mixed"
	recallPlanUnavailable = "unavailable"
	recallPlanUnmeasured  = "unmeasured"
)

// ANN plan statuses of an index. A sample verifies the index only when it ran
// on the index and has a recall, so an empty scope verifies nothing.
const (
	recallANNVerified     = "verified"
	recallANNNotChosen    = "not_chosen"
	recallANNUndetermined = "undetermined"
)

func recallPlanClass(paths map[string]int) string {
	var ann, exact, unavailable bool
	for path, count := range paths {
		if count == 0 {
			continue
		}
		switch path {
		case "hnsw", "ivfflat":
			ann = true
		case recallNonANN, string(SearchStrategyExact):
			exact = true
		case recallUnavailable:
			unavailable = true
		}
	}
	kinds := 0
	for _, seen := range []bool{ann, exact, unavailable} {
		if seen {
			kinds++
		}
	}
	switch {
	case kinds > 1:
		return recallPlanMixed
	case ann:
		return recallPlanANN
	case exact:
		return recallPlanExact
	case unavailable:
		return recallPlanUnavailable
	}
	return recallPlanUnmeasured
}

// finishRecallIndex records whether any sample verified the index. A timeout
// outside configured exact search may have hidden an index plan, so without a
// verified sample it leaves the outcome undetermined rather than not chosen.
func finishRecallIndex(index *recallIndexReport) {
	index.VerifiedANN, index.PlanTimeouts = 0, 0
	index.PlanClasses = make(map[string]int)
	for _, cell := range index.Cells {
		index.PlanClasses[cell.PlanClass]++
		index.VerifiedANN += cell.verifiedSamples(index.Method)
		if !cell.configuredExact() {
			index.PlanTimeouts += cell.Statuses[SearchStatusTimeout]
		}
	}
	switch {
	case index.VerifiedANN > 0:
		index.ANNStatus = recallANNVerified
	case index.PlanTimeouts > 0:
		index.ANNStatus = recallANNUndetermined
	default:
		index.ANNStatus = recallANNNotChosen
	}
}

// recallANNStatusNote describes an index without a verified sample. It covers
// only samples with eligible chunks, because an index plan on an empty scope
// has no recall and verifies nothing, and it reports timed-out samples as
// having no known plan rather than as evidence that the index went unused.
func recallANNStatusNote(index recallIndexReport) string {
	switch index.ANNStatus {
	case recallANNNotChosen:
		return fmt.Sprintf("no set-scoped sample with eligible chunks used the index in %d cells", len(index.Cells))
	case recallANNUndetermined:
		return fmt.Sprintf("no completed sample with eligible chunks used the index in %d cells, and %d samples timed out before their plan was known",
			len(index.Cells), index.PlanTimeouts)
	}
	return ""
}

type recallCell struct {
	Set            recallSelection              `json:"set"`
	K              int                          `json:"k"`
	MemberRatio    float64                      `json:"member_ratio"`
	ChunkRatio     float64                      `json:"eligible_chunk_ratio"`
	ANN            *recallANN                   `json:"ann,omitempty"`
	Threshold      *int                         `json:"configured_threshold,omitempty"`
	Observations   []recallObservation          `json:"samples"`
	Paths          map[string]int               `json:"observed_path_counts"`
	Statuses       map[SearchStatus]int         `json:"status_counts"`
	P50            *time.Duration               `json:"p50_ns"`
	P95            *time.Duration               `json:"p95_ns"`
	ByPath         map[string]recallPathLatency `json:"latency_by_path"`
	PlanClass      string                       `json:"plan_class"`
	WarmupTimedOut bool                         `json:"warmup_timed_out,omitempty"`
	elapsed        time.Duration
}

type recallPathLatency struct {
	Samples int            `json:"samples"`
	P50     *time.Duration `json:"p50_ns"`
	P95     *time.Duration `json:"p95_ns"`
}

func (c *recallCell) summarize() {
	var latencies []time.Duration
	grouped := make(map[string][]time.Duration)
	c.Paths = make(map[string]int)
	c.Statuses = make(map[SearchStatus]int)
	for _, row := range c.Observations {
		c.Paths[row.Path]++
		c.Statuses[row.Status]++
		if row.Latency != nil {
			latencies = append(latencies, *row.Latency)
			grouped[row.Path] = append(grouped[row.Path], *row.Latency)
		}
	}
	c.ByPath = make(map[string]recallPathLatency, len(grouped))
	for path, values := range grouped {
		c.ByPath[path] = recallPathLatency{len(values), recallQuantile(values, 50), recallQuantile(values, 95)}
	}
	c.P50 = recallQuantile(latencies, 50)
	c.P95 = recallQuantile(latencies, 95)
	c.PlanClass = recallPlanClass(c.Paths)
}

// configuredExact reports whether the configured strategy must choose exact
// search for this cell, so none of its samples could use the index.
func (c recallCell) configuredExact() bool {
	return c.Threshold != nil && *c.Threshold > 0 && c.Set.Eligible <= *c.Threshold
}

// label names the cell in failure messages: k and the ANN settings, or the
// configured threshold.
func (c recallCell) label() string {
	label := "k " + strconv.Itoa(c.K)
	if c.Threshold != nil {
		return label + ", configured threshold " + strconv.Itoa(*c.Threshold)
	}
	if c.ANN == nil {
		return label
	}
	switch c.ANN.Method {
	case "hnsw":
		label += fmt.Sprintf(", hnsw ef_search %d, iterative_scan %s, max_scan_tuples %d, scan_mem_multiplier %d",
			c.ANN.Search, c.ANN.Iteration, c.ANN.MaxScan, c.ANN.MemoryMultiplier)
	case "ivfflat":
		label += fmt.Sprintf(", ivfflat probes %d, iterative_scan %s, max_probes %d",
			c.ANN.Search, c.ANN.Iteration, c.ANN.MaxScan)
	}
	if c.ANN.Forced {
		label += ", sequential scans off"
	}
	return label
}

// recallCellError adds the held-out query, the cell and the sample it
// produced to a failed comparison, so the log alone identifies the failure.
func recallCellError(queryIndex int, cell *recallCell, row recallObservation, err error) error {
	sample := ""
	if row.Path != "" {
		sample = fmt.Sprintf(", path %s, status %s", row.Path, row.Status)
	}
	if row.Score != nil {
		sample += fmt.Sprintf(", strict recall %s, tie-aware recall %s, returned %d of %d eligible",
			formatRecall(row.Score.Strict), formatRecall(row.Score.TieAware), row.Score.Returned, cell.Set.Eligible)
	}
	return fmt.Errorf("held-out query %d, %s%s: %w", queryIndex, cell.label(), sample, err)
}

// formatRecall prints a recall as the report does, where an empty scope is null.
func formatRecall(value *float64) string {
	if value == nil {
		return "null"
	}
	return strconv.FormatFloat(*value, 'f', -1, 64)
}

// verifiedSamples counts samples on the path that have a recall.
func (c recallCell) verifiedSamples(path string) int {
	count := 0
	for _, row := range c.Observations {
		if row.Path == path && row.Score != nil && row.Score.Strict != nil {
			count++
		}
	}
	return count
}

func (c recallCell) timeouts() int {
	count := c.Statuses[SearchStatusTimeout]
	if c.WarmupTimedOut {
		count++
	}
	return count
}

func (c recallCell) meanStrict(path string) *float64 {
	var sum float64
	count := 0
	for _, row := range c.Observations {
		if row.Path == path && row.Score != nil && row.Score.Strict != nil {
			sum += *row.Score.Strict
			count++
		}
	}
	if count == 0 {
		return nil
	}
	return new(sum / float64(count))
}

func (r recallReport) thresholdEvidence() []recallThresholdEvidence {
	var evidence []recallThresholdEvidence
	for _, layout := range r.Layouts {
		type setKey struct {
			sample string
			size   int
		}
		type baselineCell struct {
			strict            *float64
			samples, verified int
		}
		baseline := make(map[setKey]baselineCell)
		for _, index := range layout.Indexes {
			for _, cell := range index.Cells {
				if cell.K == 50 && cell.Threshold != nil && *cell.Threshold == 0 {
					baseline[setKey{cell.Set.Label, cell.Set.Members}] = baselineCell{
						cell.meanStrict("hnsw"), len(cell.Observations), cell.verifiedSamples("hnsw")}
				}
			}
			for _, cell := range index.Cells {
				if cell.K != 50 || cell.Threshold == nil || *cell.Threshold == 0 {
					continue
				}
				base := baseline[setKey{cell.Set.Label, cell.Set.Members}]
				evidence = append(evidence, recallThresholdEvidence{
					Threshold: *cell.Threshold, K: cell.K, Eligible: cell.Set.Eligible,
					Samples: len(cell.Observations), Exact: cell.Paths[string(SearchStrategyExact)], TimedOut: cell.timeouts(),
					P95: cell.P95, MeanExact: cell.meanStrict(string(SearchStrategyExact)),
					DefaultStrict: base.strict, BaselineSamples: base.samples, BaselineVerified: base.verified,
				})
			}
		}
	}
	return evidence
}

func evaluateRecallLayout(ctx context.Context, seed recallSeed, sets []recallSelection, queries [][]float32, label string,
	logf func(format string, args ...any), started time.Time) (recallLayout, error) {
	layout := recallLayout{Label: label, Indexed: seed.indexed}
	var count int
	err := seed.f.owner.Pool.QueryRow(ctx, `
SELECT count(*) FROM chunk_vectors v JOIN documents d ON d.id=v.document_id AND d.status='completed'`).Scan(&count)
	if err != nil {
		return layout, err
	}
	if count != seed.indexed {
		return layout, errors.New("indexed live chunk count differs from the fixture")
	}
	for _, method := range []string{"hnsw", "ivfflat"} {
		index, variants, err := installRecallIndex(ctx, seed, method)
		if err != nil {
			return layout, err
		}
		logf("%s %s index built in %s, %s since start", label, method, index.BuildTime, time.Since(started))
		if err := verifyRecallControl(ctx, seed, index, variants[0], queries[0]); err != nil {
			return layout, err
		}
		for _, set := range sets {
			setStarted := time.Now()
			selection, err := recallEligibility(ctx, seed, set, label)
			if err != nil {
				return layout, err
			}
			cells := recallCells(selection, seed, variants, method)
			if err := evaluateRecallCells(ctx, seed, index, queries, cells); err != nil {
				return layout, fmt.Errorf("%s %s set with %d members: %w", method, set.Label, set.Members, err)
			}
			index.Cells = append(index.Cells, cells...)
			logf("%s %s set %s/%d done in %s, %s since start", label, method, set.Label, set.Members, time.Since(setStarted), time.Since(started))
		}
		finishRecallIndex(&index)
		if note := recallANNStatusNote(index); note != "" {
			logf("%s %s: %s", label, method, note)
		}
		if _, err := seed.f.owner.Pool.Exec(ctx, "DROP INDEX "+pgx.Identifier{index.Name}.Sanitize()); err != nil {
			return layout, err
		}
		layout.Indexes = append(layout.Indexes, index)
	}
	return layout, nil
}

func recallEligibility(ctx context.Context, seed recallSeed, set recallSelection, layout string) (recallSelection, error) {
	// Derive the expected count from staging and set membership independently of
	// the vector predicates, then verify it through the restricted probe.
	multiplicity := 0
	if layout == "synthetic_extra_chunk" {
		err := seed.f.owner.Pool.QueryRow(ctx, `
SELECT count(*) FROM recall_input i
JOIN grant_catalog_document_set_members m ON m.document_id=i.doc AND m.incarnation=i.incarnation
WHERE m.set_id=$1::uuid AND i.ordinal%10=0
  AND EXISTS (SELECT 1 FROM recall_input b WHERE b.ordinal=i.ordinal+1)`, set.filter.Authorized.DocumentSet.ID).Scan(&multiplicity)
		if err != nil {
			return set, err
		}
	}
	err := inRecallSnapshot(ctx, seed.f.serving, func(tx pgx.Tx) error {
		var err error
		set.Eligible, err = probeRecall(ctx, tx, seed.f.store.table, seed.indexed, set.filter)
		return err
	})
	if err == nil && set.Eligible != set.Members+multiplicity {
		err = errors.New("restricted probe disagrees with fixture membership and multiplicity")
	}
	return set, err
}

func installRecallIndex(parent context.Context, seed recallSeed, method string) (recallIndexReport, []recallANN, error) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Minute)
	defer cancel()
	index, variants, options := recallIndexConfig(seed, method)
	start := time.Now()
	err := pgx.BeginFunc(ctx, seed.f.owner.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
SET LOCAL statement_timeout = '30min';
SET LOCAL maintenance_work_mem = '1GB';
SET LOCAL max_parallel_maintenance_workers = 0`); err != nil {
			return err
		}
		ddl := fmt.Sprintf("CREATE INDEX %s ON %s USING %s (embedding vector_cosine_ops) WITH (%s)",
			pgx.Identifier{index.Name}.Sanitize(), pgx.Identifier{seed.f.store.table}.Sanitize(),
			pgx.Identifier{method}.Sanitize(), options)
		_, err := tx.Exec(ctx, ddl)
		return err
	})
	index.BuildTime = time.Since(start)
	if err != nil {
		return index, nil, err
	}
	if _, analyzeErr := seed.f.owner.Pool.Exec(ctx, recallAnalyze); analyzeErr != nil {
		return index, nil, analyzeErr
	}
	const catalog = `
SELECT am.amname, pg_relation_size(i.indexrelid)
FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
JOIN pg_am am ON am.oid=c.relam
JOIN pg_opclass op ON op.oid=i.indclass[0]
WHERE i.indrelid=to_regclass($1) AND c.relname=$2 AND i.indisvalid AND i.indisready
  AND op.opcname='vector_cosine_ops'`
	var actual string
	err = seed.f.owner.Pool.QueryRow(ctx, catalog, seed.f.store.table, index.Name).Scan(&actual, &index.Bytes)
	if err == nil && actual != method {
		err = errors.New("fixture index has the wrong access method")
	}
	return index, variants, err
}

func recallIndexConfig(seed recallSeed, method string) (recallIndexReport, []recallANN, string) {
	index := recallIndexReport{Method: method, Name: seed.f.hnswName(), Options: map[string]int{"m": 16, "ef_construction": 64}}
	options := "m=16, ef_construction=64"
	search := []int{40, 200}
	iteration := "strict_order"
	maxScan, memory := 20_000, 1
	if method == "ivfflat" {
		lists := (seed.indexed + 999) / 1000
		root := int(math.Ceil(math.Sqrt(float64(lists))))
		index.Name = "idx_" + seed.f.store.table + "_recall_ivfflat"
		index.Options = map[string]int{"lists": lists}
		options = "lists=" + strconv.Itoa(lists)
		search = []int{1, root}
		iteration = "relaxed_order"
		maxScan, memory = min(lists-1, 4*root), 0
	}
	var variants []recallANN
	for _, candidateCount := range search {
		for _, scan := range []string{"off", iteration} {
			for _, forced := range []bool{false, true} {
				variants = append(variants, recallANN{method, candidateCount, scan, maxScan, memory, forced})
			}
		}
	}
	return index, variants, options
}

func recallCells(set recallSelection, seed recallSeed, variants []recallANN, method string) []recallCell {
	var cells []recallCell
	for _, k := range recallKs {
		base := recallCell{Set: set, K: k, MemberRatio: float64(set.Members) / float64(seed.count),
			ChunkRatio: float64(set.Eligible) / float64(seed.indexed)}
		for _, variant := range variants {
			cell := base
			cell.ANN = new(variant)
			cells = append(cells, cell)
		}
		if method == "hnsw" {
			for _, threshold := range recallThresholds {
				cell := base
				cell.Threshold = new(threshold)
				cells = append(cells, cell)
			}
		}
	}
	return cells
}

func evaluateRecallCells(ctx context.Context, seed recallSeed, index recallIndexReport, vectors [][]float32, cells []recallCell) error {
	if len(vectors) != recallMeasurements {
		return errors.New("recall cell requires all held-out measurement queries")
	}
	for i := range cells {
		cell := &cells[i]
		if cell.Threshold == nil {
			continue
		}
		store := *seed.f.store
		store.client, store.exactScopeMax = seed.f.serving, *cell.Threshold
		start := time.Now()
		warm, cancel := context.WithTimeout(ctx, recallCellBudget)
		_, _, err := store.QueryFilteredDetailed(warm, vectors[0], cell.K, cell.Set.filter)
		cell.WarmupTimedOut = err != nil && recallTimedOut(err)
		cancel()
		cell.elapsed = time.Since(start)
		if err != nil && !cell.WarmupTimedOut {
			if ctx.Err() != nil {
				return err
			}
			return fmt.Errorf("warm-up, %s: %w", cell.label(), err)
		}
	}
	for queryIndex, vector := range vectors {
		var ground recallGround
		err := runRecallQuery(ctx, cells, queryIndex, recallOracleBudget, func(ctx context.Context) (pgx.Tx, error) {
			tx, beginErr := beginRecallSnapshot(ctx, seed.f.serving)
			if beginErr != nil {
				return nil, beginErr
			}
			var groundErr error
			ground, groundErr = prepareRecallGround(ctx, tx, seed, index, vector, cells[0].Set)
			return tx, groundErr
		}, func(ctx context.Context, tx pgx.Tx, cell *recallCell) (recallObservation, error) {
			if cell.ANN != nil {
				return compareRecallANN(ctx, tx, seed.f.store, ground, index.Name, *cell.ANN, cell.K)
			}
			return compareRecallConfigured(ctx, tx, seed, index, ground, vector, cell.K, *cell.Threshold)
		})
		if err != nil {
			return err
		}
	}
	for i := range cells {
		if len(cells[i].Observations) != len(vectors) {
			return fmt.Errorf("%s: incomplete recall cell", cells[i].label())
		}
		cells[i].summarize()
	}
	return nil
}

func recallTimeoutObservation() recallObservation {
	return recallObservation{Status: SearchStatusTimeout, Path: "unknown"}
}

func prepareRecallGround(ctx context.Context, tx pgx.Tx, seed recallSeed, index recallIndexReport, vector []float32, set recallSelection) (recallGround, error) {
	ground, err := buildRecallGround(ctx, tx, seed.f.store, vector, seed.indexed, set.filter)
	if err != nil {
		return ground, err
	}
	if ground.eligible != set.Eligible {
		return ground, errors.New("eligible row count changed during the measurement")
	}
	query, args, _ := exactSQL(seed.f.store.table, ground.literal, 50, seed.indexed+1, set.filter)
	uses, err := explainRecall(ctx, tx, seed.f.store.table, index.Name, query, args)
	if err == nil && uses {
		err = errors.New("ground-truth ranking used the active ANN index")
	}
	return ground, err
}

type recallComparison func(context.Context, pgx.Tx, *recallCell) (recallObservation, error)

const recallTimeoutHeadroom = time.Second

func openRecallOracle(parent context.Context, remaining *time.Duration, open func(context.Context) (pgx.Tx, error)) (pgx.Tx, error) {
	start := time.Now()
	defer func() { *remaining -= time.Since(start) }()
	ctx, cancel := context.WithTimeout(parent, *remaining)
	defer cancel()

	// Allow one retry per preparation, with the same deadline for both attempts.
	for range 2 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		tx, err := open(ctx)
		if err == nil {
			err = ctx.Err()
		}
		if err == nil {
			return tx, nil
		}
		if tx != nil {
			// Rollback releases the pool slot even if the deadline has expired.
			_ = tx.Rollback(ctx)
		}
		if !recallTimedOut(err) {
			return nil, err
		}
	}
	return nil, context.DeadlineExceeded
}

func runRecallQuery(ctx context.Context, cells []recallCell, queryIndex int, oracleRemaining time.Duration,
	open func(context.Context) (pgx.Tx, error), compare recallComparison) error {
	var snapshot pgx.Tx
	var oracleUnavailable bool
	closeSnapshot := func() {
		if snapshot != nil {
			_ = rollbackRecall(ctx, snapshot)
			snapshot = nil
		}
	}
	defer closeSnapshot()

	for position := range cells {
		if err := ctx.Err(); err != nil {
			return err
		}
		i := position
		if queryIndex%2 == 1 {
			i = len(cells) - 1 - position
		}
		cell := &cells[i]
		row := recallTimeoutObservation()
		remaining := recallCellBudget - cell.elapsed
		if remaining > recallTimeoutHeadroom && !oracleUnavailable {
			if snapshot == nil {
				var openErr error
				snapshot, openErr = openRecallOracle(ctx, &oracleRemaining, open)
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				if openErr != nil {
					if !recallTimedOut(openErr) {
						return fmt.Errorf("held-out query %d: prepare the exhaustive oracle: %w", queryIndex, openErr)
					}
					oracleUnavailable = true
				}
			}
			if snapshot != nil {
				observation, rollbackFailed, err := measureRecallCell(ctx, snapshot, remaining, cell, compare)
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				switch {
				case err == nil:
					row = observation
				case !recallTimedOut(err):
					return recallCellError(queryIndex, cell, observation, err)
				case rollbackFailed || snapshot.Conn().IsClosed() || snapshot.Conn().PgConn().TxStatus() != 'T':
					// A timeout broke the snapshot. The immutable fixture lets us
					// reopen it for the remaining cells within the query's budget.
					closeSnapshot()
				}
			}
		}
		cell.Observations = append(cell.Observations, row)
	}
	return ctx.Err()
}

func measureRecallCell(parent context.Context, snapshot pgx.Tx, remaining time.Duration, cell *recallCell,
	compare recallComparison) (row recallObservation, rollbackFailed bool, err error) {
	start := time.Now()
	defer func() { cell.elapsed += time.Since(start) }()
	ctx, cancel := context.WithTimeout(parent, remaining)
	defer cancel()

	tx, err := snapshot.Begin(ctx)
	if err != nil {
		return row, false, err
	}
	defer func() {
		rollbackErr := rollbackRecall(parent, tx)
		rollbackFailed = rollbackErr != nil
		if rollbackFailed && (err == nil || recallTimedOut(err) && !snapshot.Conn().IsClosed()) {
			err = rollbackErr
		}
	}()
	// The server should report a timeout before the client wire deadline.
	// Keep a shorter statement timeout configured by the fixture DSN.
	const limit = `
SELECT set_config('statement_timeout', LEAST($1::bigint,
	COALESCE(NULLIF(setting::bigint, 0), $1::bigint))::text, true)
FROM pg_settings WHERE name='statement_timeout'`
	deadline, _ := ctx.Deadline()
	serverMillis := (time.Until(deadline) - recallTimeoutHeadroom).Milliseconds()
	if serverMillis <= 0 {
		return row, false, context.DeadlineExceeded
	}
	if _, limitErr := tx.Exec(ctx, limit, serverMillis); limitErr != nil {
		return row, false, limitErr
	}
	row, err = compare(ctx, tx, cell)
	return row, false, err
}

func compareRecallConfigured(ctx context.Context, tx pgx.Tx, seed recallSeed, index recallIndexReport, ground recallGround, vector []float32, k, threshold int) (recallObservation, error) {
	store := *seed.f.store
	store.client, store.exactScopeMax = seed.f.serving, threshold
	start := time.Now()
	chunks, detail, err := store.QueryFilteredDetailed(ctx, vector, k, ground.filter)
	elapsed := time.Since(start)
	row := recallObservation{Status: detail.Status, Path: string(detail.Strategy)}
	if err != nil {
		return row, err
	}
	wantProbe := threshold > 0
	wantExact := wantProbe && ground.eligible <= threshold
	if detail.Probed != wantProbe || wantProbe && detail.Candidates != min(ground.eligible, threshold+1) ||
		(detail.Strategy == SearchStrategyExact) != wantExact {
		return row, errors.New("configured strategy disagrees with the bounded exact-scope probe")
	}
	row.Latency = &elapsed
	if detail.Strategy == SearchStrategyHNSW {
		if _, settingsErr := tx.Exec(ctx, "SET LOCAL hnsw.iterative_scan = strict_order"); settingsErr != nil {
			return row, settingsErr
		}
		query, args, _ := searchSQL(store.table, ground.literal, k, ground.filter, wantProbe)
		uses, explainErr := explainRecall(ctx, tx, store.table, index.Name, query, args)
		if explainErr != nil {
			return row, explainErr
		}
		if !uses {
			row.Path = recallNonANN
		}
	}
	row.Score, err = compareRecallHits(ctx, tx, store.table, ground, chunks, k)
	if err == nil && wantExact && row.Score.Strict != nil && *row.Score.Strict != 1 {
		err = errors.New("configured exact ranking disagrees with the exhaustive oracle")
	}
	if err == nil {
		err = checkRecallExactPlan(row)
	}
	return row, err
}

func absentRecallDestination(path string) error {
	if path == "" {
		return nil
	}
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return errors.New("recall report destination must not exist")
}

func publishRecallReport(ctx context.Context, path string, report recallReport) error {
	if path == "" {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".quarry-recall-*")
	if err != nil {
		return fmt.Errorf("stage recall report: %w", err)
	}
	defer func() { _ = os.Remove(file.Name()) }()
	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	encodeErr := encoder.Encode(report)
	closeErr := file.Close()
	if err := errors.Join(encodeErr, closeErr, ctx.Err()); err != nil {
		return err
	}
	if err := publishRecallFile(file.Name(), path); err != nil {
		return fmt.Errorf("publish recall report: %w", err)
	}
	return nil
}
