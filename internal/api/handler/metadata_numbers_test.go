package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

// numberRoute sends metadata through one of the four routes that decode it and
// reports the status and what the store accepted.
type numberRoute struct {
	name string
	send func(t *testing.T, metadata string) (int, []domain.AcceptRequest)
}

func numberRoutes() []numberRoute {
	return []numberRoute{
		{"json", func(t *testing.T, metadata string) (int, []domain.AcceptRequest) {
			store := &validationAcceptStore{}
			rec := httptest.NewRecorder()
			validationIngestHandler(store)(rec, validationJSONRequest(t, "/ingest", `{"content":"text","metadata":`+metadata+`}`))
			return rec.Code, store.accepted
		}},
		{"form", func(t *testing.T, metadata string) (int, []domain.AcceptRequest) {
			store := &validationAcceptStore{}
			rec := httptest.NewRecorder()
			validationIngestHandler(store)(rec, validationMultipartRequest(t, map[string]string{"metadata": metadata}))
			return rec.Code, store.accepted
		}},
		{"owned json", func(t *testing.T, metadata string) (int, []domain.AcceptRequest) {
			h := newOwnedHarness(t)
			rec := h.serve(ownedJSON(t, `{"content":"private text","metadata":`+metadata+`}`))
			return rec.Code, h.store.accepted
		}},
		{"owned form", func(t *testing.T, metadata string) (int, []domain.AcceptRequest) {
			h := newOwnedHarness(t)
			rec := h.serve(ownedUpload(t, false, []byte(ownedBody), uploadPart{"metadata", metadata}))
			return rec.Code, h.store.accepted
		}},
	}
}

// storedText is the metadata as it is written to PostgreSQL.
func storedText(t *testing.T, request domain.AcceptRequest) string {
	t.Helper()
	encoded, err := json.Marshal(request.Document.Metadata)
	require.NoError(t, err)
	return string(encoded)
}

func TestMetadataNumbersKeepTheirDigits(t *testing.T) {
	for _, number := range []string{
		"1234567890123456789",
		"-1234567890123456789",
		"0.12345678901234567891",
		"12345678901234567890.12345678901234567890",
		"1.0",
		"1.50",
		"1E5",
		"1e+5",
		"-0",
		"-0.0",
		"0",
		"42",
		"2.5",
		"1e308",
		"1.7976931348623157e308",
		"5e-324",
		"1e-400",
	} {
		for _, route := range numberRoutes() {
			t.Run(route.name+"/"+number, func(t *testing.T) {
				status, accepted := route.send(t, `{"n":`+number+`,"list":[`+number+`],"nested":{"n":`+number+`}}`)
				require.Equal(t, http.StatusAccepted, status)
				require.Len(t, accepted, 1)
				metadata := accepted[0].Document.Metadata
				require.IsType(t, json.Number(""), metadata["n"])
				require.Equal(t, json.Number(number), metadata["n"])
				require.Equal(t, []any{json.Number(number)}, metadata["list"])
				require.Equal(t, map[string]any{"n": json.Number(number)}, metadata["nested"])
				require.Contains(t, storedText(t, accepted[0]), `"n":`+number+`,`)
			})
		}
	}
}

func TestMetadataNumbersOfTheIssueAreStoredAsSent(t *testing.T) {
	const metadata = `{"order_id":1234567890123456789,"amount":0.12345678901234567891}`
	for _, route := range numberRoutes() {
		t.Run(route.name, func(t *testing.T) {
			status, accepted := route.send(t, metadata)
			require.Equal(t, http.StatusAccepted, status)
			require.Len(t, accepted, 1)
			stored := storedText(t, accepted[0])
			require.Contains(t, stored, `"order_id":1234567890123456789`)
			require.Contains(t, stored, `"amount":0.12345678901234567891`)
		})
	}
}

func TestMetadataNumbersOutsideTheFloatRangeAreRefused(t *testing.T) {
	for _, number := range []string{"1e400", "-1e400", "1e999999999999", "-1e999999999999999999999", "1" + strings.Repeat("0", 309)} {
		for _, route := range numberRoutes() {
			t.Run(route.name+"/"+number, func(t *testing.T) {
				status, accepted := route.send(t, `{"fine":1,"n":`+number+`}`)
				require.Equal(t, http.StatusBadRequest, status)
				require.Empty(t, accepted)
			})
		}
	}
}

func TestRepeatedUploadDoesNotDependOnTheDigitsOfMetadata(t *testing.T) {
	// The identity of a document is its text and collection. Metadata never
	// takes part in it, so a repeat with other digits resolves to the same
	// document and the first metadata stays.
	h := newOwnedHarness(t)
	first := `{"content":"private text","metadata":{"n":1234567890123456789}}`
	again := `{"content":"private text","metadata":{"n":1234567890123456780}}`
	require.Equal(t, http.StatusAccepted, h.serve(ownedJSON(t, first)).Code)
	require.Equal(t, http.StatusAccepted, h.serve(ownedJSON(t, again)).Code)
	require.Len(t, h.store.accepted, 2)
	require.Equal(t, h.store.accepted[0].Fingerprint, h.store.accepted[1].Fingerprint)
	require.Equal(t, json.Number("1234567890123456789"), h.store.accepted[0].Document.Metadata["n"])
	require.Equal(t, json.Number("1234567890123456780"), h.store.accepted[1].Document.Metadata["n"])
}
