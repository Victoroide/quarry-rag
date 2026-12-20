package llm

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// rejectedStatus reports whether an HTTP status says that the provider refused
// the request itself: a client error, except the ones that a later identical
// request can pass (408, 409 and 429) and a failure inside the model (424).
func rejectedStatus(code int) bool {
	if code < http.StatusBadRequest || code >= http.StatusInternalServerError {
		return false
	}
	switch code {
	case http.StatusRequestTimeout, http.StatusConflict, http.StatusFailedDependency, http.StatusTooManyRequests:
		return false
	}
	return true
}

// markRejected wraps err so that it matches domain.ErrModelRejected and still
// reaches the provider error.
func markRejected(err error) error {
	return fmt.Errorf("%w: %w", domain.ErrModelRejected, err)
}

// bedrockError marks err with domain.ErrModelRejected when Bedrock refused the
// request itself. A response stream carries a validation error as an event,
// without an HTTP status. Throttling, quota and aborted-request errors can come
// with status 400 and are not rejections.
func bedrockError(err error) error {
	if err == nil {
		return nil
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "ValidationException":
			return markRejected(err)
		case "Throttling", "ThrottlingException", "TooManyRequestsException", "ServiceQuotaExceededException", "RequestAbortedException":
			return err
		}
	}
	var response *smithyhttp.ResponseError
	if errors.As(err, &response) && rejectedStatus(response.HTTPStatusCode()) {
		return markRejected(err)
	}
	return err
}
