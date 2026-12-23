package extractor

// rulesVersions numbers the rules that turn a file of each type into the text of
// its chunks: the parser, the reading of OCR results, and the cleaning and
// splitting in the chunker. Raise the number of every type whose text a change
// alters, and name the type in the changelog. HTML and Markdown are FileTypeText.
var rulesVersions = map[FileType]int{
	FileTypeText: 1,
	FileTypePDF:  1,
	FileTypeDOCX: 3,
	FileTypeDOC:  2,
}

// RulesVersion returns the number of the current rules for a file type. As in
// New, any other type, such as that of a text sent without a file, counts as text.
func RulesVersion(ft FileType) int {
	if version, ok := rulesVersions[ft]; ok {
		return version
	}
	return rulesVersions[FileTypeText]
}
