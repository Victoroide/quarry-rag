package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ErrorResponse is the standard HTTP error envelope.
type ErrorResponse struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

// ExtractionErrorResponse is the file extraction error envelope.
type ExtractionErrorResponse struct {
	Error   string `json:"error"`
	Message string `json:"message"`
	Code    string `json:"code"`
}

// APIError describes a non-success HTTP response and its retry guidance.
type APIError struct {
	StatusCode     int
	Code           string
	Message        string
	ExtractionCode string
	RequestID      string
	RetryAfter     time.Duration
}

// Error returns the HTTP status and service error message, then the extraction
// code and the request ID when the response carried them and they are plain
// identifiers, so that an operator can find the request in the service logs.
func (e *APIError) Error() string {
	text := fmt.Sprintf("%d %s: %s", e.StatusCode, e.Code, e.Message)
	if code := identifier(e.ExtractionCode); code != "" {
		return text + errorDetail("extraction code "+code, requestDetail(e.RequestID))
	}
	return text + errorDetail(requestDetail(e.RequestID))
}

// ResponseError reports a response that arrived and could not be read: a body
// that is not the expected JSON, or an event stream that broke its protocol.
// It names the response and never quotes its body. Err is the cause, which
// errors.Is and errors.As reach through Unwrap.
type ResponseError struct {
	StatusCode int
	// ContentType is the media type of the response, without its parameters.
	// It is empty when the response had no usable Content-Type.
	ContentType string
	// RequestID is the X-Request-ID response header, when present.
	RequestID string
	Err       error
}

// Error returns the text of the cause, then the status, the media type and the request ID of the response.
func (e *ResponseError) Error() string {
	contentType := "no usable content type"
	if e.ContentType != "" {
		contentType = "content type " + e.ContentType
	}
	cause := "unreadable response"
	if e.Err != nil {
		cause = e.Err.Error()
	}
	return cause + errorDetail("status "+strconv.Itoa(e.StatusCode), contentType, requestDetail(e.RequestID))
}

// Unwrap returns the cause.
func (e *ResponseError) Unwrap() error { return e.Err }

// decodeError is a failure to decode a body. Its text leaves out what the
// cause quotes from the body: a value, or the key of a map.
type decodeError struct {
	text  string
	cause error
}

func (e *decodeError) Error() string { return e.text }
func (e *decodeError) Unwrap() error { return e.cause }

// withoutBodyText returns err with a text that quotes no value of the body. A
// syntax error names at most one rejected character or escape and stays as it is.
func withoutBodyText(err error) error {
	var mismatch *json.UnmarshalTypeError
	var date *time.ParseError
	switch {
	case errors.As(err, &mismatch):
		// Value is the kind of the JSON value, and for a number also its digits.
		kind, _, _ := strings.Cut(mismatch.Value, " ")
		return &decodeError{text: fmt.Sprintf("cannot decode a JSON %s into type %s", kind, mismatch.Type), cause: err}
	case errors.As(err, &date):
		return &decodeError{text: "cannot decode a time", cause: err}
	}
	return err
}

// newResponseError names the response that err is about. The media type is
// the only part of the header that is kept, and only when it is plain and holds no credential.
func newResponseError(resp *http.Response, credentials requestCredentials, err error) *ResponseError {
	header := resp.Header.Get("Content-Type")
	contentType, _, parseErr := mime.ParseMediaType(header)
	// Parsing changes the case, so a credential is looked for in the header as it was sent.
	sent, _, _ := strings.Cut(header, ";")
	if parseErr != nil || !plainMediaType(contentType) || credentials.redact(sent) != sent {
		contentType = ""
	}
	return &ResponseError{StatusCode: resp.StatusCode, ContentType: contentType, RequestID: credentials.redact(resp.Header.Get("X-Request-ID")), Err: err}
}

// maxIdentifierLength is the length of the longest request ID the service accepts or makes.
const maxIdentifierLength = 128

// identifier returns value when it is a plain identifier, and otherwise an
// empty string. The text of an error carries a value that a server sent, so it
// takes no line break, space, quote or bracket, and no more than the service itself uses.
func identifier(value string) string {
	if value == "" || len(value) > maxIdentifierLength {
		return ""
	}
	for i := 0; i < len(value); i++ {
		switch c := value[i]; {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == ':', c == '-':
		default:
			return ""
		}
	}
	return value
}

// plainMediaType reports whether a media type is short and made of the characters of a type name.
func plainMediaType(value string) bool {
	if len(value) > maxIdentifierLength || strings.Count(value, "/") != 1 {
		return false
	}
	for i := 0; i < len(value); i++ {
		switch c := value[i]; {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '/', c == '.', c == '+', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

func requestDetail(requestID string) string {
	if id := identifier(requestID); id != "" {
		return "request " + id
	}
	return ""
}

// errorDetail joins the parts that are not empty into the bracket that ends the text of an error.
func errorDetail(parts ...string) string {
	var kept []string
	for _, part := range parts {
		if part != "" {
			kept = append(kept, part)
		}
	}
	if len(kept) == 0 {
		return ""
	}
	return " (" + strings.Join(kept, ", ") + ")"
}

func decodeAPIError(resp *http.Response, credentials requestCredentials) *APIError {
	err := &APIError{StatusCode: resp.StatusCode, Code: "http_error", Message: http.StatusText(resp.StatusCode), RequestID: credentials.redact(resp.Header.Get("X-Request-ID"))}
	var envelope ExtractionErrorResponse
	if decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&envelope); decodeErr == nil {
		if envelope.Error != "" {
			err.Code = credentials.redact(envelope.Error)
		}
		if envelope.Message != "" {
			err.Message = credentials.redact(envelope.Message)
		}
		err.ExtractionCode = credentials.redact(envelope.Code)
	}
	retry := resp.Header.Get("Retry-After")
	if seconds, parseErr := strconv.ParseInt(retry, 10, 64); parseErr == nil {
		if seconds > 0 && seconds <= int64((1<<63-1)/time.Second) {
			err.RetryAfter = time.Duration(seconds) * time.Second
		}
	} else if date, parseErr := http.ParseTime(retry); parseErr == nil {
		if delay := time.Until(date); delay > 0 {
			err.RetryAfter = delay
		}
	}
	return err
}
