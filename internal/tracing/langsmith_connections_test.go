package tracing

import (
	"net/http"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/testutil/conncount"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func langSmithTestServer() *conncount.Server {
	return conncount.New(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
}

// The batch processor sends one export at a time, so the exporter needs one
// connection.
func TestLangSmithExporterUsesOneConnection(t *testing.T) {
	conncount.Exactly(t, func(t *testing.T) {
		server := langSmithTestServer()
		defer server.Close()
		exporter, err := newLangSmithExporter(t.Context(), config.LangSmithConfig{Endpoint: server.URL, APIKey: "synthetic-key"})
		require.NoError(t, err)
		spans := tracetest.SpanStubs{{Name: "span"}}.Snapshots()
		for range 30 {
			require.NoError(t, exporter.ExportSpans(t.Context(), []sdktrace.ReadOnlySpan{spans[0]}))
		}
		assert.Equal(t, 1, server.Opened())
		require.NoError(t, exporter.Shutdown(t.Context()))
	})
}

func TestLangSmithExporterHoldsNoConnectionAfterItsShutdown(t *testing.T) {
	server := langSmithTestServer()
	defer server.Close()
	exporter, err := newLangSmithExporter(t.Context(), config.LangSmithConfig{Endpoint: server.URL, APIKey: "synthetic-key"})
	require.NoError(t, err)
	spans := tracetest.SpanStubs{{Name: "span"}}.Snapshots()
	require.NoError(t, exporter.ExportSpans(t.Context(), []sdktrace.ReadOnlySpan{spans[0]}))
	require.Positive(t, server.Open())

	require.NoError(t, exporter.Shutdown(t.Context()))
	assert.Eventually(t, func() bool { return server.Open() == 0 }, 10*time.Second, time.Millisecond)
}
