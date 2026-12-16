package postgres

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/moby/moby/api/types/container"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
)

func TestRecallBudgetFollowsTestDeadline(t *testing.T) {
	now := time.Date(2026, time.December, 1, 8, 0, 0, 0, time.UTC)
	tests := []struct {
		name     string
		deadline time.Time
		ok       bool
		want     time.Duration
		wantErr  bool
	}{
		{name: "no deadline", wantErr: true},
		{name: "default go test timeout", deadline: now.Add(10 * time.Minute), ok: true, wantErr: true},
		{name: "exactly the headroom", deadline: now.Add(recallHeadroom), ok: true, wantErr: true},
		{name: "one second of budget", deadline: now.Add(recallHeadroom + time.Second), ok: true, want: time.Second},
		{name: "twelve hours", deadline: now.Add(12 * time.Hour), ok: true, want: 11*time.Hour + 45*time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := recallBudget(tt.deadline, tt.ok, now)
			if tt.wantErr {
				require.ErrorContains(t, err, "-timeout")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestRecallPersistentOracleTimeout(t *testing.T) {
	seed := recallSeed{f: &recallFixture{store: &VectorStore{table: "chunk_vectors"}}, count: recallCorpusRows, indexed: recallCorpusRows}
	index, variants, _ := recallIndexConfig(seed, "hnsw")
	cells := recallCells(recallSelection{Members: 100, Eligible: 100}, seed, variants, index.Method)
	require.Len(t, cells, 39)
	ctx, cancel := context.WithTimeout(t.Context(), 400*time.Millisecond)
	defer cancel()
	opens := 0
	err := runRecallQuery(ctx, cells, 0, recallOracleBudget, func(ctx context.Context) (pgx.Tx, error) {
		opens++
		timer := time.NewTimer(60 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, &pgconn.PgError{Code: "57014"}
		}
	}, func(context.Context, pgx.Tx, *recallCell) (recallObservation, error) {
		t.Fatal("comparison ran without a prepared oracle")
		return recallObservation{}, nil
	})
	require.NoError(t, err, "oracle opened %d times", opens)
	require.Equal(t, 2, opens)
	for _, cell := range cells {
		require.Equal(t, []recallObservation{recallTimeoutObservation()}, cell.Observations)
	}
}

func TestRecallOraclePreparationBudget(t *testing.T) {
	remaining := 200 * time.Millisecond
	tx, err := openRecallOracle(t.Context(), &remaining, func(ctx context.Context) (pgx.Tx, error) {
		timer := time.NewTimer(40 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return &recallOracleTestTx{}, nil
		}
	})
	require.NoError(t, err)
	require.NoError(t, tx.Rollback(t.Context()))
	require.Positive(t, remaining)
	require.LessOrEqual(t, remaining, 160*time.Millisecond)

	var recoveryDeadline time.Time
	failed := &recallOracleTestTx{}
	opens := 0
	tx, err = openRecallOracle(t.Context(), &remaining, func(ctx context.Context) (pgx.Tx, error) {
		opens++
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		if opens == 1 {
			recoveryDeadline = deadline
			require.LessOrEqual(t, time.Until(deadline), remaining)
			return failed, &pgconn.PgError{Code: "57014"}
		}
		require.Equal(t, recoveryDeadline, deadline)
		require.True(t, failed.rolledBack)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, tx)
	require.Equal(t, 2, opens)
	require.Negative(t, remaining)
}

func TestRecallOracleFailurePreventsPublication(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
	}{
		{"unexpected PostgreSQL error", &pgconn.PgError{Code: "42P01"}},
		{"parent canceled", context.Canceled},
		{"parent deadline", context.DeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if errors.Is(test.err, context.DeadlineExceeded) {
				var end context.CancelFunc
				ctx, end = context.WithTimeout(ctx, 200*time.Millisecond)
				defer end()
			}
			previous := recallObservation{Status: SearchStatusOK}
			cells := []recallCell{{Observations: []recallObservation{previous}}, {}}
			path := filepath.Join(t.TempDir(), "report.json")
			failed := &recallOracleTestTx{}
			opens := 0
			err := completeRecallReport(ctx, path, &recallReport{}, func(*recallReport) error {
				return runRecallQuery(ctx, cells, 0, recallOracleBudget, func(ctx context.Context) (pgx.Tx, error) {
					opens++
					if opens == 1 {
						return failed, &pgconn.PgError{Code: "57014"}
					}
					require.True(t, failed.rolledBack)
					switch {
					case errors.Is(test.err, context.Canceled):
						cancel()
					case errors.Is(test.err, context.DeadlineExceeded):
						<-ctx.Done()
					}
					return nil, test.err
				}, func(context.Context, pgx.Tx, *recallCell) (recallObservation, error) {
					t.Fatal("comparison ran without a prepared oracle")
					return recallObservation{}, nil
				})
			})
			require.ErrorIs(t, err, test.err)
			require.Equal(t, 2, opens)
			require.Equal(t, []recallObservation{previous}, cells[0].Observations)
			require.Empty(t, cells[1].Observations)
			require.NoFileExists(t, path)
		})
	}
}

type recallOracleTestTx struct {
	pgx.Tx
	rolledBack bool
}

func (tx *recallOracleTestTx) Rollback(context.Context) error {
	tx.rolledBack = true
	return nil
}

// recallMeasureTestTx serves as a snapshot and as the savepoints inside it.
type recallMeasureTestTx struct{ recallOracleTestTx }

func (tx *recallMeasureTestTx) Begin(context.Context) (pgx.Tx, error) { return tx, nil }

func (tx *recallMeasureTestTx) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

type recallTestRow struct {
	plan []byte
	err  error
}

func (r recallTestRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) != 1 {
		return errors.New("unexpected scan destination count")
	}
	target, ok := dest[0].(*[]byte)
	if !ok {
		return errors.New("unexpected scan destination type")
	}
	*target = slices.Clone(r.plan)
	return nil
}

type recallANNTestTx struct {
	recallMeasureTestTx
	execErr    error
	explainRow recallTestRow
	queryErr   error
}

func (tx *recallANNTestTx) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, tx.execErr
}

func (tx *recallANNTestTx) QueryRow(context.Context, string, ...any) pgx.Row {
	return tx.explainRow
}

func (tx *recallANNTestTx) Query(context.Context, string, ...any) (pgx.Rows, error) {
	if tx.queryErr != nil {
		return nil, tx.queryErr
	}
	return nil, errors.New("unexpected query")
}

func TestCompareRecallANNReportsOnlyObservedPath(t *testing.T) {
	const index = "idx_chunk_vectors_recall_hnsw"
	store := &VectorStore{table: "chunk_vectors"}
	hnsw := recallANN{Method: "hnsw", Search: 40, Iteration: "strict_order", MaxScan: 20_000, MemoryMultiplier: 1}
	cell := recallCell{K: 5, ANN: &hnsw}
	resolved := recallGround{literal: "[1,0]"}
	indexPlan := []byte(`[{"Plan":{"Node Type":"Index Scan","Relation Name":"chunk_vectors","Index Name":"` + index + `"}}]`)
	seqPlan := []byte(`[{"Plan":{"Node Type":"Seq Scan","Relation Name":"chunk_vectors"}}]`)

	t.Run("unknown method", func(t *testing.T) {
		unknown := recallCell{K: 5, ANN: &recallANN{Method: "diskann", Search: 1, Iteration: "off"}}
		row, err := compareRecallANN(t.Context(), nil, nil, recallGround{}, "", *unknown.ANN, 5)
		require.Error(t, err)
		require.Zero(t, row)
		require.EqualError(t, recallCellError(2, &unknown, row, err), "held-out query 2, k 5: unknown pgvector recall method")
	})

	t.Run("set_config error", func(t *testing.T) {
		applyErr := &pgconn.PgError{Code: "42704", Message: "unrecognized configuration parameter"}
		tx := &recallANNTestTx{execErr: applyErr}
		row, err := compareRecallANN(t.Context(), tx, store, resolved, index, hnsw, 5)
		require.ErrorIs(t, err, applyErr)
		require.Zero(t, row)
		require.EqualError(t, recallCellError(2, &cell, row, err),
			"held-out query 2, "+cell.label()+": "+applyErr.Error())
	})

	t.Run("unresolved filter", func(t *testing.T) {
		tx := &recallANNTestTx{}
		unresolved := recallGround{literal: "[1,0]", filter: domain.VectorFilter{DocumentIDs: []string{}}}
		row, err := compareRecallANN(t.Context(), tx, store, unresolved, index, hnsw, 5)
		require.Error(t, err)
		require.Zero(t, row)
		require.EqualError(t, recallCellError(2, &cell, row, err),
			"held-out query 2, "+cell.label()+": ANN comparison requires a resolved filter")
	})

	t.Run("explain error", func(t *testing.T) {
		explainErr := errors.New("explain failed")
		tx := &recallANNTestTx{explainRow: recallTestRow{err: explainErr}}
		row, err := compareRecallANN(t.Context(), tx, store, resolved, index, hnsw, 5)
		require.ErrorIs(t, err, explainErr)
		require.Zero(t, row)
		require.EqualError(t, recallCellError(2, &cell, row, err),
			"held-out query 2, "+cell.label()+": explain failed")
	})

	t.Run("invalid explain JSON", func(t *testing.T) {
		tx := &recallANNTestTx{explainRow: recallTestRow{plan: []byte(`[{}]`)}}
		row, err := compareRecallANN(t.Context(), tx, store, resolved, index, hnsw, 5)
		require.Error(t, err)
		require.Zero(t, row)
		require.EqualError(t, recallCellError(2, &cell, row, err),
			"held-out query 2, "+cell.label()+": invalid PostgreSQL EXPLAIN JSON")
	})

	t.Run("scan error on index path", func(t *testing.T) {
		scanErr := errors.New("scan failed")
		tx := &recallANNTestTx{explainRow: recallTestRow{plan: indexPlan}, queryErr: scanErr}
		row, err := compareRecallANN(t.Context(), tx, store, resolved, index, hnsw, 5)
		require.ErrorIs(t, err, scanErr)
		require.Equal(t, recallObservation{Path: "hnsw", Status: SearchStatusError}, row)
		require.EqualError(t, recallCellError(2, &cell, row, err),
			"held-out query 2, "+cell.label()+", path hnsw, status error: scan failed")
	})

	t.Run("scan error on non-ANN path", func(t *testing.T) {
		scanErr := errors.New("scan failed")
		tx := &recallANNTestTx{explainRow: recallTestRow{plan: seqPlan}, queryErr: scanErr}
		row, err := compareRecallANN(t.Context(), tx, store, resolved, index, hnsw, 5)
		require.ErrorIs(t, err, scanErr)
		require.Equal(t, recallObservation{Path: recallNonANN, Status: SearchStatusError}, row)
		require.EqualError(t, recallCellError(2, &cell, row, err),
			"held-out query 2, "+cell.label()+", path exact/non-ann, status error: scan failed")
	})

	t.Run("forced unavailable skips scan", func(t *testing.T) {
		forced := hnsw
		forced.Forced = true
		tx := &recallANNTestTx{explainRow: recallTestRow{plan: seqPlan}, queryErr: errors.New("scan must not run")}
		row, err := compareRecallANN(t.Context(), tx, store, resolved, index, forced, 5)
		require.NoError(t, err)
		require.Equal(t, recallObservation{Path: recallUnavailable, Status: SearchStatusOK}, row)
	})
}

func TestRecallCellErrorNamesTheCell(t *testing.T) {
	high, low, lower := 0.98, 0.5, 1.0/3
	configured := recallCell{Set: recallSelection{Eligible: 200}, K: 50, Threshold: new(1000)}
	forced := recallCell{Set: recallSelection{Eligible: 30_000}, K: 50,
		ANN: &recallANN{Method: "hnsw", Search: 200, Iteration: "strict_order", MaxScan: 20_000, MemoryMultiplier: 1, Forced: true}}
	probes := recallCell{Set: recallSelection{Eligible: 3}, K: 5,
		ANN: &recallANN{Method: "ivfflat", Search: 10, Iteration: "relaxed_order", MaxScan: 100}}
	const forcedLabel = "k 50, hnsw ef_search 200, iterative_scan strict_order, max_scan_tuples 20000, " +
		"scan_mem_multiplier 1, sequential scans off"
	const probesLabel = "k 5, ivfflat probes 10, iterative_scan relaxed_order, max_probes 100"
	for _, test := range []struct {
		name string
		cell recallCell
		row  recallObservation
		want string
	}{
		{"configured threshold", configured,
			recallObservation{Status: SearchStatusOK, Path: "exact", Score: &recallScore{Returned: 50, Strict: &high, TieAware: &high}},
			"k 50, configured threshold 1000, path exact, status ok, strict recall 0.98, tie-aware recall 0.98, returned 50 of 200 eligible"},
		{"forced HNSW without the index", forced,
			recallObservation{Status: SearchStatusPartial, Path: recallNonANN, Score: &recallScore{Returned: 49, Strict: &low, TieAware: &lower}},
			forcedLabel + ", path exact/non-ann, status partial, strict recall 0.5, tie-aware recall 0.3333333333333333, returned 49 of 30000 eligible"},
		{"IVFFlat without a score", probes, recallObservation{Status: SearchStatusOK, Path: "ivfflat"},
			probesLabel + ", path ivfflat, status ok"},
		{"empty scope", recallCell{K: 50, Threshold: new(0)},
			recallObservation{Status: SearchStatusOK, Path: "hnsw", Score: &recallScore{}},
			"k 50, configured threshold 0, path hnsw, status ok, strict recall null, tie-aware recall null, returned 0 of 0 eligible"},
		{"no observed path", probes, recallObservation{Status: SearchStatusError}, probesLabel},
		{"cell without settings", recallCell{K: 5}, recallObservation{}, "k 5"},
	} {
		t.Run(test.name, func(t *testing.T) {
			failure := errors.New("check failed")
			err := recallCellError(7, &test.cell, test.row, failure)
			require.ErrorIs(t, err, failure)
			require.EqualError(t, err, "held-out query 7, "+test.want+": check failed")
		})
	}
}

func TestRunRecallQueryNamesFailingCell(t *testing.T) {
	t.Run("comparison", func(t *testing.T) {
		cells := []recallCell{
			{Set: recallSelection{Eligible: 200}, K: 50, Threshold: new(1000)},
			{Set: recallSelection{Eligible: 200}, K: 10, ANN: &recallANN{Method: "hnsw", Search: 40, Iteration: "off", MaxScan: 20_000, MemoryMultiplier: 1}},
		}
		failure := errors.New("configured exact ranking disagrees with the exhaustive oracle")
		value := 0.98
		err := runRecallQuery(t.Context(), cells, 3, recallOracleBudget, func(context.Context) (pgx.Tx, error) {
			return &recallMeasureTestTx{}, nil
		}, func(_ context.Context, _ pgx.Tx, cell *recallCell) (recallObservation, error) {
			if cell.ANN != nil {
				return recallObservation{Status: SearchStatusOK}, nil
			}
			return recallObservation{Status: SearchStatusOK, Path: "exact",
				Score: &recallScore{Returned: 50, Strict: &value, TieAware: &value}}, failure
		})
		require.ErrorIs(t, err, failure)
		require.EqualError(t, err, "held-out query 3, k 50, configured threshold 1000, path exact, status ok, "+
			"strict recall 0.98, tie-aware recall 0.98, returned 50 of 200 eligible: "+failure.Error())
		require.Equal(t, []recallObservation{{Status: SearchStatusOK}}, cells[1].Observations)
		require.Empty(t, cells[0].Observations)
	})

	t.Run("oracle preparation", func(t *testing.T) {
		err := runRecallQuery(t.Context(), []recallCell{{K: 5}}, 3, recallOracleBudget, func(context.Context) (pgx.Tx, error) {
			return nil, &pgconn.PgError{Code: "42P01"}
		}, func(context.Context, pgx.Tx, *recallCell) (recallObservation, error) {
			t.Fatal("comparison ran without a prepared oracle")
			return recallObservation{}, nil
		})
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		require.ErrorContains(t, err, "held-out query 3: prepare the exhaustive oracle: ")
	})
}

func TestEvaluateRecallCellsNamesFailingCell(t *testing.T) {
	seed := recallSeed{f: &recallFixture{store: &VectorStore{table: "chunk_vectors"}}}
	vectors := make([][]float32, recallMeasurements)
	// The store rejects a top k above its limit before it reaches a connection.
	rejected := func() []recallCell { return []recallCell{{K: 10_001, Threshold: new(0)}} }

	t.Run("warm-up", func(t *testing.T) {
		err := evaluateRecallCells(t.Context(), seed, recallIndexReport{}, vectors, rejected())
		require.EqualError(t, err, "warm-up, k 10001, configured threshold 0: postgres: topK must not exceed 10000")
	})

	t.Run("canceled warm-up stays bare", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := evaluateRecallCells(ctx, seed, recallIndexReport{}, vectors, rejected())
		require.EqualError(t, err, "postgres: topK must not exceed 10000")
	})

	t.Run("incomplete cell", func(t *testing.T) {
		// A cell without budget left records a timeout for every query, so one
		// earlier sample leaves it with more samples than queries.
		cells := []recallCell{{K: 50, ANN: &recallANN{Method: "ivfflat", Search: 10, Iteration: "off", MaxScan: 100},
			Observations: []recallObservation{recallTimeoutObservation()}, elapsed: recallCellBudget}}
		err := evaluateRecallCells(t.Context(), seed, recallIndexReport{}, vectors, cells)
		require.EqualError(t, err, "k 50, ivfflat probes 10, iterative_scan off, max_probes 100: incomplete recall cell")
	})
}

