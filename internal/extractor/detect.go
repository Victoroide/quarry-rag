package extractor

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// Content verification and extraction failures have stable identities.
var (
	ErrTypeMismatch    = errors.New("extractor: file extension does not match content")
	ErrUnsupportedType = errors.New("extractor: unsupported file type")
	ErrNoText          = errors.New("extractor: no readable text found")
)

// extensionTypes holds the type that each extension of domain.UploadExtensions
// stands for. A file with another extension is judged by its content alone.
var extensionTypes = map[string]FileType{
	".pdf": FileTypePDF, ".docx": FileTypeDOCX, ".doc": FileTypeDOC, ".pptx": FileTypePPTX, ".xlsx": FileTypeXLSX,
	".txt": FileTypeText, ".md": FileTypeText, ".markdown": FileTypeText, ".html": FileTypeText, ".htm": FileTypeText,
	".csv": FileTypeCSV, ".tsv": FileTypeCSV,
	".eml": FileTypeEML, ".odt": FileTypeODT, ".ods": FileTypeODS,
}

// pictureExtensionTypes holds the type that each extension of domain.PictureExtensions stands for. The server takes
// these extensions only with text recognition, which the caller of this package knows and it does not.
var pictureExtensionTypes = map[string]FileType{
	".png": FileTypePNG, ".jpg": FileTypeJPEG, ".jpeg": FileTypeJPEG, ".tif": FileTypeTIFF, ".tiff": FileTypeTIFF,
}

// otherOfficeFiles are presentations and workbooks of other kinds than .pptx and .xlsx, which
// the service refuses by name.
var otherOfficeFiles = map[string]struct{}{
	".pptm": {}, ".ppsx": {}, ".ppsm": {}, ".potx": {}, ".potm": {},
	".xlsm": {}, ".xlsb": {}, ".xltx": {}, ".xltm": {}, ".xlam": {},
}

// CodedFormat names a kind of file that is text to the eye but whose stored text is of no use,
// because control codes, encoded pictures or many messages make up most of it.
type CodedFormat string

// The formats that the service refuses before it stores anything.
const (
	CodedRTF         CodedFormat = "rtf"
	CodedPostScript  CodedFormat = "postscript"
	CodedWebArchive  CodedFormat = "web archive"
	CodedMailbox     CodedFormat = "mailbox"
	CodedOldWorkbook CodedFormat = "xls"
	CodedFlatODF     CodedFormat = "flat opendocument"
)

// codedFileNames are the extensions that the service refuses by name when the content is text or
// is not known. A PDF or Office file with such a name is read as what it is.
var codedFileNames = map[string]CodedFormat{
	".mht": CodedWebArchive, ".mhtml": CodedWebArchive,
	".mbox": CodedMailbox,
	".xls":  CodedOldWorkbook,
	".fodt": CodedFlatODF, ".fods": CodedFlatODF,
}

// CodedFileError reports a file of a coded format. It is an unsupported type that names the format,
// so that the answer can say what to do instead.
type CodedFileError struct {
	Format CodedFormat
}

func (e *CodedFileError) Error() string {
	return fmt.Sprintf("%s: %s file", ErrUnsupportedType.Error(), e.Format)
}

// Is makes a coded file an unsupported type.
func (e *CodedFileError) Is(target error) bool { return target == ErrUnsupportedType }

// codedContent returns the format of a file that starts as RTF or PostScript does, whatever its
// name is. A byte order mark, blank lines and the Ctrl-D of print drivers before the signature are
// skipped within the first 1,024 bytes, so a text that only mentions it later stays text.
// A print job can have PJL lines, which no text starts with, in front of PostScript.
func codedContent(data []byte) CodedFormat {
	head := data[:min(len(data), 1024)]
	if bytes.HasPrefix(head, []byte{0xc5, 0xd0, 0xd3, 0xc6}) {
		return CodedPostScript // The header of an EPS file with a preview.
	}
	head = bytes.TrimPrefix(head, []byte{0xef, 0xbb, 0xbf})
	head = bytes.TrimLeft(head, " \t\r\n\f\v\x04")
	switch {
	case bytes.HasPrefix(head, []byte(`{\rtf`)):
		return CodedRTF
	case bytes.HasPrefix(head, []byte("%!PS")),
		bytes.HasPrefix(head, []byte("\x1b%-12345X")) && bytes.Contains(data, []byte("%!PS")):
		return CodedPostScript
	}
	return ""
}

