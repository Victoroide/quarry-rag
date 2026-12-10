package config

import (
	"errors"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxDatabaseSchemaBytes is the longest identifier PostgreSQL stores. A longer
// name is silently truncated, which would address a different schema.
const maxDatabaseSchemaBytes = 63

// ValidateDatabaseSchema checks a DATABASE_SCHEMA value. The name is used
// verbatim: case is significant and nothing is trimmed. An empty name means the
// setting is unset and is accepted. Errors name the setting and the rule that
// failed, never the value.
func ValidateDatabaseSchema(name string) error {
	switch {
	case name == "":
		return nil
	case len(name) > maxDatabaseSchemaBytes:
		return errors.New("config: DATABASE_SCHEMA must be at most 63 bytes")
	case !utf8.ValidString(name):
		return errors.New("config: DATABASE_SCHEMA must be valid UTF-8")
	case strings.ContainsFunc(name, unicode.IsControl):
		return errors.New("config: DATABASE_SCHEMA must not contain control characters")
	}
	if first, _ := utf8.DecodeRuneInString(name); unicode.IsSpace(first) {
		return errors.New("config: DATABASE_SCHEMA must not start or end with whitespace")
	}
	if last, _ := utf8.DecodeLastRuneInString(name); unicode.IsSpace(last) {
		return errors.New("config: DATABASE_SCHEMA must not start or end with whitespace")
	}
	switch {
	case name == "$user":
		// The placeholder keeps its meaning inside search_path even when quoted.
		return errors.New("config: DATABASE_SCHEMA must not be $user")
	case strings.HasPrefix(name, "pg_"):
		// PostgreSQL reserves the prefix, and pg_temp stays special when quoted.
		return errors.New("config: DATABASE_SCHEMA must not start with pg_")
	case name == "information_schema":
		return errors.New("config: DATABASE_SCHEMA must not be information_schema")
	}
	return nil
}

// DatabaseSchemaFromEnv reads and validates DATABASE_SCHEMA for commands that
// read DATABASE_URL themselves. It returns an empty name when the setting is
// unset.
func DatabaseSchemaFromEnv() (string, error) {
	name := os.Getenv("DATABASE_SCHEMA")
	return name, ValidateDatabaseSchema(name)
}
