package testutil

import (
	"os"
	"testing"
)

func TestClearTelemetryEnvRemovesBothFamiliesAndNothingElse(t *testing.T) {
	for key, value := range map[string]string{
		"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL": "grpc",
		"OTEL_TRACES_EXPORTER":               "otlp",
		"OTEL_A_NAME_ADDED_LATER":            "x",
		"LANGSMITH_TRACING":                  "true",
		"LANGSMITH_API_KEY":                  "key",
		"QUARRY_TELEMETRY_KEEP":              "kept",
		"NOT_OTEL_PREFIXED":                  "kept",
	} {
		t.Setenv(key, value)
	}

	ClearTelemetryEnv()

	for _, key := range []string{"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "OTEL_TRACES_EXPORTER", "OTEL_A_NAME_ADDED_LATER", "LANGSMITH_TRACING", "LANGSMITH_API_KEY"} {
		if value, ok := os.LookupEnv(key); ok {
			t.Errorf("%s survived with value %q", key, value)
		}
	}
	for _, key := range []string{"QUARRY_TELEMETRY_KEEP", "NOT_OTEL_PREFIXED"} {
		if value := os.Getenv(key); value != "kept" {
			t.Errorf("%s = %q, want it untouched", key, value)
		}
	}
}
