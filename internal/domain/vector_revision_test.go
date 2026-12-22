package domain

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestMatchesIncarnation(t *testing.T) {
	current, earlier, revision := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, tc := range []struct {
		name     string
		revision string
		stamp    string
		metadata map[string]any
		want     bool
	}{
		{name: "tagged", metadata: map[string]any{VectorRevisionKey: current, VectorAttemptKey: "attempt"}, want: true},
		{name: "tagged for an earlier incarnation", metadata: map[string]any{VectorRevisionKey: earlier}},
		{name: "tagged for an earlier incarnation with a current stamp", stamp: current, metadata: map[string]any{VectorRevisionKey: earlier}},
		{name: "manifested with a stamp", revision: revision, stamp: current, want: true},
		{name: "manifested without a stamp", revision: revision, want: true},
		{name: "manifested for an earlier incarnation", revision: revision, stamp: earlier},
		{name: "manifested and tagged", revision: revision, stamp: current, metadata: map[string]any{VectorRevisionKey: current}},
		{name: "stamped only", stamp: current, want: true},
		{name: "stamped only for an earlier incarnation", stamp: earlier},
		{name: "no identity"},
		{name: "stamped with an empty revision tag", stamp: current, metadata: map[string]any{VectorRevisionKey: ""}},
		{name: "stamped with an untyped revision tag", stamp: current, metadata: map[string]any{VectorRevisionKey: nil}},
		{name: "stamped with an attempt", stamp: current, metadata: map[string]any{VectorAttemptKey: "attempt"}},
		{name: "stamped with an empty attempt", stamp: current, metadata: map[string]any{VectorAttemptKey: ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chunk := Chunk{RevisionID: tc.revision, VectorIncarnation: tc.stamp, Metadata: tc.metadata}
			require.Equal(t, tc.want, MatchesIncarnation(chunk, current))
			require.False(t, MatchesIncarnation(chunk, ""), "a scope without an incarnation matches nothing")
		})
	}
}
