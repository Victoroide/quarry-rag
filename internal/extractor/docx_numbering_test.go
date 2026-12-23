package extractor

import (
	"bytes"
	"strconv"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil/docxtest"
	"github.com/stretchr/testify/require"
)

// docxNumberedPackage builds a document with a numbering part and a style sheet.
func docxNumberedPackage(word, office, numbering, styles, body string) map[string]string {
	return map[string]string{
		"_rels/.rels":   docxtest.Relationships(docxtest.Relationship(office, "officeDocument", "m", "docs/main.xml")),
		"docs/main.xml": docxtest.Document(word, office, body),
		"docs/_rels/main.xml.rels": docxtest.Relationships(
			docxtest.Relationship(office, "styles", "s", "look.xml"),
			docxtest.Relationship(office, "numbering", "n", "lists.xml")),
		"docs/look.xml":  docxtest.Story(word, "styles", styles),
		"docs/lists.xml": docxtest.Story(word, "numbering", numbering),
	}
}

func docxLevelXML(level, start, format, text, more string) string {
	return `<w:lvl w:ilvl="` + level + `"><w:start w:val="` + start + `"/><w:numFmt w:val="` + format + `"/>` + more + `<w:lvlText w:val="` + text + `"/><w:lvlJc w:val="left"/></w:lvl>`
}

func docxListXML(id string, levels ...string) string {
	return `<w:abstractNum w:abstractNumId="` + id + `"><w:multiLevelType w:val="multilevel"/>` + strings.Join(levels, "") + `</w:abstractNum>`
}

func docxInstanceXML(id, list, overrides string) string {
	return `<w:num w:numId="` + id + `"><w:abstractNumId w:val="` + list + `"/>` + overrides + `</w:num>`
}

// docxItem is a paragraph that sets its list and level itself.
func docxItem(id, level, text string) string {
	return `<w:p><w:pPr><w:numPr><w:ilvl w:val="` + level + `"/><w:numId w:val="` + id + `"/></w:numPr></w:pPr>` + docxScriptText(text) + `</w:p>`
}

func TestDOCXNumbersOfHeadingsAndListsAreKept(t *testing.T) {
	numbering := docxListXML("0", docxLevelXML("0", "1", "decimal", "%1.", `<w:pStyle w:val="Heading1"/>`)) + docxInstanceXML("1", "0", "")
	styles := `<w:style w:type="paragraph" w:styleId="Heading1"><w:pPr><w:numPr><w:numId w:val="1"/></w:numPr></w:pPr></w:style>`
	body := docxStyledParagraph("Heading1", docxScriptText("Scope of the agreement")) +
		docxItem("1", "0", "Liability is limited to 100 EUR.") +
		docxtest.Paragraph("See section 2 above.")
	for name, ns := range map[string][2]string{"transitional": {docxWordNamespace, testDOCXOfficeNS}, "strict": {docxStrictNamespace, testDOCXStrictNS}} {
		t.Run(name, func(t *testing.T) {
			got, err := extractStoryFixture(t, "body", docxNumberedPackage(ns[0], ns[1], numbering, styles, body))
			require.NoError(t, err)
			require.Equal(t, "1. Scope of the agreement\n\n2. Liability is limited to 100 EUR.\n\nSee section 2 above.", got)
		})
	}
}

// docxNumberedText extracts the body of a document that starts with a lead
// paragraph, and returns the paragraphs after it.
func docxNumberedText(t *testing.T, numbering, styles, body string) string {
	t.Helper()
	const lead = "Visible lead paragraph."
	got, err := extractStoryFixture(t, "body", docxNumberedPackage(docxWordNamespace, testDOCXOfficeNS, numbering, styles, docxItem("0", "0", lead)+body))
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(got, lead), got)
	return strings.TrimPrefix(strings.TrimPrefix(got, lead), "\n\n")
}

// docxClauses numbers 1. then 1.a) then 1.a-i.
func docxClauses(id string) string {
	return docxListXML(id, docxLevelXML("0", "1", "decimal", "%1.", ""), docxLevelXML("1", "1", "lowerLetter", "%1.%2)", ""), docxLevelXML("2", "1", "lowerRoman", "%1.%2-%3", ""))
}

func docxStartXML(level, start string) string {
	return `<w:lvlOverride w:ilvl="` + level + `"><w:startOverride w:val="` + start + `"/></w:lvlOverride>`
}