// InvalidTextError reports a text file that has a byte which is not UTF-8, or not of
// the encoding in which a page is read. It names
// the position of that byte and never repeats any content of the file.
type InvalidTextError struct {
	// Offset is the zero-based position of the first byte that is not valid, counted
	// from the start of the file, including a byte order mark.
	Offset int64
	// Declared names the encoding that a page declares instead of UTF-8, or is empty.
	Declared string
	// Named is the encoding that the caller named instead of UTF-8, or is empty.
	Named string
	// Page is true for an HTML page without a declared encoding, which no form field can name.
	Page bool
}

func (e *InvalidTextError) Error() string {
	if e.Declared != "" {
		return fmt.Sprintf("extractor: page that declares %s has a byte that cannot be read at %d", e.Declared, e.Offset)
	}
	if e.Named != "" {
		return fmt.Sprintf("extractor: text named as %s has a byte that cannot be read at %d", e.Named, e.Offset)
	}
	return fmt.Sprintf("extractor: text is not valid UTF-8 at byte %d", e.Offset)
}

// Is makes a text that is not UTF-8 an unsupported type, as it was before it named a position.
func (e *InvalidTextError) Is(target error) bool { return target == ErrUnsupportedType }

// Sniff identifies a supported format from its content, or returns an empty type.
func Sniff(data []byte) FileType {
	var work uint64
	ft, _ := sniff(context.Background(), data, &work)
	return ft
}

// errNULInSample is the reason of a file without a known signature that has a NUL character in its first 8 KiB.
var errNULInSample = fmt.Errorf("%w: the file has a NUL character", ErrUnsupportedType)

// sniff is Sniff with the reason why a file has no supported format.
func sniff(ctx context.Context, data []byte, docxWork *uint64) (FileType, error) {
	if bytes.HasPrefix(data, []byte("%PDF-")) {
		return FileTypePDF, nil
	}
	// Before the search for a PDF header in the first kilobyte, which a picture can hold in its metadata.
	if ft := sniffPicture(data); ft != "" {
		return ft, nil
	}
	if bytes.HasPrefix(data, []byte("PK\x03\x04")) {
		zr, err := openDOCXPackage(data)
		if err == nil {
			if docxPart(zr, docxDefaultMainPart) != nil {
				return FileTypeDOCX, nil
			}
			if ft := odfFileType(zr); ft != "" {
				return ft, nil
			}
			main, err := docxRelatedMainPart(ctx, docxPart(zr, docxPackageRelationships), docxWork)
			if err == nil && main != "" {
				if ft := officeFileType(ctx, docxPart(zr, main)); ft != "" {
					return ft, nil
				}
			}
		}
		return "", ErrUnsupportedType
	}
	if bytes.HasPrefix(data, []byte{0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1}) {
		return sniffCompoundFile(data)
	}
	if format := codedContent(data); format != "" {
		return "", &CodedFileError{Format: format}
	}
	isText, invalidAt := checkSample(data)
	// Text can quote a PDF header, so a later one counts only in a file that is
	// not text or that also ends as a PDF does.
	if bytes.Contains(data[:min(len(data), 1024)], []byte("%PDF-")) && (!isText || endsAsPDF(data)) {
		return FileTypePDF, nil
	}
	if bytes.HasPrefix(data, []byte{0xff, 0xfe}) || bytes.HasPrefix(data, []byte{0xfe, 0xff}) {
		return FileTypeText, nil
	}
	if isText {
		return FileTypeText, nil
	}
	if invalidAt >= 0 {
		return "", &InvalidTextError{Offset: int64(invalidAt)}
	}
	if len(data) > 0 {
		return "", errNULInSample
	}
	return "", ErrUnsupportedType
}

// checkSample reports whether the first 8 KiB are valid UTF-8 without NUL. If the
// sample has no NUL and is not valid UTF-8, it also returns the position of the first
// byte that is not.
// A letter that the sample ends in counts as whole when the file holds all of it.
// The rest of a text file is read by the decoder of the text extractor.
func checkSample(data []byte) (ok bool, invalidAt int) {
	sample := data[:min(len(data), 8<<10)]
	cut := len(data) > len(sample)
	if cut {
		for len(sample) > 0 && !utf8.RuneStart(data[len(sample)]) {
			sample = sample[:len(sample)-1]
		}
	}
	if bytes.IndexByte(sample, 0) >= 0 {
		return false, -1
	}
	if at := firstInvalidUTF8(sample); at >= 0 {
		return false, at
	}
	if cut && len(sample) < 8<<10 {
		r, size := utf8.DecodeRune(data[len(sample):])
		if r == utf8.RuneError && size == 1 {
			return false, len(sample)
		}
		if end := len(sample) + size; end <= 8<<10 {
			return false, end // only bytes that cannot start a letter follow
		}
	}
	return len(sample) > 0, -1
}

