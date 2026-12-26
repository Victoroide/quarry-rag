package extractor

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil"
)

// mailOf writes a message with the line breaks of mail.
func mailOf(lines ...string) []byte {
	return []byte(strings.ReplaceAll(strings.Join(lines, "\n"), "\n", "\r\n"))
}

// fileBytes are the bytes of a file, without any structure.
func fileBytes(n int) []byte {
	data := make([]byte, n)
	state := uint32(7)
	for i := range data {
		state = state*1664525 + 1013904223
		data[i] = byte(state >> 24)
	}
	return data
}

// codedFile is a file in base64 with lines of 76 characters.
func codedFile(n int) string {
	coded := base64.StdEncoding.EncodeToString(fileBytes(n))
	var lines []string
	for len(coded) > 76 {
		lines, coded = append(lines, coded[:76]), coded[76:]
	}
	return strings.Join(append(lines, coded), "\n")
}

func TestExtractMail(t *testing.T) {
	const top = "Subject: Prices\nFrom: Jane <jane@example.org>\n"
	const head = "Subject: Prices\nFrom: Jane <jane@example.org>"
	const mixed = top + "Content-Type: multipart/mixed; boundary=b\n\n--b\n"
	const alternative = top + "Content-Type: multipart/alternative; boundary=b\n\n--b\n"
	pdf := domain.Attachment{Name: "list.pdf", Type: "application/pdf", Size: 500}
	pdfPart := "Content-Type: application/pdf; name=list.pdf\nContent-Transfer-Encoding: base64\n\n" + codedFile(500)
	for name, tt := range map[string]struct {
		mail  string
		want  string // after the subject and the sender, if head is not set
		files []domain.Attachment
		all   bool // want is the whole text
	}{
		"fields in a fixed order": {
			mail: "Received: from a.example by b.example\nDate: Tue, 3 Mar 2026 10:22:33 +0100\nBcc: hidden@example.org\nCc: c@example.org\n" +
				"To: a@example.org,\n b@example.org\nTo: d@example.org\nFrom: Jane\nSubject: One\nSubject: Two\nDKIM-Signature: v=1\n\nText",
			want: "Subject: One\nFrom: Jane\nTo: a@example.org, b@example.org, d@example.org\nCc: c@example.org\nDate: Tue, 3 Mar 2026 10:22:33 +0100\n\nText",
			all:  true,
		},
		"line of a mailbox and byte order mark": {mail: "\uFEFF\nFrom jane Tue Mar 3\n" + top + "\nText", want: "Text"},
		"space before the colon":                {mail: "Subject : Prices\nFrom: Jane <jane@example.org>\n\nText", want: "Text"},
		"no empty line after the header":        {mail: top + "This is the text.\n\nIt goes on.", want: "This is the text.\n\nIt goes on."},
		"quoted-printable with faults": {
			mail: top + "Content-Type: text/plain; charset=utf-8\nContent-Transfer-Encoding: Quoted-Printable\n\nM=C3=A4rz 2=3D2, 3 = 3, a=ZZ, long=  \n word=\n",
			want: "März 2=2, 3 = 3, a=ZZ, long word",
		},
		"base64 with a wrong character, no padding and a plain line behind": {
			mail: top + "Content-Type: text/plain; charset=utf-8\nContent-Transfer-Encoding: base64\n\nTcOk!cnog\naXN0IGRhLg\n_____________\nA mailing list",
			want: "März ist da.\n_____________\nA mailing list",
		},
		"text that is only named base64": {mail: top + "Content-Transfer-Encoding: base64\n\nThis is no code at all.", want: "This is no code at all."},
		"character sets": {
			mail: mixed + "Content-Type: text/plain; charset=iso-8859-1\n\nM\xe4rz\n--b\nContent-Type: text/plain; charset=\"KOI8-R\"\n\n\xed\xc9\xd2\n" +
				"--b\nContent-Type: text/plain; charset=iso-2022-jp\n\n\x1b$BF|K\\\x1b(B\n--b\nContent-Type: text/plain; charset=gb2312\n\n\xd6\xd0\xce\xc4\n--b--",
			want: "März\n\nМир\n\n日本\n\n中文",
		},
		"wrong, unknown and missing names of character sets": {
			mail: mixed + "Content-Type: text/plain; charset=iso-8859-1\n\nMärz\n--b\nContent-Type: text/plain; charset=utf-8\n\nM\xe4rz\n" +
				"--b\nContent-Type: text/plain; charset=x-unknown\n\nM\xe4rz\n--b\n\nM\xe4rz\n--b\nContent-Type: text/plain; charset=utf-8\n\nMärz \xff\n--b--",
			want: "März\n\nMärz\n\nMärz\n\nMärz\n\nMärz \uFFFD",
		},
		"unknown types": {mail: mixed + "Content-Type: text\n\nOne\n--b\nContent-Type: text/x-patch\n\nTwo\n--b\nContent-Type:\n\nThree\n--b--", want: "One\n\nTwo\n\nThree"},
		"quoted answers": {
			mail: top + "\nJane wrote:\n> > Old\n>> Older\n>\n> Answer\n>     code\n a > b",
			want: "Jane wrote:\nOld\nOlder\n\nAnswer\n    code\n a > b",
		},
		"plain text before a page": {
			mail:  alternative + "Content-Type: text/html\n\n<p>Page</p>\n--b\n\nPlain\n--b\n" + pdfPart + "\n--b--",
			want:  "Plain\n\nAttached files: list.pdf",
			files: []domain.Attachment{pdf},
		},
		"page if the plain text is empty": {
			mail: alternative + "\n \n--b\nContent-Type: text/html\n\n<style>p{}</style><p>M&auml;rz<br>is<b> here</b></p><img src=\"data:image/png;base64,AAAA\">\n--b--",
			want: "März\nis here",
		},
		"character set of a page": {
			mail: top + "Content-Type: text/html\n\n<html><meta charset=\"windows-1252\"><p>M\xe4rz</p></html>",
			want: "März",
		},
		"file inside an alternative": {
			mail: alternative + "\nPlain\n--b\nContent-Type: multipart/mixed; boundary=\"b 1\"\n\n--b 1\nContent-Type: text/html\n\nPage\n--b 1\n" +
				pdfPart + "\n--b 1--\n--b--",
			want:  "Plain\n\nAttached files: list.pdf",
			files: []domain.Attachment{pdf},
		},
		"text files": {
			mail: mixed + "Content-Type: text/plain; name=shown.txt\nContent-Disposition: inline; filename=shown.txt\n\nShown\n" +
				"--b\nContent-Type: text/plain\nContent-Disposition: attachment; filename=notes.txt\n\nNotes\n" +
				"--b\nContent-Type: text/calendar\n\nBEGIN:VCALENDAR\n--b--",
			want: "Shown\n\nAttached files: notes.txt",
			files: []domain.Attachment{
				{Name: "notes.txt", Type: "text/plain", Size: 5}, {Type: "text/calendar", Size: 15},
			},
		},
		"attached messages": {
			mail: top + "Content-Type: multipart/digest; boundary=b\n\n--b\n\nSubject: =?utf-8?Q?M=C3=A4rz?=\n\nInner text\n--b\nContent-Type: message/rfc822; name=a.eml\n\nInner\n--b--",
			want: "Attached files: März, a.eml",
			files: []domain.Attachment{
				{Name: "März", Type: "message/rfc822", Size: 44}, {Name: "a.eml", Type: "message/rfc822", Size: 5},
			},
		},
		"signed message": {
			mail: top + "Content-Type: multipart/signed; boundary=b\n\n--b\n\nText\n--b\nContent-Type: application/pgp-signature\n\nAAAA\n--b--",
			want: "Text",
		},
		"no end mark, and text around the parts": {
			mail: top + "Content-Type: multipart/mixed; boundary=\"b\"\n\nPreamble\n--b\n\nText\n--b \n\nLast", want: "Text\n\nLast",
		},
		"text after the end mark": {mail: mixed + "\nText\n--b--\nEpilogue\n--b\n\nMore", want: "Text"},
		"boundary that starts another": {
			mail: mixed + "Content-Type: multipart/mixed; boundary=bb\n\n--bb\n\nOne\n--bb--\n--b\n\nTwo\n--b--", want: "One\n\nTwo",
		},
		"file cut off": {
			mail:  mixed + "\nText\n--b\n" + pdfPart[:len(pdfPart)-101],
			want:  "Text\n\nAttached files: list.pdf",
			files: []domain.Attachment{{Name: "list.pdf", Type: "application/pdf", Size: 426}},
		},
		"file named as text": {
			mail:  mixed + "Content-Type: text/plain; name=a.bin\nContent-Transfer-Encoding: base64\n\n" + codedFile(500) + "\n--b--",
			want:  "Attached files: a.bin",
			files: []domain.Attachment{{Name: "a.bin", Type: "application/octet-stream", Size: 500}},
		},
		"broken line between text and file": {
			mail: mixed + "\nText\n-b\n" + strings.ReplaceAll(pdfPart, codedFile(500), codedFile(700)) + "\n--b--",
			want: "Text\n-b\nContent-Type: application/pdf; name=list.pdf\nContent-Transfer-Encoding: base64",
		},
		"words in lines of capitals, keys and tokens": {
			mail: top + "\nBegin 2026 stock:\nPALLETS 45\nBOXES 300\nEnd\n" + codedFile(144) + "\nPut these three keys into the store.",
			want: "Begin 2026 stock:\nPALLETS 45\nBOXES 300\nEnd\n" + codedFile(144) + "\nPut these three keys into the store.",
		},
		"file behind a header that is cut": {
			mail: top + "goes on without a space\nContent-Type: multipart/mixed; boundary=b\n\n--b\n\nText\n--b\n" + strings.ReplaceAll(pdfPart, codedFile(500), codedFile(700)) + "\n--b--",
			want: "goes on without a space\nContent-Type: multipart/mixed; boundary=b\n\n--b\n\nText\n--b\nContent-Type: application/pdf; name=list.pdf\n" +
				"Content-Transfer-Encoding: base64\n\n\n--b--",
		},
		"page that is not chosen and too large": {
			mail: alternative + "\nPlain\n--b\nContent-Type: text/html\n\n<img src=\"data:image/png;base64," + strings.Repeat("A", maxMailTextBytes) + "\">\n--b--",
			want: "Plain",
		},
		"encrypted text behind a readable one": {
			mail:  mixed + "\nThe password follows.\n--b\n\n-----BEGIN PGP MESSAGE-----\n\nAAAA\n-----END PGP MESSAGE-----\n--b--",
			want:  "The password follows.",
			files: []domain.Attachment{{Type: "text/plain", Size: 62}},
		},
		"Japanese without a character set": {mail: top + "\n\x1b$BF|K\\\x1b(B", want: "日本"},
		"control characters":               {mail: top + "\nOne\x00 a\x07b\n\tTwo\vThree\n", want: "One a b\n\tTwo\nThree"},
		"signs that are no quotes":         {mail: top + "\nRebate:\n>10 pieces\n>= 5 boxes\n>>3\n> 7\n>text", want: "Rebate:\n>10 pieces\n>= 5 boxes\n>3\n7\ntext"},
		"digests and sequences": {
			mail: top + "\nDigests:\n" + strings.Repeat(strings.Repeat("0a1b", 16)+"\n", 12) + "Gene:\n" + strings.Repeat(strings.Repeat("ACGT", 15)+"\n", 12) + "end",
			want: "Digests:\n" + strings.Repeat(strings.Repeat("0a1b", 16)+"\n", 12) + "Gene:\n" + strings.Repeat(strings.Repeat("ACGT", 15)+"\n", 12) + "end",
		},
		"words around the code of a file":        {mail: top + "\nSee file\n" + codedFile(700) + "\nRegards, Jane", want: "See file\n\nRegards, Jane"},
		"word behind the full lines of its code": {mail: top + "\nSee file\n" + codedFile(684) + "\nRegards", want: "See file\n\nRegards"},
		"message without line feeds":             {mail: strings.ReplaceAll(mixed+"\nText\n--b\n"+pdfPart+"\n--b--", "\n", "\r"), want: "Text\n\nAttached files: list.pdf", files: []domain.Attachment{pdf}},
		"only a header":                          {mail: "Subject: Prices\nFrom: Jane <jane@example.org>", want: ""},
	} {
		t.Run(name, func(t *testing.T) {
			text, files, err := ExtractMail(t.Context(), mailOf(tt.mail))
			require.NoError(t, err)
			want := tt.want
			if !tt.all {
				want = strings.TrimSpace(head + "\n\n" + tt.want)
			}
			require.Equal(t, want, text)
			require.Equal(t, tt.files, files)
		})
	}
}

