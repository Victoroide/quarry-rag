package extractor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/domain"
)

// FuzzExtractMail checks what holds for every message. A file whose bytes are known is a part
// of each one, and no line of its code may be in the text.
func FuzzExtractMail(f *testing.F) {
	file := codedFile(800)
	for _, seed := range []string{
		"Subject: a\nFrom: Jane <jane@example.org>\nTo: b@example.org\n\nText\n> quoted",
		"Subject: =?utf-8?Q?M=C3=A4rz?= =?iso-8859-1?B?5A==?=\nContent-Type: text/plain; charset=iso-2022-jp\nContent-Transfer-Encoding: base64\n\nGyRCRnxLXBsoQg==",
		"From: a\nContent-Type: multipart/alternative; boundary=\"b\"\n\n--b\n\nPlain\n--b\nContent-Type: text/html\nContent-Transfer-Encoding: quoted-printable\n\n<p>M=C3=A4rz<br>=\n</p>\n--b--",
		"Subject: a\nContent-Type: multipart/mixed; boundary=b\n\n--b\n\nText\n--b\nContent-Type: a/b\nContent-Disposition: attachment; filename*0*=utf-8''M%C3; filename*1*=%A4.pdf\nContent-Transfer-Encoding: base64\n\nFILE\n--b--",
		"Subject: a\n\nContent-Transfer-Encoding: base64\n\nFILE",
	} {
		f.Add([]byte(strings.ReplaceAll(seed, "FILE", file)))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			t.Skip()
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		text, files, err := ExtractMail(ctx, data)
		if errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("reading took 5 seconds")
		}
		if err == nil {
			checkMail(t, text, files)
		}
		message := "Subject: a\nContent-Type: multipart/mixed; boundary=outer-mark\n\n--outer-mark\n" + strings.ReplaceAll(string(data), "-----BEGIN ", "") +
			"\n--outer-mark\nContent-Type: application/pdf\nContent-Transfer-Encoding: base64\n\n" + file + "\n--outer-mark--"
		text, files, err = ExtractMail(ctx, []byte(message))
		if err != nil {
			return
		}
		checkMail(t, text, files)
		if !strings.Contains(string(data), file[:76]) && strings.Contains(text, file[:76]) {
			t.Fatal("the text holds the code of the attached file")
		}
	})
}

func checkMail(t *testing.T, text string, files []domain.Attachment) {
	t.Helper()
	if text == "" || !utf8.ValidString(text) || strings.ContainsAny(text, "\x00\r") || len(text) > domain.MaxContentBytes {
		t.Fatalf("empty, invalid or excessive text of %d bytes", len(text))
	}
	if len(files) > 0 && files[0].Type == "" {
		t.Fatal("a file has no type")
	}
	for _, file := range files {
		if file.Size < 0 || utf8.RuneCountInString(file.Name) > maxMailNameRunes || !utf8.ValidString(file.Name) || strings.ContainsAny(file.Name, "/\\\n\u202E") {
			t.Fatalf("file %q of %d bytes", file.Name, file.Size)
		}
	}
}
