package extractor

import (
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil/docxtest"
	"github.com/Victoroide/quarry-rag/internal/wordprocessingml"
	"github.com/stretchr/testify/require"
)

const (
	docxEquationXML  = `<m:r><m:t>E=m</m:t></m:r><m:sSup><m:e><m:r><m:t>c</m:t></m:r></m:e><m:sup><m:r><m:t>2</m:t></m:r></m:sup></m:sSup>`
	docxEquationBody = `<w:p><w:r><w:t xml:space="preserve">The rest energy is </w:t></w:r><m:oMath>` + docxEquationXML +
		`</m:oMath><w:r><w:t xml:space="preserve"> for a body at rest.</w:t></w:r></w:p>` +
		`<w:p><w:r><w:t>Name</w:t><w:ptab w:relativeTo="margin" w:alignment="right" w:leader="none"/><w:t>Value</w:t></w:r></w:p>`
	docxQuadraticXML = `<m:r><m:t>x=</m:t></m:r><m:f><m:num><m:r><m:t>-b±</m:t></m:r><m:rad><m:radPr><m:degHide m:val="1"/></m:radPr><m:deg/><m:e>` +
		`<m:sSup><m:e><m:r><m:t>b</m:t></m:r></m:e><m:sup><m:r><m:t>2</m:t></m:r></m:sup></m:sSup><m:r><m:t>-4ac</m:t></m:r></m:e></m:rad></m:num>` +
		`<m:den><m:r><m:t>2a</m:t></m:r></m:den></m:f>`
	docxBinomialXML = `<m:sSup><m:e><m:d><m:e><m:r><m:t>x+a</m:t></m:r></m:e></m:d></m:e><m:sup><m:r><m:t>n</m:t></m:r></m:sup></m:sSup><m:r><m:t>=</m:t></m:r>` +
		`<m:nary><m:naryPr><m:chr m:val="∑"/></m:naryPr><m:sub><m:r><m:t>k=0</m:t></m:r></m:sub><m:sup><m:r><m:t>n</m:t></m:r></m:sup><m:e>` +
		`<m:d><m:e><m:f><m:fPr><m:type m:val="noBar"/></m:fPr><m:num><m:r><m:t>n</m:t></m:r></m:num><m:den><m:r><m:t>k</m:t></m:r></m:den></m:f></m:e></m:d>` +
		`<m:sSup><m:e><m:r><m:t>x</m:t></m:r></m:e><m:sup><m:r><m:t>k</m:t></m:r></m:sup></m:sSup>` +
		`<m:sSup><m:e><m:r><m:t>a</m:t></m:r></m:e><m:sup><m:r><m:t>n-k</m:t></m:r></m:sup></m:sSup></m:e></m:nary>`
)

func docxMathRun(text string) string { return `<m:r><m:t>` + text + `</m:t></m:r>` }

// docxWithMath binds the math prefix on the root element of a part.
func docxWithMath(namespace, part string) string {
	return strings.Replace(part, " ", ` xmlns:m="`+namespace+`" `, 1)
}

func extractDOCXMathBody(t *testing.T, body string) (string, error) {
	t.Helper()
	return extractStoryFixture(t, "body", map[string]string{
		"word/document.xml": docxWithMath(wordprocessingml.Math, docxtest.Document(docxWordNamespace, testDOCXOfficeNS, body)),
	})
}

func TestDOCXEquationTextIsExtracted(t *testing.T) {
	for _, ns := range []struct{ name, word, office, math string }{
		{"transitional", docxWordNamespace, testDOCXOfficeNS, wordprocessingml.Math},
		{"strict", docxStrictNamespace, testDOCXStrictNS, wordprocessingml.StrictMath},
	} {
		t.Run(ns.name, func(t *testing.T) {
			parts := map[string]string{
				"word/document.xml": docxWithMath(ns.math, docxtest.Document(ns.word, ns.office,
					docxEquationBody+`<w:p><w:r><w:commentReference w:id="7"/></w:r></w:p>`)),
				"word/_rels/document.xml.rels": docxtest.Relationships(docxtest.Relationship(ns.office, "comments", "c", "comments.xml")),
				"word/comments.xml": docxWithMath(ns.math, docxtest.Story(ns.word, "comments",
					`<w:comment w:id="7"><w:p><w:r><w:t xml:space="preserve">Check </w:t></w:r><m:oMath>`+docxEquationXML+`</m:oMath></w:p></w:comment>`)),
			}
			got, err := extractStoryFixture(t, "body", parts)
			require.NoError(t, err)
			require.Equal(t, "The rest energy is E=mc^2 for a body at rest.\n\nName\tValue", got)
			got, err = extractStoryFixture(t, "comments", parts)
			require.NoError(t, err)
			require.Equal(t, "[DOCX comment]\nCheck E=mc^2", got)
		})
	}
}

