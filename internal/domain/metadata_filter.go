package domain

// Limits of the conditions on document metadata that one query can carry.
const (
	MaxMetadataConditions = 8
	MaxMetadataValues     = 20
	MaxMetadataKeyBytes   = 256
	// MaxMetadataTextBytes has room for the longest stored file name.
	MaxMetadataTextBytes = 1024
)

// MetadataOperator names the comparison of a metadata condition.
type MetadataOperator string

// Supported comparisons with a stored metadata field.
const (
	MetadataEqual   MetadataOperator = "eq"
	MetadataIn      MetadataOperator = "in"
	MetadataAtLeast MetadataOperator = "gte"
	MetadataAtMost  MetadataOperator = "lte"
)

// MetadataCondition compares the top-level metadata field Key of a document
// with Value: a string, a bool or a json.Number, and for MetadataIn a []any of
// them. Types never convert, a field that holds a list matches when one of its
// values does, and a missing field never matches. A condition narrows a search.
// It is not access control.
type MetadataCondition struct {
	Key   string           `json:"key"`
	Op    MetadataOperator `json:"op"`
	Value any              `json:"value"`
}
