package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMetadataNumbersThatPostgreSQLCannotKeepAreRefused(t *testing.T) {
	longFraction := "0." + strings.Repeat("1", maxNumberScale+1)
	for name, number := range map[string]string{
		"too many digits after the point":      longFraction,
		"exponent beyond the scale":            "1e-" + "16384",
		"zero with a long scale":               "0." + strings.Repeat("0", maxNumberScale+1),
		"zero with a large negative exponent":  "0e-99999999999999999999",
		"exponent too small to count":          "1e-99999999999999999999",
		"zero with an exponent above the cap":  "0e1000001",
		"negative zero above the cap":          "-0.0E+1000001",
		"zero with an exponent below the cap":  "0e-1000001",
		"mantissa digits and exponent combine": "1." + strings.Repeat("1", 10000) + "e-6384",
	} {
		for _, route := range numberRoutes() {
			t.Run(route.name+"/"+name, func(t *testing.T) {
				status, accepted := route.send(t, `{"n":`+number+`}`)
				require.Equal(t, http.StatusBadRequest, status)
				require.Empty(t, accepted)
			})
		}
	}
	// The limits themselves are kept.
	for _, route := range numberRoutes() {
		t.Run(route.name+"/at the exponent cap", func(t *testing.T) {
			status, accepted := route.send(t, `{"n":0e1000000}`)
			require.Equal(t, http.StatusAccepted, status)
			require.Len(t, accepted, 1)
		})
	}
	for _, route := range numberRoutes() {
		t.Run(route.name+"/at the scale limit", func(t *testing.T) {
			status, accepted := route.send(t, `{"n":0.`+strings.Repeat("0", maxNumberScale-1)+`1}`)
			require.Equal(t, http.StatusAccepted, status)
			require.Len(t, accepted, 1)
		})
	}
}

// A number is stored with all its digits, so the size limit counts them: a
// few bytes of exponent must not become a document of megabytes.
func TestMetadataSizeCountsTheDigitsOfNumbers(t *testing.T) {
	// "1e-9999," is 8 bytes and is stored with 10000 digits.
	expanding := `[` + strings.Repeat("1e-9999,", 7) + `1e-9999]`
	for _, route := range numberRoutes() {
		t.Run(route.name+"/expanded text over the limit", func(t *testing.T) {
			status, accepted := route.send(t, `{"v":`+expanding+`}`)
			require.Equal(t, http.StatusBadRequest, status)
			require.Empty(t, accepted)
		})
		t.Run(route.name+"/expanded text within the limit", func(t *testing.T) {
			status, accepted := route.send(t, `{"v":[1e-9999,1e-9999,1e-9999]}`)
			require.Equal(t, http.StatusAccepted, status)
			require.Len(t, accepted, 1)
		})
	}
	// 217 numbers of 300 digits are 65,324 bytes, so they fit. The zero before
	// the point of the sent text is not stored.
	for _, route := range numberRoutes() {
		t.Run(route.name+"/leading zeros are not counted", func(t *testing.T) {
			status, _ := route.send(t, `{"v":[`+strings.Repeat("0.1e300,", 216)+`0.1e300]}`)
			require.Equal(t, http.StatusAccepted, status)
		})
	}
	status, _ := numberRoutes()[0].send(t, `{"v":`+expanding+`}`)
	require.Equal(t, http.StatusBadRequest, status)
	rec := httptest.NewRecorder()
	validationIngestHandler(&validationAcceptStore{})(rec, validationJSONRequest(t, "/ingest", `{"content":"text","metadata":{"v":`+expanding+`}}`))
	require.Contains(t, rec.Body.String(), metadataTooLarge)
}

func TestStoredNumberLength(t *testing.T) {
	for _, tc := range []struct {
		number        string
		length, scale int
	}{
		{"0", 1, 0},
		{"-0", 1, 0},
		{"-0.00", 4, 2},
		{"7", 1, 0},
		{"-12", 3, 0},
		{"1.0", 3, 1},
		{"1.50", 4, 2},
		{"0.12345678901234567891", 22, 20},
		{"1E5", 6, 0},
		{"1e+5", 6, 0},
		{"1.5e1", 2, 0},
		{"1.50E-2", 6, 4},
		{"1e-3", 5, 3},
		{"-2.5e-1", 5, 2},
		{"12e-1", 3, 1},
		{"1e308", 309, 0},
		{"5e-324", 326, 324},
		{"0e5", 1, 0},
		{"0.00e3", 1, 0},
		{"0e-5", 7, 5},
		{"0.5e3", 3, 0},
		{"0.5e300", 300, 0},
		{"0.0001e300", 297, 0},
		{"-0.0010e3", 4, 1},
		{"0.05e-1", 5, 3},
	} {
		t.Run(tc.number, func(t *testing.T) {
			length, scale, ok := storedNumberSize(tc.number)
			require.True(t, ok)
			require.Equal(t, tc.length, length)
			require.Equal(t, tc.scale, scale)
		})
	}
	for _, number := range []string{"1e99999999999999999999", "1e-99999999999999999999"} {
		_, _, ok := storedNumberSize(number)
		require.False(t, ok, number)
	}
}