func TestDOCXEquationStructureSeparators(t *testing.T) {
	r := docxMathRun
	element := func(name string, parts ...string) string {
		return `<m:` + name + `>` + strings.Join(parts, "") + `</m:` + name + `>`
	}
	fraction := func(properties, numerator, denominator string) string {
		return element("f", properties, element("num", r(numerator)), element("den", r(denominator)))
	}
	fractionType := func(value string) string { return `<m:fPr><m:type m:val="` + value + `"/></m:fPr>` }
	integral := func(properties string) string {
		return element("nary", properties, element("sub", r("0")), element("sup", r("1")), element("e", r("f dx")))
	}
	function := func(name string) string { return element("func", element("fName", r(name)), element("e", r("θ"))) }
	two := element("e", r("a")) + element("e", r("b"))
	for _, tt := range []struct{ name, math, want string }{
		{"fraction", fraction("", "1", "2"), "1/2"},
		{"fraction without a bar", fraction(fractionType("noBar"), "n", "k"), "n k"},
		{"linear fraction", fraction(fractionType("lin"), "a", "b"), "a/b"},
		{"skewed fraction", fraction(fractionType("skw"), "a", "b"), "a/b"},
		{"fraction type in the wrong case", fraction(fractionType("nobar"), "a", "b"), "a/b"},
		{"superscript", element("sSup", element("e", r("c")), element("sup", r("2"))), "c^2"},
		{"subscript", element("sSub", element("e", r("H")), element("sub", r("2"))) + r("O"), "H_2O"},
		{"subscript and superscript", element("sSubSup", element("e", r("x")), element("sub", r("i")), element("sup", r("2"))), "x_i^2"},
		{"leading scripts", element("sPre", element("sub", r("6")), element("sup", r("14")), element("e", r("C"))), "_6^14C"},
		{"radical with degree", element("rad", element("deg", r("3")), element("e", r("x+1"))), "√_3 (x+1)"},
		{"radical with hidden degree", element("rad", `<m:radPr><m:degHide m:val="1"/></m:radPr><m:deg/>`, element("e", r("2"))), "√2"},
		{"matrix", element("m", element("mr", element("e", r("1")), element("e", r("2"))), element("mr", element("e", r("3")), element("e", r("4")))), "1 2; 3 4"},
		{"equation array", element("eqArr", element("e", r("x=1")), element("e", r("y=2"))), "x=1; y=2"},
		{"default delimiters", element("d", element("e", r("a+b"))), "(a+b)"},
		{"default delimiter separator", element("d", two), "(a|b)"},
		{"first rune of delimiter values", element("d", `<m:dPr><m:begChr m:val="[["/><m:sepChr m:val=","/><m:endChr m:val="]"/></m:dPr>`, element("e", r("0")), element("e", r("1"))), "[0,1]"},
		{"delimiters without values", element("d", `<m:dPr><m:begChr/><m:endChr m:val=""/></m:dPr>`, element("e", r("a+b"))), "a+b"},
		{"newline, space and tab delimiters", element("d", `<m:dPr><m:begChr m:val="&#10;"/><m:sepChr m:val=" "/><m:endChr m:val="&#9;"/></m:dPr>`, two), "ab"},
		{"replacement character delimiter", element("d", `<m:dPr><m:begChr m:val="&#xFFFD;"/></m:dPr>`, element("e", r("a"))), "a)"},
		{"nested delimiters", element("d", element("e", element("d", `<m:dPr><m:begChr m:val="["/><m:endChr m:val="]"/></m:dPr>`, element("e", r("a"))), r("+b"))), "([a]+b)"},
		{"default operator", integral(""), "∫_0^1 f dx"},
		{"operator character", element("nary", `<m:naryPr><m:chr m:val="∑"/></m:naryPr>`, element("sub", r("k=0")), element("sup", r("n")), element("e", r("x"))), "∑_(k=0)^n x"},
		{"operator without a value", integral(`<m:naryPr><m:chr/></m:naryPr>`), "_0^1 f dx"},
		{"function after a digit", r("2") + function("sin"), "2 sin θ"},
		{"function after an operator", r("+") + function("cos"), "+cos θ"},
		{"lower limit", element("limLow", element("e", r("lim")), element("lim", r("n→∞"))), "lim n→∞"},
		{"accent", element("acc", "<m:accPr><m:chr m:val=\"\u0302\"/></m:accPr>", element("e", r("x"))), "x"},
		{"quadratic formula", docxQuadraticXML, "x=(-b±√(b^2-4ac))/(2a)"},
		{"binomial theorem", docxBinomialXML, "(x+a)^n=∑_(k=0)^n (n k)x^k a^(n-k)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const prefix = "Formula text: "
			got, err := extractDOCXMathBody(t, `<w:p><w:r><w:t xml:space="preserve">`+prefix+`</w:t></w:r><m:oMath>`+tt.math+`</m:oMath></w:p>`)
			require.NoError(t, err)
			require.Equal(t, prefix+tt.want, got)
		})
	}
}

