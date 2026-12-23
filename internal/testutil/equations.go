package testutil

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Equation is one equation in both formats. Word holds what stands in an m:oMath element
// and MathML what stands in a math element.
type Equation struct{ Text, Word, MathML string }

type part struct{ word, math string }

// typed returns text that stands in one Word run. Spaces separate the MathML elements.
func typed(tokens string) part {
	var math strings.Builder
	for _, token := range strings.Fields(tokens) {
		name := "mo"
		switch first, _ := utf8.DecodeRuneInString(token); {
		case unicode.IsDigit(first):
			name = "mn"
		case unicode.IsLetter(first), first == '∞', first == '°':
			name = "mi"
		}
		math.WriteString("<" + name + ">" + token + "</" + name + ">")
	}
	return part{"<m:r><m:t>" + strings.Join(strings.Fields(tokens), "") + "</m:t></m:r>", math.String()}
}

func row(parts ...part) part {
	var all part
	for _, p := range parts {
		all.word += p.word
		all.math += p.math
	}
	return all
}

// argument is a part of a structure with the name of its Word element.
type argument struct {
	name string
	part part
}

// element returns a structure.
func element(word, properties, math string, arguments ...argument) part {
	p := part{"<m:" + word + ">" + properties, "<" + math + ">"}
	for _, a := range arguments {
		p.word += "<m:" + a.name + ">" + a.part.word + "</m:" + a.name + ">"
		p.math += "<mrow>" + a.part.math + "</mrow>"
	}
	end, _, _ := strings.Cut(math, " ")
	return part{p.word + "</m:" + word + ">", p.math + "</" + end + ">"}
}

func frac(above, below part) part {
	return element("f", "", "mfrac", argument{"num", above}, argument{"den", below})
}
func sup(base, script part) part {
	return element("sSup", "", "msup", argument{"e", base}, argument{"sup", script})
}
func sub(base, script part) part {
	return element("sSub", "", "msub", argument{"e", base}, argument{"sub", script})
}
func limit(base, under part) part {
	return element("limLow", "", "munder", argument{"e", base}, argument{"lim", under})
}

func root(radicand part) part {
	return element("rad", `<m:radPr><m:degHide m:val="1"/></m:radPr><m:deg/>`, "msqrt", argument{"e", radicand})
}

func rootOf(degree, radicand part) part {
	return part{element("rad", "", "", argument{"deg", degree}, argument{"e", radicand}).word, element("", "", "mroot", argument{"e", radicand}, argument{"deg", degree}).math}
}

func scripts(base, below, above part) part {
	return element("sSubSup", "", "msubsup", argument{"e", base}, argument{"sub", below}, argument{"sup", above})
}

func leading(below, above, base part) part {
	return part{element("sPre", "", "", argument{"sub", below}, argument{"sup", above}, argument{"e", base}).word,
		"<mmultiscripts><mrow>" + base.math + "</mrow><mprescripts/><mrow>" + below.math + "</mrow><mrow>" + above.math + "</mrow></mmultiscripts>"}
}

func nary(sign string, below, above, of part) part {
	p := element("nary", `<m:naryPr><m:chr m:val="`+sign+`"/></m:naryPr>`, "", argument{"sub", below}, argument{"sup", above}, argument{"e", of})
	return part{p.word, "<munderover><mo>" + sign + "</mo><mrow>" + below.math + "</mrow><mrow>" + above.math + "</mrow></munderover>" + of.math}
}

func function(name, of part) part {
	return part{element("func", "", "", argument{"fName", name}, argument{"e", of}).word, name.math + "<mo>&#x2061;</mo><mrow>" + of.math + "</mrow>"}
}

func fences(begin, end string, content part) part {
	return element("d", `<m:dPr><m:begChr m:val="`+begin+`"/><m:endChr m:val="`+end+`"/></m:dPr>`, "mfenced open='"+begin+"' close='"+end+"'", argument{"e", content})
}

func matrix(rows ...[]part) part {
	p := part{"<m:m>", "<mtable>"}
	for _, cells := range rows {
		p.word += "<m:mr>"
		p.math += "<mtr>"
		for _, cell := range cells {
			p.word += "<m:e>" + cell.word + "</m:e>"
			p.math += "<mtd>" + cell.math + "</mtd>"
		}
		p.word += "</m:mr>"
		p.math += "</mtr>"
	}
	return part{p.word + "</m:m>", p.math + "</mtable>"}
}

