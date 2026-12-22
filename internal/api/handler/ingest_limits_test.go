package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

const (
	rawMetadataLimit     = 393216
	metadataLimitMessage = "metadata exceeds maximum size of 65536 bytes"
	fileNameLimitMessage = "file name exceeds maximum size of 1024 bytes"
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
				var ok bool
				allocated := allocatedBytes(func() { ok = refused() })
				require.True(t, ok)
				// The body itself is copied once.
				require.Less(t, allocated, uint64(3*len(value)))
			})
		}
	}
}

func TestUploadFileNameLimit(t *testing.T) {
	named := func(size int) string { return strings.Repeat("a", size-len(".txt")) + ".txt" }
	for _, tc := range []struct {
		label, name string
		refused     bool
	}{
		{label: "at the limit", name: named(1024)},
		{label: "over the limit", name: named(1025), refused: true},
		{label: "over the limit in bytes only", name: strings.Repeat("語", 341) + ".txt", refused: true},
		{label: "255 Latin characters", name: strings.Repeat("a", 251) + ".txt"},
		{label: "255 accented characters", name: strings.Repeat("é", 251) + ".txt"},
		{label: "255 Cyrillic characters", name: strings.Repeat("ж", 251) + ".txt"},
		{label: "255 Han characters", name: strings.Repeat("語", 251) + ".txt"},
		{label: "255 characters outside the basic plane", name: strings.Repeat("𠀀", 251) + ".txt"},
		{label: "directories do not count", name: strings.Repeat("d", 2000) + "/notes.txt"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			request := func(t *testing.T) *http.Request { return ownedUploadFile(t, true, tc.name, []byte(ownedBody)) }
			ingestInBothModes(t, request, func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, authorized int) {
				if tc.refused {
					requireLimitMessage(t, rec, fileNameLimitMessage)
					require.Empty(t, accepted)
					require.Zero(t, authorized)
					return
				}
				require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
				require.Len(t, accepted, 1)
				want := tc.name[strings.LastIndex(tc.name, "/")+1:]
				require.Equal(t, want, *accepted[0].Document.FileName)
				require.Equal(t, want, accepted[0].Document.Metadata["source_file"])
			})
		})
	}
}

