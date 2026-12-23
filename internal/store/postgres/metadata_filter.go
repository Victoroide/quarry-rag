package postgres

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Victoroide/quarry-rag/internal/domain"
)

// errMetadataCondition reports a condition that no request can carry. It does
// not repeat the condition, which can hold private text.
var errMetadataCondition = errors.New("postgres: unsupported metadata condition")

// metadataPath writes a condition as a jsonpath that selects the matching values
// of the field. The JSON form of a string, number or boolean is also its jsonpath
// literal, so neither a key nor a value can change the path around it.
func metadataPath(condition domain.MetadataCondition) (string, error) {
	key, err := json.Marshal(condition.Key)
	if err != nil {
		return "", errMetadataCondition
	}
	operator, values := "==", []any{condition.Value}
	switch condition.Op {
	case domain.MetadataEqual:
	case domain.MetadataIn:
		values, _ = condition.Value.([]any)
	case domain.MetadataAtLeast:
		operator = ">="
	case domain.MetadataAtMost:
		operator = "<="
	default:
		return "", errMetadataCondition
	}
	if len(values) == 0 {
		return "", errMetadataCondition
	}
	comparisons := make([]string, len(values))
	for i, value := range values {
		switch value.(type) {
		case string, bool, json.Number:
		default:
			return "", errMetadataCondition
		}
		literal, marshalErr := json.Marshal(value)
		if marshalErr != nil {
			return "", errMetadataCondition
		}
		comparisons[i] = "@ " + operator + " " + string(literal)
	}
	return "$." + string(key) + " ? (" + strings.Join(comparisons, " || ") + ")", nil
}

// appendMetadataPredicates requires the documents relation aliased d to satisfy
// every condition. The operator answers false, not an error, for a missing field
// or a value of another type, and a GIN index on the column can support it.
func appendMetadataPredicates(args []any, conditions []domain.MetadataCondition) (predicates string, next []any, err error) {
	var b strings.Builder
	for _, condition := range conditions {
		path, pathErr := metadataPath(condition)
		if pathErr != nil {
			return "", nil, pathErr
		}
		args = append(args, path)
		fmt.Fprintf(&b, " AND d.metadata @? $%d::jsonpath", len(args))
	}
	return b.String(), args, nil
}
