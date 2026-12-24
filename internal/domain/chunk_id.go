package domain

import (
	"encoding/hex"

	"github.com/google/uuid"
)

// StoredChunkID spells a chunk ID as the chunker writes it and the stores keep it:
// 32 lowercase hexadecimal digits. An index can return the same UUID in another
// spelling, and two spellings would count as two chunks. An ID that is no UUID
// stays as it is.
func StoredChunkID(id ChunkID) ChunkID {
	parsed, err := uuid.Parse(string(id))
	if err != nil {
		return id
	}
	return ChunkID(hex.EncodeToString(parsed[:]))
}
