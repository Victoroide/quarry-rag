package chunker

import (
	"strings"
	"testing"
	"unicode"

	"github.com/stretchr/testify/assert"

	"github.com/Victoroide/quarry-rag/internal/testutil"
)

func TestEquationsReadAsInWordFiles(t *testing.T) {
	mn := func(s string) string { return "<mn>" + s + "</mn>" }
	mi := func(s string) string { return "<mi>" + s + "</mi>" }
	mo := func(s string) string { return "<mo>" + s + "</mo>" }
	e := func(name string, parts ...string) string {
		return "<" + name + ">\n " + strings.Join(parts, "\n ") + "\n</" + name + ">"
	}
	half := e("mfrac", mn("1"), mn("2"))
	for _, tt := range []shownCase{
		{"fraction", mi("x") + mo("=") + half, "x=1/2"},
		{"number before a fraction", mn("1") + half, "1 1/2"},
		{"number after a fraction", half + mn("3"), "1/2 3"},
		{"sign before a fraction", mo("&minus;") + half, "\u22121/2"},
		{"sign in a fraction", e("mfrac", e("mrow", mo("-"), mn("1")), mn("2")), "-1/2"},
		{"sum over a number", e("mfrac", e("mrow", mn("1"), mo("+"), mn("2")), mn("3")), "(1+2)/3"},
		{"product below", e("mfrac", mn("1"), e("mrow", mn("2"), mi("a"))), "1/(2a)"},
		{"fraction over a number", e("mfrac", half, mn("3")), "(1/2)/3"},
		{"fraction below a number", e("mfrac", mn("3"), half), "3/(1/2)"},
		{"brackets of the page", e("mfrac", e("mrow", mo("("), mi("a"), mo("+"), mn("1"), mo(")")), mn("3")), "(a+1)/3"},
		{"fraction without a bar", "<mfrac linethickness='0'>" + mn("5") + mn("2") + "</mfrac>", "5 2"},
		{"empty numerator", mn("1") + e("mfrac", "<mrow></mrow>", mn("2")), "1 2"},
		{"power", e("msup", mn("10"), mn("6")), "10^6"},
		{"negative power", e("msup", mn("10"), e("mrow", mo("-"), mn("3"))), "10^-3"},
		{"power before a number", e("msup", mn("2"), mn("3")) + mn("5"), "2^3 5"},
		{"power of a sum", e("msup", mi("x"), e("mrow", mi("n"), mo("-"), mn("1"))), "x^(n-1)"},
		{"power of a fraction", e("msup", e("mfrac", mn("2"), mn("3")), mn("2")), "(2/3)^2"},
		{"power of a power", e("msup", e("msup", mn("2"), mn("3")), mn("2")), "(2^3)^2"},
		{"subscript", e("msub", mi("H"), mn("2")) + mi("O"), "H_2O"},
		{"subscript of a number", e("msub", mn("101"), mn("2")), "101_2"},
		{"both scripts", e("msubsup", mi("x"), mi("i"), mn("2")), "x_i^2"},
		{"leading scripts", e("mmultiscripts", mi("C"), mn("4"), "<none/>", "<mprescripts/>", mn("6"), mn("14")), "_6^14C_4"},
		{"root", mn("2") + e("msqrt", mn("3")) + mn("5"), "2√3 5"},
		{"root of a sum", e("msqrt", mi("x"), mo("+"), mn("1")), "√(x+1)"},
		{"root with a degree", mn("2") + e("mroot", mn("8"), mn("3")), "2√_3 8"},
		{"matrix", mo("[") + e("mtable", e("mtr", e("mtd", mn("1")), e("mtd", mn("2"))), e("mtr", e("mtd", mn("3")), e("mtd", mn("4")))) + mo("]"), "[1 2; 3 4]"},
		{"limits of a sum", e("munderover", mo("&sum;"), e("mrow", mi("k"), mo("="), mn("0")), mi("n")) + mi("x"), "∑_(k=0)^n x"},
		{"prime after other scripts", e("mmultiscripts", mi("x"), "<none/>", mn("2"), mi("n"), mo("&prime;")), "x^2_n^′"},
		{"prime with a subscript", e("mmultiscripts", mi("x"), mi("n"), mo("&prime;")) + mi("y"), "x_n′y"},
		{"prime before the base", e("mmultiscripts", mi("x"), "<mprescripts/>", "<none/>", mo("&prime;")), "′x"},
		{"primes on both sides of a power", e("mmultiscripts", e("msup", mi("x"), mn("2")), "<none/>", mo("&prime;"), "<mprescripts/>", mn("1"), mo("&prime;")), "_1′(x^2)′"},
		{"prime without a base", mn("5") + e("msup", mi(""), mo("&#x2032;")) + mn("3"), "5′3"},
		{"prime over a sum", e("mover", mo("&sum;"), mo("&prime;")) + mi("x"), "∑′ x"},
		{"many primes", e("msup", mi("x"), mo(strings.Repeat("&prime;", 50))), "x^" + strings.Repeat("′", 50)},
		{"limits of an integral", e("msubsup", mo("&int;"), mn("0"), mn("1")) + mi("f"), "∫_0^1 f"},
		{"limit", e("munder", mi("lim"), e("mrow", mi("n"), mo("→"), mi("∞"))) + mn("2"), "lim n→∞ 2"},
		{"number over a number", e("mover", mn("3"), mn("5")), "3 5"},
		{"accent", e("mover", mi("x"), mo("^")) + mn("3"), "x3"},
		{"fences", "<mfenced open='[' separators=';'>" + mn("1") + mn("2") + "</mfenced>", "[1;2)"},
		{"invisible times", half + mo("&InvisibleTimes;") + mn("3") + mo("&#x2063;") + mn("4"), "1/2 3 4"},
		{"function", mn("2") + mi("sin") + mo("&#x2061;") + mi("θ") + half, "2 sin θ 1/2"},
		{"space", mn("1") + "<mspace width='1em'/>" + mn("2"), "1 2"},
		{"text that is not shown", mn("1") + e("mphantom", mn("9")) + mn("2"), "1 2"},
		{"other notation", "<semantics>" + half + "<annotation encoding='application/x-tex'>\\frac{1}{2}</annotation></semantics>", "1/2"},
		{"signs of markup", mi("a") + mo("&lt;") + mo("<") + half, "a<<1/2"},
		{"signs like a tag", mi("a") + mo("<") + mi("b") + mo(">") + half, "a<b>1/2"},
		{"quadratic formula", mi("x") + mo("=") + e("mfrac", e("mrow", mo("-"), mi("b"), mo("±"), e("msqrt", e("msup", mi("b"), mn("2")), mo("-"), mn("4"), mi("a"), mi("c"))), e("mrow", mn("2"), mi("a"))), "x=(-b±√(b^2-4ac))/(2a)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			equation := "<math>" + tt.input + "</math>"
			assert.Equal(t, "The value "+tt.want+" is known.", chunkText(t, "<p>The value "+equation+" is known.</p>"))
			assert.Equal(t, "The value "+tt.want+" is known.", chunkText(t, "<!DOCTYPE html><p>The value "+equation+" is known.</p>")[len("<!DOCTYPE html>\n\n"):])
		})
	}
	testShown(t, "<!DOCTYPE html><p>", []shownCase{
		{"digits around", "Take 1<math>" + half + "</math><b>3</b> times", "Take 1 1/2 3 times"},
		{"XML prefix", "<m:math><m:mfrac><m:mn>1</m:mn><m:mn>2</m:mn></m:mfrac></m:math>", "1/2"},
		{"cut", "Take <math><mfrac><mn>1</mn><mn>2</mn>", "Take 1/2"},
		{"without an end", "<math><mfrac><mn>1</mn><mn>2</mn><p>Platform 4</p><p>Exit 2</p>", "1/2\n\nPlatform 4\n\nExit 2"},
		{"text without an end", "<math><mfrac><mn>1</mn><mtext>2<p>Platform 4</p>", "1/2\n\nPlatform 4"},
		{"only a row", "<math> <mi>x</mi> <mo>=</mo> <mn>5</mn> </math>", "x = 5"},
		{"text in the wrong place", "<math>one <mfrac>two <mn>1</mn><mn>2</mn></mfrac></math>", "one two 12"},
	})
}

