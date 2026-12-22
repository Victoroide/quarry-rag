package config

import (
	"net/url"
	"os"
	"strings"
	"testing"
)

func TestServerHostDefaultEmpty(t *testing.T) {
	t.Setenv("GO_RAG_FAKE_MODE", "true")
	t.Setenv("DATABASE_URL", "host=localhost dbname=rag")
	t.Setenv("SERVER_HOST", "")
	if err := os.Unsetenv("SERVER_HOST"); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ServerHost != "" {
		t.Fatalf("ServerHost = %q, want empty", cfg.ServerHost)
	}
	if got := cfg.ListenAddr(); got != ":8081" {
		t.Fatalf("ListenAddr() = %q, want %q", got, ":8081")
	}
	if got := cfg.LocalConnectAddr(); got != "127.0.0.1:8081" {
		t.Fatalf("LocalConnectAddr() = %q, want %q", got, "127.0.0.1:8081")
	}
}

func TestServerHostAcceptedForms(t *testing.T) {
	for _, tc := range []struct {
		name string
		host string
	}{
		{"empty", ""},
		{"ipv4 loopback", "127.0.0.1"},
		{"ipv4 unspecified", "0.0.0.0"},
		{"ipv4 address", "192.0.2.10"},
		{"ipv6 loopback", "::1"},
		{"ipv6 unspecified", "::"},
		{"ipv6 address", "2001:db8::1"},
		{"localhost", "localhost"},
		{"hostname with digits and hyphens", "api-1.internal.example"},
		{"uppercase hostname", "API-01.Example"},
		{"hexadecimal first label", "0x7f.example"},
		{"hexadecimal prefix with letters", "private.0xyz"},
		{"ipv4 in ipv6", "::ffff:127.0.0.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GO_RAG_FAKE_MODE", "true")
			t.Setenv("DATABASE_URL", "host=localhost dbname=rag")
			t.Setenv("SERVER_HOST", tc.host)
			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load() rejected %q: %v", tc.host, err)
			}
			if cfg.ServerHost != tc.host {
				t.Fatalf("ServerHost = %q, want %q", cfg.ServerHost, tc.host)
			}
		})
	}
}