func TestExtractMailHeaderText(t *testing.T) {
	for name, tt := range map[string]struct{ field, want string }{
		"two words of one letter":          {"=?utf-8?B?TcM=?= =?utf-8?B?pHJ6?=", "März"},
		"set of Windows with another name": {"=?ISO-8859-1?Q?=93a=94?= =?us-ascii?Q?_b=85?=", "“a” b…"},
		"words and text":                   {"Re: =?iso-8859-1?q?M=E4rz_2?= and =?UTF-8*de?Q?=C3=A4?=", "Re: März 2 and ä"},
		"words of two sets":                {"=?iso-8859-1?q?=E4?=\n =?utf-8?q?=C3=A4?=", "ää"},
		"word with spaces and no space":    {"a=?utf-8?Q?b c?=d", "ab cd"},
		"space at the end of a word":       {"=?utf-8?Q?one_?= =?utf-8?Q?two?= =?utf-8?B?IHRocmVlIA==?= =?utf-8?Q?four=20?=\n =?utf-8?Q?five?=", "one two three four five"},
		"question marks":                   {"=?utf-8?Q?Why??=", "Why?"},
		"bytes of UTF-8":                   {"März", "März"},
		"bytes of the message's set":       {"\xed\xc9\xd2", "Мир"},
		"characters that turn text":        {"a\u202Egpj.exe\u2066 b\u200D\x07c", "agpj.exe b\u200D c"},
		"folded":                           {"one\n\ttwo\n   three", "one two three"},
	} {
		t.Run(name, func(t *testing.T) {
			text, _, err := ExtractMail(t.Context(), mailOf("Content-Type: text/plain; charset=koi8-r", "Subject: "+tt.field, "", ""))
			require.NoError(t, err)
			require.Equal(t, "Subject: "+tt.want, text)
		})
	}
}

