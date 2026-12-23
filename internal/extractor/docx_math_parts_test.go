package extractor

import (
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil/docxtest"
	"github.com/stretchr/testify/require"
)

// Parentheses replace what the layout of an equation holds together, and one term has
// none.
func TestDOCXEquationPartsKeepTheirMeaning(t *testing.T) {
	r, e := docxMathRun, docxMathElement
	f := func(num, den string) string { return e("f", e("num", num), e("den", den)) }
	typed := func(kind, num, den string) string {
		return e("f", `<m:fPr><m:type m:val="`+kind+`"/></m:fPr>`, e("num", num), e("den", den))
	}
	sup := func(base, script string) string { return e("sSup", e("e", base), e("sup", script)) }
	sub := func(base, script string) string { return e("sSub", e("e", base), e("sub", script)) }
	both := func(base, below, above string) string {
		return e("sSubSup", e("e", base), e("sub", below), e("sup", above))
	}
	root := func(radicand string) string { return e("rad", `<m:deg/>`, e("e", radicand)) }
	d := func(parts ...string) string { return e("d", parts...) }
	fences := func(begin, end, part string) string {
		return e("d", `<m:dPr><m:begChr m:val="`+begin+`"/><m:endChr m:val="`+end+`"/></m:dPr>`, e("e", part))
	}
	fn := func(name, argument string) string { return e("func", e("fName", name), e("e", argument)) }
	half := f(r("1"), r("2"))
	water := sub(r("H"), r("2")) + r("O")
	degree := func(properties, index, radicand string) string {
		return e("rad", e("radPr", properties), e("deg", index), e("e", radicand))
	}
	const hide = `<m:degHide`
	sum := func(properties, below, above, operand string) string {
		return e("nary", `<m:naryPr><m:chr m:val="∑"/>`+properties+`</m:naryPr>`, e("sub", below), e("sup", above), e("e", operand))
	}
	phantom := func(properties, base string) string { return e("phant", e("phantPr", properties), e("e", base)) }
	const off = `<m:show m:val="0"/>`
	cube := degree("", r("3"), r("27"))
	matrix := e("m", e("mr", e("e", r("1")), e("e", r("2"))), e("mr", e("e", r("3")), e("e", r("4"))))
	for name, tests := range map[string][][2]string{
		"fraction": {
			{f(r("1+2"), r("3")), "(1+2)/3"}, {f(r("1"), r("2")+r("a")), "1/(2a)"}, {f(half, r("3")), "(1/2)/3"}, {f(r("3"), half), "3/(1/2)"},
			{f(r("-1"), r("2")), "-1/2"}, {f(r("- 1"), r("2")), "- 1/2"}, {f(r("+"), r("--1")), "+/(--1)"},
			{typed("lin", r("a+b"), r("c")), "(a+b)/c"}, {typed("skw", r("a"), r("b+c")), "a/(b+c)"},
			{typed("noBar", r("n+1"), r("k")), "n+1 k"}, {sup(typed("noBar", r("n"), r("k")), r("2")), "(n k)^2"}, {f(typed("noBar", r("n"), r("k")), r("2")), "(n k)/2"},
			{f("", r("1+2")), "1+2"}, {f(r("1+2"), ""), "1+2"}, {r("x") + f(r("1+2"), r("3")) + r("4"), "x (1+2)/3 4"}, {f(r("1"), r("2+3")) + r("4"), "1/(2+3) 4"},
			{f(r(" 1+2 "), r("3")), " (1+2) /3"}, {root(root(r(" 1+2 ")+r(" "))+r("  ")) + r("3"), "√(√ (1+2))    3"},
		},
		"one term": {
			{f(r("3.5"), r("1,000")), "3.5/1,000"}, {f(r("1")+r("5"), r("2")), "15/2"}, {f(r("distance"), r("time")), "distance/time"}, {f(r("5%"), r("90°")), "5%/90°"},
			{f(r("kg"), sup(r("m"), r("3"))), "kg/m^3"}, {f(r("J"), r("°C")), "J/°C"}, {f(r("m"), r("s²")), "m/s²"}, {f(r("mol"), r("s⁻¹")), "mol/s⁻¹"},
			{f(r("m"), r("H2O")), "m/H2O"}, {f(r("m"), r("H₂O")), "m/H₂O"}, {f(r("∂y"), r("∂x")), "∂y/∂x"}, {f(r("Δv"), r("Δt")), "Δv/Δt"}, {f(r("y'"), r("π")), "y'/π"}, {f(r("x")+r("1"), r("∞")), "x1/∞"},
			{f(r("U.S."), r("2.")), "U.S./2."}, {f(r("n!"), d(e("e", r("n-1")))+r("!")), "n!/(n-1)!"}, {sup(r("x"), r("n!")), "x^(n!)"}, {sup(r("n!"), r("2")), "(n!)^2"}, {f(r("a\u200Bb"), r("2")), "a\u200Bb/2"},
		},
		"more than one term": {
			{f(r("5 mg"), r("2 ml")), "(5 mg)/(2 ml)"}, {f(r("1"), r("2π")), "1/(2π)"}, {f(r("1"), r("πr")), "1/(πr)"}, {f(r("1"), r("vΔt")), "1/(vΔt)"}, {f(r("1"), r("½x")), "1/(½x)"},
			{f(r("1"), r("k!(n-k)!")), "1/(k!(n-k)!)"}, {f(r("1"), r("2,!")), "1/(2,!)"}, {f(r("1"), r("x²y")), "1/(x²y)"}, {f(r("1"), r("a.5,b")), "1/(a.5,b)"}, {f(r("1"), r("5%x")), "1/(5%x)"}, {f(r("1"), r("2,x")), "1/(2,x)"},
			{f(r("1"), sup(r("x"), r("2"))+r("y")), "1/(x^2 y)"}, {f(r("1"), r("a\u2062b")), "1/(a\u2062b)"},
		},
		"chemical formula": {
			{f(r("n"), water), "n/H_2O"}, {f(r("n"), sub(r("H"), r("2"))+sub(r("SO"), r("4"))), "n/H_2SO_4"}, {f(r("n"), sub(r("Fe"), r("2"))+sub(r("O"), r("3"))), "n/Fe_2O_3"},
			{f(r("n"), r("2")+water), "n/(2H_2O)"}, {f(r("1"), sub(r("P"), r("2"))+sub(r("V"), r("2"))), "1/(P_2V_2)"}, {f(r("1"), sub(r("O"), r("1"))+r("A")), "1/(O_1A)"},
			{f(r("1"), sub(r("x"), r("2"))+r("O")), "1/(x_2O)"}, {f(r("1"), sub(r("H"), r("n"))+r("O")), "1/(H_n O)"}, {f(r("1"), sup(r("H"), r("2"))+r("O")), "1/(H^2 O)"},
			{f(r("1"), sub(r("H"), r("2"))+r(" O")), "1/(H_2 O)"}, {sub(r("p"), water), "p_(H_2O)"},
		},
		"brackets of the text": {
			{f(r("(a+1)"), r("[b]")), "(a+1)/[b]"}, {f(r("(a)(b)"), r("2")), "((a)(b))/2"}, {f(r("(a+1"), r("2")), "((a+1)/2"}, {f(r("-(a+1)"), r("2")), "-(a+1)/2"}, {f(r("((a)+1)"), r("2")), "((a)+1)/2"},
			{f(r("(")+half+r(")"), r("2")), "(1/2)/2"}, {f(r("(")+half+r("+1)x"), r("2")), "((1/2+1)x)/2"},
		},
		"name with an argument": {
			{f(r("f(x)"), r("g")+d(e("e", r("x")))), "f(x)/g(x)"}, {f(r("1"), sub(r("f"), r("1"))+d(e("e", r("x")))), "1/f_1(x)"}, {f(r("1"), sub(r("f"), r("1"))+r("(x)")), "1/f_1(x)"}, {f(r("1"), r("P")+d(e("e", r("A")), e("e", r("B")))), "1/P(A|B)"},
			{f(r("1"), r("a(b+c)")), "1/(a(b+c))"}, {f(r("1"), r("a")+d(e("e", r("b+c")))), "1/(a(b+c))"}, {f(r("1"), r("a(")+half+r(")")), "1/(a(1/2))"}, {f(r("1"), r("2(x)")), "1/(2(x))"}, {f(r("1"), r("a ")+d(e("e", r("x")))), "1/(a (x))"},
		},
		"root": {
			{root(r("3")), "√3"}, {root(r("x+1")), "√(x+1)"}, {root(sup(r("x"), r("2"))), "√(x^2)"}, {root(half), "√(1/2)"}, {root(d(e("e", r("x+1")))), "√(x+1)"}, {root(root(r("x"))), "√(√x)"},
			{sup(root(r("x")), r("3")), "(√x)^3"}, {f(root(r("2")), r("2")), "√2/2"},
		},
		"root with a degree": {
			{degree("", r("3"), r("27")), "√_3 27"}, {r("3") + root(r("27")), "3√27"}, {r("2") + degree("", r("5"), r("32")), "2√_5 32"}, {degree("", r("n"), r("a+b")), "√_n (a+b)"}, {degree("", r("n+1"), r("x")), "√_(n+1) x"}, {degree("", r("1,2"), r("x")), "√_(1,2) x"},
			{degree("", half, r("x")), "√_(1/2) x"}, {degree("", sub(r("n"), r("1")), r("x")), "√_(n_1) x"}, {degree("", r("3"), sup(r("x"), r("2"))), "√_3 (x^2)"}, {degree("", r("3"), r("-8")), "√_3 -8"}, {degree("", r("3"), d(e("e", r("a+b")))), "√_3 (a+b)"}, {degree("", r("3"), fences("|", "|", r("x"))), "√_3 |x|"},
			{sub(r("a"), cube), "a_(√_3 27)"}, {sup(r("a"), cube), "a^(√_3 27)"}, {sup(cube, r("2")), "(√_3 27)^2"}, {root(cube), "√(√_3 27)"}, {degree("", cube, r("x")), "√_(√_3 27) x"}, {degree("", r("4"), cube), "√_4 (√_3 27)"}, {degree("", r("4"), root(r("x"))), "√_4 (√x)"},
			{f(cube, r("2")), "√_3 27/2"}, {f(r("2"), cube), "2/√_3 27"}, {r("x") + cube, "x√_3 27"}, {cube + r("x"), "√_3 27 x"}, {cube + cube, "√_3 27 √_3 27"}, {sup(r("x"), r("2")) + cube, "x^2 √_3 27"}, {fn(r("sin"), r("x")) + cube, "sin x √_3 27"},
			{e("rad", `<m:deg/>`, e("e", r("27"))), "√27"}, {degree("", "", r("27")), "√27"}, {degree("", r("  "), r("27")), "  √27"}, {degree("", r("\u200B"), r("27")), "\u200B√27"}, {degree(hide+`/>`, r("3"), r("27")), "√27"}, {degree(hide+` m:val="on"/>`, r("3"), r("27")), "√27"},
			{degree(hide+` m:val="0"/>`, r("3"), r("27")), "√_3 27"}, {degree(hide+` m:val="off"/>`, r("3"), r("27")), "√_3 27"}, {degree(hide+` m:val="false"/>`, r("3"), r("27")), "√_3 27"}, {r("a") + degree(hide+`/>`, half, r("b")) + r("c"), "a√b c"},
			{degree("", r("3"), r(" 27")), "√_3 27"}, {degree("", r("3 "), r("27")), "√_3 27"}, {degree("", r("3"), r(" ")+r("27")), "√_3 27"}, {degree("", r("n+1 "), r("x")), "√_(n+1) x"}, {degree("", r("3"), r("\u200B")+r("27")), "√_3\u200B 27"},
			{degree("", r("n+1"), ""), "√_(n+1)"}, {degree("", r("3"), "") + r("+x"), "√_3+x"}, {degree("", r("3"), "") + r("x"), "√_3 x"}, {e("rad", e("e", r("8")), e("deg", r("3"))) + r("+x"), "√8√_3+x"}, {e("rad", e("e", r("8")), e("e", r("9"))), "√8√9"},
		},
		"superscript": {
			{sup(r("10"), r("6")), "10^6"}, {sup(r("10"), r("-")+r("6")), "10^-6"}, {sup(r("x"), r("n-1")), "x^(n-1)"}, {sup(r("x"), r("2n")), "x^(2n)"}, {sup(half, r("2")), "(1/2)^2"}, {sup(sup(r("2"), r("3")), r("2")), "(2^3)^2"},
			{sup(r("2"), sup(r("3"), r("2"))), "2^(3^2)"}, {sup(r("x+")+half, r("2")), "(x+1/2)^2"}, {sup(r("x²"), r("3")), "(x²)^3"}, {sup(r("mc"), r("2")), "mc^2"}, {sup(r("2a"), r("2")), "2a^2"}, {sup(r("A"), r("+")), "A^+"},
			{sup(sub(r("x"), r("1")), r("2")), "x_1^2"}, {sup(matrix, r("T")), "(1 2; 3 4)^T"}, {f(r("1"), sup(r("2a"), r("2"))), "1/(2a^2)"}, {sup(half, ""), "1/2"},
		},
		"subscript": {
			{sub(r("x"), r("i+1")), "x_(i+1)"}, {sub(r("a"), r("1,2")), "a_(1,2)"}, {sup(r("x"), r("1,2")), "x^1,2"}, {sub(r("x"), sub(r("i"), r("1"))), "x_(i_1)"}, {sub(half, r("x")), "(1/2)_x"}, {sub(sup(r("x"), r("2")), r("1")), "x^2_1"},
			{both(r("x"), r("i+1"), r("n-1")), "x_(i+1)^(n-1)"}, {both(half, r("a"), r("2")), "(1/2)_a^2"}, {f(sub(r("v"), r("0")), r("2")), "v_0/2"},
			{e("sPre", e("sub", r("Z+1")), e("sup", r("A")), e("e", r("X"))), "_(Z+1)^AX"}, {f(r("1"), e("sPre", e("sub", r("6")), e("sup", r("14")), e("e", r("C")))), "1/_6^14C"},
		},
		"operator with limits": {
			{e("nary", e("sub", r("i=1")), e("sup", r("n+1")), e("e", r("x+1"))), "∫_(i=1)^(n+1) x+1"}, {f(e("nary", e("sub", r("0")), e("sup", r("1")), e("e", r("x"))), r("n")), "(∫_0^1 x)/n"},
			{e("limLow", e("e", r("max")), e("lim", r("a∈S"))), "max a∈S"}, {f(e("limUpp", e("e", r("a")), e("lim", r("b"))), r("2")), "(a b)/2"},
		},
		"phantom": {
			{r("a") + phantom(off, r("b")) + r("c"), "a c"}, {r("1") + phantom(off, r("9")) + r("2"), "1 2"}, {r("a+") + phantom(off, r("b")) + r("c"), "a+c"}, {r("a") + phantom(off, r("b")) + r("+c"), "a+c"}, {r("a ") + phantom(off, r("b")) + r("c"), "a c"},
			{r("a") + phantom(off+`<m:zeroWid/>`, r("b")) + r("c"), "ac"}, {r("a") + phantom(off+`<m:zeroWid m:val="0"/>`, r("b")) + r("c"), "a c"}, {r("a") + phantom(`<m:show m:val="false"/>`, r("b")) + r("c"), "a c"}, {r("a") + phantom(`<m:show m:val="off"/>`, r("b")) + r("c"), "a c"},
			{r("a") + phantom("", r("b")) + r("c"), "abc"}, {r("a") + phantom(`<m:show/>`, r("b")) + r("c"), "abc"}, {r("a") + phantom(`<m:show m:val="1"/>`, r("b")) + r("c"), "abc"}, {r("a") + phantom(`<m:show m:val="on"/>`, r("b")) + r("c"), "abc"},
			{r("a") + phantom(`<m:zeroWid/><m:zeroAsc/><m:zeroDesc/><m:transp/>`, r("b")) + r("c"), "abc"}, {f(phantom(`<m:zeroWid m:val="1"/>`, r("a+b")), r("2")), "(a+b)/2"}, {r("a") + e("phant", e("e", r("b"))) + r("c"), "abc"},
			{f(phantom(off, r("a+b")), r("2")), "2"}, {f(r("2"), phantom(off, r("a+b"))), "2"}, {root(phantom(off, r("x"))) + r("+1"), "+1"}, {degree("", phantom(off, r("3")), r("27")), "√27"}, {sup(r("x"), phantom(off, r("2"))), "x"}, {sub(r("x"), phantom(off, r("2"))) + r("+y"), "x+y"}, {sup(phantom(off, r("x")), r("2")), "^2"},
			{r("a+") + phantom(off, half+sup(r("x"), r("2"))) + r("c"), "a+c"}, {f(r("1"), r("b+")+phantom(off, half)+r("c")), "1/(b+c)"}, {f(r("1")+phantom(off, r("+2")), r("3")), "1/3"},
			{r("a") + phantom(off, phantom("", r("b"))) + r("c"), "a c"}, {r("a") + phantom("", phantom(off, r("b"))) + r("c"), "a c"}, {r("a") + phantom("", r("b")+phantom(off, r("x"))+r("d")) + r("c"), "ab dc"}, {r("a") + phantom(off, phantom(off, r("b"))) + r("c"), "a c"},
		},
		"hidden limits": {
			{sum("", r("i=1"), r("n"), r("x")), "∑_(i=1)^n x"}, {sum(`<m:subHide/>`, r("i=1"), r("n"), r("x")), "∑^n x"}, {sum(`<m:supHide m:val="1"/>`, r("i"), r("n+1"), r("x")), "∑_i x"}, {sum(`<m:subHide m:val="on"/><m:supHide m:val="true"/>`, half, r("n"), r("x")), "∑x"},
			{sum(`<m:subHide m:val="0"/><m:supHide m:val="off"/>`, r("i"), r("n"), r("x")), "∑_i^n x"}, {sum(`<m:subHide m:val="false"/>`, r("i"), r("n"), r("x")), "∑_i^n x"}, {sum(`<m:subHide/><m:supHide/>`, r("i"), r("n"), "") + r("x"), "∑x"}, {f(sum(`<m:subHide/><m:supHide/>`, r("i"), r("n"), r("x")), r("2")), "(∑x)/2"},
		},
		"function": {
			{f(fn(r("sin"), r("x")), r("2")), "(sin x)/2"}, {fn(r("sin"), f(r("x"), r("2"))), "sin (x/2)"}, {f(r("1"), fn(r("sin"), r("2x"))), "1/sin 2x"}, {f(r("1"), fn(r("sin"), r("x+1"))), "1/(sin x+1)"}, {f(r("1"), fn(r("sin"), half)), "1/sin (1/2)"},
			{fn(r("sin"), r("x+1")), "sin x+1"}, {fn(r("sin"), d(e("e", r("x+1")))), "sin (x+1)"}, {sup(r("e"), fn(r("sin"), r("x"))), "e^sin x"}, {root(fn(r("sin"), r("x"))), "√sin x"},
			{fn(e("limLow", e("e", r("lim")), e("lim", r("n→∞"))), f(r("1"), r("n"))), "lim n→∞ 1/n"}, {fn(sup(r("sin"), r("2")), half), "sin^2 (1/2)"}, {f(r("a"), r("-")+fn(r("sin"), r("x"))), "a/(-sin x)"},
			{f(fn("", r("x")), r("2")), "x/2"},
		},
		"delimiters": {
			{f(fences("|", "|", r("a+b")), r("2")), "|a+b|/2"}, {f(fences("", "", r("a+b")), r("2")), "(a+b)/2"}, {f(fences("", "", r("a")), r("2")), "a/2"}, {f(fences("", "|", r("a")), r("2")), "(a|)/2"}, {f(fences("{", "", r("a")), r("2")), "({a)/2"},
			{f(r("-")+d(e("e", r("a+b"))), r("2")), "-(a+b)/2"}, {sup(d(e("e", half)), r("2")), "(1/2)^2"}, {f(d(e("e", "")), r("2")), "()/2"},
		},
		"rows": {
			{f(matrix, r("2")), "(1 2; 3 4)/2"}, {f(e("m", e("mr", e("e", r("1")))), r("2")), "1/2"}, {f(e("m", e("mr", e("e", r("a+b")))), r("2")), "(a+b)/2"}, {f(e("eqArr", e("e", r("a")), e("e", r("b"))), r("2")), "(a; b)/2"},
			{e("m", e("mr", e("e", r("a+b")), e("e", f(r("a+b"), r("2"))))), "a+b (a+b)/2"},
		},
		"accents and bars": {
			{r("2") + e("bar", e("e", r("a+b"))), "2(a+b)"}, {f(e("acc", e("e", r("a+b"))), r("2")), "(a+b)/2"}, {f(e("acc", e("e", r("x"))), r("2")), "x/2"}, {f(r("1"), e("acc", e("e", r("x")))+r("y")), "1/(xy)"}, {f(r("1"), e("acc", e("e", r("f")))+d(e("e", r("x")))), "1/f(x)"},
			{f(e("box", e("e", r("a+b"))), r("2")), "(a+b)/2"}, {f(e("groupChr", e("e", r("a"))), r("2")), "a/2"},
		},
		"typed division": {
			{r("6÷") + half, "6÷(1/2)"}, {sup(r("6÷")+half, r("2")), "(6÷(1/2))^2"}, {f(r("1"), half+r("+1")), "1/(1/2+1)"}, {half + r("÷") + half, "1/2÷(1/2)"}, {r("6 / ") + half, "6 / (1/2)"}, {r("6÷") + f(r("1+2"), r("3")) + r("a"), "6÷((1+2)/3) a"}, {sup(d(e("e", r("6÷")+half)), r("2")), "(6÷(1/2))^2"},
			{f(r("a÷")+half, r("3")), "(a÷(1/2))/3"}, {r("6÷") + f(half, r("3")), "6÷((1/2)/3)"}, {r("6÷") + sup(half, r("2")), "6÷(1/2)^2"}, {r("6÷") + d(e("e", half)), "6÷(1/2)"}, {half + r("·3"), "1/2·3"}, {r("6·") + half, "6·1/2"}, {r("6÷") + e("box", e("e", half)) + r("a"), "6÷(1/2) a"}, {r("6÷") + e("box", e("e", e("box", e("e", half)))), "6÷(1/2)"}, {r("6÷") + fences("", "", half), "6÷(1/2)"}, {r("6÷") + sup(e("box", e("e", half)), r("2")), "6÷(1/2)^2"},
		},
		"nested": {
			{f(f(r("a+")+f(r("b"), r("c")), r("d")), f(r("e"), r("f+g"))), "((a+b/c)/d)/(e/(f+g))"}, {root(root(root(r("a+b")))), "√(√(√(a+b)))"}, {sup(r("e"), r("-")+f(sup(r("x"), r("2")), r("2")+sup(r("σ"), r("2")))), "e^(-x^2/(2σ^2))"},
			{f(r("1"), root(f(r("a+b"), r("c+d")))) + r("5"), "1/√((a+b)/(c+d)) 5"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, tt := range tests {
				require.Equal(t, tt[1], extractDOCXFormula(t, tt[0]), tt[0])
			}
		})
	}
}

