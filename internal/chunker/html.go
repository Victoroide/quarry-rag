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
	htmlCommentRe = regexp.MustCompile(`(?s)<!--.*?-->`)
	htmlScriptRe  = regexp.MustCompile(`(?is)<script\b[^>]*>.*?</script\s*>`)
	htmlStyleRe   = regexp.MustCompile(`(?is)<style\b[^>]*>.*?</style\s*>`)

	htmlDeclarationRe = regexp.MustCompile(`(?i)^<(?:!doctype\s+html|html)[\s>]`)
	xmlDeclarationRe  = regexp.MustCompile(`(?i)^(?:<\?xml[\s-][^>]*\?>\s*)+`)

	// htmlConditionRe matches the marks around text that Word writes for some browsers.
	// All others show the text and skip the marks, as they skip a comment.
	htmlConditionRe = regexp.MustCompile(`(?i)<!\[(?:if\s[^>]*|endif\s*)\]>`)
	// htmlPrologRe matches a doctype, with the entities that an XHTML page can declare in
	// it, and the XML declarations and namespaces, up to the ">" at which a browser ends them.
	htmlPrologRe = regexp.MustCompile(`(?i)<!doctype\s[^<>\[]*\[(?:\s|<![^<>]*>)*\]\s*>|<!doctype\s[^>]*>|<\?xml[\s:-][^>]*>`)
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

// htmlSectionNames are further elements that a browser shows as a block of their own.
// Their names also occur as words in angle brackets.
const htmlSectionNames = `
address aside blockquote caption center details dialog dl fieldset figcaption figure form hgroup legend main menu nav
optgroup pre search summary title`

// htmlCommonNames are the elements that show without a closing tag that s is HTML.
const htmlCommonNames = `
p div span br li ul ol table tr td th h1 h2 h3 h4 h5 h6 a b i em strong html body head title script style`