// firstInvalidUTF8 returns the position of the first byte of p that is not valid
// UTF-8, or -1.
func firstInvalidUTF8(p []byte) int {
	for i := 0; i < len(p); {
		if p[i] < utf8.RuneSelf {
			i++
			continue
		}
		r, size := utf8.DecodeRune(p[i:])
		if r == utf8.RuneError && size == 1 {
			return i
		}
		i += size
	}
	return -1
}

// endsAsPDF reports whether the last 1,024 bytes end with the PDF end-of-file
// marker, ignoring PDF white space after it.
func endsAsPDF(data []byte) bool {
	tail := data[max(0, len(data)-1024):]
	return bytes.HasSuffix(bytes.TrimRight(tail, "\x00\t\n\f\r "), []byte("%%EOF"))
}

// sniffCompoundFile returns ErrEncryptedDocument for a protected package, in which
// Office stores the encrypted file as one stream. A DOC file can contain such a
// package as an object, so its own stream counts first. Only allocation tables and
// directory records are read, without traversing storage trees.
func sniffCompoundFile(data []byte) (FileType, error) {
	if len(data) < 512 {
		return "", ErrUnsupportedType
	}
	shift := binary.LittleEndian.Uint16(data[30:])
	if shift != 9 && shift != 12 {
		return "", ErrUnsupportedType
	}
	sectorWidth := uint32(1) << shift
	sectorSize := int(sectorWidth)
	sectorCount := len(data)/sectorSize - 1
	sector := func(id uint32) []byte {
		if uint64(id) >= uint64(max(sectorCount, 0)) {
			return nil
		}
		start := (int(id) + 1) * sectorSize
		return data[start : start+sectorSize]
	}
	fatCount := binary.LittleEndian.Uint32(data[44:])
	if fatCount == 0 || uint64(fatCount) > uint64(max(sectorCount, 0)) {
		return "", ErrUnsupportedType
	}
	fatSectors := make([]uint32, 0)
	addFAT := func(table []byte) bool {
		for i := 0; i < len(table) && uint64(len(fatSectors)) < uint64(fatCount); i += 4 {
			id := binary.LittleEndian.Uint32(table[i:])
			if id == 0xffffffff {
				continue
			}
			if sector(id) == nil {
				return false
			}
			fatSectors = append(fatSectors, id)
		}
		return true
	}
	if !addFAT(data[76:512]) {
		return "", ErrUnsupportedType
	}
	difat := binary.LittleEndian.Uint32(data[68:])
	difatCount := binary.LittleEndian.Uint32(data[72:])
	if uint64(difatCount) > uint64(max(sectorCount, 0)) {
		return "", ErrUnsupportedType
	}
	seen := make(map[uint32]bool)
	for i := uint32(0); uint64(len(fatSectors)) < uint64(fatCount) && i < difatCount; i++ {
		part := sector(difat)
		if part == nil || seen[difat] {
			return "", ErrUnsupportedType
		}
		seen[difat] = true
		if !addFAT(part[:sectorSize-4]) {
			return "", ErrUnsupportedType
		}
		difat = binary.LittleEndian.Uint32(part[sectorSize-4:])
	}
	if uint64(len(fatSectors)) != uint64(fatCount) {
		return "", ErrUnsupportedType
	}
	directory := binary.LittleEndian.Uint32(data[48:])
	clear(seen)
	protected := false
	for directory != 0xfffffffe {
		part := sector(directory)
		if part == nil || seen[directory] {
			return "", ErrUnsupportedType
		}
		seen[directory] = true
		for offset := 0; offset < sectorSize; offset += 128 {
			entry := part[offset : offset+128]
			if isDirectoryStream(entry, "WordDocument") {
				return FileTypeDOC, nil
			}
			protected = protected || isDirectoryStream(entry, "EncryptedPackage")
		}
		fatIndex := uint64(directory) / uint64(sectorWidth/4)
		if fatIndex >= uint64(len(fatSectors)) {
			return "", ErrUnsupportedType
		}
		fat := sector(fatSectors[fatIndex])
		directory = binary.LittleEndian.Uint32(fat[int(directory)%(sectorSize/4)*4:])
	}
	if protected {
		return "", ErrEncryptedDocument
	}
	return "", ErrUnsupportedType
}

