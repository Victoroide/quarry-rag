package extractor

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
)

// The limits of a picture of a page. Text recognition decodes the picture, and a file of a few kilobytes can need
// gigabytes of memory, so the size comes from the header and is checked before the file is stored.
const (
	// MaxPicturePixels is the most pixels, width times height, that a picture may have. It covers a page of 600 dots per
	// inch and a telephone with 48 million pixels.
	MaxPicturePixels = 50_000_000
	// MaxPictureSide is the most pixels on one side of a picture.
	MaxPictureSide = 10_000

	// pictureHeaderBytes is how far into a JPEG file its frame header is looked for. Metadata comes before the frame, and
	// a color profile for print or the depth map of a telephone can have several megabytes.
	pictureHeaderBytes = 16 << 20
	// maxTIFFDirectories is how many directories of a TIFF file are followed. A file with more is refused, whatever the
	// number is.
	maxTIFFDirectories = 64
	// maxTIFFEntries is the most entries that the first directory of a TIFF file may have. Files of scanners have less
	// than a hundred.
	maxTIFFEntries = 1024
)

// Pictures that cannot be read have stable identities. All of them are about the header: no picture is ever decoded.
var (
	// ErrPictureUnreadable is for a picture whose header is cut off, does not say its size, or does not follow its format.
	ErrPictureUnreadable = errors.New("extractor: the header of the picture cannot be read")
	// ErrPictureTooLarge is for a picture with more pixels, or more on one side, than the limits allow.
	ErrPictureTooLarge = errors.New("extractor: the picture is larger than the limits")
	// ErrPicturePages is for a TIFF file with more than one directory, which are pages.
	ErrPicturePages = errors.New("extractor: the picture has more than one page")
	// ErrBigTIFF is for a TIFF file with 64-bit offsets.
	ErrBigTIFF = fmt.Errorf("%w: BigTIFF file", ErrUnsupportedType)
)

// PictureInfo is what the header of a picture says.
type PictureInfo struct {
	Type          FileType
	Width, Height int
	// Pages is the number of directories of a TIFF file, at most one more than the directories that are followed, and 1
	// for every other picture.
	Pages int
}

var (
	pngSignature  = []byte("\x89PNG\r\n\x1a\n")
	jpegSignature = []byte{0xff, 0xd8, 0xff}
)

// sniffPicture returns the picture type that the first bytes of a file say, or an empty type. It does not read the
// header, so a file of a type that it names can still be refused by ReadPicture. A TIFF file with 64-bit offsets is
// named too, so that its refusal says what it is.
func sniffPicture(data []byte) FileType {
	switch {
	case bytes.HasPrefix(data, pngSignature):
		return FileTypePNG
	case bytes.HasPrefix(data, jpegSignature):
		return FileTypeJPEG
	}
	if order, magic := tiffHeader(data); order != nil && (magic == 42 || magic == 43) {
		return FileTypeTIFF
	}
	return ""
}

// ReadPicture returns the size of a picture from its header, and refuses a picture that the service does not read:
// one that is too large, a TIFF file with several pages, a BigTIFF file or a header that it cannot understand.
// Its work and the bytes that it looks at have a bound that no number in the file changes, and it allocates nothing.
func ReadPicture(data []byte) (PictureInfo, error) {
	switch sniffPicture(data) {
	case FileTypePNG:
		return readPNG(data)
	case FileTypeJPEG:
		return readJPEG(data)
	case FileTypeTIFF:
		return readTIFF(data)
	}
	return PictureInfo{}, ErrUnsupportedType
}

// checkPicture applies the limits to what a header said.
func checkPicture(ft FileType, width, height int64, pages int) (PictureInfo, error) {
	info := PictureInfo{Type: ft, Width: int(min(width, math.MaxInt32)), Height: int(min(height, math.MaxInt32)), Pages: pages}
	switch {
	case width < 1 || height < 1:
		return PictureInfo{}, ErrPictureUnreadable
	case pages > 1:
		return info, ErrPicturePages
	case width > MaxPictureSide || height > MaxPictureSide || width*height > MaxPicturePixels:
		return info, ErrPictureTooLarge
	}
	return info, nil
}