// A header has bytes without any coding, and only the parts name a character set.
func TestExtractMailHeaderInTheSetOfTheText(t *testing.T) {
	text, files, err := ExtractMail(t.Context(), mailOf("Subject: \xbc\xdb\xb8\xf1", "Content-Type: multipart/mixed; boundary=b", "",
		"--b", "Content-Type: text/plain; charset=gb2312", "", "\xd6\xd0\xce\xc4", "--b", "Content-Type: image/png; name=\"\xbc\xdb.png\"", "", "x", "--b--"))
	require.NoError(t, err)
	require.Equal(t, "Subject: 价格\n\n中文\n\nAttached files: 价.png", text)
	require.Equal(t, []domain.Attachment{{Name: "价.png", Type: "image/png", Size: 1}}, files)
}

func TestExtractMailNamesInTheSetOfALaterText(t *testing.T) {
	text, files, err := ExtractMail(t.Context(), mailOf("Subject: a", "Content-Type: multipart/mixed; boundary=b", "",
		"--b", "Content-Type: image/png", "Content-Disposition: attachment; filename=\xc6\xc0.png", "", "x", "--b", "Content-Type: text/plain; charset=koi8-r", "", "\xed\xc9\xd2", "--b--"))
	require.NoError(t, err)
	require.Equal(t, "Subject: a\n\nМир\n\nAttached files: фю.png", text)
	require.Len(t, files, 1)
}