func TestDOCXEquationKeepsDigitsOfNeighborsApart(t *testing.T) {
	r, element := docxMathRun, docxMathElement
	fraction := func(numerator, denominator string) string {
		return element("f", element("num", numerator), element("den", denominator))
	}
	script := func(name, base, scriptName, script string) string {
		return element(name, element("e", base), element(scriptName, script))
	}
	for _, tt := range []struct{ name, math, want string }{
		{"number before a fraction", r("1") + fraction(r("1"), r("2")), "1 1/2"},
		{"number before a root with a degree", r("2") + element("rad", element("deg", r("3")), element("e", r("5"))), "2√_3 5"},
		{"subscript before a number", script("sSub", r("log"), "sub", r("2")) + r("8"), "log_2 8"},
		{"two powers", script("sSup", r("2"), "sup", r("3")) + script("sSup", r("3"), "sup", r("2")), "2^3 3^2"},
		{"two fractions", fraction(r("1"), r("2")) + fraction(r("1"), r("3")), "1/2 1/3"},
		{"number after a fraction", fraction(r("1"), r("2")) + r("3"), "1/2 3"},
		{"number after a root", element("rad", `<m:radPr><m:degHide m:val="1"/></m:radPr><m:deg/>`, element("e", r("2"))) + r("3"), "√2 3"},
		{"base after leading scripts", element("sPre", element("sub", ""), element("sup", r("2")), element("e", r("3"))), "^2 3"},
		{"fraction without a numerator", r("1") + fraction("", r("2")), "1 2"},
		{"matrix between numbers", r("2") + element("m", element("mr", element("e", r("1")), element("e", r("3")))) + r("5"), "2 1 3 5"},
		{"letter before a fraction", r("x") + fraction(r("1"), r("2")), "x 1/2"},
		{"equation array between numbers", r("1") + element("eqArr", element("e", r("2"))) + r("3"), "1 2 3"},
		{"limit below a base after a number", r("1") + element("limLow", element("e", r("2")), element("lim", r("3"))) + r("4"), "12 3 4"},
		{"operator limits before a number", element("nary", element("sub", r("1")), element("sup", r("2")), element("e", r("3"))), "∫_1^2 3"},
		{"adjacent runs", r("1") + r("5"), "15"},
		{"runs after a script", script("sSup", r("x"), "sup", r("2")) + r("+1") + r("5"), "x^2+15"},
		{"script base after a number", r("2") + script("sSup", r("1"), "sup", r("3")), "21^3"},
		{"subscript before a letter", script("sSub", r("H"), "sub", r("2")) + r("O"), "H_2O"},
		{"fraction before a letter", fraction(r("1"), r("2")) + r("x"), "1/2 x"},
		{"fraction before an operator", fraction(r("1"), r("2")) + r("+3"), "1/2+3"},
		{"digits of another script", fraction(r("1"), r("2")) + r("٣"), "1/2 ٣"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, extractDOCXFormula(t, tt.math))
		})
	}
	t.Run("body text", func(t *testing.T) {
		extract := func(before, math string) string {
			got, err := extractDOCXMathBody(t, `<w:p><w:r><w:t xml:space="preserve">`+before+`</w:t></w:r><m:oMath>`+math+
				`</m:oMath><w:r><w:t xml:space="preserve"> tablets daily.</w:t></w:r></w:p>`)
			require.NoError(t, err)
			return got
		}
		require.Equal(t, "Take 1 1/2 tablets daily.", extract("Take ", r("1")+fraction(r("1"), r("2"))), "number inside the equation")
		require.Equal(t, "Take 1 1/2 tablets daily.", extract("Take 1", fraction(r("1"), r("2"))), "number outside the equation")
	})
	t.Run("body digits", func(t *testing.T) {
		got, err := extractDOCXMathBody(t, `<w:p><m:oMath>`+fraction(docxMathRun("1"), docxMathRun("2"))+`</m:oMath><w:r><w:t>3 tablets</w:t></w:r></w:p>`)
		require.NoError(t, err)
		require.Equal(t, "1/2 3 tablets", got)
	})
}

