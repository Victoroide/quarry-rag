package extractor

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/jpeg"
	"image/png"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

// pictures are made here with the standard library, and a TIFF file by a few lines of code.

// realPNG is a PNG file that the standard library wrote.
func realPNG(t testing.TB, width, height int) []byte {
	t.Helper()
	var out bytes.Buffer
	require.NoError(t, png.Encode(&out, image.NewGray(image.Rect(0, 0, width, height))))
	return out.Bytes()
}

// realJPEG is a JPEG file that the standard library wrote.
func realJPEG(t testing.TB, width, height int) []byte {
	t.Helper()
	var out bytes.Buffer
	require.NoError(t, jpeg.Encode(&out, image.NewGray(image.Rect(0, 0, width, height)), nil))
	return out.Bytes()
}

// pngHeader is the start of a PNG file for a size, which may be one that no file could have.
func pngHeader(width, height uint32) []byte {
	chunk := append([]byte("IHDR"), binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, width), height)...)
	chunk = append(chunk, 8, 0, 0, 0, 0)
	out := append([]byte{}, pngSignature...)
	out = binary.BigEndian.AppendUint32(out, 13)
	out = append(out, chunk...)
	return binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(chunk))
}

// number16 and number32 convert a size of a fixture, which is never near the end of the range.
func number16(n int) uint16 {
	if n < 0 || n > math.MaxUint16 {
		panic("picture fixture: the number does not fit in 16 bits")
	}
	return uint16(n)
}

func number32(n int) uint32 {
	if n < 0 || n > math.MaxUint32 {
		panic("picture fixture: the number does not fit in 32 bits")
	}
	return uint32(n)
}

// jpegSegment is a segment of a JPEG file: its marker, its length and its content.
func jpegSegment(marker byte, content []byte) []byte {
	return append(binary.BigEndian.AppendUint16([]byte{0xff, marker}, number16(len(content)+2)), content...)
}

// jpegFrame is the content of a frame segment.
func jpegFrame(width, height uint16, components byte) []byte {
	content := binary.BigEndian.AppendUint16([]byte{8}, height)
	content = binary.BigEndian.AppendUint16(content, width)
	content = append(content, components)
	for i := range components {
		content = append(content, i+1, 0x11, 0)
	}
	return content
}

// jpegHeader is the start of a JPEG file: its segments and then a scan.
func jpegHeader(segments ...[]byte) []byte {
	out := []byte{0xff, 0xd8}
	for _, segment := range segments {
		out = append(out, segment...)
	}
	return append(out, jpegSegment(0xda, []byte{1, 1, 0, 0, 63, 0})...)
}

type tiffEntry struct {
	tag, kind uint16
	count     uint32
	value     uint32
}

func shortEntry(tag uint16, value uint32) tiffEntry { return tiffEntry{tag, 3, 1, value} }
func longEntry(tag uint16, value uint32) tiffEntry  { return tiffEntry{tag, 4, 1, value} }

// sizeEntries are the entries that every directory of a page has.
func sizeEntries(width, height uint32) []tiffEntry {
	return []tiffEntry{longEntry(256, width), longEntry(257, height), shortEntry(259, 1)}
}

// tiffFile is a TIFF file with one directory for each list of entries, one after the other.
func tiffFile(order tiffOrder, directories ...[]tiffEntry) []byte {
	out := make([]byte, 8)
	copy(out, "II")
	if order == binary.BigEndian {
		copy(out, "MM")
	}
	order.PutUint16(out[2:], 42)
	order.PutUint32(out[4:], 8)
	for i, entries := range directories {
		out = order.AppendUint16(out, number16(len(entries)))
		for _, entry := range entries {
			out = order.AppendUint16(out, entry.tag)
			out = order.AppendUint16(out, entry.kind)
			out = order.AppendUint32(out, entry.count)
			field := make([]byte, 4)
			if entry.kind == 3 {
				order.PutUint16(field, number16(int(entry.value)))
			} else {
				order.PutUint32(field, entry.value)
			}
			out = append(out, field...)
		}
		next := uint32(0)
		if i+1 < len(directories) {
			next = number32(len(out) + 4)
		}
		out = order.AppendUint32(out, next)
	}
	return out
}

