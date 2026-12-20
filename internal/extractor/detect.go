package extractor

import (
	"archive/zip"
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

// Sniff identifies a supported format from its content, or returns an empty type.
func Sniff(data []byte) FileType {
	var work uint64
	return sniff(context.Background(), data, &work)
}

func sniff(ctx context.Context, data []byte, docxWork *uint64) FileType {
	if bytes.HasPrefix(data, []byte("%PDF-")) {
		return FileTypePDF
	}
	if bytes.HasPrefix(data, []byte("PK\x03\x04")) {
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err == nil {
			if docxPart(zr, docxDefaultMainPart) != nil {
				return FileTypeDOCX
			}
			main, err := docxRelatedMainPart(ctx, docxPart(zr, docxPackageRelationships), docxWork)
			if err == nil && main != "" {
				return FileTypeDOCX
			}
		}
		return ""
	}
	if bytes.HasPrefix(data, []byte{0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1}) {
		if sniffWordDocument(data) {
			return FileTypeDOC
		}
		return ""
	}
	isText := sampleIsText(data)
	// Text can quote a PDF header, so a later one counts only in a file that is
	// not text or that also ends as a PDF does.
	if bytes.Contains(data[:min(len(data), 1024)], []byte("%PDF-")) && (!isText || endsAsPDF(data)) {
		return FileTypePDF
	}
	if bytes.HasPrefix(data, []byte{0xff, 0xfe}) || bytes.HasPrefix(data, []byte{0xfe, 0xff}) {
		return FileTypeText
	}
	if isText {
		return FileTypeText
	}
	return ""
}

// sampleIsText reports whether the first 8 KiB are valid UTF-8 without NUL.
func sampleIsText(data []byte) bool {
	sample := data[:min(len(data), 8<<10)]
	if len(data) > len(sample) {
		end := len(sample)
		for len(sample) > 0 && !utf8.RuneStart(data[len(sample)]) {
			sample = sample[:len(sample)-1]
		}
		if len(sample) < end {
			if _, size := utf8.DecodeRune(data[len(sample):]); size == 1 {
				return false
			}
		}
	}
	return len(sample) > 0 && !bytes.ContainsRune(sample, 0) && utf8.Valid(sample)
}

// endsAsPDF reports whether the last 1,024 bytes end with the PDF end-of-file
// marker, ignoring PDF white space after it.
func endsAsPDF(data []byte) bool {
	tail := data[max(0, len(data)-1024):]
	return bytes.HasSuffix(bytes.TrimRight(tail, "\x00\t\n\f\r "), []byte("%%EOF"))
}

// Read only allocation tables and directory records, without traversing storage trees.
func sniffWordDocument(data []byte) bool {
	if len(data) < 512 {
		return false
	}
	shift := binary.LittleEndian.Uint16(data[30:])
	if shift != 9 && shift != 12 {
		return false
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
		return false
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
		return false
	}
	difat := binary.LittleEndian.Uint32(data[68:])
	difatCount := binary.LittleEndian.Uint32(data[72:])
	if uint64(difatCount) > uint64(max(sectorCount, 0)) {
		return false
	}
	seen := make(map[uint32]bool)
	for i := uint32(0); uint64(len(fatSectors)) < uint64(fatCount) && i < difatCount; i++ {
		part := sector(difat)
		if part == nil || seen[difat] {
			return false
		}
		seen[difat] = true
		if !addFAT(part[:sectorSize-4]) {
			return false
		}
		difat = binary.LittleEndian.Uint32(part[sectorSize-4:])
	}
	if uint64(len(fatSectors)) != uint64(fatCount) {
		return false
	}
	directory := binary.LittleEndian.Uint32(data[48:])
	clear(seen)
	for directory != 0xfffffffe {
		part := sector(directory)
		if part == nil || seen[directory] {
			return false
		}
		seen[directory] = true
		for offset := 0; offset < sectorSize; offset += 128 {
			entry := part[offset : offset+128]
			if entry[66] == 2 && binary.LittleEndian.Uint16(entry[64:]) == 26 && bytes.Equal(entry[:26], []byte("W\x00o\x00r\x00d\x00D\x00o\x00c\x00u\x00m\x00e\x00n\x00t\x00\x00\x00")) {
				return true
			}
		}
		fatIndex := uint64(directory) / uint64(sectorWidth/4)
		if fatIndex >= uint64(len(fatSectors)) {
			return false
		}
		fat := sector(fatSectors[fatIndex])
		directory = binary.LittleEndian.Uint32(fat[int(directory)%(sectorSize/4)*4:])
	}
	return false
}

// Resolve reconciles a filename extension with the detected content format.
func Resolve(filename string, data []byte) (FileType, error) {
	return ResolveContext(context.Background(), filename, data)
}

// ResolveContext verifies content while preserving cancellation during package reads.
func ResolveContext(ctx context.Context, filename string, data []byte) (FileType, error) {
	ft, _, err := resolve(ctx, filename, data)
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
// that carries XML work already performed while identifying a renamed DOCX main part.
func ResolveForExtraction(ctx context.Context, filename string, data []byte) (FileType, context.Context, error) {
	ft, work, err := resolve(ctx, filename, data)
	return ft, withDOCXDetectionWork(ctx, work), err
}

func resolve(ctx context.Context, filename string, data []byte) (FileType, uint64, error) {
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	var work uint64
	sniffed := sniff(ctx, data, &work)
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	if sniffed == "" {
		return "", 0, ErrUnsupportedType
	}
	var extension FileType
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".pdf":
		extension = FileTypePDF
	case ".docx":
		extension = FileTypeDOCX
	case ".doc":
		extension = FileTypeDOC
	case ".txt", ".md", ".markdown":
		extension = FileTypeText
	}
	if extension != "" && extension != sniffed {
		return "", 0, fmt.Errorf("%w: %s", ErrTypeMismatch, filename)
	}
	return sniffed, work, nil
}
