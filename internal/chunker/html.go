package chunker

import (
	"html"
	"iter"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	htmlClosingTagRe = regexp.MustCompile(`(?i)</[a-z][a-z0-9]*\s*>`)
	htmlOpeningTagRe = regexp.MustCompile(`(?i)<(?:p|div|span|br|li|ul|ol|table|tr|td|th|h[1-6]|a|b|i|em|strong|html|body|head|title|script|style)\b[^<>]*>`)
	htmlCommentRe    = regexp.MustCompile(`(?s)<!--.*?-->`)
	htmlScriptRe     = regexp.MustCompile(`(?is)<script\b[^>]*>.*?</script\s*>`)
	htmlStyleRe      = regexp.MustCompile(`(?is)<style\b[^>]*>.*?</style\s*>`)
	htmlBlockTagRe   = regexp.MustCompile(`(?i)</?(?:p|div|li|tr|h[1-6]|table|ul|ol|section|article|header|footer)(?:\s[^<>]*)?/?>`)
	htmlBreakTagRe   = regexp.MustCompile(`(?i)</?br(?:\s[^<>]*)?/?>`)
	htmlElementRe    = regexp.MustCompile(`</?[A-Za-z][A-Za-z0-9:-]*(?:\s[^<>]*)?/?>`)

	htmlDeclarationRe = regexp.MustCompile(`(?i)^<(?:!doctype\s+html|html)[\s>]`)
	xmlDeclarationRe  = regexp.MustCompile(`(?i)^<\?xml\s[^>]*\?>`)
	htmlClosingNameRe = regexp.MustCompile(`</([A-Za-z][A-Za-z0-9:-]*)(?:\s[^<>]*)?/?>`)
)

// htmlElementNames are the 115 elements and the 29 obsolete elements of the HTML
// Living Standard of 18 December 2026.
const htmlElementNames = `
a abbr address area article aside audio b base bdi bdo blockquote body br button canvas caption cite code col
colgroup data datalist dd del details dfn dialog div dl dt em embed fieldset figcaption figure footer form h1 h2 h3
h4 h5 h6 head header hgroup hr html i iframe img input ins kbd label legend li link main map mark math menu meta
meter nav noscript object ol optgroup option output p picture pre progress q rp rt ruby s samp script search section
select selectedcontent slot small source span strong style sub summary sup svg table tbody td template textarea tfoot
th thead time title tr track u ul var video wbr
acronym applet basefont bgsound big blink center dir font frame frameset isindex keygen listing marquee menuitem
multicol nextid nobr noembed noframes param plaintext rb rtc spacer strike tt xmp`

// htmlSectionNames are elements that a browser shows as a block of their own and
// that the block pass does not read.
const htmlSectionNames = `
address aside blockquote caption center details dialog dl fieldset figcaption figure form hgroup legend main menu nav
optgroup pre search summary title`

var (
	htmlElements = nameSet(strings.Fields(htmlElementNames))
	htmlSections = nameSet(strings.Fields(htmlSectionNames))
)

func nameSet(names []string) map[string]bool {
	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	return set
}

const htmlSpace = "\t\n\f\r "

// Noncharacters that stand for "<" and "&" in code while markup is removed.
const (
	codeLess         = "\uFDD0"
	codeAmpersand    = "\uFDD2"
	codePlaceholders = codeLess + codeAmpersand
)

func looksLikeHTML(s string) bool {
	return htmlClosingTagRe.MatchString(s) || htmlOpeningTagRe.MatchString(s)
}

// stripHTML removes HTML markup and decodes entities in text that holds markup.
// Text that does not declare itself as HTML keeps its Markdown code and the tags
// that isMarkup does not recognize, such as type parameters.
func stripHTML(s string) string {
	if !looksLikeHTML(s) {
		return s
	}
	if declaresHTML(s) {
		return html.UnescapeString(replaceTags(removeHidden(s), func(string) bool { return true }))
	}
	masked := maskCode(s)
	text := removeHidden(masked)
	closing := closingNames(text)
	if masked == s {
		return html.UnescapeString(replaceTags(text, func(tag string) bool { return isMarkup(tag, closing) }))
	}
	text = replaceTags(text, func(tag string) bool {
		// "<" ends a tag, also when it is hidden in code.
		return !strings.Contains(tag, codeLess) && isMarkup(tag, closing)
	})
	return unescapeAroundCode(text)
}

// declaresHTML reports whether s starts with an HTML doctype or an html element,
// after an optional byte order mark, XML declaration and comments.
func declaresHTML(s string) bool {
	s = strings.TrimLeftFunc(strings.TrimPrefix(s, "\uFEFF"), unicode.IsSpace)
	s = strings.TrimLeftFunc(s[len(xmlDeclarationRe.FindString(s)):], unicode.IsSpace)
	for strings.HasPrefix(s, "<!--") {
		_, rest, closed := strings.Cut(s[len("<!--"):], "-->")
		if !closed {
			return false
		}
		s = strings.TrimLeftFunc(rest, unicode.IsSpace)
	}
	return htmlDeclarationRe.MatchString(s)
}

