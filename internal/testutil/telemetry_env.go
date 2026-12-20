package testutil

import (
	"os"
	"strings"
)

// telemetryEnvPrefixes name the environment variable families that select and
// configure trace export. Configuration loading validates them, so a value
// inherited from the host or the build environment changes whether it succeeds.
var telemetryEnvPrefixes = []string{"OTEL_", "LANGSMITH_"}

// ClearTelemetryEnv removes every inherited OTEL_ and LANGSMITH_ variable from
// the test process. Call it from TestMain of each package whose tests load
// configuration, so those tests depend only on the variables they set: a
// container image build, for instance, exports OTEL_EXPORTER_OTLP_TRACES_PROTOCOL
// to every step it runs. Tests that exercise these variables set them with
// t.Setenv, which still applies. The whole families are removed rather than a
// list of known names, so a variable added later is covered too.
func ClearTelemetryEnv() {
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		for _, prefix := range telemetryEnvPrefixes {
			if strings.HasPrefix(key, prefix) {
				_ = os.Unsetenv(key)
				break
			}
		}
	}
}
