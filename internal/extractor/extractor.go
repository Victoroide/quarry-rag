// Package extractor provides text extraction from various file formats.
package extractor

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
)

// FileType identifies a supported file format.
type FileType string

// Supported document formats.
const (
	FileTypeText FileType = "text"
	FileTypePDF  FileType = "pdf"
	FileTypeDOCX FileType = "docx"
	FileTypeDOC  FileType = "doc"
	FileTypePPTX FileType = "pptx"
	FileTypeXLSX FileType = "xlsx"
	FileTypeCSV  FileType = "csv" // A table with any separator, also a .tsv file.
	FileTypeEML  FileType = "eml"
	// Pictures of pages. The server reads their size from the header and sends them to text recognition, as a scanned PDF.
	FileTypePNG  FileType = "png"
	FileTypeJPEG FileType = "jpeg"
	FileTypeTIFF FileType = "tiff"
)

// IsPicture reports whether a file type is a picture of a page.
func IsPicture(ft FileType) bool {
	return ft == FileTypePNG || ft == FileTypeJPEG || ft == FileTypeTIFF
}

// Extractor reads a file and returns its text content.
type Extractor interface {
	Extract(ctx context.Context, r io.Reader) (string, error)
	Type() FileType
}

// DetectFileType detects the file type from the filename extension.
// Returns an error if the extension is not supported.
func DetectFileType(filename string) (FileType, error) {
	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".pdf":
		return FileTypePDF, nil
	case ".docx":
		return FileTypeDOCX, nil
	case ".doc":
		return FileTypeDOC, nil
	case ".pptx":
		return FileTypePPTX, nil
	case ".xlsx":
		return FileTypeXLSX, nil
	case ".csv", ".tsv":
		return FileTypeCSV, nil
	case ".eml":
		return FileTypeEML, nil
	case ".odt":
		return FileTypeODT, nil
	case ".ods":
		return FileTypeODS, nil
	case ".png":
		return FileTypePNG, nil
	case ".jpg", ".jpeg":
		return FileTypeJPEG, nil
	case ".tif", ".tiff":
		return FileTypeTIFF, nil
	default:
		return "", fmt.Errorf("extractor: unsupported file extension %q", ext)
	}
}

// New returns the correct Extractor for the given FileType.
func New(ft FileType) Extractor {
	return NewWithDOCStories(ft, 0)
}

// NewWithDOCStories configures optional stories when extracting Word binary files.
func NewWithDOCStories(ft FileType, stories DOCStories) Extractor {
	return NewWithStories(ft, stories, 0)
}

// NewWithStories configures the optional stories of Word binary and Open XML
// files. A zero DOCX selection uses the DOCX defaults.
func NewWithStories(ft FileType, doc DOCStories, docx DOCXStories) Extractor {
	switch ft {
	case FileTypePDF:
		return &pdfExtractor{}
	case FileTypeDOCX:
		return NewDOCX(docx)
	case FileTypeDOC:
		return &docExtractor{stories: doc}
	case FileTypePPTX:
		return &pptxExtractor{}
	case FileTypeXLSX:
		return &xlsxExtractor{}
	case FileTypeCSV:
		return &csvExtractor{}
	case FileTypeEML:
		return &mailExtractor{}
	case FileTypeODT:
		return &odtExtractor{}
	case FileTypeODS:
		return &odsExtractor{}
	case FileTypePNG, FileTypeJPEG, FileTypeTIFF:
		return pictureExtractor{ft}
	case FileTypeText:
		return &textExtractor{}
	default:
		return &textExtractor{}
	}
}

// ContentTypeFromFileType returns the MIME content type for a FileType.
func ContentTypeFromFileType(ft FileType) string {
	switch ft {
	case FileTypeText:
		return "text/plain; charset=utf-8"
	case FileTypeCSV:
		return "text/csv; charset=utf-8"
	case FileTypeEML:
		return "message/rfc822"
	case FileTypeODT:
		return odfTextMimetype
	case FileTypeODS:
		return odfSpreadsheetMimetype
	case FileTypePDF:
		return "application/pdf"
	case FileTypePNG:
		return "image/png"
	case FileTypeJPEG:
		return "image/jpeg"
	case FileTypeTIFF:
		return "image/tiff"
	case FileTypeDOCX:
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case FileTypeDOC:
		return "application/msword"
	case FileTypeXLSX:
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	case FileTypePPTX:
		return "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	default:
		return "application/octet-stream"
	}
}
