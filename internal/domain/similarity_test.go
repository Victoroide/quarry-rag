package domain

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCosineSimilarity(t *testing.T) {
	huge := float32(math.MaxFloat32)
	for _, tc := range []struct {
		name string
		a, b []float32
		want float64
	}{
		{"equal", []float32{1, 2, 3}, []float32{1, 2, 3}, 1},
		{"other length of the arrow", []float32{1, 2, 3}, []float32{10, 20, 30}, 1},
		{"opposite", []float32{1, 0}, []float32{-1, 0}, -1},
		{"right angle", []float32{1, 0}, []float32{0, 1}, 0},
		{"45 degrees", []float32{1, 0}, []float32{1, 1}, math.Sqrt2 / 2},
		{"largest values", []float32{huge, huge}, []float32{huge, huge}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := CosineSimilarity(tc.a, tc.b)
			require.True(t, ok)
			require.InDelta(t, tc.want, got, 1e-9)
		})
	}
	nan, inf := float32(math.NaN()), float32(math.Inf(1))
	for name, pair := range map[string][2][]float32{
		"empty":           {nil, nil},
		"other dimension": {{1, 2}, {1, 2, 3}},
		"zero vector":     {{0, 0}, {1, 2}},
		"not a number":    {{nan, 1}, {1, 1}},
		"infinite":        {{inf, 1}, {1, 1}},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := CosineSimilarity(pair[0], pair[1])
			require.False(t, ok)
			require.Zero(t, got)
		})
	}
}