func TestDOCXEquationKeepsDigitsApartAcrossDeletedParagraphMarks(t *testing.T) {
	r, element := docxMathRun, docxMathElement
	const deleted = `<w:pPr><w:rPr><w:del w:id="1" w:author="a"/></w:rPr></w:pPr>`
	const moved = `<w:pPr><w:rPr><w:moveFrom w:id="2" w:author="a"/></w:rPr></w:pPr>`
	// Each paragraph here ends with a deleted mark, so the next one continues its text.
	joined := func(first string, rest ...string) string {
		return `<w:p>` + deleted + first + `</w:p>` + strings.Join(rest, "")
	}
	text := func(value string) string { return `<w:r><w:t xml:space="preserve">` + value + `</w:t></w:r>` }
	equation := func(math string) string { return `<m:oMath>` + math + `</m:oMath>` }
	paragraph := func(content string) string { return `<w:p>` + content + `</w:p>` }
	fraction := equation(element("f", element("num", r("1")), element("den", r("2"))))
	square := equation(element("sSup", element("e", r("x")), element("sup", r("2"))))
	for _, tt := range []struct{ name, body, want string }{
		{"number before a fraction", joined(text("Take 1"), paragraph(fraction+text(" tablets"))), "Take 1 1/2 tablets"},
		{"script before a number", joined(square, paragraph(text("3 apples"))), "x^2 3 apples"},
		{"two fractions", joined(fraction, paragraph(fraction)), "1/2 1/2"},
		{"equation number before a fraction", joined(equation(r("1")), paragraph(fraction)), "1 1/2"},
		{"number before a fraction without a numerator", joined(text("1"), paragraph(equation(element("f", element("num", ""), element("den", r("2")))))), "1 2"},
		{"number before a function", joined(text("2"), paragraph(equation(element("func", element("fName", r("sin")), element("e", r("x")))))), "2 sin x"},
		{"script before an empty paragraph", joined(square, joined(""), paragraph(text("3 apples"))), "x^2 3 apples"},
		{"script before a short joined paragraph", joined(square, joined(text("3")), paragraph(text("4"))), "x^2 34"},
		{"script before a moved paragraph mark", `<w:p>` + moved + square + `</w:p>` + paragraph(text("3 apples")), "x^2 3 apples"},
		{"adjacent numbers", joined(text("1"), paragraph(text("5"))), "15"},
		{"script before a letter", joined(square, paragraph(text("y"))), "x^2 y"},
		{"script and plain runs", joined(square, paragraph(text("+1")+text("5"))), "x^2+15"},
		{"later cell", docxTableXML(docxRowXML(docxCellXML(joined(text("1"))), docxCellXML(paragraph(fraction)))), "1\t1/2"},
		{"text box between the paragraphs", joined(text("1"), `<w:p><w:r><w:drawing><w:txbxContent>`+docxtest.Paragraph("Box")+`</w:txbxContent></w:drawing></w:r>`+fraction+`</w:p>`), "1\n\nBox\n\n1/2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// The heading paragraph keeps short results above the readable-text threshold.
			got, err := extractDOCXMathBody(t, docxtest.Paragraph("Dose notes")+tt.body)
			require.NoError(t, err)
			require.Equal(t, "Dose notes\n\n"+tt.want, got)
		})
	}
}

