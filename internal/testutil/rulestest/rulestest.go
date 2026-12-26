// Package rulestest compares the text and the chunks that the extraction rules
// produce with recorded digests, so that a change needs new numbers of the rules.
package rulestest

import (
	"crypto/sha256"
	"encoding/json"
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

// Result is what the rules make of one fixture.
type Result struct {
	// Text and Sections are stored with a document and cut again from there.
	Text     string
	Sections []domain.LayoutSection
	// Chunks holds the text of the chunks, each after the line of its sheet if it has one.
	Chunks []string
}

// stored returns all that a new cut reads.
func (r Result) stored() string {
	if len(r.Sections) == 0 {
		return r.Text
	}
	sections, err := json.Marshal(r.Sections)
	if err != nil {
		panic(err) // Numbers and strings always encode.
	}
	return r.Text + "\x00" + string(sections)
}

// cut returns the text and the chunks.
func (r Result) cut() string {
	return strings.Join(append([]string{r.Text}, r.Chunks...), "\x00")
}

// Output returns a document's stored text and the text of its chunks, cut at the
// default size and at a small one. Sections select layout chunking.
func Output(t testing.TB, ft extractor.FileType, text string, sections []domain.LayoutSection) Result {
	t.Helper()
	result := Result{Text: text, Sections: sections}
	for _, size := range []int{512, 48} {
		c := chunker.NewChunker(size, size/8)
		switch ft {
		case extractor.FileTypeText:
		case extractor.FileTypeEML:
			c = c.ForMessage()
		default:
			c = c.ForExtractedText()
		}
		chunks := c.Chunk("document", text)
		if ft == extractor.FileTypePPTX {
			var err error
			if chunks, err = c.ChunkSlides(t.Context(), "document", text, nil); err != nil {
				t.Fatal(err)
			}
		}
		if ft == extractor.FileTypeCSV {
			var err error
			if chunks, err = c.ChunkTable(t.Context(), "document", text, nil); err != nil {
				t.Fatal(err)
			}
		}
		if ft == extractor.FileTypeXLSX || ft == extractor.FileTypeODS {
			var err error
			if chunks, err = c.ChunkSheets(t.Context(), "document", text, nil); err != nil {
				t.Fatal(err)
			}
		}
		if len(sections) > 0 {
			var err error
			if chunks, err = c.ChunkLayout(t.Context(), "document", sections, nil); err != nil {
				t.Fatal(err)
			}
		}
		for _, chunk := range chunks {
			text := chunk.Text
			if chunk.SheetLine != nil {
				text = chunk.SheetLine.Text + "\x00" + text
			}
			result.Chunks = append(result.Chunks, text)
		}
	}
	return result
}

const (
	rulesFile = "rules.sha256"
	textFile  = "text.sha256"

	newChunks = "raise Version in internal/extractor/rules.go, keep the earlier lines, and name the type in the changelog"
	newText   = "the extraction changed, so set Text to the new Version too"
)

// Check compares each fixture's output with two files of lines
// "<file type> <number of the rules> <digest> <fixture>": testdata/rules.sha256
// holds the text with its chunks under each Version, and testdata/text.sha256 the
// stored text alone. The second file shows which number Text has to be.
func Check(t *testing.T, ft extractor.FileType, outputs map[string]Result) {
	t.Helper()
	testdata := os.DirFS("testdata")
	recorded := make(map[string]string)
	for _, name := range []string{rulesFile, textFile} {
		data, err := fs.ReadFile(testdata, name)
		if err != nil {
			t.Fatal(err)
		}
		recorded[name] = string(data)
	}
	for _, problem := range problems(recorded[rulesFile], recorded[textFile], ft, extractor.CurrentRules(ft), outputs) {
		t.Errorf("testdata/%s", problem)
	}
}

func problems(rulesRecorded, textRecorded string, ft extractor.FileType, rules extractor.Rules, outputs map[string]Result) []string {
	cut, stored := make(map[string]string), make(map[string]string)
	for name, result := range outputs {
		cut[name], stored[name] = digest(result.cut()), digest(result.stored())
	}
	var found []string
	for _, problem := range compare(rulesRecorded, ft, rules.Version, cut, newChunks) {
		found = append(found, rulesFile+": "+problem)
	}
	for _, problem := range compare(textRecorded, ft, rules.Version, stored, newText) {
		found = append(found, textFile+": "+problem)
	}
	if rules.Text > rules.Version {
		found = append(found, fmt.Sprintf("%s: Text of %s is above its Version", textFile, ft))
	}
	// A Text that is too low makes old texts count as current. One that was raised in
	// vain makes stored documents ask for their files.
	lines, _ := parse(textRecorded, ft)
	for _, number := range slices.Sorted(maps.Keys(lines)) {
		if name := changedFixture(lines[number], stored); name != "" && number >= rules.Text && number < rules.Version {
			found = append(found, fmt.Sprintf("%s: %s of %s had another text under number %d: set Text to a higher number", textFile, name, ft, number))
		}
		if number < rules.Text && maps.Equal(lines[number], stored) {
			found = append(found, fmt.Sprintf("%s: %s %d has the text of %d in every fixture: leave Text at %d, or add a fixture whose text changed", textFile, ft, rules.Text, number, number))
		}
	}
	return found
}

// changedFixture returns the first fixture that has another digest now, or "".
func changedFixture(recorded, digests map[string]string) string {
	for _, name := range slices.Sorted(maps.Keys(recorded)) {
		if now, ok := digests[name]; ok && now != recorded[name] {
			return name
		}
	}
	return ""
}

func digest(output string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(output))) }

// parse returns the digests of a type by number and fixture, and the lines without a number.
func parse(recorded string, ft extractor.FileType) (digests map[int]map[string]string, invalid []string) {
	digests = make(map[int]map[string]string)
	for line := range strings.Lines(recorded) {
		fields := strings.Fields(line)
		if len(fields) != 4 || fields[0] != string(ft) {
			continue
		}
		number, err := strconv.Atoi(fields[1])
		if err != nil {
			invalid = append(invalid, fmt.Sprintf("%q has no number", strings.TrimSpace(line)))
			continue
		}
		if digests[number] == nil {
			digests[number] = make(map[string]string)
		}
		digests[number][fields[3]] = fields[2]
	}
	return digests, invalid
}

// compare says what to do about every difference between the digests and the
// lines recorded for the current number. Lines of earlier numbers stay.
func compare(recorded string, ft extractor.FileType, current int, digests map[string]string, advice string) []string {
	lines, found := parse(recorded, ft)
	for _, number := range slices.Sorted(maps.Keys(lines)) {
		if number > current {
			found = append(found, fmt.Sprintf("there are lines for %s %d, but its number is %d", ft, number, current))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(digests)) {
		want, known := lines[current][name]
		switch {
		case !known:
			found = append(found, fmt.Sprintf("add the line %q", fmt.Sprintf("%s %d %s %s", ft, current, digests[name], name)))
		case digests[name] != want:
			found = append(found, fmt.Sprintf("%s of %s is not that of number %d: %s", name, ft, current, advice))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(lines[current])) {
		if _, ok := digests[name]; !ok {
			found = append(found, fmt.Sprintf("fixture %s of %s %d is missing", name, ft, current))
		}
	}
	return found
}
