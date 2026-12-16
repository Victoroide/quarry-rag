package postgres

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestScopedRecallMetrics(t *testing.T) {
	exact := []recallHit{{"a", .1, true}, {"b", .2, true}, {"c", .2, true}}
	candidates := []recallHit{
		{"b", .2, true}, {"d", .2, true}, {"e", .2, true}, {"d", .2, true},
		{"foreign", .05, false}, {"absent", 0, false}, {"worse", .3, true},
	}
	got := scoreRecall(exact, candidates, 3, 6)
	require.Equal(t, 7, got.Returned)
	require.Equal(t, 4, got.EligibleHits)
	require.Equal(t, 2, got.Unauthorized)
	require.Equal(t, 1.0/3, *got.Strict)
	require.Equal(t, 2.0/3, *got.TieAware, "ties cannot fill the missing strictly closer slot")
	require.Equal(t, 1.0, *got.FillRate)
	roundedTie := []recallHit{{"different", .20000000000000004, true}}
	require.Zero(t, *scoreRecall(exact, roundedTie, 3, 4).TieAware)
	short := scoreRecall(exact[:1], exact[:1], 5, 1)
	require.Equal(t, 1.0, *short.Strict)
	require.Equal(t, 1.0/5, *short.FillRate)
	empty := scoreRecall(nil, candidates[4:5], 5, 0)
	require.Nil(t, empty.Strict)
	require.Nil(t, empty.TieAware)
	require.Zero(t, empty.EligibleHits)
	require.Equal(t, 1, empty.Unauthorized)

	require.Nil(t, recallQuantile(nil, 95))
	values := []time.Duration{9, 1, 3, 7, 5}
	require.Equal(t, 5*time.Nanosecond, *recallQuantile(values, 50))
	require.Equal(t, 9*time.Nanosecond, *recallQuantile(values, 95))
	require.Equal(t, []time.Duration{9, 1, 3, 7, 5}, values)

	good := recallThresholdEvidence{Threshold: 100, Eligible: 100, K: 50, Samples: 31, Exact: 31,
		P95: recallQuantile([]time.Duration{50 * time.Millisecond}, 95), MeanExact: new(1.0), DefaultStrict: new(.94)}
	bad := good
	bad.Threshold, bad.TimedOut = 1000, 1
	require.Equal(t, 100, recommendRecallThreshold([]recallThresholdEvidence{bad, good}).Cutoff)
	require.Zero(t, recommendRecallThreshold([]recallThresholdEvidence{bad}).Cutoff)
	require.Zero(t, recommendRecallThreshold(nil).Cutoff)
	good.DefaultStrict = new(.95)
	require.Zero(t, recommendRecallThreshold([]recallThresholdEvidence{good}).Cutoff)
	good.DefaultStrict, good.Eligible = new(.94), 0
	require.Zero(t, recommendRecallThreshold([]recallThresholdEvidence{good}).Cutoff)
	good.Eligible = 101
	require.Zero(t, recommendRecallThreshold([]recallThresholdEvidence{good}).Cutoff)
}

