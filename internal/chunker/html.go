package chunker

import (
	"html"
	"regexp"
	"strings"
	"unicode"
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

var htmlElements = nameSet(strings.Fields(htmlElementNames))

func nameSet(names []string) map[string]bool {
	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	return set
}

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
	for _, pass := range []struct {
		tag  *regexp.Regexp
		with string
	}{{htmlBlockTagRe, "\n\n"}, {htmlBreakTagRe, "\n"}, {htmlElementRe, ""}} {
		s = pass.tag.ReplaceAllStringFunc(s, func(tag string) string {
			if markup(tag) {
				return pass.with
			}
			return tag
		})
	}
	return s
}

// closingNames returns the lower-case names of the closing tags in s.
func closingNames(s string) map[string]bool {
	names := map[string]bool{}
	for _, m := range htmlClosingNameRe.FindAllStringSubmatch(s, -1) {
		names[strings.ToLower(m[1])] = true
	}
	return names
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
