package extractor

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

// docRun is text with the modifiers of its character properties. A run in a new
// piece, or in the other encoding, starts another piece.
type docRun struct {
	text      string
	modifiers []byte
	unicode   bool
	newPiece  bool
}

func docAlign(value byte) []byte { return []byte{0x48, 0x2A, value} }

func docText(text string) docRun { return docRun{text: text} }

func docSup(text string) docRun { return docRun{text: text, modifiers: docAlign(1)} }

func docSub(text string) docRun { return docRun{text: text, modifiers: docAlign(2)} }

// docMarkDeleted returns the tracked deletion property with its operand.
func docMarkDeleted(value byte) []byte { return []byte{0x00, 0x08, value} }

func docDeleted(text string) docRun { return docRun{text: text, modifiers: docMarkDeleted(1)} }

func docWide(run docRun) docRun { run.unicode = true; return run }

func docNewPiece(run docRun) docRun { run.newPiece = true; return run }

// docPropertyPage builds a 512-byte page of character properties. Run i covers
// offsets[i] to offsets[i+1] of the WordDocument stream.
func docPropertyPage(t testing.TB, offsets []uint32, modifiers [][]byte) []byte {
	t.Helper()
	require.Len(t, offsets, len(modifiers)+1)
	page := make([]byte, 512)
	page[511] = byte(len(modifiers) & 0xff)
	for i, offset := range offsets {
		binary.LittleEndian.PutUint32(page[4*i:], offset)
	}
	free := 511
	stored := map[string]int{}
	for i, run := range modifiers {
		if len(run) == 0 {
			continue
		}
		at, ok := stored[string(run)]
		if !ok {
			at = (free - 1 - len(run)) &^ 1
			require.GreaterOrEqual(t, at, 5*len(modifiers)+4, "the properties do not fit on the page")
			page[at] = byte(len(run) & 0xff)
			copy(page[at+1:], run)
			stored[string(run)], free = at, at
		}
		page[4*len(offsets)+i] = byte((at / 2) & 0xff)
	}
	return page
}

// docPageRuns is how many runs the fixtures store on a page, which leaves room
// for their properties.
const docPageRuns = 90

// appendDOCProperties adds the pages of the runs to the WordDocument stream and
// their list to the table stream.
func appendDOCProperties(t testing.TB, word, table []byte, offsets []uint32, modifiers [][]byte) (withPages, withList []byte) {
	t.Helper()
	word = append(word, make([]byte, (512-len(word)%512)%512)...)
	var starts, pages []byte
	for first := 0; first < len(modifiers); first += docPageRuns {
		end := min(first+docPageRuns, len(modifiers))
		starts = binary.LittleEndian.AppendUint32(starts, offsets[first])
		pages = binary.LittleEndian.AppendUint32(pages, docFixtureSize(t, len(word)/512))
		word = append(word, docPropertyPage(t, offsets[first:end+1], modifiers[first:end])...)
	}
	starts = binary.LittleEndian.AppendUint32(starts, offsets[len(modifiers)])
	return word, appendDOCFixtureTable(t, word, table, 12, append(starts, pages...))
}

func docRunStreams(t testing.TB, runs ...docRun) (word, table []byte) {
	t.Helper()
	var pieces []docPiece
	offsets := []uint32{0x800}
	modifiers := make([][]byte, 0, len(runs))
	for i, run := range runs {
		piece := docUnicodePiece(run.text)
		if !run.unicode {
			piece = docCompressedPiece(t, run.text)
		}
		if len(pieces) == 0 || run.newPiece || run.unicode == pieces[len(pieces)-1].compressed {
			pieces = append(pieces, docPiece{compressed: piece.compressed})
		}
		last := &pieces[len(pieces)-1]
		last.data = append(last.data, piece.data...)
		offsets = append(offsets, offsets[i]+docFixtureSize(t, len(piece.data)))
		modifiers = append(modifiers, run.modifiers)
	}
	word, table = docStreams(t, pieces...)
	return appendDOCProperties(t, word, table, offsets, modifiers)
}

func extractDOCStreams(t testing.TB, word, table []byte) (string, error) {
	t.Helper()
	return New(FileTypeDOC).Extract(t.Context(), bytes.NewReader(docStoriesCFB(t, word, table)))
}

// docMalformedScripts is a document with one raised digit whose only property
// page was changed by mutate.
func docMalformedScripts(t testing.TB, mutate func(page []byte)) []byte {
	t.Helper()
	word, table := docRunStreams(t, docText("Area 10"), docSup("2"), docText(" m."))
	mutate(word[len(word)-docPropertyPageSize:])
	return docStoriesCFB(t, word, table)
}

type docScriptRow struct {
	name string
	runs []docRun
	want string
}

