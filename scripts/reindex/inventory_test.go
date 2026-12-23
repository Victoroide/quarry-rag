package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
)

type inventoryPageRequest struct {
	after string
	limit int
}

type pagedSource struct {
	t             *testing.T
	ids           []string
	requests      []inventoryPageRequest
	probes        []string
	afterScan     string
	pageErr       error
	checkpointErr error
	probeErr      error
	unregistered  bool
	orphanCount   int
	orphanErr     error
	orphanReads   []string
}

func (s *pagedSource) DocumentRevisions(_ context.Context, after string, limit int) ([]pgstore.DocumentRevision, error) {
	s.requests = append(s.requests, inventoryPageRequest{after, limit})
	if len(s.requests) == 2 && s.pageErr != nil {
		return nil, s.pageErr
	}
	var page []pgstore.DocumentRevision
	for _, id := range s.ids {
		if id > after {
			page = append(page, pgstore.DocumentRevision{ID: id, Chunks: 1, DeclaredChunks: 1})
			if len(page) == limit {
				break
			}
		}
	}
	return page, nil
}

func (s *pagedSource) HasDocumentsAfter(_ context.Context, after string) (bool, error) {
	s.probes = append(s.probes, after)
	if s.probeErr != nil {
		return false, s.probeErr
	}
	if s.afterScan > after {
		return true, nil
	}
	for _, id := range s.ids {
		if id > after {
			return true, nil
		}
	}
	return false, nil
}

func (s *pagedSource) GenerationCheckpoints(_ context.Context, _ string, _ []string) (map[string]pgstore.Checkpoint, error) {
	s.t.Helper()
	require.False(s.t, s.unregistered, "unregistered inventory must skip checkpoint reads")
	if len(s.requests) == 2 {
		return nil, s.checkpointErr
	}
	return nil, nil
}

func (s *pagedSource) CountOrphanedGenerationDocuments(_ context.Context, generation string) (int, error) {
	s.t.Helper()
	require.False(s.t, s.unregistered, "unregistered inventory must skip orphan reads")
	s.orphanReads = append(s.orphanReads, generation)
	return s.orphanCount, s.orphanErr
}

func TestScanPlanCountsOrphans(t *testing.T) {
	t.Parallel()
	failure := errors.New("orphan count failed")
	for _, tt := range []struct {
		name string
		err  error
	}{
		{name: "full_count"},
		{name: "count_error", err: failure},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			src := pagedSource{t: t, ids: []string{"a"}, orphanCount: 3, orphanErr: tt.err}
			opts := options{Page: 100, MaxDocuments: 2}
			var report inventoryReport
			err := scanPlan(t.Context(), &src, opts, targetPlan{generation: "g2", store: "postgres"}, true, &report)
			require.Equal(t, []string{"g2"}, src.orphanReads)
			if tt.err != nil {
				require.Equal(t, tt.err, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, 3, report.Ledger.Orphaned)
			require.False(t, report.Truncated)
		})
	}
}

func TestScanPlanTruncation(t *testing.T) {
	t.Parallel()
	failure := errors.New("query failed")
	tests := []struct {
		name                     string
		opts                     options
		ids                      []string
		afterScan                string
		pageErr, cpErr, probeErr error
		unregistered, truncated  bool
		requests                 []inventoryPageRequest
		probes                   []string
		staged                   int
	}{
		{
			name: "empty", opts: options{MaxDocuments: 1, Page: 100},
			requests: []inventoryPageRequest{{"", 1}},
		},
		{
			name: "exact_limit_single_page", opts: options{MaxDocuments: 1, Page: 100},
			ids: []string{"a"}, requests: []inventoryPageRequest{{"", 1}},
			probes: []string{"a"}, staged: 1,
		},
		{
			name: "more_remain", opts: options{MaxDocuments: 1, Page: 100},
			ids: []string{"a", "b"}, requests: []inventoryPageRequest{{"", 1}},
			probes: []string{"a"}, staged: 1, truncated: true,
		},
		{
			name: "exact_limit_over_pages", opts: options{MaxDocuments: 4, Page: 2},
			ids: []string{"a", "b", "c", "d"}, requests: []inventoryPageRequest{{"", 2}, {"b", 2}},
			probes: []string{"d"}, staged: 4,
		},
		{
			name: "short_page_stops", opts: options{MaxDocuments: 4, Page: 2},
			ids: []string{"a", "b", "c"}, requests: []inventoryPageRequest{{"", 2}, {"b", 2}},
			staged: 3,
		},
		{
			name: "page_above_limit", opts: options{MaxDocuments: 3, Page: 1000},
			ids: []string{"a", "b", "c"}, requests: []inventoryPageRequest{{"", 3}},
			probes: []string{"c"}, staged: 3,
		},
		{
			name: "after_past_end", opts: options{MaxDocuments: 1, Page: 100, After: "z"},
			ids: []string{"a", "b"}, requests: []inventoryPageRequest{{"z", 1}},
		},
		{
			name: "after_offset", opts: options{MaxDocuments: 2, Page: 100, After: "a"},
			ids: []string{"a", "b", "c"}, requests: []inventoryPageRequest{{"a", 2}},
			probes: []string{"c"}, staged: 2,
		},
		{
			name: "probe_error", opts: options{MaxDocuments: 1, Page: 100},
			ids: []string{"a"}, requests: []inventoryPageRequest{{"", 1}},
			probes: []string{"a"}, probeErr: failure,
		},
		{
			name: "page_error", opts: options{MaxDocuments: 2, Page: 1},
			ids: []string{"a", "b"}, requests: []inventoryPageRequest{{"", 1}, {"a", 1}},
			pageErr: failure,
		},
		{
			name: "checkpoint_error", opts: options{MaxDocuments: 2, Page: 1},
			ids: []string{"a", "b"}, requests: []inventoryPageRequest{{"", 1}, {"a", 1}},
			cpErr: failure,
		},
		{
			name: "max_int_limit", opts: options{MaxDocuments: math.MaxInt, Page: 1000},
			ids: []string{"a", "b", "c"}, requests: []inventoryPageRequest{{"", 1000}},
			staged: 3,
		},
		{
			name: "unregistered", opts: options{MaxDocuments: 1, Page: 100},
			ids: []string{"a"}, requests: []inventoryPageRequest{{"", 1}},
			probes: []string{"a"}, staged: 1, unregistered: true,
		},
		{
			name: "appears_after_scan", opts: options{MaxDocuments: 1, Page: 100},
			ids: []string{"a"}, requests: []inventoryPageRequest{{"", 1}},
			afterScan: "b", probes: []string{"a"}, staged: 1, truncated: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			src := pagedSource{
				t: t, ids: tt.ids, afterScan: tt.afterScan, unregistered: tt.unregistered,
				pageErr: tt.pageErr, checkpointErr: tt.cpErr, probeErr: tt.probeErr,
			}
			var report inventoryReport
			err := scanPlan(t.Context(), &src, tt.opts, targetPlan{generation: "g2", store: "postgres"}, !tt.unregistered, &report)
			require.Equal(t, tt.requests, src.requests)
			require.Equal(t, tt.probes, src.probes)
			if tt.pageErr != nil || tt.cpErr != nil || tt.probeErr != nil {
				require.Equal(t, failure, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.truncated, report.Truncated)
			require.Equal(t, tt.staged, report.Plan.DocumentsToStage)
			require.Equal(t, ledgerCounts{Missing: tt.staged}, report.Ledger)
		})
	}
}

