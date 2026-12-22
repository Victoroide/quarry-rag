package metrics

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestServiceIndexVisibilityExposition(t *testing.T) {
	service := NewService(nil)
	service.IndexVisibility.WithLabelValues("visible").Inc()
	service.IndexVisibility.WithLabelValues("timeout").Inc()
	service.IndexVisibility.WithLabelValues("visible").Inc()
	var output strings.Builder
	require.NoError(t, service.Registry.WriteText(&output))
	require.Contains(t, output.String(), "# TYPE quarry_index_visibility_waits_total counter\n")
	require.Contains(t, output.String(), "quarry_index_visibility_waits_total{result=\"visible\"} 2\n")
	require.Contains(t, output.String(), "quarry_index_visibility_waits_total{result=\"timeout\"} 1\n")
}

func TestServicePGVectorSearchExposition(t *testing.T) {
	service := NewService(nil)
	service.PGVectorSearch.WithLabelValues("exact", "ok").Inc()
	service.PGVectorSearch.WithLabelValues("hnsw", "partial").Inc()
	service.PGVectorSearch.WithLabelValues("probe", "timeout").Inc()
	var output strings.Builder
	require.NoError(t, service.Registry.WriteText(&output))
	require.Contains(t, output.String(), "# TYPE quarry_pgvector_search_total counter\n")
	require.Contains(t, output.String(), "quarry_pgvector_search_total{strategy=\"exact\",status=\"ok\"} 1\n")
	require.Contains(t, output.String(), "quarry_pgvector_search_total{strategy=\"hnsw\",status=\"partial\"} 1\n")
	require.Contains(t, output.String(), "quarry_pgvector_search_total{strategy=\"probe\",status=\"timeout\"} 1\n")
}

func TestServiceCitationSupportExposition(t *testing.T) {
	service := NewService(nil)
	service.CitationSupport.WithLabelValues("assessed").Inc()
	service.CitationSupport.WithLabelValues("failed").Add(2)
	service.CitationSupport.WithLabelValues("skipped").Add(3)
	var output strings.Builder
	require.NoError(t, service.Registry.WriteText(&output))
	require.Contains(t, output.String(), "# HELP quarry_citation_support_total Answers with citations to assess, by outcome.\n")
	require.Contains(t, output.String(), "# TYPE quarry_citation_support_total counter\n")
	require.Contains(t, output.String(), "quarry_citation_support_total{result=\"assessed\"} 1\n")
	require.Contains(t, output.String(), "quarry_citation_support_total{result=\"failed\"} 2\n")
	require.Contains(t, output.String(), "quarry_citation_support_total{result=\"skipped\"} 3\n")
}