// phantom is not shown, but keeps its place.
func phantom(content part) part {
	return element("phant", `<m:phantPr><m:show m:val="0"/></m:phantPr>`, "mphantom", argument{"e", content})
}

func overline(content part) part {
	return part{element("acc", "<m:accPr><m:chr m:val=\"\u0304\"/></m:accPr>", "", argument{"e", content}).word, "<mover><mrow>" + content.math + "</mrow><mo>\u00AF</mo></mover>"}
}

// Equations returns equations with the text that they have after extraction, so that the
// tests of both formats compare the same list.
func Equations() []Equation {
	T := typed
	half, square := frac(T("1"), T("2")), sup(T("x"), T("2"))
	carbon := leading(T("6"), T("14"), T("C"))
	sine, limes := function(T("sin"), T("x")), limit(T("lim"), T("n → ∞"))
	cells := matrix([]part{T("1"), T("2")}, []part{T("3"), T("4")})
	var all []Equation
	add := func(text string, parts ...part) {
		p := row(parts...)
		all = append(all, Equation{Text: text, Word: p.word, MathML: p.math})
	}

	// Fractions.
	add("1/2", half)
	add("(1+2)/3", frac(T("1 + 2"), T("3")))
	add("1/(2a)", frac(T("1"), T("2 a")))
	add("(2a)/3", frac(T("2 a"), T("3")))
	add("(1/2)/3", frac(half, T("3")))
	add("3/(1/2)", frac(T("3"), half))
	add("-1/2", frac(T("- 1"), T("2")))
	add("3.5/1,000", frac(T("3.5"), T("1,000")))
	add("5%/2", frac(T("5 %"), T("2")))
	add("dy/dx", frac(T("d y"), T("d x")))
	add("n!/k!", frac(T("n !"), T("k !")))
	add("1/f(x)", frac(T("1"), T("f ( x )")))
	add("1/(a(b+c))", frac(T("1"), T("a ( b + c )")))
	add("n/H_2O", frac(T("n"), row(sub(T("H"), T("2")), T("O"))))
	add("m/s^2", frac(T("m"), sup(T("s"), T("2"))))
	add("-(a+b)/2", frac(T("- ( a + b )"), T("2")))
	add("(a+b)/2", frac(fences("", "", T("a + b")), T("2")))
	add("|a+b|/2", frac(fences("|", "|", T("a + b")), T("2")))
	add("x=(-b±√(b^2-4ac))/(2a)", T("x ="), frac(row(T("- b ±"), root(row(sup(T("b"), T("2")), T("- 4 a c")))), T("2 a")))
	// A fraction after a typed division sign.
	add("6÷(1/2)", T("6 ÷"), half)
	add("1/2÷(1/2)", half, T("÷"), half)
	add("6/(1/2)", T("6 /"), half)
	add("6÷((1+2)/3) a", T("6 ÷"), frac(T("1 + 2"), T("3")), T("a"))
	add("(a÷(1/2))/3", frac(row(T("a ÷"), half), T("3")))
	add("6÷(1/2)^2", T("6 ÷"), sup(half, T("2")))
	add("6÷(1/2)", T("6 ÷"), fences("(", ")", half))
	add("6·1/2", T("6 ·"), half)
	// Scripts.
	add("10^-6", sup(T("10"), T("- 6")))
	add("x^(n-1)", sup(T("x"), T("n - 1")))
	add("(2/3)^2", sup(frac(T("2"), T("3")), T("2")))
	add("(2^3)^2", sup(sup(T("2"), T("3")), T("2")))
	add("2^(3^2)", sup(T("2"), sup(T("3"), T("2"))))
	add("(x+2/3)^2", sup(row(T("x +"), frac(T("2"), T("3"))), T("2")))
	add("(1/2)_x", sub(half, T("x")))
	add("a_ij", sub(T("a"), T("i j")))
	add("a_(1,2)", sub(T("a"), T("1 , 2")))
	add("x_i^2", scripts(T("x"), T("i"), T("2")))
	add("(1 2; 3 4)^T", sup(cells, T("T")))
	add("2(a+b)", T("2"), overline(T("a + b")))
	add("e^sin x", sup(T("e"), sine))
	// Roots.
	add("√27", root(T("27")))
	add("√(x+1)", root(T("x + 1")))
	add("√_3 27", rootOf(T("3"), T("27")))
	add("3√27", T("3"), root(T("27")))
	add("√2 a", root(T("2")), T("a"))
	add("√2 √3", root(T("2")), root(T("3")))
	add("√_3 27 √_3 27", rootOf(T("3"), T("27")), rootOf(T("3"), T("27")))
	add("x^2 ∫_i^n i", square, nary("∫", T("i"), T("n"), T("i")))
	add("1/2 |x|", half, fences("|", "|", T("x")))
	add("a√b", T("a"), root(T("b")))
	add("log_2√8", sub(T("log"), T("2")), root(T("8")))
	add("1/2 √3", half, root(T("3")))
	add("1/(2√3)", frac(T("1"), row(T("2"), root(T("3")))))
	add("x^2 √3", square, root(T("3")))
	add("√(2a)", root(T("2 a")))
	add("√3 (a-3)", root(T("3")), T("( a - 3 )"))
	add("a c", T("a"), phantom(T("b")), T("c"))
	add("1 2", T("1"), phantom(T("9")), T("2"))
	add("a+c", T("a +"), phantom(T("b")), T("c"))
	add("2", frac(phantom(T("a + b")), T("2")))
	add("2", frac(T("2"), phantom(T("a + b"))))
	prime, degree := T("′"), T("°")
	add("f′(x)", sup(T("f"), prime), T("( x )"))
	add("f′g+fg′", sup(T("f"), prime), T("g + f"), sup(T("g"), prime))
	add("f′′(x)", sup(T("f"), T("′ ′")), T("( x )"))
	add("f″(x)/2", frac(row(sup(T("f"), T("″")), T("( x )")), T("2")))
	add("f'(x)", sup(T("f"), T("'")), T("( x )"))
	add("y‴+y’", sup(T("y"), T("‴")), T("+"), sup(T("y"), T("’")))
	add("(fg)′", sup(fences("(", ")", T("f g")), prime))
	add("(1/2)′", sup(half, prime))
	add("(x^2)′", sup(square, prime))
	add("(√x)′", sup(root(T("x")), prime))
	add("x′^2", sup(sup(T("x"), prime), T("2")))
	add("∑_k′ x", nary("∑", T("k"), prime, T("x")))
	add("f′√2", sup(T("f"), prime), root(T("2")))
	add("20°/2", frac(row(T("20"), sup(part{}, degree)), T("2")))
	add("a ′x", T("a"), leading(part{}, prime, T("x")))
	ring := T("∘") // the degree sign of LaTeX
	add("90∘", sup(T("90"), ring))
	add("20∘C", sup(T("20"), ring), T("C"))
	add("20∘/2", frac(row(T("20"), sup(part{}, ring)), T("2")))
	add("T_0∘", scripts(T("T"), T("0"), ring))
	add("(x^2)∘", sup(square, ring))
	add("90∘ _6^14C", sup(T("90"), ring), carbon)
	add("a ∘x", T("a"), leading(part{}, ring, T("x")))
	add("f^(∘n)", sup(T("f"), T("∘ n")))
	add("f∘g", T("f ∘ g"))
	add("2 lim n→∞ x", T("2"), limes, T("x"))
	add("x+1 max n x", T("x + 1"), limit(T("max"), T("n")), T("x"))
	add("2x n y", T("2"), limit(T("x"), T("n")), T("y"))
	add("x=lim n→∞ n", T("x ="), limes, T("n"))
	add("20°C", sup(T("20"), degree), T("C"))
	add("sin 30°", function(T("sin"), sup(T("30"), degree)))
	add("5°/2", frac(sup(T("5"), degree), T("2")))
	add("x_1′y", scripts(T("x"), T("1"), prime), T("y"))
	add("T_0°", scripts(T("T"), T("0"), degree))
	add("f^(′2)", sup(T("f"), T("′ 2")))
	add("f^(n′)", sup(T("f"), row(T("( "), sup(T("n"), prime), T(")"))))
	add("x^°°", sup(T("x"), T("° °")))
	add("2√_3 8", T("2"), rootOf(T("3"), T("8")))
	add("√_(n+1) x", rootOf(T("n + 1"), T("x")))
	add("√_3 (x+1)", rootOf(T("3"), T("x + 1")))
	add("2√_5 32", T("2"), rootOf(T("5"), T("32")))
	add("√_n (a+b)", rootOf(T("n"), T("a + b")))
	add("√_(1,2) x", rootOf(T("1 , 2"), T("x")))
	add("√_3 (√y)", rootOf(T("3"), root(T("y"))))
	add("(√_3 x)^2", sup(rootOf(T("3"), T("x")), T("2")))
	// A space keeps the next term out of a part.
	add("1 1/2", T("1"), half)
	add("x^k a", sup(T("x"), T("k")), T("a"))
	add("1/a b", frac(T("1"), T("a")), T("b"))
	add("x^2 (a+b)", square, T("( a + b )"))
	add("x_i y", sub(T("x"), T("i")), T("y"))
	add("H_2O", sub(T("H"), T("2")), T("O"))
	add("log_2 8", sub(T("log"), T("2")), T("8"))
	add("x^2+1", square, T("+ 1"))
	add("(x^2,1/2)", T("("), square, T(","), half, T(")"))
	add("1/2 %", half, T("%"))
	add("10^2 %", sup(T("10"), T("2")), T("%"))
	add("10^2%", sup(T("10"), T("2 %")))
	// Leading scripts.
	add("_6^14C", carbon)
	add("3 _6^14C", T("3"), carbon)
	add("(x) _6^14C", fences("(", ")", T("x")), carbon)
	add("x^2 _6^14C", square, carbon)
	add("x_i _6^14C", sub(T("x"), T("i")), carbon)
	add("1/2 _6^14C", half, carbon)
	add("sin x _6^14C", sine, carbon)
	add("+_6^14C", T("+"), carbon)
	// Functions.
	add("sin θ", function(T("sin"), T("θ")))
	add("(sin θ)/2", frac(function(T("sin"), T("θ")), T("2")))
	add("sin (θ/2)", function(T("sin"), frac(T("θ"), T("2"))))
	add("1/sin 2θ", frac(T("1"), function(T("sin"), T("2 θ"))))
	add("sin x dx", sine, T("d x"))
	add("sin x 2", sine, T("2"))
	add("sin x (y+1)", sine, fences("(", ")", T("y + 1")))
	add("sin x √y", sine, root(T("y")))
	add("sin x √_3 y", sine, rootOf(T("3"), T("y")))
	add("sin x |y|", sine, fences("|", "|", T("y")))
	add("sin x ∑_i^n i", sine, nary("∑", T("i"), T("n"), T("i")))
	add("sin x cos y", sine, function(T("cos"), T("y")))
	add("sin (1/2) y", function(T("sin"), half), T("y"))
	add("sin x+1", sine, T("+ 1"))
	add("sin x=y", sine, T("= y"))
	add("|sin x|y", fences("|", "|", sine), T("y"))
	add("(sin x)/2 y", frac(sine, T("2")), T("y"))
	// Limits.
	add("lim n→∞ a", limes, T("a"))
	add("lim n→∞ a_n", limes, sub(T("a"), T("n")))
	add("lim n→∞ -n", limes, T("- n"))
	add("lim n→∞ √n", limes, root(T("n")))
	add("lim n→∞ |a|", limes, fences("|", "|", T("a")))
	add("lim n→∞ ∑_(k=1)^n a_k", limes, nary("∑", T("k = 1"), T("n"), sub(T("a"), T("k"))))
	add("lim n→∞ 1/n", limes, frac(T("1"), T("n")))
	add("lim n→∞=e", limes, T("= e"))
	add("(lim n→∞ a)/b", frac(row(limes, T("a")), T("b")))
	// Sums and matrices.
	add("∑_(k=0)^n x", nary("∑", T("k = 0"), T("n"), T("x")))
	add("∑_i^(n+1) 1/i", nary("∑", T("i"), T("n + 1"), frac(T("1"), T("i"))))
	add("∫_0^1 sin x dx", nary("∫", T("0"), T("1"), row(sine, T("d x"))))
	add("[1 2; 3 4]", fences("[", "]", cells))
	return all
}
