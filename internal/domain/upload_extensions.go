package domain

import (
	"slices"
	"strings"
)

// UploadExtensions lists the file extensions that the service takes, in lower
// case with the dot. The server, the folder program and the MCP server share
// this list. The extractor also needs the type of a new extension, and the MCP
// tool names each one in its description; their tests fail without that.
var UploadExtensions = []string{".pdf", ".docx", ".doc", ".pptx", ".xlsx", ".txt", ".md", ".markdown", ".html", ".htm", ".csv", ".tsv", ".eml", ".odt", ".ods"}

// PictureExtensions lists the file extensions of pictures of pages, in lower case with the dot. The server takes them only
// when text recognition is on. They are not in UploadExtensions: the folder program and the MCP server leave out pictures,
// because most pictures in a folder are not pages.
var PictureExtensions = []string{".png", ".jpg", ".jpeg", ".tif", ".tiff"}

// PictureFormatNames returns PictureExtensions without their dots, as in "png", "tiff".
func PictureFormatNames() []string {
	names := make([]string, len(PictureExtensions))
	for i, extension := range PictureExtensions {
		names[i] = strings.TrimPrefix(extension, ".")
	}
	return names
}

// encodedExtensions are those of the files for which a caller can name an encoding.
var encodedExtensions = []string{".txt", ".md", ".markdown", ".csv", ".tsv"}

// IsEncodedExtension reports whether a caller can name the encoding of a file with an
// extension, which has its dot and any case.
func IsEncodedExtension(extension string) bool {
	return slices.Contains(encodedExtensions, strings.ToLower(extension))
}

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
