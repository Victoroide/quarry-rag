package postgres

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"syscall"

	"github.com/jackc/pgx/v5/pgconn"
)

// ErrConnect reports a PostgreSQL connection or ping that failed. Its text
// names the failure classes and SQLSTATE codes, never a host, port, user,
// database or password.
var ErrConnect = errors.New("postgres: connection failed")

// maxConnectBranches bounds how many nodes of a driver error chain are
// examined. A chain past the bound adds one generic class.
const maxConnectBranches = 64

// Failure classes. The error text is built only from these strings, the
// operation label chosen by the caller and validated SQLSTATE codes.
const (
	classCanceled      = "canceled"
	classTimedOut      = "timed out"
	classServerError   = "server error"
	classTLS           = "TLS failure"
	classAuth          = "authentication failed"
	classTargetSession = "server rejected by target_session_attrs"
	classProtocol      = "protocol failure"
	classDNS           = "host name lookup failed"
	classRefused       = "connection refused"
	classClosed        = "connection closed by the server"
	classNetwork       = "network error"
	classFailed        = "connection failed"
)

// connectStages lists the stage labels that pgx v5.13.0 puts before the cause
// of a failed dial attempt and that no error type identifies. A label matches
// only as the whole text before the first ": ", so no part of the error text
// reaches the output.
var connectStages = []struct{ stage, class string }{
	{"tls error", classTLS},
	{"failed SASL auth", classAuth},
	{"failed GSS auth", classAuth},
	{"failed to write password message", classAuth},
	{"require_auth check failed", classAuth},
	{"channel binding check failed", classAuth},
	{"sslcertmode check failed", classAuth},
	{"ValidateConnect failed", classTargetSession},
	{"server protocol version too low", classProtocol},
	{"received unexpected message", classProtocol},
	{"protocol error", classProtocol},
}

// connectError is a connection failure that holds no driver text. Its causes
// are context errors and copies of server errors without their messages.
type connectError struct {
	step    string
	classes []string
	causes  []error
	retry   bool
}

func (e *connectError) Error() string {
	return "postgres: " + e.step + ": " + strings.Join(e.classes, "; ")
}

func (e *connectError) Is(target error) bool { return target == ErrConnect }

func (e *connectError) Unwrap() []error { return e.causes }

// redactedFailure is implemented by the errors that connectFailure returns.
type redactedFailure interface{ redacted() *connectError }

func (e *connectError) redacted() *connectError { return e }

// SafeToRetry reports what the driver reported for the original error, so that
// callers of pgconn.SafeToRetry decide as they would on the unredacted error.
func (e *connectError) SafeToRetry() bool { return e.retry }

// connectFailure replaces a driver connection error with a value-free one that
// names what failed during the operation labeled step. The driver error is not
// kept: its text names the user, database, host and address, and its
// configuration holds the password. Context cancellation and deadlines stay
// matchable with errors.Is, and each server SQLSTATE stays reachable through
// errors.As with a *pgconn.PgError that holds no message. A refusal that a
// connect hook reported keeps its own value-free text, with the context error
// joined when ctx has ended.
func connectFailure(ctx context.Context, step string, err error) error {
	if err == nil {
		return nil
	}
	if refusal := connectRefusal(err); refusal != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return errors.Join(refusal, ctxErr)
		}
		return refusal
	}
	walk := connectWalk{budget: maxConnectBranches}
	walk.collect(err)

	failure := &connectError{step: step, retry: pgconn.SafeToRetry(err)}
	seen := make(map[string]struct{})
	add := func(class string) {
		if _, ok := seen[class]; !ok {
			seen[class] = struct{}{}
			failure.classes = append(failure.classes, class)
		}
	}
	var canceled, expired bool
	var codes []string
	for _, branch := range walk.branches {
		if prior, ok := branch.(redactedFailure); ok {
			// An error this function already produced keeps its classes, so
			// that a pooled failure reported again under another step reads
			// the same.
			earlier := prior.redacted()
			for _, class := range earlier.classes {
				add(class)
			}
			for _, cause := range earlier.causes {
				var server *pgconn.PgError
				if errors.As(cause, &server) {
					if !slices.Contains(codes, server.Code) {
						codes = append(codes, server.Code)
						failure.causes = append(failure.causes, server)
					}
					continue
				}
				canceled = canceled || errors.Is(cause, context.Canceled)
				expired = expired || errors.Is(cause, context.DeadlineExceeded)
			}
			continue
		}
		class, server := classifyConnectBranch(branch)
		add(class)
		canceled = canceled || errors.Is(branch, context.Canceled)
		expired = expired || errors.Is(branch, context.DeadlineExceeded)
		if server != nil && !slices.Contains(codes, server.Code) {
			codes = append(codes, server.Code)
			// Server messages for 28P01 and 3D000 name the user and the
			// database, so only the severity and the code are kept.
			failure.causes = append(failure.causes, &pgconn.PgError{
				Severity: server.Severity, SeverityUnlocalized: server.SeverityUnlocalized, Code: server.Code,
			})
		}
	}
	if walk.overflow {
		add(classFailed)
	}
	switch ctxErr := ctx.Err(); {
	case errors.Is(ctxErr, context.Canceled) && !canceled:
		add(classCanceled)
		canceled = true
	case errors.Is(ctxErr, context.DeadlineExceeded) && !expired:
		add(classTimedOut)
		expired = true
	}
	if len(failure.classes) == 0 {
		add(classFailed)
	}
	// Context causes come first so that errors.Is finds them before any server error.
	var causes []error
	if canceled {
		causes = append(causes, context.Canceled)
	}
	if expired {
		causes = append(causes, context.DeadlineExceeded)
	}
	failure.causes = append(causes, failure.causes...)
	return failure
}

