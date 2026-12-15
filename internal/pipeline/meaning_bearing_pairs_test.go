package pipeline

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMeaningBearingPairs(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "meaning_bearing_pairs.json"))
	require.NoError(t, err)
	require.Equal(t, "46938e290c579ed921c1f87ff39feb8348b6abc5c756cf6b9dd55134ef053274", fmt.Sprintf("%x", sha256.Sum256(data)))
	var fixture struct {
		Version string `json:"version"`
		Pairs   []struct {
			ID             string `json:"id"`
			Category       string `json:"category"`
			Candidate      string `json:"candidate"`
			Excerpt        string `json:"excerpt"`
			Lines          bool   `json:"lines"`
			CandidateCut   bool   `json:"candidate_cut"`
			MeaningBearing bool   `json:"meaning_bearing"`
		} `json:"pairs"`
	}
	require.NoError(t, json.Unmarshal(data, &fixture))
	require.Equal(t, "meaning-bearing-pairs-v2", fixture.Version)
	require.NotEmpty(t, fixture.Pairs)

	// A pair marked lines holds line views: stored source line boundaries, with
	// a newline for each line break and two for a paragraph break.
	difference := func(candidate, excerpt string, cut, lines bool) bool {
		if lines {
			return meaningBearingViewDifference(candidate, excerpt, cut)
		}
		return meaningBearingDifference(candidate, excerpt, cut)
	}

	type result struct{ total, correct, falsePositives, misses int }
	counts := make(map[string]result)
	for _, pair := range fixture.Pairs {
		got := difference(pair.Candidate, pair.Excerpt, pair.CandidateCut, pair.Lines)
		r := counts[pair.Category]
		r.total++
		switch {
		case got == pair.MeaningBearing:
			r.correct++
		case got:
			r.falsePositives++
		default:
			r.misses++
		}
		counts[pair.Category] = r
		assert.Equal(t, pair.MeaningBearing, got, pair.ID)
		if !pair.CandidateCut {
			assert.Equal(t, pair.MeaningBearing, difference(pair.Excerpt, pair.Candidate, false, pair.Lines), "%s reversed", pair.ID)
		}
	}
	// Nine layouts in six placements, both directions and both cut orientations:
	// only the isolated placement is incidental.
	require.Equal(t, 216, counts["reference-line"].total)
	// Nine sentence starts and two unit controls after two reference lines, both
	// directions and both cut orientations: only a unit keeps the number.
	require.Equal(t, 88, counts["reference-line-break"].total)
	// Three cases in body and line views, uncut and in both cut orientations: a
	// count after a wrapped dotted initial keeps its meaning, and after a
	// paragraph break it stays a page number.
	wrapped := 0
	for _, pair := range fixture.Pairs {
		if strings.HasPrefix(pair.ID, "wrapped-initial-") {
			wrapped++
			assert.Equal(t, !strings.Contains(pair.ID, "-paragraph-control"), pair.MeaningBearing, pair.ID)
		}
	}
	require.Equal(t, 18, wrapped)
	// Seven dense-negation register pairs uncut and cut, plus seven lexical or
	// wrong-form controls that must keep the overlap penalty.
	register := 0
	for _, pair := range fixture.Pairs {
		if strings.HasPrefix(pair.ID, "register-") {
			register++
			assert.Equal(t, !strings.Contains(pair.ID, "-control"), pair.MeaningBearing, pair.ID)
		}
	}
	require.Equal(t, 21, register)
	require.Equal(t, 667, len(fixture.Pairs))
	for _, pair := range fixture.Pairs {
		switch pair.Category {
		case "reference-line":
			assert.True(t, pair.Lines, pair.ID)
			assert.Equal(t, !strings.Contains(pair.ID, "-isolated-"), pair.MeaningBearing, pair.ID)
		case "reference-line-break":
			assert.True(t, pair.Lines, pair.ID)
			assert.Equal(t, strings.Contains(pair.ID, "-unit-"), pair.MeaningBearing, pair.ID)
		}
	}
	for category, r := range counts {
		t.Logf("%s: %d/%d correct, %d false positives, %d misses", category, r.correct, r.total, r.falsePositives, r.misses)
	}
}
