package extractor

import (
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// Rules holds the two numbers of the rules that turn a file of one type into the
// text of its chunks. A document keeps the number under which its text was read.
type Rules struct {
	// Version is the current number. Raise it with every change of the chunks'
	// text, and name the type in the changelog.
	Version int
	// Text is the lowest number whose extracted text is still the same today. A
	// stored text with this number or a higher one only needs a new cut. An older
	// one needs its file again.
	Text int
}

// VersionBeforeSheetLines is the number of a workbook whose chunks have no line of their sheet. A login
// without the right to store the lines writes it, so that the workbook counts as outdated.
const VersionBeforeSheetLines = 4

// currentRules is the only place for these numbers. The parsers, the reading of
// OCR results and the joining of pages make the extracted text: a change of them
// raises Version and sets Text to the same number. The chunker cleans and splits
// the stored text at each cut: a change of it raises Version only. HTML and
// Markdown are FileTypeText.
var currentRules = map[FileType]Rules{
	FileTypeText: {Version: 3, Text: 1},
	FileTypePDF:  {Version: 2, Text: 1},
	FileTypeDOCX: {Version: 4, Text: 3},
	FileTypeDOC:  {Version: 3, Text: 2},
	// Presentations start above the number of text in the releases before them. Such a
	// release counts one that it cuts as text and stores that number, so the document
	// then counts as outdated.
	FileTypePPTX: {Version: 3, Text: 3},
	// Tables start above the number of text for the same reason.
	FileTypeCSV:  {Version: 4, Text: 4},
	FileTypeXLSX: {Version: 5, Text: 4},
	FileTypeEML:  {Version: 4, Text: 4},
	FileTypeODT:  {Version: 4, Text: 4},
	FileTypeODS:  {Version: 5, Text: 4},
	// A picture has no text of its own. The text is that of the recognition, joined as for a scanned PDF, also in the
	// releases before pictures. They cut it as plain text, so pictures start above the number of text too.
	FileTypePNG:  {Version: 4, Text: 1},
	FileTypeJPEG: {Version: 4, Text: 1},
	FileTypeTIFF: {Version: 4, Text: 1},
}

// CurrentRules returns the numbers for a file type. As in New, any other type
// counts as text. The empty type is that of a text sent without a file: nothing
// extracts it, so it stays the same under every number.
func CurrentRules(ft FileType) Rules {
	rules, ok := currentRules[ft]
	if !ok {
		rules = currentRules[FileTypeText]
	}
	if ft == "" {
		rules.Text = 1
	}
	return rules
}

// KnownType reports whether this release has rules for a stored file type. A later
// release can have stored another one. The empty type is that of a text sent without a file.
func KnownType(ft FileType) bool {
	_, ok := currentRules[ft]
	return ok || ft == ""
}

// ReadAs returns the type whose rules hold today for a stored file. Earlier releases stored
// tables and messages as plain text, so a file of type text with such a name is behind their rules.
func ReadAs(ft FileType, fileName string) FileType {
	named := extensionTypes[strings.ToLower(filepath.Ext(fileName))]
	if ft == FileTypeText && (named == FileTypeCSV || named == FileTypeEML) {
		return named
	}
	return ft
}

// HasReplacedLetters reports whether a stored text can come from a file with bytes
// that are not UTF-8. Up to 0.9.2 they became U+FFFD. Now such a file is refused or
// read as windows-1252, and the number of the type did not rise with this change.
func HasReplacedLetters(ft FileType, text string) bool {
	return ft == FileTypeText && strings.ContainsRune(text, utf8.RuneError)
}

// RulesVersion returns the current number for a file type.
func RulesVersion(ft FileType) int { return CurrentRules(ft).Version }