func TestRecallOptInAndPublication(t *testing.T) {
	for _, value := range []string{"", "0", "true", "2"} {
		paths, enabled, err := getRecallPaths(func(key string) string {
			require.Equal(t, recallOptIn, key, "disabled evaluation must not access other inputs")
			return value
		})
		require.NoError(t, err)
		require.False(t, enabled)
		require.Empty(t, paths)
	}
	_, enabled, err := getRecallPaths(func(key string) string {
		if key == recallOptIn {
			return "1"
		}
		return ""
	})
	require.True(t, enabled)
	require.Error(t, err)

	ctx := t.Context()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	const name = "complete.json"
	path := filepath.Join(dir, name)
	want := recallReport{Version: 2, recallRecommendation: recallRecommendation{Reason: recallReasonNoBaseline, Candidates: 1}}
	require.NoError(t, absentRecallDestination(path))
	require.NoError(t, publishRecallReport(ctx, path, want))
	before, err := root.ReadFile(name)
	require.NoError(t, err)
	require.Contains(t, string(before), `"recommendation_reason": "no_verified_hnsw_baseline"`)
	require.Contains(t, string(before), `"recommended_exact_scope_max": 0`)
	var actual recallReport
	require.NoError(t, json.Unmarshal(before, &actual))
	require.Equal(t, want, actual)

	require.Error(t, absentRecallDestination(path))
	require.Error(t, publishRecallReport(ctx, path, recallReport{Version: 3}))
	after, err := root.ReadFile(name)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Error(t, publishRecallReport(ctx, filepath.Join(dir, "missing", "report.json"), want))
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, publishRecallReport(canceled, filepath.Join(dir, "canceled.json"), want), context.Canceled)
	files, err := fs.ReadDir(root.FS(), ".")
	require.NoError(t, err)
	require.Len(t, files, 1)

	concurrent := filepath.Join(dir, "race.json")
	finished := make(chan error, 2)
	for range 2 {
		go func() { finished <- publishRecallReport(ctx, concurrent, want) }()
	}
	winners := 0
	for range 2 {
		if err := <-finished; err == nil {
			winners++
		} else {
			require.True(t, errors.Is(err, os.ErrExist))
		}
	}
	require.Equal(t, 1, winners)
}

