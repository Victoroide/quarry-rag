package retriever

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/require"
)

func TestRerankCause(t *testing.T) {
	response := func(status int) error {
		return &smithyhttp.ResponseError{Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}}, Err: errors.New("private")}
	}
	for _, tc := range []struct {
		name  string
		err   error
		cause string
	}{
		{"deadline", fmt.Errorf("rerank: request: %w", context.DeadlineExceeded), RerankCauseTimeout},
		{"incomplete", errRerankIncomplete, RerankCauseIncomplete},
		{"invalid result", invalidRerank("rerank: invalid result index or score"), RerankCauseInvalidResponse},
		{"damaged answer", fmt.Errorf("rerank: request: %w", llm.ErrDamagedResponse), RerankCauseInvalidResponse},
		{"no answer", fmt.Errorf("rerank: request: %w", llm.ErrConnectionFailed), RerankCauseNetwork},
		{"AWS error with a status", response(http.StatusTooManyRequests), RerankCauseStatus},
		{"AWS answer that cannot be decoded", response(http.StatusOK), RerankCauseInvalidResponse},
		{"AWS error without an answer", response(0), RerankCauseNetwork},
		{"AWS error code", &smithy.GenericAPIError{Code: "ThrottlingException", Message: "private"}, RerankCauseStatus},
		{"unknown", errors.New("private text"), RerankCauseOther},
		{"nothing", nil, RerankCauseOther},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.cause, RerankCause(tc.err))
			require.Contains(t, RerankCauses(), RerankCause(tc.err))
		})
	}
}

// The guide lists each cause of the fallback counter, and only those.
func TestGuideListsTheRerankCauses(t *testing.T) {
	guide, err := os.ReadFile("../../docs/configuration.md")
	require.NoError(t, err)
	entry := regexp.MustCompile("(?m)^- `quarry_rerank_total\\{result,cause\\}` .*$").FindString(string(guide))
	require.NotEmpty(t, entry)
	for _, cause := range RerankCauses() {
		require.Contains(t, entry, "`"+cause+"`")
	}
	require.Len(t, slices.Compact(slices.Sorted(slices.Values(RerankCauses()))), len(RerankCauses()))
}