func TestDOCXEquationDigitSpaceAcrossDeletedParagraphMarkSharesTextLimit(t *testing.T) {
	const deleted = `<w:pPr><w:rPr><w:del w:id="1" w:author="a"/></w:rPr></w:pPr>`
	fraction := `<m:oMath>` + docxMathElement("f", docxMathElement("num", docxMathRun("1")), docxMathElement("den", docxMathRun("2"))) + `</m:oMath>`
	box := `<w:r><w:drawing><w:txbxContent>` + docxtest.Paragraph("Box") + `</w:txbxContent></w:drawing></w:r>`
	for _, tt := range []struct {
		name string
		// fixed is the length of the text around the filler.
		fixed int
		body  func(filler string) string
	}{
		{"joined paragraphs", len("1 1/2"), func(filler string) string {
			return `<w:p>` + deleted + `<w:r><w:t>` + filler + `1</w:t></w:r></w:p><w:p>` + fraction + `</w:p>`
		}},
		// The text box writes the joined text as its own paragraph, so no space is added or counted.
		{"text box between joined paragraphs", len("1") + len("\n\nBox\n\n1/2") + len("\n\n"), func(filler string) string {
			return docxtest.Paragraph(filler) + `<w:p>` + deleted + `<w:r><w:t>1</w:t></w:r></w:p><w:p>` + box + fraction + `</w:p>`
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			extract := func(size int) (string, error) {
				return extractDOCXMathBody(t, tt.body(strings.Repeat("3", size)))
			}
			size := domain.MaxContentBytes - tt.fixed
			got, err := extract(size)
			require.NoError(t, err)
			require.Len(t, got, domain.MaxContentBytes)
			got, err = extract(size + 1)
			require.ErrorIs(t, err, ErrContentTooLarge)
			require.Empty(t, got)
		})
	}
}

func TestDOCXEquationOnlyDocumentHasText(t *testing.T) {
	square := func(base string) string {
		return `<m:sSup><m:e>` + docxMathRun(base) + `</m:e><m:sup>` + docxMathRun("2") + `</m:sup></m:sSup>`
	}
	got, err := extractDOCXMathBody(t, `<w:p><m:oMathPara><m:oMath>`+docxMathRun("A=π")+square("r")+`</m:oMath><m:oMath>`+
		square("a")+docxMathRun("+")+square("b")+docxMathRun("=")+square("c")+`</m:oMath></m:oMathPara></w:p>`)
	require.NoError(t, err)
	require.Equal(t, "A=πr^2\na^2+b^2=c^2", got)
}