// connectRefusal returns the value-free refusal that a connect hook reported:
// a metadata schema refusal or a configuration error. The driver error around
// it is dropped, because its text and configuration carry connection values.
func connectRefusal(err error) error {
	if errors.Is(err, ErrMetadataSchema) {
		var schemaErr *metadataSchemaError
		if errors.As(err, &schemaErr) {
			return schemaErr
		}
		return ErrMetadataSchema
	}
	var configErr *configError
	if errors.As(err, &configErr) {
		return configErr
	}
	return nil
}

// ConnectionFailure returns err as a value-free error that names the failure
// classes and SQLSTATE codes of the operation labeled step, as a failed ping
// does. Use it for driver errors from an open pool: a new connection's error
// names the user, database, host and address. It returns nil for a nil err.
// The result matches ErrConnect, and context errors stay matchable.
func ConnectionFailure(ctx context.Context, step string, err error) error {
	return connectFailure(ctx, step, err)
}

// connectWalk gathers the independent failures inside a driver error. pgx joins
// one error per host attempt, so each attempt becomes one branch.
type connectWalk struct {
	budget   int
	overflow bool
	branches []error
}

func (w *connectWalk) collect(err error) {
	if err == nil {
		return
	}
	if w.budget == 0 {
		w.overflow = true
		return
	}
	w.budget--
	for probe := err; probe != nil; probe = errors.Unwrap(probe) {
		if _, ok := probe.(redactedFailure); ok {
			w.branches = append(w.branches, probe)
			return
		}
		if multi, ok := probe.(interface{ Unwrap() []error }); ok {
			for _, child := range multi.Unwrap() {
				w.collect(child)
			}
			return
		}
	}
	w.branches = append(w.branches, err)
}

// classifyConnectBranch names the failure of one attempt. It returns the server
// error too when it carries a well-formed SQLSTATE.
func classifyConnectBranch(branch error) (class string, server *pgconn.PgError) {
	switch {
	case errors.Is(branch, context.Canceled):
		return classCanceled, nil
	case errors.Is(branch, context.DeadlineExceeded):
		return classTimedOut, nil
	}
	var pgErr *pgconn.PgError
	if errors.As(branch, &pgErr) {
		if validSQLState(pgErr.Code) {
			return classServerError + " SQLSTATE " + pgErr.Code, pgErr
		}
		return classServerError, nil
	}
	if class, ok := connectStageClass(branch); ok {
		return class, nil
	}
	var dnsErr *net.DNSError
	var netErr net.Error
	var opErr *net.OpError
	switch {
	case errors.As(branch, &dnsErr):
		return classDNS, nil
	case isTLSError(branch):
		return classTLS, nil
	case errors.Is(branch, syscall.ECONNREFUSED):
		return classRefused, nil
	case errors.Is(branch, syscall.ECONNRESET), errors.Is(branch, io.EOF), errors.Is(branch, io.ErrUnexpectedEOF):
		return classClosed, nil
	case errors.As(branch, &netErr) && netErr.Timeout():
		return classTimedOut, nil
	case errors.As(branch, &opErr):
		return classNetwork, nil
	}
	return classFailed, nil
}

// connectStageClass matches the stage label of a failed dial attempt.
func connectStageClass(branch error) (string, bool) {
	cause := errors.Unwrap(branch)
	if cause == nil {
		return "", false
	}
	stage, _, _ := strings.Cut(cause.Error(), ": ")
	for _, known := range connectStages {
		if stage == known.stage {
			return known.class, true
		}
	}
	return "", false
}

func isTLSError(err error) bool {
	var (
		recordHeader tls.RecordHeaderError
		alert        tls.AlertError
		verification *tls.CertificateVerificationError
		authority    x509.UnknownAuthorityError
		hostname     x509.HostnameError
		invalid      x509.CertificateInvalidError
	)
	return errors.As(err, &recordHeader) || errors.As(err, &alert) || errors.As(err, &verification) ||
		errors.As(err, &authority) || errors.As(err, &hostname) || errors.As(err, &invalid)
}

// validSQLState reports whether code has the shape of a SQLSTATE: five digits
// or upper-case letters. A server controls this text, so anything else is
// dropped.
func validSQLState(code string) bool {
	if len(code) != 5 {
		return false
	}
	for i := range len(code) {
		if c := code[i]; (c < '0' || c > '9') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}
