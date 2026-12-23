package config

import (
	"context"
	"net/netip"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
)

const (
	// defaultMCPAddr accepts connections of this machine only.
	defaultMCPAddr = "127.0.0.1:8082"
	// defaultMCPConcurrency is half of the 16 connections that the PostgreSQL
	// pool has by default, so that MCP clients leave some to the other callers.
	defaultMCPConcurrency = 8
	maxMCPOrigins         = 32
)

// MCPHTTPConfig holds the settings of the MCP endpoint over HTTP. The zero value
// is an endpoint that is off.
type MCPHTTPConfig struct {
	Enabled bool
	Addr    string
	// AllowedOrigins are the exact values of the Origin header that are accepted.
	AllowedOrigins []string
	Concurrency    int
	ReadOnly       bool
	// OAuthDiscovery tells clients which authorization server issues the subject
	// tokens. The audience of the tokens is then the address of the endpoint.
	OAuthDiscovery bool
}

// LoadMCPHTTP reads and checks the settings of the MCP endpoint over HTTP. The
// server calls it after Load and before the first connection. Load does not,
// because the operator commands read the same environment and serve nothing.
func (c *Config) LoadMCPHTTP(ctx context.Context) error {
	enabled, err := envBoolOrDefault("MCP_HTTP_ENABLED", false)
	if err != nil {
		return err
	}
	if !enabled {
		c.warnMCPSettingsNotUsed()
		return nil
	}
	if len(c.ServiceTokens) == 0 {
		return ruleError("MCP_HTTP_ENABLED=true requires SERVICE_TOKEN or SERVICE_TOKENS")
	}
	settings := MCPHTTPConfig{Enabled: true, Addr: envOrDefault("MCP_HTTP_ADDR", defaultMCPAddr)}
	if addrErr := c.checkMCPAddr(ctx, settings.Addr); addrErr != nil {
		return addrErr
	}
	if settings.AllowedOrigins, err = parseOrigins(os.Getenv("MCP_HTTP_ALLOWED_ORIGINS")); err != nil {
		return err
	}
	if settings.Concurrency, err = envIntOrDefault("MCP_HTTP_CONCURRENCY", defaultMCPConcurrency); err != nil {
		return err
	}
	if settings.Concurrency < 1 || settings.Concurrency > 1024 {
		return ruleError("MCP_HTTP_CONCURRENCY must be between 1 and 1024")
	}
	if settings.ReadOnly, err = envBoolOrDefault("MCP_HTTP_READ_ONLY", false); err != nil {
		return err
	}
	if settings.OAuthDiscovery, err = envBoolOrDefault("MCP_HTTP_OAUTH_DISCOVERY", false); err != nil {
		return err
	}
	if settings.OAuthDiscovery {
		if discoveryErr := c.checkMCPDiscovery(); discoveryErr != nil {
			return discoveryErr
		}
	}
	c.MCPHTTP = settings
	return nil
}

// checkMCPDiscovery checks that clients can use what the endpoint would publish.
func (c *Config) checkMCPDiscovery() error {
	if c.AuthzMode != AuthzModeGrants {
		return ruleError("MCP_HTTP_OAUTH_DISCOVERY=true requires AUTHZ_MODE=grants")
	}
	if !validEndpointAddress(c.SubjectAuthority.Audience) {
		return ruleError("MCP_HTTP_OAUTH_DISCOVERY=true requires AUTHZ_AUDIENCE to be the public address of the MCP endpoint: https, a host in lower case, a port only if it is not 443, and the path, without a user, query or fragment")
	}
	return nil
}

// validEndpointAddress accepts an HTTPS address in the one spelling that every
// client keeps. Clients compare the address with their own and ask for a token
// with it as the audience, and both comparisons are exact.
func validEndpointAddress(address string) bool {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme != "https" || parsed.User != nil || strings.ContainsAny(address, "?#") || address != parsed.String() {
		return false
	}
	if clean := path.Clean("/" + parsed.Path); parsed.Path != "" && parsed.Path != clean && parsed.Path != clean+"/" {
		return false
	}
	return validOrigin(parsed.Scheme + "://" + parsed.Host)
}