func TestDOCXEquationsFollowRevisionAndStoryRules(t *testing.T) {
	r := docxMathRun
	for _, tt := range []struct{ name, body, want string }{
		{"revisions and stray math", `<w:p><w:r><w:t xml:space="preserve">Revised: </w:t></w:r><m:oMath><w:del w:id="1" w:author="a">` + r("gone") +
			`</w:del><w:moveFrom w:id="2" w:author="a">` + r("moved") + `</w:moveFrom><w:ins w:id="3" w:author="a">` + r("kept") +
			`</w:ins><m:e><m:t>stray</m:t></m:e><m:r><m:rPr><m:sty m:val="p"/></m:rPr><m:t>run</m:t></m:r></m:oMath></w:p><m:oMath>` + r("outside") + `</m:oMath>`,
			"Revised: keptrun"},
		{"deleted delimiter", `<w:p><w:r><w:t xml:space="preserve">Formula text: </w:t></w:r><m:oMath><w:del w:id="9" w:author="a"><m:d><m:e>` +
			r("gone") + `</m:e></m:d></w:del>` + r("kept") + `</m:oMath></w:p>`, "Formula text: kept"},
		{"equations in table cells", docxTableXML(docxRowXML(
			docxCellXML(`<w:p><m:oMath>`+docxEquationXML+`</m:oMath></w:p>`), docxCellXML(`<w:p><m:oMath>`+docxQuadraticXML+`</m:oMath></w:p>`))),
			"E=mc^2\tx=(-b±√(b^2-4ac))/(2a)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := extractDOCXMathBody(t, tt.body)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

// docxMathElement wraps markup in a math element.
func docxMathElement(name string, parts ...string) string {
	return `<m:` + name + `>` + strings.Join(parts, "") + `</m:` + name + `>`
}

func extractDOCXFormula(t *testing.T, math string) string {
	t.Helper()
	const prefix = "Formula text:"
	got, err := extractDOCXMathBody(t, `<w:p><w:r><w:t>`+prefix+`</w:t></w:r><m:oMath>`+math+`</m:oMath></w:p>`)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(got, prefix), got)
	return strings.TrimPrefix(got, prefix)
}

func TestDOCXEquationOperandsWithoutTextHaveNoSeparator(t *testing.T) {
	r, element := docxMathRun, docxMathElement
	operand := func(name, text string) string {
		if text == "" {
			return `<m:` + name + `/>`
		}
		return element(name, r(text))
	}
	hidden := `<m:naryPr><m:subHide m:val="1"/><m:supHide m:val="1"/></m:naryPr>`
	for _, tt := range []struct{ name, math, want string }{
		{"operator with hidden limits", element("nary", hidden, operand("sub", ""), operand("sup", ""), operand("e", "f dx")), "∫f dx"},
		{"operator without a lower limit", element("nary", operand("sub", ""), operand("sup", "1"), operand("e", "f dx")), "∫^1 f dx"},
		{"operator without an upper limit", element("nary", operand("sub", "D"), operand("sup", ""), operand("e", "f dx")), "∫_D f dx"},
		{"operator without an operand", element("nary", operand("sub", ""), operand("sup", ""), operand("e", "")) + r("f"), "∫f"},
		{"superscript", element("sSup", operand("e", "c"), operand("sup", "")), "c"},
		{"subscript", element("sSub", operand("e", "H"), operand("sub", "")), "H"},
		{"subscript of a pair", element("sSubSup", operand("e", "x"), operand("sub", ""), operand("sup", "2")), "x^2"},
		{"superscript of a pair", element("sSubSup", operand("e", "x"), operand("sub", "i"), operand("sup", "")), "x_i"},
		{"both scripts of a pair", element("sSubSup", operand("e", "x"), operand("sub", ""), operand("sup", "")), "x"},
		{"leading subscript", element("sPre", operand("sub", ""), operand("sup", "14"), operand("e", "C")), "^14C"},
		{"leading superscript", element("sPre", operand("sub", "6"), operand("sup", ""), operand("e", "C")), "_6C"},
		{"lower limit", element("limLow", operand("e", "max"), operand("lim", "")) + r("=1"), "max=1"},
		{"upper limit", element("limUpp", operand("e", "max"), operand("lim", "")) + r("=1"), "max=1"},
		{"radical degree", element("rad", operand("deg", ""), operand("e", "2")), "√2"},
		{"radicand", r("x") + element("rad", operand("deg", ""), operand("e", "")), "x"},
		{"denominator", element("f", operand("num", "1"), operand("den", "")), "1"},
		{"numerator", element("f", operand("num", ""), operand("den", "2")), "2"},
		{"last delimiter argument", element("d", operand("e", "a"), operand("e", "")), "(a)"},
		{"first delimiter argument", element("d", operand("e", ""), operand("e", "b")), "(b)"},
		{"empty delimiter separator", element("d", `<m:dPr><m:sepChr m:val=""/></m:dPr>`, operand("e", "a"), operand("e", "b")), "(ab)"},
		{"empty delimiters", r("f") + element("d", operand("e", "")), "f()"},
		{"matrix cells and rows", element("m", element("mr", operand("e", "1"), operand("e", "")), element("mr", operand("e", ""), operand("e", "")), element("mr", operand("e", ""), operand("e", "4"))), "1; 4"},
		{"function argument", element("func", operand("fName", "sin"), operand("e", "")) + r("=1"), "sin=1"},
		{"blank run", element("sSup", operand("e", "c"), element("sup", `<m:r><m:t xml:space="preserve"> </m:t></m:r>`)) + r("=1"), "c =1"},
		{"nested empty scripts", element("sSup", operand("e", "c"), element("sup", element("sSub", operand("e", ""), operand("sub", "")))), "c"},
		{"nested script text", element("sSup", operand("e", "c"), element("sup", element("sSub", operand("e", ""), operand("sub", "2")))), "c^(_2)"},
		{"non-breaking hyphen", element("sSup", operand("e", "c"), element("sup", `<m:r><w:noBreakHyphen/></m:r>`)), "c^-"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, extractDOCXFormula(t, tt.math))
		})
	}
}