func checkDOCScriptRows(t *testing.T, rows []docScriptRow) {
	t.Helper()
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			runs := append([]docRun{docText("Lead paragraph.\r")}, row.runs...)
			word, table := docRunStreams(t, runs...)
			got, err := extractDOCStreams(t, word, table)
			require.NoError(t, err)
			require.Equal(t, "Lead paragraph.\n\n"+row.want, got)
		})
	}
}

// docScriptsText is the text of testdata/scripts.doc and testdata/scripts.docx,
// which textutil on macOS wrote from an HTML file with these paragraphs:
//
//	<p>The area is 10<sup>2</sup> square meters, 5 m<sup>2</sup>, and water is H<sub>2</sub>O.</p>
//	<p>It was founded in 1998<sup>1</sup> and grew 12.5<sup>3</sup> percent on December 1<sup>st</sup>.</p>
//	<p>Charge 1.6 &#215; 10<sup>-19</sup> C and CO<sub>2</sub> levels.</p>
//	<p><sup>1</sup>2019 annual report.</p>
const docScriptsText = "The area is 10^2 square meters, 5 m^2, and water is H2O.\n\n" +
	"It was founded in 1998^1 and grew 12.5^3 percent on December 1st.\n\n" +
	"Charge 1.6 × 10^-19 C and CO2 levels.\n\n" +
	"1 2019 annual report."

func TestWordScriptsMatchAcrossFormats(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fileType FileType
	}{{"scripts.doc", FileTypeDOC}, {"scripts.docx", FileTypeDOCX}} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := os.ReadFile("testdata/" + tc.name)
			require.NoError(t, err)
			got, err := New(tc.fileType).Extract(t.Context(), bytes.NewReader(data))
			require.NoError(t, err)
			require.Equal(t, docScriptsText, got)
		})
	}
}

func TestDOCScriptDigitsStayApart(t *testing.T) {
	r, sup, sub := docText, docSup, docSub
	checkDOCScriptRows(t, []docScriptRow{
		{"exponent", []docRun{r("Area 10"), sup("2"), r(" m.")}, "Area 10^2 m."},
		{"note mark after a year", []docRun{r("founded in 1998"), sup("1"), r(" in Lyon.")}, "founded in 1998^1 in Lyon."},
		{"note mark after a decimal", []docRun{r("grew 12.5"), sup("3"), r(" percent.")}, "grew 12.5^3 percent."},
		{"negative exponent", []docRun{r("1.6 × 10"), sup("-19"), r(" C.")}, "1.6 × 10^-19 C."},
		{"minus and plus-minus signs", []docRun{docWide(r("Charge 10")), docWide(sup("−3")), docWide(r(" and 5")), docWide(sup("±1"))}, "Charge 10^−3 and 5^±1"},
		{"non-breaking hyphen", []docRun{r("1.6 × 10"), sup("\x1e19")}, "1.6 × 10^-19"},
		{"note mark first in the paragraph", []docRun{sup("1"), r("2019 annual report.")}, "1 2019 annual report."},
		{"subscript after a digit", []docRun{r("Base 1010"), sub("2"), r(" is ten.")}, "Base 1010_2 is ten."},
		{"subscript after a superscript", []docRun{r("x"), sup("2"), sub("1")}, "x^2_1"},
		{"number after a script", []docRun{r("x"), sup("2"), r("3 apples")}, "x^2 3 apples"},
		{"note mark after a word and a period", []docRun{r("Revenue"), sup("1"), r(" grew."), sup("2")}, "Revenue^1 grew.^2"},
		{"ions", []docRun{r("Ca"), sup("2+"), r(" and Na"), sup("+")}, "Ca^2+ and Na^+"},
		{"neighboring runs of one script", []docRun{r("Area 10"), sup("1"), {text: "2", modifiers: append([]byte{0x35, 0x08, 1}, docAlign(1)...)}, r(" m.")}, "Area 10^12 m."},
	})
}

func TestDOCScriptsKeepWrittenForms(t *testing.T) {
	r, sup, sub := docText, docSup, docSub
	checkDOCScriptRows(t, []docScriptRow{
		{"ordinal", []docRun{r("December 1"), sup("st"), r(".")}, "December 1st."},
		{"water", []docRun{r("Water is H"), sub("2"), r("O.")}, "Water is H2O."},
		{"glucose", []docRun{r("C"), sub("6"), r("H"), sub("12"), r("O"), sub("6")}, "C6H12O6"},
		{"indexes", []docRun{r("x"), sub("1"), r(" and log"), sub("2"), r(" 8")}, "x1 and log2 8"},
		{"script that starts with a space", []docRun{r("Area 10"), sup(" 2")}, "Area 10 2"},
		{"script after a tab", []docRun{r("Note\t"), sup("1"), r("2 apples")}, "Note 1 2 apples"},
		{"script after a cell mark", []docRun{r("10\x07"), sup("2"), r("\x07\x07")}, "10\t2"},
		{"script after a line break", []docRun{r("10\x0b"), sup("2"), r(" m")}, "10\n2 m"},
		{"script after a paragraph mark", []docRun{r("Area 10\r"), sup("2"), r(" m.")}, "Area 10\n\n2 m."},
		{"paragraph mark inside a script", []docRun{r("Area 10"), sup("2\r3"), r(" m.")}, "Area 10^2\n\n3 m."},
		{"script after empty paragraphs", []docRun{r("Area 10\r\r\x0c"), sup("2")}, "Area 10\n\n2"},
	})
}