// readPNG reads the first chunk, which must be the header chunk of 13 bytes.
func readPNG(data []byte) (PictureInfo, error) {
	const headerEnd = 8 + 4 + 4 + 8 // The signature, the length and name of the chunk, and the width and the height.
	if len(data) < headerEnd || binary.BigEndian.Uint32(data[8:]) != 13 || string(data[12:16]) != "IHDR" {
		return PictureInfo{}, ErrPictureUnreadable
	}
	return checkPicture(FileTypePNG, int64(binary.BigEndian.Uint32(data[16:])), int64(binary.BigEndian.Uint32(data[20:])), 1)
}

// readJPEG goes from segment to segment, by their lengths, until the first frame header. It reads no entropy-coded
// data: a file where a scan comes before a frame is not one that it understands.
func readJPEG(data []byte) (PictureInfo, error) {
	window := data[:min(len(data), pictureHeaderBytes)]
	for i := 2; i < len(window); {
		if window[i] != 0xff {
			return PictureInfo{}, ErrPictureUnreadable
		}
		for i < len(window) && window[i] == 0xff {
			i++ // Fill bytes.
		}
		if i >= len(window) {
			break
		}
		marker := window[i]
		i++
		switch {
		case marker == 0x01 || marker >= 0xd0 && marker <= 0xd7:
			continue // Markers without a length.
		case marker == 0x00 || marker >= 0xd8 && marker <= 0xda:
			return PictureInfo{}, ErrPictureUnreadable // Not a segment, another start, the end, or a scan before the frame.
		}
		if i+2 > len(window) {
			break
		}
		length := int(binary.BigEndian.Uint16(window[i:]))
		if isFrameMarker(marker) {
			// The length, the precision, the height, the width and the number of components.
			if length < 8 || i+8 > len(window) || window[i+7] == 0 || length < 8+3*int(window[i+7]) {
				return PictureInfo{}, ErrPictureUnreadable
			}
			// A height of 0 is left to a later marker, which the service does not follow.
			return checkPicture(FileTypeJPEG, int64(binary.BigEndian.Uint16(window[i+5:])), int64(binary.BigEndian.Uint16(window[i+3:])), 1)
		}
		if length < 2 {
			return PictureInfo{}, ErrPictureUnreadable
		}
		i += length
	}
	return PictureInfo{}, ErrPictureUnreadable
}

// isFrameMarker reports whether a marker starts a frame: every one from 0xC0 to 0xCF except the tables of Huffman
// coding and arithmetic coding, and the marker that is reserved.
func isFrameMarker(marker byte) bool {
	return marker >= 0xc0 && marker <= 0xcf && marker != 0xc4 && marker != 0xc8 && marker != 0xcc
}

// tiffHeader returns the byte order of a TIFF file and the number that follows it, or nil without a header.
func tiffHeader(data []byte) (order binary.ByteOrder, magic uint16) {
	if len(data) < 4 {
		return nil, 0
	}
	switch {
	case data[0] == 'I' && data[1] == 'I':
		return binary.LittleEndian, binary.LittleEndian.Uint16(data[2:])
	case data[0] == 'M' && data[1] == 'M':
		return binary.BigEndian, binary.BigEndian.Uint16(data[2:])
	}
	return nil, 0
}

