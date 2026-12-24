package domain

import (
	"slices"
	"strings"
)

// UploadExtensions lists the file extensions that the service takes, in lower
// case with the dot. The server, the folder program and the MCP server share
// this list. The extractor also needs the type of a new extension, and the MCP
// tool names each one in its description; their tests fail without that.
var UploadExtensions = []string{".pdf", ".docx", ".doc", ".pptx", ".txt", ".md", ".markdown", ".html", ".htm", ".csv", ".tsv"}

// IsUploadExtension reports whether an extension, with its dot and in any case,
// is one of UploadExtensions.
func IsUploadExtension(extension string) bool {
	return slices.Contains(UploadExtensions, strings.ToLower(extension))
}

// IsTableExtension reports whether an extension, with its dot and in any case, is one of a table.
func IsTableExtension(extension string) bool {
	return strings.EqualFold(extension, ".csv") || strings.EqualFold(extension, ".tsv")
}

// UploadFormatNames returns UploadExtensions without their dots, as in "pdf", "docx".
func UploadFormatNames() []string {
	names := make([]string, len(UploadExtensions))
	for i, extension := range UploadExtensions {
		names[i] = strings.TrimPrefix(extension, ".")
	}
	return names
}

// UploadExtensionsText names the extensions in a sentence, as in "pdf, docx or tsv".
func UploadExtensionsText() string {
	names := UploadFormatNames()
	return strings.Join(names[:len(names)-1], ", ") + " or " + names[len(names)-1]
}