func TestRecallRecommendationReason(t *testing.T) {
	passing := recallThresholdEvidence{Threshold: 100, Eligible: 100, K: 50, Samples: recallMeasurements, Exact: recallMeasurements,
		P95: new(50 * time.Millisecond), MeanExact: new(1.0), DefaultStrict: new(.94),
		BaselineSamples: recallMeasurements, BaselineVerified: recallMeasurements}
	with := func(change func(*recallThresholdEvidence)) recallThresholdEvidence {
		row := passing
		change(&row)
		return row
	}
	// The reference run: the threshold-0 baseline cell ran only exact plans.
	reference := with(func(row *recallThresholdEvidence) { row.DefaultStrict, row.BaselineVerified = nil, 0 })
	sufficient := with(func(row *recallThresholdEvidence) { row.DefaultStrict = new(.95) })
	partial := with(func(row *recallThresholdEvidence) { row.DefaultStrict, row.BaselineVerified = new(.99), 2 })
	timedOut := with(func(row *recallThresholdEvidence) { row.TimedOut = 1 })
	excluded := with(func(row *recallThresholdEvidence) { row.Eligible = 101 })
	for _, test := range []struct {
		name string
		rows []recallThresholdEvidence
		want recallRecommendation
	}{
		{"no included cell", []recallThresholdEvidence{excluded, with(func(row *recallThresholdEvidence) { row.Eligible = 0 })},
			recallRecommendation{Reason: recallReasonNoCandidates}},
		{"passing cutoff", []recallThresholdEvidence{passing},
			recallRecommendation{Cutoff: 100, Reason: recallReasonPasses, Candidates: 1, VerifiedBaselines: 1, FullBaselines: 1,
				BaselineSamples: recallMeasurements, VerifiedBaselineSamples: recallMeasurements}},
		{"baseline ran exact plans only", []recallThresholdEvidence{reference},
			recallRecommendation{Reason: recallReasonNoBaseline, Candidates: 1, BaselineSamples: recallMeasurements}},
		{"verified HNSW recall is sufficient", []recallThresholdEvidence{sufficient, excluded},
			recallRecommendation{Reason: recallReasonSufficient, Candidates: 1, VerifiedBaselines: 1, FullBaselines: 1,
				BaselineSamples: recallMeasurements, VerifiedBaselineSamples: recallMeasurements}},
		{"partly verified baseline", []recallThresholdEvidence{partial},
			recallRecommendation{Reason: recallReasonPartial, Candidates: 1, VerifiedBaselines: 1,
				BaselineSamples: recallMeasurements, VerifiedBaselineSamples: 2}},
		{"one included cell without a verified baseline", []recallThresholdEvidence{sufficient, reference},
			recallRecommendation{Reason: recallReasonPartial, Candidates: 2, VerifiedBaselines: 1, FullBaselines: 1,
				BaselineSamples: 2 * recallMeasurements, VerifiedBaselineSamples: recallMeasurements}},
		{"exact search misses a requirement", []recallThresholdEvidence{timedOut},
			recallRecommendation{Reason: recallReasonExactFails, Candidates: 1, VerifiedBaselines: 1, FullBaselines: 1,
				BaselineSamples: recallMeasurements, VerifiedBaselineSamples: recallMeasurements}},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, recommendRecallThreshold(test.rows))
		})
	}
}

type recallHit struct {
	ID       string
	Distance float64
	Eligible bool
}

type recallScore struct {
	Returned     int      `json:"returned"`
	EligibleHits int      `json:"eligible_hits"`
	Unauthorized int      `json:"unauthorized_hits"`
	Strict       *float64 `json:"strict_recall"`
	TieAware     *float64 `json:"tie_aware_recall"`
	FillRate     *float64 `json:"fill_rate"`
}

func scoreRecall(exact, candidates []recallHit, k, eligible int) recallScore {
	out := recallScore{Returned: len(candidates)}
	seen := make(map[string]struct{}, len(candidates))
	want := make(map[string]struct{}, len(exact))
	cutoffSlots := 0
	cutoff := 0.0
	if len(exact) > 0 {
		cutoff = exact[len(exact)-1].Distance
	}
	for _, hit := range exact {
		want[hit.ID] = struct{}{}
		if hit.Distance == cutoff {
			cutoffSlots++
		}
	}
	var strict, closer, tied int
	for _, hit := range candidates {
		if _, duplicate := seen[hit.ID]; duplicate {
			continue
		}
		seen[hit.ID] = struct{}{}
		if !hit.Eligible {
			out.Unauthorized++
			continue
		}
		out.EligibleHits++
		_, expected := want[hit.ID]
		if expected {
			strict++
		}
		switch {
		case expected && hit.Distance < cutoff:
			closer++
		case hit.Distance == cutoff:
			tied++
		}
	}
	if k > 0 {
		out.FillRate = new(float64(min(out.EligibleHits, k)) / float64(k))
	}
	if denom := min(k, eligible); denom > 0 {
		out.Strict = new(float64(strict) / float64(denom))
		out.TieAware = new(float64(closer+min(tied, cutoffSlots)) / float64(denom))
	}
	return out
}

