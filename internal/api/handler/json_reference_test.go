package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/stretchr/testify/require"
)

// The reference reads the whole body and leaves every token to encoding/json,
// except for text that is not UTF-8, which encoding/json replaces.

var errPastLimit = errors.New("JSON value exceeds its limit")

// jsonBody passes a body to a decoder up to limit. The decoder reads a whole
// string before it returns it, so checking its offset alone would be too late.
type jsonBody struct {
	data        []byte
	read, limit int
}

func (b *jsonBody) Read(p []byte) (int, error) {
	if b.read == len(b.data) {
		return 0, io.EOF
	}
	if b.read >= b.limit {
		return 0, errPastLimit
	}
	n := copy(p, b.data[b.read:b.limit])
	b.read += n
	return n, nil
}

// passed reports whether the decoder needed more than limit for its last token.
func (b *jsonBody) passed(decoder *json.Decoder, err error) bool {
	return errors.Is(err, errPastLimit) || decoder.InputOffset() > int64(b.limit)
}

// referenceText refuses the string that ends the text read so far if it is not
// UTF-8.
func referenceText(field string, raw []byte) error {
	if !utf8.Valid(raw) {
		return fieldError{field + " must be valid UTF-8"}
	}
	return nil
}

func referenceDecodeObject(body []byte, dst any) error {
	_, ingest := dst.(*IngestRequest)
	source := &jsonBody{data: body, limit: len(body)}
	decoder := json.NewDecoder(source)
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	if token != json.Delim('{') {
		return errors.New("JSON body must be an object")
	}
	seen := make(map[string]bool)
	for field := range reflect.TypeOf(dst).Elem().Fields() {
		seen[foldJSONField(jsonName(field))] = false
	}
	separators := [...]string{"", ","}
	for i := 0; decoder.More(); i++ {
		rest := body[decoder.InputOffset():]
		name := bytes.TrimLeft(rest, " \t\r\n,")
		separator := string(bytes.TrimSpace(rest[:len(rest)-len(name)]))
		if len(name) > maxRawFieldNameBytes && name[0] == '"' && separator == separators[min(i, 1)] {
			_, nameErr := json.NewDecoder(bytes.NewReader(name[:maxRawFieldNameBytes])).Token()
			if errors.Is(nameErr, io.ErrUnexpectedEOF) || errors.Is(nameErr, io.EOF) {
				return fmt.Errorf("json: unknown field %q", name[1:maxRawFieldNameBytes])
			}
		}
		start := decoder.InputOffset()
		key, tokenErr := decoder.Token()
		if tokenErr != nil {
			return tokenErr
		}
		field, ok := key.(string)
		if !ok {
			return errors.New("invalid JSON object key")
		}
		if refusal := referenceText("a field name", body[start:decoder.InputOffset()]); refusal != nil {
			return refusal
		}
		foldedField := foldJSONField(field)
		repeated, listed := seen[foldedField]
		if !listed {
			return fmt.Errorf("json: unknown field %q", field)
		}
		if repeated {
			return fmt.Errorf("duplicate field %q", field)
		}
		seen[foldedField] = true
		var fieldName string
		for candidate := range reflect.TypeOf(dst).Elem().Fields() {
			if foldJSONField(jsonName(candidate)) == foldedField {
				fieldName = jsonName(candidate)
			}
		}
		if ingest && foldedField == foldJSONField("metadata") {
			value := bytes.TrimLeft(body[decoder.InputOffset():], " \t\r\n:")
			source.limit = min(len(body), len(body)-len(value)+maxRawMetadataBytes)
		}
		depth := 0
		for {
			valueStart := decoder.InputOffset()
			value, valueErr := decoder.Token()
			if source.passed(decoder, valueErr) {
				return fieldError{metadataTooLarge}
			}
			if valueErr != nil {
				return valueErr
			}
			if _, isText := value.(string); isText {
				if refusal := referenceText(fieldName, body[valueStart:decoder.InputOffset()]); refusal != nil {
					return refusal
				}
			}
			if delim, isDelim := value.(json.Delim); isDelim {
				switch delim {
				case '{', '[':
					depth++
				case '}', ']':
					depth--
				}
			}
			if depth == 0 {
				break
			}
		}
		source.limit = len(body)
	}
	if _, err = decoder.Token(); err != nil {
		return err
	}
	if _, err = decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing JSON data")
	}
	// Numbers of the metadata stay as the text that was sent.
	whole := json.NewDecoder(bytes.NewReader(body))
	whole.UseNumber()
	return whole.Decode(dst)
}