// A structure whose characters are set to nothing can end without any text.
func TestDOCXEquationPartsWithoutTextHaveNoParentheses(t *testing.T) {
	r, e := docxMathRun, docxMathElement
	operator := e("nary", `<m:naryPr><m:chr m:val=""/></m:naryPr>`, e("e", ""))
	fences := e("d", `<m:dPr><m:begChr m:val=""/><m:endChr m:val=""/></m:dPr>`, e("e", ""))
	for _, empty := range []string{operator, operator + r("  "), r("  ") + operator, fences + r(" "), operator + operator, e("bar", e("e", operator)), e("nary", `<m:naryPr><m:chr m:val=""/></m:naryPr>`, e("e", operator))} {
		for _, math := range []string{
			e("f", e("num", empty), e("den", r("2"))), e("f", e("num", r("2")), e("den", empty)), e("rad", e("deg", empty), e("e", empty)), e("sSup", e("e", empty), e("sup", empty)),
			e("sSub", e("e", r("x")), e("sub", empty)), e("func", e("fName", r("f")), e("e", empty)), e("bar", e("e", empty)), e("f", e("num", e("f", e("num", empty), e("den", empty))), e("den", empty)),
		} {
			got := extractDOCXFormula(t, r("a")+math+r(" b"))
			require.NotContains(t, strings.ReplaceAll(got, " ", ""), "()", math)
			require.Equal(t, strings.Count(got, "("), strings.Count(got, ")"), math)
		}
	}
}