// warnMCPSettingsNotUsed reports the settings that are set while the endpoint is
// off. A value equal to the default, as in .env.example, is not reported.
func (c *Config) warnMCPSettingsNotUsed() {
	isOff := func(key string) func(string) bool {
		return func(string) bool {
			on, err := envBoolOrDefault(key, false)
			return err == nil && !on
		}
	}
	for _, setting := range []struct {
		key       string
		isDefault func(string) bool
	}{
		{"MCP_HTTP_ADDR", func(value string) bool { return value == defaultMCPAddr }},
		{"MCP_HTTP_ALLOWED_ORIGINS", func(string) bool { return false }},
		{"MCP_HTTP_CONCURRENCY", func(value string) bool { return value == strconv.Itoa(defaultMCPConcurrency) }},
		{"MCP_HTTP_OAUTH_DISCOVERY", isOff("MCP_HTTP_OAUTH_DISCOVERY")},
		{"MCP_HTTP_READ_ONLY", isOff("MCP_HTTP_READ_ONLY")},
	} {
		if value := os.Getenv(setting.key); value != "" && !setting.isDefault(value) {
			c.warnSetting(setting.key, stateNotUsed, "MCP_HTTP_ENABLED is false, so the service does not serve MCP")
		}
	}
}

// checkMCPAddr checks the form of MCP_HTTP_ADDR and that no other listener of
// the service has its port. An empty host would mean every interface, which has
// to be written out.
func (c *Config) checkMCPAddr(ctx context.Context, addr string) error {
	host, port, ok := parseListenAddr(ctx, addr)
	if ok && host == "" {
		return ruleError("MCP_HTTP_ADDR must name a host: 127.0.0.1 accepts connections of this machine only, 0.0.0.0 accepts them on every interface")
	}
	if !ok || port == 0 || !validServerHost(host) {
		return ruleError("MCP_HTTP_ADDR must be a host and port such as 127.0.0.1:8082")
	}
	if apiPort, err := strconv.Atoi(c.ServerPort); err == nil && port == apiPort && overlappingListenHosts(host, c.ServerHost) {
		return ruleError("MCP_HTTP_ADDR must not use the port of the API (SERVER_PORT) on the same interface; choose another port")
	}
	if metricsHost, metricsPort, metricsOK := parseListenAddr(ctx, c.MetricsAddr); metricsOK && port == metricsPort && overlappingListenHosts(host, metricsHost) {
		return ruleError("MCP_HTTP_ADDR must not use the port of METRICS_ADDR on the same interface; choose another port")
	}
	return nil
}

// overlappingListenHosts reports whether one of the hosts includes the other.
// Some systems let a listener on one interface open next to a listener on every
// interface and then hand it the connections that were meant for the other.
func overlappingListenHosts(a, b string) bool {
	return sameListenHost(a, b) || normalizeListenHost(a) == anyListenHost || normalizeListenHost(b) == anyListenHost
}

func parseOrigins(list string) ([]string, error) {
	var origins []string
	for origin := range strings.SplitSeq(list, ",") {
		origin = strings.TrimSpace(origin)
		if origin == "" || slices.Contains(origins, origin) {
			continue
		}
		if !validOrigin(origin) {
			return nil, ruleError("MCP_HTTP_ALLOWED_ORIGINS must list origins as a browser sends them, separated by commas: scheme://host or scheme://host:port in lower case, without a path, a default port, * or null")
		}
		origins = append(origins, origin)
	}
	if len(origins) > maxMCPOrigins {
		return nil, ruleError("MCP_HTTP_ALLOWED_ORIGINS must list at most %d origins", maxMCPOrigins)
	}
	return origins, nil
}

// validOrigin accepts only the exact text that a browser writes in the Origin
// header, because the header is compared byte by byte: another spelling of the
// same origin would never match.
func validOrigin(origin string) bool {
	parsed, err := url.Parse(origin)
	if err != nil || origin != parsed.Scheme+"://"+parsed.Host || origin != strings.ToLower(origin) {
		return false
	}
	host := parsed.Hostname()
	if host == "" || !validServerHost(host) {
		return false
	}
	if addr, addrErr := netip.ParseAddr(host); addrErr == nil {
		// A browser writes an IPv4 address inside an IPv6 address in another form.
		if addr.Is4In6() || addr.String() != host {
			return false
		}
		if addr.Is6() {
			host = "[" + host + "]"
		}
	}
	if port := parsed.Port(); port != "" {
		number, portErr := strconv.ParseUint(port, 10, 16)
		if portErr != nil || number == 0 || strconv.FormatUint(number, 10) != port ||
			parsed.Scheme == "http" && number == 80 || parsed.Scheme == "https" && number == 443 {
			return false
		}
		host += ":" + port
	}
	return parsed.Host == host
}