// Each item is instance/level=number. The rows cover one rule each: all instances of a
// list share its counters, an override counts once on its own level, a restart takes the
// start of the instance that causes it, and a level without a paragraph is shown at its
// start and counts as used.
func TestDOCXNumbersCountLikeWord(t *testing.T) {
	numbering := docxListXML("20", docxLevelXML("0", "1", "upperLetter", "%1", ""), docxLevelXML("1", "1", "decimal", "%1%2", ""), docxLevelXML("2", "1", "lowerRoman", "%1%2.%3", "")) +
		docxListXML("21", docxLevelXML("0", "1", "decimal", "%1", ""), docxLevelXML("1", "1", "decimal", "%1/%2", `<w:lvlRestart w:val="0"/>`)) +
		docxListXML("22", docxLevelXML("0", "2", "decimal", "%1", ""), docxLevelXML("1", "3", "decimal", "%1.%2", ""), docxLevelXML("2", "5", "decimal", "%1.%2.%3", "")) +
		docxListXML("23", docxLevelXML("0", "1", "decimal", "%1", ""), docxLevelXML("1", "1", "decimal", "%1.%2", ""), docxLevelXML("2", "1", "decimal", "#%3", `<w:lvlRestart w:val="1"/>`)) +
		docxListXML("24", docxLevelXML("0", "1", "upperRoman", "%1-%3", ""), docxLevelXML("1", "1", "decimal", "%1%2)", "")) +
		docxListXML("25", docxLevelXML("0", "1", "bullet", "-", ""), docxLevelXML("1", "1", "decimal", "%2.", "")) +
		docxListXML("26", docxLevelXML("0", "1", "decimal", "%1", ""), docxLevelXML("1", "1", "decimal", "%1.%2", `<w:lvlRestart w:val="7"/>`)) +
		docxInstanceXML("41", "20", "") + docxInstanceXML("42", "20", "") + docxInstanceXML("43", "20", docxStartXML("0", "4")) +
		docxInstanceXML("44", "20", docxStartXML("1", "3")) + docxInstanceXML("45", "20", docxStartXML("0", "8")) +
		docxInstanceXML("46", "20", `<w:lvlOverride w:ilvl="1">`+docxLevelXML("1", "6", "decimalZero", "%1-%2", `<w:lvlRestart w:val="0"/>`)+`</w:lvlOverride>`) +
		docxInstanceXML("51", "21", "") + docxInstanceXML("52", "21", "") + docxInstanceXML("53", "21", docxStartXML("1", "7")) +
		docxInstanceXML("54", "22", "") + docxInstanceXML("55", "23", "") + docxInstanceXML("56", "24", "") + docxInstanceXML("57", "25", "") + docxInstanceXML("58", "26", "")
	for _, tc := range []struct{ name, items string }{
		{"instances share the numbers of their list", "41/0=A 42/0=B 42/0=C 41/0=D"},
		{"lower levels are shared", "42/0=A 42/1=A1 41/1=A2 41/2=A2.i 42/2=A2.ii 42/0=B 41/1=B1"},
		{"start override counts once", "42/0=A 43/0=D 43/0=E 42/0=F 43/0=G"},
		{"start override comes first", "43/0=D 41/0=E 43/0=F"},
		{"two instances with an override", "43/0=D 45/0=H 43/0=I 45/0=J 41/0=K"},
		{"override of a lower level", "41/0=A 44/1=A3 41/1=A4 44/1=A5 44/1=A6 41/0=B 41/1=B1 44/1=B2 44/1=B3"},
		{"override on the first use of its level only", "43/1=A1 43/0=D 43/1=D1 43/0=E"},
		{"restart takes the start of its instance", "44/0=A 41/1=A3 44/0=B 41/1=B3 44/1=B3 41/0=C 44/1=C1"},
		{"level without restart", "51/0=1 51/1=1/1 51/1=1/2 52/0=2 51/1=2/3 52/1=2/4"},
		{"level without restart and an override", "52/0=1 52/1=1/1 53/1=1/7 52/0=2 53/1=2/8"},
		{"restart after the first level only", "55/0=1 55/2=#1 55/1=1.2 55/2=#2 55/0=2 55/1=2.1 55/2=#1"},
		{"restart after a level that is not higher", "58/0=1 58/1=1.1 58/0=2 58/1=2.1 58/1=2.2"},
		{"skipped level is shown and counts", "41/0=A 41/2=A1.i 41/2=A1.ii 41/1=A2 41/2=A2.i"},
		{"first level without a paragraph", "41/2=A1.i 41/0=B 41/2=B1.i 41/1=B2"},
		{"levels without a paragraph keep their start", "54/1=2.3 54/2=2.3.5 54/0=3 54/2=3.3.5 54/1=3.4"},
		{"skipped level of an instance with an override", "42/0=A 42/0=B 44/2=B1.i 42/1=B4 44/1=B3 42/1=B4"},
		{"skipped level with an override of its own", "43/1=A1 42/1=A2 43/0=D 42/0=E"},
		{"skipped level after a restart with an override", "44/0=A 41/2=A3.i 41/1=A2 44/1=A3 41/2=A3.i"},
		{"level that names a lower one", "56/1=1) 56/0= 56/1=1) 56/1=2)"},
		{"bullet restarts the levels below it", "57/0= 57/1=1. 57/1=2. 57/0= 57/1=1."},
		{"level replaced for one instance", "46/1=A-01 41/1=A2 46/0=B 46/1=B-01 41/1=B2"},
		{"no such instance, level or list", "0/0= 99/0= 41/9= 51/2= 41/0=A"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body strings.Builder
			var want []string
			for i, item := range strings.Fields(tc.items) {
				place, number, _ := strings.Cut(item, "=")
				id, level, _ := strings.Cut(place, "/")
				text := "p" + strconv.Itoa(i)
				body.WriteString(docxItem(id, level, text))
				want = append(want, strings.TrimSpace(number+" "+text))
			}
			require.Equal(t, want, strings.Split(docxNumberedText(t, numbering, "", body.String()), "\n\n"))
		})
	}
}

