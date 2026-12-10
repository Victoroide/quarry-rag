package postgres

import (
	"errors"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// ErrInvalidConfig reports a DATABASE_URL that pgx cannot parse or that fails
// startup validation. The error text names a setting or syntax, never a value.
var ErrInvalidConfig = errors.New("postgres: invalid connection configuration")

const (
	configErrorPrefix   = "postgres: configure pool: "
	invalidConfigDetail = "invalid connection string"

	invalidSettingNameDetail = "invalid setting name; a connection URI must use the postgres or postgresql scheme"
)

type configError struct {
	detail string
}

func (e *configError) Error() string {
	return configErrorPrefix + e.detail
}

func (e *configError) Is(target error) bool {
	return target == ErrInvalidConfig
}

// parseFailures lists the fixed leading text of pgx v5.13.0 parse messages.
// A static message matches only exactly or followed by " (" and its cause, so
// "pool_max_conn_lifetime" never matches "pool_max_conn_lifetime_jitter".
var parseFailures = []struct {
	message, setting string
	static           bool
}{
	{message: "failed to parse as URL", setting: "connection URI", static: true},
	{message: "failed to parse as keyword/value", setting: "keyword/value connection string", static: true},
	{message: "failed to read service", setting: "service settings", static: true},
	{message: "invalid sslcertmode", setting: "sslcertmode", static: true},
	{message: "invalid connect_timeout", setting: "connect_timeout", static: true},
	{message: "could not match ", setting: "host and port lists"},
	{message: "invalid port", setting: "port", static: true},
	{message: "failed to configure TLS", setting: "TLS settings", static: true},
	{message: "unknown target_session_attrs value: ", setting: "target_session_attrs"},
	{message: "invalid min_protocol_version: ", setting: "min_protocol_version"},
	{message: "invalid max_protocol_version: ", setting: "max_protocol_version"},
	{message: "min_protocol_version cannot be greater than max_protocol_version", setting: "protocol version range", static: true},
	{message: "unknown channel_binding value: ", setting: "channel_binding"},
	{message: "invalid require_auth", setting: "require_auth", static: true},
	{message: "cannot parse statement_cache_capacity", setting: "statement_cache_capacity", static: true},
	{message: "cannot parse description_cache_capacity", setting: "description_cache_capacity", static: true},
	{message: "invalid default_query_exec_mode", setting: "default_query_exec_mode", static: true},
	{message: "cannot parse pool_max_conns", setting: "pool_max_conns", static: true},
	{message: "pool_max_conns too small", setting: "pool_max_conns", static: true},
	{message: "cannot parse pool_min_conns", setting: "pool_min_conns", static: true},
	{message: "cannot parse pool_min_idle_conns", setting: "pool_min_idle_conns", static: true},
	{message: "cannot parse pool_max_conn_lifetime", setting: "pool_max_conn_lifetime", static: true},
	{message: "cannot parse pool_max_conn_lifetime_jitter", setting: "pool_max_conn_lifetime_jitter", static: true},
	{message: "cannot parse pool_max_conn_idle_time", setting: "pool_max_conn_idle_time", static: true},
	{message: "cannot parse pool_health_check_period", setting: "pool_health_check_period", static: true},
	{message: "cannot parse pool_ping_timeout", setting: "pool_ping_timeout", static: true},
}

func configurationError(err error) error {
	var parseErr *pgconn.ParseConfigError
	if !errors.As(err, &parseErr) || parseErr == nil {
		return &configError{detail: invalidConfigDetail}
	}
	detached := *parseErr
	detached.ConnString = ""
	text, ok := strings.CutPrefix(detached.Error(), "cannot parse ``: ")
	if !ok {
		return &configError{detail: invalidConfigDetail}
	}
	for _, failure := range parseFailures {
		if matchParseFailure(text, failure.message, failure.static) {
			return &configError{detail: "invalid " + failure.setting}
		}
	}
	return &configError{detail: invalidConfigDetail}
}

func matchParseFailure(text, message string, static bool) bool {
	rest, ok := strings.CutPrefix(text, message)
	if !ok {
		return false
	}
	if !static {
		return true
	}
	return rest == "" || strings.HasPrefix(rest, " (")
}

// checkSettingNames rejects a runtime parameter whose name is not shaped like
// a PostgreSQL setting name. When pgx reads a URI as keyword/value settings,
// the first name holds the URI up to the first equals sign, including any
// credentials. The error names neither the setting nor any value.
func checkSettingNames(params map[string]string) error {
	for name := range params {
		if !validSettingName(name) {
			return &configError{detail: invalidSettingNameDetail}
		}
	}
	return nil
}

// validSettingName reports whether name is one or more identifiers joined by
// dots. An identifier starts with an ASCII letter, an underscore or a byte of
// 0x80 or above, and continues with those, digits or a dollar sign. This
// accepts every startup parameter name PostgreSQL accepts, and more.
func validSettingName(name string) bool {
	componentStart := true
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c == '.':
			if componentStart {
				return false
			}
			componentStart = true
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_', c >= 0x80:
			componentStart = false
		case (c >= '0' && c <= '9') || c == '$':
			if componentStart {
				return false
			}
		default:
			return false
		}
	}
	return !componentStart
}
