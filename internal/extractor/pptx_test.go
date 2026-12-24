package extractor

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/testutil/docxtest"
	"github.com/Victoroide/quarry-rag/internal/wordprocessingml"
	"github.com/stretchr/testify/require"
)

func extractPPTX(t testing.TB, parts map[string]string) (string, error) {
	t.Helper()
	return New(FileTypePPTX).Extract(t.Context(), bytes.NewReader(docxtest.Package(t, parts)))
}

// slideText returns the text of a deck with one slide.
func slideText(t *testing.T, tree string) string {
	t.Helper()
	text, err := extractPPTX(t, testutil.PPTXDeck(tree))
	require.NoError(t, err)
	return text
}

func numbered(scheme, start, text string) string {
	return `<a:p><a:pPr marL="1"><a:buFont typeface="+mj-lt"/><a:buAutoNum type="` + scheme + `"` + start + `/></a:pPr><a:r><a:t>` + text + `</a:t></a:r></a:p>`
}

// deeper returns a numbered paragraph of the second level.
func deeper(text string) string {
	return strings.Replace(numbered("arabicPeriod", "", text), "<a:pPr ", `<a:pPr lvl="1" `, 1)
}

func TestPPTXReadsWhatASlideShows(t *testing.T) {
	const cell = `<a:tc%s><a:txBody><a:bodyPr/>%s</a:txBody></a:tc>`
	table := `<p:graphicFrame><p:nvGraphicFramePr><p:cNvPr id="4" name="Table"/></p:nvGraphicFramePr><a:graphic><a:graphicData><a:tbl>` +
		`<a:tr>` + fmt.Sprintf(cell, ` gridSpan="2"`, testutil.PPTXParagraph("Region and hours")) + fmt.Sprintf(cell, ` hMerge="1"`, testutil.PPTXParagraph("covered")) + `</a:tr>` +
		`<a:tr>` + fmt.Sprintf(cell, "", testutil.PPTXParagraph("North")) + fmt.Sprintf(cell, "", "<a:p/>") + fmt.Sprintf(cell, "", testutil.PPTXParagraph("06:00")) + `</a:tr>` +
		`<a:tr>` + fmt.Sprintf(cell, ` vMerge="1"`, testutil.PPTXParagraph("covered")) + fmt.Sprintf(cell, "", testutil.PPTXParagraph("18:00")) + `</a:tr>` +
		`</a:tbl></a:graphicData></a:graphic></p:graphicFrame>`
	group := func(inside string) string {
		return `<p:grpSp><p:nvGrpSpPr><p:cNvPr id="5" name="Group"/></p:nvGrpSpPr>` + inside + `</p:grpSp>`
	}
	equation := `<a14:m><m:oMath><m:f><m:num><m:r><a:rPr/><m:t>a+1</m:t></m:r></m:num><m:den><m:r><m:t>2</m:t></m:r></m:den></m:f></m:oMath></a14:m>`

	for _, tt := range []struct{ name, tree, want string }{
		{"title first", testutil.PPTXBox("Below the title") + testutil.PPTXTitle("Opening hours"), "Opening hours\n\nBelow the title"},
		{"centered title", testutil.PPTXBox("Annual meeting") + testutil.PPTXShape(`type="ctrTitle"`, testutil.PPTXParagraph("Report")), "Report\n\nAnnual meeting"},
		{"order of the file", testutil.PPTXBox("written first") + testutil.PPTXBox("written second"), "written first\n\nwritten second"},
		{"paragraphs and breaks", testutil.PPTXShape("", `<a:p><a:r><a:t>one</a:t></a:r><a:br><a:rPr baseline="30000"/></a:br><a:r><a:t>two	three</a:t></a:r></a:p><a:p><a:endParaRPr/></a:p>`+testutil.PPTXParagraph("four")), "one\ntwo\tthree\n\nfour"},
		{"runs join", testutil.PPTXShape("", `<a:p><a:r><a:t>Quar</a:t></a:r><a:r><a:rPr b="1"/><a:t>terly</a:t></a:r></a:p>`) + testutil.PPTXBox("report"), "Quarterly\n\nreport"},
		{"table", table + testutil.PPTXBox("After"), "Region and hours\n\nNorth\t06:00\n\n18:00\n\nAfter"},
		{"groups", group(testutil.PPTXBox("outer") + group(testutil.PPTXBox("inner"))), "outer\n\ninner"},
		{"superscript", testutil.PPTXShape("", `<a:p><a:r><a:t>up to 10</a:t></a:r><a:r><a:rPr baseline="30000"/><a:t>6</a:t></a:r><a:r><a:rPr baseline="0"/><a:t> cells</a:t></a:r></a:p>`), "up to 10^6 cells"},
		{"strict superscript", testutil.PPTXShape("", `<a:p><a:r><a:t>up to 10</a:t></a:r><a:r><a:rPr baseline="30%"/><a:t>-6</a:t></a:r></a:p>`), "up to 10^-6"},
		{"subscript", testutil.PPTXShape("", `<a:p><a:r><a:t>the sum x1</a:t></a:r><a:r><a:rPr baseline="-25000"/><a:t>2</a:t></a:r></a:p>`), "the sum x1_2"},
		{"equation", `<mc:AlternateContent><mc:Choice Requires="a14">` + testutil.PPTXShape("", `<a:p><a:r><a:t>The mean is </a:t></a:r>`+equation+`</a:p>`) +
			`</mc:Choice><mc:Fallback>` + testutil.PPTXBox("a picture") + `</mc:Fallback></mc:AlternateContent>`, "The mean is (a+1)/2"},
		{"symbols", testutil.PPTXShape("", "<a:p><a:r><a:rPr><a:sym typeface=\"Wingdings\"/></a:rPr><a:t>l’état \uf0e0 fin</a:t></a:r><a:r><a:t> \uf0e0</a:t></a:r></a:p>"), "l’état " + string(parseWordSymbol("Wingdings", "F0E0")) + " fin \uf0e0"},
		{"field with text", testutil.PPTXShape("", `<a:p><a:r><a:t>Version </a:t></a:r><a:fld type="TxLink"><a:rPr/><a:pPr lvl="3"/><a:t>twelve</a:t></a:fld></a:p>`), "Version twelve"},
		{"changing fields", testutil.PPTXShape("", `<a:p><a:r><a:t>Page number </a:t></a:r><a:fld type="slidenum"><a:t>12</a:t></a:fld><a:fld type="datetime1"><a:t>1/2/2026</a:t></a:fld></a:p>`), "Page number"},
		{"repeated placeholders", testutil.PPTXShape(`type="ftr" idx="11"`, testutil.PPTXParagraph("Footer")) + testutil.PPTXShape(`type="dt"`, testutil.PPTXParagraph("May 2026")) + testutil.PPTXShape(`type="sldNum"`, testutil.PPTXParagraph("4")) + testutil.PPTXBox("Content only"), "Content only"},
		{"hidden shape", strings.Replace(testutil.PPTXBox("Secret"), `name="Shape"`, `name="Shape" hidden="1"`, 1) + strings.Replace(group(testutil.PPTXBox("Also secret")), `name="Group"`, `name="Group" hidden="true"`, 1) + testutil.PPTXBox("Shown text"), "Shown text"},
		{"word elements", testutil.PPTXShape("", testutil.PPTXParagraph("Slide text")+`<w:p xmlns:w="`+wordprocessingml.Word+`"><w:r><w:t>Word text</w:t></w:r></w:p>`), "Slide text"},
		{"numbers", testutil.PPTXShape("", numbered("arabicPeriod", "", "one")+`<a:p><a:pPr lvl="1"/><a:r><a:t>note</a:t></a:r></a:p>`+numbered("arabicPeriod", "", "two")+`<a:p/>`+numbered("arabicPeriod", "", "three")+testutil.PPTXParagraph("text")+numbered("arabicPeriod", "", "again")), "1. one\n\nnote\n\n2. two\n\n3. three\n\ntext\n\n1. again"},
		{"numbers of deeper levels", testutil.PPTXShape("", numbered("arabicPeriod", "", "one")+deeper("a")+deeper("b")+numbered("arabicPeriod", "", "two")+deeper("c")), "1. one\n\n1. a\n\n2. b\n\n2. two\n\n1. c"},
		{"number schemes", testutil.PPTXShape("", numbered("alphaLcParenBoth", ` startAt="27"`, "a")+numbered("romanUcPeriod", ` startAt="4"`, "b")+numbered("alphaUcParenR", "", "c")+numbered("arabicPlain", "", "d")+numbered("circleNumDbPlain", "", "circled")), "(aa) a\n\nIV. b\n\nA) c\n\n1 d\n\ncircled"},
		{"numbers of a field", testutil.PPTXShape("", `<a:p><a:pPr lvl="1"><a:buAutoNum type="arabicPeriod"/></a:pPr><a:fld type="TxLink"><a:pPr/><a:t>linked text</a:t></a:fld></a:p>`+deeper("next")), "1. linked text\n\n2. next"},
	} {
		t.Run(tt.name, func(t *testing.T) { require.Equal(t, tt.want, slideText(t, tt.tree)) })
	}
}

