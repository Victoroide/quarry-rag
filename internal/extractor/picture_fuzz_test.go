package extractor

import (
	"bytes"
	"encoding/binary"
	"errors"
	"runtime"
	"testing"
	"time"
)

// The readers have a bound for the time and for the memory of one reading. The targets skip files above
// 1 MiB. The reading of a picture allocates nothing, but the count is that of the whole process, where the fuzzing itself
// allocates now and then. So only a file that is above the limit in every one of several readings fails.
const (
	pictureReadTime  = time.Second
	pictureReadAlloc = 4 << 10
)

// checkPictureReading reads the data of one format and checks what holds for every file of it.
func checkPictureReading(t *testing.T, ft FileType, data []byte) {
	t.Helper()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	started := time.Now()
	info, err := ReadPicture(data)
	elapsed := time.Since(started)
	runtime.ReadMemStats(&after)
	if elapsed > pictureReadTime {
		t.Fatalf("reading the header took %s", elapsed)
	}
	allocated := after.TotalAlloc - before.TotalAlloc
	for range 9 {
		if allocated <= pictureReadAlloc {
			break
		}
		runtime.ReadMemStats(&before)
		_, _ = ReadPicture(data)
		runtime.ReadMemStats(&after)
		allocated = min(allocated, after.TotalAlloc-before.TotalAlloc)
	}
	if allocated > pictureReadAlloc {
		t.Fatalf("reading the header allocated %d bytes", allocated)
	}
	again, againErr := ReadPicture(data)
	if info != again || (err == nil) != (againErr == nil) || err != nil && !errors.Is(againErr, err) {
		t.Fatalf("reading is not deterministic: %+v, %v then %+v, %v", info, err, again, againErr)
	}
	if got := sniffPicture(data); got != ft {
		t.Fatalf("the data of a %s sniff as %q", ft, got)
	}
	switch {
	case err == nil:
		if info.Type != ft || info.Pages != 1 || info.Width < 1 || info.Height < 1 || info.Width > MaxPictureSide || info.Height > MaxPictureSide ||
			int64(info.Width)*int64(info.Height) > MaxPicturePixels {
			t.Fatalf("a picture that was accepted: %+v", info)
		}
	case errors.Is(err, ErrPictureUnreadable), errors.Is(err, ErrPictureTooLarge), errors.Is(err, ErrBigTIFF):
		if _, magic := tiffHeader(data); errors.Is(err, ErrBigTIFF) != (ft == FileTypeTIFF && magic == 43) {
			t.Fatalf("BigTIFF is %v for %q", errors.Is(err, ErrBigTIFF), data[:min(len(data), 4)])
		}
	case errors.Is(err, ErrPicturePages):
		if ft != FileTypeTIFF || info.Pages < 2 || info.Pages > maxTIFFDirectories+1 {
			t.Fatalf("pages of a %s: %+v", ft, info)
		}
	default:
		t.Fatalf("an error that is none of those of a picture: %v", err)
	}
}

func FuzzReadPNG(f *testing.F) {
	for _, seed := range [][]byte{realPNG(f, 1, 1), realPNG(f, 640, 480), pngHeader(10000, 5000), pngHeader(1<<32-1, 0), pngHeader(7, 7)[:20]} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<20 {
			t.Skip()
		}
		if !bytes.HasPrefix(data, pngSignature) {
			data = append(bytes.Clone(pngSignature), data...)
		}
		checkPictureReading(t, FileTypePNG, data)
	})
}

func FuzzReadJPEG(f *testing.F) {
	frame := jpegSegment(0xc0, jpegFrame(1200, 800, 3))
	for _, seed := range [][]byte{
		realJPEG(f, 1, 1), realJPEG(f, 640, 480), jpegHeader(frame), jpegHeader(jpegSegment(0xe1, make([]byte, 5000)), jpegSegment(0xc4, make([]byte, 20)), frame),
		jpegHeader(jpegSegment(0xc2, jpegFrame(0, 0, 1))), {0xff, 0xd8, 0xff, 0xff, 0xff, 0xff, 0xc0}, jpegHeader(jpegSegment(0xe0, nil), []byte{0xff, 0x01, 0xff, 0xd3}, frame),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<20 {
			t.Skip()
		}
		if !bytes.HasPrefix(data, jpegSignature) {
			data = append(bytes.Clone(jpegSignature), data...)
		}
		checkPictureReading(t, FileTypeJPEG, data)
	})
}

func FuzzReadTIFF(f *testing.F) {
	for _, seed := range [][]byte{
		tiffFile(binary.LittleEndian, sizeEntries(2480, 3508)), tiffFile(binary.BigEndian, sizeEntries(2480, 3508)),
		tiffFile(binary.LittleEndian, sizeEntries(1, 1), sizeEntries(1, 1)),
		tiffFile(binary.LittleEndian, append(sizeEntries(2480, 3508), longEntry(322, 256), longEntry(323, 256))),
		tiffFile(binary.BigEndian, append(sizeEntries(100, 100), longEntry(322, 30000), shortEntry(323, 0))), tiffFile(binary.BigEndian, []tiffEntry{shortEntry(257, 7), shortEntry(256, 9)}),
		{'I', 'I', 43, 0, 8, 0, 0, 0}, {'M', 'M', 0, 42, 0, 0, 0, 8, 0, 1}, {'I', 'I', 42, 0, 8, 0, 0, 0},
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<20 {
			t.Skip()
		}
		if sniffPicture(data) != FileTypeTIFF {
			data = append([]byte("II*\x00"), data...)
		}
		checkPictureReading(t, FileTypeTIFF, data)
	})
}
