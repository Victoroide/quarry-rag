package pipeline

import (
	"os"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/testutil"
)

// TestMain keeps inherited OTEL_ and LANGSMITH_ variables out of the tests,
// whose configuration loading would otherwise depend on the host environment.
func TestMain(m *testing.M) {
	testutil.ClearTelemetryEnv()
	os.Exit(m.Run())
}