var (
	htmlCommon   = nameSet(strings.Fields(htmlCommonNames))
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

// looksLikeHTML reports whether s holds the closing tag of any element or the opening
// tag of a common one. If page is set, s declares itself as HTML.
func looksLikeHTML(s string, page bool) bool {
	for loc := range elements(s, page) {
		name, closing := tagName(s[loc[0]:loc[1]])
		if closing && !strings.ContainsAny(name, "-:") || htmlCommon[name] {
			return true
		}
	}
	return false
}

// stripHTML removes HTML markup and decodes entities in text that holds markup.
// Text that does not declare itself as HTML keeps its Markdown code and the tags
// that isMarkup does not recognize, such as type parameters.
func stripHTML(s string) string { return stripMarkup(s, false) }

// stripMarkup is stripHTML for the text of a page or, if extracted is set, of a Word or
// PDF file, in which only tags are removed.
func stripMarkup(s string, extracted bool) string {
	page := declaresHTML(s)
	if !looksLikeHTML(s, page) {
		return s
	}
	if page {
		return stripPage(s, extracted)
	}
	masked := maskCode(s)
	text := removeHidden(masked, page, extracted)
	contents := readContents(text, false, extracted)
	if masked == s {
		return html.UnescapeString(replaceElements(text, contents, func(tag string) bool { return isMarkup(tag, contents.closing) }))
	}
	text = replaceElements(text, contents, func(tag string) bool {
		// "<" ends a tag, also when it is hidden in code.
		return !strings.Contains(tag, codeLess) && isMarkup(tag, contents.closing)
	})
	return unescapeAroundCode(text)
}

// PageText returns the text of an HTML page. The caller knows that s is one, so s need not
// declare itself as HTML.
func PageText(s string) string { return stripPage(s, false) }

func stripPage(s string, extracted bool) string {
	text := removeHidden(s, true, extracted)
	return html.UnescapeString(replaceElements(text, readContents(text, true, extracted), nil))
}

// replaceElements replaces what is seen in another way than as the text of its element,
// and then all tags. markup is that of replaceTags.
func replaceElements(s string, contents contents, markup func(tag string) bool) string {
	if contents.hidden {
		s = removeUnseen(s)
	}
	if contents.equations {
		s = writeEquations(s, markup)
	}
	if contents.lists {
		s = markListItems(s, markup)
	}
	var marks []int
	if contents.cells {
		marks = emptyCells(s, contents.inputs, markup)
	}
	return replaceTags(s, contents.closing, markup, marks)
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

// removeHidden removes what is markup but no tag, and the elements that hold code. A
// doctype outside a page can be what the text is about, so it stays there.
func removeHidden(s string, page, extracted bool) string {
	s = htmlCommentRe.ReplaceAllString(s, "")
	s = htmlScriptRe.ReplaceAllString(s, "")
	s = htmlStyleRe.ReplaceAllString(s, "")
	if extracted {
		return s
	}
	s = htmlConditionRe.ReplaceAllString(s, "")
	if page {
		s = htmlPrologRe.ReplaceAllString(s, "")
	}
	return s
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

// isHiddenInput reports whether tag is an input that no browser shows.
func isHiddenInput(tag string) bool {
	for name, value := range attributes(tag) {
		if name == "type" {
			return strings.EqualFold(value.value(), "hidden")
		}
	}
	return false
}

// emptyCells returns the end of the opening tag of each empty table cell that a cell with
// text follows in its row. replaceTags writes "|" there, so the later values do not move
// to the column before. A dash could be read as a range or a minus sign. s is not changed
// here: a mark removes the white space behind it, and a line break in that white space
// decides whether a later "<" starts a tag in a Markdown quote. inputs tells that a hidden
// input leaves its cell empty.
func emptyCells(s string, inputs bool, markup func(tag string) bool) []int {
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
	for loc := range elements(s, markup == nil) {
		tag := s[loc[0]:loc[1]]
		if markup != nil && !markup(tag) {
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
			if !closing && (!inputs || !isHiddenInput(tag)) {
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
	slices.Sort(marks) // the cells around a table are marked after those in it
	return marks
}

// replaceTags replaces the tags that markup accepts, or all tags of a document that
// declares itself as HTML if markup is nil, by what keeps the text on both
// sides apart: line breaks for the tag of a block or line break, a space for a cell
// tag, a paragraph break for the tag of a section, and else the tagSeparator. All
// tags are found in the text as it was. If some were replaced earlier, an unfinished
// tag such as "a <b" would then reach a ">" in a later element, and a "<" after a line
// break could join a Markdown quote. closed holds the names of the closing tags. marks
// are the ends of the tags behind which a "|" replaces the white space.
func replaceTags(s string, closed map[string]bool, markup func(tag string) bool, marks []int) string {
	var b strings.Builder
	last := 0
	script := byte(0) // '^' or '_' where a script starts, ' ' where one ends
	control := false  // a button, label or field of a form starts or ends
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
	marked := false // a "|" starts the next text
	until := func(end int) string {
		text := s[last:end]
		if marked {
			text, marked = "|"+strings.TrimLeftFunc(text, unicode.IsSpace), false // blank lines would split the row
		}
		return text
	}
	for loc := range elements(s, markup == nil) {
		tag := s[loc[0]:loc[1]]
		if markup != nil && !markup(tag) {
			continue
		}
		write(until(loc[0]))
		last = loc[1]
		if len(marks) > 0 && marks[0] == last {
			marked, marks = true, marks[1:]
		}
		name, closing := tagName(tag)
		switch name {
		case "p", "div", "li", "tr", "h1", "h2", "h3", "h4", "h5", "h6", "table", "ul", "ol", "section", "article",
			"header", "footer":
			write("\n\n")
		case "br":
			write("\n")
		case "td", "th", "dt", "dd", "option":
			write(" ")
		case "hr":
			section = true
		case "button", "label", "select", "textarea":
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
	write(until(len(s)))
	return b.String()
}

// tagSeparator returns what keeps after apart from before where a script or a
// control starts or ends. The marks of scripts are those of the Word extractors: "^"
// before a superscript that starts with a digit or sign after any visible character,
// and "_" before such a subscript after a digit, so H2O and 1st keep their written
// form. Where a script ends, a space separates two digits. Where a control starts or
// ends, a space separates two words, but not a word from punctuation.
func tagSeparator(script byte, control bool, before, after string) string {
	last, first := lastRune(before), firstRune(after)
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

const longestEntity = 40 // more bytes than any named entity has

func firstRune(s string) rune {
	r, _ := utf8.DecodeRuneInString(html.UnescapeString(s[:min(len(s), longestEntity)]))
	return r
}

func lastRune(s string) rune {
	r, _ := utf8.DecodeLastRuneInString(html.UnescapeString(s[max(0, len(s)-longestEntity):]))
	return r
}

// tagName returns the lower-case name of tag and whether it is a closing tag.
func tagName(tag string) (name string, closing bool) {
	name, closing = strings.CutPrefix(tag[1:], "/")
	return strings.ToLower(name[:strings.IndexAny(name, htmlSpace+"/>")]), closing
}

// elements yields the start and end of each element tag in s, without a list of all. If
// page is set, s declares itself as HTML.
func elements(s string, page bool) iter.Seq[[2]int] {
	return func(yield func([2]int) bool) {
		last := 0 // end of the last tag that holds a line break
		for at := 0; ; {
			n := strings.IndexByte(s[at:], '<')
			if n < 0 {
				return
			}
			var end, stop int
			if page {
				end, stop = readPageTag(s, at+n)
			} else {
				end, stop = readTag(s, at+n, nil)
				if end >= 0 && isQuotedName(s, at+n, end, last) {
					end, stop = -1, end
				}
			}
			if end >= 0 && strings.Contains(s[at+n:end], "\n") {
				last = end
			}
			if end >= 0 && !yield([2]int{at + n, end}) {
				return
			}
			if at = end; end < 0 {
				at = stop
			}
		}
	}
}

// contents tells what the tags of a text name.
type contents struct {
	closing   map[string]bool // lower-case names of the closing tags
	hidden    bool            // an element of a page that is not seen
	cells     bool
	inputs    bool // a cell with only a hidden input counts as empty
	lists     bool // an ordered list
	equations bool
}

func readContents(s string, page, extracted bool) contents {
	c := contents{closing: map[string]bool{}, inputs: !extracted}
	for loc := range elements(s, page) {
		tag := s[loc[0]:loc[1]]
		name, closing := tagName(tag)
		if closing {
			c.closing[name] = true
			continue
		}
		switch name {
		case "td", "th":
			c.cells = true
		case "ol":
			c.lists = !extracted
		case "math", "m:math", "mml:math":
			c.equations = !extracted
		}
		c.hidden = c.hidden || page && !extracted && hidesText(hidingOf(name, tag))
	}
	return c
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