func TestRecallMatrixAndThresholdGrouping(t *testing.T) {
	seed := recallSeed{f: &recallFixture{store: &VectorStore{table: "chunk_vectors"}}, count: recallCorpusRows, indexed: recallCorpusRows}
	set := recallSelection{Label: "hash", Members: 100, Eligible: 100}
	hnsw, variants, _ := recallIndexConfig(seed, "hnsw")
	cells := recallCells(set, seed, variants, hnsw.Method)
	require.Len(t, cells, 39)
	require.Equal(t, cells, recallCells(set, seed, variants, hnsw.Method))
	require.Equal(t, .0005, cells[0].MemberRatio)
	ivf, variants, _ := recallIndexConfig(seed, "ivfflat")
	require.Equal(t, 200, ivf.Options["lists"])
	require.Len(t, recallCells(set, seed, variants, ivf.Method), 24)
	require.Equal(t, 15, variants[len(variants)-1].Search)
	require.Equal(t, 60, variants[len(variants)-1].MaxScan)

	baseline := recallCell{Set: set, K: 50, Threshold: new(0)}
	baseline.Observations = []recallObservation{
		{Path: "hnsw", Score: &recallScore{Strict: new(.8)}},
		{Path: recallNonANN, Score: &recallScore{Strict: new(1.0)}},
	}
	exact := recallCell{Set: set, K: 50, Threshold: new(100)}
	for range recallMeasurements {
		exact.Observations = append(exact.Observations, recallObservation{
			Path: string(SearchStrategyExact), Status: SearchStatusOK,
			Latency: new(recallCellBudget / 30_000), Score: &recallScore{Strict: new(1.0)},
		})
	}
	exact.summarize()
	report := recallReport{Layouts: []recallLayout{{Indexes: []recallIndexReport{{Cells: []recallCell{baseline, exact}}}}}}
	require.Equal(t, 100, recommendRecallThreshold(report.thresholdEvidence()).Cutoff)
	exact.Observations = append(exact.Observations[:recallMeasurements-1], recallTimeoutObservation())
	exact.summarize()
	exact.Set.Label = "correlated"
	report.Layouts = append(report.Layouts, recallLayout{Indexes: []recallIndexReport{{Cells: []recallCell{exact}}}})
	require.Zero(t, recommendRecallThreshold(report.thresholdEvidence()).Cutoff, "a timeout in another layout disqualifies the threshold")
}

