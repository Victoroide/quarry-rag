package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/Victoroide/quarry-rag/internal/api/middleware"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
)

// metadataFilter is the optional list of metadata conditions of a request. It
// decodes itself, because a body is checked for unknown and repeated fields at
// its top level only.
type metadataFilter []domain.MetadataCondition

// metadataFilterDigits refuses a number whose digits were not all kept.
var metadataFilterDigits = fmt.Sprintf("filter_metadata has a number with more than %d digits in a row", maxConditionDigits)

const filterGrantsMessage = "filter_metadata is unavailable with AUTHZ_MODE=grants"

// tooManyConditions stands for a list with more conditions than a query can have.
var tooManyConditions = []byte("[" + strings.Repeat("0,", domain.MaxMetadataConditions) + "0]")

// UnmarshalJSON implements json.Unmarshaler. A refusal names the position of a
// condition and never repeats its key or value.
func (f *metadataFilter) UnmarshalJSON(data []byte) error {
	if !bytes.HasPrefix(data, []byte("[")) && !bytes.Equal(data, []byte("null")) {
		return fieldError{"filter_metadata must be an array"}
	}
	conditions := jsonElements(data, domain.MaxMetadataConditions)
	if len(conditions) == 0 || len(conditions) > domain.MaxMetadataConditions {
		return fieldError{fmt.Sprintf("filter_metadata must have 1 to %d conditions; leave it out for no filter", domain.MaxMetadataConditions)}
	}
	decoded := make(metadataFilter, len(conditions))
	for i, raw := range conditions {
		condition, refusal := decodeMetadataCondition(raw)
		if refusal != "" {
			return fieldError{fmt.Sprintf("filter_metadata[%d]%s", i, refusal)}
		}
		decoded[i] = condition
	}
	*f = decoded
	return nil
}

// jsonElements splits a JSON array and stops after one element more than limit.
// Any other value has no elements.
func jsonElements(data []byte, limit int) (elements []jsontext.Value) {
	decoder := jsontext.NewDecoder(bytes.NewReader(data), json.DefaultOptionsV1())
	if token, err := decoder.ReadToken(); err != nil || token.Kind() != '[' {
		return nil
	}
	for len(elements) <= limit && decoder.PeekKind() != ']' {
		element, err := decoder.ReadValue()
		if err != nil {
			return nil
		}
		elements = append(elements, element.Clone())
	}
	return elements
}

// decodeMetadataCondition returns the refusal as the text that follows the
// position of the condition.
func decodeMetadataCondition(raw jsontext.Value) (condition domain.MetadataCondition, refusal string) {
	fields := make(map[string]jsontext.Value, 3)
	err := walkJSONObject(bytes.NewReader(raw), func(bool) {}, func(decoder *jsontext.Decoder, name, _ string) error {
		if name != "key" && name != "op" && name != "value" {
			return fmt.Errorf("json: unknown field %q", name)
		}
		value, readErr := decoder.ReadValue()
		fields[name] = value.Clone()
		return readErr
	})
	key, op, value := fields["key"], fields["op"], fields["value"]
	if err != nil || key == nil || op == nil || value == nil {
		return condition, " must have exactly key, op and value"
	}
	if key.Kind() != '"' || json.Unmarshal(key, &condition.Key) != nil || condition.Key == "" ||
		len(condition.Key) > domain.MaxMetadataKeyBytes || strings.ContainsRune(condition.Key, 0) {
		return condition, fmt.Sprintf(".key must be a string of 1 to %d bytes without NUL characters", domain.MaxMetadataKeyBytes)
	}
	// A value of another type leaves the operator empty.
	_ = json.Unmarshal(op, &condition.Op)
	switch condition.Op {
	case domain.MetadataEqual, domain.MetadataAtLeast, domain.MetadataAtMost:
		condition.Value, refusal = decodeMetadataScalar(value, condition.Op)
	case domain.MetadataIn:
		elements := jsonElements(value, domain.MaxMetadataValues)
		if len(elements) == 0 || len(elements) > domain.MaxMetadataValues {
			return condition, metadataValueRefusal(condition.Op)
		}
		values := make([]any, len(elements))
		for i, element := range elements {
			if values[i], refusal = decodeMetadataScalar(element, condition.Op); refusal != "" {
				return condition, refusal
			}
		}
		condition.Value = values
	default:
		return condition, ".op must be eq, in, gte or lte"
	}
	return condition, refusal
}