func TestServerHostRejectedForms(t *testing.T) {
	const wantErr = "config: SERVER_HOST must be an IP address without brackets or a host name"
	httpScheme := (&url.URL{Scheme: "http", Host: "127.0.0.1"}).String()
	httpsScheme := (&url.URL{Scheme: "https", Host: "private.example"}).String()
	for _, tc := range []struct {
		name  string
		value string
		leak  string
	}{
		{"leading space", " 127.0.0.1", "127.0.0.1"},
		{"trailing space", "127.0.0.1 ", "127.0.0.1"},
		{"internal space", "private host", "private"},
		{"tab", "\tprivate.example", "private"},
		{"newline", "private.example\n", "private"},
		{"carriage return", "private.example\r", "private"},
		{"soh control", "private\x01host", "private"},
		{"us control", "private\x1fhost", "private"},
		{"del control", "private\x7fhost", "private"},
		{"ipv4 with port", "127.0.0.1:8081", "8081"},
		{"hostname with port", "private.example:8081", "private"},
		{"bare colon port", ":8081", "8081"},
		{"bare numeric port", "8081", "8081"},
		{"ipv6 brackets", "[::1]", "::1"},
		{"ipv6 brackets and port", "[::1]:8081", "::1"},
		{"hostname brackets", "[private.example]", "private"},
		{"ipv6 zone", "fe80::1%eth0", "eth0"},
		{"http scheme", httpScheme, "127.0.0.1"},
		{"https scheme", httpsScheme, "private"},
		{"ipv4 with path", "127.0.0.1/private", "private"},
		{"hostname with path", "private.example/api", "private"},
		{"leading slash path", "/private/sock", "private"},
		{"leading dot", ".private.example", "private"},
		{"trailing dot", "private.example.", "private"},
		{"empty label", "private..example", "private"},
		{"leading hyphen", "-private.example", "private"},
		{"trailing hyphen", "private-.example", "private"},
		{"invalid ipv4 numeric tld", "127.0.0.256", "256"},
		{"underscore", "private_host", "private"},
		{"hexadecimal address", "0x7f000001", "7f000001"},
		{"uppercase hexadecimal address", "0X7F000001", "7F000001"},
		{"hexadecimal parts", "0x7f.0x1", "7f"},
		{"hexadecimal prefix only", "0x", "0x"},
		{"octal address", "0177.0.0.01", "0177"},
		{"decimal address", "2130706433", "2130706433"},
		{"host name with hexadecimal last label", "private.0x10", "private"},
		{"label too long", strings.Repeat("a", 64), strings.Repeat("a", 64)},
		{"hostname too long", strings.Repeat("a.", 127) + "a", "a.a."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GO_RAG_FAKE_MODE", "true")
			t.Setenv("DATABASE_URL", "host=localhost dbname=rag")
			t.Setenv("SERVER_HOST", tc.value)
			_, err := Load()
			if err == nil || err.Error() != wantErr {
				t.Fatalf("Load() error = %v, want %q", err, wantErr)
			}
			if strings.Contains(err.Error(), tc.value) || strings.Contains(err.Error(), tc.leak) {
				t.Fatalf("error leaked SERVER_HOST value: %v", err)
			}
		})
	}
	t.Run("nul control via validate", func(t *testing.T) {
		cfg := baseValidConfig()
		cfg.ServerHost = "private\x00host"
		err := cfg.validate()
		if err == nil || err.Error() != wantErr {
			t.Fatalf("validate() error = %v, want %q", err, wantErr)
		}
		if strings.Contains(err.Error(), "private") {
			t.Fatalf("error leaked SERVER_HOST value: %v", err)
		}
	})
}

func TestConfigListenAndLocalConnectAddr(t *testing.T) {
	for _, tc := range []struct {
		name   string
		host   string
		port   string
		listen string
		local  string
	}{
		{"empty", "", "8081", ":8081", "127.0.0.1:8081"},
		{"ipv4 unspecified", "0.0.0.0", "8081", "0.0.0.0:8081", "127.0.0.1:8081"},
		{"ipv4 loopback", "127.0.0.1", "8081", "127.0.0.1:8081", "127.0.0.1:8081"},
		{"ipv4 specific", "127.0.0.2", "9000", "127.0.0.2:9000", "127.0.0.2:9000"},
		{"ipv6 unspecified", "::", "8081", "[::]:8081", "[::1]:8081"},
		{"ipv6 unspecified expanded", "0:0:0:0:0:0:0:0", "8081", "[0:0:0:0:0:0:0:0]:8081", "[::1]:8081"},
		{"ipv6 loopback", "::1", "8081", "[::1]:8081", "[::1]:8081"},
		{"ipv6 specific", "2001:db8::1", "8081", "[2001:db8::1]:8081", "[2001:db8::1]:8081"},
		{"ipv4 in ipv6 loopback", "::ffff:127.0.0.1", "8081", "[::ffff:127.0.0.1]:8081", "[::ffff:127.0.0.1]:8081"},
		{"ipv4 in ipv6 unspecified", "::ffff:0.0.0.0", "8081", "[::ffff:0.0.0.0]:8081", "127.0.0.1:8081"},
		{"localhost", "localhost", "8081", "localhost:8081", "localhost:8081"},
		{"hostname", "api-1.internal", "8081", "api-1.internal:8081", "api-1.internal:8081"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{ServerHost: tc.host, ServerPort: tc.port}
			if got := cfg.ListenAddr(); got != tc.listen {
				t.Fatalf("ListenAddr() = %q, want %q", got, tc.listen)
			}
			if got := cfg.LocalConnectAddr(); got != tc.local {
				t.Fatalf("LocalConnectAddr() = %q, want %q", got, tc.local)
			}
		})
	}
}
