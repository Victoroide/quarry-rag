package postgres

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/stretchr/testify/require"
)

// BenchmarkVisibleEvidenceFileNames verifies 100 hits from 20 documents. Each
// iteration runs the check without and with file names in alternating order, so
// the paired difference is not biased by drift or by which call runs first.
func BenchmarkVisibleEvidenceFileNames(b *testing.B) {
	c, err := NewClient(b.Context(), pgtest.StartVector(b))
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, c.Close(context.Background())) })
	require.NoError(b, c.RunMigrations(b.Context()))
	f := provisionOwnedFixture(b, c)
	var hits []domain.ScoredChunk
	for doc := range 20 {
		name := fmt.Sprintf("Quarterly report %02d.pdf", doc)
		req := ownedRequest(f.owner, "", fmt.Sprintf("document %d", doc))
		req.Document.FileName = &name
		require.Equal(b, domain.AcceptAccepted, f.accept(b, req).Outcome)
		job, claimErr := c.ClaimJob(b.Context(), "worker", time.Minute, 5)
		require.NoError(b, claimErr)
		require.NotNil(b, job)
		chunks := make([]domain.Chunk, 5)
		for i := range chunks {
			chunks[i] = chunkFor(req.Document.ID, i)
			chunks[i].Text = strings.Repeat(fmt.Sprintf("Passage %d of document %d. ", i, doc), 60)
			hits = append(hits, domain.ScoredChunk{Chunk: chunks[i]})
		}
		done, completeErr := c.CompleteJob(b.Context(), *job, chunks, domain.IndexObservation{})
		require.NoError(b, completeErr)
		require.True(b, done)
	}
	_, err = c.Pool.Exec(b.Context(), `ANALYZE`)
	require.NoError(b, err)

	for _, tc := range []struct {
		name   string
		checks domain.EvidenceVisibility
	}{
		{"service", Visibility{Pool: c.Pool}},
		{"grants", GrantReader{Pool: c.Pool}.Evidence(f.owner, "", "").Visibility},
	} {
		b.Run(tc.name, func(b *testing.B) {
			modes := [2]domain.EvidenceVisibility{tc.checks, namedChecks(b, tc.checks)}
			var spent [2][]time.Duration
			for i := 0; b.Loop(); i++ {
				for turn := range modes {
					mode := (i + turn) % len(modes)
					start := time.Now()
					visible, err := modes[mode].VisibleEvidence(b.Context(), hits)
					elapsed := time.Since(start)
					if err != nil || len(visible) != len(hits) || (visible[0].FileName != "") != (mode == 1) {
						b.Fatalf("visible=%d: %v", len(visible), err)
					}
					spent[mode] = append(spent[mode], elapsed)
				}
			}
			paired := make([]time.Duration, len(spent[0]))
			for i := range paired {
				paired[i] = spent[1][i] - spent[0][i]
			}
			b.ReportMetric(float64(median(spent[0]))/1e3, "off-µs")
			b.ReportMetric(float64(median(spent[1]))/1e3, "on-µs")
			b.ReportMetric(float64(median(paired))/1e3, "paired-µs")
		})
	}
}

func median(values []time.Duration) time.Duration {
	slices.Sort(values)
	return values[len(values)/2]
}

func BenchmarkEvidenceSnapshotObservation(b *testing.B) {
	for _, tc := range []struct {
		name   string
		rows   int
		tagged bool
		cases  []string
	}{
		{"historical_1000", 1_000, false, []string{"unrestricted"}},
		{"historical_10000", 10_000, false, []string{"unrestricted"}},
		{"historical_100000", 100_000, false, []string{"unrestricted"}},
		{"historical_1000000", 1_000_000, false, []string{"unrestricted", "allowlist_1", "allowlist_100"}},
		{"tagged_1000000", 1_000_000, true, []string{"unrestricted"}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			c, err := NewClient(b.Context(), pgtest.Start(b))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, c.Close(context.Background())) })
			require.NoError(b, c.RunMigrations(b.Context()))
			_, err = c.Pool.Exec(b.Context(), `
INSERT INTO documents(content, status, vector_incarnation_required)
SELECT 'benchmark content', 'completed', $2 FROM generate_series(1, $1::integer)`, tc.rows, tc.tagged)
			require.NoError(b, err)

			visibility := Visibility{Pool: c.Pool}
			// The query uses the same observation with or without an allowlist.
			// Allowlist filtering applies after observation to hits from search.
			for _, name := range tc.cases {
				b.Run(name, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						if _, err := visibility.ObserveEvidenceSnapshot(b.Context()); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		})
	}
}
