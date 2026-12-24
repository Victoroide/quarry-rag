package handler

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

// Every field is read with little more than the text it may keep.
// longValues returns values of several kinds with about size bytes each.
func longValues(size int) map[string]string {
	return map[string]string{
		"letters":     `"` + strings.Repeat("a", size) + `"`,
		"escapes":     `"` + strings.Repeat(`\u00e9`, size/6) + `"`,
		"digits":      strings.Repeat("1", size),
		"fraction":    "0." + strings.Repeat("1", size),
		"white space": strings.Repeat(" ", size) + "[1]",
		"nested text": `["` + strings.Repeat("a", size) + `"]`,
		"nested name": `{"` + strings.Repeat("a", size) + `":1}`,
		"objects":     `[{}` + strings.Repeat(",{}", size/3) + `]`,
	}
}

func TestLongValuesAreNotKept(t *testing.T) {
	// A field with a small limit shows a kept value with a smaller body too.
	large, small := longValues(6_000_000), longValues(1_500_000)
	for _, dst := range []any{&IngestRequest{}, &QueryRequest{}} {
		target := reflect.TypeOf(dst).Elem()
		for field := range target.Fields() {
			name := jsonName(field)
			limit, long := 300<<10+3*textLimits[name].bytes, small
			switch name {
			case "metadata":
				limit = 3 << 20
			case "history":
				limit += 3 * maxRawHistoryBytes
			}
			if limit > 400<<10 {
				long = large
			}
			for kind, value := range long {
				if name == "allowed_document_ids" && kind == "objects" {
					continue // POST /query limits the list by the size of the body
				}
				t.Run(target.Name()+"/"+name+"/"+kind, func(t *testing.T) {
					body := []byte(`{"` + name + `":` + value + `}`)
					allocated := allocatedBytes(func() { _ = decodeJSONObject(body, reflect.New(target).Interface()) })
					require.Less(t, float64(allocated), float64(limit))
				})
			}
		}
	}
}

func TestLongValuesKeepTheirAnswers(t *testing.T) {
	const notJSON = "invalid JSON body"
	text := func(unit string, size int) string { return `"` + strings.Repeat(unit, size) + `"` }
	for name, tc := range map[string]struct {
		fields, message string
		content         string
	}{
		"content at the limit":               {fields: `"content":` + text("a", 1_000_000), content: strings.Repeat("a", 1_000_000)},
		"content at the limit, escaped":      {fields: `"content":` + text(`\u0061`, 1_000_000), content: strings.Repeat("a", 1_000_000)},
		"content at the limit, four bytes":   {fields: `"content":` + text(`\ud83d\ude00`, 250_000), content: strings.Repeat("😀", 250_000)},
		"content at the limit without NUL":   {fields: `"content":"` + strings.Repeat(`\u0000a`, 1_000_000) + `"`, content: strings.Repeat("a", 1_000_000)},
		"content over the limit":             {fields: `"content":` + text("a", 1_000_001), message: "content exceeds maximum length of 1000000 bytes"},
		"content over the limit, last wide":  {fields: `"content":"` + strings.Repeat("a", 999_998) + `語"`, message: "content exceeds maximum length of 1000000 bytes"},
		"content over the limit, invalid":    {fields: `"content":` + text("\xff", 333_334), message: "content must be valid UTF-8"},
		"content, white space over limit":    {fields: `"content":` + text(" ", 2_000_000), message: "content is required"},
		"content, text after white space":    {fields: `"content":"` + strings.Repeat(" ", 2_000_000) + `a"`, message: "content exceeds maximum length of 1000000 bytes"},
		"content, invalid, no colon":         {fields: `"content"` + text("\xff", 2000), message: notJSON},
		"content, bad escape after limit":    {fields: `"content":"` + strings.Repeat("a", 2_000_000) + `\q"`, message: notJSON},
		"content, control byte after limit":  {fields: `"content":"` + strings.Repeat("a", 2_000_000) + "\x01\"", message: notJSON},
		"content, number":                    {fields: `"content":` + strings.Repeat("1", 6_000_000), message: notJSON},
		"unknown field after long content":   {fields: `"content":` + text("a", 2_000_000) + `,"other":1`, message: `unknown field "other"`},
		"repeated field after long content":  {fields: `"content":` + text("a", 2_000_000) + `,"content":1`, message: `duplicate field "content"`},
		"label in white space":               {fields: `"content":"a","collection":"` + strings.Repeat(" ", 1_000_000) + `archive` + strings.Repeat(`\n\u3000`, 100_000) + `"`, content: "a"},
		"label over the limit":               {fields: `"content":"a","collection":` + text("a", 2_000_000), message: "collection exceeds maximum length of 128 bytes"},
		"label with text after white space":  {fields: `"content":"a","collection":"a` + strings.Repeat(" ", 1_000_000) + `a"`, message: "collection exceeds maximum length of 128 bytes"},
		"label over the limit after a space": {fields: `"content":"a","doc_type":"` + strings.Repeat(" ", 1_000_000) + strings.Repeat("語", 200) + `"`, message: "document type exceeds maximum length of 128 bytes"},
		"document ID":                        {fields: `"content":"a","document_id":` + text("a", 6_000_000), message: "document_id must be a UUID"},
	} {
		t.Run(name, func(t *testing.T) {
			ingestInBothModes(t, func(t *testing.T) *http.Request { return ownedJSON(t, `{`+tc.fields+`}`) }, func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, _ int) {
				if tc.message != "" {
					requireLimitMessage(t, rec, tc.message)
					require.Empty(t, accepted)
					return
				}
				require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
				require.True(t, accepted[0].Document.Content == tc.content)
				require.Contains(t, []string{"", "archive"}, accepted[0].Collection)
			})
		})
	}
}