func TestDOCXNumbersOfStyles(t *testing.T) {
	link := func(style string) string { return `<w:pStyle w:val="` + style + `"/>` }
	// These lists name a style whose own list names another one.
	var hops, hopItems strings.Builder
	for i := range 20 {
		hop := strconv.Itoa(100 + i)
		hops.WriteString(`<w:abstractNum w:abstractNumId="` + hop + `"><w:numStyleLink w:val="Hop"/></w:abstractNum>` + docxInstanceXML(hop, hop, ""))
		hopItems.WriteString(docxItem(hop, "0", "x"))
	}
	numbering := docxListXML("0", docxLevelXML("0", "1", "upperRoman", "Part %1:", link("H1")), docxLevelXML("1", "1", "decimal", "Rule %1.%2", link("H2")+`<w:isLgl/>`), docxLevelXML("2", "1", "upperLetter", "[%3]", link("H3"))) +
		docxClauses("1") + docxClauses("6") + docxClauses("7") + docxClauses("8") + docxClauses("9") +
		`<w:abstractNum w:abstractNumId="2"><w:numStyleLink w:val="Steps"/></w:abstractNum>` +
		docxListXML("3", `<w:styleLink w:val="Steps"/>`, docxLevelXML("0", "1", "decimal", "Step %1:", "")) +
		`<w:abstractNum w:abstractNumId="4"><w:numStyleLink w:val="Circle"/></w:abstractNum>` +
		`<w:abstractNum w:abstractNumId="5"><w:numStyleLink w:val="Missing"/></w:abstractNum>` + hops.String() +
		docxInstanceXML("0", "1", "") + docxInstanceXML("10", "0", "") + docxInstanceXML("1", "1", "") + docxInstanceXML("2", "2", "") + docxInstanceXML("3", "3", "") + docxInstanceXML("4", "4", "") + docxInstanceXML("5", "5", "") + docxInstanceXML("26", "6", "") + docxInstanceXML("16", "6", "") + docxInstanceXML("7", "7", "") + docxInstanceXML("8", "8", "") + docxInstanceXML("9", "9", "")
	style := func(id, base, properties string) string {
		return `<w:style w:type="paragraph" w:styleId="` + id + `"><w:basedOn w:val="` + base + `"/><w:pPr><w:numPr>` + properties + `</w:numPr></w:pPr></w:style>`
	}
	id := func(value string) string { return `<w:numId w:val="` + value + `"/>` }
	level := func(value string) string { return `<w:ilvl w:val="` + value + `"/>` }
	hop := `<w:style w:type="numbering" w:styleId="Hop"><w:pPr><w:numPr>` + id("2") + `</w:numPr></w:pPr></w:style>`
	styles := hop + style("Early", "Normal", id("10")) + style("H1", "Normal", id("10")) + style("H2", "Normal", level("1")+id("10")) + style("H3", "Normal", id("10")) +
		style("Clause", "H2", "") + style("Off", "H2", id("0")) + style("OnlyLevel", "H1", level("1")) + style("Unlinked", "Normal", level("2")+id("10")) +
		style("Plain", "Normal", id("1")) + style("PlainLower", "Plain", level("1")) +
		style("LoopA", "LoopB", "") + style("LoopB", "LoopA", id("7")) + style("RingA", "RingB", id("7")) + style("RingB", "RingA", "") + style("Gone", "Normal", id("99")) + style("Self", "Self", level("1")+id("7")) +
		style("First", "Normal", id("26")) + style("Second", "Normal", id("16")) + style("Child", "First", id("16")) + style("Lower", "First", level("1")) +
		// List 8: Deep names it first, but takes level 1 from its base. Steps comes before
		// Notes on that level.
		style("Base", "Normal", level("1")) + style("Steps", "Normal", level("1")+id("8")) + style("Deep", "Base", id("8")) + style("Notes", "Normal", level("1")+id("8")) + style("Title", "Normal", id("8")) +
		// List 9: Letter is based on a heading with a link, so it has no number.
		style("Letter", "H1", id("9")) + style("Report", "Normal", id("9")) +
		`<w:style w:type="paragraph" w:styleId="Old"><w:pPr><w:pPrChange w:id="1" w:author="a"><w:pPr><w:numPr>` + id("1") + `</w:numPr></w:pPr></w:pPrChange></w:pPr></w:style>` +
		`<w:style w:type="numbering" w:styleId="Steps"><w:pPr><w:numPr>` + id("3") + `</w:numPr></w:pPr></w:style>` +
		`<w:style w:type="numbering" w:styleId="Circle"><w:pPr><w:numPr>` + id("4") + `</w:numPr></w:pPr></w:style>`
	p := func(style, own string) string {
		return `<w:p><w:pPr><w:pStyle w:val="` + style + `"/><w:numPr>` + own + `</w:numPr></w:pPr>` + docxScriptText(style) + `</w:p>`
	}
	defaultNumbered := `<w:style w:type="paragraph" w:default="1" w:styleId="Normal"><w:pPr><w:numPr>` + id("1") + `</w:numPr></w:pPr></w:style>`
	for _, tc := range []struct{ name, styles, body, want string }{
		{"headings", styles, p("H1", "") + p("H1", "") + p("H2", "") + p("H2", "") + p("H1", "") + p("H2", ""), "Part I: H1|Part II: H1|Rule 2.1 H2|Rule 2.2 H2|Part III: H1|Rule 3.1 H2"},
		{"style based on a heading", styles, p("H1", "") + p("Clause", "") + p("H2", "") + p("Clause", ""), "Part I: H1|Rule 1.1 Clause|Rule 1.2 H2|Rule 1.3 Clause"},
		{"style without numbers", styles, p("Off", "") + p("H2", "") + p("Off", "") + p("Clause", ""), "Off|Rule 1.1 H2|Off|Rule 1.2 Clause"},
		{"paragraph without numbers", styles, p("H1", "") + p("H1", id("0")) + p("H2", id("0")) + p("H1", ""), "Part I: H1|H1|H2|Part II: H1"},
		{"level that is linked to another style", styles, p("H3", "") + p("H1", "") + p("Early", "") + p("Unlinked", "") + p("H2", "") + p("OnlyLevel", "") + p("H2", ""), "H3|Part I: H1|Early|Unlinked|Rule 1.1 H2|OnlyLevel|Rule 1.2 H2"},
		{"level without a link", styles, p("Plain", "") + p("PlainLower", "") + p("PlainLower", ""), "1. Plain|1.a) PlainLower|1.b) PlainLower"},
		{"level without a link that two styles use", styles, p("Second", "") + p("First", "") + p("Second", "") + p("Child", "") + p("Child", "") + p("Lower", "") + p("Second", id("26")), "Second|1. First|Second|2. Child|3. Child|3.a) Lower|4. Second"},
		{"two styles on a lower level", styles, p("Steps", "") + p("Notes", "") + p("Steps", "") + p("Notes", "") + p("Title", "") + p("Steps", ""), "1.a) Steps|Notes|1.b) Steps|Notes|2. Title|2.a) Steps"},
		{"style that takes its level from its base", styles, p("Title", "") + p("Deep", "") + p("Title", ""), "1. Title|Deep|2. Title"},
		{"style that no level numbers takes none", styles, p("Report", "") + p("Letter", "") + p("Report", ""), "1. Report|Letter|2. Report"},
		{"level set on the paragraph", styles, p("H1", level("2")) + p("H2", id("1")) + p("H2", id("10")), "[A] H1|1.a) H2|Rule 1.2 H2"},
		{"properties over a style that gives no number", styles, p("Unlinked", level("0")) + p("Unlinked", id("1")), "Unlinked|1. Unlinked"},
		{"styles based on each other whose level is taken", styles, p("RingA", "") + p("LoopB", "") + p("RingB", "") + p("Gone", ""), "RingA|1. LoopB|RingB|Gone"},
		{"styles based on each other", styles, p("LoopA", "") + p("LoopB", "") + p("Self", ""), "1. LoopA|2. LoopB|2.a) Self"},
		{"numbering before a tracked change", styles, p("Old", ""), "Old"},
		{"default style", defaultNumbered, docxtest.Paragraph("none") + p("Unknown", "") + p("Normal", id("0")), "1. none|2. Unknown|Normal"},
		{"levels in a numbering style", styles, p("a", id("2")) + p("b", id("2")) + p("c", id("4")) + p("d", id("5")), "Step 1: a|Step 2: b|c|d"},
		{"list of a numbering style that names another one", styles, hopItems.String(), strings.TrimSuffix(strings.Repeat("x|", 20), "|")},
		{"list set over a style without numbers", styles, p("Off", id("10")), "Rule 1.1 Off"},
		{"no style sheet", `<w:style>`, p("H1", "") + p("H1", id("1")), "H1|1. H1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := docxNumberedText(t, numbering, tc.styles, tc.body)
			require.Equal(t, tc.want, strings.ReplaceAll(got, "\n\n", "|"))
		})
	}
}