func TestRecallPlanClass(t *testing.T) {
	for _, test := range []struct {
		paths map[string]int
		want  string
	}{
		{map[string]int{"hnsw": 30}, recallPlanANN},
		{map[string]int{"ivfflat": 5, "unknown": 25}, recallPlanANN},
		{map[string]int{recallNonANN: 30}, recallPlanExact},
		{map[string]int{string(SearchStrategyExact): 30}, recallPlanExact},
		{map[string]int{string(SearchStrategyExact): 10, recallNonANN: 20}, recallPlanExact},
		{map[string]int{"hnsw": 2, recallNonANN: 28}, recallPlanMixed},
		{map[string]int{"hnsw": 1, recallUnavailable: 29}, recallPlanMixed},
		{map[string]int{recallNonANN: 1, recallUnavailable: 29}, recallPlanMixed},
		{map[string]int{"hnsw": 0, recallNonANN: 30}, recallPlanExact},
		{map[string]int{recallUnavailable: 30}, recallPlanUnavailable},
		{map[string]int{recallUnavailable: 1, "unknown": 29}, recallPlanUnavailable},
		{map[string]int{"unknown": 30}, recallPlanUnmeasured},
		{map[string]int{}, recallPlanUnmeasured},
		{nil, recallPlanUnmeasured},
	} {
		require.Equal(t, test.want, recallPlanClass(test.paths), "%v", test.paths)
	}

	cell := recallCell{Observations: []recallObservation{
		{Path: "hnsw", Score: &recallScore{Strict: new(.9)}}, recallTimeoutObservation(),
	}}
	cell.summarize()
	require.Equal(t, recallPlanANN, cell.PlanClass, "a timeout does not change the class")
}