func removeHidden(s string) string {
	s = htmlCommentRe.ReplaceAllString(s, "")
	s = htmlScriptRe.ReplaceAllString(s, "")
	return htmlStyleRe.ReplaceAllString(s, "")
}

// replaceTags replaces the tags that markup accepts. The passes stay separate: a
// tag interrupted by another tag is complete only after the earlier pass.
func replaceTags(s string, markup func(tag string) bool) string {
	s = markEmptyCells(s, markup)
	for _, pass := range []struct {
		tag  *regexp.Regexp
		with string
	}{{htmlBlockTagRe, "\n\n"}, {htmlBreakTagRe, "\n"}} {
		s = pass.tag.ReplaceAllStringFunc(s, func(tag string) string {
			if markup(tag) {
				return pass.with
			}
			return tag
		})
	}
	return removeElements(s, markup)
}

// cellContent is what a table cell or a table holds, from least to most.
type cellContent uint8

const (
	cellEmpty cellContent = iota
	cellEmbedded
	cellText
)

// tableRow is the state of a table while its tags are read.
type tableRow struct {
	cell    int         // end of the opening tag of the open cell, or zero
	content cellContent // of the open cell
	empty   []int       // empty cells since the last text of the row
	table   cellContent // of the whole table
}

func (r *tableRow) closeCell() {
	if r.cell > 0 && r.content == cellEmpty {
		r.empty = append(r.empty, r.cell)
	}
	r.cell, r.content = 0, cellEmpty
}

// add records content and returns the empty cells that it shows to be followed by
// text in their row.
func (r *tableRow) add(content cellContent) []int {
	r.table = max(r.table, content)
	if r.cell == 0 {
		return nil
	}
	r.content = max(r.content, content)
	if content != cellText {
		return nil
	}
	followed := r.empty
	r.empty = nil
	return followed
}

// markEmptyCells writes "|" into each empty table cell that a cell with text follows
// in its row, so the later values do not move to the column before. A dash could be
// read as a range or a minus sign.
func markEmptyCells(s string, markup func(tag string) bool) string {
	var marks []int
	var row tableRow
	var outer []tableRow // the rows around a table in a cell
	closeTable := func() {
		content := row.table
		row = outer[len(outer)-1]
		outer = outer[:len(outer)-1]
		marks = append(marks, row.add(content)...)
	}
	last := 0
	for loc := range elements(s) {
		tag := s[loc[0]:loc[1]]
		if !markup(tag) {
			continue
		}
		if strings.TrimSpace(html.UnescapeString(s[last:loc[0]])) != "" {
			marks = append(marks, row.add(cellText)...)
		}
		last = loc[1]
		name, closing := tagName(tag)
		switch name {
		case "td", "th":
			row.closeCell()
			if !closing {
				row.cell = loc[1]
			}
		case "table":
			switch {
			case !closing:
				outer = append(outer, row)
				row = tableRow{}
			case len(outer) > 0:
				closeTable()
			default:
				row = tableRow{}
			}
		case "tr", "thead", "tbody", "tfoot":
			row = tableRow{table: row.table} // a row ends
		case "img", "svg", "picture", "video", "audio", "canvas", "iframe", "object", "embed", "input":
			if !closing {
				row.add(cellEmbedded)
			}
		}
	}
	if strings.TrimSpace(html.UnescapeString(s[last:])) != "" {
		marks = append(marks, row.add(cellText)...)
	}
	for len(outer) > 0 {
		closeTable()
	}
	if len(marks) == 0 {
		return s
	}
	slices.Sort(marks) // the cells around a table are marked after those in it
	var b strings.Builder
	last = 0
	for _, at := range marks {
		b.WriteString(s[last:at])
		b.WriteByte('|')
		last = len(s) - len(strings.TrimLeftFunc(s[at:], unicode.IsSpace)) // blank lines would split the row
	}
	b.WriteString(s[last:])
	return b.String()
}

// removeElements removes the remaining tags and writes what keeps the text on both
// sides apart: a space for a cell tag, a paragraph break for the tag of a section,
// and else the tagSeparator. These tags have no earlier pass, because an unfinished
// tag such as "a <b" would then reach a ">" in a later element.
func removeElements(s string, markup func(tag string) bool) string {
	closed := closingNames(s)
	var b strings.Builder
	last := 0
	script := byte(0) // '^' or '_' where a script starts, ' ' where one ends
	control := false  // a button or label starts or ends
	section := false  // a section started or ended since the last word
	words := false    // b holds a word
	breaks := 0       // line breaks in the white space at the end of b
	write := func(text string) {
		if text == "" {
			return
		}
		// text without its leading and then without its trailing white space
		rest := strings.TrimLeft(text, htmlSpace)
		word := strings.TrimRight(rest, htmlSpace)
		space := text[:len(text)-len(rest)]
		breaks += strings.Count(space, "\n")
		switch {
		case section && word != "":
			if words && breaks < 2 {
				b.WriteString(space + "\n\n")
				text = rest
			}
			section = false
		case script != 0 || control:
			b.WriteString(tagSeparator(script, control, b.String(), text))
		}
		script, control = 0, false
		b.WriteString(text)
		if word != "" {
			words = true
			breaks = strings.Count(rest[len(word):], "\n")
		}
	}
	for loc := range elements(s) {
		tag := s[loc[0]:loc[1]]
		if !markup(tag) {
			continue
		}
		write(s[last:loc[0]])
		last = loc[1]
		name, closing := tagName(tag)
		switch name {
		case "td", "th", "dt", "dd", "option":
			write(" ")
		case "hr":
			section = true
		case "button", "label":
			control = control || closed[name]
		case "sup", "sub":
			switch {
			case closing:
				script = ' '
			case script == '^' || script == '_': // the outer script decides
			case name == "sup":
				script = '^'
			default:
				script = '_'
			}
		default:
			// Without a closing tag, the name can be a word in angle brackets.
			section = section || htmlSections[name] && closed[name]
		}
	}
	write(s[last:])
	return b.String()
}

