package main

import (
	"os"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/testutil"
)

func TestMain(m *testing.M) {
	testutil.ClearTelemetryEnv()
	os.Exit(m.Run())
}