func TestDOCXNumberFormats(t *testing.T) {
	for _, tc := range []struct {
		format docxNumberFormat
		want   map[int]string
	}{
		{docxDecimal, map[int]string{0: "0", 1: "1", 1000: "1000"}},
		{docxDecimalZero, map[int]string{0: "00", 9: "09", 10: "10", 101: "101"}},
		{docxUpperLetter, map[int]string{0: "", 1: "A", 26: "Z", 27: "AA", 28: "BB", 53: "AAA", 806: strings.Repeat("Z", 31), 807: ""}},
		{docxLowerLetter, map[int]string{1: "a", 52: "zz"}},
		{docxUpperRoman, map[int]string{0: "", 1: "I", 4: "IV", 9: "IX", 14: "XIV", 40: "XL", 90: "XC", 400: "CD", 1994: "MCMXCIV", 3999: "MMMCMXCIX", 4000: "MMMM", 32000: ""}},
		{docxLowerRoman, map[int]string{3: "iii", 2026: "mmxxvi"}},
		{docxNoNumber, map[int]string{1: ""}},
		{docxBullet, map[int]string{1: ""}},
		{docxUnknownFormat, map[int]string{1: ""}},
	} {
		for value, want := range tc.want {
			got, ok := docxNumberText(value, tc.format)
			require.Equal(t, want, got, "format %d of %d", tc.format, value)
			require.Equal(t, want != "", ok)
		}
	}
}

func TestDOCXNumberTextOfLevels(t *testing.T) {
	level := func(index, format, text, more string) string { return docxLevelXML(index, "1", format, text, more) }
	nine := ""
	for i := range 9 {
		nine += docxLevelXML(strconv.Itoa(i), strconv.Itoa(10+i), "decimal", "%1.%2.%3.%4.%5.%6.%7.%8.%9"[:3*i+2], "")
	}
	for _, tc := range []struct{ name, levels, level, want string }{
		{"text around the number", level("0", "decimal", " § %1  of ", ""), "0", "§ 1 of x"},
		{"line break and tab in the text", level("0", "decimal", "No.&#10;&#10;%1&#9;", ""), "0", "No. 1 x"},
		{"all nine levels", nine, "8", "10.11.12.13.14.15.16.17.18 x"},
		{"percent signs", level("0", "decimal", "%%1 %0 %", ""), "0", "%1 %0 % x"},
		{"bullet", level("0", "bullet", "%1", ""), "0", "x"},
		{"letter as a bullet", level("0", "bullet", "o", ""), "0", "x"},
		{"bullet above", level("0", "bullet", "•", "") + level("1", "decimal", "%1%2)", ""), "1", "1) x"},
		{"text without a letter or digit", level("0", "decimal", "–", ""), "0", "x"},
		{"words without a number", level("0", "none", "Note:", ""), "0", "Note: x"},
		{"level without a number", level("0", "decimal", "%1.", "") + level("1", "none", "%1.%2", ""), "1", "1. x"},
		{"unknown format", level("0", "chineseCounting", "%1.", ""), "0", "x"},
		{"words of an unknown format", level("0", "chineseCounting", "No.", ""), "0", "x"},
		{"unknown format above", level("0", "cardinalText", "%1", "") + level("1", "decimal", "%1.%2", ""), "1", "x"},
		{"unknown format above shown as a decimal", level("0", "cardinalText", "%1", "") + level("1", "decimal", "%1.%2", `<w:isLgl/>`), "1", "1.1 x"},
		{"legal numbers", level("0", "upperRoman", "%1", "") + level("1", "lowerLetter", "%1.%2", `<w:isLgl/>`), "1", "1.1 x"},
		{"legal numbers keep a leading zero", level("0", "decimalZero", "%1", "") + level("1", "lowerLetter", "%1.%2", `<w:isLgl w:val="1"/>`), "1", "01.1 x"},
		{"legal numbers off", level("0", "upperRoman", "%1", "") + level("1", "lowerLetter", "%1.%2", `<w:isLgl w:val="0"/>`), "1", "I.a x"},
		{"no format", `<w:lvl w:ilvl="0"><w:start w:val="2"/><w:lvlText w:val="%1."/></w:lvl>`, "0", "2. x"},
		{"no start", `<w:lvl w:ilvl="0"><w:numFmt w:val="decimal"/><w:lvlText w:val="%1."/></w:lvl>`, "0", "0. x"},
		{"no text", `<w:lvl w:ilvl="0"><w:start w:val="1"/><w:numFmt w:val="decimal"/></w:lvl>`, "0", "x"},
		{"start that is not a number", docxLevelXML("0", "one", "decimal", "%1.", ""), "0", "x"},
		{"start above the limit", docxLevelXML("0", "32768", "decimal", "%1.", ""), "0", "x"},
		{"highest start", docxLevelXML("0", "32767", "decimal", "%1.", ""), "0", "32767. x"},
		{"level above is not defined", level("1", "decimal", "%1.%2", ""), "1", "x"},
		{"text of 31 characters", level("0", "decimal", strings.Repeat("é", 30)+"%1", ""), "0", strings.Repeat("é", 30) + "1 x"},
		{"text of 32 characters", level("0", "decimal", strings.Repeat("é", 31)+"%1", ""), "0", "x"},
		{"text that is too long as defined", level("0", "decimal", strings.Repeat("é", 32), ""), "0", "x"},
		{"more than nine numbers", level("0", "decimal", strings.Repeat("%1", 10), ""), "0", "x"},
		{"level after the ninth", level("0", "decimal", "%1.", "") + level("9", "decimal", "%1)", ""), "0", "1. x"},
		{"level below zero", docxLevelXML("-1", "1", "decimal", "%1.", ""), "0", "x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, docxNumberedText(t, docxListXML("0", tc.levels)+docxInstanceXML("1", "0", ""), "", docxItem("1", tc.level, "x")))
		})
	}
}

