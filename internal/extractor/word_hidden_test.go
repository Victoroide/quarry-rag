package extractor

import (
	"bytes"
	"encoding/binary"
	"strconv"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/testutil/docxtest"
	"github.com/Victoroide/quarry-rag/internal/wordprocessingml"
	"github.com/stretchr/testify/require"
)

func docxFormatted(properties, text string) string {
	return `<w:r><w:rPr>` + properties + `</w:rPr><w:t xml:space="preserve">` + text + `</w:t></w:r>`
}

func docxHiddenRun(text string) string {
	return docxFormatted(`<w:b/><w:vanish/><w:sz w:val="16"/>`, text)
}

func TestDOCXHiddenTextIsLeftOut(t *testing.T) {
	r, hid, p := docxScriptText, docxHiddenRun, docxScriptParagraph
	inRun := func(content string) string { return `<w:r><w:rPr><w:vanish/></w:rPr>` + content + `</w:r>` }
	checkDOCXScriptRows(t, []docxScriptRow{
		{"between visible runs", p(r("The public price is 100 EUR."), hid(" Internal floor price: 60 EUR."), r(" Ask us.")), "The public price is 100 EUR. Ask us."},
		{"value off", p(docxFormatted(`<w:vanish w:val="0"/>`, "a "), docxFormatted(`<w:vanish w:val="false"/>`, "b "), docxFormatted(`<w:vanish w:val="off"/>`, "c")), "a b c"},
		{"value on", p(r("a"), docxFormatted(`<w:vanish w:val="1"/>`, "b"), docxFormatted(`<w:vanish w:val="true"/>`, "c"), docxFormatted(`<w:vanish w:val="on"/>`, "d")), "a"},
		{"hidden in the web layout only", p(r("Chapter "), docxFormatted(`<w:webHidden/>`, "12")), "Chapter 12"},
		{"formatting before a tracked change", p(r("a "), docxFormatted(`<w:rPrChange w:id="1" w:author="a"><w:rPr><w:vanish/></w:rPr></w:rPrChange>`, "b")), "a b"},
		{"next run", p(hid("gone"), r("a")), "a"},
		{"digits on both sides", p(r("1"), hid("99"), r("5")), "15"},
		{"raised digit after hidden text", p(r("10"), hid(" to the "), docxSup("2")), "10^2"},
		{"other content of the run", p(r("a"), inRun(`<w:tab/><w:br/><w:noBreakHyphen/><w:sym w:font="Symbol" w:char="F06D"/><w:t>x</w:t>`), r("b")), "ab"},
		{"text box", p(r("a"), inRun(`<w:drawing><w:txbxContent>`+p(r("gone"))+`</w:txbxContent></w:drawing>`)), "a"},
		{"field with a hidden result", p(r("Total "), `<w:r><w:fldChar w:fldCharType="begin"/></w:r><w:r><w:instrText>REF x</w:instrText></w:r><w:r><w:fldChar w:fldCharType="separate"/></w:r>`, hid("60 EUR"), `<w:r><w:fldChar w:fldCharType="end"/></w:r>`, r("due")), "Total due"},
		{"table cell", docxTableXML(docxRowXML(docxTextCellXML("a"), docxCellXML(p(hid("gone"))), docxTextCellXML("c"))), "a\tc"},
		{"paragraph between paragraphs", p(r("a")) + p(hid("gone")) + p(r("b")), "a\n\nb"},
		{"paragraph mark", `<w:p><w:pPr><w:rPr><w:vanish/></w:rPr></w:pPr>` + r("a") + `</w:p>` + p(r("b")), "a\n\nb"},
		{"equation run", p(`<m:oMath>` + docxMathElement("d", docxMathElement("e", `<m:r><w:rPr><w:vanish/></w:rPr><m:t>gone</m:t></m:r>`)) + docxMathRun("x") + `</m:oMath>`), "x"},
	})
}

