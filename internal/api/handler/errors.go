package handler

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var errQueryOverloaded = errors.New("query admission queue timed out")

func acquireQuerySlot(ctx context.Context, slots chan struct{}, timeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case slots <- struct{}{}:
		return nil
	default:
	}
	if timeout <= 0 {
		return errQueryOverloaded
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return errQueryOverloaded
	}
}

// writeReadTimeout answers a request whose body did not arrive within the read
// timeout of the server. The body may be sound, so the answer is not a refusal of
// it: the caller can send it again, and the operator can raise the limit.
func writeReadTimeout(ctx context.Context, w http.ResponseWriter) {
	writeJSONError(ctx, w, http.StatusRequestTimeout, "timeout", "request body not received within HTTP_READ_TIMEOUT; send it faster or ask the operator to raise HTTP_READ_TIMEOUT")
}

func writeQueryError(w http.ResponseWriter, r *http.Request, err error) {
	code, retry, body := queryErrorResponse(err)
	noteQueryFailure(r, code, body.Error, nil)
	logQueryFailure(r.Context(), code, body, err)
	if code == 0 {
		return
	}
	if retry != "" {
		w.Header().Set("Retry-After", retry)
	}
	writeJSONError(r.Context(), w, code, body.Error, body.Message)
}

// callerLeft reports whether err ended a request because its caller went away: a
// cancellation, while the context of the request was canceled and its cause is
// the cancellation itself. A cancellation without that, such as one that a stop
// of the service causes with a cause of its own, or one inside the service while
// the request is alive, is not a caller that left.
func callerLeft(ctx context.Context, err error) bool {
	return errors.Is(err, context.Canceled) && errors.Is(context.Cause(ctx), context.Canceled)
}

// answerLost reports whether writing the answer failed because the caller went
// away: net/http cancels the request context when a write fails. A write that
// ran into the time limit of the server, or into its stop, is not a caller that left.
func answerLost(ctx context.Context, writeErr error) bool {
	return writeErr != nil && errors.Is(context.Cause(ctx), context.Canceled) &&
		!errors.Is(writeErr, os.ErrDeadlineExceeded) && !errors.Is(writeErr, net.ErrClosed)
}

// failureLevel returns the log level of a failed read of the stores: a caller
// that left is not a failure of the service.
func failureLevel(ctx context.Context, err error) slog.Level {
	if callerLeft(ctx, err) {
		return slog.LevelInfo
	}
	return slog.LevelError
}

// logQueryFailure logs a failed query. A caller that left has no answer to
// receive and is not a failure of the service, so its line is not an error.
func logQueryFailure(ctx context.Context, code int, body APIError, err error) {
	if code == 0 && callerLeft(ctx, err) {
		logQueryLeft(ctx, err)
		return
	}
	slog.Log(ctx, queryErrorLevel(code, err), "query processing failed", "api_error", body.Error, "error", tracing.ErrorForTelemetry(ctx, err))
}

func logQueryLeft(ctx context.Context, err error) {
	slog.InfoContext(ctx, "query canceled by the caller", "error", tracing.ErrorForTelemetry(ctx, err))
}

// queryErrorLevel returns the log level of a failed query with this status and
// cause. A refusal of the request is the caller's mistake, and documents
// that change during a query are the caller's to send again; neither is a
// failure of the service.
func queryErrorLevel(code int, err error) slog.Level {
	if code >= http.StatusBadRequest && code < http.StatusInternalServerError || code == http.StatusServiceUnavailable && errors.Is(err, pipeline.ErrEvidenceScopeChanged) {
		return slog.LevelInfo
	}
	return slog.LevelError
}