func TestDOCScriptsAcrossPieces(t *testing.T) {
	r, sup := docText, docSup
	wide, next := docWide, docNewPiece
	checkDOCScriptRows(t, []docScriptRow{
		{"script over both encodings", []docRun{r("Area 10"), sup("1"), wide(sup("2")), wide(r("3 世界"))}, "Area 10^12 3 世界"},
		{"script in its own piece", []docRun{r("Area 10"), next(sup("2")), next(r("3 m."))}, "Area 10^2 3 m."},
		{"script over two pieces of one encoding", []docRun{r("Area 10"), sup("1"), next(sup("2")), r(" m.")}, "Area 10^12 m."},
		{"hidden field code", []docRun{r("Area 10\x13"), sup(" REF 9 "), r("\x14"), sup("2"), r("\x15 m.")}, "Area 10^2 m."},
		{"script on both sides of a hidden field code", []docRun{r("Area 10"), sup("1"), r("\x13 REF 9 \x14"), sup("2"), r("\x15 m.")}, "Area 10^12 m."},
		{"number after a script in a hidden field code", []docRun{r("Area 10\x13"), sup("9"), r("\x142\x15 m.")}, "Area 102 m."},
		{"dropped characters between", []docRun{r("Area 10"), sup("1"), r("\x1f\x01\x08"), sup("2"), r(" m.")}, "Area 10^12 m."},
		{"automatic note reference", []docRun{r("in 1998"), sup("\x02"), r("5 more")}, "in 1998 5 more"},
		{"surrogate pair", []docRun{wide(r("x😀")), wide(sup("2")), wide(r("3"))}, "x😀^2 3"},
	})
}