func TestExtractMailDataTypes(t *testing.T) {
	for kind, isFile := range map[string]bool{
		"text/calendar": true, "text/css": true, "text/csv": true, "text/directory": true, "text/javascript": true,
		"text/rfc822-headers": true, "text/rtf": true, "text/vcard": true, "text/x-vcard": true, "text/xml": true,
		"text/plain": false, "text/markdown": false, "text/enriched": false, "text/x-diff": false,
	} {
		for disposition, attached := range map[string]bool{"": false, "inline": false, "attachment": true, "x-other": true} {
			text, files, err := ExtractMail(t.Context(), mailOf("Subject: a", "Content-Type: multipart/mixed; boundary=b", "",
				"--b", "Content-Type: "+kind, "Content-Disposition: "+disposition, "", "Words", "--b--"))
			require.NoError(t, err)
			if isFile || attached {
				require.Equal(t, "Subject: a", text, "%s, %s", kind, disposition)
				require.Equal(t, []domain.Attachment{{Type: kind, Size: 5}}, files)
				continue
			}
			require.Equal(t, "Subject: a\n\nWords", text, "%s, %s", kind, disposition)
			require.Empty(t, files)
		}
	}
	text, files, err := ExtractMail(t.Context(), mailOf("Subject: a", "Content-Type: text/csv", "Content-Disposition: attachment", "", "Words"))
	require.NoError(t, err)
	require.Equal(t, "Subject: a\n\nWords", text, "the message itself is no file")
	require.Empty(t, files)
}