func referenceDecode(r *http.Request, dst any, limit int64) (code int, message string) {
	body, err := io.ReadAll(http.MaxBytesReader(httptest.NewRecorder(), r.Body, limit))
	if err != nil {
		return http.StatusRequestEntityTooLarge, "request body exceeds maximum size"
	}
	if err = referenceDecodeObject(body, dst); err == nil {
		return http.StatusOK, ""
	}
	var field fieldError
	var wrongType *json.UnmarshalTypeError
	switch text := err.Error(); {
	case errors.As(err, &field):
		return http.StatusBadRequest, field.message
	case errors.As(err, &wrongType):
		// The field is the top-level name as sent, in any letter case.
		name, _, _ := strings.Cut(wrongType.Field, ".")
		for candidate := range reflect.TypeOf(dst).Elem().Fields() {
			if foldJSONField(jsonName(candidate)) == foldJSONField(name) {
				return http.StatusBadRequest, jsonName(candidate) + " must be " + jsonTypeName(candidate.Type)
			}
		}
	case strings.HasPrefix(text, "json: unknown field "), strings.HasPrefix(text, "duplicate field "):
		return http.StatusBadRequest, strings.TrimPrefix(text, "json: ")
	}
	return http.StatusBadRequest, "invalid JSON body"
}

// slowBody returns at most size bytes at a time.
type slowBody struct {
	body []byte
	size int
}

func (b *slowBody) Read(p []byte) (int, error) {
	if len(b.body) == 0 {
		return 0, io.EOF
	}
	n := copy(p[:min(len(p), b.size)], b.body)
	b.body = b.body[n:]
	return n, nil
}

// checkAgainstReference compares the answer and, for an accepted request, every
// value. Values are compared after validation, which refuses the long ones.
func checkAgainstReference(body []byte, size int, limit int64) error {
	request := func() *http.Request {
		r, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "/", &slowBody{body: body, size: size})
		if err != nil {
			panic(err)
		}
		return r
	}
	decode := func(dst any) (int, string) {
		rec := httptest.NewRecorder()
		if decodeJSON(rec, request(), dst, limit) {
			return http.StatusOK, ""
		}
		var answer APIError
		if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
			return 0, err.Error()
		}
		return rec.Code, answer.Message
	}
	compare := func(got, want any, validate func(any) *APIError) error {
		code, message := decode(got)
		wantCode, wantMessage := referenceDecode(request(), want, limit)
		if code == http.StatusOK && wantCode == http.StatusOK {
			gotErr, wantErr := validate(got), validate(want)
			if !reflect.DeepEqual(gotErr, wantErr) {
				return fmt.Errorf("%T: validation %v, want %v", got, gotErr, wantErr)
			}
			if gotErr != nil {
				return nil
			}
		}
		if code != wantCode || message != wantMessage || !reflect.DeepEqual(got, want) {
			if code != http.StatusOK && code == wantCode && message == wantMessage {
				return nil
			}
			return fmt.Errorf("%T: %d %q %.300v, want %d %q %.300v", got, code, message, got, wantCode, wantMessage, want)
		}
		return nil
	}
	if err := compare(&IngestRequest{}, &IngestRequest{}, func(value any) *APIError {
		req := value.(*IngestRequest)
		req.Content = strings.ReplaceAll(req.Content, "\x00", "")
		if apiErr := validateIngestRequest(req); apiErr != nil {
			return apiErr
		}
		rec := httptest.NewRecorder()
		if _, ok := ingestDocumentID(request().Context(), rec, req.DocumentID); !ok {
			return &APIError{Message: rec.Body.String()}
		}
		return nil
	}); err != nil {
		return err
	}
	return compare(&QueryRequest{}, &QueryRequest{}, func(value any) *APIError {
		req := value.(*QueryRequest)
		if apiErr := validateQueryRequest(req); apiErr != nil {
			return apiErr
		}
		return validateQueryAllowlist(req, &config.Config{MaxAllowedDocumentIDs: 3}, false)
	})
}