func recallQuantile(values []time.Duration, percent int) *time.Duration {
	if len(values) == 0 {
		return nil
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	rank := (len(sorted)*percent + 99) / 100
	return new(sorted[max(1, rank)-1])
}

type recallThresholdEvidence struct {
	Threshold     int
	Eligible      int
	K             int
	Samples       int
	Exact         int
	TimedOut      int
	P95           *time.Duration
	MeanExact     *float64
	DefaultStrict *float64
	// Samples of the set's threshold-0 baseline cell, and how many of them
	// are verified HNSW samples.
	BaselineSamples  int
	BaselineVerified int
}

// Reasons for the recommended cutoff, checked in this order.
const (
	recallReasonNoCandidates = "no_candidate_cells"
	recallReasonPasses       = "cutoff_passes"
	recallReasonNoBaseline   = "no_verified_hnsw_baseline"
	recallReasonSufficient   = "verified_hnsw_recall_sufficient"
	recallReasonPartial      = "partial_verified_hnsw_baseline"
	recallReasonExactFails   = "exact_requirements_not_met"
)

// recallRecommendation is the cutoff with the evidence behind it. Counts are
// over the candidate cells, the rows the threshold rule includes.
type recallRecommendation struct {
	Cutoff                  int    `json:"recommended_exact_scope_max"`
	Reason                  string `json:"recommendation_reason"`
	Candidates              int    `json:"recommendation_candidate_cells"`
	VerifiedBaselines       int    `json:"recommendation_verified_baselines"`
	FullBaselines           int    `json:"recommendation_fully_verified_baselines"`
	BaselineSamples         int    `json:"recommendation_baseline_samples"`
	VerifiedBaselineSamples int    `json:"recommendation_verified_baseline_samples"`
}

func recommendRecallThreshold(rows []recallThresholdEvidence) recallRecommendation {
	var out recallRecommendation
	type verdict struct{ failed, reason bool }
	verdicts := make(map[int]verdict)
	for _, row := range rows {
		if row.Threshold <= 0 || row.K != 50 || row.Eligible == 0 || row.Eligible > row.Threshold {
			continue
		}
		out.Candidates++
		out.BaselineSamples += row.BaselineSamples
		out.VerifiedBaselineSamples += row.BaselineVerified
		if row.DefaultStrict != nil {
			out.VerifiedBaselines++
		}
		if row.BaselineSamples > 0 && row.BaselineVerified == row.BaselineSamples {
			out.FullBaselines++
		}
		v := verdicts[row.Threshold]
		v.failed = v.failed || row.Samples != recallQueryRows-1 || row.Exact != row.Samples || row.TimedOut != 0 ||
			row.P95 == nil || *row.P95 > 50*time.Millisecond || row.MeanExact == nil || *row.MeanExact != 1
		v.reason = v.reason || row.DefaultStrict != nil && *row.DefaultStrict < .95
		verdicts[row.Threshold] = v
	}
	largest := 0
	anyReason := false
	for threshold, v := range verdicts {
		if !v.failed && v.reason {
			largest = max(largest, threshold)
		}
		anyReason = anyReason || v.reason
	}
	out.Cutoff = largest
	switch {
	case out.Candidates == 0:
		out.Reason = recallReasonNoCandidates
	case out.Cutoff > 0:
		out.Reason = recallReasonPasses
	case out.VerifiedBaselines == 0:
		out.Reason = recallReasonNoBaseline
	case !anyReason && out.FullBaselines == out.Candidates:
		out.Reason = recallReasonSufficient
	case !anyReason:
		// Unverified baseline samples could hide recall below 0.95.
		out.Reason = recallReasonPartial
	default:
		out.Reason = recallReasonExactFails
	}
	return out
}
