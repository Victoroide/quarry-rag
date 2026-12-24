package tracing

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/httppool"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// Default LangSmith API address for the US region.
const langSmithDefaultEndpoint = "https://api.smith.langchain.com"

func newLangSmithExporter(ctx context.Context, cfg config.LangSmithConfig) (sdktrace.SpanExporter, error) {
	endpoint := cfg.Endpoint
	if endpoint == "" {
		endpoint = langSmithDefaultEndpoint
	}
	headers := map[string]string{"x-api-key": cfg.APIKey}
	if cfg.Project != "" {
		headers["Langsmith-Project"] = cfg.Project
	}
	// The batch processor sends one export at a time, so the exporter needs one
	// connection and the two idle connections of the default transport are enough.
	// The transport is its own copy so that the shutdown can close what it holds.
	client := &http.Client{
		Transport:     langSmithStatusTransport{base: httppool.Transport(1)},
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	exporter, err := otlptracehttp.New(ctx,
		otlptracehttp.WithEndpointURL(strings.TrimRight(endpoint, "/")+"/otel/v1/traces"),
		otlptracehttp.WithHeaders(headers),
		otlptracehttp.WithEncoding(otlptracehttp.EncodingProtobuf),
		otlptracehttp.WithCompression(otlptracehttp.NoCompression),
		otlptracehttp.WithTimeout(10*time.Second),
		otlptracehttp.WithHTTPClient(client),
		otlptracehttp.WithTLSClientConfig(nil))
	if err != nil {
		return nil, err
	}
	return localRootExporter{SpanExporter: exporter, client: client}, nil
}

// localRootExporter exports spans that continue a remote trace as roots,
// because LangSmith drops spans whose parent it never receives.
type localRootExporter struct {
	sdktrace.SpanExporter
	client *http.Client
}

// Shutdown stops the exporter and closes the connections it keeps idle.
func (e localRootExporter) Shutdown(ctx context.Context) error {
	err := e.SpanExporter.Shutdown(ctx)
	e.client.CloseIdleConnections()
	return err
}

func (e localRootExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	rooted := make([]sdktrace.ReadOnlySpan, len(spans))
	for i, span := range spans {
		if span.Parent().IsRemote() {
			span = remoteRootSpan{span}
		}
		rooted[i] = span
	}
	var status atomic.Int64
	err := e.SpanExporter.ExportSpans(context.WithValue(ctx, langSmithStatusKey{}, &status), rooted)
	if code := int(status.Load()); err != nil && code >= http.StatusMultipleChoices {
		return exportStatusError{err, code}
	}
	return err
}

type remoteRootSpan struct{ sdktrace.ReadOnlySpan }

func (remoteRootSpan) Parent() trace.SpanContext { return trace.SpanContext{} }

type langSmithStatusKey struct{}

type langSmithStatusTransport struct{ base http.RoundTripper }

// CloseIdleConnections lets http.Client.CloseIdleConnections reach the wrapped transport.
func (t langSmithStatusTransport) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func (t langSmithStatusTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	status, _ := r.Context().Value(langSmithStatusKey{}).(*atomic.Int64)
	if status != nil {
		status.Store(0)
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	response, err := base.RoundTrip(r)
	if status != nil && response != nil {
		status.Store(int64(response.StatusCode))
	}
	return response, err
}
