package domain

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEmbeddingInput(t *testing.T) {
	require.Equal(t, "The pump runs at 4 bar.", EmbeddingInput("", "The pump runs at 4 bar."))
	require.Equal(t, "pump-7\nMaintenance\nThe pump runs at 4 bar.", EmbeddingInput("pump-7\nMaintenance", "The pump runs at 4 bar."))
}

func TestEmbeddedNameIsNotInTheAPI(t *testing.T) {
	encoded, err := json.Marshal(Document{ID: "a", EmbeddedName: "pump-7"})
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "pump-7")
}
