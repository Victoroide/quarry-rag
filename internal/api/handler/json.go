package handler

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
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

// decodeJSON reads the body into dst, or writes the refusal and reports false.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	return decodeAdmittedJSON(w, r, dst, limit, func(context.Context, int64) bool { return true })
}

// decodeAdmittedJSON asks admit once the body is complete, with the bytes that
// its values can take. An admit that reports false has written the response.
func decodeAdmittedJSON(w http.ResponseWriter, r *http.Request, dst any, limit int64, admit func(context.Context, int64) bool) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	values, err := readJSONObject(r.Body, dst)
	// A refusal waits for the end of the body, so a client that is still sending
	// can read it, and the size of the body is checked first.
	if _, readErr := io.Copy(io.Discard, r.Body); readErr != nil {
		err = readErr
	}
	if err == nil {
		if !admit(r.Context(), values.size()) {
			return false
		}
		if err = values.decode(dst); err == nil {
			return true
		}
	}
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		writeJSONError(r.Context(), w, http.StatusRequestEntityTooLarge, "validation", "request body exceeds maximum size")
	case errors.Is(err, os.ErrDeadlineExceeded):
		writeReadTimeout(r.Context(), w)
	default:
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

// jsonValue is a field of a body: a long text, or JSON that is decoded once the
// body is complete.
type jsonValue struct {
	field int
	text  *string
	raw   []byte
}

type jsonValues []jsonValue

// size estimates the bytes that the values take once they are decoded.
func (values jsonValues) size() (size int64) {
	for _, value := range values {
		if value.text != nil {
			size += int64(len(*value.text))
		}
		size += 48 * int64(len(value.raw))
	}
	return size
}

// decode sets the fields, and reports the first field that is refused. A value of
// the wrong type is refused with the name of its field and what it accepts.
func (values jsonValues) decode(dst any) error {
	target := reflect.ValueOf(dst).Elem()
	var first error
	for _, value := range values {
		field := target.Field(value.field)
		if value.text != nil {
			field.SetString(*value.text)
			continue
		}
		err := unmarshalKeepingNumbers(value.raw, field.Addr().Interface())
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			err = fieldError{jsonName(target.Type().Field(value.field)) + " must be " + jsonTypeName(field.Type())}
		}
		if first == nil {
			first = err
		}
	}
	return first
}

// jsonTypeName says what a field of the type accepts, for the types of the
// request bodies.
func jsonTypeName(t reflect.Type) string {
	switch t.Kind() {
	case reflect.String:
		return "a string"
	case reflect.Bool:
		return "true or false"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return "an integer"
	case reflect.Slice:
		if t.Elem().Kind() == reflect.String {
			return "an array of strings"
		}
		return "an array"
	case reflect.Map:
		return "an object"
	}
	return "a valid value"
}

// readJSONObject reads an object with the fields of the struct dst.
func readJSONObject(body io.Reader, dst any) (values jsonValues, err error) {
	source := newJSONReader(body)
	defer func() {
		if source.refused != nil {
			err = source.refused
		}
	}()
	target := reflect.TypeOf(dst).Elem()
	fields := make(map[string]int, target.NumField())
	for i := range target.NumField() {
		fields[foldJSONField(jsonName(target.Field(i)))] = i
	}
	names := func(next bool) {
		source.beginValue("")
		if next {
			source.beginName()
		}
	}
	err = walkJSONObject(source, names, func(decoder *jsontext.Decoder, name, folded string) error {
		index, known := fields[folded]
		if !known {
			return fmt.Errorf("json: unknown field %q", name)
		}
		source.beginValue(jsonName(target.Field(index)))
		value := jsonValue{field: index}
		kind, want := decoder.PeekKind(), target.Field(index).Type.Kind()
		refused := kind == '{' && want != reflect.Map || kind == '[' && want != reflect.Slice
		if refused {
			// Every such value is refused, so an empty one stands for it.
			value.raw = []byte{byte(kind), byte(kind) + 2}
			source.stopKeeping()
		}
		if readErr := skipJSONValue(decoder); readErr != nil {
			return readErr
		}
		if value.text = source.text; value.text == nil && !refused {
			value.raw = source.keptValue(len(decoder.UnreadBuffer()))
		}
		values = append(values, value)
		return nil
	})
	return values, err
}

func jsonName(field reflect.StructField) string {
	name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
	return name
}

// skipJSONValue reads a value token by token and checks what encoding/json
// checks in a token: its syntax and the range of a number.
func skipJSONValue(decoder *jsontext.Decoder) error {
	depth := decoder.StackDepth()
	for {
		token, err := decoder.ReadToken()
		if err != nil {
			return err
		}
		if token.Kind() == '0' {
			if _, err = token.Float(); err != nil {
				return err
			}
		}
		if decoder.StackDepth() == depth {
			return nil
		}
	}
}

// walkJSONObject calls value for each field of an object, with its name as sent
// and folded, and checks that no field is repeated and that nothing follows. It
// calls names where a field name can follow, and again where none can.
func walkJSONObject(body io.Reader, names func(next bool), value func(decoder *jsontext.Decoder, name, folded string) error) error {
	decoder := jsontext.NewDecoder(body, json.DefaultOptionsV1())
	token, err := decoder.ReadToken()
	if err != nil {
		return err
	}
	if token.Kind() != '{' {
		return errors.New("JSON body must be an object")
	}
	names(true)
	seen := make(map[string]bool)
	for decoder.PeekKind() == '"' {
		if token, err = decoder.ReadToken(); err != nil {
			return err
		}
		name := token.String()
		folded := foldJSONField(name)
		if seen[folded] {
			return fmt.Errorf("duplicate field %q", name)
		}
		seen[folded] = true
		if valueErr := value(decoder, name, folded); valueErr != nil {
			return valueErr
		}
		names(true)
	}
	if token, err = decoder.ReadToken(); err != nil {
		return err
	}
	if token.Kind() != '}' {
		return errors.New("invalid JSON object key")
	}
	names(false)
	if _, err = decoder.ReadToken(); !errors.Is(err, io.EOF) {
		return errors.New("trailing JSON data")
	}
	return nil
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
