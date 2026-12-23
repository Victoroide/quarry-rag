package config

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// ValidateMetricsAddr checks the form of METRICS_ADDR and that it does not take
// the address of the API. The server calls it before the first connection. Load
// does not, because the operator commands read the same environment and open no
// listener. Whether another program holds the port is known only when the
// listener opens; that failure names METRICS_ADDR too.
func (c *Config) ValidateMetricsAddr(ctx context.Context) error {
	if c.MetricsAddr == "" {
		return nil
	}
	host, port, err := net.SplitHostPort(c.MetricsAddr)
	if err != nil || !validListenHost(host) {
		return errMetricsAddrForm()
	}
	// The listener resolves the port in the same way: a number, the name of a
	// service, or nothing for a port that the system chooses.
	number, err := net.DefaultResolver.LookupPort(ctx, "tcp", port)
	if err != nil {
		return errMetricsAddrForm()
	}
	if apiPort, apiErr := strconv.Atoi(c.ServerPort); apiErr == nil && number != 0 && number == apiPort && sameListenHost(host, c.ServerHost) {
		return ruleError("METRICS_ADDR must not use the host and port of the API (SERVER_HOST and SERVER_PORT)")
	}
	return nil
}

func errMetricsAddrForm() error {
	return ruleError("METRICS_ADDR must be a host and port such as 127.0.0.1:9090 or :9090")
}

// validListenHost accepts what a listen address can name: nothing (every
// interface), an IP address, with or without a zone, or a host name. A resolver
// may know names outside ASCII, so those are left to the listener.
func validListenHost(host string) bool {
	if _, err := netip.ParseAddr(host); err == nil || host == "" {
		return true
	}
	return onlyBytes(host, func(b byte) bool { return isASCIIAlnum(b) || b >= 0x80 || b == '.' || b == '-' || b == '_' })
}

func onlyBytes(text string, allowed func(byte) bool) bool {
	for i := range len(text) {
		if !allowed(text[i]) {
			return false
		}
	}
	return true
}

// sameListenHost reports whether two listen hosts bind the same address: both
// every interface, or the same IP address or host name. A wildcard against one
// interface is left to the listener, because systems differ on it.
func sameListenHost(a, b string) bool {
	return normalizeListenHost(a) == normalizeListenHost(b)
}

func normalizeListenHost(host string) string {
	addr, err := netip.ParseAddr(host)
	if host == "" || (err == nil && addr.Unmap().IsUnspecified()) {
		return "*"
	}
	if err != nil {
		return strings.ToLower(host)
	}
	return addr.Unmap().String()
}