func TestRecallIndexWithoutVerifiedANN(t *testing.T) {
	exactCell := func(threshold *int, eligible int, rows ...recallObservation) recallCell {
		cell := recallCell{Set: recallSelection{Eligible: eligible}, K: 50, Threshold: threshold, Observations: rows}
		if threshold == nil {
			cell.ANN = &recallANN{Method: "hnsw"}
		}
		cell.summarize()
		return cell
	}
	nonANN := recallObservation{Path: recallNonANN, Status: SearchStatusOK, Score: &recallScore{Strict: new(1.0), TieAware: new(1.0)}}
	configured := recallObservation{Path: string(SearchStrategyExact), Status: SearchStatusOK, Score: &recallScore{Strict: new(1.0)}}
	verified := recallObservation{Path: "hnsw", Status: SearchStatusOK, Score: &recallScore{Strict: new(.8), TieAware: new(.8)}}
	emptyScope := recallObservation{Path: "hnsw", Status: SearchStatusOK, Score: &recallScore{}}

	for _, test := range []struct {
		name     string
		cells    []recallCell
		status   string
		verified int
		timeouts int
		classes  map[string]int
	}{
		{"every sample on an exact plan", []recallCell{exactCell(nil, 10, nonANN, nonANN), exactCell(new(0), 10, nonANN, nonANN)},
			recallANNNotChosen, 0, 0, map[string]int{recallPlanExact: 2}},
		{"one verified sample", []recallCell{exactCell(nil, 10, nonANN, verified), exactCell(nil, 10, nonANN)},
			recallANNVerified, 1, 0, map[string]int{recallPlanMixed: 1, recallPlanExact: 1}},
		{"an index plan on an empty scope verifies nothing", []recallCell{exactCell(nil, 0, emptyScope), exactCell(nil, 10, nonANN)},
			recallANNNotChosen, 0, 0, map[string]int{recallPlanANN: 1, recallPlanExact: 1}},
		{"a timed-out ANN sample leaves the plan undetermined", []recallCell{exactCell(nil, 10, nonANN, recallTimeoutObservation())},
			recallANNUndetermined, 0, 1, map[string]int{recallPlanExact: 1}},
		{"a timeout in configured exact search is no plan choice", []recallCell{
			exactCell(new(100), 100, configured, recallTimeoutObservation()), exactCell(nil, 100, nonANN)},
			recallANNNotChosen, 0, 0, map[string]int{recallPlanExact: 2}},
		{"a timeout in configured HNSW search may hide the index", []recallCell{
			exactCell(new(100), 101, nonANN, recallTimeoutObservation()), exactCell(new(0), 100, recallTimeoutObservation())},
			recallANNUndetermined, 0, 2, map[string]int{recallPlanExact: 1, recallPlanUnmeasured: 1}},
		{"a verified sample settles the status despite timeouts", []recallCell{exactCell(nil, 10, verified, recallTimeoutObservation())},
			recallANNVerified, 1, 1, map[string]int{recallPlanANN: 1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			index := recallIndexReport{Method: "hnsw", Cells: test.cells}
			finishRecallIndex(&index)
			require.Equal(t, test.status, index.ANNStatus)
			require.Equal(t, test.verified, index.VerifiedANN)
			require.Equal(t, test.timeouts, index.PlanTimeouts)
			require.Equal(t, test.classes, index.PlanClasses)
			note := recallANNStatusNote(index)
			if test.status == recallANNVerified {
				require.Empty(t, note)
			} else {
				require.Contains(t, note, " sample with eligible chunks used the index", "an empty scope verifies nothing")
			}
		})
	}
}