// A space keeps a part apart from what would otherwise continue it.
func TestDOCXEquationPartsStayApartFromTheNext(t *testing.T) {
	r, e := docxMathRun, docxMathElement
	f := func(num, den string) string { return e("f", e("num", num), e("den", den)) }
	sup := func(base, script string) string { return e("sSup", e("e", base), e("sup", script)) }
	sub := func(base, script string) string { return e("sSub", e("e", base), e("sub", script)) }
	both := func(base, below, above string) string {
		return e("sSubSup", e("e", base), e("sub", below), e("sup", above))
	}
	root := func(radicand string) string { return e("rad", `<m:deg/>`, e("e", radicand)) }
	d := func(part string) string { return e("d", e("e", part)) }
	nary := func(below, above, operand string) string {
		return e("nary", e("sub", below), e("sup", above), e("e", operand))
	}
	fn := func(name, argument string) string { return e("func", e("fName", name), e("e", argument)) }
	under := func(base, limit string) string { return e("limLow", e("e", base), e("lim", limit)) }
	leading := func(script string) string { return e("sPre", e("sub", ""), e("sup", script), e("e", r("x"))) }
	prime := sup(r("f"), r("′"))
	carbon := e("sPre", e("sub", r("6")), e("sup", r("14")), e("e", r("C")))
	bars := func(part string) string {
		return e("d", `<m:dPr><m:begChr m:val="|"/><m:endChr m:val="|"/></m:dPr>`, e("e", part))
	}
	sine, limit := fn(r("sin"), r("x")), under(r("lim"), r("n→∞"))
	square, half := sup(r("x"), r("2")), f(r("1"), r("2"))
	for name, tests := range map[string][][2]string{
		"superscript": {
			{sup(r("x"), r("k")) + r("a"), "x^k a"}, {square + r("3"), "x^2 3"}, {square + d(r("a+b")), "x^2 (a+b)"}, {square + r("[a]"), "x^2 [a]"}, {square + r("∂y"), "x^2 ∂y"}, {square + square, "x^2 x^2"},
			{sup(r("x"), r("n-1")) + r("y"), "x^(n-1) y"}, {both(r("x"), r("i"), r("2")) + r("y"), "x_i^2 y"}, {nary(r("0"), r("n"), "") + r("f"), "∫_0^n f"}, {sup(r("10"), r("3")) + r("kg"), "10^3 kg"},
		},
		"fraction": {
			{f(r("1"), r("a")) + r("b"), "1/a b"}, {half + r("a"), "1/2 a"}, {half + d(r("a+b")), "1/2 (a+b)"}, {f(r("1"), r("2a")) + r("b"), "1/(2a) b"}, {r("1") + half, "1 1/2"}, {half + half, "1/2 1/2"},
			{e("f", `<m:fPr><m:type m:val="noBar"/></m:fPr>`, e("num", r("n")), e("den", r("k"))) + r("x"), "n k x"},
		},
		"root": {{root(r("x")) + r("y"), "√x y"}, {root(r("2")) + r("x"), "√2 x"}, {root(r("x+1")) + d(r("y")), "√(x+1) (y)"}},
		"subscript": {
			{sub(r("x"), r("i")) + r("y"), "x_i y"}, {sub(r("x"), r("i")) + r("2"), "x_i 2"}, {sub(r("H"), r("2")) + r("O"), "H_2O"}, {sub(r("CO"), r("2")) + r("H"), "CO_2H"}, {sub(r("log"), r("2")) + r("8"), "log_2 8"},
			{sub(r("f"), r("X")) + d(r("x")), "f_X(x)"}, {sub(r("x"), r("i+1")) + r("y"), "x_(i+1)y"}, {nary(r("D"), "", "") + r("f"), "∫_D f"}, {both(r("x"), r("i"), "") + r("y"), "x_i y"},
		},
		"function": {
			{sine + r("dx"), "sin x dx"}, {sine + r("2"), "sin x 2"}, {sine + d(r("y+1")), "sin x (y+1)"}, {sine + root(r("y")), "sin x √y"}, {sine + bars(r("y")), "sin x |y|"}, {sine + nary(r("i"), r("n"), r("i")), "sin x ∫_i^n i"},
			{sine + fn(r("cos"), r("y")), "sin x cos y"}, {fn(r("sin"), half) + r("y"), "sin (1/2) y"}, {fn(r("sin"), d(r("x"))) + r("y"), "sin (x) y"}, {sine + f(r("-a+b"), r("2")), "sin x (-a+b)/2"}, {nary(r("0"), r("1"), sine+r("dx")), "∫_0^1 sin x dx"},
			{sine + r("+1"), "sin x+1"}, {sine + r("=y"), "sin x=y"}, {sine + r(", y"), "sin x, y"}, {d(sine) + r("y"), "(sin x)y"}, {bars(sine) + r("y"), "|sin x|y"}, {f(sine, r("2")) + r("y"), "(sin x)/2 y"}, {f(r("a+b"), sine) + root(r("y")), "(a+b)/sin x √y"}, {sine + r(" y"), "sin x y"},
		},
		"before a root": {
			{half + root(r("3")), "1/2 √3"}, {square + root(r("3")), "x^2 √3"}, {half + root(r("a+b")), "1/2 √(a+b)"}, {root(r("2")) + root(r("3")), "√2 √3"}, {sine + root(r("3")), "sin x √3"}, {limit + root(r("3")), "lim n→∞ √3"}, {r("6÷") + half + root(r("3")), "6÷(1/2) √3"},
			{r("2") + root(r("3")), "2√3"}, {r("a") + root(r("b")), "a√b"}, {d(r("a+b")) + root(r("c")), "(a+b)√c"}, {half + r("+") + root(r("3")), "1/2+√3"}, {f(r("1"), r("2")+root(r("3"))), "1/(2√3)"}, {f(root(r("3")), r("2")), "√3/2"}, {half + r(" ") + root(r("3")), "1/2 √3"},
			{half + bars(r("x")), "1/2 |x|"}, {square + nary(r("i"), r("n"), r("i")), "x^2 ∫_i^n i"},
		},
		"primes and degrees": {
			{prime + d(r("x")), "f′(x)"}, {sup(r("f"), r("″")), "f″"}, {sup(r("f"), r("‴")), "f‴"}, {sup(r("f"), r("'")), "f'"}, {sup(r("f"), r("’")), "f’"}, {sup(r("f"), r("′")+r("′")), "f′′"}, {sup(r("90"), r("°")), "90°"}, {sup(r("20"), r("°")) + r("C"), "20°C"},
			{sup(r("90"), r("°")) + sup(r("30"), r("′")), "90°30′"}, {prime + r("g"), "f′g"}, {prime + r("2"), "f′2"}, {prime + r("+g"), "f′+g"}, {prime + root(r("2")), "f′√2"}, {prime + half, "f′1/2"}, {prime + sine, "f′sin x"}, {f(r("1"), prime+d(r("x"))), "1/f′(x)"}, {f(prime, r("g")), "f′/g"}, {f(r("1"), prime+r("g")), "1/(f′g)"},
			{sup(r("x"), r("′2")), "x^(′2)"}, {sup(r("20"), r("°+1")), "20^(°+1)"}, {sup(r("20"), r("°C")), "20^°C"}, {sup(r("x"), r("°°")), "x^°°"}, {sup(r("x"), r("*")), "x^*"},
			{both(r("x"), r("1"), r("′")), "x_1′"}, {both(r("x"), r("i"), r("′")) + r("y"), "x_i′y"}, {both(r("x"), r("i+1"), r("′")), "x_(i+1)′"}, {sub(prime, r("1")), "f′_1"}, {sup(prime, r("2")), "f′^2"}, {sup(sup(prime, r("2")), r("′")), "(f′^2)′"}, {sup(square, r("′")), "(x^2)′"}, {sup(half, r("′")), "(1/2)′"}, {both(half, r("a"), r("′")), "(1/2)_a′"}, {sup(d(r("a+b")), r("′")), "(a+b)′"}, {sup(r("a+b"), r("′")), "a+b′"},
			{r("f") + sup("", r("′")), "f′"}, {f(r("f")+sup("", r("′")), r("2")), "f′/2"}, {f(r("20")+sup("", r("°")), r("2")), "20°/2"}, {f(r("a+b"), sup("", r("′"))), "(a+b)/′"}, {f(r("1"), r("f")+sup(d(r("x")), r("′"))), "1/(f(x)′)"}, {f(r("1"), both(r("H"), r("2"), r("′"))+r("O")), "1/(H_2′O)"}, {sup(r("a"), leading(r("′"))), "a^(′x)"}, {sup(r("f"), r("′\u200B")), "f′\u200B"}, {sup(r("f"), r("\u200B")+r("′")), "f\u200B′"}, {sup(r("e"), prime), "e^f′"}, {root(prime), "√f′"}, {sub(r("x"), prime), "x_f′"}, {nary(r("k"), r("′"), r("x")), "∫_k′ x"}, {nary("", r("′"), "") + r("x"), "∫′x"}, {fn(r("sin"), sup(r("90"), r("°"))) + r("x"), "sin 90° x"},
			{leading(r("′")), "′x"}, {r("a") + leading(r("′")), "a ′x"}, {prime + leading(r("′")), "f′ ′x"}, {sup(r("9"), r("°")) + carbon, "9° _6^14C"}, {square + leading(r("′")), "x^2 ′x"}, {f(r("a+b"), leading(r("′"))+r("+c")), "(a+b)/(′x+c)"}, {f(leading(r("′"))+r("+c"), r("2")), "(′x+c)/2"},
		},
		"percent":                   {{half + r("%"), "1/2 %"}, {f(r("1"), r("2%")), "1/2%"}, {sup(r("10"), r("2")) + r("%"), "10^2 %"}, {sup(r("10"), r("2%")), "10^2%"}},
		"function without argument": {{fn(r("sin"), "") + r("x"), "sin x"}, {fn(r("f"), "") + d(r("x")), "f(x)"}},
		"limit": {
			{limit + r("a"), "lim n→∞ a"}, {limit + sub(r("a"), r("n")), "lim n→∞ a_n"}, {limit + r("-n"), "lim n→∞ -n"}, {limit + root(r("n")), "lim n→∞ √n"}, {limit + bars(r("a")), "lim n→∞ |a|"}, {limit + nary(r("i"), r("n"), r("i")), "lim n→∞ ∫_i^n i"},
			{fn(limit, r("a")), "lim n→∞ a"}, {fn(limit, r("a")) + r("b"), "lim n→∞ a b"}, {fn(limit, "") + r("a"), "lim n→∞ a"}, {e("limUpp", e("e", r("=")), e("lim", r("def"))) + r("b"), "= def b"}, {under(r("a"), "") + r("b"), "ab"}, {limit + r("=e"), "lim n→∞=e"},
		},
		"leading scripts": {
			{r("3") + carbon, "3 _6^14C"}, {d(r("x")) + carbon, "(x) _6^14C"}, {square + carbon, "x^2 _6^14C"}, {e("sPre", e("sub", sine), e("sup", r("2")), e("e", r("C"))), "_sin x^2C"}, {sub(r("x"), r("i")) + carbon, "x_i _6^14C"}, {half + carbon, "1/2 _6^14C"}, {sine + carbon, "sin x _6^14C"}, {square + e("sPre", e("sub", ""), e("sup", r("14")), e("e", r("C"))), "x^2 ^14C"}, {r("+") + carbon, "+_6^14C"}, {sup(square, r("3")), "(x^2)^3"},
		},
		"text without a width": {
			{square + r("\u2062") + r("y"), "x^2\u2062 y"}, {half + r("\u200B") + r("3"), "1/2\u200B 3"}, {square + r("\u200B") + r("+y"), "x^2\u200B+y"}, {sub(r("x"), r("i")) + r("\u200B") + r("y"), "x_i\u200B y"}, {sub(r("x"), r("i+n")) + r("\u200B") + r("y"), "x_(i+n)\u200By"}, {sub(r("log"), r("2")) + r("\u200B") + r("8"), "log_2\u200B 8"},
			{r("x\u200B") + half, "x\u200B 1/2"}, {f(r("a"), r("\u200B")), "a\u200B"}, {f(r("a"), r("\u200Bb")), "a/\u200Bb"}, {r("(") + sup(r("x"), r("n-1")) + r("\u200B") + r("y)"), "(x^(n-1)\u200B y)"},
		},
		"no space": {
			{square + r("+1"), "x^2+1"}, {half + r("=y"), "1/2=y"}, {sub(r("x"), r("i")) + r("-1"), "x_i-1"}, {square + r(",y"), "x^2,y"}, {square + r("!"), "x^2!"},
			{r("(") + square + r(")y"), "(x^2)y"}, {d(square) + r("y"), "(x^2)y"}, {sub(square, r("i")), "x^2_i"}, {sup(sub(r("x"), r("i")), r("2")), "x_i^2"}, {e("bar", e("e", r("a+")+square)) + r("y"), "(a+x^2)y"},
			{e("sPre", e("sub", r("6")), e("sup", r("14")), e("e", r("C"))) + r("O"), "_6^14CO"},
		},
		"one space": {
			{square + r(" y"), "x^2 y"}, {square + r(" ") + r("y"), "x^2 y"}, {square + e("func", e("fName", r("sin")), e("e", r("y"))), "x^2 sin y"}, {square + half, "x^2 1/2"}, {nary(r("i"), r("n"), r("x")), "∫_i^n x"},
			{e("m", e("mr", e("e", square), e("e", r("y"))), e("mr", e("e", square), e("e", r("z")))), "x^2 y; x^2 z"}, {square + r("\u2062y"), "x^2 \u2062y"},
		},
		"before parentheses": {
			{square + f(r("-a+b"), r("2")), "x^2 (-a+b)/2"}, {sup(r("x"), r("n-1")) + f(r("-a+b"), r("2")), "x^(n-1) (-a+b)/2"}, {square + sup(root(r("y")), r("3")), "x^2 (√y)^3"},
			{square + f(f(r("-a+b"), r("2")), r("3")), "x^2 ((-a+b)/2)/3"}, {half + sup(r("-")+half, r("2")), "1/2 (-1/2)^2"}, {sup(r("x"), r("n-1")) + f(f(r("-a+b"), r("2")), r("3")), "x^(n-1) ((-a+b)/2)/3"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, tt := range tests {
				require.Equal(t, tt[1], extractDOCXFormula(t, tt[0]), tt[0])
			}
		})
	}
	t.Run("text after the equation", func(t *testing.T) {
		for after, want := range map[string]string{
			"cells": "10^6 cells", " cells": "10^6 cells", ", so": "10^6, so", "(a)": "10^6 (a)", ") b": "10^6) b", "3": "10^6 3", "": "10^6",
		} {
			got, err := extractDOCXMathBody(t, docxtest.Paragraph("Dose notes")+`<w:p><m:oMath>`+sup(r("10"), r("6"))+`</m:oMath><w:r><w:t xml:space="preserve">`+after+`</w:t></w:r></w:p>`)
			require.NoError(t, err)
			require.Equal(t, "Dose notes\n\n"+want, got)
		}
	})
	t.Run("text limit", func(t *testing.T) {
		for _, tt := range []struct{ math, rest string }{{square + r("y"), "x^2 y"}, {square + d(r("y")), "x^2 (y)"}, {sup(r("x"), r("n-1")) + f(r("-a+b"), r("2")), "x^(n-1) (-a+b)/2"}, {sup(r("x"), r("′")) + r("y"), "x′y"}, {sup(r("x"), r("′")), "x′"}, {sup(r("x"), r("2")), "x^2"}, {half + root(r("3")), " 1/2 √3"}} {
			size := domain.MaxContentBytes - len(tt.rest)
			got, err := extractDOCXMathBody(t, `<w:p><m:oMath>`+r(strings.Repeat("a", size))+tt.math+`</m:oMath></w:p>`)
			require.NoError(t, err)
			require.Len(t, got, domain.MaxContentBytes)
			_, err = extractDOCXMathBody(t, `<w:p><m:oMath>`+r(strings.Repeat("a", size+1))+tt.math+`</m:oMath></w:p>`)
			require.ErrorIs(t, err, ErrContentTooLarge)
		}
	})
}

