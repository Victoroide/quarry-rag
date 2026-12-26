package llm

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// markRejected wraps err so that it matches domain.ErrModelRejected and still
// reaches the provider error.
func markRejected(err error) error {
	return fmt.Errorf("%w: %w", domain.ErrModelRejected, err)
}

// bedrockRejection is markRejected for an error of Bedrock, and marks a refusal for
// the length of the prompt with domain.ErrPromptTooLong as well.
func bedrockRejection(err error) error {
	if bedrockPromptTooLong(err) {
		return domain.PromptTooLong(markRejected(err))
	}
	return markRejected(err)
}

// bedrockError marks err with domain.ErrUpstreamThrottled when Bedrock is at
// capacity, with domain.ErrModelRejected when Bedrock refused the request itself,
// and with domain.ErrModelFailed when the request was sent and failed in another
// way. Missing credentials stop the request before it is sent.
func bedrockError(err error) error {
	switch {
	case errors.Is(err, domain.ErrCredentialsUnavailable):
		return err
	case BedrockThrottled(err):
		return domain.ModelThrottled(err)
	case BedrockRejected(err):
		return bedrockRejection(err)
	case BedrockFailed(err):
		return domain.ModelFailed(err)
	}
	return err
}

// BedrockCallError is the error of a failed Bedrock call with its class, so that a
// caller outside this package counts it as throttled, rejected or failed alike.
func BedrockCallError(err error) error { return bedrockError(err) }

// BedrockFailed reports whether a request was sent and failed. The SDK reports a
// connection that brought no answer, and a send that the evidence check blocked,
// as a response with status 0. The answer of a credential service is not
// Bedrock's.
func BedrockFailed(err error) bool {
	var response *smithyhttp.ResponseError
	return errors.As(err, &response) && !errors.Is(err, domain.ErrEvidenceCheck) && !errors.Is(err, domain.ErrCredentialsUnavailable)
}

// BedrockThrottled reports whether Bedrock is at capacity, over a quota or not
// ready yet, so that a later identical request can pass. A response stream reports
// this as an event without a status, and an exhausted quota can come with status
// 400, so the error code decides as well. The answer of a credential service is not
// Bedrock's.
func BedrockThrottled(err error) bool {
	if errors.Is(err, domain.ErrCredentialsUnavailable) {
		return false
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "Throttling", "ThrottlingException", "ServiceQuotaExceededException", "TooManyRequestsException", "ModelNotReadyException", "ServiceUnavailableException":
			return true
		}
	}
	var response *smithyhttp.ResponseError
	if !errors.As(err, &response) {
		return false
	}
	code := response.HTTPStatusCode()
	return code == http.StatusTooManyRequests || code == http.StatusServiceUnavailable
}

// BedrockRejected reports whether Bedrock refused the request itself. A response
// stream carries a validation error as an event, without an HTTP status.
// Throttling, quota and aborted-request errors can come with status 400 and are
// not rejections. The answer of a credential service is not Bedrock's.
func BedrockRejected(err error) bool {
	if errors.Is(err, domain.ErrCredentialsUnavailable) {
		return false
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "ValidationException":
			return true
		case "Throttling", "ThrottlingException", "TooManyRequestsException", "ServiceQuotaExceededException", "RequestAbortedException":
			return false
		}
	}
	var response *smithyhttp.ResponseError
	return errors.As(err, &response) && domain.StatusRejected(response.HTTPStatusCode())
}
