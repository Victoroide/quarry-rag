package handler

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/ocr"
	"github.com/stretchr/testify/require"
)

// Pictures are made here with the standard library; a TIFF file takes a few lines.

func pictureOf(t *testing.T, kind extractor.FileType, width, height int) []byte {
	t.Helper()
	var out bytes.Buffer
	canvas := image.NewGray(image.Rect(0, 0, width, height))
	switch kind {
	case extractor.FileTypePNG:
		require.NoError(t, png.Encode(&out, canvas))
	case extractor.FileTypeJPEG:
		require.NoError(t, jpeg.Encode(&out, canvas, nil))
	default:
		return tiffPictures(width, height, 1)
	}
	return out.Bytes()
}

// tiffPictures is a little-endian TIFF file with a directory for each page.
func tiffPictures(width, height, pages int) []byte {
	out := []byte{'I', 'I', 42, 0, 8, 0, 0, 0}
	for page := range pages {
		out = binary.LittleEndian.AppendUint16(out, 2)
		for _, entry := range [][2]int{{256, width}, {257, height}} {
			out = binary.LittleEndian.AppendUint16(out, uint16(entry[0])) // #nosec G115 -- the tags are 256 and 257.
			out = binary.LittleEndian.AppendUint16(out, 4)
			out = binary.LittleEndian.AppendUint32(out, 1)
			out = binary.LittleEndian.AppendUint32(out, uint32(entry[1])) // #nosec G115 -- the sizes are below 1,000.
		}
		next := 0
		if page+1 < pages {
			next = len(out) + 4
		}
		out = binary.LittleEndian.AppendUint32(out, uint32(next)) // #nosec G115 -- a fixture is a few hundred bytes.
	}
	return out
}

// pngOfSize is the start of a PNG file that says a size. No picture of it follows.
func pngOfSize(width, height uint32) []byte {
	chunk := append([]byte("IHDR"), binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, width), height)...)
	chunk = append(chunk, 8, 0, 0, 0, 0)
	out := append([]byte("\x89PNG\r\n\x1a\n"), 0, 0, 0, 13)
	out = append(out, chunk...)
	return binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(chunk))
}

var pictureNames = map[extractor.FileType]string{extractor.FileTypePNG: "page.png", extractor.FileTypeJPEG: "page.JPG", extractor.FileTypeTIFF: "page.tiff"}

func TestPictureUploadWaitsLikeAScan(t *testing.T) {
	for kind, name := range pictureNames {
		file := pictureOf(t, kind, 40, 30)
		t.Run(string(kind)+" in the bucket", func(t *testing.T) {
			// Amazon Textract: the file goes to the bucket and the document waits for its text.
			store, objects := &ocrAcceptStore{}, &ocrObjects{}
			rw := httptest.NewRecorder()
			IngestHandler(nil, store, objects, 1<<20, WithOCR(true))(rw, ocrUpload(t, name, "archive", file))
			require.Equal(t, http.StatusAccepted, rw.Code, rw.Body.String())
			require.Equal(t, file, objects.data)
			require.Len(t, store.accepted, 1)
			req := store.accepted[0]
			require.Empty(t, req.Document.Content)
			require.Equal(t, "ocr_pending", req.Document.TextSource)
			require.Equal(t, string(kind), *req.Document.FileType)
			require.Equal(t, name, *req.Document.FileName)
			require.True(t, req.RequireSource)
			require.Nil(t, req.PDF)
			require.Equal(t, chunker.ScopedFingerprint("archive", string(file)), req.Fingerprint)
		})
		t.Run(string(kind)+" for Tika", func(t *testing.T) {
			// Apache Tika: the file waits in the database, and it is one page.
			events := &scanEvents{}
			store := &scanAcceptStore{scanEvents: events, question: domain.AcceptNeedsSource}
			rw := httptest.NewRecorder()
			IngestHandler(nil, store, nil, 1<<20, WithOCR(true), WithStoredScans(events, scanLimits, 4))(rw, ocrUpload(t, name, "archive", file))
			require.Equal(t, http.StatusAccepted, rw.Code, rw.Body.String())
			require.Equal(t, []string{"ask", "keep 1 pages", "accept kept-file"}, events.events)
			require.Equal(t, file, events.file)
			require.Len(t, store.accepted, 2)
			require.Equal(t, string(kind), *store.accepted[1].Document.FileType)
			require.Equal(t, "ocr_pending", store.accepted[1].Document.TextSource)
			require.Equal(t, 1, store.accepted[1].Scan.Pages)
		})
	}
}