func TestDOCXDeletedEquationStructuresWriteNothing(t *testing.T) {
	r, element := docxMathRun, docxMathElement
	gone := func(name string) string {
		return element(name, `<w:del w:id="1" w:author="a">`+r("gone")+`</w:del>`)
	}
	kept := func(name string) string { return element(name, r("kept")) }
	structures := []struct {
		name     string
		operands []string
		// want holds the text that remains when only the operand at that index stays.
		want []string
	}{
		{"f", []string{"num", "den"}, []string{"kept", "kept"}},
		{"sSup", []string{"e", "sup"}, []string{"kept", "^kept"}},
		{"sSub", []string{"e", "sub"}, []string{"kept", "_kept"}},
		{"sSubSup", []string{"e", "sub", "sup"}, []string{"kept", "_kept", "^kept"}},
		{"sPre", []string{"sub", "sup", "e"}, []string{"_kept", "^kept", "kept"}},
		{"limLow", []string{"e", "lim"}, []string{"kept", "kept"}},
		{"limUpp", []string{"e", "lim"}, []string{"kept", "kept"}},
		{"nary", []string{"sub", "sup", "e"}, []string{"∫_kept", "∫^kept", "∫kept"}},
		{"rad", []string{"deg", "e"}, []string{"√_kept", "√kept"}},
		{"d", []string{"e", "e"}, []string{"(kept)", "(kept)"}},
		{"eqArr", []string{"e", "e"}, []string{"kept", "kept"}},
		{"func", []string{"fName", "e"}, []string{"kept", "kept"}},
	}
	for _, structure := range structures {
		t.Run(structure.name, func(t *testing.T) {
			var deleted, live strings.Builder
			for _, operand := range structure.operands {
				deleted.WriteString(gone(operand))
				live.WriteString(kept(operand))
			}
			properties := func(control string) string {
				return element(structure.name+"Pr", `<m:ctrlPr>`+control+`</m:ctrlPr>`)
			}
			const mark = `<w:del w:id="2" w:author="a"><w:rPr/></w:del>`
			surround := func(markup string) string { return extractDOCXFormula(t, r("+")+markup+r("=1")) }
			require.Equal(t, "+=1", surround(element(structure.name, properties(mark), deleted.String())), "deleted structure")
			require.Equal(t, "+=1", surround(element(structure.name, properties(`<w:ins w:id="3" w:author="a">`+mark+`</w:ins>`), deleted.String())), "inserted and deleted structure")
			require.Equal(t, "+=1", surround(element(structure.name, properties(mark), live.String())), "operands of a deleted structure")
			require.Equal(t, "+=1", surround(element(structure.name, properties(`<w:ins w:id="3" w:author="a">`+mark+`</w:ins>`), live.String())), "operands of an inserted and deleted structure")
			require.Equal(t, "+=1", surround(element(structure.name, deleted.String())), "all operands deleted")
			require.Equal(t, "+=1", surround(element("d", element("e", element(structure.name, properties(mark), deleted.String())))), "enclosing delimiters")
			for i, want := range structure.want {
				var markup strings.Builder
				for j, operand := range structure.operands {
					if i == j {
						markup.WriteString(kept(operand))
					} else {
						markup.WriteString(gone(operand))
					}
				}
				require.Equal(t, "+"+want+"=1", surround(element(structure.name, properties(`<w:rPr/>`), markup.String())), "only operand %d kept", i)
			}
		})
	}
	t.Run("matrix", func(t *testing.T) {
		row := func(cells ...string) string { return element("mr", cells...) }
		require.Equal(t, "+=1", extractDOCXFormula(t, r("+")+element("m", row(gone("e"), gone("e")), row(gone("e"), gone("e")))+r("=1")))
		require.Equal(t, "+kept; kept=1", extractDOCXFormula(t, r("+")+element("m", row(gone("e"), kept("e")), row(kept("e"), gone("e")))+r("=1")))
	})
	t.Run("equation of a display block", func(t *testing.T) {
		equation := func(inside string) string { return element("oMath", inside) }
		got, err := extractDOCXMathBody(t, `<w:p><m:oMathPara>`+equation(`<w:del w:id="1" w:author="a">`+r("gone")+`</w:del>`)+
			equation(r("first=1"))+equation(`<w:del w:id="2" w:author="a">`+r("gone")+`</w:del>`)+equation(r("second=2"))+`</m:oMathPara></w:p>`)
		require.NoError(t, err)
		require.Equal(t, "first=1\nsecond=2", got)
	})
}