func TestDOCXNumbersInTablesAndOfChangedParagraphs(t *testing.T) {
	numbering := docxClauses("0") + docxInstanceXML("1", "0", "")
	r, p, item := docxScriptText, docxtest.Paragraph, func(text string) string { return docxItem("1", "0", text) }
	mark := func(properties, runs string) string {
		return `<w:p><w:pPr><w:numPr><w:ilvl w:val="0"/><w:numId w:val="1"/></w:numPr><w:rPr>` + properties + `</w:rPr></w:pPr>` + runs + `</w:p>`
	}
	const del, ins = `<w:del w:id="1" w:author="a"/>`, `<w:ins w:id="1" w:author="a"/>`
	change := func(kind, runs string) string {
		return `<w:` + kind + ` w:id="1" w:author="a">` + runs + `</w:` + kind + `>`
	}
	const hiding = `<w:style w:type="character" w:styleId="Internal"><w:rPr><w:vanish/></w:rPr></w:style>` +
		`<w:style w:type="paragraph" w:styleId="Remark"><w:pPr><w:numPr><w:numId w:val="1"/></w:numPr></w:pPr><w:rPr><w:vanish/></w:rPr></w:style>`
	for _, tc := range []struct{ name, body, want string }{
		{"cells with text", docxTableXML(docxRowXML(docxCellXML(item("a")), docxTextCellXML("b")), docxRowXML(docxCellXML(item("c")+item("d")), docxTextCellXML("e"))) + item("f"), "1. a\tb\n\n2. c\n\n3. d\te\n\n4. f"},
		{"cells that hold only a number", docxTableXML(docxRowXML(docxCellXML(item("")), docxTextCellXML("Bolt")), docxRowXML(docxCellXML(item("")), docxTextCellXML("Nut"))), "1.\tBolt\n\n2.\tNut"},
		{"cell with an empty paragraph before its text", docxTableXML(docxRowXML(docxCellXML(item("")+p("a")), docxTextCellXML("b"))) + item("c"), "a\tb\n\n2. c"},
		{"cell with an empty paragraph after a table", docxTableXML(docxRowXML(docxCellXML(docxTableXML(docxRowXML(docxTextCellXML("a")))+item("")), docxTextCellXML("b"))) + item("c"), "a\n\nb\n\n2. c"},
		{"cell with two empty paragraphs", docxTableXML(docxRowXML(docxCellXML(item("")+item("")), docxTextCellXML("a"))) + item("b"), "1.\ta\n\n3. b"},
		{"deleted cell before a cell with a number", docxTableXML(docxRowXML(`<w:tc><w:tcPr><w:cellDel w:id="1" w:author="a"/></w:tcPr>`+item("gone")+`</w:tc>`, docxCellXML(item("")), docxTextCellXML("a"))), "1.\ta"},
		{"cell with an empty paragraph after its text", docxTableXML(docxRowXML(docxCellXML(item("a")+item("")), docxTextCellXML("b"))) + item("c"), "1. a\tb\n\n3. c"},
		{"text box without text", `<w:p><w:r><w:drawing><w:txbxContent>` + item("") + `</w:txbxContent></w:drawing></w:r></w:p>` + item("a"), "1. a"},
		{"paragraph without text", item("a") + item("") + item("b"), "1. a\n\n3. b"},
		{"paragraph with a space", item(" ") + item(" b"), "2. b"},
		{"paragraphs between items", item("a") + p("x") + item("b"), "1. a\n\nx\n\n2. b"},
		{"line break in an item", `<w:p><w:pPr><w:numPr><w:numId w:val="1"/></w:numPr></w:pPr><w:r><w:t>a</w:t><w:br/><w:t>b</w:t></w:r></w:p>`, "1. a\nb"},
		{"deleted paragraph", item("a") + mark(del, change("del", r("gone"))) + item("b"), "1. a\n\n2. b"},
		{"paragraph that was moved away", item("a") + mark(`<w:moveFrom w:id="1" w:author="a"/>`, change("moveFrom", r("gone"))) + mark(`<w:moveTo w:id="1" w:author="a"/>`, change("moveTo", r("b"))), "1. a\n\n2. b"},
		{"text deleted but not its mark", item("a") + mark("", change("del", r("gone"))) + item("b"), "1. a\n\n3. b"},
		{"inserted paragraph", item("a") + mark(ins, change("ins", r("b"))) + item("c"), "1. a\n\n2. b\n\n3. c"},
		{"deleted mark joins two items", item("a") + mark(del, r("b")) + item("c") + item("d"), "1. a\n\n2. bc\n\n3. d"},
		{"deleted mark before a plain paragraph", mark(del, r("a")) + p("b") + item("c"), "ab\n\n1. c"},
		{"deleted mark before a table", mark(del, r("a")) + docxTableXML(docxRowXML(docxTextCellXML("b"))) + mark(del, "") + docxTableXML(docxRowXML(docxCellXML(item("c")))), "1. a\n\nb\n\n2. c"},
		{"deleted table row", docxTableXML(`<w:tr><w:trPr>`+del+`</w:trPr>`+docxCellXML(item("gone"))+`</w:tr>`, docxRowXML(docxCellXML(item("a")))), "1. a"},
		{"numbering before a tracked change", `<w:p><w:pPr><w:pPrChange w:id="1" w:author="a"><w:pPr><w:numPr><w:numId w:val="1"/></w:numPr></w:pPr></w:pPrChange></w:pPr>` + r("a") + `</w:p>`, "a"},
		{"numbering outside a paragraph", `<w:pPr><w:numPr><w:numId w:val="1"/></w:numPr></w:pPr>` + p("a"), "a"},
		{"inserted numbering", `<w:p><w:pPr><w:numPr><w:ilvl w:val="0"/><w:numId w:val="1"/>` + ins + `</w:numPr></w:pPr>` + r("a") + `</w:p>`, "1. a"},
		{"hidden paragraph", item("a") + mark(`<w:vanish/>`, docxHiddenRun("gone")) + item("b"), "1. a\n\n2. b"},
		{"paragraph hidden by a character style", item("a") + mark(`<w:rStyle w:val="Internal"/>`, docxHiddenRun("gone")) + item("b"), "1. a\n\n2. b"},
		{"paragraph hidden by its style", item("a") + docxStyledParagraph("Remark", r("gone")) + item("b"), "1. a\n\n2. b"},
		{"hidden text with a visible mark", item("a") + mark("", docxHiddenRun("gone")) + item("b"), "1. a\n\n3. b"},
		{"visible text with a hidden mark", mark(`<w:vanish/>`, r("a")) + item("b"), "1. a\n\n2. b"},
		{"mark that is not hidden", mark(`<w:vanish w:val="0"/>`, "") + item("b"), "2. b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, docxNumberedText(t, numbering, hiding, tc.body))
		})
	}
}