// The number of slide breaks before a text is the position of its slide, also after a
// slide that is hidden or empty.
func TestPPTXKeepsThePlaceOfEachSlide(t *testing.T) {
	parts := testutil.PPTXDeck(testutil.PPTXBox("Hidden cover"), testutil.PPTXTitle("Costs"), "", testutil.PPTXBox("Next steps"))
	testutil.HidePPTXSlide(parts, 1)
	testutil.AddPPTXNotes(parts, 1, "Notes of a hidden slide.")
	testutil.AddPPTXNotes(parts, 2, "Say this first.")
	testutil.AddPPTXNotes(parts, 3, "A slide with notes alone.")
	text, err := extractPPTX(t, parts)
	require.NoError(t, err)
	require.Equal(t, []string{"", "Costs\n\n[Notes]\nSay this first.", "[Notes]\nA slide with notes alone.", "Next steps"}, strings.Split(text, domain.SlideBreak))
}

func TestPPTXFollowsTheSlideList(t *testing.T) {
	parts := testutil.PPTXDeck(testutil.PPTXBox("file one"), testutil.PPTXBox("file two"))
	parts[testutil.PPTXMain] = strings.NewReplacer(`r:id="r1"`, `r:id="r2"`, `r:id="r2"`, `r:id="r1"`).Replace(parts[testutil.PPTXMain])
	parts["ppt/slides/slide9.xml"] = testutil.PPTXStory("sld", testutil.PPTXBox("not in the list"))
	parts["ppt/slideLayouts/slideLayout1.xml"] = testutil.PPTXStory("sldLayout", testutil.PPTXTitle("Click to add title"))
	parts[testutil.PPTXSlideRelationshipsName(1)] = docxtest.Relationships(
		docxtest.Relationship(wordprocessingml.OfficeRelationships, "slideLayout", "r1", "../slideLayouts/slideLayout1.xml"),
		`<Relationship Id="r2" Type="`+wordprocessingml.OfficeRelationships+`/hyperlink" Target="https://example.invalid/" TargetMode="External"/>`)
	text, err := extractPPTX(t, parts)
	require.NoError(t, err)
	require.Equal(t, "file two"+domain.SlideBreak+"file one", text)
}