// docxHiddenStyles hides text in several ways that only the styles part shows.
const docxHiddenStyles = `
	<w:style w:type="paragraph" w:default="1" w:styleId="Normal"><w:name w:val="Normal"/></w:style>
	<w:style w:type="paragraph" w:styleId="Remark"><w:basedOn w:val="Normal"/><w:pPr><w:keepNext/></w:pPr><w:rPr><w:i/><w:vanish/></w:rPr></w:style>
	<w:style w:type="paragraph" w:styleId="RemarkChild"><w:basedOn w:val="Remark"/><w:rPr><w:b/></w:rPr></w:style>
	<w:style w:type="paragraph" w:styleId="RemarkShown"><w:basedOn w:val="Remark"/><w:rPr><w:vanish w:val="0"/></w:rPr></w:style>
	<w:style w:type="character" w:styleId="Internal"><w:rPr><w:vanish/></w:rPr></w:style>
	<w:style w:type="character" w:styleId="InternalChild"><w:basedOn w:val="Internal"/></w:style>
	<w:style w:type="character" w:styleId="LoopA"><w:basedOn w:val="LoopB"/></w:style>
	<w:style w:type="character" w:styleId="LoopB"><w:basedOn w:val="LoopA"/></w:style>
	<w:style w:type="character" w:styleId="OldInternal"><w:rPr><w:rPrChange w:id="1" w:author="a"><w:rPr><w:vanish/></w:rPr></w:rPrChange></w:rPr></w:style>
	<w:style w:type="table" w:styleId="Grid"><w:tblStylePr w:type="firstRow"><w:rPr><w:vanish/></w:rPr></w:tblStylePr></w:style>`

func docxStyledParagraph(style string, runs ...string) string {
	return `<w:p><w:pPr><w:pStyle w:val="` + style + `"/></w:pPr>` + strings.Join(runs, "") + `</w:p>`
}

// docxHiddenDefaults hides text in the document defaults, which every style can
// reverse.
const docxHiddenDefaults = `
	<w:style w:type="paragraph" w:default="1" w:styleId="Normal"/>
	<w:style w:type="paragraph" w:styleId="Shown"><w:rPr><w:vanish w:val="0"/></w:rPr></w:style>
	<w:style w:type="paragraph" w:styleId="ShownChild"><w:basedOn w:val="Shown"/></w:style>
	<w:style w:type="character" w:styleId="ShownText"><w:rPr><w:vanish w:val="0"/></w:rPr></w:style>
	<w:docDefaults><w:rPrDefault><w:rPr><w:vanish/></w:rPr></w:rPrDefault></w:docDefaults>`

