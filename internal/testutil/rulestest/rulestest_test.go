package rulestest

import (
	"fmt"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/stretchr/testify/require"
)

func TestCompare(t *testing.T) {
	recorded := "docx 1 " + digest("old") + " a\ndocx 2 " + digest("new") + " a\npdf 1 " + digest("page") + " a\npdf x 0 a\n"
	check := func(ft extractor.FileType, number int, name, output string) []string {
		return compare(recorded, ft, number, map[string]string{name: digest(output)}, "advice")
	}
	require.Empty(t, check(extractor.FileTypeDOCX, 2, "a", "new"))
	require.Equal(t, []string{"a of docx is not that of number 2: advice"}, check(extractor.FileTypeDOCX, 2, "a", "newer"))
	require.Equal(t, []string{`add the line "docx 3 ` + digest("newer") + ` a"`}, check(extractor.FileTypeDOCX, 3, "a", "newer"))
	require.Equal(t, []string{"there are lines for docx 2, but its number is 1"}, check(extractor.FileTypeDOCX, 1, "a", "old"))
	require.Equal(t, []string{`"pdf x 0 a" has no number`, `add the line "pdf 1 ` + digest("x") + ` b"`, "fixture a of pdf 1 is missing"},
		check(extractor.FileTypePDF, 1, "b", "x"))
}

// TestEachChangeNeedsItsNumbers plays the changes that a release can make to a type with the numbers 2 and 1.
func TestEachChangeNeedsItsNumbers(t *testing.T) {
	const ft = extractor.FileTypeDOCX
	result := func(text, chunk string) map[string]Result {
		return map[string]Result{"a": {Text: text, Chunks: []string{chunk}}}
	}
	line := func(number int, content string) string {
		return fmt.Sprintf("%s %d %s a\n", ft, number, digest(content))
	}
	const chunks = "text\x00chunk"
	for name, tc := range map[string]struct {
		rules         extractor.Rules
		output        map[string]Result
		rulesRecorded string
		textRecorded  string
		want          []string
	}{
		"nothing": {extractor.Rules{Version: 2, Text: 1}, result("text", "chunk"), line(2, chunks), line(1, "text") + line(2, "text"), nil},
		"new splitting, no number": {extractor.Rules{Version: 2, Text: 1}, result("text", "cut"), line(2, chunks), line(1, "text") + line(2, "text"),
			[]string{"rules.sha256: a of docx is not that of number 2: " + newChunks}},
		"new splitting, first number": {extractor.Rules{Version: 3, Text: 1}, result("text", "cut"), line(2, chunks) + line(3, "text\x00cut"), line(1, "text") + line(2, "text") + line(3, "text"), nil},
		"new splitting, both numbers": {extractor.Rules{Version: 3, Text: 3}, result("text", "cut"), line(3, "text\x00cut"), line(1, "text") + line(3, "text"),
			[]string{"text.sha256: docx 3 has the text of 1 in every fixture: leave Text at 1, or add a fixture whose text changed"}},
		"new extraction, no number": {extractor.Rules{Version: 2, Text: 1}, result("read", "chunk"), line(2, chunks), line(1, "read") + line(2, "text"),
			[]string{"rules.sha256: a of docx is not that of number 2: " + newChunks, "text.sha256: a of docx is not that of number 2: " + newText}},
		"new extraction, first number": {extractor.Rules{Version: 3, Text: 1}, result("read", "chunk"), line(3, "read\x00chunk"), line(2, "text") + line(3, "read"),
			[]string{"text.sha256: a of docx had another text under number 2: set Text to a higher number"}},
		"new extraction, each number one higher": {extractor.Rules{Version: 3, Text: 2}, result("read", "chunk"), line(3, "read\x00chunk"), line(1, "text") + line(2, "text") + line(3, "read"),
			[]string{"text.sha256: a of docx had another text under number 2: set Text to a higher number"}},
		"new extraction, both numbers":         {extractor.Rules{Version: 3, Text: 3}, result("read", "chunk"), line(3, "read\x00chunk"), line(1, "text") + line(2, "text") + line(3, "read"), nil},
		"new splitting after a new extraction": {extractor.Rules{Version: 4, Text: 3}, result("read", "cut"), line(4, "read\x00cut"), line(2, "text") + line(3, "read") + line(4, "read"), nil},
		"second number above the first": {extractor.Rules{Version: 3, Text: 4}, result("read", "chunk"), line(3, "read\x00chunk"), line(2, "text") + line(3, "read"),
			[]string{"text.sha256: Text of docx is above its Version", "text.sha256: docx 4 has the text of 3 in every fixture: leave Text at 3, or add a fixture whose text changed"}},
		"new extraction in a new fixture": {extractor.Rules{Version: 3, Text: 3}, map[string]Result{"a": {Text: "text"}, "b": {Text: "read"}},
			line(3, "text") + "docx 3 " + digest("read") + " b\n", line(1, "text") + line(3, "text") + "docx 3 " + digest("read") + " b\n", nil},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, problems(tc.rulesRecorded, tc.textRecorded, ft, tc.rules, tc.output))
		})
	}
}

func TestSectionsArePartOfTheText(t *testing.T) {
	sections := []domain.LayoutSection{{Page: 1, Text: "one"}}
	moved := []domain.LayoutSection{{Page: 2, Text: "one"}}
	require.NotEqual(t, Output(t, extractor.FileTypePDF, "one", sections).stored(), Output(t, extractor.FileTypePDF, "one", moved).stored())
}
