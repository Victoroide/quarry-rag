package config

import (
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

func TestValidateDatabaseSchema(t *testing.T) {
	for _, test := range []struct {
		name   string
		schema string
		want   string
	}{
		{name: "unset", schema: ""},
		{name: "ordinary", schema: "metadata"},
		{name: "public is a valid name", schema: "public"},
		{name: "mixed case", schema: "Mixed Metadata"},
		{name: "embedded quote", schema: `Quote"d`},
		{name: "upper case", schema: "UPPER"},
		{name: "multibyte", schema: "métadonnées"},
		{name: "63 ASCII bytes", schema: strings.Repeat("a", 63)},
		{name: "64 ASCII bytes", schema: strings.Repeat("a", 64), want: "at most 63 bytes"},
		{name: "63 multibyte bytes", schema: strings.Repeat("é", 31) + "a"},
		{name: "64 multibyte bytes", schema: strings.Repeat("é", 32), want: "at most 63 bytes"},
		{name: "invalid UTF-8", schema: "meta\xffdata", want: "valid UTF-8"},
		{name: "NUL", schema: "meta\x00data", want: "control characters"},
		{name: "newline", schema: "meta\ndata", want: "control characters"},
		{name: "DEL", schema: "meta\x7fdata", want: "control characters"},
		{name: "C1 control", schema: "meta\u0085data", want: "control characters"},
		{name: "leading space", schema: " metadata", want: "start or end with whitespace"},
		{name: "trailing space", schema: "metadata ", want: "start or end with whitespace"},
		{name: "leading no-break space", schema: " metadata", want: "start or end with whitespace"},
		{name: "trailing ideographic space", schema: "metadata　", want: "start or end with whitespace"},
		{name: "only whitespace", schema: "   ", want: "start or end with whitespace"},
		{name: "interior whitespace", schema: "meta data"},
		{name: "user placeholder", schema: "$user", want: "$user"},
		{name: "quoted placeholder prefix is a plain name", schema: "$users"},
		{name: "temporary schema", schema: "pg_temp", want: "pg_"},
		{name: "reserved prefix", schema: "pg_catalog", want: "pg_"},
		{name: "reserved prefix with suffix", schema: "pg_x", want: "pg_"},
		{name: "reserved prefix is case sensitive", schema: "PG_x"},
		{name: "information schema", schema: "information_schema", want: "information_schema"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateDatabaseSchema(test.schema)
			if test.want == "" {
				if err != nil {
					t.Fatalf("ValidateDatabaseSchema(%q) = %v, want nil", test.schema, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("ValidateDatabaseSchema(%q) = %v, want error containing %q", test.schema, err, test.want)
			}
		})
	}
}

func TestValidateDatabaseSchemaErrorsOmitValue(t *testing.T) {
	for _, schema := range []string{
		"secret-" + strings.Repeat("x", 64),
		"secret\x00schema",
		"secret\xffschema",
		" secret-schema",
		"$user",
		"pg_secret",
		"information_schema",
	} {
		err := ValidateDatabaseSchema(schema)
		if err == nil {
			t.Fatalf("expected %q to be rejected", schema)
		}
		if !strings.Contains(err.Error(), "DATABASE_SCHEMA") {
			t.Fatalf("error %q does not name the setting", err)
		}
		if strings.Contains(err.Error(), "secret") {
			t.Fatalf("error %q contains the configured value", err)
		}
	}
}

func TestDatabaseSchemaFromEnvironment(t *testing.T) {
	t.Setenv("DATABASE_SCHEMA", "")
	schema, err := DatabaseSchemaFromEnv()
	if err != nil || schema != "" {
		t.Fatalf("unset schema = %q, %v", schema, err)
	}
	t.Setenv("DATABASE_SCHEMA", "Mixed Metadata")
	schema, err = DatabaseSchemaFromEnv()
	if err != nil || schema != "Mixed Metadata" {
		t.Fatalf("schema = %q, %v; the value must be used verbatim", schema, err)
	}
	t.Setenv("DATABASE_SCHEMA", " padded")
	if _, err = DatabaseSchemaFromEnv(); err == nil || strings.Contains(err.Error(), "padded") {
		t.Fatalf("expected a value-free error, got %v", err)
	}
}

func TestLoadReadsAndValidatesDatabaseSchema(t *testing.T) {
	t.Setenv("GO_RAG_FAKE_MODE", "true")
	t.Setenv("DATABASE_URL", "host=localhost dbname=rag")
	t.Setenv("DATABASE_SCHEMA", "")
	cfg, err := Load()
	if err != nil || cfg.DatabaseSchema != "" {
		t.Fatalf("unset schema = %q, %v", cfg.DatabaseSchema, err)
	}
	t.Setenv("DATABASE_SCHEMA", "Mixed Metadata")
	if cfg, err = Load(); err != nil || cfg.DatabaseSchema != "Mixed Metadata" {
		t.Fatalf("schema = %q, %v", cfg.DatabaseSchema, err)
	}
	t.Setenv("DATABASE_SCHEMA", "pg_metadata")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "DATABASE_SCHEMA") || strings.Contains(err.Error(), "pg_metadata") {
		t.Fatalf("expected a value-free DATABASE_SCHEMA error, got %v", err)
	}
}

func TestSourceUploadMaintenanceReadsDatabaseSchema(t *testing.T) {
	awsConfigEnvironment(t)
	t.Setenv("DATABASE_URL", "host=localhost dbname=rag")
	t.Setenv("S3_BUCKET", "bucket")
	t.Setenv("DATABASE_SCHEMA", "Mixed Metadata")
	cfg, err := LoadSourceUploadMaintenance()
	if err != nil || cfg.DatabaseSchema != "Mixed Metadata" {
		t.Fatalf("schema = %q, %v", cfg.DatabaseSchema, err)
	}
	t.Setenv("DATABASE_SCHEMA", "$user")
	if _, err = LoadSourceUploadMaintenance(); err == nil || !strings.Contains(err.Error(), "DATABASE_SCHEMA") {
		t.Fatalf("expected a DATABASE_SCHEMA error, got %v", err)
	}
}

func FuzzValidateDatabaseSchema(f *testing.F) {
	for _, seed := range []string{
		"", "metadata", "Mixed Metadata", `Quote"d`, "UPPER", "métadonnées", "$user", "pg_temp", "PG_x",
		"information_schema", " padded", "padded ", "a\x00b", "a\xffb", "a\u0085b", " x", strings.Repeat("é", 32),
		strings.Repeat("a", 63), strings.Repeat("a", 64),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, schema string) {
		err := ValidateDatabaseSchema(schema)
		if err != nil {
			if !strings.HasPrefix(err.Error(), "config: DATABASE_SCHEMA must ") {
				t.Fatalf("error %q must name the setting and the broken rule", err)
			}
			return
		}
		if schema == "" {
			return
		}
		runes := []rune(schema)
		switch {
		case len(schema) > 63, !utf8.ValidString(schema), strings.ContainsFunc(schema, unicode.IsControl),
			unicode.IsSpace(runes[0]), unicode.IsSpace(runes[len(runes)-1]),
			schema == "$user", strings.HasPrefix(schema, "pg_"), schema == "information_schema":
			t.Fatalf("accepted a name that breaks an invariant: %q", schema)
		}
		if got := quotedIdentifierValue(t, pgx.Identifier{schema}.Sanitize()); got != schema {
			t.Fatalf("quoted identifier round trip = %q, want %q", got, schema)
		}
	})
}

// quotedIdentifierValue undoes the double-quote escaping of a single
// identifier produced by pgx, exactly as PostgreSQL reads it back.
func quotedIdentifierValue(t *testing.T, quoted string) string {
	t.Helper()
	if len(quoted) < 2 || quoted[0] != '"' || quoted[len(quoted)-1] != '"' {
		t.Fatalf("identifier %q is not double quoted", quoted)
	}
	return strings.ReplaceAll(quoted[1:len(quoted)-1], `""`, `"`)
}