// TestInventoryComparesTheChunkSize cuts documents with one size and declares another.
func TestInventoryComparesTheChunkSize(t *testing.T) {
	pg := vectorDB(t)
	h := newHarness(t, &fixture{pg: pg}, "postgres")
	text := strings.Repeat("The archive keeps records of every visit and of every loan in the reading room. ", 60)
	insert := func(size int) {
		var texts []string
		for _, c := range chunker.NewChunker(size, size/8).Chunk("d", text) {
			texts = append(texts, c.Text)
		}
		insertDoc(t, pg, newDoc("manuals", "manual", texts...))
	}
	inventory := func(t *testing.T, version string) (report map[string]any, stderr string) {
		t.Helper()
		var logs bytes.Buffer
		testutil.SetDefaultLogger(t, slog.New(slog.NewTextHandler(&logs, nil)))
		h.deps.cfg.ChunkTokenSize, h.deps.cfg.ExtractionChunkVersion = 64, version
		report, err := h.run(options{Generation: "g2", Profile: h.profileFile("target.json", h.deps.cfg.EmbeddingSettings())})
		require.NoError(t, err)
		require.Empty(t, report["blockers"])
		return report, logs.String()
	}

	t.Run("no documents", func(t *testing.T) {
		report, stderr := inventory(t, "chunk-1")
		require.Equal(t, map[string]any{"declared": 64.0, "largest": 0.0, "above_declared": 0.0}, report["chunk_sizes"])
		require.Empty(t, stderr)
	})
	insert(64)
	// A chunk that fills the declared size is not above it.
	_, err := pg.Pool.Exec(t.Context(), `UPDATE chunks SET token_count = 64 WHERE chunk_index = 0`)
	require.NoError(t, err)
	t.Run("the declared size", func(t *testing.T) {
		report, stderr := inventory(t, "chunk-1")
		sizes := report["chunk_sizes"].(map[string]any)
		require.EqualValues(t, 0, sizes["above_declared"])
		require.EqualValues(t, 64, sizes["largest"])
		require.Empty(t, stderr)
	})
	insert(512)
	// The operator's version text can look like a size.
	for _, version := range []string{"chunk-1", "v2/size=9/overlap=1/ocr=x"} {
		t.Run("larger chunks with version "+version, func(t *testing.T) {
			report, stderr := inventory(t, version)
			sizes := report["chunk_sizes"].(map[string]any)
			require.EqualValues(t, 64, sizes["declared"])
			require.Greater(t, sizes["largest"], 256.0)
			var above int
			require.NoError(t, pg.Pool.QueryRow(t.Context(), `SELECT count(*) FROM chunks WHERE token_count > 64`).Scan(&above))
			require.Positive(t, above)
			require.EqualValues(t, above, sizes["above_declared"])
			require.Equal(t, 1, strings.Count(stderr, "\n"))
			require.Contains(t, stderr, "stored chunks have more than 64 tokens. A reindex keeps the stored chunks and does not cut documents again")
		})
	}
}
