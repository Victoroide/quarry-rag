package chunker

import (
	"regexp"
	"strings"
)

// What counts as a tag in Markdown and plain text, so that "a <b" does not remove the
// text up to a later ">": after the name of the element, a tag holds only attributes,
// white space and a closing slash. Any attribute with a value in quotes or braces
// counts, and others count as follows.
//
//   - An element with a longer name: any attribute with a value. A name alone counts
//     beside a value, on a custom element, or if it is in htmlBareNames, has a hyphen or
//     starts with "#".
//   - An element with a name of one letter, which can also be a variable: only names in
//     htmlLinkNames, with a hyphen or of event handlers. Alone, a name counts only
//     beside a value in quotes, except for "hidden".
//
// In a document that declares itself as HTML, every text up to the next ">" counts too.
const (
	htmlBareNames = `allowfullscreen async autofocus autoplay border checked compact controls crossorigin default defer
disabled hidden inert loop multiple muted novalidate nowrap open readonly required reversed selected`
	htmlLinkNames = `align cite class dir download hidden href hreflang id itemprop lang name rel role style tabindex
target title`
)

var (
	htmlBare  = nameSet(strings.Fields(htmlBareNames))
	htmlLink  = nameSet(strings.Fields(htmlLinkNames))
	pageTagRe = regexp.MustCompile(`^</?[A-Za-z][A-Za-z0-9:-]*(?:\s[^<>]*)?/?>$`)
)

// tagText is what is known of a tag while it is read.
type tagText struct {
	name   []byte // of the element and then of each attribute, in lower case
	letter bool   // the element has a name of one letter
	custom bool   // the name of the element has a hyphen or colon
	doubt  bool   // an attribute counts only beside a value
	proof  bool   // there is such a value
}

func (t *tagText) add(c byte) {
	if 'A' <= c && c <= 'Z' {
		c |= 0x20
	}
	t.name = append(t.name, c)
}

func (t *tagText) endElement() {
	t.letter = len(t.name) == 1
	t.custom = strings.ContainsAny(string(t.name), "-:")
}

// endAttribute reports whether the attribute can be part of a tag. It has no value, or
// one without quotes and braces. If spaced is set, white space stands beside its "=".
func (t *tagText) endAttribute(value, spaced bool) bool {
	name := string(t.name)
	marked := strings.Contains(name, "-") || name[0] == '#'
	switch {
	case !isAttributeName(name):
		t.doubt = true
		return value
	case t.letter && value:
		t.doubt = t.doubt || spaced || !marked && !htmlLink[name] && !strings.HasPrefix(name, "on")
	case t.letter:
		t.doubt = t.doubt || name != "hidden"
		return marked || htmlLink[name]
	case value:
		t.proof = t.proof || !spaced
	default:
		t.doubt = t.doubt || !t.custom && !marked && !htmlBare[name]
	}
	return true
}

// isAttributeName reports whether name has the form of an attribute rather than of a
// word with punctuation or a number.
func isAttributeName(name string) bool {
	if strings.IndexByte("@:#_", name[0]) >= 0 {
		name = name[1:]
	}
	for i := range len(name) {
		switch c := name[i]; {
		case isLetter(c):
		case i == 0, !isDigit(c) && (i == len(name)-1 || strings.IndexByte("-_:.@#", c) < 0):
			return false
		}
	}
	return name != ""
}

// isQuotedName reports whether the text from i to end, which reads as a tag, is only a
// name before the next line of a Markdown quote, as in "> a <b" and "> then". last is the
// end of the last tag that holds a line break. Its ">" can start a line too.
func isQuotedName(s string, i, end, last int) bool {
	name, margin, broken := strings.Cut(s[i:end-1], "\n")
	if !broken || strings.Trim(margin, htmlSpace) != "" || strings.ContainsAny(strings.TrimRight(name, htmlSpace), htmlSpace+"/") ||
		end < len(s) && strings.IndexByte(htmlSpace+">", s[end]) < 0 {
		return false
	}
	line := strings.TrimLeft(s[strings.LastIndexByte(s[:i], '\n')+1:i], " \t*+-.)0123456789")
	return i-len(line)+1 != last && len(line) > 1 && line[0] == '>' && strings.IndexByte(htmlSpace+">", line[1]) >= 0
}

