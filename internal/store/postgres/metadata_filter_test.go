package postgres

import (
	"context"
	"encoding/json"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func TestMetadataPath(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   domain.MetadataCondition
		want string
	}{
		{"text", domain.MetadataCondition{Key: "department", Op: domain.MetadataEqual, Value: "legal"}, `$."department" ? (@ == "legal")`},
		{"number", domain.MetadataCondition{Key: "year", Op: domain.MetadataAtLeast, Value: json.Number("2024.0")}, `$."year" ? (@ >= 2024.0)`},
		{"upper bound", domain.MetadataCondition{Key: "date", Op: domain.MetadataAtMost, Value: "2024-03-01"}, `$."date" ? (@ <= "2024-03-01")`},
		{"list", domain.MetadataCondition{Key: "a.b", Op: domain.MetadataIn, Value: []any{"x", json.Number("-1"), true}}, `$."a.b" ? (@ == "x" || @ == -1 || @ == true)`},
		{"quotes", domain.MetadataCondition{Key: `a" ? (true) \`, Op: domain.MetadataEqual, Value: "\") || (1 == 1\n\u2028<"}, `$."a\" ? (true) \\" ? (@ == "\") || (1 == 1\n\u2028\u003c")`},
		{"unknown operator", domain.MetadataCondition{Key: "a", Op: "ne", Value: "x"}, ""},
		{"no operator", domain.MetadataCondition{Key: "a", Value: "x"}, ""},
		{"no value", domain.MetadataCondition{Key: "a", Op: domain.MetadataEqual}, ""},
		{"list for one value", domain.MetadataCondition{Key: "a", Op: domain.MetadataEqual, Value: []any{"x"}}, ""},
		{"one value for a list", domain.MetadataCondition{Key: "a", Op: domain.MetadataIn, Value: "x"}, ""},
		{"empty list", domain.MetadataCondition{Key: "a", Op: domain.MetadataIn, Value: []any{}}, ""},
		{"unknown type", domain.MetadataCondition{Key: "a", Op: domain.MetadataIn, Value: []any{"x", 1.5}}, ""},
		{"malformed number", domain.MetadataCondition{Key: "a", Op: domain.MetadataEqual, Value: json.Number("1) || (1 == 1")}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, err := metadataPath(tc.in)
			require.Equal(t, tc.want, path)
			if tc.want == "" {
				require.Equal(t, errMetadataCondition, err, "a refusal repeats neither key nor value")
				return
			}
			require.NoError(t, err)
		})
	}
}

// metadataHolds is the meaning of a condition, written without PostgreSQL.
func metadataHolds(metadata map[string]any, condition domain.MetadataCondition) bool {
	wanted, isList := condition.Value.([]any)
	if !isList {
		wanted = []any{condition.Value}
	}
	stored := []any{metadata[condition.Key]}
	// PostgreSQL looks into a list, and into the lists that are its values.
	for range 2 {
		var values []any
		for _, value := range stored {
			if list, nested := value.([]any); nested {
				values = append(values, list...)
			} else {
				values = append(values, value)
			}
		}
		stored = values
	}
	for _, value := range stored {
		for _, want := range wanted {
			if order, typed := compareMetadata(value, want); typed &&
				(order == 0 || order > 0 && condition.Op == domain.MetadataAtLeast || order < 0 && condition.Op == domain.MetadataAtMost) {
				return true
			}
		}
	}
	return false
}

func compareMetadata(value, want any) (order int, typed bool) {
	switch want := want.(type) {
	case string:
		text, ok := value.(string)
		return strings.Compare(text, want), ok
	case bool:
		truth, ok := value.(bool)
		if truth != want {
			return 1, false
		}
		return 0, ok
	case json.Number:
		number, ok := value.(json.Number)
		if !ok {
			return 0, false
		}
		left, _ := new(big.Rat).SetString(string(number))
		right, _ := new(big.Rat).SetString(string(want))
		return left.Cmp(right), true
	}
	return 0, false
}

// numbersWithLongExponent are valid but cost the reference too much memory.
var numbersWithLongExponent = regexp.MustCompile(`[eE][+-]?\d{3,}`)

func FuzzMetadataCondition(f *testing.F) {
	conn, err := pgx.Connect(f.Context(), pgtest.Start(f))
	require.NoError(f, err)
	f.Cleanup(func() { require.NoError(f, conn.Close(context.WithoutCancel(f.Context()))) })

	operators := []domain.MetadataOperator{domain.MetadataEqual, domain.MetadataIn, domain.MetadataAtLeast, domain.MetadataAtMost}
	const listed, nested, other, wrapped = 4, 8, 16, 32
	for _, seed := range []struct {
		key, value, stored string
		shape              byte
	}{
		{"department", "legal", "legal", 0},
		{"year", "2024", "2024.0", 0},
		{"year", "9007199254740993", "9007199254740992", 2},
		{"year", `"2024"`, "2024", 0},
		{"ratio", "-0.0", "0e5", 3},
		{"tags", "a", `["b","a"]`, 1},
		{"tags", "a", `["b",["c","a"]]`, 0},
		{"date", "2024-03-01", "2024-03-02T10:00:00Z", 2},
		{"flag", "true", "true", 0},
		{"empty", "x", "null", 3},
		{"object", "1", `{"object":1}`, 0},
		{`a.b "quoted" \ $ @`, "line\r\nbreak\t\u2028<&>\x01\x7f", "line\r\nbreak\t\u2028<&>\x01\x7f", listed},
		{"$", `") || (1 == 1`, "x", 1},
		{"語", "é", "e\u0301", nested},
		{"missing", "1", "1", other},
		{"items", "1", "1", wrapped | listed},
	} {
		f.Add(seed.key, seed.value, seed.stored, seed.shape)
	}

	// A text that is JSON stands for its value, and any other text for itself.
	decode := func(t *testing.T, text string) any {
		if !utf8.ValidString(text) || strings.ContainsRune(text, 0) || strings.Contains(text, `\u0000`) || numbersWithLongExponent.MatchString(text) {
			t.Skip()
		}
		decoder := json.NewDecoder(strings.NewReader(text))
		decoder.UseNumber()
		var value any
		if !json.Valid([]byte(text)) || decoder.Decode(&value) != nil {
			return text
		}
		return value
	}
	f.Fuzz(func(t *testing.T, key, valueText, storedText string, shape byte) {
		if key == "" || len(key) > domain.MaxMetadataKeyBytes || len(valueText) > domain.MaxMetadataTextBytes || len(storedText) > 4096 {
			t.Skip()
		}
		if !utf8.ValidString(key) || strings.ContainsRune(key, 0) {
			t.Skip()
		}
		condition := domain.MetadataCondition{Key: key, Op: operators[shape%4], Value: decode(t, valueText)}
		switch condition.Value.(type) {
		case string, json.Number:
		case bool:
			if condition.Op == domain.MetadataAtLeast || condition.Op == domain.MetadataAtMost {
				t.Skip()
			}
		default:
			t.Skip()
		}
		if condition.Op == domain.MetadataIn {
			condition.Value = []any{"another value", condition.Value, json.Number(strconv.Itoa(int(shape)))}
		}
		stored := decode(t, storedText)
		if shape&listed != 0 {
			stored = []any{true, stored}
		}
		if shape&nested != 0 {
			stored = []any{stored}
		}
		if shape&wrapped != 0 {
			stored = map[string]any{key: stored}
		}
		metadata := map[string]any{key: stored, "another field": "another value"}
		if shape&other != 0 {
			delete(metadata, key)
		}

		path, pathErr := metadataPath(condition)
		require.NoError(t, pathErr)
		document, marshalErr := json.Marshal(metadata)
		require.NoError(t, marshalErr)
		var matched bool
		require.NoError(t, conn.QueryRow(t.Context(), `SELECT $1::jsonb @? $2::jsonpath`, string(document), path).Scan(&matched), path)
		require.Equal(t, metadataHolds(metadata, condition), matched, "%s on %s", path, document)
	})
}