func metadataValueRefusal(op domain.MetadataOperator) string {
	switch op {
	case domain.MetadataIn:
		return fmt.Sprintf(".value must be a list of 1 to %d strings of at most %d bytes, numbers or booleans", domain.MaxMetadataValues, domain.MaxMetadataTextBytes)
	case domain.MetadataEqual:
		return fmt.Sprintf(".value must be a string of at most %d bytes, a number or a boolean", domain.MaxMetadataTextBytes)
	default:
		return fmt.Sprintf(".value must be a string of at most %d bytes or a number", domain.MaxMetadataTextBytes)
	}
}

// decodeMetadataScalar accepts what stored metadata can hold, so that a value
// either can match or is refused.
func decodeMetadataScalar(raw jsontext.Value, op domain.MetadataOperator) (value any, refusal string) {
	kind := raw.Kind()
	ordered := op == domain.MetadataAtLeast || op == domain.MetadataAtMost
	if kind != '"' && kind != '0' && (ordered || kind != 't' && kind != 'f') || unmarshalKeepingNumbers(raw, &value) != nil {
		return nil, metadataValueRefusal(op)
	}
	switch v := value.(type) {
	case string:
		if len(v) > domain.MaxMetadataTextBytes {
			return nil, metadataValueRefusal(op)
		}
		if strings.ContainsRune(v, 0) {
			return nil, ".value must be without NUL characters"
		}
	case json.Number:
		length, scale, ok := storedNumberSize(string(v))
		if !ok || scale > maxNumberScale || length > maxMetadataBytes {
			return nil, fmt.Sprintf(".value must be a number with an exponent from -%d to %[1]d and at most %d digits after the decimal point", maxNumberExponent, maxNumberScale)
		}
	}
	return value, ""
}

// refuseMetadataFilter answers a query whose conditions this server does not
// apply, and reports whether it did. With grants, answers to well-chosen
// conditions would reveal metadata that the document routes withhold.
func refuseMetadataFilter(ctx context.Context, w http.ResponseWriter, grants bool, subject *middleware.VerifiedSubject, audit domain.SecurityAuditRecorder, ret *retriever.Retriever, pool *pgstore.Pool) bool {
	switch {
	case grants:
		recordSecurityAuditBestEffort(ctx, audit, subject, nil, "query", "deny", "metadata_unsupported", "", "")
		writeJSONError(ctx, w, http.StatusBadRequest, "validation", filterGrantsMessage)
	case pool == nil || !ret.SupportsDocumentFilter():
		writeJSONError(ctx, w, http.StatusServiceUnavailable, "unavailable", "metadata filters are unavailable")
	default:
		return false
	}
	return true
}

// errMetadataMatchesTooMany reports conditions that match more documents than a
// store without the metadata can be asked for.
var errMetadataMatchesTooMany = errors.New("metadata conditions match more documents than a query can list")

// failMetadataMatch answers a query that ended before anything was embedded. Too
// many matches are a refusal of the request, as a scope is that is too large.
func failMetadataMatch(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errMetadataMatchesTooMany) {
		writeJSONError(r.Context(), w, http.StatusUnprocessableEntity, "scope_too_large", "filter_metadata matches more documents than one query can search; add a condition or a collection")
		return
	}
	writeQueryError(w, r, err)
}

// metadataMatch is what the stored metadata says about a query before anything
// is embedded.
type metadataMatch struct {
	// found reports whether a document in scope satisfies the conditions. It is
	// nil without conditions.
	found *bool
	// search holds the conditions that the vector store applies itself.
	search []domain.MetadataCondition
}

// matchMetadata looks for documents in the scope of the request that satisfy its
// conditions. If there are none, the scope becomes empty, so that nothing is
// embedded or searched. For a store that does not have the metadata, the
// matching documents, at most listed, replace the allowlist of the request.
func (req *QueryRequest) matchMetadata(ctx context.Context, pool *pgstore.Pool, ret *retriever.Retriever, listed int) (metadataMatch, error) {
	if len(req.FilterMetadata) == 0 {
		return metadataMatch{}, nil
	}
	match, limit := metadataMatch{search: req.FilterMetadata}, 1
	if !ret.SupportsMetadataFilter() {
		match.search, limit = nil, listed+1
	}
	ids, err := pgstore.MatchingDocuments(ctx, pool, domain.VectorFilter{
		DocType: req.FilterDocType, Collection: req.Collection, DocumentIDs: req.AllowedDocumentIDs, Metadata: req.FilterMetadata,
	}, limit)
	if err != nil {
		return metadataMatch{}, err
	}
	found := len(ids) != 0
	match.found = &found
	switch {
	case !found:
		req.AllowedDocumentIDs = []string{}
	case match.search == nil && len(ids) > listed:
		return metadataMatch{}, errMetadataMatchesTooMany
	case match.search == nil:
		slices.Sort(ids)
		req.AllowedDocumentIDs = ids
	}
	return match, nil
}
