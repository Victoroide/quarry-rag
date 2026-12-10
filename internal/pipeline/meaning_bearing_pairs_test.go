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
	require.Equal(t, "2c7f18633bd19957fbc66a2aa45c4f7640d32fac130a6eff731fe20202611a92", fmt.Sprintf("%x", sha256.Sum256(data)))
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
	// Six layouts in six placements, both directions and both cut orientations:
	// only the isolated placement is incidental.
	require.Equal(t, 144, counts["reference-line"].total)
	for _, pair := range fixture.Pairs {
		if pair.Category == "reference-line" {
			assert.True(t, pair.Lines, pair.ID)
			assert.Equal(t, !strings.Contains(pair.ID, "-isolated-"), pair.MeaningBearing, pair.ID)
		}
	}
	for category, r := range counts {
		t.Logf("%s: %d/%d correct, %d false positives, %d misses", category, r.correct, r.total, r.falsePositives, r.misses)
	}
}
