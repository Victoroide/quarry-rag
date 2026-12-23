package handler

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

const (
	// maxNumberScale is the most digits after the decimal point that PostgreSQL
	// keeps in a number of a JSON value.
	maxNumberScale = 16383
	// maxNumberExponent keeps the exponent of a number, also of zero, far from
	// the value at which PostgreSQL refuses the text.
	maxNumberExponent = 1_000_000

	metadataNumberOutOfRange = "metadata number has an exponent beyond -1000000 or 1000000"
	metadataNumberTooPrecise = "metadata number has more than 16383 digits after the decimal point"
)

// unmarshalKeepingNumbers decodes one JSON value and keeps each number as the
// text that was sent, so that no digit is lost to a 64-bit floating point value.
func unmarshalKeepingNumbers(data []byte, dst any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	return decoder.Decode(dst)
}

// storedNumberSize reports how many bytes a JSON number takes as PostgreSQL
// prints it, which has every digit, no exponent, no leading zeros and no sign of
// a zero, and how many digits follow its decimal point. ok is false for an
// exponent that is too large.
func storedNumberSize(number string) (length, scale int, ok bool) {
	text := strings.TrimPrefix(number, "-")
	sign := len(number) - len(text)
	mantissa, exponentText, _ := strings.Cut(strings.ToLower(text), "e")
	exponent := 0
	if exponentText != "" {
		// An exponent beyond int64 is clamped to it, which is beyond the cap.
		parsed, _ := strconv.ParseInt(exponentText, 10, 64)
		if parsed > maxNumberExponent || parsed < -maxNumberExponent {
			return 0, 0, false
		}
		exponent = int(parsed)
	}
	whole, fraction, _ := strings.Cut(mantissa, ".")
	significant := strings.TrimLeft(whole+fraction, "0")
	// A zero and a number below one have a single 0 before the point.
	length = 1
	if significant != "" {
		length = sign + max(1, len(significant)+exponent-len(fraction))
	}
	scale = max(0, len(fraction)-exponent)
	if scale > 0 {
		length += 1 + scale
	}
	return length, scale, true
}

// metadataNumberExcess walks decoded metadata and adds the bytes that its
// numbers take beyond their text once they are stored. It stops as soon as the
// total could exceed the limit. A number that PostgreSQL cannot keep is
// refused.
func metadataNumberExcess(value any, excess int) (int, *APIError) {
	switch v := value.(type) {
	case json.Number:
		length, scale, ok := storedNumberSize(string(v))
		switch {
		case !ok:
			return excess, &APIError{Error: "validation", Message: metadataNumberOutOfRange}
		case scale > maxNumberScale:
			return excess, &APIError{Error: "validation", Message: metadataNumberTooPrecise}
		}
		return excess + max(0, length-len(v)), nil
	case map[string]any:
		for _, item := range v {
			var apiErr *APIError
			if excess, apiErr = metadataNumberExcess(item, excess); apiErr != nil || excess > maxMetadataBytes {
				return excess, apiErr
			}
		}
	case []any:
		for _, item := range v {
			var apiErr *APIError
			if excess, apiErr = metadataNumberExcess(item, excess); apiErr != nil || excess > maxMetadataBytes {
				return excess, apiErr
			}
		}
	}
	return excess, nil
}
