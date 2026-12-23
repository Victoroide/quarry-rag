package config

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// mcpEnv is a valid configuration with the MCP endpoint on.
func mcpEnv(pairs ...string) map[string]string {
	return merge(map[string]string{"MCP_HTTP_ENABLED": "true", "SERVICE_TOKEN": "token"}, pairs...)
}

func TestMCPEndpointIsOffByDefault(t *testing.T) {
	for _, enabled := range []string{"", "false", "0", " no "} {
		cfg, err := startChecks(t, map[string]string{"MCP_HTTP_ENABLED": enabled})
		require.NoError(t, err)
		require.Zero(t, cfg.MCPHTTP)
		require.Empty(t, cfg.Warnings)
	}
}

func TestMCPEndpointDefaults(t *testing.T) {
	cfg, err := startChecks(t, mcpEnv())
	require.NoError(t, err)
	require.Equal(t, MCPHTTPConfig{Enabled: true, Addr: "127.0.0.1:8082", Concurrency: 8}, cfg.MCPHTTP)
	require.Empty(t, cfg.Warnings)
}

func TestMCPSettingsAreRead(t *testing.T) {
	cfg, err := startChecks(t, mcpEnv("SERVICE_TOKEN", "", "SERVICE_TOKENS", "first,second", "MCP_HTTP_ADDR", "0.0.0.0:9000",
		"MCP_HTTP_ALLOWED_ORIGINS", " scheme://app.example.com , , http://localhost:3000,http://localhost:3000", "MCP_HTTP_CONCURRENCY", "1024", "MCP_HTTP_READ_ONLY", "yes"))
	require.NoError(t, err)
	require.Equal(t, MCPHTTPConfig{Enabled: true, Addr: "0.0.0.0:9000", Concurrency: 1024, ReadOnly: true,
		AllowedOrigins: []string{"scheme://app.example.com", "http://localhost:3000"}}, cfg.MCPHTTP)
}

func TestMCPEndpointNeedsAServiceToken(t *testing.T) {
	requireStops(t, mcpEnv("SERVICE_TOKEN", " ", "SERVICE_TOKENS", " , "), "MCP_HTTP_ENABLED", "requires SERVICE_TOKEN or SERVICE_TOKENS")
}

func TestMalformedMCPSettingStopsTheStart(t *testing.T) {
	for _, tc := range []struct{ setting, value, accepts string }{
		{"MCP_HTTP_ENABLED", valueMarker, "true or false"},
		{"MCP_HTTP_READ_ONLY", valueMarker, "true or false"},
		{"MCP_HTTP_CONCURRENCY", valueMarker, "a whole number"},
		{"MCP_HTTP_CONCURRENCY", "0", "between 1 and 1024"},
		{"MCP_HTTP_CONCURRENCY", "-1", "between 1 and 1024"},
		{"MCP_HTTP_CONCURRENCY", "1025", "between 1 and 1024"},
	} {
		t.Run(tc.setting+"="+tc.value, func(t *testing.T) {
			requireStops(t, mcpEnv(tc.setting, tc.value), tc.setting, tc.accepts)
		})
	}
}

func TestMCPAddressIsChecked(t *testing.T) {
	for _, value := range []string{":8082", ":", ":http"} {
		t.Run("without a host "+value, func(t *testing.T) {
			requireStops(t, mcpEnv("MCP_HTTP_ADDR", value), "MCP_HTTP_ADDR", "must name a host")
		})
	}
	for _, value := range []string{valueMarker, "8082", "127.0.0.1", "127.0.0.1:", "127.0.0.1:0", "127.0.0.1:70000", "127.0.0.1:-1", "127.0.0.1:8082\n", " ", "a b:8082",
		"0:8082", "127.1:8082", "http://127.0.0.1:8082", "127.0.0.1:8082/mcp", "[::1:8082", "::1:8082", "127.0.0.1:no-such-service"} {
		t.Run(value, func(t *testing.T) {
			requireStops(t, mcpEnv("MCP_HTTP_ADDR", value), "MCP_HTTP_ADDR", "host and port such as 127.0.0.1:8082")
		})
	}
	for _, value := range []string{"localhost:8082", "[::1]:8082", "0.0.0.0:8082", "[::]:8082", "192.0.2.10:443", "quarry.internal:8082", "127.0.0.1:http"} {
		t.Run("accepts "+value, func(t *testing.T) {
			cfg, err := startChecks(t, mcpEnv("MCP_HTTP_ADDR", value))
			require.NoError(t, err)
			require.Equal(t, value, cfg.MCPHTTP.Addr)
		})
	}
}

