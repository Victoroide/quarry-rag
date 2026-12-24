package chunker

import (
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
)

// A step that reads a text again for each element makes the time grow much faster than the
// text.
func TestShownTextTakesLinearTime(t *testing.T) {
	const size = 30_000
	texts := map[int]map[string]string{size: shownTexts(size), 4 * size: shownTexts(4 * size), 16 * size: shownTexts(16 * size)}
	for name := range texts[size] {
		for _, page := range []string{"<!DOCTYPE html>", "<br>"} {
			linear, short, long := testutil.GrowsLinearlyInCPUTime(size, func(n int) {
				text := texts[n][name]
				require.NotPanics(t, func() { stripHTML(page + text); markEmptyColumns(text) })
			})
			require.True(t, linear, "%s in %s: %v, and %v for four times the text", name, page, short, long)
		}
	}
}

// shownTexts returns texts of about size bytes, by name.
func shownTexts(size int) map[string]string {
	repeat := func(unit string) string { return strings.Repeat(unit, size/len(unit)) }
	around := func(opening, inside, closing string) string {
		n := (size - len(inside)) / (len(opening) + len(closing))
		return strings.Repeat(opening, n) + inside + strings.Repeat(closing, n)
	}
	halves := func(first, second string) string {
		return strings.Repeat(first, size/2/len(first)) + strings.Repeat(second, size/2/len(second))
	}
	texts := map[string]string{
		"nested hidden":                "<nav>" + around("<b hidden>", "x", "</b>") + "</nav>",
		"nested hidden and siblings":   "<nav>" + halves("<b hidden>x</b>", "<b hidden>") + "x" + repeat("</b>"),
		"hidden in nested menus":       around("<nav><b hidden>x</b>", "x", "</nav>"),
		"hidden in unclosed menus":     "<i>" + repeat("<nav><b hidden>x</b>") + "</i>",
		"hidden before unclosed menus": "<nav>" + halves("<b hidden>x</b>", "<menu>") + "</nav>",
		"nested menus and content":     repeat("<nav><main hidden>"),
		"unclosed hidden":              "<nav>" + repeat("<b hidden>x") + "</nav>",
		"unclosed in closed":           "<nav>" + repeat("<i><b hidden>x</i>") + "</nav>",
		"end tags without a start":     halves("<b hidden>", "</i>"),
		"implied ends":                 halves("<p><button>", "<div>"),
		"hidden items":                 repeat("<li hidden>x"),
		"hidden on one line":           repeat("x<b hidden>x</b>"),
		"hidden after spaces":          repeat("<b hidden> </b> "),
		"long style":                   "<b style='" + repeat("display:none;") + "'>x</b>",
		"open comments in a style":     "<b style='" + repeat("/*") + "'>x</b>",
		"many attributes":              "<b " + repeat("a=1 ") + "hidden>x</b>",
		"nested lists":                 around("<ol><li>", "x", "</ol>"),
		"nested lists with long items": around("<ol type=i start=3888><li>", "x", "</ol>"),
		"nested reversed lists":        around("<ol reversed><li>", "x", "</ol>"),
		"unclosed lists":               halves("<ol><li>", "</ul>"),
		"list items":                   "<ol>" + repeat("<li>1"),
		"nested fractions":             "<math>" + around("<mfrac><mn>1</mn>", "<mn>1</mn>", "</mfrac>") + "</math>",
		"nested roots":                 "<math>" + around("<mroot>", "<mn>1</mn><mn>2</mn>", "</mroot>") + "</math>",
		"nested rows":                  "<math><mfrac>" + around("<mrow>", "<mn>1</mn>", "</mrow>") + "</mfrac></math>",
		"nested operators":             "<math><mfrac>" + strings.Repeat("<mo>", size/20) + strings.Repeat("&minus;", size/14) + strings.Repeat("</mo>", size/20),
		"nested names":                 "<math><mfrac>" + strings.Repeat("<mi>", size/20) + strings.Repeat("&minus;", size/14) + strings.Repeat("</mi>", size/20),
		"nested accents":               "<math>" + strings.Repeat("<mover><mi>x</mi>", size/60) + "<mo>" + strings.Repeat("&minus;", size/14) + "</mo>" + strings.Repeat("</mover>", size/60) + "</math>",
		"unclosed rows":                "<math>" + repeat("<mrow>") + "<mfrac>",
		"unclosed equations":           repeat("<math><mfrac><mn>1"),
		"end tags in an equation":      "<math><mfrac>" + halves("<mrow>", "</mtd>"),
		"many separators":              "<math><mfenced separators='" + strings.Repeat(";", size/2) + "'>" + strings.Repeat("<mn>1</mn>", size/20) + "</mfenced></math>",
		"brackets":                     "<math><mfrac>" + repeat("<mo>(</mo>") + "</mfrac></math>",
		"nested tables":                around("<table><tr><td>", "x", "</td></tr></table>"),
		"unclosed tables":              repeat("<table>"),
		"unclosed cells":               repeat("<td>"),
		"unclosed table rows":          repeat("<tr><td>"),
		"deep elements":                around("<div>", "x", "</div>"),
		"unclosed elements":            repeat("<span>"),
		"entities":                     repeat("&lt;b&gt;&amp;"),
		"entities without a semicolon": repeat("&amp"),
		"ampersands":                   repeat("&"),
		"long entity names":            repeat("&" + strings.Repeat("a", 30) + ";"),
		"numeric entities":             repeat("&#99999999999999999999;&#x1F600;"),
		"tags that are not closed":     repeat("<a "),
		"quotes that are not closed":   repeat("<a href='"),
		"less than signs":              repeat("<"),
		"end tags":                     repeat("</"),
		"comments that are not closed": repeat("<!--"),
		"scripts that are not closed":  repeat("<script>"),
		"styles that are not closed":   repeat("<style>"),
		"markup declarations":          repeat("<![CDATA["),
		"doctypes":                     repeat("<!doctype [<!a>"),
		"entities of a doctype":        "<!doctype html [" + repeat("<!doctype a>"),
		"conditions":                   repeat("<![if "),
		"XML declarations":             repeat("<?xml "),
		"tabs":                         repeat("\t"),
		"cells":                        "a\tb\tc\n" + repeat("a\t\tb\n"),
		"cells and code":               "a\tb\tc\n" + repeat("a\t\t`b`\n"),
	}
	for name, text := range texts {
		if len(text) > size+size/2 {
			texts[name] = text[:size]
		}
	}
	return texts
}