// tiffOrder is a byte order that also appends.
type tiffOrder interface {
	binary.ByteOrder
	binary.AppendByteOrder
}

var byteOrders = map[string]tiffOrder{"little endian": binary.LittleEndian, "big endian": binary.BigEndian}

func TestReadPictureSizes(t *testing.T) {
	for _, size := range [][2]int{{1, 1}, {17, 5}, {200, 300}, {64, 64}} {
		width, height := size[0], size[1]
		for name, data := range map[string][]byte{"png": realPNG(t, width, height), "jpeg": realJPEG(t, width, height)} {
			got, err := ReadPicture(data)
			require.NoError(t, err, name)
			require.Equal(t, PictureInfo{Type: FileType(name), Width: width, Height: height, Pages: 1}, got, name)
			// The decoders of the standard library read the same size from the same header.
			var config image.Config
			if name == "png" {
				config, err = png.DecodeConfig(bytes.NewReader(data))
			} else {
				config, err = jpeg.DecodeConfig(bytes.NewReader(data))
			}
			require.NoError(t, err)
			require.Equal(t, [2]int{config.Width, config.Height}, [2]int{got.Width, got.Height}, name)
		}
	}
	for name, order := range byteOrders {
		t.Run("tiff "+name, func(t *testing.T) {
			for _, entries := range [][]tiffEntry{
				sizeEntries(2480, 3508),
				{shortEntry(256, 2480), shortEntry(257, 3508)},
				{shortEntry(254, 0), shortEntry(257, 3508), shortEntry(256, 2480), longEntry(273, 8), longEntry(279, 5)},
				{longEntry(256, 2480), longEntry(256, 1), longEntry(257, 3508), longEntry(257, 2)}, // The first entry of a tag counts.
			} {
				got, err := ReadPicture(tiffFile(order, entries))
				require.NoError(t, err)
				require.Equal(t, PictureInfo{Type: FileTypeTIFF, Width: 2480, Height: 3508, Pages: 1}, got)
			}
		})
	}
}

func TestPictureLimits(t *testing.T) {
	for _, tc := range []struct {
		width, height uint32
		want          error
	}{
		{10000, 5000, nil}, // 50 million pixels.
		{5000, 10000, nil},
		{7071, 7071, nil},
		{10000, 5001, ErrPictureTooLarge},
		{7072, 7071, ErrPictureTooLarge},
		{10001, 1, ErrPictureTooLarge},
		{1, 10001, ErrPictureTooLarge},
		{1 << 31, 1 << 31, ErrPictureTooLarge},
		{1<<32 - 1, 1<<32 - 1, ErrPictureTooLarge}, // The product does not fit in 63 bits.
		{0, 100, ErrPictureUnreadable},
		{100, 0, ErrPictureUnreadable},
	} {
		forms := map[string][]byte{
			"png":         pngHeader(tc.width, tc.height),
			"tiff little": tiffFile(binary.LittleEndian, sizeEntries(tc.width, tc.height)),
			"tiff big":    tiffFile(binary.BigEndian, sizeEntries(tc.width, tc.height)),
		}
		if tc.width <= 0xffff && tc.height <= 0xffff {
			forms["jpeg"] = jpegHeader(jpegSegment(0xc0, jpegFrame(uint16(tc.width), uint16(tc.height), 3)))
		}
		for name, data := range forms {
			got, err := ReadPicture(data)
			if tc.want == nil {
				require.NoError(t, err, "%s %dx%d", name, tc.width, tc.height)
				continue
			}
			require.ErrorIs(t, err, tc.want, "%s %dx%d", name, tc.width, tc.height)
			require.LessOrEqual(t, got.Width, 1<<31-1)
		}
	}
	require.Equal(t, 50_000_000, MaxPicturePixels)
	require.Equal(t, 10_000, MaxPictureSide)
}