// sequence repeats the same choices for the same start.
type sequence uint64

func (s *sequence) IntN(n int) int {
	*s = *s*6364136223846793005 + 1442695040888963407
	return int(uint32(*s>>33)) % n
}

// randomBody returns a request body, often with one byte or its end changed.
func randomBody(rng *sequence) []byte {
	pick := func(values ...string) string { return values[rng.IntN(len(values))] }
	space := func() string {
		return strings.Repeat(pick("", "", "", " ", "\n", "\t\r", strings.Repeat(" ", 70)), rng.IntN(3))
	}
	text := func() string {
		var b strings.Builder
		length := []int{0, 5, 40, 500, 1100, 3000, 11_000}[rng.IntN(7)]
		if length == 11_000 && rng.IntN(4) > 0 {
			length = 1300
		}
		unit := func() string {
			return pick("a", "archive ", "é", "語", "😀", " ", "\u3000", "\u0085", `\n`, `\"`, `\\`, `\/`, `\u0061`, `\u0020`, `\u0000`, `\u00e9`, `\ud83d\ude00`, `\uD83D\uDE00`,
				`\ud83d`, `\ude00`, `\ud83d\ud83d\ude00`, `\ud83dx`, `\ud83d\n`, "\xff", "\xe8\xaa", "\xf0\x9f", "\xed\xa0\x80", "\u200b", "e\u0301", "\x7f")
		}
		repeated := unit()
		same := rng.IntN(3) > 0
		for b.Len() < length {
			if same && rng.IntN(200) > 0 {
				b.WriteString(repeated)
			} else {
				b.WriteString(unit())
			}
		}
		if rng.IntN(40) == 0 {
			b.WriteString(pick("\x01", `\q`, `\u12`, `\u00zz`, "\n", `\`))
		}
		return `"` + b.String() + `"`
	}
	number := func() string {
		digits := strings.Repeat(pick("0", "1", "9"), []int{1, 1, 2, 19, 63, 64, 65, 400, 1500}[rng.IntN(9)])
		return pick("", "", "-", "+") + pick("", "1", "0", "1.", "0.", "1e", "1E-", "2e+") + digits + pick("", "", "", ".0", "e5", ".")
	}
	var value func(depth int) string
	value = func(depth int) string {
		switch n := rng.IntN(12); {
		case n < 4:
			return text()
		case n < 6:
			return number()
		case n < 8:
			return pick("null", "true", "false", "nul", "", "[]", "{}", `""`, `"evidence"`, `"local"`, `"2f1d45e9-1111-4444-8888-abcdef123456"`)
		case depth > 3:
			return "1"
		case n < 10:
			items := make([]string, rng.IntN(5))
			for i := range items {
				items[i] = space() + value(depth+1) + space()
			}
			return "[" + strings.Join(items, ",") + pick("]", "]", "]", "}", ",]")
		default:
			items := make([]string, rng.IntN(4))
			for i := range items {
				items[i] = space() + pick(`"a"`, `"a"`, `"content"`, text()) + space() + ":" + value(depth+1)
			}
			return "{" + strings.Join(items, ",") + pick("}", "}", "}", "]", ",}")
		}
	}
	fits := func(name string) string {
		switch strings.ToLower(name) {
		case "metadata":
			return pick("{}", "null", `{"a":[1,"b",{"c":null}]}`, `{"a":`+value(1)+`,"b":`+value(1)+`}`, value(0))
		case "document_id", "document_set_id":
			return pick(`"2f1d45e9-1111-4444-8888-abcdef123456"`, `""`, "null", value(0))
		case "allowed_document_ids":
			return pick(`["2f1d45e9-1111-4444-8888-abcdef123456"]`, "[]", "null", `[`+text()+`]`, value(0))
		case "filter_metadata":
			condition := func() string {
				return `{"key":` + pick(`"a"`, `"\u0061"`, text(), value(2)) + `,"op":` + pick(`"eq"`, `"in"`, `"gte"`, `"ne"`, value(2)) + `,"value":` + pick(number(), `"b"`, `["b",1]`, value(2)) + pick("}", "}", "}", `,"key":"b"}`, `,"or":1}`)
			}
			return pick("["+condition()+"]", "["+condition()+","+condition()+"]", "[]", "null", value(0))
		case "max_chunks":
			return pick("3", "0", number(), value(0))
		case "include_citations", "preserve_code", "include_file_name":
			return pick("true", "false", "null", value(0))
		case "answer_mode", "mode":
			return pick(`"evidence"`, `"generated"`, `"local"`, `"\u0067lobal"`, "null", value(0))
		}
		return pick(`"text"`, text(), text(), text(), text(), value(0))
	}
	names := []string{"content", "document_id", "metadata", "doc_type", "collection"}
	if rng.IntN(2) == 0 {
		names = []string{"query", "mode", "answer_mode", "filter_doc_type", "max_chunks", "include_citations", "preserve_code", "include_file_name", "allowed_document_ids", "collection", "filter_metadata", "document_set_id"}
	}
	for i := range names {
		j := i + rng.IntN(len(names)-i)
		names[i], names[j] = names[j], names[i]
	}
	names = names[:rng.IntN(len(names)+1)]
	if rng.IntN(2) == 0 {
		names = append(names, pick("content", "query"))
	}
	var fields []string
	for _, name := range names {
		quoted := `"` + name + `"`
		switch rng.IntN(40) {
		case 0:
			quoted = `"` + strings.ToUpper(name) + `"`
		case 1:
			quoted = fmt.Sprintf(`"\u%04x%s"`, name[0], name[1:])
		case 2:
			quoted = text()
		}
		fields = append(fields, space()+quoted+space()+":"+space()+fits(name)+space())
	}
	body := []byte(space() + "{" + strings.Join(fields, ",") + "}" + space())
	switch rng.IntN(13) {
	case 4:
		body = []byte(space() + pick(text(), "["+text()+"]", text()+string(body)))
	case 0:
		body = body[:rng.IntN(len(body)+1)]
	case 1:
		body[rng.IntN(len(body))] = pick(`"`, `\`, "{", "}", "[", "]", ",", ":", "0", " ", "u", "\x00", "\xff")[0]
	case 2:
		at := rng.IntN(len(body))
		body = append(body[:at:at], body[at+1:]...)
	case 3:
		body = append(body, pick("{}", "1", "]", `"a"`, "\x00", text())...)
	}
	return body
}

func TestDecodeJSONMatchesTheReference(t *testing.T) {
	rng := new(sequence)
	for range 10_000 {
		body := randomBody(rng)
		size, limit := 1+rng.IntN(60), int64(1<<20)
		if rng.IntN(10) == 0 {
			limit = int64(rng.IntN(len(body) + 2))
		}
		require.NoError(t, checkAgainstReference(body, size, limit), "%d %d %.2000q", size, limit, body)
	}
}

func FuzzDecodeJSON(f *testing.F) {
	rng := new(sequence)
	for i := range 200 {
		f.Add(randomBody(rng), byte(i), uint16(65535))
	}
	f.Fuzz(func(t *testing.T, body []byte, size uint8, limit uint16) {
		require.NoError(t, checkAgainstReference(body, 1+int(size), int64(limit)))
	})
}