// readTIFF counts the directories of a file by their links, up to a bound, and reads the size, and the size of the tiles,
// from the first one. It ends at a link that goes back to a directory that it has seen. The first directory has an offset
// of 8 or more.
func readTIFF(data []byte) (PictureInfo, error) {
	order, magic := tiffHeader(data)
	switch {
	case order == nil:
		return PictureInfo{}, ErrPictureUnreadable
	case magic == 43:
		return PictureInfo{}, ErrBigTIFF
	case len(data) < 8:
		return PictureInfo{}, ErrPictureUnreadable
	}
	var seen [maxTIFFDirectories]uint32
	var width, height, tileWidth, tileHeight int64
	pages := 0
	for next := order.Uint32(data[4:]); next != 0; {
		if pages == maxTIFFDirectories {
			return PictureInfo{Type: FileTypeTIFF, Pages: pages + 1}, ErrPicturePages
		}
		if next < 8 || slices.Contains(seen[:pages], next) {
			return PictureInfo{}, ErrPictureUnreadable
		}
		at := int64(next)
		if at+2 > int64(len(data)) {
			return PictureInfo{}, ErrPictureUnreadable
		}
		entries := int64(order.Uint16(data[at:]))
		end := at + 2 + 12*entries
		if entries == 0 || end+4 > int64(len(data)) || pages == 0 && entries > maxTIFFEntries {
			return PictureInfo{}, ErrPictureUnreadable
		}
		if pages == 0 {
			width, height, tileWidth, tileHeight = tiffSize(order, data[at+2:end])
		}
		seen[pages] = next
		pages++
		next = order.Uint32(data[end:])
	}
	if pages == 0 {
		return PictureInfo{}, ErrPictureUnreadable
	}
	// A file of tiles has both sizes. A decoder can ask for the memory of a tile, which the size of the picture does not bound.
	if (tileWidth != 0 || tileHeight != 0) && (tileWidth < 1 || tileHeight < 1) {
		return PictureInfo{}, ErrPictureUnreadable
	}
	info, err := checkPicture(FileTypeTIFF, width, height, pages)
	if err == nil && (tileWidth > MaxPictureSide || tileHeight > MaxPictureSide || tileWidth*tileHeight > MaxPicturePixels) {
		err = ErrPictureTooLarge
	}
	return info, err
}

// tiffSize returns what the entries of a directory say about the picture: its width and height, and the width and height
// of its tiles. A size is 0 where the entry is missing, which is right for tiles, and -1 where the entry is not one number
// of the type SHORT or LONG, or is 0. The first entry for a tag counts.
func tiffSize(order binary.ByteOrder, entries []byte) (width, height, tileWidth, tileHeight int64) {
	const (
		tagWidth, tagHeight         = 256, 257
		tagTileWidth, tagTileHeight = 322, 323
		typeShort, typeLong         = 3, 4
	)
	type size struct {
		value int64
		seen  bool
	}
	var sizes [4]size
	for ; len(entries) >= 12; entries = entries[12:] {
		tag, kind := order.Uint16(entries), order.Uint16(entries[2:])
		var found *size
		switch tag {
		case tagWidth:
			found = &sizes[0]
		case tagHeight:
			found = &sizes[1]
		case tagTileWidth:
			found = &sizes[2]
		case tagTileHeight:
			found = &sizes[3]
		default:
			continue
		}
		if found.seen {
			continue
		}
		value := int64(-1)
		if order.Uint32(entries[4:]) == 1 {
			switch kind {
			case typeShort:
				value = int64(order.Uint16(entries[8:]))
			case typeLong:
				value = int64(order.Uint32(entries[8:]))
			}
		}
		if (tag == tagTileWidth || tag == tagTileHeight) && value == 0 {
			value = -1 // A tile of no size is not an absent one.
		}
		*found = size{value, true}
	}
	return sizes[0].value, sizes[1].value, sizes[2].value, sizes[3].value
}

// pictureExtractor stands for a picture where an extractor is asked for. A picture has no text of its own: text
// recognition reads it.
type pictureExtractor struct{ ft FileType }

func (e pictureExtractor) Extract(context.Context, io.Reader) (string, error) {
	return "", fmt.Errorf("%w: a picture is read by text recognition", ErrUnsupportedType)
}

func (e pictureExtractor) Type() FileType { return e.ft }
