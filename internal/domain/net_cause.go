package domain

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"syscall"
)

// NetCause is why a connection or a request did not reach its peer or got no
// complete answer. Its words hold no host, port, address or driver text, and they
// are the same in every log line that uses them, so one guide explains them all.
type NetCause int

// The causes, from the most specific to the most general.
const (
	// NetCauseNone means that the error shows no network cause.
	NetCauseNone NetCause = iota
	// NetCauseDNS means that the host name did not resolve.
	NetCauseDNS
	// NetCauseTLS means that the handshake failed, for example for an untrusted
	// certificate, an alert of the peer or a peer that speaks plain HTTP.
	NetCauseTLS
	// NetCauseRefused means that nothing listens at the address.
	NetCauseRefused
	// NetCauseClosed means that the peer ended the connection before it answered.
	NetCauseClosed
	// NetCauseTimeout means that a network time limit passed.
	NetCauseTimeout
	// NetCauseNetwork means another network error.
	NetCauseNetwork
)

// String is the fixed text of the cause.
func (c NetCause) String() string {
	switch c {
	case NetCauseDNS:
		return "host name lookup failed"
	case NetCauseTLS:
		return "TLS failure"
	case NetCauseRefused:
		return "connection refused"
	case NetCauseClosed:
		return "connection closed by the server"
	case NetCauseTimeout:
		return "timed out"
	case NetCauseNetwork:
		return "network error"
	}
	return ""
}

// ClassifyNetError names the cause that err shows, or NetCauseNone. Only the type of
// the error is read, never its text.
func ClassifyNetError(err error) NetCause {
	var dnsErr *net.DNSError
	var netErr net.Error
	var opErr *net.OpError
	switch {
	case err == nil:
		return NetCauseNone
	case errors.As(err, &dnsErr):
		return NetCauseDNS
	case isTLSError(err):
		return NetCauseTLS
	case errors.Is(err, syscall.ECONNREFUSED):
		return NetCauseRefused
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return NetCauseClosed
	case errors.As(err, &netErr) && netErr.Timeout():
		return NetCauseTimeout
	case errors.As(err, &opErr):
		return NetCauseNetwork
	}
	return NetCauseNone
}

func isTLSError(err error) bool {
	if errors.Is(err, http.ErrSchemeMismatch) {
		return true
	}
	// crypto/tls marks the alert that ended a handshake with one of these operations.
	var opErr *net.OpError
	if errors.As(err, &opErr) && (opErr.Op == "remote error" || opErr.Op == "local error") {
		return true
	}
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