// The notes of one part continue the same numbers, and the footers those of the
// headers.
func TestDOCXStoriesCountTheirListsOnTheirOwn(t *testing.T) {
	item := func(text string) string { return docxItem("1", "0", text) }
	parts := docxNumberedPackage(docxWordNamespace, testDOCXOfficeNS, docxClauses("0")+docxInstanceXML("1", "0", ""), "",
		item("Body")+`<w:p><w:pPr><w:numPr><w:numId w:val="1"/></w:numPr></w:pPr><w:r><w:drawing><w:txbxContent>`+item("Box")+docxTableXML(docxRowXML(docxCellXML(item("Cell"))))+`</w:txbxContent></w:drawing></w:r>`+
			docxScriptText("Anchor")+`<w:r><w:footnoteReference w:id="1"/><w:footnoteReference w:id="2"/><w:commentReference w:id="1"/></w:r></w:p>`+item("End")+
			`<w:sectPr><w:headerReference r:id="h"/><w:footerReference r:id="g"/></w:sectPr>`)
	parts["docs/_rels/main.xml.rels"] = docxtest.Relationships(
		docxtest.Relationship(testDOCXOfficeNS, "numbering", "n", "lists.xml"),
		docxtest.Relationship(testDOCXOfficeNS, "header", "h", "header.xml"),
		docxtest.Relationship(testDOCXOfficeNS, "footer", "g", "footer.xml"),
		docxtest.Relationship(testDOCXOfficeNS, "footnotes", "f", "notes.xml"),
		docxtest.Relationship(testDOCXOfficeNS, "comments", "c", "comments.xml"))
	parts["docs/header.xml"] = docxtest.Story(docxWordNamespace, "hdr", docxTableXML(docxRowXML(docxCellXML(item("Left")), docxCellXML(item("Right"))))+item("Header"))
	parts["docs/footer.xml"] = docxtest.Story(docxWordNamespace, "ftr", item("Footer"))
	parts["docs/notes.xml"] = docxtest.Story(docxWordNamespace, "footnotes", `<w:footnote w:id="1">`+item("Note")+item("More")+`</w:footnote><w:footnote w:id="2">`+item("Other")+`</w:footnote>`)
	parts["docs/comments.xml"] = docxtest.Story(docxWordNamespace, "comments", `<w:comment w:id="1">`+item("Remark")+`</w:comment>`)
	got, err := extractStoryFixture(t, "body,footnotes,headers,footers,comments", parts)
	require.NoError(t, err)
	require.Equal(t, "1. Body\n\n1. Box\n\n2. Cell\n\n2. Anchor\n\n3. End\n\n1. Note\n\n2. More\n\n3. Other\n\n[DOCX header]\n1. Left\t2. Right\n\n3. Header\n\n[DOCX footer]\n4. Footer\n\n[DOCX comment]\n1. Remark", got)
}

// The notes continue each other on every level, whatever stands between them. A note that
// only deleted text refers to does not count, and the endnotes start again.
func TestDOCXNotesContinueTheirLists(t *testing.T) {
	note := func(kind, id string, items ...string) string {
		return `<w:` + kind + ` w:id="` + id + `">` + strings.Join(items, "") + `</w:` + kind + `>`
	}
	reference := func(kind, id string) string { return `<w:r><w:` + kind + `Reference w:id="` + id + `"/></w:r>` }
	parts := docxNumberedPackage(docxWordNamespace, testDOCXOfficeNS, docxClauses("0")+docxInstanceXML("1", "0", "")+docxInstanceXML("2", "0", docxStartXML("0", "6")), "",
		docxItem("1", "0", "Fees")+docxScriptParagraph(docxScriptText("Terms"), reference("footnote", "3"), reference("footnote", "4"),
			`<w:del w:id="9" w:author="a">`+reference("footnote", "5")+`</w:del>`, reference("footnote", "6"), reference("footnote", "7"), reference("endnote", "2"))+docxItem("1", "1", "Refunds"))
	parts["docs/_rels/main.xml.rels"] = docxtest.Relationships(
		docxtest.Relationship(testDOCXOfficeNS, "numbering", "n", "lists.xml"),
		docxtest.Relationship(testDOCXOfficeNS, "footnotes", "f", "notes.xml"),
		docxtest.Relationship(testDOCXOfficeNS, "endnotes", "e", "ends.xml"))
	parts["docs/notes.xml"] = docxtest.Story(docxWordNamespace, "footnotes",
		note("footnote", "3", docxItem("1", "0", "Cash"), docxItem("1", "1", "Coins"))+
			note("footnote", "4", docxItem("1", "1", "Notes"), docxtest.Paragraph("Ask first."))+
			note("footnote", "5", docxItem("1", "0", "gone"))+
			note("footnote", "6", docxItem("2", "0", "Card"))+
			note("footnote", "7", docxItem("1", "0", "Transfer"), docxItem("1", "1", "Fast")))
	parts["docs/ends.xml"] = docxtest.Story(docxWordNamespace, "endnotes", note("endnote", "2", docxItem("1", "0", "Source")))
	got, err := extractStoryFixture(t, "body,footnotes,endnotes", parts)
	require.NoError(t, err)
	require.Equal(t, "1. Fees|Terms|1.a) Refunds|1. Cash|1.a) Coins|1.b) Notes|Ask first.|6. Card|7. Transfer|7.a) Fast|1. Source", strings.ReplaceAll(got, "\n\n", "|"))
}

// A contract whose titles, clauses and items are the levels of one list, linked
// to the heading styles (ECMA-376 Part 1, 17.9.23). The clauses show the title as a
// decimal (17.9.4), and each level starts again after a higher one (17.9.10).
func TestDOCXNumbersOfAContract(t *testing.T) {
	link := func(style string) string { return `<w:pStyle w:val="` + style + `"/>` }
	numbering := docxListXML("0",
		docxLevelXML("0", "1", "upperRoman", "Title %1.", link("Heading1")),
		docxLevelXML("1", "1", "decimalZero", "Clause %1.%2", link("Heading2")+`<w:isLgl/>`),
		docxLevelXML("2", "1", "lowerLetter", "%3)", link("Item")),
		docxLevelXML("3", "1", "lowerRoman", "%3.%4)", "")) + docxInstanceXML("1", "0", "")
	style := func(id, level string) string {
		return `<w:style w:type="paragraph" w:styleId="` + id + `"><w:basedOn w:val="Normal"/><w:pPr><w:numPr><w:ilvl w:val="` + level + `"/><w:numId w:val="1"/></w:numPr></w:pPr></w:style>`
	}
	styles := `<w:style w:type="paragraph" w:default="1" w:styleId="Normal"/>` + style("Heading1", "0") + style("Heading2", "1") + style("Item", "2")
	p := func(style, text string) string { return docxStyledParagraph(style, docxScriptText(text)) }
	require.Equal(t, strings.Join([]string{
		"Title I. Definitions",
		"Clause 1.01 Terms",
		"a) Buyer means the first party.",
		"b) Seller means the second party.",
		"Clause 1.02 Reading",
		"a) Titles have no effect.",
		"Title II. Price",
		"Clause 2.01 Amount",
		"a) The price is 100 EUR,",
		"a.i) without tax, and",
		"a.ii) without freight.",
		"b) See Clause 1.02.",
	}, "\n\n"), docxNumberedText(t, numbering, styles,
		p("Heading1", "Definitions")+p("Heading2", "Terms")+p("Item", "Buyer means the first party.")+p("Item", "Seller means the second party.")+
			p("Heading2", "Reading")+p("Item", "Titles have no effect.")+
			p("Heading1", "Price")+p("Heading2", "Amount")+p("Item", "The price is 100 EUR,")+docxItem("1", "3", "without tax, and")+docxItem("1", "3", "without freight.")+p("Item", "See Clause 1.02.")))
}

