package client

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTheTextOfAnUnreadableResponseQuotesNoValue(t *testing.T) {
	const token = "service-token"
	for _, tc := range []struct{ name, contentType, body, want string }{
		{"a time", "application/json", `{"created_at":"private salary.xlsx"}`, "decode response: cannot decode a time (status 200, content type application/json)"},
		{"a long number", "application/json", `{"chunk_count":` + strings.Repeat("9", 100_000) + `}`, "decode response: cannot decode a JSON number into type int (status 200, content type application/json)"},
		{"a wrong kind", "application/json", `{"document_id":["private"]}`, "decode response: cannot decode a JSON array into type string (status 200, content type application/json)"},
		{"a credential as the type", token + "/x", `<html>`, "decode response: invalid character '<' looking for beginning of value (status 200, no usable content type)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			c, err := New(srv.URL, WithServiceToken(token))
			require.NoError(t, err)
			_, err = c.GetDocument(t.Context(), "document")
			require.EqualError(t, err, tc.want)
		})
	}
}

func TestAKeyOfAMapIsNotQuotedAndTheCauseIsReached(t *testing.T) {
	var response QueryResponse
	err := withoutBodyText(json.Unmarshal([]byte(`{"stage_timings_ms":{"private salary.xlsx":"x"}}`), &response))
	require.EqualError(t, err, "cannot decode a JSON string into type int64")
	var mismatch *json.UnmarshalTypeError
	require.ErrorAs(t, err, &mismatch)

	var summary DocumentSummary
	err = withoutBodyText(json.Unmarshal([]byte(`{"created_at":"private"}`), &summary))
	var date *time.ParseError
	require.ErrorAs(t, err, &date)
}

func TestAResponseErrorWithoutACauseHasAText(t *testing.T) {
	require.Equal(t, "unreadable response (status 200, no usable content type)", (&ResponseError{StatusCode: 200}).Error())
}