func queryErrorResponse(err error) (code int, retry string, body APIError) {
	switch {
	case errors.Is(err, pipeline.ErrCredentialExpired):
		return http.StatusUnauthorized, "", APIError{Error: "unauthorized", Message: "invalid or missing credentials"}
	case errors.Is(err, pipeline.ErrReadAuthorityChanged), errors.Is(err, domain.ErrReadDenied):
		return http.StatusForbidden, "", APIError{Error: "forbidden", Message: "access denied"}
	case errors.Is(err, domain.ErrDocumentSetNotFound):
		return http.StatusNotFound, "", APIError{Error: "not_found", Message: documentSetNotFoundMessage}
	case errors.Is(err, pipeline.ErrAuthorizationUnavailable), errors.Is(err, domain.ErrGrantScopeUnsupported):
		return http.StatusServiceUnavailable, "", APIError{Error: "unavailable", Message: "authorization unavailable"}
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout, "", APIError{Error: "timeout", Message: "query processing timed out"}
	case errors.Is(err, context.Canceled):
		return 0, "", APIError{}
	case errors.Is(err, errQueryOverloaded):
		return http.StatusServiceUnavailable, "1", APIError{Error: "overloaded", Message: "too many concurrent queries"}
	case errors.Is(err, pipeline.ErrEvidenceScopeChanged):
		return http.StatusServiceUnavailable, "1", APIError{Error: "evidence_changed", Message: "documents changed during the query"}
	case errors.Is(err, embeddinginput.ErrInputLimit):
		return http.StatusBadRequest, "", APIError{Error: "embedding_input_too_long", Message: "query exceeds the embedding input profile limit"}
	case errors.Is(err, domain.ErrEmbeddingModelLimit):
		return http.StatusBadGateway, "", APIError{Error: "embedding_model_limit", Message: "embedding model rejected the input length"}
	case errors.Is(err, domain.ErrCredentialsUnavailable):
		// The SDK has retried the credential service, and no request reached the provider.
		return http.StatusInternalServerError, "", APIError{Error: "pipeline", Message: "query processing failed"}
	case isUpstreamThrottled(err):
		return http.StatusServiceUnavailable, throttledRetryAfter(err), APIError{Error: "upstream_throttled", Message: "upstream service is busy"}
	case isUpstreamTimeout(err):
		return http.StatusGatewayTimeout, "", APIError{Error: "timeout", Message: "query processing timed out"}
	case errors.Is(err, domain.ErrEmbeddingRejected):
		return http.StatusBadGateway, "", APIError{Error: "model_rejected", Message: "model provider rejected the embedding request"}
	case errors.Is(err, domain.ErrModelRejected):
		return http.StatusBadGateway, "", APIError{Error: "model_rejected", Message: "model provider rejected the synthesis request"}
	case errors.Is(err, pipeline.ErrSynthesisInputTooLarge):
		return http.StatusRequestEntityTooLarge, "", APIError{Error: "input_too_large", Message: "synthesis input exceeds model context budget"}
	case errors.Is(err, pipeline.ErrSynthesisCountFailed):
		return http.StatusBadGateway, "", APIError{Error: "synthesis", Message: "synthesis input counting failed"}
	case errors.Is(err, pipeline.ErrSynthesisEmpty):
		return http.StatusBadGateway, "", APIError{Error: "synthesis", Message: "answer synthesis returned no text"}
	case errors.Is(err, domain.ErrModelFailed):
		return http.StatusBadGateway, "", APIError{Error: "model_failed", Message: "request to the model provider failed"}
	default:
		return http.StatusInternalServerError, "", APIError{Error: "pipeline", Message: "query processing failed"}
	}
}

// throttledRetryAfter returns the wait the provider asked for in whole seconds, rounded
// up, between two seconds and two minutes. Without one it is two seconds.
func throttledRetryAfter(err error) string {
	wait := min(max(domain.ThrottledWait(err), 2*time.Second), 2*time.Minute)
	return strconv.Itoa(int((wait + time.Second - 1) / time.Second))
}

// isUpstreamThrottled reports whether a provider is at capacity, over a quota or
// not ready yet.
func isUpstreamThrottled(err error) bool {
	return errors.Is(err, domain.ErrUpstreamThrottled) || llm.BedrockThrottled(err) || status.Code(err) == codes.ResourceExhausted
}

// isUpstreamTimeout reports whether a provider answered that the request took too long.
func isUpstreamTimeout(err error) bool {
	if errors.Is(err, domain.ErrUpstreamTimeout) {
		return true
	}
	code := awsStatus(err)
	return code == http.StatusRequestTimeout || code == http.StatusGatewayTimeout
}

// awsStatus returns the HTTP status of a failed AWS request, or 0 without an answer.
func awsStatus(err error) int {
	var response *smithyhttp.ResponseError
	if errors.As(err, &response) {
		return response.HTTPStatusCode()
	}
	return 0
}