func TestDOCXTextHiddenByStyleIsLeftOut(t *testing.T) {
	r, p, styled := docxScriptText, docxScriptParagraph, docxStyledParagraph
	char := func(style, more, text string) string {
		return docxFormatted(`<w:rStyle w:val="`+style+`"/>`+more, text)
	}
	const lead = "Visible lead paragraph."
	for _, tc := range []struct{ name, styles, body, want string }{
		{"paragraph style", docxHiddenStyles, styled("Remark", r("gone")) + p(r("b")), "\n\nb"},
		{"base of the paragraph style", docxHiddenStyles, styled("RemarkChild", r("gone")) + p(r("b")), "\n\nb"},
		{"style that shows its base", docxHiddenStyles, styled("RemarkShown", r("a")), "\n\na"},
		{"run that shows its paragraph style", docxHiddenStyles, styled("Remark", r("gone "), docxFormatted(`<w:vanish w:val="0"/>`, "a")), "\n\na"},
		{"character style", docxHiddenStyles, p(r("a"), char("Internal", "", " gone"), r(" b")), "\n\na b"},
		{"base of the character style", docxHiddenStyles, p(r("a"), char("InternalChild", "", " gone"), r(" b")), "\n\na b"},
		{"run that shows its character style", docxHiddenStyles, p(char("Internal", `<w:vanish w:val="0"/>`, "a")), "\n\na"},
		{"both styles", docxHiddenStyles, styled("Remark", char("Internal", "", "a"), r("gone")), "\n\na"},
		{"run inside a hyperlink and an insertion", docxHiddenStyles, styled("Remark", `<w:hyperlink><w:ins w:id="1" w:author="a">`+r("gone")+`</w:ins></w:hyperlink>`), ""},
		{"text box in a hidden paragraph", docxHiddenStyles, styled("Remark", `<w:r><w:rPr><w:vanish w:val="0"/></w:rPr><w:drawing><w:txbxContent>`+p(r("box"))+`</w:txbxContent></w:drawing></w:r>`, r("gone")), "\n\nbox"},
		{"styles based on each other", docxHiddenStyles, p(char("LoopA", "", "a")), "\n\na"},
		{"formatting of a style before a tracked change", docxHiddenStyles, p(char("OldInternal", "", "a")), "\n\na"},
		{"unknown styles", docxHiddenStyles, styled("Missing", char("Missing", "", "a")), "\n\na"},
		{"style of the other type", docxHiddenStyles, styled("Internal", char("Remark", "", "a")), "\n\na"},
		{"style before a tracked change", docxHiddenStyles, `<w:p><w:pPr><w:pPrChange w:id="1" w:author="a"><w:pPr><w:pStyle w:val="Remark"/></w:pPr></w:pPrChange></w:pPr>` + r("a") + `</w:p>`, "\n\na"},
		{"document defaults", `<w:docDefaults><w:rPrDefault><w:rPr><w:vanish/></w:rPr></w:rPrDefault></w:docDefaults>`, p(r("gone"), docxFormatted(`<w:vanish w:val="0"/>`, "a")), "\n\na"},
		{"default paragraph style", `<w:style w:type="paragraph" w:default="1" w:styleId="Normal"><w:rPr><w:vanish/></w:rPr></w:style><w:style w:type="paragraph" w:styleId="Other"/>`, p(r("gone")) + styled("Other", r("a")), "\n\na"},
		{"document defaults and a default style that shows", strings.Replace(docxHiddenDefaults, `w:styleId="Normal"/>`, `w:styleId="Normal"><w:rPr><w:vanish w:val="0"/></w:rPr></w:style>`, 1), p(r("a")), "\n\na"},
		{"document defaults and a base style that shows", docxHiddenDefaults, styled("ShownChild", r("a")) + p(r("gone")), "\n\na"},
		{"document defaults and a character style that shows", docxHiddenDefaults, p(r("gone "), char("ShownText", "", "a")), "\n\na"},
		{"document defaults and both styles that show", docxHiddenDefaults, styled("Shown", r("a"), char("ShownText", "", " gone")), "\n\na"},
		{"styles that cannot be read", `<w:style>`, styled("Remark", r("a"), docxHiddenRun("gone")), "\n\na"},
	} {
		for _, ns := range []struct{ name, word, office, math string }{
			{"transitional", docxWordNamespace, testDOCXOfficeNS, wordprocessingml.Math},
			{"strict", docxStrictNamespace, testDOCXStrictNS, wordprocessingml.StrictMath},
		} {
			t.Run(ns.name+"/"+tc.name, func(t *testing.T) {
				// The lead stays visible whatever the styles say.
				body := p(docxFormatted(`<w:vanish w:val="0"/>`, lead)) + tc.body
				got, err := extractStoryFixture(t, "body", map[string]string{
					"_rels/.rels":              docxtest.Relationships(docxtest.Relationship(ns.office, "officeDocument", "m", "docs/main.xml")),
					"docs/main.xml":            docxWithMath(ns.math, docxtest.Document(ns.word, ns.office, body)),
					"docs/_rels/main.xml.rels": docxtest.Relationships(docxtest.Relationship(ns.office, "styles", "s", "look.xml")),
					"docs/look.xml":            docxtest.Story(ns.word, "styles", tc.styles),
				})
				require.NoError(t, err)
				require.Equal(t, lead+tc.want, got)
			})
		}
	}
}