func TestDOCXDeletedEquationStructuresReleasePendingMarks(t *testing.T) {
	r, element := docxMathRun, docxMathElement
	// Properties that follow the operands delete the structure after its marks are pending.
	const mark = `<m:ctrlPr><w:del w:id="1" w:author="a"><w:rPr/></w:del></m:ctrlPr>`
	structures := map[string]string{
		"operator":  element("nary", element("sub", ""), element("sup", ""), element("e", ""), element("naryPr", mark)),
		"delimiter": element("d", element("e", ""), element("dPr", mark)),
	}
	for name, structure := range structures {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, "ab", extractDOCXFormula(t, r("a")+strings.Repeat(structure, 2*maxDOCXXMLDepth)+r("b")))
		})
	}
}

func TestDOCXTextBoxInEquationKeepsSeparatorsApart(t *testing.T) {
	box := `<w:r><w:drawing><w:txbxContent><w:p><w:r><w:t>Box text</w:t></w:r></w:p></w:txbxContent></w:drawing></w:r>`
	for _, tt := range []struct{ name, superscript, want string }{
		{"text after the box", box + docxMathRun("2"), "Box text\n\nFormula c^2"},
		{"only the box", box, "Box text\n\nFormula c"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := extractDOCXMathBody(t, `<w:p><w:r><w:t xml:space="preserve">Formula </w:t></w:r><m:oMath>`+
				docxMathElement("sSup", docxMathElement("e", docxMathRun("c")), docxMathElement("sup", tt.superscript))+`</m:oMath></w:p>`)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestDOCXEquationSeparatorsShareTextLimit(t *testing.T) {
	for _, tt := range []struct {
		name         string
		added        int
		before, rest string
		suffix       string
	}{
		{"fraction", 2, `<m:f><m:num>`, `</m:num><m:den>` + docxMathRun("y") + `</m:den></m:f>`, "/y"},
		{"default operator", 3, "", `<m:nary><m:e/></m:nary>`, "∫"},
		{"delimiter value", 2, "", `<m:d><m:dPr><m:begChr m:val="[[["/></m:dPr><m:e/></m:d>`, "[)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			extract := func(size int) (string, error) {
				return extractDOCXMathBody(t, `<w:p><m:oMath>`+tt.before+docxMathRun(strings.Repeat("x", size))+tt.rest+`</m:oMath></w:p>`)
			}
			size := domain.MaxContentBytes - tt.added
			got, err := extract(size)
			require.NoError(t, err)
			require.Len(t, got, domain.MaxContentBytes)
			require.True(t, strings.HasSuffix(got, "x"+tt.suffix), "text at the limit ends differently")
			got, err = extract(size + 1)
			require.ErrorIs(t, err, ErrContentTooLarge)
			require.Empty(t, got)
		})
	}
}

func TestDOCXEquationDigitSpaceSharesTextLimit(t *testing.T) {
	r, element := docxMathRun, docxMathElement
	// The space written between the digits of neighboring parts is one counted byte.
	extract := func(size int) (string, error) {
		fraction := element("f", element("num", r("1")), element("den", r(strings.Repeat("2", size))))
		return extractDOCXMathBody(t, `<w:p><m:oMath>`+fraction+r("3")+`</m:oMath></w:p>`)
	}
	const fixed = len("1/") + len(" 3")
	size := domain.MaxContentBytes - fixed
	got, err := extract(size)
	require.NoError(t, err)
	require.Len(t, got, domain.MaxContentBytes)
	require.True(t, strings.HasSuffix(got, "2 3"), "text at the limit ends differently")
	got, err = extract(size + 1)
	require.ErrorIs(t, err, ErrContentTooLarge)
	require.Empty(t, got)
}

func TestDOCXPositionalTabSeparatesText(t *testing.T) {
	const body = `<w:p><w:r><w:t>Name</w:t><w:ptab w:relativeTo="margin" w:alignment="right" w:leader="none"/><w:t>Value</w:t></w:r></w:p>`
	for _, ns := range docxNamespaceProfiles {
		t.Run(ns.name, func(t *testing.T) {
			got, err := extractStoryFixture(t, "body", map[string]string{"word/document.xml": docxtest.Document(ns.word, ns.office, body)})
			require.NoError(t, err)
			require.Equal(t, "Name\tValue", got)
		})
	}
}
