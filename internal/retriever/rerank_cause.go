package retriever

import (
	"context"
	"errors"
	"net/http"

	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// The causes of a reranking that fell back to the vector order. The set is fixed,
// so that it can label a metric and appear in a log line whatever the provider sent.
const (
	// RerankCauseStatus is a refusal or failure that the server reported, as an HTTP
	// status or an error of the AWS service.
	RerankCauseStatus = "status"
	// RerankCauseInvalidResponse is an answer that cannot be read as scores.
	RerankCauseInvalidResponse = "invalid_response"
	// RerankCauseIncomplete is an answer that scores fewer candidates than were sent.
	RerankCauseIncomplete = "incomplete"
	// RerankCauseTimeout is a request that ended at its time limit.
	RerankCauseTimeout = "timeout"
	// RerankCauseNetwork is a request that got no complete answer.
	RerankCauseNetwork = "network"
	// RerankCauseOther is a failure that none of the others describes.
	RerankCauseOther = "other"
)

// RerankCauses lists every value that RerankCause returns.
func RerankCauses() []string {
	return []string{RerankCauseStatus, RerankCauseInvalidResponse, RerankCauseIncomplete, RerankCauseTimeout, RerankCauseNetwork, RerankCauseOther}
}

// RerankCause names why a reranking failed, from the type of err and never from
// its text.
func RerankCause(err error) string {
	var invalid invalidRerank
	var statusErr *llm.RerankStatusError
	var apiErr smithy.APIError
	var response *smithyhttp.ResponseError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return RerankCauseTimeout
	case errors.Is(err, errRerankIncomplete):
		return RerankCauseIncomplete
	case errors.As(err, &invalid), errors.Is(err, llm.ErrDamagedResponse):
		return RerankCauseInvalidResponse
	case errors.As(err, &statusErr):
		return RerankCauseStatus
	case errors.Is(err, llm.ErrConnectionFailed):
		return RerankCauseNetwork
	case errors.As(err, &response) && response.HTTPStatusCode() == 0:
		// The SDK reports a connection that brought no answer as a status of 0.
		return RerankCauseNetwork
	case response != nil && response.HTTPStatusCode() < http.StatusMultipleChoices:
		// The SDK reports an answer that it cannot decode with the status it had.
		return RerankCauseInvalidResponse
	case errors.As(err, &apiErr), response != nil:
		return RerankCauseStatus
	}
	return RerankCauseOther
}