func TestMCPAddressMustNotTakeThePortOfAnotherListener(t *testing.T) {
	for _, tc := range []struct {
		name, host, metrics, mcp string
		clash                    string
	}{
		{"the API on every interface", "", "", "127.0.0.1:8081", "SERVER_PORT"},
		{"the API on the same interface", "127.0.0.1", "", "127.0.0.1:8081", "SERVER_PORT"},
		{"the API on one of all interfaces", "127.0.0.1", "", "0.0.0.0:8081", "SERVER_PORT"},
		{"the API on another interface", "192.0.2.10", "", "127.0.0.1:8081", ""},
		{"metrics on every interface", "", ":9090", "127.0.0.1:9090", "METRICS_ADDR"},
		{"metrics on the same interface", "", "127.0.0.1:9090", "127.0.0.1:9090", "METRICS_ADDR"},
		{"metrics on one of all interfaces", "", "127.0.0.1:9090", "0.0.0.0:9090", "METRICS_ADDR"},
		{"metrics on another interface", "", "192.0.2.10:9090", "127.0.0.1:9090", ""},
		{"three ports", "", "127.0.0.1:9090", "127.0.0.1:8082", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := mcpEnv("SERVER_HOST", tc.host, "METRICS_ADDR", tc.metrics, "MCP_HTTP_ADDR", tc.mcp)
			if tc.clash != "" {
				requireStops(t, env, "MCP_HTTP_ADDR", tc.clash)
				return
			}
			_, err := startChecks(t, env)
			require.NoError(t, err)
		})
	}
}

func TestMCPOriginsAreExact(t *testing.T) {
	const secure = "https" + "://"
	for _, value := range []string{"*", "null", valueMarker, "app.example.com", "//app.example.com", secure, secure + "*", secure + "*.example.com",
		secure + "app.example.com/", secure + "app.example.com/mcp", secure + "app.example.com?a=b", secure + "app.example.com#a", secure + "user@app.example.com",
		secure + "App.example.com", "HTTPS://app.example.com", secure + "app.example.com:443", "http://app.example.com:80", secure + "app.example.com:", secure + "app.example.com:0",
		secure + "app.example.com:08443", secure + "app.example.com:70000", secure + "a b", secure + "[0:0::1]", secure + "[::ffff:192.0.2.10]", secure + "bücher.example",
		secure + "app.example.com," + "null"} {
		t.Run(value, func(t *testing.T) {
			requireStops(t, mcpEnv("MCP_HTTP_ALLOWED_ORIGINS", value), "MCP_HTTP_ALLOWED_ORIGINS", "scheme://host")
		})
	}
	for _, value := range []string{secure + "app.example.com", secure + "app.example.com:8443", "http://localhost:443", "http://127.0.0.1:3000", "http://[::1]:3000", "http://[::1]", "app-shell://main"} {
		t.Run("accepts "+value, func(t *testing.T) {
			cfg, err := startChecks(t, mcpEnv("MCP_HTTP_ALLOWED_ORIGINS", value))
			require.NoError(t, err)
			require.Equal(t, []string{value}, cfg.MCPHTTP.AllowedOrigins)
		})
	}
	many := make([]string, 33)
	for i := range many {
		many[i] = fmt.Sprintf("%shost%d.example.com", secure, i)
	}
	_, err := startChecks(t, mcpEnv("MCP_HTTP_ALLOWED_ORIGINS", strings.Join(many[:32], ",")))
	require.NoError(t, err)
	requireStops(t, mcpEnv("MCP_HTTP_ALLOWED_ORIGINS", strings.Join(many, ",")), "MCP_HTTP_ALLOWED_ORIGINS", "at most 32")
}

func TestMCPSettingsWarnWhileTheEndpointIsOff(t *testing.T) {
	for setting, value := range map[string]string{
		"MCP_HTTP_ADDR": valueMarker, "MCP_HTTP_ALLOWED_ORIGINS": valueMarker, "MCP_HTTP_CONCURRENCY": valueMarker, "MCP_HTTP_READ_ONLY": valueMarker,
	} {
		t.Run(setting, func(t *testing.T) {
			cfg, err := startChecks(t, map[string]string{setting: value})
			require.NoError(t, err)
			require.Len(t, cfg.Warnings, 1)
			require.Contains(t, cfg.Warnings[0], setting)
			require.Contains(t, cfg.Warnings[0], "MCP_HTTP_ENABLED is false")
			require.NotContains(t, cfg.Warnings[0], valueMarker)
		})
	}
	cfg, err := startChecks(t, map[string]string{"MCP_HTTP_ADDR": "127.0.0.1:8082", "MCP_HTTP_CONCURRENCY": "8", "MCP_HTTP_READ_ONLY": "false"})
	require.NoError(t, err)
	require.Empty(t, cfg.Warnings, "the values of .env.example are the defaults")
}

// The operator commands read the same environment and open no listener.
func TestMCPSettingsDoNotStopOperatorCommands(t *testing.T) {
	_, err := loadWith(t, mcpEnv("MCP_HTTP_ADDR", valueMarker, "MCP_HTTP_CONCURRENCY", valueMarker, "MCP_HTTP_ALLOWED_ORIGINS", "*"))
	require.NoError(t, err)
}