// The threshold reason reads only the default-threshold baseline at k=50 of
// each included set, so it says nothing about the set's other cells: here the
// forced cell and the k=5 baseline run on the index, which is verified, while
// the k=50 baseline runs exact plans and the cutoff is 0 for lack of a
// verified baseline.
func TestRecallBaselineReasonIgnoresOtherCells(t *testing.T) {
	set := recallSelection{Label: "hash", Members: 200, Eligible: 200}
	cell := func(k int, ann *recallANN, threshold *int, row recallObservation) recallCell {
		c := recallCell{Set: set, K: k, ANN: ann, Threshold: threshold}
		for range recallMeasurements {
			c.Observations = append(c.Observations, row)
		}
		c.summarize()
		return c
	}
	onIndex := recallObservation{Path: "hnsw", Status: SearchStatusOK, Latency: new(time.Millisecond),
		Score: &recallScore{Strict: new(.9), TieAware: new(.9)}}
	nonANN := recallObservation{Path: recallNonANN, Status: SearchStatusOK, Latency: new(time.Millisecond),
		Score: &recallScore{Strict: new(1.0), TieAware: new(1.0)}}
	configured := recallObservation{Path: string(SearchStrategyExact), Status: SearchStatusOK, Latency: new(time.Millisecond),
		Score: &recallScore{Strict: new(1.0)}}
	index := recallIndexReport{Method: "hnsw", Cells: []recallCell{
		cell(50, &recallANN{Method: "hnsw", Search: 200, Iteration: "strict_order"}, nil, onIndex),
		cell(5, nil, new(0), onIndex),
		cell(50, nil, new(0), nonANN),
		cell(50, nil, new(1000), configured),
	}}
	finishRecallIndex(&index)
	require.Equal(t, recallANNVerified, index.ANNStatus)
	require.Equal(t, 2*recallMeasurements, index.VerifiedANN)
	require.Equal(t, map[string]int{recallPlanANN: 2, recallPlanExact: 2}, index.PlanClasses)

	report := recallReport{Layouts: []recallLayout{{Indexes: []recallIndexReport{index}}}}
	require.Equal(t, recallRecommendation{Reason: recallReasonNoBaseline, Candidates: 1, BaselineSamples: recallMeasurements},
		recommendRecallThreshold(report.thresholdEvidence()))
}

