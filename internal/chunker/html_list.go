package chunker

import (
	"html"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// htmlList is an open list. An unordered one has no kind.
type htmlList struct {
	name   string
	kind   string // as in the type attribute
	number int
	step   int
	item   string // number of the open item, as shown
	texts  *itemNumbers
}

// itemNumbers tells whether the items of a list start with numbers that rise by one. The
// page then writes the numbers itself, also if they are not those of the list.
type itemNumbers struct {
	items, last int
	other       bool
}

func (n *itemNumbers) add(text string) {
	number, ok := writtenNumber(text)
	n.other = n.other || !ok || n.items > 0 && number != n.last+1
	n.items, n.last = n.items+1, number
}

func (n *itemNumbers) written() bool { return n.items > 1 && !n.other }

// writtenNumber returns the number that text starts with, as in "3. Text" or "(3) Text".
func writtenNumber(text string) (int, bool) {
	const longest = 100 // more bytes than such a number takes with its entities
	text = strings.TrimPrefix(html.UnescapeString(text[:min(len(text), longest)]), "(")
	rest := strings.TrimLeft(text, "0123456789")
	number, err := strconv.ParseInt(text[:len(text)-len(rest)], 10, 32)
	if err != nil || rest == "" || strings.IndexByte(".):", rest[0]) < 0 {
		return 0, false
	}
	return int(number), rest[1:] == "" || unicode.IsSpace(firstRune(rest[1:]))
}

// listMark is the marker of a list item until its first text is found.
type listMark struct {
	depth  int
	number string
	outer  string // number of the item around the list
	texts  *itemNumbers
}

// listNumber is a marker and its place in the text.
type listNumber struct {
	at     int
	number string
	texts  *itemNumbers
}

// markListItems writes the number of each item of an ordered list before its text, as in
// "3. Text". An item that starts with its own number keeps only that one.
func markListItems(s string, markup func(tag string) bool) string {
	var (
		lists   []htmlList
		open    = map[string]int{} // lists by name
		sizes   []int
		pending []listMark
		marks   []listNumber
		onLine  bool
	)
	drop := func(depth int) {
		for len(pending) > 0 && pending[len(pending)-1].depth >= depth {
			pending = pending[:len(pending)-1]
		}
	}
	addText := func(start, end int) {
		text := s[start:end]
		if n := strings.LastIndexByte(text, '\n'); n >= 0 {
			onLine = !isSpaces(text[n+1:])
		} else {
			onLine = onLine || !isSpaces(text)
		}
		if len(pending) == 0 || strings.TrimSpace(html.UnescapeString(text)) == "" {
			return
		}
		at := end - len(strings.TrimLeft(text, htmlSpace))
		for i, mark := range pending {
			if i < len(pending)-1 || !startsWithNumber(s[at:end], mark.number, mark.outer) {
				marks = append(marks, listNumber{at, mark.number, mark.texts})
			}
			if i == len(pending)-1 {
				mark.texts.add(s[at:end])
			}
		}
		pending = pending[:0]
	}
	last := 0
	for loc := range elements(s, markup == nil) {
		tag := s[loc[0]:loc[1]]
		if markup != nil && !markup(tag) {
			continue
		}
		addText(last, loc[0])
		last = loc[1]
		// A sentence about the element starts no list.
		named := markup != nil && onLine && isNamedOnly(s[last:])
		name, closing := tagName(tag)
		onLine = onLine && !htmlBlocks[name]
		switch name {
		case "ol", "ul", "menu", "dir":
			if !closing {
				list := htmlList{name: name}
				if name == "ol" {
					if sizes == nil && isReversed(tag) {
						sizes = reversedSizes(s, markup)
					}
					list = readList(tag, &sizes)
				}
				if named {
					list.kind = ""
				}
				lists = append(lists, list)
				open[name]++
				continue
			}
			for open[name] > 0 {
				ended := lists[len(lists)-1].name
				drop(len(lists))
				lists = lists[:len(lists)-1]
				open[ended]--
				if ended == name {
					break
				}
			}
		case "li":
			drop(len(lists))
			if closing || named || len(lists) == 0 || !isListItem(tag) {
				continue
			}
			if list := &lists[len(lists)-1]; list.name == "ol" {
				if list.item = list.next(tag); list.item != "" {
					mark := listMark{depth: len(lists), number: list.item, texts: list.texts}
					if len(lists) > 1 {
						mark.outer = lists[len(lists)-2].item
					}
					pending = append(pending, mark)
				}
			}
		}
	}
	addText(last, len(s))
	if len(marks) == 0 {
		return s
	}
	var b strings.Builder
	last = 0
	for _, mark := range marks {
		if mark.texts.written() {
			continue
		}
		b.WriteString(s[last:mark.at] + mark.number + ". ")
		last = mark.at
	}
	b.WriteString(s[last:])
	return b.String()
}

// isNamedOnly reports whether a sentence goes on in the text after a tag, as in "the
// <template> element".
func isNamedOnly(after string) bool {
	if after != "" && strings.IndexByte(",.;:!?)/", after[0]) >= 0 {
		return true
	}
	rest := strings.TrimLeft(after, " \t")
	return len(rest) < len(after) && rest != "" && strings.IndexByte("<\r\n", rest[0]) < 0
}

func isSpaces(s string) bool { return strings.Trim(s, htmlSpace) == "" }

// reversedSizes returns the number of items of each list with the reversed attribute, in
// the order of their start.
func reversedSizes(s string, markup func(tag string) bool) []int {
	var sizes, lists []int // lists holds the indexes in sizes of the open lists, or -1
	reversed := false
	for loc := range elements(s, markup == nil) {
		tag := s[loc[0]:loc[1]]
		if markup != nil && !markup(tag) {
			continue
		}
		switch name, closing := tagName(tag); name {
		case "ol", "ul", "menu", "dir":
			if closing {
				lists = lists[:max(0, len(lists)-1)]
				continue
			}
			at := -1
			if name == "ol" && isReversed(tag) {
				at, reversed = len(sizes), true
				sizes = append(sizes, 0)
			}
			lists = append(lists, at)
		case "li":
			if !closing && reversed && len(lists) > 0 && lists[len(lists)-1] >= 0 && isListItem(tag) {
				sizes[lists[len(lists)-1]]++
			}
		}
	}
	return sizes
}

// isListItem reports whether the item with the given start tag is shown as one of a list.
// Another display takes its number, and the next item gets it.
func isListItem(tag string) bool {
	if hidingOf("li", tag) == hidesElement {
		return false
	}
	for name, value := range attributes(tag) {
		if name == "style" {
			display := readStyle(value.value()).display
			return display == "" || strings.Contains(display, "list-item") || strings.Contains(display, "(") || strings.HasPrefix(display, "revert")
		}
	}
	return true
}

func isReversed(tag string) bool {
	for name := range attributes(tag) {
		if name == "reversed" {
			return true
		}
	}
	return false
}

// readList reads the start tag of an ordered list. sizes holds the number of items of
// each reversed list from this one on.
func readList(tag string, sizes *[]int) htmlList {
	list := htmlList{name: "ol", kind: "1", number: 1, step: 1, texts: &itemNumbers{}}
	started := false
	style := ""
	for name, value := range firstAttributes(tag) {
		switch name {
		case "start":
			if number, ok := readInteger(value.value()); ok {
				list.number, started = number, true
			}
		case "reversed":
			list.step = -1
		case "type":
			list.kind = listKind(value.value(), list.kind)
		case "style":
			style = readStyle(value.value()).listType
		}
	}
	if list.step < 0 {
		if !started {
			list.number = (*sizes)[0]
		}
		*sizes = (*sizes)[1:]
	}
	list.kind = styledKind(style, list.kind)
	return list
}

// next returns the number of the item with the given start tag, or "" if none is shown.
func (list *htmlList) next(tag string) string {
	kind, style := list.kind, ""
	for name, value := range firstAttributes(tag) {
		switch name {
		case "value":
			if number, ok := readInteger(value.value()); ok {
				list.number = number
			}
		case "type":
			kind = listKind(value.value(), kind)
		case "style":
			style = readStyle(value.value()).listType
		}
	}
	number := list.number
	list.number += list.step
	return listText(number, styledKind(style, kind))
}

// readInteger reads a number as HTML does: text after its digits does not count.
func readInteger(value string) (int, bool) {
	value = strings.TrimLeft(value, htmlSpace)
	end := 0
	for end < len(value) && (isDigit(value[end]) || end == 0 && (value[0] == '-' || value[0] == '+')) {
		end++
	}
	number, err := strconv.ParseInt(value[:end], 10, 32)
	return int(number), err == nil
}

// listKind returns the kind that a type attribute names, or else kind.
func listKind(value, kind string) string {
	if kind != "" && len(value) == 1 && strings.IndexByte("1aAiI", value[0]) >= 0 {
		return value
	}
	return kind
}

func styledKind(style, kind string) string {
	switch {
	case style == "" || kind == "":
		return kind
	case style == listNone:
		return ""
	}
	return style
}

// listText returns number in the given kind. Letters go on with aa and ab after z, and a
// number that letters or Roman numerals cannot show stays decimal, as in a browser.
func listText(number int, kind string) string {
	switch {
	case kind == "":
		return ""
	case kind == "01" && number >= 0 && number < 10:
		return "0" + strconv.Itoa(number)
	case strings.EqualFold(kind, "a") && number > 0:
		var letters []byte
		for ; number > 0; number = (number - 1) / 26 {
			letters = append(letters, kind[0]+byte((number-1)%26))
		}
		slices.Reverse(letters)
		return string(letters)
	case strings.EqualFold(kind, "i") && number > 0 && number < 4000:
		text := romanNumeral(number)
		if kind == "i" {
			text = strings.ToLower(text)
		}
		return text
	}
	return strconv.Itoa(number)
}

func romanNumeral(number int) string {
	var b strings.Builder
	for _, numeral := range []struct {
		value int
		text  string
	}{
		{1000, "M"}, {900, "CM"}, {500, "D"}, {400, "CD"}, {100, "C"}, {90, "XC"},
		{50, "L"}, {40, "XL"}, {10, "X"}, {9, "IX"}, {5, "V"}, {4, "IV"}, {1, "I"},
	} {
		for ; number >= numeral.value; number -= numeral.value {
			b.WriteString(numeral.text)
		}
	}
	return b.String()
}

// startsWithNumber reports whether text starts with number as a page writes it itself: as
// in "3.", "3)" or "(3)", or after the number of the item around the list, as in "2.3".
func startsWithNumber(text, number, outer string) bool {
	const longest = 200 // more bytes than the numbers take with their entities
	text = strings.TrimPrefix(html.UnescapeString(text[:min(len(text), longest)]), "(")
	if outer != "" {
		levels := text[:len(text)-len(strings.TrimLeft(text, "0123456789."))]
		own := strings.TrimSuffix(levels, ".")
		if own == outer+"."+number || strings.HasSuffix(own, "."+outer+"."+number) {
			return !unicode.IsLetter(firstRune(text[len(levels):]))
		}
	}
	rest, ok := strings.CutPrefix(text, number)
	mark, size := utf8.DecodeRuneInString(rest)
	if !ok || !strings.ContainsRune(".):\u3001\uFF0E\uFF09", mark) {
		return false
	}
	first := firstRune(rest[size:])
	return !unicode.IsDigit(first) && (isDigit(number[len(number)-1]) || !unicode.IsLetter(first))
}
