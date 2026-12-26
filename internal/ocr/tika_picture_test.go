package ocr

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/stretchr/testify/require"
)

// tikaPicture is the XHTML of Tika 4 for a picture: no page, only the recognized text.
func tikaPicture(text string) string {
	return `<html xmlns="http://www.w3.org/1999/xhtml"><head><meta name="X-TIKA:Parsed-By" content="org.apache.tika.parser.ocr.TesseractOCRParser" /><title></title></head>` +
		`<body><div class="ocr">` + text + "\n</div>\n</body></html>"
}

func readPicture(t *testing.T, tika *Tika, kind extractor.FileType) (string, error) {
	t.Helper()
	return tika.Extract(t.Context(), domain.Job{Document: domain.Document{ID: "doc", FileType: new(string(kind))}})
}

func TestTikaSendsTheTypeOfThePicture(t *testing.T) {
	for kind, want := range map[extractor.FileType]string{
		extractor.FileTypePNG: "image/png", extractor.FileTypeJPEG: "image/jpeg", extractor.FileTypeTIFF: "image/tiff",
		extractor.FileTypePDF: "application/pdf", extractor.FileTypeText: "application/pdf",
	} {
		t.Run(string(kind), func(t *testing.T) {
			var got string
			tika := tikaServer(t, 1, func(rw http.ResponseWriter, r *http.Request) {
				got = r.Header.Get("Content-Type")
				tikaAnswer(tikaPages("Text of the page"), nil)(rw, r)
			})
			_, _ = readPicture(t, tika, kind)
			require.Equal(t, want, got)
		})
	}
}

func TestTikaReadsAPicture(t *testing.T) {
	const want = "Article 1\n\nSubject-matter & objectives"
	recognized := tikaPicture("Article 1\n\nSubject-matter &amp; objectives")
	for name, tc := range map[string]struct{ content, want string }{
		"recognized text":                   {recognized, want},
		"head that is left out":             {strings.Replace(recognized, "<title></title>", "<title>HEAD</title>", 1), want},
		"text outside the recognized text":  {strings.Replace(recognized, "<body>", "<body><p>OUTSIDE</p>", 1), want},
		"body without a recognized element": {`<html><head><title>HEAD</title></head><body><p>Article 1</p><p>Subject-matter &amp; objectives</p></body></html>`, "Article 1\nSubject-matter & objectives"},
	} {
		t.Run(name, func(t *testing.T) {
			text, err := readPicture(t, tikaServer(t, 1, tikaAnswer(tc.content, nil)), extractor.FileTypePNG)
			require.NoError(t, err)
			require.Equal(t, tc.want, text)
			require.Empty(t, domain.ScanSections(text), "one page has no page borders")
		})
	}
}

func TestTikaPictureAnswersThatStoreNoText(t *testing.T) {
	timeout := "org.apache.tika.exception.TikaTimeoutException: requested=1500ms SECRET"
	for name, tc := range map[string]struct {
		content string
		extra   map[string]any
		want    error
		hard    bool
	}{
		"no text":              {content: tikaPicture(""), want: ErrNoText},
		"almost no text":       {content: tikaPicture("  .\n  "), want: ErrNoText},
		"no element":           {content: `<html><head><title>x</title></head><body></body></html>`, want: ErrNoText},
		"error in the file":    {content: tikaPicture("Text of the picture"), extra: map[string]any{"tk:exception:org.apache.tika.parser.ocr.TesseractOCRParser": "SECRET"}},
		"warning":              {content: tikaPicture("Text of the picture"), extra: map[string]any{"tk:ocr-warnings": []string{"SECRET"}}},
		"deadline":             {content: tikaPicture("Text of the picture"), extra: map[string]any{"tk:task-deadline-reached": true}, hard: true},
		"timeout in the error": {content: tikaPicture("Text of the picture"), extra: map[string]any{"tk:exception:x": timeout}, hard: true},
		"not XML":              {content: "<html><body><div>", want: errTikaAnswer},
		"too much text":        {content: tikaPicture(strings.Repeat("word ", domain.MaxContentBytes/5+1)), want: ErrTextLimit},
	} {
		t.Run(name, func(t *testing.T) {
			text, err := readPicture(t, tikaServer(t, 1, tikaAnswer(tc.content, tc.extra)), extractor.FileTypeJPEG)
			require.Error(t, err)
			require.Empty(t, text)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
			}
			require.Equal(t, tc.hard, errors.Is(err, ErrHardScan))
			require.NotContains(t, err.Error(), "SECRET")
		})
	}
}

func TestTikaPictureOfOnePage(t *testing.T) {
	var body []byte
	tika := tikaServer(t, 1, func(rw http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		tikaAnswer(tikaPicture("Text of the picture"), nil)(rw, r)
	})
	text, err := readPicture(t, tika, extractor.FileTypeTIFF)
	require.NoError(t, err)
	require.Equal(t, "Text of the picture", text)
	require.Equal(t, "%PDF scan", string(body), "the file is sent as stored")
}