// isDirectoryStream reports whether a directory record is a stream with an ASCII
// name, which the record stores in UTF-16 with a terminator.
func isDirectoryStream(entry []byte, name string) bool {
	if entry[66] != 2 || int(binary.LittleEndian.Uint16(entry[64:])) != 2*len(name)+2 {
		return false
	}
	for i := range len(name) {
		if entry[2*i] != name[i] || entry[2*i+1] != 0 {
			return false
		}
	}
	return entry[2*len(name)] == 0 && entry[2*len(name)+1] == 0
}

// Resolve reconciles a filename extension with the detected content format.
func Resolve(filename string, data []byte) (FileType, error) {
	return ResolveContext(context.Background(), filename, data)
}

// ResolveContext verifies content while preserving cancellation during package reads.
func ResolveContext(ctx context.Context, filename string, data []byte) (FileType, error) {
	ft, _, _, err := resolve(ctx, filename, data)
	return ft, err
}

type docxDetectionWorkKey struct{}

func docxDetectionWork(ctx context.Context) uint64 {
	work, _ := ctx.Value(docxDetectionWorkKey{}).(uint64)
	return work
}

func withDOCXDetectionWork(ctx context.Context, work uint64) context.Context {
	if work == 0 {
		return ctx
	}
	return context.WithValue(ctx, docxDetectionWorkKey{}, work)
}

// ResolveForExtraction verifies the format and returns an extraction context
// that carries XML work already performed while identifying a renamed DOCX main part,
// the encoding that a page declares and the separator that the name of a table tells.
func ResolveForExtraction(ctx context.Context, filename string, data []byte) (FileType, context.Context, error) {
	ft, work, enc, err := resolve(ctx, filename, data)
	ctx = withTextEncoding(withDOCXDetectionWork(ctx, work), enc)
	if strings.EqualFold(filepath.Ext(filename), ".tsv") {
		ctx = context.WithValue(ctx, tabSeparatedKey{}, true)
	}
	return ft, ctx, err
}

func resolve(ctx context.Context, filename string, data []byte) (FileType, uint64, textEncoding, error) {
	if err := ctx.Err(); err != nil {
		return "", 0, textEncoding{}, err
	}
	var work uint64
	sniffed, sniffErr := sniff(ctx, data, &work)
	if err := ctx.Err(); err != nil {
		return "", 0, textEncoding{}, err
	}
	enc := pageEncoding(filename, data)
	var invalid *InvalidTextError
	if errors.As(sniffErr, &invalid) {
		switch {
		case enc.legacy:
			sniffed, sniffErr = FileTypeText, nil
		case enc.declared != "":
			sniffErr = &InvalidTextError{Offset: invalid.Offset, Declared: enc.declared}
		case isPage(filename) && !hasByteOrderMark(data):
			sniffErr = &InvalidTextError{Offset: invalid.Offset, Page: true}
		}
	}
	ext := strings.ToLower(filepath.Ext(filename))
	if errors.Is(sniffErr, errNULInSample) && extensionTypes[ext] == FileTypeCSV {
		sniffErr = nulInTable(string(data[:bytes.IndexByte(data, 0)])) // Its name says what the file should be.
	}
	if format, coded := codedFileNames[ext]; coded && len(data) > 0 && !errors.As(sniffErr, new(*CodedFileError)) &&
		(sniffed == FileTypeText || errors.Is(sniffErr, ErrUnsupportedType)) {
		return "", 0, textEncoding{}, &CodedFileError{Format: format} // The name tells more than a byte that is not text.
	}
	if extensionTypes[ext] == FileTypeEML && (sniffed == FileTypeText || invalid != nil || errors.Is(sniffErr, errNULInSample)) {
		// Only its name tells a message from a text, and its parts can have any character set.
		sniffed, sniffErr = FileTypeEML, nil
	}
	if sniffErr != nil {
		return "", 0, textEncoding{}, sniffErr
	}
	if _, other := otherOfficeFiles[ext]; other {
		return "", 0, textEncoding{}, ErrUnsupportedType
	}
	extension := extensionTypes[ext]
	if extension == "" {
		extension = pictureExtensionTypes[ext]
	}
	if extension == FileTypeCSV && sniffed == FileTypeText {
		sniffed = FileTypeCSV // The content of a table is text, so its name decides.
	}
	if extension != "" && extension != sniffed {
		return "", 0, textEncoding{}, fmt.Errorf("%w: %s", ErrTypeMismatch, filename)
	}
	return sniffed, work, enc, nil
}
