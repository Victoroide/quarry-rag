// Package rulestest compares the text that the extraction rules produce with
// recorded digests, so that a changed text needs a new number of the rules.
package rulestest

import (
	"crypto/sha256"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
)

// Output returns a document's stored text and the text of its chunks, cut at the
// default size and at a small one. Sections select layout chunking.
func Output(t testing.TB, ft extractor.FileType, text string, sections []domain.LayoutSection) string {
	t.Helper()
	parts := []string{text}
	for _, size := range []int{512, 48} {
		c := chunker.NewChunker(size, size/8)
		if ft != extractor.FileTypeText {
			c = c.ForExtractedText()
		}
		chunks := c.Chunk("document", text)
		if len(sections) > 0 {
			var err error
			if chunks, err = c.ChunkLayout(t.Context(), "document", sections, nil); err != nil {
				t.Fatal(err)
			}
		}
		for _, chunk := range chunks {
			parts = append(parts, chunk.Text)
		}
	}
	return strings.Join(parts, "\x00")
}

// Check compares each fixture's output with the lines of
// testdata/rules.sha256: "<file type> <number of the rules> <digest> <fixture>".
func Check(t *testing.T, ft extractor.FileType, outputs map[string]string) {
	t.Helper()
	recorded, err := fs.ReadFile(os.DirFS("testdata"), "rules.sha256")
	if err != nil {
		t.Fatal(err)
	}
	for _, problem := range Problems(string(recorded), ft, extractor.RulesVersion(ft), outputs) {
		t.Errorf("testdata/rules.sha256: %s", problem)
	}
}

// Problems says what to do about every difference between the outputs and the
// lines recorded for the current number. Lines of earlier numbers stay.
func Problems(recorded string, ft extractor.FileType, version int, outputs map[string]string) []string {
	digests := make(map[string]string)
	var problems []string
	for line := range strings.Lines(recorded) {
		fields := strings.Fields(line)
		if len(fields) != 4 || fields[0] != string(ft) {
			continue
		}
		number, err := strconv.Atoi(fields[1])
		switch {
		case err != nil || number > version:
			problems = append(problems, fmt.Sprintf("%q has a higher number than the rules for %s, which are at %d", strings.TrimSpace(line), ft, version))
		case number == version:
			digests[fields[3]] = fields[2]
		}
	}
	for _, name := range slices.Sorted(maps.Keys(outputs)) {
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte(outputs[name])))
		want, known := digests[name]
		switch {
		case !known:
			problems = append(problems, fmt.Sprintf("add the line %q", fmt.Sprintf("%s %d %s %s", ft, version, digest, name)))
		case digest != want:
			problems = append(problems, fmt.Sprintf("the text of %s changed: raise the number of %s in internal/extractor/rules.go, keep the lines of %d, and name the type in the changelog", name, ft, version))
		}
		delete(digests, name)
	}
	for _, name := range slices.Sorted(maps.Keys(digests)) {
		problems = append(problems, fmt.Sprintf("fixture %s of %s %d is missing", name, ft, version))
	}
	return problems
}