// A picture is a whole scan in every mode: the modes that read PDFs page by page do not apply to it.
func TestPictureUploadIgnoresThePDFModes(t *testing.T) {
	file := pictureOf(t, extractor.FileTypePNG, 40, 30)
	for name, option := range map[string]IngestOption{
		"mixed": WithMixedPDFOCR(func(context.Context, []byte) (domain.PDFPages, error) { t.Fatal("pages of a PDF"); return nil, nil }),
		"layout": func(opts *ingestOptions) {
			WithPDFLayout(true)(opts)
			WithMixedPDFOCR(func(context.Context, []byte) (domain.PDFPages, error) { t.Fatal("pages of a PDF"); return nil, nil })(opts)
		},
	} {
		t.Run(name, func(t *testing.T) {
			store, objects := &ocrAcceptStore{}, &ocrObjects{}
			rw := httptest.NewRecorder()
			IngestHandler(nil, store, objects, 1<<20, WithOCR(true), option)(rw, ocrUpload(t, "page.png", "archive", file))
			require.Equal(t, http.StatusAccepted, rw.Code, rw.Body.String())
			require.Len(t, store.accepted, 1)
			require.Nil(t, store.accepted[0].PDF)
			require.Equal(t, "ocr_pending", store.accepted[0].Document.TextSource)
		})
	}
}

func TestPictureUploadWithoutTextRecognitionNamesTheSetting(t *testing.T) {
	for kind, name := range pictureNames {
		for options, option := range map[string]IngestOption{"default": func(*ingestOptions) {}, "off": WithOCR(false)} {
			store, objects := &ocrAcceptStore{}, &ocrObjects{}
			rw := httptest.NewRecorder()
			IngestHandler(nil, store, objects, 1<<20, option)(rw, ocrUpload(t, name, "archive", pictureOf(t, kind, 40, 30)))
			require.Equal(t, http.StatusUnsupportedMediaType, rw.Code, "%s %s", kind, options)
			require.JSONEq(t, `{"error":"extraction","code":"unsupported_type","message":"pictures of pages are read only with text recognition: set OCR_PROVIDER to tika or textract"}`, rw.Body.String())
			require.Empty(t, store.accepted)
			require.Empty(t, objects.data)
		}
	}
}

func TestTheContentOfAPictureDecidesNotItsName(t *testing.T) {
	pdf := blankPDF(1)
	for name, tc := range map[string]struct {
		file     string
		contents []byte
	}{
		"png named pdf":  {"page.pdf", pictureOf(t, extractor.FileTypePNG, 8, 8)},
		"jpeg named pdf": {"page.pdf", pictureOf(t, extractor.FileTypeJPEG, 8, 8)},
		"tiff named pdf": {"page.pdf", pictureOf(t, extractor.FileTypeTIFF, 8, 8)},
		"pdf named png":  {"page.png", pdf},
		"pdf named tiff": {"page.tiff", pdf},
		"jpeg named png": {"page.png", pictureOf(t, extractor.FileTypeJPEG, 8, 8)},
		"png named jpg":  {"page.jpg", pictureOf(t, extractor.FileTypePNG, 8, 8)},
		"tiff named png": {"page.png", pictureOf(t, extractor.FileTypeTIFF, 8, 8)},
		"png named txt":  {"page.txt", pictureOf(t, extractor.FileTypePNG, 8, 8)},
		"text named png": {"page.png", []byte("A letter in plain text.")},
	} {
		for _, enabled := range []bool{true, false} {
			t.Run(name, func(t *testing.T) {
				store, objects := &ocrAcceptStore{}, &ocrObjects{}
				rw := httptest.NewRecorder()
				IngestHandler(nil, store, objects, 1<<20, WithOCR(enabled), realExtractor())(rw, ocrUpload(t, tc.file, "archive", tc.contents))
				require.Equal(t, http.StatusUnsupportedMediaType, rw.Code, rw.Body.String())
				require.Contains(t, rw.Body.String(), `"code":"type_mismatch"`)
				require.Empty(t, store.accepted)
				require.Empty(t, objects.data)
			})
		}
	}
	// A picture without a name of its own is judged by its content, as the other formats are.
	store, objects := &ocrAcceptStore{}, &ocrObjects{}
	rw := httptest.NewRecorder()
	IngestHandler(nil, store, objects, 1<<20, WithOCR(true))(rw, ocrUpload(t, "scan", "archive", pictureOf(t, extractor.FileTypeTIFF, 8, 8)))
	require.Equal(t, http.StatusAccepted, rw.Code, rw.Body.String())
	require.Equal(t, "tiff", *store.accepted[0].Document.FileType)
}

