package extractor

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/testutil"
)

// docxWithImages builds a document with empty images that no relationship names. The
// list of parts takes 71 bytes for each.
func docxWithImages(t *testing.T, images int) []byte {
	t.Helper()
	return withImages(t, images, map[string]string{
		"word/document.xml": `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Text next to images.</w:t></w:r></w:p></w:body></w:document>`,
	})
}

func withImages(t *testing.T, images int, parts map[string]string) []byte {
	t.Helper()
	var file bytes.Buffer
	archive := zip.NewWriter(&file)
	for name, content := range parts {
		part, err := archive.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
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

func TestPPTXPartList(t *testing.T) {
	deck := testutil.PPTXDeck(testutil.PPTXBox("Text next to images."))
	got, err := New(FileTypePPTX).Extract(t.Context(), bytes.NewReader(withImages(t, 14000, deck)))
	if err != nil || got != "Text next to images." {
		t.Errorf("within the limit: text=%q, err=%v", got, err)
	}
	if _, err := New(FileTypePPTX).Extract(t.Context(), bytes.NewReader(withImages(t, 15000, deck))); !errors.Is(err, errDOCXPartList) {
		t.Errorf("over the limit: err=%v", err)
	}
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
