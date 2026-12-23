package chunker

import (
	"html"
	"iter"
	"strings"
)

// attributeText is the value of an attribute as it is written. It keeps its braces, which
// are not HTML but code that sets the value later.
type attributeText string

func (t attributeText) value() string { return html.UnescapeString(string(t)) }

// attributes yields the lower-case name and the value of each attribute of an opening tag.
func attributes(tag string) iter.Seq2[string, attributeText] {
	return func(yield func(string, attributeText) bool) {
		rest := strings.TrimSuffix(tag, ">")
		n := strings.IndexAny(rest, htmlSpace+"/")
		if n < 0 {
			return
		}
		for rest = rest[n:]; ; {
			rest = strings.TrimLeft(rest, htmlSpace+"/")
			if rest == "" {
				return
			}
			n = strings.IndexAny(rest[1:], htmlSpace+"/=") + 1
			if n == 0 {
				n = len(rest)
			}
			name, value := strings.ToLower(rest[:n]), attributeText("")
			rest = strings.TrimLeft(rest[n:], htmlSpace)
			if after, ok := strings.CutPrefix(rest, "="); ok {
				value, rest = attributeValue(strings.TrimLeft(after, htmlSpace))
			}
			if !yield(name, value) {
				return
			}
		}
	}
}

// firstAttributes yields the attributes of an opening tag. Of two with one name, only the
// first counts.
func firstAttributes(tag string) iter.Seq2[string, attributeText] {
	return func(yield func(string, attributeText) bool) {
		seen := map[string]bool{}
		for name, value := range attributes(tag) {
			if seen[name] {
				continue
			}
			if seen[name] = true; !yield(name, value) {
				return
			}
		}
	}
}

// attributeValue cuts the value that s starts with.
func attributeValue(s string) (text attributeText, rest string) {
	if s != "" && (s[0] == '"' || s[0] == '\'') {
		value, rest, _ := strings.Cut(s[1:], s[:1])
		return attributeText(value), rest
	}
	n := strings.IndexAny(s, htmlSpace)
	if n < 0 {
		n = len(s)
	}
	return attributeText(s[:n]), s[n:]
}

// inlineStyle holds the properties of a style attribute that decide what is read. A
// property that is not set, or has a value that no browser knows, is empty.
type inlineStyle struct{ display, visibility, listType string }

func readStyle(style string) inlineStyle {
	var read inlineStyle
	important := map[string]bool{}
	for declaration := range declarations(style) {
		name, value, _ := strings.Cut(declaration, ":")
		name, value = strings.ToLower(strings.Trim(name, htmlSpace)), strings.ToLower(strings.Trim(value, htmlSpace))
		value, mark, marked := strings.Cut(value, "!")
		if value = strings.TrimRight(value, htmlSpace); marked && strings.TrimLeft(mark, htmlSpace) != "important" {
			continue
		}
		var target *string
		switch name {
		case "display":
			if value != "none" && !isDisplayValue(value) {
				continue
			}
			target = &read.display
		case "visibility":
			switch {
			case value == "hidden", value == "collapse", value == "visible", value == "initial":
			case value == "inherit", value == "unset", strings.HasPrefix(value, "revert"), strings.Contains(value, "("):
				value = "" // decided elsewhere
			default:
				continue
			}
			target = &read.visibility
		case "list-style", "list-style-type":
			if value = listStyleType(value); value == "" && name == "list-style" {
				value = listNone // it sets the type that it does not name to a bullet
			}
			if value == "" {
				continue
			}
			name, target = "list-style-type", &read.listType
		default:
			continue
		}
		if marked || !important[name] {
			*target, important[name] = value, marked
		}
	}
	return read
}

// declarations yields the parts between the semicolons of a style attribute that stand
// outside comments, quotes and brackets.
func declarations(style string) iter.Seq[string] {
	return func(yield func(string) bool) {
		var part strings.Builder
		quote, depth := byte(0), 0
		for i := 0; i < len(style); i++ {
			c := style[i]
			switch {
			case c == '\\' && i+1 < len(style):
				part.WriteByte(c)
				i++
				c = style[i]
			case quote != 0:
				if c == quote {
					quote = 0
				}
			case strings.HasPrefix(style[i:], "/*"):
				n := strings.Index(style[i+2:], "*/")
				if n < 0 {
					yield(part.String())
					return
				}
				i += n + 3
				c = ' '
			case c == '"' || c == '\'':
				quote = c
			case c == '(', c == '[', c == '{':
				depth++
			case c == ')', c == ']', c == '}':
				depth = max(0, depth-1)
			case c == ';' && depth == 0:
				if !yield(part.String()) {
					return
				}
				part.Reset()
				continue
			}
			part.WriteByte(c)
		}
		yield(part.String())
	}
}

// isDisplayValue reports whether value is a display that shows the element.
func isDisplayValue(value string) bool {
	for _, prefix := range []string{"block", "inline", "flex", "grid", "table", "contents", "flow", "list-item", "ruby", "math", "run-in", "-webkit-", "initial", "unset", "inherit", "revert"} {
		if strings.HasPrefix(value, prefix) {
			return true
		}
	}
	return strings.Contains(value, "(") // var(--name) has a value that is not known here
}

const listNone = "none" // a list style that shows no number

// listStyleType returns the kind that a value of list-style or list-style-type names,
// listNone for one without a number that is known here, or "" if it names none.
func listStyleType(value string) string {
	for _, word := range strings.Fields(value) {
		switch word {
		case "decimal":
			return "1"
		case "decimal-leading-zero":
			return "01"
		case "lower-alpha", "lower-latin":
			return "a"
		case "upper-alpha", "upper-latin":
			return "A"
		case "lower-roman":
			return "i"
		case "upper-roman":
			return "I"
		case "inside", "outside", "revert":
			continue
		}
		return listNone
	}
	return ""
}
