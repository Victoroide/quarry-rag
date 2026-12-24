package mcptools

import (
	"reflect"
	"testing"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/stretchr/testify/require"
)

// A field that is lost on the way to the service would drop a restriction.
func TestQueryToolPassesEveryArgument(t *testing.T) {
	input := queryInput{
		Query: "q", Mode: "global", AnswerMode: client.AnswerModeEvidence, FilterDocType: "report", MaxChunks: 3,
		IncludeCitations: true, PreserveCode: true, IncludeFileName: true, AllowedDocumentIDs: []string{},
		Collection: "a", FilterMetadata: []client.MetadataCondition{{Key: "k", Op: "eq", Value: 1}}, DocumentSetID: "set",
	}
	arguments, request := reflect.ValueOf(input), reflect.ValueOf(input.request())
	for field := range arguments.Type().Fields() {
		value := arguments.FieldByIndex(field.Index)
		require.False(t, value.IsZero(), "%s has no value in this test", field.Name)
		require.Equal(t, value.Interface(), request.FieldByName(field.Name).Interface(), field.Name)
	}
	for field := range request.Type().Fields() {
		_, offered := arguments.Type().FieldByName(field.Name)
		require.Equal(t, field.Name != "History", offered, field.Name)
	}
}
