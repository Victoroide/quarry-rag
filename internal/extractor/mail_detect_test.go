package extractor

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Victoroide/quarry-rag/internal/domain"
)

func TestResolveMessages(t *testing.T) {
	message := "Subject: a\nFrom: Jane\n\nText"
	for name, tt := range map[string]struct {
		file, data string
		want       FileType
		err        error
	}{
		"by its name":                {"note.eml", message, FileTypeEML, nil},
		"name in capitals":           {"NOTE.EML", message, FileTypeEML, nil},
		"any character set":          {"note.eml", message + "\xed\xc9\xd2", FileTypeEML, nil},
		"NUL character":              {"note.eml", message + "\x00", FileTypeEML, nil},
		"other text with the name":   {"note.eml", "Just words.", FileTypeEML, nil}, // its reader refuses it
		"other name":                 {"note.txt", message, FileTypeText, nil},
		"no extension":               {"note", message, FileTypeText, nil},
		"unknown extension":          {"note.msg", message, FileTypeText, nil},
		"PDF with the name":          {"note.eml", "%PDF-1.4\n%%EOF", "", ErrTypeMismatch},
		"RTF with the name":          {"note.eml", `{\rtf1 a}`, "", ErrUnsupportedType},
		"empty":                      {"note.eml", "", "", ErrUnsupportedType},
		"other set without the name": {"note.txt", message + "\xed\xc9\xd2", "", ErrUnsupportedType},
	} {
		t.Run(name, func(t *testing.T) {
			ft, err := Resolve(tt.file, []byte(tt.data))
			require.ErrorIs(t, err, tt.err)
			require.Equal(t, tt.want, ft)
		})
	}
	_, _, err := ResolveEncoded(t.Context(), "note.eml", []byte(message+"\xe4"), EncodingWindows1252)
	require.ErrorIs(t, err, ErrEncodingNotRead, "a message names its own character sets")
}

func TestSandboxReadsMessages(t *testing.T) {
	sandbox, err := NewSandbox(SandboxConfig{})
	require.NoError(t, err)
	data := mailOf("Subject: a\nContent-Type: multipart/mixed; boundary=b\n\n--b\n\nUse <b>.\n--b\nContent-Type: image/png; name=<ä>.png\n\nx\n--b--")
	want, files, err := ExtractMail(t.Context(), data)
	require.NoError(t, err)
	text, listed, err := sandbox.ExtractMail(t.Context(), data)
	require.NoError(t, err)
	require.Equal(t, want, text)
	require.Equal(t, files, listed)
	require.Equal(t, []domain.Attachment{{Name: "<ä>.png", Type: "image/png", Size: 1}}, listed)

	text, err = sandbox.Extract(t.Context(), FileTypeEML, data)
	require.NoError(t, err)
	require.Equal(t, want, text)

	_, files, err = sandbox.ExtractMail(t.Context(), mailOf("Subject: a\n\nText"))
	require.NoError(t, err)
	require.Empty(t, files)

	_, _, err = sandbox.ExtractMail(t.Context(), mailOf("Subject: a\nContent-Type: application/pkcs7-mime\n\nAAAA"))
	require.True(t, strings.HasSuffix(err.Error(), ": "+ErrEncryptedDocument.Error()), "%v", err)
	_, _, err = sandbox.ExtractMail(t.Context(), mailOf("Subject: a\n\n"+strings.Repeat("word ", domain.MaxContentBytes/5)))
	require.ErrorIs(t, err, ErrContentTooLarge)
	_, _, err = sandbox.ExtractMail(t.Context(), []byte("Just words."))
	require.Error(t, err)
	require.False(t, errors.Is(err, ErrExtractionUnavailable))
}
