package extractor

import (
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil/docxtest"
	"github.com/Victoroide/quarry-rag/internal/wordprocessingml"
	"github.com/stretchr/testify/require"
)

// docxScriptLead keeps short results above the readable-text threshold.
const docxScriptLead = "Lead paragraph."

func docxScriptText(text string) string {
	return `<w:r><w:t xml:space="preserve">` + text + `</w:t></w:r>`
}

// docxScriptRun is a run with the given vertical alignment between other
// properties, as Word writes them.
func docxScriptRun(align, text string) string {
	return `<w:r><w:rPr><w:b/><w:vertAlign w:val="` + align + `"/><w:sz w:val="16"/></w:rPr><w:t xml:space="preserve">` + text + `</w:t></w:r>`
}

func docxSup(text string) string { return docxScriptRun("superscript", text) }

func docxSub(text string) string { return docxScriptRun("subscript", text) }

func docxScriptParagraph(runs ...string) string { return `<w:p>` + strings.Join(runs, "") + `</w:p>` }

// docxScriptJoined is a paragraph whose mark is deleted, so the next paragraph
// continues its text.
func docxScriptJoined(runs ...string) string {
	return `<w:p><w:pPr><w:rPr><w:del w:id="9" w:author="a"/></w:rPr></w:pPr>` + strings.Join(runs, "") + `</w:p>`
}

type docxScriptRow struct{ name, body, want string }

// checkDOCXScriptRows extracts each body after a lead paragraph in the
// transitional and strict namespaces.
func checkDOCXScriptRows(t *testing.T, rows []docxScriptRow) {
	t.Helper()
	for _, ns := range []struct{ name, word, office, math string }{
		{"transitional", docxWordNamespace, testDOCXOfficeNS, wordprocessingml.Math},
		{"strict", docxStrictNamespace, testDOCXStrictNS, wordprocessingml.StrictMath},
	} {
		for _, row := range rows {
			t.Run(ns.name+"/"+row.name, func(t *testing.T) {
				body := docxScriptParagraph(docxScriptText(docxScriptLead)) + row.body
				got, err := extractStoryFixture(t, "body", map[string]string{
					"word/document.xml": docxWithMath(ns.math, docxtest.Document(ns.word, ns.office, body)),
				})
				require.NoError(t, err)
				require.Equal(t, docxScriptLead+"\n\n"+row.want, got)
			})
		}
	}
}

func TestDOCXScriptDigitsStayApart(t *testing.T) {
	r, sup, sub, p := docxScriptText, docxSup, docxSub, docxScriptParagraph
	checkDOCXScriptRows(t, []docxScriptRow{
		{"exponent", p(r("Area 10"), sup("2"), r(" m.")), "Area 10^2 m."},
		{"note mark after a year", p(r("founded in 1998"), sup("1"), r(" in Lyon.")), "founded in 1998^1 in Lyon."},
		{"note mark after a decimal", p(r("grew 12.5"), sup("3"), r(" percent.")), "grew 12.5^3 percent."},
		{"negative exponent", p(r("1.6 × 10"), sup("-19"), r(" C.")), "1.6 × 10^-19 C."},
		{"note mark after a period", p(r("Revenue grew by 30."), sup("1"), r(" Costs fell.")), "Revenue grew by 30.^1 Costs fell."},
		{"after a bracket and a percent sign", p(r("(10)"), sup("2"), r(" and 30%"), sup("1")), "(10)^2 and 30%^1"},
		{"note mark first in the paragraph", p(sup("1"), r("2019 annual report.")), "1 2019 annual report."},
		{"number after a script", p(r("x"), sup("2"), r("3 apples")), "x^2 3 apples"},
		{"subscript after a digit", p(r("Base 1010"), sub("2"), r(" is ten.")), "Base 1010_2 is ten."},
		{"subscript after a superscript", p(r("x"), sup("2"), sub("1")), "x^2_1"},
		{"ions", p(r("Ca"), sup("2+"), r(" and Na"), sup("+")), "Ca^2+ and Na^+"},
		{"note mark after a word", p(r("Revenue"), sup("1"), r(" grew.")), "Revenue^1 grew."},
		{"unit", p(r("5 m"), sup("2"), r(" of floor.")), "5 m^2 of floor."},
		{"minus and plus-minus signs", p(r("Charge 10"), sup("−3"), r(" and 5"), sup("±1")), "Charge 10^−3 and 5^±1"},
	})
}