func TestExtractMailCharacterSets(t *testing.T) {
	const japaneseWords, chinese = "\x1b$BF|K\\\x1b(B", "\xd6\xd0\xce\xc4"
	for set, tt := range map[string]struct{ bytes, want string }{
		"cp932": {"\x93\xfa\x96\x7b", "日本"}, "cp936": {chinese, "中文"}, "cp949": {"\xc7\xd1\xb1\xdb", "한글"}, "cp950": {"\xa4\xa4\xa4\xe5", "中文"},
		"cp50220": {japaneseWords, "日本"}, "iso-2022-jp-ms": {japaneseWords, "日本"}, "ISO-2022-JP": {japaneseWords, "日本"},
		"utf-16": {"\xff\xfeM\x00\xe4\x00", "Mä"}, "UTF-16BE": {"\x00M\x00\xe4", "Mä"},
		"cp437": {"M\x84rz", "März"}, "ibm850": {"M\x84rz", "März"}, // from the second table
		"windows-1251": {"\xcc\xe8\xf0", "Мир"}, "iso-8859-15": {"5 \xa4", "5 €"}, "us-ascii": {"M\xe4rz", "März"},
		"iso-8859-1": {"\x93M\xe4rz\x94", "“März”"}, "'utf-8'": {"März", "März"}, "utf-8 format=flowed": {"März", "März"},
	} {
		for _, coded := range []bool{false, true} {
			body, coding := tt.bytes, "8bit"
			if coded {
				body, coding = base64.StdEncoding.EncodeToString([]byte(tt.bytes)), `"base64"`
			}
			text, files, err := ExtractMail(t.Context(), []byte("Subject: a\nContent-Type: text/plain; charset="+set+"\nContent-Transfer-Encoding: "+coding+"\n\n"+body))
			require.NoError(t, err)
			require.Equal(t, "Subject: a\n\n"+tt.want, text, set)
			require.Empty(t, files)
		}
	}
}

