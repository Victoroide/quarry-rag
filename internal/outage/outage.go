// Package outage tells whether a request failed because its server is away, and not because of the
// request itself.
package outage

import (
	"context"
	"errors"
	"net"
	"net/http"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// errAway is the mark of a client whose error no longer shows the cause.
var errAway = errors.New("server is away")

type away struct{ error }

func (e away) Unwrap() []error { return []error{errAway, e.error} }

// Away reports whether err says that a server could not be reached or is not available: a refused or
// lost connection, a name that does not resolve, a timeout of the network, no answer within the time
// limit of one request, or the answer 502, 503 or 504. The same request can pass later without any change.
//
// A refused key, model or input, a rate limit, an untrusted certificate and missing AWS credentials are
// not an outage. Neither is the end of the caller's own time limit: that error has no mark, so the
// caller must look at its context first.
func Away(err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, errAway), errors.Is(err, domain.ErrStoreUnreachable):
		return true
	case errors.Is(err, domain.ErrCredentialsUnavailable):
		// Without any credentials the AWS SDK also ends with a network error, that of its last source.
		return false
	}
	var response interface{ HTTPStatusCode() int }
	if errors.As(err, &response) && response.HTTPStatusCode() != 0 {
		return statusAway(response.HTTPStatusCode())
	}
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded:
		return true
	}
	switch domain.ClassifyNetError(err) {
	case domain.NetCauseNone, domain.NetCauseTLS:
		return false
	case domain.NetCauseTimeout:
		// The end of a context looks like a network timeout. Only a connection has an operation.
		var operation *net.OpError
		return errors.As(err, &operation) || !errors.Is(err, context.DeadlineExceeded)
	}
	return true
}

// statusAway reports whether an HTTP status says that a server, or the one behind a gateway, is not available.
func statusAway(code int) bool {
	switch code {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// Keep returns err so that Away still finds what cause says. A client uses it when its own error hides
// the cause, because that names a host or an address. The text of err does not change.
func Keep(err, cause error) error {
	if err == nil || !Away(cause) {
		return err
	}
	return away{err}
}

// KeepStatus is Keep for the HTTP status of an answer.
func KeepStatus(err error, code int) error {
	if err == nil || !statusAway(code) {
		return err
	}
	return away{err}
}

// Unanswered marks err when it is the end of the time limit of one request. caller is the context
// without that limit. While it is still valid, the server did not answer in time, which is what a
// gateway in front of it reports as 504.
func Unanswered(caller context.Context, err error) error {
	if caller.Err() != nil || !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return away{err}
}