func TestDOCXScriptsKeepWrittenForms(t *testing.T) {
	r, sup, sub, p := docxScriptText, docxSup, docxSub, docxScriptParagraph
	checkDOCXScriptRows(t, []docxScriptRow{
		{"ordinal", p(r("December 1"), sup("st"), r(", 2019.")), "December 1st, 2019."},
		{"french ordinal", p(r("Le 2"), sup("e"), r(" étage.")), "Le 2e étage."},
		{"water", p(r("Water is H"), sub("2"), r("O.")), "Water is H2O."},
		{"glucose", p(r("C"), sub("6"), r("H"), sub("12"), r("O"), sub("6")), "C6H12O6"},
		{"group subscript", p(r("(CH"), sub("3"), r(")"), sub("2")), "(CH3)2"},
		{"indexes", p(r("x"), sub("1"), r(" and log"), sub("2"), r(" 8")), "x1 and log2 8"},
		{"letter note mark", p(r("Total"), sup("a"), r(" 42.")), "Totala 42."},
		{"symbol", p(r("Quarry"), sup("®"), r(" 2")), "Quarry® 2"},
		{"script that starts with a space", p(r("Area 10"), sup(" 2")), "Area 10 2"},
		{"script after a tab", p(r("Note"), `<w:r><w:tab/></w:r>`, sup("1"), r("2 apples")), "Note\t1 2 apples"},
	})
}

func TestDOCXScriptRunsContinue(t *testing.T) {
	r, sup, p, joined := docxScriptText, docxSup, docxScriptParagraph, docxScriptJoined
	const proofing = `<w:proofErr w:type="spellStart"/>`
	deleted := `<w:del w:id="1" w:author="a"><w:r><w:rPr><w:vertAlign w:val="superscript"/></w:rPr><w:delText>9</w:delText></w:r></w:del>`
	checkDOCXScriptRows(t, []docxScriptRow{
		{"runs split by a proofing mark", p(r("Area 10"), sup("1"), proofing, sup("2"), r(" m.")), "Area 10^12 m."},
		{"inserted run", p(r("Area 10"), sup("1"), `<w:ins w:id="1" w:author="a">`+sup("2")+`</w:ins>`, r(" m.")), "Area 10^12 m."},
		{"deleted run between", p(r("Area 10"), sup("1"), deleted, sup("2")), "Area 10^12"},
		{"baseline space between", p(r("x"), sup("1"), r(" "), sup("2")), "x^1 2"},
		{"hyperlink", p(r("see 10"), `<w:hyperlink r:id="x">`+sup("2")+`</w:hyperlink>`), "see 10^2"},
		{"deleted paragraph mark inside a script", joined(r("Take 10"), sup("1")) + p(sup("2"), r(" more.")), "Take 10^12 more."},
		{"deleted paragraph mark at the end of a script", joined(sup("1")) + p(r("2019 report.")), "1 2019 report."},
		{"several runs after a deleted paragraph mark", joined(r("Take 10"), sup("1")) + p(sup("2"), proofing, sup("3"), r("5 more.")), "Take 10^123 5 more."},
	})
}