func TestTIFFTilesHaveTheLimitsOfAPicture(t *testing.T) {
	tiled := func(tileWidth, tileHeight uint32) []tiffEntry {
		return append(sizeEntries(100, 100), longEntry(322, tileWidth), longEntry(323, tileHeight))
	}
	for _, tc := range []struct {
		name    string
		entries []tiffEntry
		want    error
	}{
		{"strips", sizeEntries(100, 100), nil},
		{"tiles of a page", tiled(256, 256), nil},
		{"a tile larger than the picture", tiled(512, 512), nil},
		{"most pixels", tiled(10000, 5000), nil},
		{"one row more", tiled(10000, 5001), ErrPictureTooLarge},
		{"long side", tiled(10001, 1), ErrPictureTooLarge},
		{"high side", tiled(1, 10001), ErrPictureTooLarge},
		{"big tile", tiled(30000, 30000), ErrPictureTooLarge},
		{"tile of 32-bit sizes", tiled(1<<32-1, 1<<32-1), ErrPictureTooLarge},
		{"short numbers", append(sizeEntries(100, 100), shortEntry(322, 16), shortEntry(323, 16)), nil},
		{"width only", append(sizeEntries(100, 100), longEntry(322, 256)), ErrPictureUnreadable},
		{"height only", append(sizeEntries(100, 100), longEntry(323, 256)), ErrPictureUnreadable},
		{"width of 0", tiled(0, 256), ErrPictureUnreadable},
		{"height of 0", tiled(256, 0), ErrPictureUnreadable},
		{"type that is no size", append(sizeEntries(100, 100), tiffEntry{322, 5, 1, 256}, longEntry(323, 256)), ErrPictureUnreadable},
		{"count of two", append(sizeEntries(100, 100), tiffEntry{322, 4, 2, 256}, longEntry(323, 256)), ErrPictureUnreadable},
		{"first entry counts", append(tiled(256, 256), longEntry(322, 30000)), nil},
		{"odd first entry counts", append(append(sizeEntries(100, 100), tiffEntry{322, 5, 1, 256}), tiled(256, 256)[3:]...), ErrPictureUnreadable},
		{"mark of a reduced picture", append(tiled(256, 256), shortEntry(254, 1)), nil},
	} {
		for name, order := range byteOrders {
			_, err := ReadPicture(tiffFile(order, tc.entries))
			if tc.want == nil {
				require.NoError(t, err, "%s, %s", tc.name, name)
				continue
			}
			require.ErrorIs(t, err, tc.want, "%s, %s", tc.name, name)
		}
	}
	// Only the first directory is read for them; a file with more directories is refused as a file of pages.
	_, err := ReadPicture(tiffFile(binary.LittleEndian, sizeEntries(100, 100), tiled(30000, 30000)))
	require.ErrorIs(t, err, ErrPicturePages)
}

func TestReadPNGRefusesWhatItDoesNotUnderstand(t *testing.T) {
	good := pngHeader(100, 100)
	chunkAt := func(edit func([]byte)) []byte {
		data := bytes.Clone(good)
		edit(data)
		return data
	}
	for name, data := range map[string][]byte{
		"signature only":         pngSignature,
		"cut in the size":        good[:22],
		"chunk of 12 bytes":      chunkAt(func(d []byte) { d[11] = 12 }),
		"chunk that is not IHDR": chunkAt(func(d []byte) { copy(d[12:], "IDAT") }),
		"text chunk first":       append(append(append([]byte{}, pngSignature...), 0, 0, 0, 4), append([]byte("tEXt"), good[16:]...)...),
	} {
		_, err := ReadPicture(data)
		require.ErrorIs(t, err, ErrPictureUnreadable, name)
	}
}