// A client may send its whole body before it reads the answer.
func TestRefusalWaitsForTheBody(t *testing.T) {
	handler := validationIngestHandler(&validationAcceptStore{})
	server := httptest.NewServer(handler)
	defer server.Close()
	filler := `,"content":"` + strings.Repeat("a", 6_000_000) + `"`
	for name, tc := range map[string]struct {
		body    string
		code    int
		message string
	}{
		"unknown field":        {`{"other":1` + filler + `}`, 400, `unknown field "other"`},
		"damaged text":         {`{"collection":"` + "\xe9" + `"` + filler + `}`, 400, "collection must be valid UTF-8"},
		"syntax":               {`{"collection":nul` + filler + `}`, 400, "invalid JSON body"},
		"long name":            {`{"` + strings.Repeat("n", 600) + `":1` + filler + `}`, 400, `unknown field "` + strings.Repeat("n", 511) + `"`},
		"metadata":             {`{"metadata":{"a":"` + strings.Repeat("a", 400_000) + `"}` + filler + `}`, 400, metadataSizeMessage},
		"trailing data":        {`{"content":"a"} {` + filler + `}`, 400, "invalid JSON body"},
		"error, then too long": {`{"other":1` + filler + filler + `}`, 413, "request body exceeds maximum size"},
		"too long":             {`{"collection":""` + filler + strings.Repeat(" ", 3_000_000) + `}`, 413, "request body exceeds maximum size"},
	} {
		for _, chunked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/chunked=%t", name, chunked), func(t *testing.T) {
				if tc.code == 413 {
					// The answer to a body over the limit still ends the connection early.
					req := ownedJSON(t, tc.body)
					if chunked {
						req.ContentLength = -1
					}
					rec := httptest.NewRecorder()
					handler(rec, req)
					require.Equal(t, tc.code, rec.Code)
					require.Contains(t, rec.Body.String(), tc.message)
					return
				}
				conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", server.Listener.Addr().String())
				require.NoError(t, err)
				defer func() { _ = conn.Close() }()
				require.NoError(t, conn.SetDeadline(time.Now().Add(20*time.Second)))
				head := "POST /ingest HTTP/1.1\r\nHost: a\r\nContent-Type: application/json\r\n"
				if chunked {
					half := len(tc.body) / 2
					_, err = fmt.Fprintf(conn, "%sTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n%x\r\n%s\r\n0\r\n\r\n", head, half, tc.body[:half], len(tc.body)-half, tc.body[half:])
				} else {
					_, err = fmt.Fprintf(conn, "%sContent-Length: %d\r\n\r\n%s", head, len(tc.body), tc.body)
				}
				require.NoError(t, err)
				resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
				require.NoError(t, err)
				defer func() { _ = resp.Body.Close() }()
				require.Equal(t, tc.code, resp.StatusCode)
				var answer APIError
				require.NoError(t, json.NewDecoder(resp.Body).Decode(&answer))
				require.Equal(t, tc.message, answer.Message)
				require.False(t, resp.Close)
				_, err = io.WriteString(conn, head+"Content-Length: 2\r\n\r\n{}")
				require.NoError(t, err)
			})
		}
	}
}

func TestSplitJSONStringKeepsCharactersWhole(t *testing.T) {
	for _, text := range []string{`a\n`, `\u00e9`, "é", "語", "😀", `\ud83d\ude00`, `\ud83d\ud83d\ude00`, `\ud83d`, `\ud83dx`, `\ude00\ud83d`, "\xff\xe8a", `\\\"`} {
		var want string
		require.NoError(t, json.Unmarshal([]byte(`"`+text+`"`), &want))
		for end := range len(text) + 1 {
			n, closed := splitJSONString([]byte(text[:end]))
			require.False(t, closed)
			var first, rest string
			require.NoError(t, json.Unmarshal([]byte(`"`+text[:n]+`"`), &first))
			require.NoError(t, json.Unmarshal([]byte(`"`+text[n:]+`"`), &rest))
			require.Equal(t, want, first+rest, "%q cut at %d", text, n)
		}
		n, closed := splitJSONString([]byte(text + `"a`))
		require.True(t, closed)
		require.Equal(t, len(text), n)
	}
}
