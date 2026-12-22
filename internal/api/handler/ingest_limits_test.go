package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

const (
	rawMetadataLimit     = 393216
	metadataLimitMessage = "metadata exceeds maximum size of 65536 bytes"
)

// ingestInBothModes serves a request in service mode and in grants mode, and
// passes on what the store accepted and how many authorizations were asked for.
func ingestInBothModes(t *testing.T, request func(*testing.T) *http.Request, check func(*testing.T, *httptest.ResponseRecorder, []domain.AcceptRequest, int)) {
	t.Helper()
	t.Run("service", func(t *testing.T) {
		store := &validationAcceptStore{}
		rec := httptest.NewRecorder()
		validationIngestHandler(store)(rec, request(t))
		check(t, rec, store.accepted, 0)
	})
	t.Run("grants", func(t *testing.T) {
		h := newOwnedHarness(t)
		rec := h.serve(request(t))
		check(t, rec, h.store.accepted, len(h.store.authorized))
	})
}

func requireLimitMessage(t *testing.T, rec *httptest.ResponseRecorder, message string) {
	t.Helper()
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	var body APIError
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, APIError{Error: "validation", Message: message}, body)
}

func metadataRequest(form bool, prefix, raw string) func(*testing.T) *http.Request {
	return func(t *testing.T) *http.Request {
		if form {
			return ownedUpload(t, true, []byte(ownedBody), uploadPart{"metadata", raw})
		}
		return ownedJSON(t, `{"content":"`+ownedBody+`",`+prefix+raw+`}`)
	}
}

func TestRawMetadataLimit(t *testing.T) {
	padded := func(size int) string {
		return `{"author":` + strings.Repeat(" ", size-len(`{"author":"a"}`)) + `"a"}`
	}
	escaped := `{"v":"` + strings.Repeat(`\u0061`, 65000) + `"}`
	require.LessOrEqual(t, len(escaped), rawMetadataLimit)
	// Reading a long field leaves the metadata in the decoder's buffer.
	longField := `"doc_type":"` + strings.Repeat(" ", 600_000) + `",`
	for _, tc := range []struct {
		name, prefix, raw string
		form, refused     bool
	}{
		{name: "json at the limit", prefix: `"metadata":`, raw: padded(rawMetadataLimit)},
		{name: "json with space around the value", prefix: "\"metadata\" \n:\t" + strings.Repeat(" ", 100), raw: padded(rawMetadataLimit) + " "},
		{name: "json fully escaped", prefix: `"metadata":`, raw: escaped},
		{name: "json over the limit", prefix: `"metadata":`, raw: padded(rawMetadataLimit + 1), refused: true},
		{name: "json over the limit in another letter case", prefix: `"Met\u0061DATA":`, raw: padded(rawMetadataLimit + 1), refused: true},
		{name: "json at the limit after a long field", prefix: longField + `"metadata":`, raw: padded(rawMetadataLimit)},
		{name: "json over the limit after a long field", prefix: longField + `"metadata":`, raw: padded(rawMetadataLimit + 1), refused: true},
		{name: "form at the limit", raw: padded(rawMetadataLimit), form: true},
		{name: "form fully escaped", raw: escaped, form: true},
		{name: "form over the limit", raw: padded(rawMetadataLimit + 1), form: true, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ingestInBothModes(t, metadataRequest(tc.form, tc.prefix, tc.raw), func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, authorized int) {
				if tc.refused {
					requireLimitMessage(t, rec, metadataLimitMessage)
					require.Empty(t, accepted)
					require.Zero(t, authorized)
					return
				}
				require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
				require.Len(t, accepted, 1)
			})
		})
	}
}

// Other fields and other request types keep their own messages.
func TestRawMetadataLimitAppliesToIngestMetadataOnly(t *testing.T) {
	value := `{"metadata":[` + strings.Repeat(" ", rawMetadataLimit) + `]}`
	require.EqualError(t, decodeJSONObject([]byte(value), &QueryRequest{}), `json: unknown field "metadata"`)
	rec := httptest.NewRecorder()
	validationIngestHandler(&validationAcceptStore{})(rec, ownedJSON(t, `{"content":"a","other":[`+strings.Repeat(" ", rawMetadataLimit)+`]}`))
	requireLimitMessage(t, rec, `unknown field "other"`)
}

func TestMetadataOverTheRawLimitIsNotDecoded(t *testing.T) {
	for name, value := range map[string]string{
		"many values": `{"a":[{}` + strings.Repeat(",{}", 330_000) + `]}`,
		"one string":  `{"a":"` + strings.Repeat("a", 1_000_000) + `"}`,
	} {
		for source, refused := range map[string]func() bool{
			"json": func() bool { return decodeJSONObject([]byte(`{"metadata":`+value+`}`), &IngestRequest{}) != nil },
			"form": func() bool {
				_, apiErr := decodeFormMetadata(value)
				return apiErr != nil
			},
		} {
			t.Run(name+"/"+source, func(t *testing.T) {
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				require.True(t, refused())
				runtime.ReadMemStats(&after)
				// The body itself is copied once.
				require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(3*len(value)))
			})
		}
	}
}