func TestDOCXParenthesesOfEquationsLeaveOtherTextAlone(t *testing.T) {
	r, e := docxMathRun, docxMathElement
	sum := e("f", e("num", r("1+2")), e("den", r("3")))
	text := func(value string) string { return `<w:r><w:t xml:space="preserve">` + value + `</w:t></w:r>` }
	equation := func(math string) string { return `<m:oMath>` + math + `</m:oMath>` }
	const deletedMark = `<w:pPr><w:rPr><w:del w:id="1" w:author="a"/></w:rPr></w:pPr>`
	box := `<w:r><w:drawing><w:txbxContent><w:p>` + text("Box ") + equation(sum) + `</w:p></w:txbxContent></w:drawing></w:r>`
	deleted := func(math string) string { return `<w:del w:id="2" w:author="a">` + math + `</w:del>` }
	for name, tt := range map[string][2]string{
		"text around":              {`<w:p>` + text("Take 1+2/3 (a) ") + equation(sum) + text(" or ") + equation(sum) + text(" now.") + `</w:p>`, "Take 1+2/3 (a) (1+2)/3 or (1+2)/3 now."},
		"joined paragraphs":        {`<w:p>` + deletedMark + text("a ") + equation(e("rad", `<m:deg/>`, e("e", r("x+1")))) + `</w:p><w:p>` + text("5 ") + equation(sum) + `</w:p>`, "a √(x+1) 5 (1+2)/3"},
		"text box in an equation":  {`<w:p>` + text("Now ") + equation(e("f", e("num", r("1+")+box+r("2")), e("den", r("3+4")))) + `</w:p>`, "Box (1+2)/3\n\nNow (1+2)/(3+4)"},
		"deleted term":             {`<w:p>` + equation(e("f", e("num", r("1")+deleted(r("+2"))), e("den", r("3")))) + `</w:p>`, "1/3"},
		"inserted term":            {`<w:p>` + equation(e("f", e("num", r("1")+`<w:ins w:id="3" w:author="a">`+r("+2")+`</w:ins>`), e("den", r("3")))) + `</w:p>`, "(1+2)/3"},
		"deleted structure inside": {`<w:p>` + equation(e("f", e("num", r("1")+e("f", `<m:fPr><m:ctrlPr>`+deleted("")+`</m:ctrlPr></m:fPr>`, e("num", r("4+5")), e("den", r("6")))), e("den", r("2+3")))) + `</w:p>`, "1/(2+3)"},
		"deleted argument":         {`<w:p>` + equation(e("f", e("num", e("e", `<m:ePr><m:ctrlPr>`+deleted("")+`</m:ctrlPr></m:ePr>`)+r("1+2")), e("den", r("3")))) + `</w:p>`, "(1+2)/3"},
		"two cells":                {docxTableXML(docxRowXML(docxCellXML(`<w:p>`+equation(sum)+`</w:p>`), docxCellXML(`<w:p>`+text("1+2/3")+`</w:p>`))), "(1+2)/3\t1+2/3"},
		"other text in a part":     {`<w:p>` + equation(e("f", e("num", text("x")+`<w:r><w:rPr><w:vertAlign w:val="superscript"/></w:rPr><w:t>2</w:t></w:r>`+text("y")), e("den", r("3")))) + `</w:p>`, "(x^2y)/3"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := extractDOCXMathBody(t, docxtest.Paragraph("Dose notes")+tt[0])
			require.NoError(t, err)
			require.Equal(t, "Dose notes\n\n"+tt[1], got)
		})
	}
}