// The extractor reads the same list from Word files.
func TestEquationsReadAsInTheSharedList(t *testing.T) {
	for _, equation := range testutil.Equations() {
		assert.Equal(t, "So "+equation.Text+".", chunkText(t, "<p>So <math>"+equation.MathML+"</math>.</p>"), equation.MathML)
	}
}

// The parentheses and the spaces are those of Word equations. T writes one element for
// each token.
func TestEquationPartsKeepTheirMeaning(t *testing.T) {
	T := func(tokens string) string {
		var b strings.Builder
		for _, token := range strings.Fields(tokens) {
			name := "mo"
			if r := firstRune(token); unicode.IsDigit(r) {
				name = "mn"
			} else if unicode.IsLetter(r) {
				name = "mi"
			}
			b.WriteString("<" + name + ">" + token + "</" + name + ">")
		}
		return b.String()
	}
	e := func(name string, parts ...string) string {
		return "<" + name + "><mrow>" + strings.Join(parts, "</mrow><mrow>") + "</mrow></" + name + ">"
	}
	frac := func(above, below string) string { return e("mfrac", above, below) }
	sup := func(base, script string) string { return e("msup", base, script) }
	sub := func(base, script string) string { return e("msub", base, script) }
	const apply = "<mo>&ApplyFunction;</mo>"
	matrix := e("mtable", e("mtr", T("1"), T("2")), e("mtr", T("3"), T("4")))
	for _, tt := range []shownCase{
		// The page holds the part together, so the line has to do it too.
		{"end of the base", sup(T("x +")+frac(T("2"), T("3")), T("2")), "(x+2/3)^2"},
		{"subscript of a fraction", sub(frac(T("1"), T("2")), T("x")), "(1/2)_x"},
		{"transposed matrix", sup(matrix, T("T")), "(1 2; 3 4)^T"},
		{"no visible fence", frac("<mfenced open='' close=''><mrow>"+T("a + b")+"</mrow></mfenced>", T("2")), "(a+b)/2"},
		{"one visible fence", frac(T("1"), "<mfenced open='' close='|'><mrow>"+T("a + b")+"</mrow></mfenced>"), "1/(a+b|)"},
		{"line over a sum", T("2") + e("mover", T("a + b"), "<mo>&macr;</mo>"), "2(a+b)"},
		{"function of a fraction", T("sin") + apply + frac(T("θ"), T("2")), "sin (θ/2)"},
		{"function of a fraction in a row", T("2 sin") + apply + frac(T("θ"), T("2")), "2 sin (θ/2)"},
		{"limit of a fraction", e("munder", T("lim"), T("n → 0")) + apply + frac(T("1"), T("n")), "lim n→0 1/n"},
		{"function over a number", frac(T("sin")+apply+T("θ"), T("2")), "(sin θ)/2"},
		{"sum after a function", frac(T("1"), T("sin")+apply+T("x + 1")), "1/(sin x+1)"},
		{"product", frac(T("1"), T("P")+sub(T("V"), T("2"))), "1/(PV_2)"},
		{"product with a sum", frac(T("1"), T("a ( b + c )")), "1/(a(b+c))"},
		{"two words", frac(T("1"), T("speed t")), "1/(speed t)"},
		{"list of indexes", sub(T("a"), T("1 , 2")), "a_(1,2)"},
		{"power of a root", sup(e("msqrt", T("x")), T("3")), "(√x)^3"},
		{"index that counts nothing", frac(T("n"), sub(T("V"), T("x"))+T("O")), "n/(V_x O)"},
		{"index one", frac(T("n"), sub(T("V"), T("1"))+T("O")), "n/(V_1O)"},
		{"fence that stays open", frac(T("1"), "<mfenced open='[' close=''>"+T("x")+"</mfenced>"), "1/([x)"},
		{"operator with a limit", frac(e("munder", T("∑"), T("i")), T("2")), "(∑_i)/2"},
		// One term needs nothing.
		{"numbers", frac(T("3.5"), T("1,000")), "3.5/1,000"},
		{"signed fences", frac(T("-")+"<mfenced><mrow>"+T("a + b")+"</mrow></mfenced>", T("2")), "-(a+b)/2"},
		{"index of a power", sub(sup(T("x"), T("2")), T("i")), "x^2_i"},
		{"function of a power", frac(T("1"), T("sin")+apply+sup(T("x"), T("2"))), "1/sin x^2"},
		{"unit", frac(T("5 %"), T("2")), "5%/2"},
		{"differentials", frac(T("d y"), T("d x")), "dy/dx"},
		{"factorials", frac(T("n !"), T("k !")), "n!/k!"},
		{"call", frac(T("1"), T("f ( x )")), "1/f(x)"},
		{"call with fences", frac(T("f")+"<mfenced>"+T("x")+"</mfenced>", T("2")), "f(x)/2"},
		{"applied call", frac(T("f")+apply+T("( x + 1 )"), T("2")), "f(x+1)/2"},
		{"applied call with fences", frac(T("f")+apply+"<mfenced><mrow>"+T("x + 1")+"</mrow></mfenced>", T("2")), "f(x+1)/2"},
		{"long name with brackets", frac(T("sin")+apply+T("( x + 1 )"), T("2")), "(sin (x+1))/2"},
		{"chemical formula", frac(T("n"), sub(T("H"), T("2"))+T("O")), "n/H_2O"},
		{"two letters", sub(T("a"), T("i j")), "a_ij"},
		{"functions", frac(T("1"), T("sin")+apply+T("2 θ")), "1/sin 2θ"},
		{"function in a script", sup(T("e"), T("sin")+apply+T("x")), "e^sin x"},
		{"function in a root", e("msqrt", T("sin")+apply+T("x")), "√sin x"},
		{"signed group", frac(T("- ( a + b )"), T("2")), "-(a+b)/2"},
		// A space keeps the next term out of the part.
		{"letter after a power", sup(T("x"), T("k")) + T("a"), "x^k a"},
		{"letter after a fraction", frac(T("1"), T("a")) + T("b"), "1/a b"},
		{"bracket after a power", sup(T("x"), T("2")) + T("( a + b )"), "x^2 (a+b)"},
		{"bracket after a fraction", frac(T("1"), T("2")) + "<mfenced>" + T("a") + "</mfenced>", "1/2 (a)"},
		{"letter after a subscript", sub(T("x"), T("i")) + T("y"), "x_i y"},
		{"bracket after a subscript", sub(T("x"), T("i")) + T("( t )"), "x_i(t)"},
		{"number after a subscript", sub(T("log"), T("2")) + T("8"), "log_2 8"},
		{"letter after a limit", e("munder", T("∑"), T("2")) + T("x"), "∑_2 x"},
		{"text after a click", "<maction>" + T("1") + T("2") + "</maction>" + sup(T("x"), T("2")), "1x^2"},
		{"other notation in a row", "<mrow>" + T("1") + "<annotation>one</annotation></mrow>", "1"},
		{"other notation first", "<semantics><annotation>half</annotation>" + frac(T("1"), T("2")) + "</semantics>", "1/2"},
		{"empty script", frac(T("1"), sub(T("x"), "<mspace/>")+T("y")), "1/(xy)"},
		{"letter after a count", sub(T("H"), T("2")) + T("O"), "H_2O"},
		{"letter after a root", e("msqrt", T("x")) + T("y"), "√x y"},
		{"operator after a power", sup(T("x"), T("2")) + T("+ 1 = y"), "x^2+1=y"},
		{"comma and closing bracket", T("(") + sup(T("x"), T("2")) + T(",") + frac(T("1"), T("2")) + T(")"), "(x^2,1/2)"},
		{"argument of one letter", T("sin") + apply + T("x y"), "sin x y"},
		{"argument of a number", T("sin") + apply + T("2 θ y"), "sin 2θ y"},
		{"argument that ends with a number", T("sin") + apply + T("2") + e("msqrt", T("y")), "sin 2 √y"},
		{"number before a bracket", T("sin") + apply + T("2 ( y )"), "sin 2 (y)"},
		{"argument with a subscript", T("sin") + apply + sub(T("x"), T("1")) + T("y"), "sin x_1 y"},
		{"argument of more than one term", T("sin") + apply + "<mrow>" + T("x + 1") + "</mrow>" + T("y"), "sin x+1 y"},
		{"fraction after a divisor", T("6 ÷") + sup(T("x"), T("2")) + frac(T("1"), T("2")), "6÷x^2 1/2"},
		{"argument with a sign", T("sin") + apply + T("- x y"), "sin -x y"},
		{"argument in brackets", T("sin") + apply + T("( ( x ) + 1 ) y"), "sin ((x)+1) y"},
		{"call before a letter", T("f") + apply + T("( x ) y"), "f(x) y"},
		{"empty argument", T("f") + apply + "<mrow></mrow>" + T("( x )"), "f(x)"},
		{"typed bars around a function", T("|") + T("sin") + apply + T("x | y"), "|sin x|y"},
		{"typed bars after a limit", e("munder", T("lim"), T("n → ∞")) + T("|") + sub(T("a"), T("n")) + T("|"), "lim n→∞ |a_n|"},
		{"typed sum after a function", T("sin") + apply + T("x ∑ y"), "sin x ∑y"},
		{"text over a sign", e("mover", T("="), T("def")) + T("b"), "= def b"},
		{"empty limit", e("munder", T("a"), "") + T("b"), "ab"},
		{"power without a base", T("10") + sup("", T("6")), "10^6"},
		{"power without a base after a limit", e("munder", T("lim"), T("n")) + sup("", T("6")), "lim n^6"},
		{"invisible times after a power", sup(T("x"), T("2")) + "<mo>&InvisibleTimes;</mo>" + T("y"), "x^2 y"},
		{"character without a width", sup(T("x"), T("2")) + "<mo>&#x200B;</mo><mi>&#x200B;y</mi>", "x^2 y"},
		{"division in another part", frac(T("6 ÷"), frac(T("1"), T("2"))), "(6÷)/(1/2)"},
		{"text with its own space", sup(T("x"), T("2")) + "<mtext>&nbsp;for all</mtext>", "x^2 for all"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, "So "+tt.want+".", chunkText(t, "<p>So <math>"+tt.input+"</math>.</p>"))
		})
	}
	power := "<math>" + sup(T("x"), T("2")) + "</math>"
	assert.Equal(t, "x^2 y", chunkText(t, "<p>"+power+"&#x200B;y</p>"))
	assert.Equal(t, "x^2 y x^2 y, x^2, (x^2)", chunkText(t, "<p>"+power+"y "+power+" <b>y</b>, "+power+", ("+power+")</p>"))
}

