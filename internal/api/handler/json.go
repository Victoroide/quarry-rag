package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"reflect"
	"strings"
	"unicode"
)

func isJSONRequest(r *http.Request) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && mediaType == "application/json"
}

// fieldError reports a request field that rejected its own value while decoding.
type fieldError struct{ message string }

func (e fieldError) Error() string { return e.message }

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	body, err := io.ReadAll(r.Body)
	if err == nil {
		err = decodeJSONObject(body, dst)
		if err == nil {
			return true
		}
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeJSONError(r.Context(), w, http.StatusRequestEntityTooLarge, "validation", "request body exceeds maximum size")
	} else {
		message := "invalid JSON body"
		var field fieldError
		switch {
		case errors.As(err, &field):
			message = field.message
		case strings.HasPrefix(err.Error(), "json: unknown field "):
			message = strings.TrimPrefix(err.Error(), "json: ")
		case strings.HasPrefix(err.Error(), "duplicate field "):
			message = err.Error()
		}
		writeJSONError(r.Context(), w, http.StatusBadRequest, "validation", message)
	}
	return false
}

// maxRawFieldNameBytes has room for every known name with each character escaped.
const maxRawFieldNameBytes = 512

var (
	metadataField = foldJSONField("metadata")
	errPastLimit  = errors.New("JSON value exceeds its limit")
)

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

func decodeJSONObject(body []byte, dst any) error {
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
	// For a struct the names are fixed.
	seen := jsonFields(dst)
	fixed := len(seen) != 0
	for decoder.More() {
		name := bytes.TrimLeft(body[decoder.InputOffset():], " \t\r\n,")
		if fixed && len(name) > maxRawFieldNameBytes {
			source.limit = len(body) - len(name) + maxRawFieldNameBytes
		}
		key, tokenErr := decoder.Token()
		if source.passed(decoder, tokenErr) {
			return fmt.Errorf("json: unknown field %q", name[1:maxRawFieldNameBytes])
		}
		if tokenErr != nil {
			return tokenErr
		}
		source.limit = len(body)
		field, ok := key.(string)
		if !ok {
			return errors.New("invalid JSON object key")
		}
		foldedField := foldJSONField(field)
		repeated, known := seen[foldedField]
		if fixed && !known {
			return fmt.Errorf("json: unknown field %q", field)
		}
		if repeated {
			return fmt.Errorf("duplicate field %q", field)
		}
		seen[foldedField] = true
		if ingest && foldedField == metadataField {
			value := bytes.TrimLeft(body[decoder.InputOffset():], " \t\r\n:")
			source.limit = min(len(body), len(body)-len(value)+maxRawMetadataBytes)
		}
		depth := 0
		for {
			value, valueErr := decoder.Token()
			if source.passed(decoder, valueErr) {
				return fieldError{metadataTooLarge}
			}
			if valueErr != nil {
				return valueErr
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
	return json.Unmarshal(body, dst)
}

// jsonFields returns the folded names of the fields that dst accepts. A map
// accepts every name, so the result is empty.
func jsonFields(dst any) map[string]bool {
	fields := make(map[string]bool)
	target := reflect.TypeOf(dst).Elem()
	if target.Kind() != reflect.Struct {
		return fields
	}
	for field := range target.Fields() {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		fields[foldJSONField(name)] = false
	}
	return fields
}

func foldJSONField(field string) string {
	return strings.Map(func(r rune) rune {
		for {
			next := unicode.SimpleFold(r)
			if next <= r {
				return next
			}
			r = next
		}
	}, field)
}