// tagSeparator returns what keeps after apart from before where a script or a
// control starts or ends. The marks of scripts are those of the Word extractors: "^"
// before a superscript that starts with a digit or sign after any visible character,
// and "_" before such a subscript after a digit, so H2O and 1st keep their written
// form. Where a script ends, a space separates two digits. Where a control starts or
// ends, a space separates two words, but not a word from punctuation.
func tagSeparator(script byte, control bool, before, after string) string {
	const longestEntity = 40 // more bytes than any named entity has
	last, _ := utf8.DecodeLastRuneInString(html.UnescapeString(before[max(0, len(before)-longestEntity):]))
	first, _ := utf8.DecodeRuneInString(html.UnescapeString(after[:min(len(after), longestEntity)]))
	digits := unicode.IsDigit(last) && unicode.IsDigit(first)
	starts := unicode.IsDigit(first) || strings.ContainsRune("+-\u2212\u00B1", first)
	visible := before != "" && !unicode.IsSpace(last)
	switch {
	case script == ' ' && digits,
		script == '^' && starts && visible && last != '^',
		script == '_' && starts && unicode.IsDigit(last):
		return string(script)
	case control && visible && !unicode.IsPunct(last) && !unicode.IsSpace(first) && !unicode.IsPunct(first):
		return " "
	}
	return ""
}

// tagName returns the lower-case name of tag and whether it is a closing tag.
func tagName(tag string) (name string, closing bool) {
	name, closing = strings.CutPrefix(tag[1:], "/")
	return strings.ToLower(name[:strings.IndexAny(name, htmlSpace+"/>")]), closing
}

// elements yields the start and end of each element tag in s, without a list of all.
func elements(s string) iter.Seq[[2]int] {
	return func(yield func([2]int) bool) {
		for at := 0; ; {
			loc := htmlElementRe.FindStringIndex(s[at:])
			if loc == nil {
				return
			}
			end := at + loc[1]
			if !yield([2]int{at + loc[0], end}) {
				return
			}
			at = end
		}
	}
}

// closingNames returns the lower-case names of the closing tags in s.
func closingNames(s string) map[string]bool {
	names := map[string]bool{}
	for {
		m := htmlClosingNameRe.FindStringSubmatchIndex(s)
		if m == nil {
			return names
		}
		names[strings.ToLower(s[m[2]:m[3]])] = true
		s = s[m[1]:]
	}
}

// isMarkup reports whether tag is markup rather than text in angle brackets: it
// closes an element, closes itself, has its closing tag in the text, or names an
// HTML element in all lower or all upper case.
func isMarkup(tag string, closing map[string]bool) bool {
	if strings.HasPrefix(tag, "</") || strings.HasSuffix(tag, "/>") {
		return true
	}
	name := tag[1:]
	if n := strings.IndexAny(name, "\t\n\f\r >"); n >= 0 {
		name = name[:n]
	}
	lower := strings.ToLower(name)
	return closing[lower] || htmlElements[lower] && (name == lower || name == strings.ToUpper(name))
}

// maskCode hides "<" and "&" in the code of s. Text that already holds a
// placeholder is returned unchanged, because it could not be restored.
func maskCode(s string) string {
	if strings.ContainsAny(s, codePlaceholders) {
		return s
	}
	mask := strings.NewReplacer("<", codeLess, "&", codeAmpersand)
	var b strings.Builder
	last := 0
	for _, r := range codeRegions(s) {
		b.WriteString(s[last:r.start])
		b.WriteString(mask.Replace(s[r.start:r.end]))
		last = r.end
	}
	b.WriteString(s[last:])
	return b.String()
}

// unescapeAroundCode decodes entities and restores the characters that maskCode
// hid. Entities are decoded between placeholders, so one that decodes to a
// placeholder character is not restored.
func unescapeAroundCode(s string) string {
	var b strings.Builder
	for {
		n := strings.IndexAny(s, codePlaceholders)
		if n < 0 {
			b.WriteString(html.UnescapeString(s))
			return b.String()
		}
		b.WriteString(html.UnescapeString(s[:n]))
		if strings.HasPrefix(s[n:], codeLess) {
			b.WriteByte('<')
		} else {
			b.WriteByte('&')
		}
		s = s[n+len(codeLess):]
	}
}