func TestMetadataLimitIncludesTheFileName(t *testing.T) {
	const name = "notes.txt"
	// The stored object is {"source_file":"notes.txt","v":"..."}.
	room := 65536 - len(`{"source_file":"`+name+`","v":""}`)
	for _, tc := range []struct {
		label   string
		size    int
		refused bool
	}{{"at the limit", room, false}, {"over the limit", room + 1, true}} {
		t.Run(tc.label, func(t *testing.T) {
			request := func(t *testing.T) *http.Request {
				return ownedUploadFile(t, true, name, []byte(ownedBody), uploadPart{"metadata", `{"v":"` + strings.Repeat("x", tc.size) + `"}`})
			}
			ingestInBothModes(t, request, func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, authorized int) {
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

func allocatedBytes(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func TestUnknownAndRepeatedFieldsEndTheDecoding(t *testing.T) {
	var unknown, repeated strings.Builder
	for i := range 80_000 {
		fmt.Fprintf(&unknown, `,"k%d":1`, i)
		repeated.WriteString(`,"collection":""`)
	}
	for name, tc := range map[string]struct{ fields, message string }{
		"unknown":  {unknown.String(), `json: unknown field "k0"`},
		"repeated": {repeated.String(), `duplicate field "collection"`},
	} {
		body := []byte(`{"collection":""` + tc.fields + `}`)
		if name == "repeated" {
			body = []byte(`{` + tc.fields[1:] + `}`)
		}
		for target, dst := range map[string]any{"ingest": &IngestRequest{}, "query": &QueryRequest{}} {
			t.Run(name+"/"+target, func(t *testing.T) {
				var err error
				allocated := allocatedBytes(func() { err = decodeJSONObject(body, dst) })
				require.EqualError(t, err, tc.message)
				require.Less(t, allocated, uint64(64<<10))
			})
		}
	}
}

func TestIngestNamesTheRefusedField(t *testing.T) {
	for name, tc := range map[string]struct{ body, message string }{
		"unknown":                {`{"content":"a","other":1}`, `unknown field "other"`},
		"unknown, escaped":       {`{"content":"a","oth\u0065r\n":1}`, `unknown field "other\n"`},
		"unknown and repeated":   {`{"other":1,"other":2,"content":"a"}`, `unknown field "other"`},
		"repeated":               {`{"content":"a","content":"b"}`, `duplicate field "content"`},
		"repeated, other letter": {`{"content":"a","CONTENT":"b"}`, `duplicate field "CONTENT"`},
	} {
		t.Run(name, func(t *testing.T) {
			ingestInBothModes(t, func(t *testing.T) *http.Request { return ownedJSON(t, tc.body) }, func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, _ int) {
				requireLimitMessage(t, rec, tc.message)
				require.Empty(t, accepted)
			})
		})
	}
}

// A field name counts with its quotes and escapes, as it was sent.
func TestFieldNameLimit(t *testing.T) {
	const bound = 512
	for name, tc := range map[string]struct{ sent, repeated string }{
		"at the bound":            {strings.Repeat("a", bound-2), strings.Repeat("a", bound-2)},
		"at the bound, escaped":   {strings.Repeat(`\u0061`, 85), strings.Repeat("a", 85)},
		"over the bound":          {strings.Repeat("a", bound-1), strings.Repeat("a", bound-1)},
		"over the bound, escaped": {strings.Repeat(`\u0061`, 86), strings.Repeat(`\\u0061`, 85) + `\\`},
		"long, letters":           {strings.Repeat("a", 8_000_000), strings.Repeat("a", bound-1)},
		"long, DEL":               {strings.Repeat("\x7f", 8_000_000), strings.Repeat(`\x7f`, bound-1)},
		"long, less-than":         {strings.Repeat("<", 8_000_000), strings.Repeat("<", bound-1)},
	} {
		for position, prefix := range map[string]string{"first": "", "after a long field": `"content":"` + strings.Repeat("a", 600_000) + `",`} {
			if prefix != "" && len(tc.sent) > 7_000_000 {
				tc.sent = tc.sent[:7_000_000]
			}
			body := `{` + prefix + `"` + tc.sent + `":1}`
			message := `unknown field "` + tc.repeated + `"`
			t.Run(name+"/"+position, func(t *testing.T) {
				ingestInBothModes(t, func(t *testing.T) *http.Request { return ownedJSON(t, body) }, func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, authorized int) {
					require.Less(t, rec.Body.Len(), 4096)
					requireLimitMessage(t, rec, message)
					require.Empty(t, accepted)
					require.Zero(t, authorized)
				})
				if prefix != "" {
					return
				}
				for target, dst := range map[string]any{"ingest": &IngestRequest{}, "query": &QueryRequest{}} {
					var err error
					allocated := allocatedBytes(func() { err = decodeJSONObject([]byte(body), dst) })
					require.EqualError(t, err, "json: "+message, target)
					require.Less(t, allocated, uint64(len(body)+64<<10), target)
				}
			})
		}
	}
	t.Run("query", func(t *testing.T) {
		rec := httptest.NewRecorder()
		validationQueryHandler(10)(rec, validationJSONRequest(t, "/query", `{"query":"a","`+strings.Repeat("<", 1_000_000)+`":1}`))
		require.Less(t, rec.Body.Len(), 4096)
		requireLimitMessage(t, rec, `unknown field "`+strings.Repeat("<", bound-1)+`"`)
	})
}

// The names known before decoding are the names that encoding/json accepts.
func TestKnownFieldsMatchTheDecoder(t *testing.T) {
	for _, dst := range []any{&IngestRequest{}, &QueryRequest{}} {
		fields := jsonFields(dst)
		typ := reflect.TypeOf(dst).Elem()
		require.Len(t, fields, typ.NumField())
		for field := range typ.Fields() {
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			require.Contains(t, fields, foldJSONField(name))
			decoder := json.NewDecoder(strings.NewReader(`{"` + strings.ToUpper(name) + `":0}`))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(reflect.New(typ).Interface()); err != nil {
				require.NotContains(t, err.Error(), "unknown field")
			}
			var escaped strings.Builder
			for _, char := range name {
				fmt.Fprintf(&escaped, `\u%04x`, char)
			}
			if err := decodeJSONObject([]byte(`{"`+escaped.String()+`":0}`), reflect.New(typ).Interface()); err != nil {
				require.NotContains(t, err.Error(), "unknown field")
			}
			// Only top-level names are checked, so a nested struct needs its own check.
			require.NotEqual(t, reflect.Struct, field.Type.Kind())
		}
	}
}

func TestIngestLabelLimit(t *testing.T) {
	long := strings.Repeat("e\u0301", 300_000)
	for field, name := range map[string]string{"doc_type": "document type", "collection": "collection"} {
		for source, request := range map[string]func(*testing.T) *http.Request{
			"json": func(t *testing.T) *http.Request {
				return ownedJSON(t, `{"content":"`+ownedBody+`","`+field+`":"`+long+`"}`)
			},
			"form": func(t *testing.T) *http.Request {
				return ownedUpload(t, true, []byte(ownedBody), uploadPart{field, long})
			},
		} {
			t.Run(field+"/"+source, func(t *testing.T) {
				ingestInBothModes(t, request, func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, _ int) {
					requireLimitMessage(t, rec, name+" exceeds maximum length of 128 bytes")
					require.Empty(t, accepted)
				})
			})
		}
	}
}
