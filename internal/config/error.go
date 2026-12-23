package config

import (
	"errors"
	"fmt"
)

// Error describes a configuration parsing or validation failure.
// Safe names only the setting and rule that failed, never a configured value,
// file path, address, or parser message.
type Error struct {
	Safe string
	Full string
	Err  error
}

// Error returns the detailed diagnostic message for service mode.
func (e *Error) Error() string {
	if e.Full != "" {
		return e.Full
	}
	return "config: " + e.Safe
}

// Unwrap returns the underlying cause when one is attached.
func (e *Error) Unwrap() error {
	return e.Err
}

// SafeError returns the setting-and-rule message from a configuration error,
// or false when err does not carry one.
func SafeError(err error) (string, bool) {
	var cfgErr *Error
	if errors.As(err, &cfgErr) && cfgErr.Safe != "" {
		return cfgErr.Safe, true
	}
	return "", false
}

func ruleError(format string, args ...any) error {
	return &Error{Safe: fmt.Sprintf(format, args...)}
}

func detailError(safe, full string, err error) error {
	return &Error{Safe: safe, Full: full, Err: err}
}