// readPageTag is readTag for a document that declares itself as HTML.
func readPageTag(s string, i int) (end, stop int) {
	end, stop = readTag(s, i, nil)
	if end >= 0 {
		return end, stop
	}
	if n := strings.IndexAny(s[i+1:], "<>"); n >= 0 && pageTagRe.MatchString(s[i:i+n+2]) {
		return i + n + 2, i + n + 2
	}
	return -1, stop
}

// readTag returns the end of the element tag at the "<" at i, or -1 if the text there is
// not a tag, and the offset where it stopped to read. A backtick outside quotes and
// braces ends the search, so a tag does not end in later code. If skip is set, it
// returns the end of what is removed before the tags at a "<", or -1. Any other "<"
// ends the search.
func readTag(s string, i int, skip func(int) int) (end, stop int) {
	const (
		opened = iota
		slashed
		element
		gap       // after white space
		joined    // after a value in quotes or braces
		attribute // in the name of an attribute
		named     // after white space behind the name of an attribute
		equals
		unquoted
		quoted
		braced
		extra   // in quotes that follow a value in quotes
		closing // after the closing slash
	)
	var (
		tag    tagText
		state  = opened
		quote  byte
		depth  int  // of braces
		bare   bool // the braces are not a value
		spaced bool // white space stands next to the equals sign
		prose  bool // the value in quotes has white space or a backtick
	)
	end = -1 // or the first ">" in a value whose closing quote can be missing
	j := i + 1
	for ; j < len(s); j++ {
		c := s[j]
		if c == '<' {
			next := -1
			if skip != nil {
				next = skip(j)
			}
			if next < 0 {
				return end, j
			}
			j = next - 1
			continue
		}
		space := strings.IndexByte(htmlSpace, c) >= 0
		switch state {
		case quoted:
			switch {
			case c == quote:
				tag.proof = true
				state = joined
			case c == '>' && !prose && end < 0:
				end = j + 1
			case space || c == '`':
				prose = true
			}
			continue
		case braced:
			switch c {
			case '{':
				depth++
			case '}':
				depth--
				switch {
				case depth > 0:
					continue
				case bare:
					tag.doubt = tag.doubt || tag.letter
				default:
					tag.proof = true
				}
				state = joined
			}
			continue
		case opened, slashed:
			switch {
			case isLetter(c):
				tag.name = make([]byte, 0, 64)
				tag.add(c)
				state = element
			case c == '/' && state == opened:
				state = slashed
			default:
				return end, j
			}
			continue
		case element:
			switch {
			case isLetter(c) || isDigit(c) || c == ':' || c == '-':
				tag.add(c)
				continue
			case !space && c != '/' && c != '>':
				return end, j
			}
			tag.endElement()
			state = gap
		case attribute, named:
			switch {
			case c == '=':
				spaced = state == named
				state = equals
				continue
			case space:
				state = named
				continue
			case state == attribute && strings.IndexByte(">/`{", c) < 0:
				tag.add(c)
				continue
			case !tag.endAttribute(false, false):
				return end, j
			}
			state = gap
		case equals:
			switch {
			case space:
				spaced = true
			case c == '"' || c == '\'':
				state, quote, prose = quoted, c, false
			case c == '{':
				state, depth, bare = braced, 1, false
			case c == '>' || c == '=' || c == '`':
				return end, j
			default:
				state = unquoted
			}
			continue
		case unquoted:
			switch {
			case c == '`':
				return end, j
			case !space && c != '>':
				continue
			}
			tag.endAttribute(true, spaced)
			state = gap
		case extra:
			if c == '"' || c == '\'' {
				continue
			}
			state = gap
		}
		// The character is between two attributes.
		switch {
		case c == '>':
			if tag.doubt && !tag.proof {
				return end, j
			}
			return j + 1, j + 1
		case state == closing && !space:
			return end, j
		case space:
			if state != closing {
				state = gap
			}
		case c == '/':
			state = closing
		case c == '{':
			state, depth, bare = braced, 1, true
		case c == '"' || c == '\'':
			if state != joined {
				return end, j
			}
			state = extra
		case c == '`' || c == '=':
			return end, j
		default:
			tag.name = tag.name[:0]
			tag.add(c)
			state = attribute
		}
	}
	return end, j
}