func TestDOCXScriptAlignmentSources(t *testing.T) {
	r, p := docxScriptText, docxScriptParagraph
	run := func(properties, text string) string {
		return `<w:r><w:rPr>` + properties + `</w:rPr><w:t>` + text + `</w:t></w:r>`
	}
	// oldFormat records the alignment a run had before a tracked format change.
	oldFormat := func(align string) string {
		return `<w:rPrChange w:id="1" w:author="a"><w:rPr><w:vertAlign w:val="` + align + `"/></w:rPr></w:rPrChange>`
	}
	checkDOCXScriptRows(t, []docxScriptRow{
		{"old superscript only", p(r("Area 10"), run(oldFormat("superscript"), "2")), "Area 102"},
		{"old baseline", p(r("Area 10"), run(`<w:vertAlign w:val="superscript"/>`+oldFormat("baseline"), "2")), "Area 10^2"},
		{"character style", p(r("in 1998"), run(`<w:rStyle w:val="FootnoteReference"/>`, "1")), "in 19981"},
		{"paragraph mark", `<w:p><w:pPr><w:rPr><w:vertAlign w:val="superscript"/></w:rPr></w:pPr>` + r("Area 10") + r("2") + `</w:p>`, "Area 102"},
		{"explicit baseline", p(r("Area 10"), docxScriptRun("baseline", "2")), "Area 102"},
		{"unknown value", p(r("Area 10"), docxScriptRun("Superscript", "2")), "Area 102"},
		{"foreign element", p(r("Area 10"), run(`<x:vertAlign xmlns:x="urn:fixture:other" x:val="superscript"/>`, "2")), "Area 102"},
		{"foreign element with a word attribute", p(r("Area 10"), run(`<x:vertAlign xmlns:x="urn:fixture:other" w:val="superscript"/>`, "2")), "Area 102"},
		{"unqualified value", p(r("Area 10"), run(`<w:vertAlign val="superscript"/>`, "2")), "Area 102"},
		{"math run with word formatting", p(r("x"), `<m:oMath><m:r><w:rPr><w:vertAlign w:val="superscript"/></w:rPr><m:t>2</m:t></m:r></m:oMath>`), "x2"},
	})
}

func TestDOCXScriptsBesideEquationsAndCells(t *testing.T) {
	r, sup, p := docxScriptText, docxSup, docxScriptParagraph
	fraction := `<m:oMath>` + docxMathElement("f", docxMathElement("num", docxMathRun("1")), docxMathElement("den", docxMathRun("2"))) + `</m:oMath>`
	checkDOCXScriptRows(t, []docxScriptRow{
		{"script in an equation superscript", p(r("x"), `<m:oMath><m:sSup><m:e>`+docxMathRun("y")+`</m:e><m:sup>`+sup("2")+`</m:sup></m:sSup></m:oMath>`), "xy^2"},
		{"equation after a script", p(r("x"), sup("2"), `<m:oMath>`+docxMathRun("3")+`</m:oMath>`), "x^2 3"},
		{"fraction after a script", p(r("y"), sup("1"), fraction), "y^1 1/2"},
		{"next cell", docxTableXML(docxRowXML(docxCellXML(p(r("10"), sup("2"))), docxCellXML(p(r("3"))))), "10^2\t3"},
		{"non-breaking hyphen", p(r("1.6 × 10"), `<w:r><w:rPr><w:vertAlign w:val="superscript"/></w:rPr><w:noBreakHyphen/><w:t>19</w:t></w:r>`), "1.6 × 10^-19"},
	})
}

func TestDOCXScriptMarkSharesTextLimit(t *testing.T) {
	for _, ns := range []struct{ name, word, office string }{
		{"transitional", docxWordNamespace, testDOCXOfficeNS},
		{"strict", docxStrictNamespace, testDOCXStrictNS},
	} {
		t.Run(ns.name, func(t *testing.T) {
			extract := func(size int) (string, error) {
				body := docxScriptParagraph(docxScriptText(strings.Repeat("x", size)+"1"), docxSup("2"))
				return extractStoryFixture(t, "body", map[string]string{
					"word/document.xml": docxtest.Document(ns.word, ns.office, body),
				})
			}
			size := domain.MaxContentBytes - len("1^2")
			got, err := extract(size)
			require.NoError(t, err)
			require.Len(t, got, domain.MaxContentBytes)
			require.True(t, strings.HasSuffix(got, "x1^2"))
			got, err = extract(size + 1)
			require.ErrorIs(t, err, ErrContentTooLarge)
			require.Empty(t, got)
		})
	}
}