func TestExtractMailEncryptedParts(t *testing.T) {
	const pgp = "Content-Type: multipart/encrypted; boundary=c\n\n--c\nContent-Type: application/pgp-encrypted\n\nVersion: 1\n--c\nContent-Type: application/octet-stream; name=encrypted.asc\n\nAAAA\n--c--"
	for name, tt := range map[string]struct {
		text, part string
		file       domain.Attachment // none if the message is refused
	}{
		"PGP behind a text":           {"Words", pgp, domain.Attachment{Name: "encrypted.asc", Type: "application/octet-stream", Size: 4}},
		"PGP behind an empty text":    {" ", pgp, domain.Attachment{}},
		"S/MIME behind a text":        {"Words", "Content-Type: application/pkcs7-mime; name=a.p7m\n\nAAAA", domain.Attachment{Name: "a.p7m", Type: "application/pkcs7-mime", Size: 4}},
		"S/MIME behind an empty text": {" ", "Content-Type: application/x-pkcs7-mime; smime-type=\"enveloped-data\"\n\nAAAA", domain.Attachment{}},
		"S/MIME with a newer method":  {" ", "Content-Type: application/pkcs7-mime; smime-type=authEnveloped-data\n\nAAAA", domain.Attachment{}},
		"S/MIME that is only signed":  {" ", "Content-Type: application/x-pkcs7-mime; smime-type=signed-data; name=a.p7m\n\nAAAA", domain.Attachment{Name: "a.p7m", Type: "application/x-pkcs7-mime", Size: 4}},
	} {
		t.Run(name, func(t *testing.T) {
			text, files, err := ExtractMail(t.Context(), mailOf("Subject: a\nContent-Type: multipart/mixed; boundary=b\n\n--b\n\n"+tt.text+"\n--b\n"+tt.part+"\n--b--"))
			if tt.file == (domain.Attachment{}) {
				require.ErrorIs(t, err, ErrEncryptedDocument)
				return
			}
			require.NoError(t, err)
			require.Equal(t, strings.TrimSpace("Subject: a\n\n"+strings.TrimSpace(tt.text))+"\n\nAttached files: "+tt.file.Name, text)
			require.Equal(t, []domain.Attachment{tt.file}, files)
		})
	}
}

func TestExtractMailFileNames(t *testing.T) {
	long := strings.Repeat("ä", 300)
	for name, tt := range map[string]struct{ field, want string }{
		"plain":                   {"attachment; filename=a.pdf", "a.pdf"},
		"no quotes around spaces": {"attachment; filename=my price list.pdf; size=3", "my price list.pdf"},
		"no semicolon":            {`attachment filename="a.pdf"`, "a.pdf"},
		"no closing quote":        {`attachment; filename="a b.pdf`, "a b.pdf"},
		"semicolon and quote":     {`attachment; filename="a;\"b\".pdf"`, `a;"b".pdf`},
		"named set":               {"attachment; filename=x; filename*=iso-8859-1'de'M%E4rz%2.pdf", "März%2.pdf"},
		"divided":                 {"attachment; filename*1*=%A4rz; filename*0*=utf-8''M%C3; filename*2=\".pdf\"", "März.pdf"},
		"divided words":           {"attachment; filename*0=\"=?utf-8?Q?M=C3=A4\"; filename*1=\"rz.pdf?=\"", "März.pdf"},
		"word":                    {`attachment; filename="=?utf-8?B?TcOkcnoucGRm?="`, "März.pdf"},
		"paths":                   {`attachment; filename="..\\..\\C:\dir/a.pdf"`, "a.pdf"},
		"only dots":               {`attachment; filename="../.."`, ""},
		"hidden direction":        {"attachment; filename=\"a\u202Efdp.\x01exe\"", "afdp. exe"},
		"long":                    {"attachment; filename=\"" + long + ".pdf\"", strings.Repeat("ä", 196) + ".pdf"},
	} {
		t.Run(name, func(t *testing.T) {
			_, files, err := ExtractMail(t.Context(), mailOf("Subject: a", "Content-Type: application/pdf", "Content-Disposition: "+tt.field, "", ""))
			require.NoError(t, err)
			require.Equal(t, []domain.Attachment{{Name: tt.want, Type: "application/pdf"}}, files)
		})
	}
	_, files, err := ExtractMail(t.Context(), mailOf("Subject: a", "Content-Type: a/<b>; name=a.pdf", "", "x"))
	require.NoError(t, err)
	require.Equal(t, []domain.Attachment{{Name: "a.pdf", Type: "application/octet-stream", Size: 1}}, files)
}