func TestPPTXReadsStrictPackages(t *testing.T) {
	parts := testutil.PPTXDeck(testutil.PPTXTitle("Strict title"))
	testutil.AddPPTXNotes(parts, 1, "Strict notes.")
	replacer := strings.NewReplacer(wordprocessingml.Presentation, wordprocessingml.StrictPresentation, wordprocessingml.Drawing, wordprocessingml.StrictDrawing,
		wordprocessingml.OfficeRelationships, wordprocessingml.StrictOfficeRelationships)
	for name := range parts {
		parts[name] = replacer.Replace(parts[name])
	}
	require.Equal(t, FileTypePPTX, Sniff(docxtest.Package(t, parts)))
	text, err := extractPPTX(t, parts)
	require.NoError(t, err)
	require.Equal(t, "Strict title\n\n[Notes]\nStrict notes.", text)
}

func TestPPTXWithoutText(t *testing.T) {
	for _, tree := range []string{"", testutil.PPTXBox("Slide 1"), `<p:pic><p:nvPicPr><p:cNvPr id="3" name="Picture" descr="A long alternative text"/></p:nvPicPr></p:pic>`} {
		_, err := extractPPTX(t, testutil.PPTXDeck(tree))
		require.ErrorIs(t, err, ErrNoText)
	}
}
