package rulestest

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/stretchr/testify/require"
)

func TestProblems(t *testing.T) {
	digest := func(text string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(text))) }
	recorded := "docx 1 " + digest("old") + " a\ndocx 2 " + digest("new") + " a\npdf 1 " + digest("page") + " a\n"
	require.Empty(t, Problems(recorded, extractor.FileTypeDOCX, 2, map[string]string{"a": "new"}))
	require.Equal(t, []string{"the text of a changed: raise the number of docx in internal/extractor/rules.go, keep the lines of 2, and name the type in the changelog"},
		Problems(recorded, extractor.FileTypeDOCX, 2, map[string]string{"a": "newer"}))
	require.Equal(t, []string{`add the line "docx 3 ` + digest("newer") + ` a"`},
		Problems(recorded, extractor.FileTypeDOCX, 3, map[string]string{"a": "newer"}))
	require.Equal(t, []string{`add the line "pdf 1 ` + digest("x") + ` b"`, "fixture a of pdf 1 is missing"},
		Problems(recorded, extractor.FileTypePDF, 1, map[string]string{"b": "x"}))
	require.Len(t, Problems(recorded, extractor.FileTypeDOCX, 1, map[string]string{"a": "old"}), 1, "a recorded number above the rules")
}
