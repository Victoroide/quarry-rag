package textutil

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

const (
	maxLabelBytes = 128
	// MaxRawLabelBytes limits a trimmed label before it is normalized.
	// Normalization shortens no text by a factor of four.
	MaxRawLabelBytes = 4 * maxLabelBytes
)

// NormalizeLabel canonicalizes a service label and validates its character and byte limits.
func NormalizeLabel(value string) (string, error) {
	if !utf8.ValidString(value) {
		return "", errors.New("must be valid UTF-8")
	}
	value = strings.TrimSpace(value)
	if len(value) <= MaxRawLabelBytes {
		value = norm.NFC.String(value)
	}
	if len(value) > maxLabelBytes {
		return "", errors.New("exceeds maximum length of 128 bytes")
	}
	for _, r := range value {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return "", errors.New("must not contain control or format characters")
		}
	}
	return value, nil
}