func TestDOCXParenthesesOfEquationsShareTextLimit(t *testing.T) {
	r, e := docxMathRun, docxMathElement
	extract := func(size int) (string, error) {
		return extractDOCXMathBody(t, `<w:p><m:oMath>`+e("f", e("num", r("1+"+strings.Repeat("2", size))), e("den", r("3")))+`</m:oMath></w:p>`)
	}
	size := domain.MaxContentBytes - len("(1+)/3")
	got, err := extract(size)
	require.NoError(t, err)
	require.Len(t, got, domain.MaxContentBytes)
	got, err = extract(size + 1)
	require.ErrorIs(t, err, ErrContentTooLarge)
	require.Empty(t, got)
}

// Parentheses are all that the form of the parts adds, in pairs that never cross.
func FuzzDOCXEquationParts(f *testing.F) {
	texts := []string{"1", "2a", "x+1", "-3", "H", "O", "sin", " ", "n!", "1,5", "s²", "π", "f", "′", "°"}
	structures := []struct {
		name string
		args []string
	}{
		{"f", []string{"num", "den"}}, {"sSup", []string{"e", "sup"}}, {"sSub", []string{"e", "sub"}}, {"sSubSup", []string{"e", "sub", "sup"}}, {"sPre", []string{"sub", "sup", "e"}},
		{"rad", []string{"deg", "e"}}, {"nary", []string{"sub", "sup", "e"}}, {"func", []string{"fName", "e"}}, {"limLow", []string{"e", "lim"}}, {"bar", []string{"e"}},
		{"d", []string{"e", "e"}}, {"m", []string{"mr", "mr"}}, {"eqArr", []string{"e", "e"}}, {"box", []string{"e"}}, {"phant", []string{"e"}}, {"mr", []string{"e", "e"}},
	}
	for i := range structures {
		f.Add([]byte{0, byte(i), 15, 16, 2, 255, 4, 255, 1, 3})
		f.Add([]byte{1, 0, byte(i), 2, 255, byte(i + 1), 1, 255, 255, 255, 3})
		f.Add([]byte{1, 15, 0, byte(i), 6, 255, 255, 255, 255, 22, 255, 15, 255})
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64 {
			t.Skip()
		}
		// The characters of operators and delimiters can be set to nothing.
		bare := len(data) > 0 && data[0]%2 == 1
		data = data[min(1, len(data)):]
		var words strings.Builder
		var build func(depth int) string
		build = func(depth int) string {
			var math strings.Builder
			for len(data) > 0 {
				c := int(data[0])
				data = data[1:]
				if c == 255 {
					break
				}
				if c %= len(structures) + len(texts); c >= len(structures) {
					words.WriteString(texts[c-len(structures)])
					math.WriteString(docxMathRun(texts[c-len(structures)]))
				} else if depth < 8 {
					args, before := make([]string, len(structures[c].args)), words.String()
					for i, arg := range structures[c].args {
						args[i] = docxMathElement(arg, build(depth+1))
					}
					properties := ""
					if structures[c].name == "phant" && bare { // Hidden with all that it holds.
						properties = `<m:phantPr><m:show m:val="0"/></m:phantPr>`
						words.Reset()
						words.WriteString(before)
					}
					if c := structures[c].name; bare && (c == "nary" || c == "d") {
						properties = `<m:` + c + `Pr><m:chr m:val=""/><m:begChr m:val=""/><m:sepChr m:val=""/><m:endChr m:val=""/></m:` + c + `Pr>`
					}
					math.WriteString(docxMathElement(structures[c].name, properties+strings.Join(args, "")))
				}
			}
			return math.String()
		}
		math := build(0)
		got, err := extractDOCXMathBody(t, docxtest.Paragraph(strings.Repeat("Dose notes ", 40))+`<w:p><m:oMath>`+math+`</m:oMath></w:p>`)
		require.NoError(t, err)
		_, got, _ = strings.Cut(got, "\n\n")
		without := strings.NewReplacer(" ", "", "\n", "", "(", "", ")", "", "/", "", "^", "", "_", "", "√", "", "∫", "", ";", "", "|", "")
		require.Equal(t, without.Replace(words.String()), without.Replace(got), math)
		if bare {
			require.NotContains(t, strings.ReplaceAll(got, " ", ""), "()", math)
		}
		open := 0
		for _, r := range got {
			switch r {
			case '(':
				open++
			case ')':
				open--
			}
			require.GreaterOrEqual(t, open, 0, math)
		}
		require.Zero(t, open, math)
	})
}