// A manual whose procedures use one list. A second instance starts at 1 again with a
// start override (ECMA-376 Part 1, 17.9.27), a bullet has no number (17.9.17), and the
// steps in a table and after it continue the procedure.
func TestDOCXNumbersOfAManual(t *testing.T) {
	numbering := docxListXML("0", docxLevelXML("0", "1", "decimal", "Step %1:", ""), docxLevelXML("1", "1", "lowerLetter", "%2)", "")) +
		docxListXML("1", docxLevelXML("0", "1", "bullet", "•", "")) +
		docxInstanceXML("1", "0", "") + docxInstanceXML("2", "0", docxStartXML("0", "1")) + docxInstanceXML("3", "1", "")
	cell := func(text string) string { return docxCellXML(docxItem("2", "0", text)) }
	require.Equal(t, strings.Join([]string{
		"Install",
		"Step 1: Open the case.",
		"a) Remove two screws.",
		"b) Lift the lid.",
		"Step 2: Insert the card.",
		"Keep the screws.",
		"Remove",
		"Step 1: Stop the service.\tWait for the light.",
		"Step 2: Unplug the cable.",
		"Step 3: Close the case.",
	}, "\n\n"), docxNumberedText(t, numbering, "",
		docxtest.Paragraph("Install")+docxItem("1", "0", "Open the case.")+docxItem("1", "1", "Remove two screws.")+docxItem("1", "1", "Lift the lid.")+
			docxItem("1", "0", "Insert the card.")+docxItem("3", "0", "Keep the screws.")+
			docxtest.Paragraph("Remove")+docxTableXML(docxRowXML(cell("Stop the service."), docxTextCellXML("Wait for the light.")), docxRowXML(cell("Unplug the cable.")))+
			docxItem("2", "0", "Close the case.")))
}

// A policy that continues an earlier volume. Its chapters start at 4 (ECMA-376 Part 1,
// 17.9.25), rules count through the whole policy (17.9.10 with the value 0), the
// preface has a heading style but numId 0 (17.9.18), and the annexes have a list of
// their own. A chapter removed by a tracked change does not count.
func TestDOCXNumbersOfAPolicy(t *testing.T) {
	numbering := docxListXML("0", docxLevelXML("0", "4", "decimal", "%1", ""), docxLevelXML("1", "1", "decimal", "%1.%2", ""), docxLevelXML("2", "1", "decimal", "Rule %3.", `<w:lvlRestart w:val="0"/>`)) +
		docxListXML("1", docxLevelXML("0", "1", "upperLetter", "Annex %1:", ""), docxLevelXML("1", "1", "decimal", "%1.%2", "")) +
		docxInstanceXML("1", "0", "") + docxInstanceXML("2", "1", "")
	styles := `<w:style w:type="paragraph" w:styleId="Chapter"><w:pPr><w:numPr><w:numId w:val="1"/></w:numPr></w:pPr></w:style>`
	chapter := func(text string) string { return docxStyledParagraph("Chapter", docxScriptText(text)) }
	require.Equal(t, strings.Join([]string{
		"Preface",
		"4 Access",
		"4.1 Accounts",
		"Rule 1. Each person has one account.",
		"Rule 2. Accounts are not shared.",
		"5 Records",
		"5.1 Storage",
		"Rule 3. Records stay for seven years.",
		"Annex A: Forms",
		"A.1 Request",
		"A.2 Approval",
		"Annex B: Contacts",
	}, "\n\n"), docxNumberedText(t, numbering, styles,
		`<w:p><w:pPr><w:pStyle w:val="Chapter"/><w:numPr><w:numId w:val="0"/></w:numPr></w:pPr>`+docxScriptText("Preface")+`</w:p>`+
			chapter("Access")+docxItem("1", "1", "Accounts")+docxItem("1", "2", "Each person has one account.")+docxItem("1", "2", "Accounts are not shared.")+
			`<w:p><w:pPr><w:pStyle w:val="Chapter"/><w:rPr><w:del w:id="1" w:author="a"/></w:rPr></w:pPr><w:del w:id="2" w:author="a"><w:r><w:delText>Visitors</w:delText></w:r></w:del></w:p>`+
			chapter("Records")+docxItem("1", "1", "Storage")+docxItem("1", "2", "Records stay for seven years.")+
			docxItem("2", "0", "Forms")+docxItem("2", "1", "Request")+docxItem("2", "1", "Approval")+docxItem("2", "0", "Contacts")))
}

