package extractor

import (
	"testing"

	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/assert"
)

// The chunker reads the same list from MathML.
func TestDOCXEquationsReadAsInTheSharedList(t *testing.T) {
	for _, equation := range testutil.Equations() {
		assert.Equal(t, equation.Text, extractDOCXFormula(t, equation.Word), equation.Word)
	}
}