func TestReadJPEGWalksTheSegments(t *testing.T) {
	filler := bytes.Repeat([]byte{0x55}, 60000)
	frame := jpegSegment(0xc0, jpegFrame(1200, 800, 3))
	want := PictureInfo{Type: FileTypeJPEG, Width: 1200, Height: 800, Pages: 1}
	for name, data := range map[string][]byte{
		"frame first":         jpegHeader(frame),
		"metadata before":     jpegHeader(jpegSegment(0xe0, []byte("JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00")), jpegSegment(0xe1, filler), jpegSegment(0xe2, filler), frame),
		"tables before":       jpegHeader(jpegSegment(0xdb, make([]byte, 65)), jpegSegment(0xc4, make([]byte, 20)), frame),
		"extended sequential": jpegHeader(jpegSegment(0xc1, jpegFrame(1200, 800, 3))),
		"progressive":         jpegHeader(jpegSegment(0xc2, jpegFrame(1200, 800, 1))),
		"fill bytes":          append(append([]byte{0xff, 0xd8, 0xff, 0xff, 0xff}, frame[1:]...), 0xff, 0xda),
		"markers of no size":  jpegHeader([]byte{0xff, 0x01, 0xff, 0xd0}, frame),
		"comment of no text":  jpegHeader(jpegSegment(0xfe, nil), frame),
		"metadata of 3 MB":    jpegHeader(append(bytes.Repeat(jpegSegment(0xe2, filler), 50), frame...)),
		"many segments":       jpegHeader(append(bytes.Repeat(jpegSegment(0xe5, filler[:1000]), 400), frame...)),
	} {
		got, err := ReadPicture(data)
		require.NoError(t, err, name)
		require.Equal(t, want, got, name)
	}
}

func TestReadJPEGRefusesWhatItDoesNotUnderstand(t *testing.T) {
	frame := jpegSegment(0xc0, jpegFrame(1200, 800, 3))
	filler := bytes.Repeat([]byte{0x55}, 60000)
	late := jpegHeader(append(bytes.Repeat(jpegSegment(0xe1, filler), pictureHeaderBytes/len(filler)+1), frame...))
	require.Greater(t, bytes.Index(late, frame[:4]), pictureHeaderBytes)
	for name, data := range map[string][]byte{
		"start only":                {0xff, 0xd8, 0xff},
		"cut in a length":           {0xff, 0xd8, 0xff, 0xe0, 0x00},
		"cut in a frame":            append([]byte{0xff, 0xd8}, frame[:6]...),
		"scan before the frame":     append([]byte{0xff, 0xd8}, jpegSegment(0xda, []byte{1, 1, 0, 0, 63, 0})...),
		"end before the frame":      {0xff, 0xd8, 0xff, 0xd9},
		"second start":              {0xff, 0xd8, 0xff, 0xd8},
		"byte that is no marker":    {0xff, 0xd8, 0xff, 0xe0, 0x00, 0x02, 0x12, 0x34},
		"stuffed byte":              {0xff, 0xd8, 0xff, 0x00, 0x00, 0x02},
		"segment of length 0":       jpegHeader([]byte{0xff, 0xe0, 0x00, 0x00}),
		"segment of length 1":       jpegHeader([]byte{0xff, 0xe0, 0x00, 0x01}),
		"segment past the file":     jpegHeader([]byte{0xff, 0xe0, 0xff, 0xff}),
		"height from a later place": jpegHeader(jpegSegment(0xc0, jpegFrame(1200, 0, 3))),
		"width 0":                   jpegHeader(jpegSegment(0xc0, jpegFrame(0, 800, 3))),
		"frame without components":  jpegHeader(jpegSegment(0xc0, jpegFrame(1200, 800, 0))),
		"frame cut short":           jpegHeader(jpegSegment(0xc0, jpegFrame(1200, 800, 3)[:9])),
		"frame past the window":     late,
		"tables only":               jpegHeader(jpegSegment(0xc4, make([]byte, 20)), jpegSegment(0xcc, make([]byte, 3))),
	} {
		_, err := ReadPicture(data)
		require.ErrorIs(t, err, ErrPictureUnreadable, name)
	}
}

func TestReadTIFFCountsDirectories(t *testing.T) {
	for name, order := range byteOrders {
		t.Run(name, func(t *testing.T) {
			got, err := ReadPicture(tiffFile(order, sizeEntries(100, 200), sizeEntries(100, 200)))
			require.ErrorIs(t, err, ErrPicturePages)
			require.Equal(t, 2, got.Pages)
			got, err = ReadPicture(tiffFile(order, sizeEntries(100, 200), sizeEntries(100, 200), sizeEntries(100, 200)))
			require.ErrorIs(t, err, ErrPicturePages)
			require.Equal(t, 3, got.Pages)
			many := make([][]tiffEntry, 500)
			for i := range many {
				many[i] = sizeEntries(100, 200)
			}
			got, err = ReadPicture(tiffFile(order, many...))
			require.ErrorIs(t, err, ErrPicturePages)
			require.Equal(t, maxTIFFDirectories+1, got.Pages, "a file with many directories is refused after a bound")
			many = many[:maxTIFFDirectories]
			got, err = ReadPicture(tiffFile(order, many...))
			require.ErrorIs(t, err, ErrPicturePages)
			require.Equal(t, maxTIFFDirectories, got.Pages)
		})
	}
}