func TestExtractMailNamesOfMessagesHoldNoPath(t *testing.T) {
	for subject, want := range map[string]string{"../../notes/list": ".._.._notes_list", `=?utf-8?Q?a=5Cb?=`: "a_b", "Offer 1/2": "Offer 1_2", "..": "", "": ""} {
		_, files, err := ExtractMail(t.Context(), mailOf("Subject: a", "Content-Type: message/rfc822", "", "Subject: "+subject, "", "x"))
		require.NoError(t, err)
		require.Equal(t, want, files[0].Name, subject)
	}
}

func nestedMail(depth int) string {
	var b strings.Builder
	b.WriteString("Subject: a\n")
	for i := range depth {
		fmt.Fprintf(&b, "Content-Type: multipart/mixed; boundary=b%d\n\n--b%d\n", i, i)
	}
	return b.String() + "\nText"
}

func TestExtractMailRefuses(t *testing.T) {
	const encrypted = "Content-Type: application/pkcs7-mime; name=smime.p7m"
	for name, tt := range map[string]struct {
		mail string
		want error
	}{
		"no header":                        {"Just a text.\n\nSubject: a", errNotMail},
		"other fields only":                {"Name: a\n\nText", errNotMail},
		"nothing in it":                    {"Received: a\n\n \n", ErrNoText},
		"no boundary named":                {"Subject: a\nContent-Type: multipart/mixed\n\nText", errMailBoundary},
		"long boundary":                    {"Subject: a\nContent-Type: multipart/mixed; boundary=" + strings.Repeat("b", maxMailBoundary+1) + "\n\n--" + strings.Repeat("b", maxMailBoundary+1) + "\n\nText", errMailBoundary},
		"boundary never used":              {"Subject: a\nContent-Type: multipart/mixed; boundary=b\n\nText\n--c", errMailBoundary},
		"too many parts":                   {"Subject: a\nContent-Type: multipart/mixed; boundary=b\n" + strings.Repeat("\n--b\n", maxMailParts), errMailParts},
		"too many levels":                  {nestedMail(maxMailDepth + 1), errMailDepth},
		"long header":                      {"Subject: a\nTo: " + strings.Repeat("a@example.org,\n ", maxMailHeaderBytes/14) + "\n\nText", errMailHeader},
		"long headers":                     {"Subject: a\nContent-Type: multipart/mixed; boundary=b\n" + strings.Repeat("\n--b\nX-A: "+strings.Repeat("a", maxMailHeaderBytes-100)+"\n", 5), errMailHeader},
		"long text":                        {"Subject: a\n\n" + strings.Repeat("word ", domain.MaxContentBytes/5), ErrContentTooLarge},
		"long source":                      {"Subject: a\nContent-Type: text/html\n\n<p>" + strings.Repeat("<b></b>", maxMailTextBytes/7) + "</p>", ErrContentTooLarge},
		"encrypted with PGP":               {"Subject: a\nContent-Type: multipart/encrypted; boundary=b\n\n--b--", ErrEncryptedDocument},
		"encrypted with PGP in the text":   {"Subject: a\n\n-----BEGIN PGP MESSAGE-----\n\nAAAA\n-----END PGP MESSAGE-----", ErrEncryptedDocument},
		"encrypted with S/MIME":            {"Subject: a\n" + encrypted + "; smime-type=enveloped-data\n\nAAAA", ErrEncryptedDocument},
		"encrypted, with a line of a list": {"Subject: a\nContent-Type: multipart/mixed; boundary=b\n\n--b\n" + encrypted + "\n\nAAAA\n--b\n\nA list", ErrEncryptedDocument},
	} {
		t.Run(name, func(t *testing.T) {
			text, files, err := ExtractMail(t.Context(), mailOf(tt.mail))
			require.ErrorIs(t, err, tt.want)
			require.Empty(t, text)
			require.Empty(t, files)
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err := ExtractMail(ctx, mailOf("Subject: a", "", "Text"))
	require.ErrorIs(t, err, context.Canceled)
}

func TestExtractMailAtTheLimits(t *testing.T) {
	text, _, err := ExtractMail(t.Context(), mailOf(nestedMail(maxMailDepth)))
	require.NoError(t, err)
	require.Equal(t, "Subject: a\n\nText", text)

	parts := "Subject: a\nContent-Type: multipart/mixed; boundary=b\n\n" + strings.Repeat("--b\nContent-Type: image/png\n\n\n", maxMailParts-1)
	_, files, err := ExtractMail(t.Context(), mailOf(parts))
	require.NoError(t, err)
	require.Len(t, files, maxMailParts-1)
}

// Every input is made so that reading it again for each of its elements would show.
func TestExtractMailInLinearTime(t *testing.T) {
	for name, build := range map[string]func(n int) string{
		"encoded words":      func(n int) string { return "Subject: " + strings.Repeat("=?utf-8?Q?a?= ", n) },
		"open encoded words": func(n int) string { return "Subject: " + strings.Repeat("=?utf-8?Q?", n) },
		"words that fail":    func(n int) string { return "Subject: " + strings.Repeat("=?a?B?!! ", n) + "?=" },
		"parameters":         func(n int) string { return "Subject: a\nContent-Type: a/b" + strings.Repeat(";a=\"", n) },
		"divided name": func(n int) string {
			var b strings.Builder
			b.WriteString("Subject: a\nContent-Type: a/b")
			for i := range n {
				fmt.Fprintf(&b, ";name*%d=a", i)
			}
			return b.String()
		},
		"boundaries of a prefix": func(n int) string {
			return "Subject: a\nContent-Type: multipart/mixed; boundary=" + strings.Repeat("b", 1000) + "\n\n" + strings.Repeat("--"+strings.Repeat("b", 999)+"\n", n/100)
		},
		"padding in base64": func(n int) string {
			return "Subject: a\nContent-Transfer-Encoding: base64\n\n" + strings.Repeat("YQ==", n)
		},
		"quotes":            func(n int) string { return "Subject: a\n\n" + strings.Repeat("> ", n) },
		"open keys":         func(n int) string { return "Subject: a\n\n" + strings.Repeat("-----BEGIN A\n", n) },
		"lines like a file": func(n int) string { return "Subject: a\n\n" + strings.Repeat(strings.Repeat("A", 76)+"\n", n/10) },
	} {
		t.Run(name, func(t *testing.T) {
			linear, short, long := testutil.GrowsLinearlyInCPUTime(4000, func(n int) {
				_, _, _ = ExtractMail(context.Background(), []byte(build(n))) //nolint:usetesting // The context is not what is measured.
			})
			require.True(t, linear, "%s, then %s for four times the input", short, long)
		})
	}
}
