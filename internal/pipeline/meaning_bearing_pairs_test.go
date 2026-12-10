package pipeline

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMeaningBearingPairs(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "meaning_bearing_pairs.json"))
	require.NoError(t, err)
	require.Equal(t, "3c2be13d19a38623b365b0311959d5d5b853a8b356b2cb3eb6251a3c63358904", fmt.Sprintf("%x", sha256.Sum256(data)))
	var fixture struct {
		Version string `json:"version"`
		Pairs   []struct {
			ID             string `json:"id"`
			Category       string `json:"category"`
			Candidate      string `json:"candidate"`
			Excerpt        string `json:"excerpt"`
			CandidateCut   bool   `json:"candidate_cut"`
			MeaningBearing bool   `json:"meaning_bearing"`
		} `json:"pairs"`
	}
	require.NoError(t, json.Unmarshal(data, &fixture))
	require.Equal(t, "meaning-bearing-pairs-v1", fixture.Version)
	require.NotEmpty(t, fixture.Pairs)

	type result struct{ total, correct, falsePositives, misses int }
	counts := make(map[string]result)
	for _, pair := range fixture.Pairs {
		got := meaningBearingDifference(pair.Candidate, pair.Excerpt, pair.CandidateCut)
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
			assert.Equal(t, pair.MeaningBearing, meaningBearingDifference(pair.Excerpt, pair.Candidate, false), "%s reversed", pair.ID)
		}
	}
	for category, r := range counts {
		t.Logf("%s: %d/%d correct, %d false positives, %d misses", category, r.correct, r.total, r.falsePositives, r.misses)
	}
}
