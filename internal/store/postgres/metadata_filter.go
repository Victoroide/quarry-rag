package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/jackc/pgx/v5"
)

// errMetadataCondition reports a condition that no request can carry. It does
// not repeat the condition, which can hold private text.
var errMetadataCondition = errors.New("postgres: unsupported metadata condition")

// metadataLiteral writes a string, number or boolean as JSON, which is also its
// jsonpath literal. A key or value thus cannot change the path around it.
func metadataLiteral(value any) (string, error) {
	switch value.(type) {
	case string, bool, json.Number:
	default:
		return "", errMetadataCondition
	}
	literal, err := json.Marshal(value)
	if err != nil {
		return "", errMetadataCondition
	}
	return string(literal), nil
}

// metadataPredicate writes a condition on the documents relation aliased d, with
// its arguments from position n on. It does not hold, without an error, for a
// missing field or a value of another type. A list matches with one of its values
// or of the lists among them.
func metadataPredicate(condition domain.MetadataCondition, n int) (predicate string, args []any, err error) {
	key, err := metadataLiteral(condition.Key)
	if err != nil {
		return "", nil, err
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
		return "", nil, errMetadataCondition
	}
	if len(values) == 0 {
		return "", nil, errMetadataCondition
	}
	literals := make([]string, len(values))
	for i, value := range values {
		if literals[i], err = metadataLiteral(value); err != nil {
			return "", nil, err
		}
	}
	if len(literals) == 1 {
		return fmt.Sprintf(" AND d.metadata @? $%d::jsonpath", n), []any{"$." + key + " ? (@ " + operator + " " + literals[0] + ")"}, nil
	}
	// The field is read once and compared with all values together. The path
	// answers true if any value of the field equals any of the variable.
	return fmt.Sprintf(" AND jsonb_path_query_array(d.metadata, $%d::jsonpath, $%d::jsonb) @> 'true'", n, n+1),
		[]any{"$." + key + "[*] == $values[*]", `{"values":[` + strings.Join(literals, ",") + "]}"}, nil
}

// appendMetadataPredicates requires the documents relation aliased d to satisfy
// every condition.
func appendMetadataPredicates(args []any, conditions []domain.MetadataCondition) (predicates string, next []any, err error) {
	var b strings.Builder
	for _, condition := range conditions {
		predicate, values, predicateErr := metadataPredicate(condition, len(args)+1)
		if predicateErr != nil {
			return "", nil, predicateErr
		}
		args = append(args, values...)
		b.WriteString(predicate)
	}
	return b.String(), args, nil
}

// MatchingDocuments returns the IDs of up to limit completed documents that
// satisfy every part of filter, in no particular order.
func MatchingDocuments(ctx context.Context, pool *Pool, filter domain.VectorFilter, limit int) ([]string, error) {
	query, args, matches, err := matchingDocumentsSQL(filter, limit)
	if err != nil || !matches {
		return nil, err
	}
	// No index covers the metadata, so this can read every document.
	if err = pool.broadSearches.take(ctx); err != nil {
		return nil, fmt.Errorf("postgres: matching documents: %w", err)
	}
	defer pool.broadSearches.giveBack()
	rows, err := pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("postgres: matching documents: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("postgres: matching documents: %w", err)
	}
	return ids, nil
}

// matchingDocumentsSQL reads only documents. A search applies the same parts of
// filter, so it never finds a chunk of a document that this statement leaves out.
func matchingDocumentsSQL(filter domain.VectorFilter, limit int) (query string, args []any, matches bool, err error) {
	var predicates strings.Builder
	for _, label := range []struct{ column, value string }{
		{"doc_type", filter.DocType},
		{"collection", filter.Collection},
	} {
		if label.value != "" {
			args = append(args, label.value)
			fmt.Fprintf(&predicates, " AND d.%s=$%d", label.column, len(args))
		}
	}
	documents := 0
	if filter.DocumentIDs != nil {
		ids := canonicalListedIDs(filter.DocumentIDs)
		if len(ids) == 0 {
			return "", nil, false, nil
		}
		args = append(args, ids)
		documents = len(args)
		fmt.Fprintf(&predicates, " AND d.id=ANY($%d::uuid[])", documents)
	}
	conditions, args, err := appendMetadataPredicates(args, filter.Metadata)
	if err != nil {
		return "", nil, false, err
	}
	join, args, ok := authorizedJoin(args, filter.Authorized, documents)
	if !ok {
		return "", nil, false, nil
	}
	args = append(args, limit)
	return fmt.Sprintf("SELECT d.id::text FROM documents d%s WHERE d.status='completed'%s%s LIMIT $%d", join, predicates.String(), conditions, len(args)), args, true, nil
}