func TestDOCXNumberingThatCannotBeReadIsIgnored(t *testing.T) {
	numbering := docxClauses("0") + docxInstanceXML("1", "0", "")
	body := docxItem("1", "0", "Scope of the agreement")
	link := func(target string) string {
		return docxtest.Relationship(testDOCXOfficeNS, "numbering", "n"+target, target)
	}
	for _, tc := range []struct{ name, part, relationships, want string }{
		{"readable", docxtest.Story(docxWordNamespace, "numbering", numbering), link("lists.xml"), "1. Scope of the agreement"},
		{"no relationship", docxtest.Story(docxWordNamespace, "numbering", numbering), "", "Scope of the agreement"},
		{"missing part", "", link("missing.xml"), "Scope of the agreement"},
		{"two parts", docxtest.Story(docxWordNamespace, "numbering", numbering), link("lists.xml") + link("other.xml"), "Scope of the agreement"},
		{"target outside the package", docxtest.Story(docxWordNamespace, "numbering", numbering), link("../../lists.xml"), "Scope of the agreement"},
		{"incomplete XML", `<w:numbering xmlns:w="` + docxWordNamespace + `">` + numbering, link("lists.xml"), "Scope of the agreement"},
		{"other root", docxtest.Story(docxWordNamespace, "styles", numbering), link("lists.xml"), "Scope of the agreement"},
		{"empty part", "", link("lists.xml"), "Scope of the agreement"},
		{"no lists", docxtest.Story(docxWordNamespace, "numbering", docxInstanceXML("1", "0", "")), link("lists.xml"), "Scope of the agreement"},
		{"no instances", docxtest.Story(docxWordNamespace, "numbering", docxClauses("0")), link("lists.xml"), "Scope of the agreement"},
		{"instance without a list", docxtest.Story(docxWordNamespace, "numbering", docxClauses("0")+`<w:num w:numId="1"/>`), link("lists.xml"), "Scope of the agreement"},
		{"identifiers that are not numbers", docxtest.Story(docxWordNamespace, "numbering", docxClauses("x")+docxInstanceXML("y", "x", "")+docxInstanceXML("1", "x", "")), link("lists.xml"), "Scope of the agreement"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parts := docxNumberedPackage(docxWordNamespace, testDOCXOfficeNS, "", "", body)
			parts["docs/lists.xml"] = tc.part
			parts["docs/_rels/main.xml.rels"] = docxtest.Relationships(tc.relationships)
			got, err := extractStoryFixture(t, "body", parts)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
	t.Run("older package", func(t *testing.T) {
		got, err := extractStoryFixture(t, "body", map[string]string{
			"word/document.xml":  docxtest.Document(docxWordNamespace, testDOCXOfficeNS, body),
			"word/numbering.xml": docxtest.Story(docxWordNamespace, "numbering", numbering),
		})
		require.NoError(t, err)
		require.Equal(t, "1. Scope of the agreement", got)
	})
}

// The numbering part counts toward the XML limit, but it never takes the room that
// the stories need.
func TestDOCXNumberingLeavesRoomForTheStories(t *testing.T) {
	parts := docxNumberedPackage(docxWordNamespace, testDOCXOfficeNS, docxClauses("0")+docxInstanceXML("1", "0", ""), "",
		docxItem("1", "0", "Scope of the agreement")+`<w:p><w:r><w:footnoteReference w:id="1"/></w:r></w:p><w:sectPr><w:headerReference r:id="h"/></w:sectPr>`)
	parts["docs/_rels/main.xml.rels"] = docxtest.Relationships(
		docxtest.Relationship(testDOCXOfficeNS, "numbering", "n", "lists.xml"),
		docxtest.Relationship(testDOCXOfficeNS, "footnotes", "f", "notes.xml"),
		docxtest.Relationship(testDOCXOfficeNS, "header", "h", "header.xml"))
	delete(parts, "docs/look.xml")
	parts["docs/notes.xml"] = docxtest.Story(docxWordNamespace, "footnotes", `<w:footnote w:id="1">`+docxtest.Paragraph("Note")+`</w:footnote>`)
	parts["docs/header.xml"] = docxtest.Story(docxWordNamespace, "hdr", docxtest.Paragraph("Header"))
	size := uint64(0)
	for _, part := range parts {
		size += uint64(len(part))
	}
	const rest = "Scope of the agreement\n\nNote\n\n[DOCX header]\nHeader"
	for missing, want := range map[uint64]string{0: "1. " + rest, 1: rest} {
		ctx := withDOCXDetectionWork(t.Context(), maxDOCXXMLWorkBytes-size+missing)
		got, err := NewDOCX(storyProfile(t, "body,footnotes,headers")).Extract(ctx, bytes.NewReader(docxPartsBytes(t, parts)))
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
}

// Numbers are not text of the document, so they do not make an empty form readable.
func TestDOCXNumbersAreNotReadableText(t *testing.T) {
	rows := strings.Repeat(docxRowXML(docxCellXML(docxItem("1", "0", ""))), 12)
	for text, want := range map[string]error{"nine char": ErrNoText, "ten chars.": nil} {
		_, err := extractStoryFixture(t, "body", docxNumberedPackage(docxWordNamespace, testDOCXOfficeNS, docxClauses("0")+docxInstanceXML("1", "0", ""), "",
			docxTableXML(rows)+docxItem("1", "0", text)))
		require.ErrorIs(t, err, want)
	}
}

// Numbers never make a text too long that fits without them.
func TestDOCXNumbersLeaveRoomForTheText(t *testing.T) {
	numbering := docxClauses("0") + docxInstanceXML("1", "0", "")
	for _, tc := range []struct {
		name  string
		bytes int
		want  error
	}{
		{"text with its number", domain.MaxContentBytes - len("1. "), nil},
		{"text without its number", domain.MaxContentBytes, nil},
		{"text that is too long", domain.MaxContentBytes + 1, ErrContentTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := strings.Repeat("a", tc.bytes)
			got, err := extractStoryFixture(t, "body", docxNumberedPackage(docxWordNamespace, testDOCXOfficeNS, numbering, "", docxItem("1", "0", text)))
			require.ErrorIs(t, err, tc.want)
			if tc.want == nil {
				require.Len(t, got, domain.MaxContentBytes)
				require.True(t, strings.HasSuffix(got, text))
			}
		})
	}
}

// A document that is read without its numbers has the text that it has without lists.
func TestDOCXTextWithoutRoomForNumbersIsUnchanged(t *testing.T) {
	row := docxRowXML(docxCellXML(docxItem("1", "0", "")), docxCellXML(docxItem("1", "0", "")+docxtest.Paragraph("Bolt")), docxTextCellXML("5"))
	body := strings.Repeat(docxTableXML(row, row)+docxItem("1", "1", "Tighten."), 50) + docxItem("1", "0", "Anchor")
	parts := docxNumberedPackage(docxWordNamespace, testDOCXOfficeNS, docxClauses("0")+docxInstanceXML("1", "0", ""), "", "")
	parts["docs/_rels/main.xml.rels"] = docxtest.Relationships(docxtest.Relationship(testDOCXOfficeNS, "header", "h", "header.xml"), docxtest.Relationship(testDOCXOfficeNS, "numbering", "n", "lists.xml"))
	parts["docs/header.xml"] = docxtest.Story(docxWordNamespace, "hdr", docxItem("1", "0", "Manual"))
	extract := func(filler int, relationships string) string {
		t.Helper()
		parts["docs/main.xml"] = docxtest.Document(docxWordNamespace, testDOCXOfficeNS, body+docxtest.Paragraph(strings.Repeat("a", filler))+`<w:sectPr><w:headerReference r:id="h"/></w:sectPr>`)
		parts["docs/_rels/main.xml.rels"] = relationships
		got, err := extractStoryFixture(t, "body,headers", parts)
		require.NoError(t, err)
		return got
	}
	numbered := parts["docs/_rels/main.xml.rels"]
	plain := docxtest.Relationships(docxtest.Relationship(testDOCXOfficeNS, "header", "h", "header.xml"))
	rest := len(extract(1, plain)) - 1
	for _, free := range []int{0, 1, 300} {
		want := extract(domain.MaxContentBytes-rest-free, plain)
		require.Len(t, want, domain.MaxContentBytes-free)
		require.Equal(t, want, extract(domain.MaxContentBytes-rest-free, numbered))
	}
	require.Contains(t, extract(1, numbered), "\n\n[DOCX header]\n1. Manual")
}

// A level text that can never fit is not kept, so no paragraph reads it.
func TestDOCXNumberTextsThatAreTooLongAreNotKept(t *testing.T) {
	var level docxLevel
	level.setText(strings.Repeat("é", 29) + "%1.%2")
	require.NotEmpty(t, level.text)
	level.setText(strings.Repeat("é", 31) + "%1.%2")
	require.Empty(t, level.text)
	require.True(t, level.invalid)
}
