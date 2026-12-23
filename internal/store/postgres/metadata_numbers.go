package postgres

import (
	"bytes"
	"encoding/json"
)

// decodeMetadata reads the stored metadata of a document with its numbers as
// json.Number, so that a caller that writes it again keeps every digit.
func decodeMetadata(data []byte, dst any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	return decoder.Decode(dst)
}