func TestPictureUploadLimitsComeBeforeTheQueue(t *testing.T) {
	two := tiffPictures(40, 30, 2)
	for name, tc := range map[string]struct {
		file    string
		data    []byte
		status  int
		code    string
		message string
	}{
		"most pixels":         {"page.png", pngOfSize(10000, 5000), 202, "", ""},
		"one row more":        {"page.png", pngOfSize(10000, 5001), 422, "too_large", "picture has more than 50000000 pixels or more than 10000 pixels on one side"},
		"long side":           {"page.png", pngOfSize(10001, 1), 422, "too_large", "picture has more than 50000000 pixels or more than 10000 pixels on one side"},
		"most on a side":      {"page.png", pngOfSize(10000, 1), 202, "", ""},
		"big numbers":         {"page.png", pngOfSize(1<<32-1, 1<<32-1), 422, "too_large", ""},
		"tiff pages":          {"page.tif", two, 422, "ocr_page_limit", "a picture with several pages cannot be read: save the TIFF file as a PDF"},
		"tiff of any pages":   {"page.tif", tiffPictures(40, 30, 200), 422, "ocr_page_limit", ""},
		"tiff in 64 bits":     {"page.tif", []byte{'I', 'I', 43, 0, 8, 0, 0, 0, 16, 0, 0, 0, 0, 0, 0, 0}, 415, "unsupported_type", "unsupported file type: BigTIFF; save the picture as a TIFF, PNG or JPEG file, or as a PDF"},
		"header without size": {"page.png", append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 20)...), 422, "unparseable", "the header of the picture cannot be read or does not say its size"},
		"cut jpeg":            {"page.jpg", []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10}, 422, "unparseable", "the header of the picture cannot be read or does not say its size"},
		"empty tiff":          {"page.tif", []byte{'M', 'M', 0, 42, 0, 0, 0, 0}, 422, "unparseable", ""},
	} {
		t.Run(name, func(t *testing.T) {
			events := &scanEvents{}
			store := &scanAcceptStore{scanEvents: events, question: domain.AcceptNeedsSource}
			rw := httptest.NewRecorder()
			IngestHandler(nil, store, nil, 20<<20, WithOCR(true), WithStoredScans(events, domain.ScanLimits{Files: 5, Bytes: 20 << 20}, 4))(rw, ocrUpload(t, tc.file, "archive", tc.data))
			require.Equal(t, tc.status, rw.Code, rw.Body.String())
			if tc.status == http.StatusAccepted {
				require.Equal(t, []string{"ask", "keep 1 pages", "accept kept-file"}, events.events)
				return
			}
			require.Empty(t, events.events, "nothing is asked, kept or accepted")
			require.Contains(t, rw.Body.String(), `"code":"`+tc.code+`"`)
			if tc.message != "" {
				require.Contains(t, rw.Body.String(), tc.message)
			}
		})
	}
}

func TestTextractTakesOnlySmallPNGAndJPEGPictures(t *testing.T) {
	const limit = 2000
	for kind, name := range pictureNames {
		small, large := pictureOf(t, kind, 20, 20), pictureOf(t, kind, 300, 300)
		if kind == extractor.FileTypeTIFF {
			large = append(tiffPictures(300, 300, 1), make([]byte, 5000)...) // Its own limit is not that of a picture.
		} else {
			large = append(large, make([]byte, 5000)...)
		}
		require.Less(t, len(small), limit)
		require.Greater(t, len(large), limit)
		for with, option := range map[string]IngestOption{"limit": WithPictureByteLimit(limit), "no limit": WithPictureByteLimit(0)} {
			store, objects := &ocrAcceptStore{}, &ocrObjects{}
			rw := httptest.NewRecorder()
			IngestHandler(nil, store, objects, 1<<20, WithOCR(true), option)(rw, ocrUpload(t, name, "archive", large))
			if with == "limit" && kind != extractor.FileTypeTIFF {
				require.Equal(t, http.StatusUnprocessableEntity, rw.Code, rw.Body.String())
				require.JSONEq(t, `{"error":"extraction","code":"too_large","message":"with OCR_PROVIDER=textract a PNG or JPEG picture has at most 2000 bytes"}`, rw.Body.String())
				require.Empty(t, store.accepted)
				require.Empty(t, objects.data)
				continue
			}
			require.Equal(t, http.StatusAccepted, rw.Code, "%s %s: %s", kind, with, rw.Body.String())
		}
		store, objects := &ocrAcceptStore{}, &ocrObjects{}
		rw := httptest.NewRecorder()
		IngestHandler(nil, store, objects, 1<<20, WithOCR(true), WithPictureByteLimit(limit))(rw, ocrUpload(t, name, "archive", small))
		require.Equal(t, http.StatusAccepted, rw.Code, rw.Body.String())
	}
}

