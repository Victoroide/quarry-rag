package outage

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"syscall"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func answered(code int, cause error) error {
	return &smithy.OperationError{ServiceID: "S3", OperationName: "GetObject", Err: &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: code}}, Err: cause}}
}

func TestAway(t *testing.T) {
	refused := &url.Error{Op: "Post", URL: "http://host", Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}}
	for _, tt := range []struct {
		name string
		err  error
		want bool
	}{
		{"no error", nil, false},
		{"refused connection", refused, true},
		{"lost connection", &url.Error{Op: "Post", Err: io.ErrUnexpectedEOF}, true},
		{"reset connection", &net.OpError{Op: "read", Err: syscall.ECONNRESET}, true},
		{"no route", &net.OpError{Op: "dial", Err: syscall.EHOSTUNREACH}, true},
		{"unknown name", &net.DNSError{Err: "no such host", Name: "host", IsNotFound: true}, true},
		{"metadata database", fmt.Errorf("claim: %w", domain.ErrStoreUnreachable), true},
		{"AWS without an answer", answered(0, refused), true},
		{"AWS 502", answered(502, errors.New("x")), true},
		{"AWS 503", answered(503, &smithy.GenericAPIError{Code: "ServiceUnavailableException"}), true},
		{"AWS 504", answered(504, errors.New("x")), true},
		{"vector store away", fmt.Errorf("upsert: %w", status.Error(codes.Unavailable, "x")), true},
		{"vector store without an answer", status.Error(codes.DeadlineExceeded, "x"), true},

		{"AWS 429", answered(429, &smithy.GenericAPIError{Code: "ThrottlingException"}), false},
		{"AWS 400", answered(400, &smithy.GenericAPIError{Code: "ValidationException"}), false},
		{"AWS 403", answered(403, errors.New("x")), false},
		{"AWS 500", answered(500, errors.New("x")), false},
		{"AWS credentials", domain.CredentialsUnavailable(refused), false},
		{"vector store key", status.Error(codes.Unauthenticated, "x"), false},
		{"vector store input", status.Error(codes.InvalidArgument, "x"), false},
		{"vector store rate limit", status.Error(codes.ResourceExhausted, "x"), false},
		{"rate limit", domain.UpstreamThrottled(time.Minute), false},
		{"untrusted certificate", &url.Error{Op: "Post", Err: x509.UnknownAuthorityError{}}, false},
		{"end of the caller's time", fmt.Errorf("embed: %w", context.DeadlineExceeded), false},
		{"canceled", context.Canceled, false},
		{"another error", errors.New("no chunks"), false},
	} {
		t.Run(tt.name, func(t *testing.T) { require.Equal(t, tt.want, Away(tt.err)) })
	}
}

func TestAwayOnATimeoutOfTheConnection(t *testing.T) {
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	_, err := (&net.Dialer{}).DialContext(ctx, "tcp", "127.0.0.1:1")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.True(t, Away(err), "a connection that was not made in time")
}

func TestMarksKeepTheText(t *testing.T) {
	hidden := errors.New("openai: HTTP request failed: connection refused")
	kept := Keep(hidden, &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED})
	require.True(t, Away(fmt.Errorf("embed_stage: %w", kept)))
	require.ErrorIs(t, kept, hidden)
	require.EqualError(t, kept, hidden.Error())
	require.False(t, Away(Keep(hidden, x509.UnknownAuthorityError{})))
	require.NoError(t, Keep(nil, io.EOF))
	for code, want := range map[int]bool{400: false, 401: false, 404: false, 408: false, 413: false, 429: false, 500: false, 502: true, 503: true, 504: true} {
		require.Equal(t, want, Away(KeepStatus(hidden, code)), code)
	}
	require.NoError(t, KeepStatus(nil, 503))
}

func TestUnanswered(t *testing.T) {
	require.True(t, Away(Unanswered(t.Context(), context.DeadlineExceeded)))
	require.False(t, Away(Unanswered(t.Context(), errors.New("x"))))
	require.False(t, Away(Unanswered(t.Context(), context.Canceled)))
	ended, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	<-ended.Done()
	require.False(t, Away(Unanswered(ended, context.DeadlineExceeded)), "the time of the caller ended")
}