func TestRecallExactPlanMatchesOracle(t *testing.T) {
	score := func(strict, tieAware float64) *recallScore {
		return &recallScore{Strict: new(strict), TieAware: new(tieAware)}
	}
	require.NoError(t, checkRecallExactPlan(recallObservation{Path: recallNonANN, Score: score(1, 1)}))
	require.NoError(t, checkRecallExactPlan(recallObservation{Path: recallNonANN, Score: score(.98, 1)}),
		"a chunk tied across rank k is a correct exact result")
	require.ErrorContains(t, checkRecallExactPlan(recallObservation{Path: recallNonANN, Score: score(.98, .98)}),
		"non-ANN plan disagrees with the exhaustive oracle")
	require.NoError(t, checkRecallExactPlan(recallObservation{Path: recallNonANN, Score: &recallScore{}}), "empty scope")
	require.NoError(t, checkRecallExactPlan(recallObservation{Path: "hnsw", Score: score(.8, .8)}))
	require.NoError(t, checkRecallExactPlan(recallObservation{Path: recallUnavailable}))
}

type recallContainerInfo struct {
	Image    string `json:"image,omitempty"`
	Memory   int64  `json:"requested_memory_bytes,omitempty"`
	NanoCPUs int64  `json:"requested_cpu_nanocores,omitempty"`
}