// TestDOCScriptBoundariesInsideCharacters moves the boundaries of a script run
// into a character. The character belongs to the run that holds its first byte.
func TestDOCScriptBoundariesInsideCharacters(t *testing.T) {
	const textOffset = 0x800
	for _, tc := range []struct {
		name       string
		text       string
		split      int // First byte of a second piece, or zero for one piece.
		start, end uint32
		want       string
	}{
		{"whole characters", "Area 10234", 0, 14, 16, "Area 10^2 34"},
		{"start inside a character", "Area 10234", 0, 13, 16, "Area 10^2 34"},
		{"end inside a character", "Area 10234", 0, 14, 17, "Area 10^23 4"},
		{"run inside one character", "Area 10234", 0, 15, 16, "Area 10234"},
		{"start inside a surrogate pair", "Area 10😀234", 0, 16, 20, "Area 10😀^2 34"},
		{"end inside a surrogate pair", "Area 102😀34", 0, 14, 18, "Area 10^2😀34"},
		{"start inside a surrogate pair over two pieces", "Area 10😀234", 16, 16, 20, "Area 10😀^2 34"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := docUnicodePiece(tc.text).data
			pieces := []docPiece{{data: data}}
			if tc.split != 0 {
				pieces = []docPiece{{data: data[:tc.split]}, {data: data[tc.split:]}}
			}
			word, table := docStreams(t, pieces...)
			word, table = appendDOCProperties(t, word, table,
				[]uint32{textOffset, textOffset + tc.start, textOffset + tc.end, textOffset + docFixtureSize(t, len(data))},
				[][]byte{nil, docAlign(1), nil})
			got, err := extractDOCStreams(t, word, table)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestDOCScriptsInStories(t *testing.T) {
	const body = "Bod 12\x02\x05!\r"
	word, table := docStoriesStreams(t, body, "\x02Note 10234\r")
	// Each story keeps its length. The header is stored twice.
	header := docUnicodePiece("頭頁 Header\r\r").data
	scripted := docUnicodePiece("頭頁 Hea102\r\r").data
	require.Equal(t, 2, bytes.Count(word, header))
	word = bytes.ReplaceAll(word, header, scripted)

	var offsets []uint32
	var modifiers [][]byte
	addSuperscript := func(start, size int) {
		offsets = append(offsets, docFixtureSize(t, start), docFixtureSize(t, start+size))
		modifiers = append(modifiers, docAlign(1), nil)
	}
	addSuperscript(bytes.Index(word, []byte("Bod 12"))+len("Bod 1"), 1)
	// The automatic mark that starts a note is raised and is not extracted.
	note := bytes.Index(word, docUnicodePiece("\x02Note 10234").data)
	addSuperscript(note, 2)
	addSuperscript(note+len(docUnicodePiece("\x02Note 10").data), 2)
	for at := 0; ; {
		next := bytes.Index(word[at:], scripted)
		if next < 0 {
			break
		}
		at += next
		addSuperscript(at+len(docUnicodePiece("頭頁 Hea10").data), 2)
		at += len(scripted)
	}
	word, table = appendDOCProperties(t, word, table, append(offsets, docFixtureSize(t, len(word))), modifiers)
	binary.LittleEndian.PutUint32(word[0x40:], docFixtureSize(t, len(word)))
	for _, tc := range []struct{ profile, want string }{
		{"body", "Bod 1^2  !"},
		{"footnotes", "Bod 1^2  !\n\nFootnotes\nNote 10^2 34"},
		{"headers", "Bod 1^2  !\n\nHeaders\n頭頁 Hea10^2"},
	} {
		t.Run(tc.profile, func(t *testing.T) {
			got, err := NewWithDOCStories(FileTypeDOC, mustDOCStories(t, tc.profile)).Extract(t.Context(), bytes.NewReader(docStoriesCFB(t, word, table)))
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// TestDOCScriptModifiers covers the property data of one run after the text
// "Area 10".
func TestDOCScriptModifiers(t *testing.T) {
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	const script, plain = "Area 10^2 m.", "Area 102 m."
	for _, tc := range []struct {
		name      string
		modifiers []byte
		want      string
	}{
		{"baseline", docAlign(0), plain},
		{"unknown alignment", docAlign(3), plain},
		{"last alignment is a script", join(docAlign(0), docAlign(1)), script},
		{"last alignment is the baseline", join(docAlign(1), docAlign(0)), plain},
		{"operands of one byte", join([]byte{0x35, 0x08, 1, 0x42, 0x2A, 6}, docAlign(1)), script},
		{"operands of two bytes", join([]byte{0x43, 0x4A, 24, 0, 0x40, 0x88, 1, 2, 0x00, 0xA0, 3, 4}, docAlign(1)), script},
		{"operand of four bytes", join([]byte{0x70, 0x68, 1, 2, 3, 4}, docAlign(1)), script},
		{"operand of three bytes", join([]byte{0x00, 0xE0, 1, 2, 3}, docAlign(1)), script},
		{"operand with its size", join([]byte{0x47, 0xCA, 4, 0x48, 0x2A, 0, 9}, docAlign(1)), script},
		{"operand with a zero size", join([]byte{0x47, 0xCA, 0}, docAlign(1)), script},
		{"script inside another operand", []byte{0x47, 0xCA, 3, 0x48, 0x2A, 1}, plain},
		{"table definition after a script", join(docAlign(1), []byte{0x08, 0xD6, 1, 0}, docAlign(0)), script},
		{"table definition before a script", join([]byte{0x08, 0xD6, 1, 0}, docAlign(1)), plain},
		{"tab changes before a script", join([]byte{0x15, 0xC6, 1, 0}, docAlign(1)), plain},
		{"script without its operand", join(docAlign(1), []byte{0x48, 0x2A}), script},
		{"half a modifier at the end", join(docAlign(1), []byte{0x48}), script},
		{"size past the end", join(docAlign(1), []byte{0x47, 0xCA, 200, 1}), script},
		{"size byte missing", join(docAlign(1), []byte{0x47, 0xCA}), script},
	} {
		t.Run(tc.name, func(t *testing.T) {
			word, table := docRunStreams(t, docText("Area 10"), docRun{text: "2", modifiers: tc.modifiers}, docText(" m."))
			got, err := extractDOCStreams(t, word, table)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// TestDOCSkipsTrackedDeletions reads testdata/tracked.doc, which LibreOffice
// 26.8 wrote from testdata/tracked.docx, a generated file. Both hold tracked
// insertions, deletions and moves in the body and in every story, and notes and
// comments whose reference is deleted.
func TestDOCSkipsTrackedDeletions(t *testing.T) {
	// The automatic mark of the live footnote stands before the last word. DOC
	// extraction writes a space for it and DOCX extraction nothing.
	body := func(mark string) string {
		return "Rate is 20 percent. Keep this.\n\nBetween. Moved words. End.\n\n" +
			"First half second half.\n\nArea 10^3 m.\n\nNotes " + mark + "live."
	}
	doc, err := os.ReadFile("testdata/tracked.doc")
	require.NoError(t, err)
	for _, tc := range []struct{ stories, want string }{
		{"body", body(" ")},
		{"footnotes,endnotes,headers,footers,comments", body(" ") +
			"\n\nFootnotes\nLive note text.\n\nHeaders\nHeader final.\n\nComments\nLive comment."},
	} {
		got, extractErr := NewWithDOCStories(FileTypeDOC, mustDOCStories(t, tc.stories)).Extract(t.Context(), bytes.NewReader(doc))
		require.NoError(t, extractErr)
		require.Equal(t, tc.want, got)
	}

	docx, err := os.ReadFile("testdata/tracked.docx")
	require.NoError(t, err)
	stories, err := ParseDOCXStories("body")
	require.NoError(t, err)
	got, err := NewDOCX(stories).Extract(t.Context(), bytes.NewReader(docx))
	require.NoError(t, err)
	require.Equal(t, body(""), got)
}

func TestDOCDeletedText(t *testing.T) {
	r, del, sup, wide := docText, docDeleted, docSup, docWide
	with := func(text string, modifiers ...byte) docRun { return docRun{text: text, modifiers: modifiers} }
	checkDOCScriptRows(t, []docScriptRow{
		{"replaced number", []docRun{r("Rate is "), del("10"), r("20 percent.")}, "Rate is 20 percent."},
		{"deleted number between digits", []docRun{r("1"), del("99"), r("5")}, "15"},
		{"inserted text", []docRun{r("a "), with("kept ", 0x01, 0x08, 1), r("b")}, "a kept b"},
		{"inserted and deleted text", []docRun{r("a "), with("gone ", 0x01, 0x08, 1, 0x00, 0x08, 1), r("b")}, "a b"},
		{"last property counts when off", []docRun{r("a "), with("kept ", 0x00, 0x08, 1, 0x00, 0x08, 0), r("b")}, "a kept b"},
		{"last property counts when on", []docRun{r("a "), with("gone ", 0x00, 0x08, 0, 0x00, 0x08, 1), r("b")}, "a b"},
		{"value of the style", []docRun{r("a "), with("kept ", docMarkDeleted(0x80)...), r("b")}, "a kept b"},
		{"opposite of the style", []docRun{r("a "), with("gone ", docMarkDeleted(0x81)...), r("b")}, "a b"},
		{"unknown value", []docRun{r("a "), with("kept ", docMarkDeleted(2)...), r("b")}, "a kept b"},
		{"over both encodings", []docRun{r("Keep "), del("gone "), wide(del("弃 ")), wide(r("世界"))}, "Keep 世界"},
		{"over two pieces", []docRun{r("a "), del("gone "), docNewPiece(del("too ")), r("b")}, "a b"},
		{"line break and tab", []docRun{r("a"), del("\x0b\t"), r("b")}, "ab"},

		{"deleted superscript", []docRun{r("10"), with("2", 0x00, 0x08, 1, 0x48, 0x2A, 1), sup("3"), r(" m")}, "10^3 m"},
		{"deletion inside a superscript", []docRun{r("10"), sup("1"), del("9"), sup("2"), r(" m")}, "10^12 m"},
		{"deletion between a number and its exponent", []docRun{r("10"), del(" to the "), sup("2"), r(" m")}, "10^2 m"},

		{"paragraph mark", []docRun{r("one "), del("\r"), r("two\rnext")}, "one two\n\nnext"},
		{"whole paragraph", []docRun{r("one\r"), del("gone\r"), r("two")}, "one\n\ntwo"},
		{"section or page break", []docRun{r("one "), del("\x0c"), r("two")}, "one two"},
		{"paragraph mark before a table", []docRun{r("Year 1998"), del("\r"), r("1 A\x07B1\x07\x07After")}, "Year 1998\n\n1 A\tB1\t\tAfter"},
		{"section break before a table", []docRun{r("Year 1998"), del("\x0c"), r("1 A\x07B1\x07\x07After")}, "Year 1998\n\n1 A\tB1\t\tAfter"},
		{"paragraph mark and section break before a table", []docRun{r("Year 1998"), del("\r\x0c"), r("1 A\x07B1\x07\x07After")}, "Year 1998\n\n1 A\tB1\t\tAfter"},
		{"paragraph before a table", []docRun{r("Year 1998"), del("\rgone\r"), r("1 A\x07B1\x07\x07After")}, "Year 1998\n\n1 A\tB1\t\tAfter"},
		{"paragraph mark one paragraph before a table", []docRun{r("one "), del("\r"), r("two\rA1\x07\x07")}, "one two\n\nA1"},
		{"paragraph mark one section before a table", []docRun{r("one "), del("\r"), r("two\x0cA1\x07\x07")}, "one two\n\nA1"},
		{"paragraph mark inside a cell", []docRun{r("A1\x07one "), del("\r"), r("two\x07\x07")}, "A1\tone \n\ntwo"},
		{"paragraph mark after a table", []docRun{r("A1\x07\x07one "), del("\r"), r("two\rnext")}, "A1\t\tone two\n\nnext"},

		{"cell mark", []docRun{r("A1"), del("\x07"), r("B1\x07\x07")}, "A1\tB1"},
		{"cell text", []docRun{r("A1\x07"), del("B1"), r("\x07C1\x07\x07")}, "A1\t\tC1"},
		{"table row", []docRun{r("A1\x07\x07"), del("B1\x07\x07"), r("C1\x07\x07")}, "A1\t\t\t\tC1"},

		{"field", []docRun{r("x "), del("\x13 REF y \x14gone\x15"), r("z")}, "x z"},
		{"field result", []docRun{r("x \x13 REF y \x14"), del("old"), r("new\x15 z")}, "x new z"},
		{"field start", []docRun{r("x "), del("\x13"), r(" REF y \x14shown\x15 z")}, "x shown z"},
		{"field separator", []docRun{r("x \x13 REF y "), del("\x14"), r("shown\x15 z")}, "x shown z"},
		{"field end", []docRun{r("x \x13 REF y "), del("\x15"), r("z")}, "x z"},
	})

	t.Run("text at the start", func(t *testing.T) {
		word, table := docRunStreams(t, del("gone\r"), r("A1\x07\x07"))
		got, err := extractDOCStreams(t, word, table)
		require.NoError(t, err)
		require.Equal(t, "A1", got)
	})
	t.Run("all text", func(t *testing.T) {
		word, table := docRunStreams(t, del("gone\r\x07\x07too"), r("\r"))
		got, err := extractDOCStreams(t, word, table)
		require.ErrorIs(t, err, ErrNoText)
		require.Empty(t, got)
	})

	// A surrogate pair goes with the run that holds its first byte.
	const text = "a😀b"
	for _, tc := range []struct {
		name       string
		start, end uint32
		want       string
	}{
		{"first half of a surrogate pair", 2, 4, "ab"},
		{"second half of a surrogate pair", 4, 6, "a😀b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			piece := docUnicodePiece(text)
			word, table := docStreams(t, piece)
			word, table = appendDOCProperties(t, word, table,
				[]uint32{0x800, 0x800 + tc.start, 0x800 + tc.end, 0x800 + docFixtureSize(t, len(piece.data))},
				[][]byte{nil, docMarkDeleted(1), nil})
			got, err := extractDOCStreams(t, word, table)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestDOCPropertiesIgnoredWhenMalformed(t *testing.T) {
	const script, plain = "Area 10^2 m^3 of floor.", "Area 102 m3 of floor."
	// The first page holds the first script and the second page the second one.
	// The list is the last thing in the table stream.
	build := func(t *testing.T) (word, table, first, second, list []byte) {
		word, table = docStreams(t, docCompressedPiece(t, plain))
		at := func(text string) uint32 { return 0x800 + docFixtureSize(t, strings.Index(plain, text)) }
		firstPage := len(word)
		word = append(word, docPropertyPage(t, []uint32{0x800, at("2 m"), at(" m3"), at("3 of")}, [][]byte{nil, docAlign(1), nil})...)
		word = append(word, docPropertyPage(t, []uint32{at("3 of"), at(" of"), 0x800 + docFixtureSize(t, len(plain))}, [][]byte{docAlign(1), nil})...)
		page := docFixtureSize(t, firstPage/512)
		listStart := len(table)
		table = appendDOCFixturePLC(t, word, table, 12, 0x800, at("3 of"), 0x800+docFixtureSize(t, len(plain)), page, page+1)
		return word, table, word[firstPage : firstPage+512], word[firstPage+512:], table[listStart:]
	}
	put := binary.LittleEndian.PutUint32
	size := func(word []byte) []byte { return word[0x9A+8*12+4:] }
	deleteScript := func(page []byte) { copy(page, bytes.Replace(page, docAlign(1), docMarkDeleted(1), 1)) }
	for _, tc := range []struct {
		name   string
		mutate func(word, first, second, list []byte)
		want   string
	}{
		{"valid", func(_, _, _, _ []byte) {}, script},
		{"reserved bits of a page number", func(_, _, _, list []byte) { list[15] |= 0xC0; list[14] |= 0xC0 }, script},
		{"no list", func(w, _, _, _ []byte) { put(size(w), 0) }, plain},
		{"list outside the table stream", func(w, _, _, _ []byte) { put(w[0x9A+8*12:], 0xFFFFFFFF) }, plain},
		{"list past the end of the table stream", func(w, _, _, _ []byte) { put(size(w), 4100) }, plain},
		{"list shorter than one offset", func(w, _, _, _ []byte) { put(size(w), 3) }, plain},
		{"list without pages", func(w, _, _, _ []byte) { put(size(w), 4) }, plain},
		{"misaligned list", func(w, _, _, _ []byte) { put(size(w), 21) }, plain},
		{"decreasing list offsets", func(_, _, _, list []byte) { put(list[4:], 0x7FF) }, plain},
		{"decreasing last list offset", func(_, _, _, list []byte) { put(list[8:], 0x800) }, plain},
		{"page outside the word stream", func(w, _, _, list []byte) { put(list[16:], docFixtureSize(t, len(w)/512)) }, plain},
		{"page without runs", func(_, _, second, _ []byte) { second[511] = 0 }, plain},
		{"page with too many runs", func(_, _, second, _ []byte) {
			// Equal offsets and no properties leave the run count as the only fault.
			last := binary.LittleEndian.Uint32(second[8:])
			clear(second)
			for i := range 103 {
				put(second[4*i:], last)
			}
			second[511] = 102
		}, plain},
		{"page with the largest run count", func(_, _, second, _ []byte) { second[511] = 255 }, plain},
		{"decreasing offsets on a page", func(_, _, second, _ []byte) { put(second[8:], 0x800) }, plain},
		{"decreasing offsets across pages", func(_, _, second, _ []byte) { put(second, 0x800) }, plain},
		{"properties inside the offset table", func(_, _, second, _ []byte) { second[13] = 12 / 2 }, plain},
		{"properties past the end of the page", func(_, _, second, _ []byte) {
			second[13], second[510] = 510/2, 1
		}, plain},
		{"properties at the end of the page", func(_, _, second, _ []byte) {
			second[13], second[510] = 510/2, 0
		}, script},
		{"deletion", func(_, first, _, _ []byte) { deleteScript(first) }, "Area 10 m^3 of floor."},
		{"deletion before a malformed page", func(_, first, second, _ []byte) {
			deleteScript(first)
			second[511] = 0
		}, plain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			word, table, first, second, list := build(t)
			tc.mutate(word, first, second, list)
			got, err := extractDOCStreams(t, word, table)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// TestDOCPropertyPageCount repeats an empty page, which keeps the offsets in
// order, so only the number of entries decides.
func TestDOCPropertyPageCount(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra int
		want  string
	}{
		{"one entry for each page of the stream", 0, "Area 10^2 m."},
		{"one entry more", 1, "Area 102 m."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const text = "Area 102 m."
			word, table := docStreams(t, docCompressedPiece(t, text))
			const end = 0x800 + uint32(len(text))
			first := docFixtureSize(t, len(word)/512)
			word = append(word, docPropertyPage(t, []uint32{0x800, 0x807, 0x808, end}, [][]byte{nil, docAlign(1), nil})...)
			word = append(word, docPropertyPage(t, []uint32{end, end}, [][]byte{nil})...)
			entries := len(word)/512 + tc.extra
			list := []uint32{0x800}
			for range entries {
				list = append(list, end)
			}
			list = append(list, first)
			for range entries - 1 {
				list = append(list, first+1)
			}
			table = appendDOCFixturePLC(t, word, table, 12, list...)
			got, err := extractDOCStreams(t, word, table)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// docScriptPages returns a list and pages with the given number of runs, which
// alternate between superscript and subscript so that none of them merge.
func docScriptPages(t testing.TB, count int) (list, pages []byte) {
	t.Helper()
	offsets := make([]uint32, count+1)
	modifiers := make([][]byte, count)
	for i := range count {
		offsets[i+1] = offsets[i] + 1
		modifiers[i] = docAlign(byte(1 + i%2))
	}
	word := make([]byte, 0x9A+8*93)
	word, table := appendDOCProperties(t, word, nil, offsets, modifiers)
	return table, word
}

func docPropertyFIB(t testing.TB, list []byte) docFIB {
	t.Helper()
	fib := docFIB{pairs: make([]byte, 8*34)}
	binary.LittleEndian.PutUint32(fib.pairs[8*12+4:], docFixtureSize(t, len(list)))
	return fib
}

func TestDOCScriptRunLimit(t *testing.T) {
	list, pages := docScriptPages(t, maxDOCFormatRuns)
	runs, err := readDOCFormatRuns(t.Context(), pages, list, docPropertyFIB(t, list))
	require.NoError(t, err)
	require.Len(t, runs, maxDOCFormatRuns)

	list, pages = docScriptPages(t, maxDOCFormatRuns+1)
	runs, err = readDOCFormatRuns(t.Context(), pages, list, docPropertyFIB(t, list))
	require.NoError(t, err)
	require.Empty(t, runs)
}

func TestDOCScriptRunsStopWhenCanceled(t *testing.T) {
	list, pages := docScriptPages(t, 2)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	runs, err := readDOCFormatRuns(ctx, pages, list, docPropertyFIB(t, list))
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, runs)
}

func TestDOCScriptMarkSharesTextLimit(t *testing.T) {
	for _, tc := range []struct {
		name string
		runs func(lead string) []docRun
		tail string
	}{
		{"mark", func(lead string) []docRun { return []docRun{docText(lead + "1"), docSup("2")} }, "x1^2"},
		{"space", func(lead string) []docRun { return []docRun{docText(lead + "\r"), docSup("1"), docText("2")} }, "x\n\n1 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			size := domain.MaxContentBytes - len(tc.tail) + 1
			word, table := docRunStreams(t, tc.runs(strings.Repeat("x", size))...)
			got, err := extractDOCStreams(t, word, table)
			require.NoError(t, err)
			require.Len(t, got, domain.MaxContentBytes)
			require.True(t, strings.HasSuffix(got, tc.tail))

			word, table = docRunStreams(t, tc.runs(strings.Repeat("x", size+1))...)
			got, err = extractDOCStreams(t, word, table)
			require.ErrorIs(t, err, ErrContentTooLarge)
			require.Empty(t, got)
		})
	}
}

// FuzzDOCScripts reads arbitrary property data, then decodes the same bytes as
// text with the runs it returned. Runs never change the decoded text.
func FuzzDOCScripts(f *testing.F) {
	list, pages := docScriptPages(f, 2*docPageRuns)
	f.Add(list, pages)
	f.Add(list[:len(list)-4], pages)
	f.Add(list, pages[:len(pages)-512])
	f.Add(list, bytes.ReplaceAll(pages, docAlign(1), docMarkDeleted(1)))
	f.Add([]byte{}, []byte{})
	f.Fuzz(func(t *testing.T, list, pages []byte) {
		if len(list) > 1<<20 || len(pages) > 1<<20 {
			t.Skip()
		}
		runs, err := readDOCFormatRuns(t.Context(), pages, list, docPropertyFIB(t, list))
		if err != nil {
			t.Fatal(err)
		}
		if entries := (len(list) - 4) / 8; len(runs) > 0 && (entries > len(pages)/512 || len(runs) > 101*entries) {
			t.Fatalf("%d runs from %d entries over %d bytes", len(runs), entries, len(pages))
		}
		var previous docFormatRun
		for _, run := range runs {
			if run.start >= run.end || run.start < previous.end || run.docFormat == (docFormat{}) ||
				run.start == previous.end && run.docFormat == previous.docFormat {
				t.Fatalf("run %+v after %+v", run, previous)
			}
			if docDeletedAt(runs, uint64(run.start)) != run.deleted || docDeletedAt(runs, uint64(run.end)-1) != run.deleted ||
				run.start > previous.end && docDeletedAt(runs, uint64(run.start)-1) {
				t.Fatalf("deletions around run %+v after %+v", run, previous)
			}
			previous = run
		}
		for _, compressed := range []bool{true, false} {
			checkDOCDecodeWithScripts(t, pages, compressed, runs)
		}
	})
}

func checkDOCDecodeWithScripts(t *testing.T, word []byte, compressed bool, runs []docFormatRun) {
	t.Helper()
	word = word[:min(len(word), 1<<16)&^1]
	fc, length := uint32(0), docFixtureSize(t, len(word)/2)
	if compressed {
		fc, length = 0x40000000, docFixtureSize(t, len(word))
	}
	plc := make([]byte, 16)
	binary.LittleEndian.PutUint32(plc[4:], length)
	binary.LittleEndian.PutUint32(plc[10:], fc)
	pieces := docPieces{word: word, plc: plc, count: 1}
	var plainBytes, scriptBytes int
	plain, none, err := pieces.decode(t.Context(), docCPRange{end: length}, nil, &plainBytes)
	if err != nil || len(none) != 0 {
		t.Fatalf("decode without runs: %v changes, %v", none, err)
	}
	text, changes, err := pieces.decode(t.Context(), docCPRange{end: length}, runs, &scriptBytes)
	if err != nil || text != plain || scriptBytes != plainBytes {
		t.Fatalf("runs changed %d decoded bytes to %d, %v", plainBytes, scriptBytes, err)
	}
	last := docFormatChange{}
	for i, change := range changes {
		if i > 0 && change.offset <= last.offset || change.docFormat == last.docFormat ||
			int(change.offset) >= len(text) || !utf8.RuneStart(text[change.offset]) {
			t.Fatalf("change %+v after %+v in %d bytes", change, last, len(text))
		}
		last = change
	}
	if _, err := cleanDOCText(t.Context(), text, changes, false); err != nil {
		t.Fatalf("clean %d bytes with %d changes: %v", len(text), len(changes), err)
	}
}