func TestTextractLimitIsTenMegabytes(t *testing.T) {
	require.EqualValues(t, 10<<20, ocr.TextractPictureBytes)
	file := append(pictureOf(t, extractor.FileTypePNG, 20, 20), make([]byte, ocr.TextractPictureBytes)...)
	store, objects := &ocrAcceptStore{}, &ocrObjects{}
	rw := httptest.NewRecorder()
	IngestHandler(nil, store, objects, 2*ocr.TextractPictureBytes, WithOCR(true), WithPictureByteLimit(ocr.TextractPictureBytes))(rw, ocrUpload(t, "page.png", "archive", file))
	require.Equal(t, http.StatusUnprocessableEntity, rw.Code, rw.Body.String())
	require.JSONEq(t, `{"error":"extraction","code":"too_large","message":"with OCR_PROVIDER=textract a PNG or JPEG picture has at most 10 MB"}`, rw.Body.String())
	require.Empty(t, store.accepted)
	file = file[:ocr.TextractPictureBytes]
	rw = httptest.NewRecorder()
	IngestHandler(nil, store, objects, 2*ocr.TextractPictureBytes, WithOCR(true), WithPictureByteLimit(ocr.TextractPictureBytes))(rw, ocrUpload(t, "page.png", "archive", file))
	require.Equal(t, http.StatusAccepted, rw.Code, rw.Body.String(), "a file of exactly 10 MB is taken")
}

// The setting is named only when it would help: text recognition refuses these pictures too.
func TestPictureThatNoProviderReadsDoesNotNameTheSetting(t *testing.T) {
	for name, tc := range map[string]struct {
		data    []byte
		message string
	}{
		"BigTIFF":        {[]byte{'I', 'I', 43, 0, 8, 0, 0, 0}, "BigTIFF"},
		"too large":      {pngOfSize(10_001, 1), "accepted formats"},
		"several pages":  {tiffPictures(40, 30, 2), "accepted formats"},
		"without a size": {[]byte{0xff, 0xd8, 0xff, 0xd9}, "accepted formats"},
	} {
		t.Run(name, func(t *testing.T) {
			rw := httptest.NewRecorder()
			IngestHandler(nil, &ocrAcceptStore{}, &ocrObjects{}, 1<<20)(rw, ocrUpload(t, "page", "archive", tc.data))
			require.Equal(t, http.StatusUnsupportedMediaType, rw.Code, rw.Body.String())
			require.Contains(t, rw.Body.String(), `"code":"unsupported_type"`)
			require.Contains(t, rw.Body.String(), tc.message)
			require.NotContains(t, rw.Body.String(), "OCR_PROVIDER")
		})
	}
}

// With text recognition on, the list of accepted formats names the pictures too.
func TestAcceptedFormatsNameThePicturesWithTextRecognition(t *testing.T) {
	const documents = "formats: pdf, docx, doc, pptx, xlsx, txt, md, markdown, html, htm, csv, tsv, eml, odt, ods"
	for name, tc := range map[string]struct {
		file    string
		data    []byte
		message string
	}{
		"heic":  {"photo.heic", []byte("\x00\x00\x00\x18ftypheic\x00\x00\x00\x00"), "accepted " + documents},
		"gif":   {"photo", []byte("GIF89a\x01\x00\x01\x00"), "accepted " + documents},
		"rtf":   {"letter.rtf", []byte(`{\rtf1 text}`), "accepted " + documents},
		"nul":   {"data.bin", []byte("a\x00b"), "accepted " + documents},
		"empty": {"page.png", nil, "file is empty"},
	} {
		for _, enabled := range []bool{true, false} {
			rw := httptest.NewRecorder()
			IngestHandler(nil, &ocrAcceptStore{}, &ocrObjects{}, 1<<20, WithOCR(enabled))(rw, ocrUpload(t, tc.file, "archive", tc.data))
			require.Equal(t, http.StatusUnsupportedMediaType, rw.Code, "%s %t: %s", name, enabled, rw.Body.String())
			if tc.file == "page.png" {
				continue
			}
			want := tc.message
			if enabled {
				want += ", png, jpg, jpeg, tif, tiff"
			}
			require.Contains(t, rw.Body.String(), want, "%s %t", name, enabled)
			if !enabled {
				require.NotContains(t, rw.Body.String(), "png", "%s", name)
			}
		}
	}
}
