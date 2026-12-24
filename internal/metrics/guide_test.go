package metrics

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// guideMetrics returns the entries of the metrics section by metric. Each entry
// starts with the name and the labels, as in `quarry_example_total{result}`.
func guideMetrics(t *testing.T) (labels, entries map[string]string) {
	t.Helper()
	guide, err := os.ReadFile("../../docs/configuration.md")
	require.NoError(t, err)
	_, section, found := strings.Cut(string(guide), "\n## Metrics\n")
	require.True(t, found)
	section, _, _ = strings.Cut(section, "\n## ")
	labels, entries = map[string]string{}, map[string]string{}
	for _, entry := range regexp.MustCompile("(?m)^- `(quarry_[a-z_]+)(?:\\{([a-z_,]+)\\})?` .*$").FindAllStringSubmatch(section, -1) {
		require.NotContains(t, labels, entry[1], "the guide has two entries for one metric")
		labels[entry[1]], entries[entry[1]] = entry[2], entry[0]
	}
	return labels, entries
}

func TestGuideListsEveryMetric(t *testing.T) {
	registered := map[string]string{}
	for name, collector := range NewService(nil).Registry.families {
		switch c := collector.(type) {
		case *CounterVec:
			registered[name] = strings.Join(c.labels, ",")
		case *HistogramVec:
			registered[name] = strings.Join(c.labels, ",")
		case *GaugeFunc:
			registered[name] = strings.Join(c.labels, ",")
		default:
			t.Fatalf("%s has a kind that this test does not know", name)
		}
	}
	documented, _ := guideMetrics(t)
	require.Equal(t, registered, documented)
}

func TestGuideListsTheLabelValues(t *testing.T) {
	_, entries := guideMetrics(t)
	for name, values := range map[string][]string{
		"quarry_queries_total": QueryOutcomes(),
		"quarry_model_calls_total": {
			PurposeAnswer, PurposeEmbedding, PurposeReranking, PurposeCitationCheck, PurposeRewriting,
			ModelPrimary, ModelFallback, ModelConfigured, "completed", "throttled", "rejected", "failed", "timeout", "canceled",
		},
		"quarry_model_tokens_total": {"input", "output"},
	} {
		for _, value := range slices.Compact(values) {
			require.Contains(t, entries[name], "`"+value+"`", name)
		}
	}
}

func TestLabelsHaveAFixedNumberOfSeries(t *testing.T) {
	service := NewService(nil)
	for _, outcome := range append(QueryOutcomes(), "a text from a request", "") {
		ctx, query := StartQuery(t.Context())
		EndQuery(ctx, outcome)
		EndQuery(ctx, QueryCompleted)
		service.CountQuery(query, 200)
	}
	require.Len(t, service.Queries.values, len(QueryOutcomes()))
	require.InDelta(t, 3, service.Queries.values[`outcome="internal"`], 0)
}
