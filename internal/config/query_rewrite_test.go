package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestQueryRewriteTimeout(t *testing.T) {
	for value, want := range map[string]time.Duration{"": 10 * time.Second, "1s": time.Second, "1.5s": 1500 * time.Millisecond, "60s": time.Minute} {
		awsConfigEnvironment(t)
		t.Setenv("QUERY_REWRITE_TIMEOUT", value)
		cfg, err := Load()
		require.NoError(t, err, value)
		require.Equal(t, want, cfg.QueryRewriteTimeout, value)
	}
	for _, value := range []string{"0s", "-1s", "999ms", "60.001s", "ten"} {
		awsConfigEnvironment(t)
		t.Setenv("QUERY_REWRITE_TIMEOUT", value)
		_, err := Load()
		require.ErrorContains(t, err, "QUERY_REWRITE_TIMEOUT", value)
	}
}

// A short query limit was valid before the rewriting had a limit of its own.
func TestShortQueryTimeoutNeedsNoOtherSetting(t *testing.T) {
	awsConfigEnvironment(t)
	t.Setenv("QUERY_TIMEOUT", "8s")
	t.Setenv("SYNTHESIS_TIMEOUT", "6s")
	t.Setenv("QUERY_REWRITE_TIMEOUT", "")
	_, err := Load()
	require.NoError(t, err)
}