// Lists and equations keep every word, whatever their tags are, and digits of two parts
// do not become one number.
func FuzzListsAndEquationsKeepTheirText(f *testing.F) {
	pieces := []string{
		"SEEN", " ", "<math>", "</math>", "<mfrac>", "</mfrac>", "<mrow>", "</mrow>", "<mn>7", "</mn>", "<mi>SEEN</mi>", "<mo>-</mo>", "<mo>(", "</mo>",
		"<msup>", "</msup>", "<msub>", "</msub>", "<msqrt>", "</msqrt>", "<mroot>", "</mroot>", "<mtable>", "<mtr>", "<mtd>", "</mtable>",
		"<mfenced>", "</mfenced>", "<munderover>", "</munderover>", "<mmultiscripts>", "<mprescripts/>", "</mmultiscripts>", "<semantics>", "</semantics>",
		"<mtext>SEEN</mtext>", "<none/>", "<mo>&sum;</mo>", "<m:math>", "<mspace/>", "<p>", "</p>", "<ol>", "</ol>", "<li>", "</li>", "<ul type=a>",
		"</ul>", "<ol reversed>", "<ol type=i start=9>", "<li value=3>", "<b>", "</b>", "<table>", "<td>", "</table>", "&lt;", "\n", "<br>", "<!DOCTYPE html>",
	}
	f.Add([]byte{59, 2, 4, 8, 9, 8, 9, 5, 3})
	f.Add([]byte{59, 2, 20, 10, 4, 8, 9, 6, 11, 8, 9, 7, 5, 21, 3, 0})
	f.Add([]byte{59, 2, 20, 37, 37, 35})        // a root with three parts
	f.Add([]byte{59, 2, 4, 37, 35, 31, 6})      // the mark of leading scripts in a fraction
	f.Add([]byte{59, 2, 28, 37, 4, 39, 36, 35}) // a fraction with text only after its parts
	f.Add([]byte{42, 44, 0, 48, 44, 0, 44, 0, 43, 44, 0, 43})
	for i := range pieces {
		f.Add([]byte{59, 2, 14, byte(i), 8, 9, byte(i), 10, 15, 3, 42, 44, byte(i), 0})
		f.Add([]byte{40, 42, 44, byte(i), 2, 26, 8, 9, byte(i), 10, 27, 3, 0})
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64 {
			t.Skip()
		}
		var b strings.Builder
		for _, c := range data {
			b.WriteString(pieces[int(c)%len(pieces)])
		}
		input := b.String()
		got := stripHTML(input)
		for _, word := range []string{"SEEN", "7"} {
			if n, want := strings.Count(got, word), strings.Count(input, word); n < want {
				t.Fatalf("%d of %d %q\ninput %q\ngot   %q", n, want, word, input, got)
			}
		}
	})
}