func TestReadTIFFRefusesWhatItDoesNotUnderstand(t *testing.T) {
	little := binary.LittleEndian
	one := tiffFile(little, sizeEntries(100, 200))
	patched := func(edit func([]byte) []byte) []byte { return edit(bytes.Clone(one)) }
	loop := tiffFile(little, sizeEntries(100, 200), sizeEntries(100, 200))
	little.PutUint32(loop[len(loop)-4:], 8) // The last directory links back to the first.
	selfLoop := bytes.Clone(one)
	little.PutUint32(selfLoop[len(selfLoop)-4:], 8)
	cycle := tiffFile(little, sizeEntries(100, 200), sizeEntries(100, 200), sizeEntries(100, 200))
	little.PutUint32(cycle[len(cycle)-4:], number32(8+2+3*12+4)) // Back to the second directory.
	for name, data := range map[string][]byte{
		"header only":                 one[:8],
		"cut in the header":           one[:6],
		"no directory":                patched(func(d []byte) []byte { little.PutUint32(d[4:], 0); return d }),
		"directory in the header":     patched(func(d []byte) []byte { little.PutUint32(d[4:], 4); return d }),
		"directory past the end":      patched(func(d []byte) []byte { little.PutUint32(d[4:], number32(len(d))); return d }),
		"directory at the last byte":  patched(func(d []byte) []byte { little.PutUint32(d[4:], number32(len(d)-1)); return d }),
		"offset of 4 GiB":             patched(func(d []byte) []byte { little.PutUint32(d[4:], 1<<32-1); return d }),
		"entries past the end":        patched(func(d []byte) []byte { little.PutUint16(d[8:], 5000); return d }),
		"directory without entries":   patched(func(d []byte) []byte { little.PutUint16(d[8:], 0); return d }),
		"too many entries":            tiffFile(little, append(sizeEntries(100, 200), make([]tiffEntry, maxTIFFEntries)...)),
		"link cut off":                one[:len(one)-2],
		"directory that links itself": selfLoop,
		"link back to the first":      loop,
		"cycle after the first":       cycle,
		"no width":                    tiffFile(little, []tiffEntry{longEntry(257, 200)}),
		"no height":                   tiffFile(little, []tiffEntry{longEntry(256, 200)}),
		"width of 0":                  tiffFile(little, sizeEntries(0, 200)),
		"width of the wrong type":     tiffFile(little, []tiffEntry{{256, 5, 1, 100}, longEntry(257, 200)}),
		"two widths":                  tiffFile(little, []tiffEntry{{256, 3, 2, 100}, longEntry(257, 200)}),
	} {
		_, err := ReadPicture(data)
		require.ErrorIs(t, err, ErrPictureUnreadable, name)
	}
}

func TestBigTIFFIsRefused(t *testing.T) {
	for name, data := range map[string][]byte{
		"little endian": {'I', 'I', 43, 0, 8, 0, 0, 0, 16, 0, 0, 0, 0, 0, 0, 0},
		"big endian":    {'M', 'M', 0, 43, 0, 8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 16},
		"header only":   {'I', 'I', 43, 0},
	} {
		require.Equal(t, FileTypeTIFF, sniffPicture(data), name)
		_, err := ReadPicture(data)
		require.ErrorIs(t, err, ErrBigTIFF, name)
		require.ErrorIs(t, err, ErrUnsupportedType, name)
	}
}

