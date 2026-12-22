package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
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

var metadataField = foldJSONField("metadata")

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
		return 0, fieldError{metadataTooLarge}
	}
	n := copy(p, b.data[b.read:b.limit])
	b.read += n
	return n, nil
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
	seen := make(map[string]struct{})
	for decoder.More() {
		key, tokenErr := decoder.Token()
		if tokenErr != nil {
			return tokenErr
		}
		field, ok := key.(string)
		if !ok {
			return errors.New("invalid JSON object key")
		}
		foldedField := foldJSONField(field)
		if _, exists := seen[foldedField]; exists {
			return fmt.Errorf("duplicate field %q", field)
		}
		seen[foldedField] = struct{}{}
		if ingest && foldedField == metadataField {
			value := bytes.TrimLeft(body[decoder.InputOffset():], " \t\r\n:")
			source.limit = min(len(body), len(body)-len(value)+maxRawMetadataBytes)
		}
		depth := 0
		for {
			value, valueErr := decoder.Token()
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
			if decoder.InputOffset() > int64(source.limit) {
				return fieldError{metadataTooLarge}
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
	decoder = json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	return decoder.Decode(dst)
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
