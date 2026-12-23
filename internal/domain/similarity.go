package domain

import "math"

// Limits for the similarity of two embeddings of one text.
const (
	// SameModelSimilarity is the least similarity that one model reaches, also
	// under another name or address and with a common quantization.
	SameModelSimilarity = 0.9
	// OtherModelSimilarity is more than the vectors of two unrelated models reach.
	OtherModelSimilarity = 0.5
)

// CosineSimilarity returns the cosine of the angle between two vectors, or false
// when they have none: the lengths differ, a vector is empty or zero, or a value
// is not finite.
func CosineSimilarity(a, b []float32) (float64, bool) {
	if len(a) != len(b) {
		return 0, false
	}
	var dot, normA, normB float64
	for i := range a {
		x, y := float64(a[i]), float64(b[i])
		dot += x * y
		normA += x * x
		normB += y * y
	}
	similarity := dot / (math.Sqrt(normA) * math.Sqrt(normB))
	if math.IsNaN(similarity) || math.IsInf(similarity, 0) {
		return 0, false
	}
	return similarity, true
}