func (c *recallContainerInfo) Customize(req *testcontainers.GenericContainerRequest) error {
	c.Image = req.Image
	configure := req.HostConfigModifier
	req.HostConfigModifier = func(config *container.HostConfig) {
		if configure != nil {
			configure(config)
		}
		c.Memory, c.NanoCPUs = config.Memory, config.NanoCPUs
	}
	return nil
}

type recallRunInfo struct {
	FixtureMode     string              `json:"fixture_mode"`
	Container       recallContainerInfo `json:"container"`
	Repository      string              `json:"repository_revision"`
	GoVersion       string              `json:"go_version"`
	PostgresVersion string              `json:"postgres_version"`
	PostgresBuild   string              `json:"postgres_build"`
	VectorVersion   string              `json:"pgvector_version"`
	ClientOS        string              `json:"client_os"`
	ClientArch      string              `json:"client_arch"`
	ClientCPUs      int                 `json:"client_logical_cpus"`
	ClientRAM       *uint64             `json:"client_memory_bytes"`
	ServingSettings map[string]string   `json:"effective_serving_settings"`
	IndexSettings   map[string]string   `json:"index_build_settings"`
	QueryExecMode   string              `json:"query_exec_mode"`
}

func recallEnvironment(ctx context.Context, f *recallFixture, containerInfo recallContainerInfo) (recallRunInfo, error) {
	mode := "configured test service"
	if containerInfo.Image != "" {
		mode = "disposable pgvector container"
	}
	info := recallRunInfo{
		FixtureMode: mode, Container: containerInfo, GoVersion: runtime.Version(),
		ClientOS: runtime.GOOS, ClientArch: runtime.GOARCH, ClientCPUs: runtime.NumCPU(), ClientRAM: recallRAM(ctx),
		ServingSettings: make(map[string]string),
		IndexSettings:   map[string]string{"maintenance_work_mem": "1GB", "max_parallel_maintenance_workers": "0"},
		QueryExecMode:   f.serving.Pool.Config().ConnConfig.DefaultQueryExecMode.String(),
	}
	revision, err := exec.CommandContext(ctx, "git", "rev-parse", "HEAD").Output()
	if err != nil {
		return info, err
	}
	info.Repository = strings.TrimSpace(string(revision))
	err = f.owner.Pool.QueryRow(ctx, `
SELECT current_setting('server_version'), version(), extversion FROM pg_extension WHERE extname='vector'`).
		Scan(&info.PostgresVersion, &info.PostgresBuild, &info.VectorVersion)
	if err != nil {
		return info, err
	}
	err = inRecallSnapshot(ctx, f.serving, func(tx pgx.Tx) error {
		// Load pgvector in this backend before reading its GUCs.
		if _, vectorErr := tx.Exec(ctx, "SELECT '[1]'::vector"); vectorErr != nil {
			return vectorErr
		}
		settings := []string{"work_mem", "statement_timeout", "enable_seqscan", "enable_indexscan", "enable_bitmapscan",
			"random_page_cost", "effective_cache_size", "max_parallel_workers_per_gather",
			"hnsw.ef_search", "hnsw.max_scan_tuples", "hnsw.scan_mem_multiplier",
			"ivfflat.probes", "ivfflat.max_probes"}
		rows, queryErr := tx.Query(ctx, "SELECT name,current_setting(name) FROM unnest($1::text[]) AS s(name)", settings)
		if queryErr != nil {
			return queryErr
		}
		defer rows.Close()
		for rows.Next() {
			var name, value string
			if scanErr := rows.Scan(&name, &value); scanErr != nil {
				return scanErr
			}
			info.ServingSettings[name] = value
		}
		info.ServingSettings["hnsw.iterative_scan"] = "strict_order"
		return rows.Err()
	})
	return info, err
}

func recallRAM(ctx context.Context) *uint64 {
	switch runtime.GOOS {
	case "darwin":
		output, err := exec.CommandContext(ctx, "sysctl", "-n", "hw.memsize").Output()
		value, parseErr := strconv.ParseUint(strings.TrimSpace(string(output)), 10, 64)
		if err == nil && parseErr == nil {
			return &value
		}
	case "linux":
		file, err := os.Open("/proc/meminfo")
		if err != nil {
			return nil
		}
		defer func() { _ = file.Close() }()
		scanner := bufio.NewScanner(file)
		for scanner.Scan() {
			fields := strings.Fields(scanner.Text())
			if len(fields) != 3 || fields[0] != "MemTotal:" || fields[2] != "kB" {
				continue
			}
			value, err := strconv.ParseUint(fields[1], 10, 64)
			if err == nil {
				return new(value * 1024)
			}
		}
	}
	return nil
}
