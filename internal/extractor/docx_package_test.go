package extractor

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"testing"
)

// docxWithImages builds a document with empty images that no relationship names. The
// list of parts takes 71 bytes for each.
func docxWithImages(t *testing.T, images int) []byte {
	t.Helper()
	var file bytes.Buffer
	archive := zip.NewWriter(&file)
	document, err := archive.Create("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := document.Write([]byte(`<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Text next to images.</w:t></w:r></w:p></w:body></w:document>`)); err != nil {
		t.Fatal(err)
	}
	for i := range images {
		if _, err := archive.CreateRaw(&zip.FileHeader{Name: fmt.Sprintf("word/media/image%05d.png", i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	return file.Bytes()
}

func TestDOCXPartList(t *testing.T) {
	t.Run("within the limit", func(t *testing.T) {
		data := docxWithImages(t, 14000)
		if ft, err := Resolve("images.docx", data); err != nil || ft != FileTypeDOCX {
			t.Fatalf("type=%q, err=%v", ft, err)
		}
		got, err := New(FileTypeDOCX).Extract(t.Context(), bytes.NewReader(data))
		if err != nil || got != "Text next to images." {
			t.Fatalf("text=%q, err=%v", got, err)
		}
	})
	t.Run("over the limit", func(t *testing.T) {
		data := docxWithImages(t, 15000)
		if ft, err := Resolve("images.docx", data); !errors.Is(err, ErrUnsupportedType) {
			t.Fatalf("type=%q, err=%v", ft, err)
		}
		if _, err := New(FileTypeDOCX).Extract(t.Context(), bytes.NewReader(data)); !errors.Is(err, errDOCXPartList) {
			t.Fatalf("err=%v", err)
		}
	})
}
