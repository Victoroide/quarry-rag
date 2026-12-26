package extractor

import (
	"encoding/binary"
	"maps"
	"slices"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

// The picture extensions of the service are those that the extractor has a type for. They are not upload extensions,
// which the folder program and the MCP server read.
func TestPictureExtensions(t *testing.T) {
	require.ElementsMatch(t, domain.PictureExtensions, slices.Collect(maps.Keys(pictureExtensionTypes)))
	for _, extension := range domain.PictureExtensions {
		require.False(t, domain.IsUploadExtension(extension), extension)
		require.NotContains(t, extensionTypes, extension)
		require.True(t, IsPicture(pictureExtensionTypes[extension]), extension)
	}
	for _, other := range []string{".pdf", ".heic", ".webp", ".gif"} {
		require.NotContains(t, pictureExtensionTypes, other)
	}
}

func TestTheContentOfAPictureDecidesItsType(t *testing.T) {
	pictures := map[FileType][]byte{
		FileTypePNG:  realPNG(t, 30, 20),
		FileTypeJPEG: realJPEG(t, 30, 20),
		FileTypeTIFF: tiffFile(binary.LittleEndian, sizeEntries(30, 20)),
	}
	names := map[FileType][]string{
		FileTypePNG:  {"page.png", "PAGE.PNG"},
		FileTypeJPEG: {"page.jpg", "page.jpeg", "Page.JPG"},
		FileTypeTIFF: {"page.tif", "page.tiff", "Page.TIFF"},
	}
	for ft, data := range pictures {
		for _, name := range append(names[ft], "page", "page.bin", "photo.heic", ".png.bin") {
			got, err := Resolve(name, data)
			require.NoError(t, err, name)
			require.Equal(t, ft, got, name)
		}
		for other, otherNames := range names {
			if other == ft {
				continue
			}
			for _, name := range otherNames {
				_, err := Resolve(name, data)
				require.ErrorIs(t, err, ErrTypeMismatch, "a %s named %s", ft, name)
			}
		}
		// The same rules as for the other types: a name of another type disagrees with the content.
		for _, name := range []string{"page.pdf", "page.docx", "page.doc", "page.txt", "page.md", "page.html", "page.csv", "page.tsv", "page.eml", "page.odt", "page.ods", "page.xlsx", "page.pptx"} {
			_, err := Resolve(name, data)
			require.ErrorIs(t, err, ErrTypeMismatch, "a %s named %s", ft, name)
		}
		got, err := Resolve("page.pdf", slices.Concat([]byte("%PDF-1.7\n"), data))
		require.NoError(t, err)
		require.Equal(t, FileTypePDF, got)
	}
}

func TestAFileThatIsNotAPictureKeepsItsPictureName(t *testing.T) {
	pdf := fuzzPDF(t, true)
	for _, name := range []string{"page.png", "page.jpg", "page.jpeg", "page.tif", "page.tiff", "PAGE.PNG"} {
		for what, data := range map[string][]byte{
			"pdf": pdf, "text": []byte("Plain text of a letter."), "markdown": []byte("# Title\n\nText."), "html": []byte("<p>Text</p>"),
			"table": []byte("a,b\n1,2\n"), "message": []byte("Subject: a\n\nText"),
		} {
			_, err := Resolve(name, data)
			require.ErrorIs(t, err, ErrTypeMismatch, "a %s named %s", what, name)
		}
		for what, data := range map[string][]byte{
			"gif": []byte("GIF89a\x01\x00\x01\x00\x00\x00"), "webp": []byte("RIFF\x24\x00\x00\x00WEBPVP8 "), "heic": []byte("\x00\x00\x00\x18ftypheic\x00\x00\x00\x00"),
			"bitmap": []byte("BM\x36\x00\x00\x00\x00\x00"), "empty": nil,
		} {
			_, err := Resolve(name, data)
			require.ErrorIs(t, err, ErrUnsupportedType, "a %s named %s", what, name)
		}
	}
}

// A picture can say "%PDF-" in its metadata, and a PDF can be a picture format in its name only.
func TestAPictureWithAPDFHeaderInItsMetadataIsAPicture(t *testing.T) {
	frame := jpegSegment(0xc0, jpegFrame(30, 20, 3))
	comment := jpegSegment(0xfe, []byte("created from %PDF-1.7 file\n%%EOF\n"))
	jpegData := jpegHeader(comment, frame)
	text := []byte("Comment\x00made from %PDF-1.7 file\n%%EOF\n")
	pngData := binary.BigEndian.AppendUint32(pngHeader(30, 20), number32(len(text)))
	pngData = append(append(pngData, "tEXt"...), text...)
	require.Contains(t, string(pngData[:min(len(pngData), 1024)]), "%PDF-")
	require.Equal(t, FileTypeJPEG, Sniff(jpegData))
	got, err := Resolve("page.jpg", jpegData)
	require.NoError(t, err)
	require.Equal(t, FileTypeJPEG, got)
	require.Equal(t, FileTypePNG, Sniff(pngData))
	got, err = Resolve("page.png", pngData)
	require.NoError(t, err)
	require.Equal(t, FileTypePNG, got)
}

func TestPicturesAreNeverText(t *testing.T) {
	for _, data := range [][]byte{realPNG(t, 8, 8), realJPEG(t, 8, 8), tiffFile(binary.BigEndian, sizeEntries(8, 8)), pngHeader(1, 1)[:12], jpegSignature, {'I', 'I', 43, 0}} {
		require.True(t, IsPicture(Sniff(data)))
		_, err := Resolve("page.txt", data)
		require.ErrorIs(t, err, ErrTypeMismatch)
		_, _, err = ResolveEncoded(t.Context(), "page.txt", data, EncodingWindows1252)
		require.Error(t, err)
	}
}