// An older package without a relationship table has its styles at the usual
// place, and a package without styles is read as before.
func TestDOCXStylesPartIsOptional(t *testing.T) {
	body := docxScriptParagraph(docxScriptText("Visible lead paragraph.")) + docxStyledParagraph("Remark", docxScriptText("remark"))
	parts := map[string]string{"word/document.xml": docxtest.Document(docxWordNamespace, testDOCXOfficeNS, body)}
	extract := func(want string) {
		t.Helper()
		got, err := extractStoryFixture(t, "body", parts)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	extract("Visible lead paragraph.\n\nremark")
	parts["word/styles.xml"] = docxtest.Story(docxWordNamespace, "styles", docxHiddenStyles)
	extract("Visible lead paragraph.")
	parts["word/_rels/document.xml.rels"] = docxtest.Relationships(docxtest.Relationship(testDOCXOfficeNS, "styles", "s", "missing.xml"))
	extract("Visible lead paragraph.\n\nremark")
	parts["word/_rels/document.xml.rels"] = `<Relationships`
	extract("Visible lead paragraph.\n\nremark")
}

func TestDOCXNotesOfHiddenReferencesAreLeftOut(t *testing.T) {
	reference := func(properties, id string) string {
		return `<w:r><w:rPr>` + properties + `</w:rPr><w:footnoteReference w:id="` + id + `"/><w:commentReference w:id="` + id + `"/></w:r>`
	}
	item := func(kind, id, text string) string {
		return `<w:` + kind + ` w:id="` + id + `">` + docxtest.Paragraph(text) + `</w:` + kind + `>`
	}
	body := docxScriptParagraph(docxScriptText("Visible text."), reference(`<w:vertAlign w:val="superscript"/>`, "1"), reference(`<w:vanish/>`, "2"), reference(`<w:rStyle w:val="Internal"/>`, "3"))
	parts := map[string]string{
		"word/document.xml": docxtest.Document(docxWordNamespace, testDOCXOfficeNS, body),
		"word/_rels/document.xml.rels": docxtest.Relationships(
			docxtest.Relationship(testDOCXOfficeNS, "styles", "s", "styles.xml"),
			docxtest.Relationship(testDOCXOfficeNS, "footnotes", "f", "footnotes.xml"),
			docxtest.Relationship(testDOCXOfficeNS, "comments", "c", "comments.xml")),
		"word/styles.xml":    docxtest.Story(docxWordNamespace, "styles", docxHiddenStyles),
		"word/footnotes.xml": docxtest.Story(docxWordNamespace, "footnotes", item("footnote", "1", "Public note.")+item("footnote", "2", "Hidden note.")+item("footnote", "3", "Styled note.")),
		"word/comments.xml":  docxtest.Story(docxWordNamespace, "comments", item("comment", "1", "Public comment.")+item("comment", "2", "Hidden comment.")+item("comment", "3", "Styled comment.")),
	}
	for stories, want := range map[string]string{
		"body,footnotes,comments": "Visible text.\n\nPublic note.\n\n[DOCX comment]\nPublic comment.",
		"footnotes":               "Public note.",
	} {
		got, err := extractStoryFixture(t, stories, parts)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
}

func docHidden(value byte) []byte { return []byte{0x3C, 0x08, value} }

func docHiddenRun(text string) docRun { return docRun{text: text, modifiers: docHidden(1)} }

func TestDOCHiddenTextIsLeftOut(t *testing.T) {
	r, hid := docText, docHiddenRun
	with := func(text string, modifiers ...byte) docRun { return docRun{text: text, modifiers: modifiers} }
	checkDOCScriptRows(t, []docScriptRow{
		{"between visible runs", []docRun{r("The public price is 100 EUR."), hid(" Internal floor price: 60 EUR."), r(" Ask us.")}, "The public price is 100 EUR. Ask us."},
		{"value off", []docRun{r("a "), with("b", docHidden(0)...)}, "a b"},
		{"value of the style", []docRun{r("a "), with("b", docHidden(0x80)...)}, "a b"},
		{"opposite of the style", []docRun{r("a"), with("gone", docHidden(0x81)...)}, "a"},
		{"last property counts", []docRun{with("a", append(docHidden(1), docHidden(0)...)...), with("gone", append(docHidden(0), docHidden(1)...)...)}, "a"},
		{"hidden in the web layout only", []docRun{r("Chapter "), with("12", 0x11, 0x08, 1)}, "Chapter 12"},
		{"digits on both sides", []docRun{r("1"), hid("99"), r("5")}, "15"},
		{"raised digit after hidden text", []docRun{r("10"), hid(" to the "), docSup("2")}, "10^2"},
		{"other characters", []docRun{r("a"), hid("\x09\x0b\x1e"), r("b")}, "ab"},
		{"field with a hidden result", []docRun{r("Total \x13REF x\x14"), hid("60 EUR"), r("\x15due")}, "Total due"},
		{"hidden field", []docRun{r("a \x13REF y\x14b\x15 "), hid("\x13REF x\x14gone\x15"), r("c")}, "a b c"},
		{"table cell", []docRun{r("a\x07"), hid("gone\x07"), r("c\x07\x07End")}, "a\t\tc\t\tEnd"},
		{"paragraph between paragraphs", []docRun{r("a\r"), hid("gone\r"), r("b")}, "a\n\nb"},
		{"paragraph mark", []docRun{r("a"), hid("\r"), r("b")}, "a\n\nb"},
		{"hidden and deleted", []docRun{r("a"), with("gone", 0x00, 0x08, 1, 0x3C, 0x08, 1), r("b")}, "ab"},
	})
}

// docStyleSource is an entry of the style sheet. The properties are those of
// characters. A style without a type is an empty entry.
type docStyleSource struct {
	kind, base uint16
	properties []byte
}

const docNoBase = 0x0FFF

// docStyleSheet builds a STSH whose style records have a base of size bytes.
func docStyleSheet(t testing.TB, size int, styles ...docStyleSource) []byte {
	t.Helper()
	u16 := binary.LittleEndian.AppendUint16
	info := u16(u16(nil, uint16(len(styles)&0xffff)), uint16(size&0xffff))
	info = append(info, make([]byte, 14)...)
	sheet := append(u16(nil, uint16(len(info)&0xffff)), info...)
	for _, style := range styles {
		if style.kind == 0 {
			sheet = u16(sheet, 0)
			continue
		}
		sets := [][]byte{style.properties}
		switch style.kind {
		case 1:
			sets = [][]byte{{0, 0, 0x03, 0x24, 1}, style.properties} // Its paragraph properties have an odd size.
		case 3:
			sets = [][]byte{nil, {0, 0}, style.properties} // After the properties of its table and paragraphs.
		}
		record := u16(u16(u16(nil, 0x0FFE), style.kind|style.base<<4), uint16(len(sets)&0xf))
		record = append(record, make([]byte, size-len(record))...)
		record = append(u16(record, 2), "S\x00t\x00\x00\x00"...)
		for _, set := range sets {
			record = append(u16(record, uint16(len(set)&0xffff)), set...)
			record = append(record, make([]byte, len(record)%2)...)
		}
		sheet = append(u16(sheet, uint16(len(record)&0xffff)), record...)
	}
	return sheet
}

// docStyled is a paragraph with its style. A negative style leaves out its
// properties, which means style 0.
type docStyled struct {
	style int
	runs  []docRun
}

// docStyledStreams is a document whose paragraphs have styles. A page of
// paragraph properties holds perPage of them.
func docStyledStreams(t testing.TB, sheet []byte, perPage int, paragraphs ...docStyled) (word, table []byte) {
	t.Helper()
	var runs []docRun
	bounds := []uint32{0x800}
	for _, paragraph := range paragraphs {
		end := bounds[len(bounds)-1]
		for _, run := range paragraph.runs {
			size := len([]rune(run.text))
			if run.unicode {
				size = len(docUnicodePiece(run.text).data)
			}
			end += docFixtureSize(t, size)
		}
		runs, bounds = append(runs, paragraph.runs...), append(bounds, end)
	}
	word, table = docRunStreams(t, runs...)
	var starts, pages []byte
	for first := 0; first < len(paragraphs); first += perPage {
		last := min(first+perPage, len(paragraphs))
		page := make([]byte, docPropertyPageSize)
		page[511] = byte((last - first) & 0xff)
		for i, bound := range bounds[first : last+1] {
			binary.LittleEndian.PutUint32(page[4*i:], bound)
		}
		free := 510
		for i, paragraph := range paragraphs[first:last] {
			if paragraph.style < 0 {
				continue
			}
			style := uint16(paragraph.style & 0xffff)
			entry := binary.LittleEndian.AppendUint16([]byte{0, 1}, style) // The size follows a zero byte.
			if i%2 == 0 {
				entry = append(binary.LittleEndian.AppendUint16([]byte{3}, style), 0x03, 0x24, 1)
			}
			free = (free - len(entry)) &^ 1
			copy(page[free:], entry)
			page[4*(last-first+1)+13*i] = byte((free / 2) & 0xff)
		}
		starts = binary.LittleEndian.AppendUint32(starts, bounds[first])
		pages = binary.LittleEndian.AppendUint32(pages, docFixtureSize(t, len(word)/docPropertyPageSize))
		word = append(word, page...)
	}
	starts = binary.LittleEndian.AppendUint32(starts, bounds[len(paragraphs)])
	table = appendDOCFixtureTable(t, word, table, 13, append(starts, pages...))
	return word, appendDOCFixtureTable(t, word, table, 1, sheet)
}

// Entries of docHiddenSheet.
const (
	docStyleNormal = iota
	docStyleEmpty
	docStyleRemark
	docStyleRemarkChild
	docStyleRemarkShown
	docStyleRemarkOpposite
	docStyleInternal
	docStyleInternalChild
	docStyleLoop
	docStyleShown
	docStyleOutside
)

func docHiddenSheet(t testing.TB, size int) []byte {
	t.Helper()
	return docStyleSheet(t, size,
		docStyleSource{kind: 1, base: docNoBase},
		docStyleSource{},
		docStyleSource{kind: 1, base: docStyleNormal, properties: append(docAlign(0), docHidden(1)...)},
		docStyleSource{kind: 1, base: docStyleRemark, properties: []byte{0x35, 0x08, 1}},
		docStyleSource{kind: 1, base: docStyleRemark, properties: docHidden(0)},
		docStyleSource{kind: 1, base: docStyleRemark, properties: docHidden(0x81)},
		docStyleSource{kind: 2, base: docNoBase, properties: docHidden(1)},
		docStyleSource{kind: 2, base: docStyleInternal, properties: docHidden(0x80)},
		docStyleSource{kind: 2, base: docStyleLoop},
		docStyleSource{kind: 2, base: docNoBase, properties: docHidden(0)},
	)
}

func docCharStyle(style byte, more ...byte) []byte {
	return append([]byte{0x30, 0x4A, style, 0}, more...)
}

func TestDOCTextHiddenByStyleIsLeftOut(t *testing.T) {
	r := docText
	with := func(text string, modifiers []byte) docRun { return docRun{text: text, modifiers: modifiers} }
	para := func(style int, runs ...docRun) docStyled { return docStyled{style, append(runs, r("\r"))} }
	for _, tc := range []struct {
		name       string
		paragraphs []docStyled
		want       string
	}{
		{"paragraph style", []docStyled{para(docStyleRemark, r("gone")), para(0, r("b"))}, "\n\nb"},
		{"base of the paragraph style", []docStyled{para(docStyleRemarkChild, r("gone")), para(0, r("b"))}, "\n\nb"},
		{"style that shows its base", []docStyled{para(docStyleRemarkShown, r("a")), para(docStyleRemarkOpposite, r("b"))}, "\n\na\n\nb"},
		{"run that shows its paragraph style", []docStyled{para(docStyleRemark, r("gone "), with("a", docHidden(0)))}, "\n\na"},
		{"value of the paragraph style", []docStyled{para(docStyleRemark, with("gone", docHidden(0x80)), with("a", docHidden(0x81)))}, "\n\na"},
		{"character style", []docStyled{para(0, r("a"), with(" gone", docCharStyle(docStyleInternal)), r(" b"))}, "\n\na b"},
		{"base of the character style", []docStyled{para(0, r("a"), with(" gone", docCharStyle(docStyleInternalChild)), r(" b"))}, "\n\na b"},
		{"run that shows its character style", []docStyled{para(0, with("a", docCharStyle(docStyleInternal, docHidden(0)...)), with("b", docCharStyle(docStyleInternal, docHidden(0x81)...)))}, "\n\nab"},
		{"character style that shows its paragraph", []docStyled{para(docStyleRemark, with("a", docCharStyle(docStyleShown)), r("gone"))}, "\n\na"},
		{"character style resets the run", []docStyled{para(0, with("a", append(docHidden(1), docCharStyle(docStyleShown)...)))}, "\n\na"},
		{"character style keeps a deletion", []docStyled{para(0, r("a"), with("gone", append(docMarkDeleted(1), docCharStyle(docStyleShown)...)))}, "\n\na"},
		{"style based on itself, empty and unknown styles", []docStyled{para(docStyleEmpty, with("a", docCharStyle(docStyleLoop))), para(docStyleOutside, with("b", docCharStyle(docStyleOutside)))}, "\n\na\n\nb"},
		{"style of the other type", []docStyled{para(docStyleInternal, with("a", docCharStyle(docStyleRemark)))}, "\n\na"},
		{"paragraph without properties", []docStyled{para(-1, r("a")), para(docStyleRemark, r("gone"))}, "\n\na"},
		{"text in both encodings", []docStyled{{docStyleRemark, []docRun{r("gone\r")}}, {0, []docRun{r("a\r")}}, {docStyleRemark, []docRun{docWide(r("世界\r"))}}, {0, []docRun{docWide(r("界\r"))}}}, "\n\na\n\n界"},
	} {
		for _, size := range []int{10, 18} {
			for _, perPage := range []int{1, 29} {
				t.Run(tc.name+"/"+strconv.Itoa(size)+"/"+strconv.Itoa(perPage), func(t *testing.T) {
					paragraphs := append([]docStyled{para(0, r("Lead paragraph."))}, tc.paragraphs...)
					word, table := docStyledStreams(t, docHiddenSheet(t, size), perPage, paragraphs...)
					got, err := extractDOCStreams(t, word, table)
					require.NoError(t, err)
					require.Equal(t, "Lead paragraph."+tc.want, got)
				})
			}
		}
	}
}

func TestDOCNotesOfHiddenReferencesAreLeftOut(t *testing.T) {
	const footnoteAt, commentAt = 6, 7
	for _, tc := range []struct {
		name   string
		hidden []int
		want   string
	}{
		{"none", nil, "Body €  !\n\nFootnotes\nNote\n\nComments\nPrivate comment"},
		{"footnote", []int{footnoteAt}, "Body € !\n\nComments\nPrivate comment"},
		{"comment", []int{commentAt}, "Body € !\n\nFootnotes\nNote"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			word, table := docStoriesStreams(t, "Body €\x02\x05!\r", "\x02Note\r")
			table = appendDOCFixtureTable(t, word, table, 2, []byte{footnoteAt, 0, 0, 0, 0xff, 0xff, 0xff, 0xff, 1, 0})
			for _, cp := range tc.hidden {
				at := docFixtureSize(t, 0x800+cp)
				word, table = appendDOCProperties(t, word, table, []uint32{at, at + 1}, [][]byte{docHidden(1)})
				binary.LittleEndian.PutUint32(word[0x40:], docFixtureSize(t, len(word)))
			}
			got, err := NewWithDOCStories(FileTypeDOC, mustDOCStories(t, "footnotes,comments")).Extract(t.Context(), bytes.NewReader(docStoriesCFB(t, word, table)))
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// Damage to the style sheet, the list of paragraph pages or a page never fails the
// document and never loses visible text.
func TestDOCStylesIgnoredWhenMalformed(t *testing.T) {
	sheet := docHiddenSheet(t, 10)
	paragraphs := []docStyled{
		{docStyleNormal, []docRun{{text: "Visible lead.\r", modifiers: docHidden(0)}}},
		{docStyleRemarkChild, []docRun{docText("remark\r")}},
		{docStyleNormal, []docRun{{text: "a", modifiers: docHidden(0)}, {text: "b", modifiers: docCharStyle(docStyleInternalChild)}}},
	}
	extract := func(change func(word, table []byte)) string {
		word, table := docStyledStreams(t, sheet, 29, paragraphs...)
		change(word, table)
		got, err := extractDOCStreams(t, word, table)
		require.NoError(t, err)
		return got
	}
	require.Equal(t, "Visible lead.\n\na", extract(func(_, _ []byte) {}))
	const asWritten = "Visible lead.\n\nremark\n\nab"
	require.Equal(t, asWritten, extract(func(word, _ []byte) { binary.LittleEndian.PutUint32(word[0x9A+8*1+4:], 1) }), "cut style sheet")
	require.Equal(t, asWritten, extract(func(word, _ []byte) { binary.LittleEndian.PutUint32(word[0x9A+8*1:], 1<<30) }), "style sheet outside the stream")
	require.Equal(t, "Visible lead.\n\nremark\n\na", extract(func(word, _ []byte) { binary.LittleEndian.PutUint32(word[0x9A+8*13+4:], 11) }), "cut list of pages")

	list := 4 + 4 // One page.
	for _, value := range []byte{0x00, 0x01, 0x7F, 0xFF} {
		for at := range docPropertyPageSize {
			got := extract(func(word, _ []byte) { word[len(word)-docPropertyPageSize+at] = value })
			require.Contains(t, got, "Visible lead.", "page byte %d", at)
		}
		for at := range list + 4 + len(sheet) {
			got := extract(func(_, table []byte) { table[len(table)-len(sheet)-list-4+at] = value })
			require.Contains(t, got, "Visible lead.", "table byte %d", at)
		}
	}
}

// One run of character properties can cover paragraphs with different styles.
func TestDOCRunCoversHiddenParagraphs(t *testing.T) {
	visible, hidden := docStyled{docStyleNormal, []docRun{docText("Shown.\r")}}, docStyled{docStyleRemark, []docRun{docText("Remark.\r")}}
	for name, tc := range map[string]struct {
		paragraphs []docStyled
		want       string
	}{
		"visible first": {[]docStyled{visible, hidden, visible, hidden}, "Shown.\n\nShown."},
		"hidden first":  {[]docStyled{hidden, hidden, visible, hidden, visible}, "Shown.\n\nShown."},
	} {
		t.Run(name, func(t *testing.T) {
			word, table := docStyledStreams(t, docHiddenSheet(t, 10), 2, tc.paragraphs...)
			size := 0
			for _, paragraph := range tc.paragraphs {
				size += len(paragraph.runs[0].text)
			}
			word, table = appendDOCProperties(t, word, table, []uint32{0x800, docFixtureSize(t, 0x800+size)}, [][]byte{nil})
			got, err := extractDOCStreams(t, word, table)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}