func TestReadPictureOfAnotherFormat(t *testing.T) {
	for name, data := range map[string][]byte{
		"empty": nil, "text": []byte("Hello"), "pdf": []byte("%PDF-1.7\n"), "gif": []byte("GIF89a\x01\x00\x01\x00"),
		"webp": []byte("RIFF\x24\x00\x00\x00WEBPVP8 "), "heic": []byte("\x00\x00\x00\x18ftypheic\x00\x00\x00\x00"), "bmp": []byte("BM\x36\x00\x00\x00"),
		"cut PNG signature": pngSignature[:7], "cut JPEG signature": jpegSignature[:2], "TIFF of the wrong number": {'I', 'I', 41, 0},
	} {
		require.Empty(t, sniffPicture(data), name)
		_, err := ReadPicture(data)
		require.ErrorIs(t, err, ErrUnsupportedType, name)
	}
}

// The readers look at a bounded part of the file and make no allocation, whatever the numbers in the file say.
func TestPictureReadersAllocateNothing(t *testing.T) {
	directory := tiffFile(binary.LittleEndian, sizeEntries(100, 200))[8:]
	big := make([]byte, 8<<20)
	copy(big, "II*\x00")
	binary.LittleEndian.PutUint32(big[4:], number32(len(big)-len(directory))) // A directory at the end of the file.
	copy(big[len(big)-len(directory):], directory)
	manyEntries := bytes.Clone(big)
	binary.LittleEndian.PutUint32(manyEntries[4:], 8)
	binary.LittleEndian.PutUint16(manyEntries[8:], 65535)
	cutEntries := tiffFile(binary.LittleEndian, sizeEntries(100, 200))
	binary.LittleEndian.PutUint16(cutEntries[8:], 65535)
	for name, data := range map[string][]byte{
		"png":                 realPNG(t, 300, 200),
		"jpeg":                realJPEG(t, 300, 200),
		"tiff":                tiffFile(binary.LittleEndian, sizeEntries(100, 200)),
		"tiff with pages":     tiffFile(binary.BigEndian, sizeEntries(1, 1), sizeEntries(1, 1)),
		"tiff with tiles":     tiffFile(binary.BigEndian, append(sizeEntries(100, 100), longEntry(322, 30000), longEntry(323, 30000))),
		"tiff in a big file":  big,
		"tiff with entries":   manyEntries,
		"tiff cut off":        cutEntries,
		"jpeg of zeros":       append(bytes.Clone(jpegSignature), make([]byte, 4<<20)...),
		"jpeg of fill bytes":  append([]byte{0xff, 0xd8}, bytes.Repeat([]byte{0xff}, 4<<20)...),
		"jpeg of empty parts": append([]byte{0xff, 0xd8}, bytes.Repeat([]byte{0xff, 0xe0, 0, 2}, 1<<20)...),
		"big endian BigTIFF":  {'M', 'M', 0, 43},
		"too large":           pngHeader(1<<32-1, 1<<32-1),
	} {
		allocations := testing.AllocsPerRun(20, func() { _, _ = ReadPicture(data) })
		require.Zero(t, allocations, name)
	}
}

func TestPictureHasNoExtractor(t *testing.T) {
	for _, ft := range []FileType{FileTypePNG, FileTypeJPEG, FileTypeTIFF} {
		require.True(t, IsPicture(ft))
		extract := New(ft)
		require.Equal(t, ft, extract.Type())
		text, err := extract.Extract(context.Background(), bytes.NewReader(realPNG(t, 4, 4)))
		require.Empty(t, text)
		require.ErrorIs(t, err, ErrUnsupportedType)
		require.False(t, errors.Is(err, ErrNoText))
	}
	for _, ft := range []FileType{FileTypePDF, FileTypeText, FileTypeDOCX, ""} {
		require.False(t, IsPicture(ft), ft)
	}
}

func TestPictureContentTypes(t *testing.T) {
	for ft, want := range map[FileType]string{FileTypePNG: "image/png", FileTypeJPEG: "image/jpeg", FileTypeTIFF: "image/tiff"} {
		require.Equal(t, want, ContentTypeFromFileType(ft))
	}
	for name, want := range map[string]FileType{"a.PNG": FileTypePNG, "a.jpg": FileTypeJPEG, "a.JPEG": FileTypeJPEG, "a.tif": FileTypeTIFF, "a.tiff": FileTypeTIFF} {
		got, err := DetectFileType(name)
		require.NoError(t, err, name)
		require.Equal(t, want, got, name)
	}
}
