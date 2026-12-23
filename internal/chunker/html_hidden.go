package chunker

import (
	"cmp"
	"slices"
	"strings"
)

// Elements without an end tag.
const htmlVoidNames = `area base basefont bgsound br col embed frame hr img input keygen link meta param source track wbr`

// htmlParagraphEnds are the elements whose start ends an open p element.
const htmlParagraphEnds = `
address article aside blockquote center details dialog dir div dl fieldset figcaption figure footer form h1 h2 h3 h4 h5
h6 header hgroup hr main menu nav ol p pre search section table ul`

// impliedEnd tells that the start of an element ends the last open one of names, unless
// one of within was opened after it.
type impliedEnd struct{ names, within []string }

var (
	htmlVoid        = nameSet(strings.Fields(htmlVoidNames))
	htmlHeadings    = strings.Fields("h1 h2 h3 h4 h5 h6")
	htmlTableParts  = nameSet(strings.Fields("caption colgroup tbody td tfoot th thead tr table"))
	htmlImpliedEnds = impliedEnds()
	htmlBlocks      = nameSet(strings.Fields(htmlSectionNames + " " + htmlParagraphEnds + " body br li tbody td tfoot th thead tr"))

	// An end tag does not reach an element outside the last of these.
	htmlScopes      = strings.Fields("caption marquee noscript object table td template th")
	htmlTableScopes = strings.Fields("noscript table template")
	htmlTableRows   = strings.Fields("table tbody tfoot thead tr")
)

func impliedEnds() map[string]impliedEnd {
	ends := map[string]impliedEnd{
		"li":       {[]string{"li"}, []string{"ul", "ol", "menu", "dir"}},
		"dt":       {[]string{"dt", "dd"}, []string{"dl"}},
		"option":   {[]string{"option"}, []string{"select", "datalist"}},
		"optgroup": {[]string{"option", "optgroup"}, []string{"select"}},
		"td":       {[]string{"td", "th"}, []string{"tr", "table"}},
		"tr":       {[]string{"tr"}, []string{"table"}},
		"tbody":    {[]string{"thead", "tbody", "tfoot"}, []string{"table"}},
	}
	for name, like := range map[string]string{"dd": "dt", "th": "td", "thead": "tbody", "tfoot": "tbody"} {
		ends[name] = ends[like]
	}
	for _, name := range strings.Fields(htmlParagraphEnds) {
		ends[name] = impliedEnd{[]string{"p"}, []string{"button"}}
	}
	for _, name := range []string{"a", "button", "nobr"} {
		ends[name] = impliedEnd{names: []string{name}}
	}
	return ends
}

// What a hidden element is or stands in decides whether it goes.
var (
	// A page navigates, asks or reports with these elements and ARIA roles. The form
	// controls are those of the HTML standard that hold text, without fieldset, which can
	// hold a step of a long form. The role button is none, since a card or a question that
	// opens on a click has it too.
	htmlControls = nameSet(strings.Fields("nav menu dialog search button output select textarea"))
	ariaControls = nameSet(strings.Fields("navigation menu menubar dialog alertdialog search status alert"))
	// Elements and roles that hold content, also in a menu or a dialog.
	htmlPanels = nameSet(strings.Fields("article main region tabpanel"))
)

// hiding tells how a tag changes what is seen of its element.
type hiding uint8

const (
	hidesNothing hiding = iota
	hidesElement
	hidesUnlessVisible // elements inside with visibility:visible are seen
	showsAgain
)

func hidesText(h hiding) bool { return h == hidesElement || h == hidesUnlessVisible }

// hidingOf reads an opening tag as the style sheet of the HTML standard does. A style
// that sets display counts before the attributes. Text that the reader opens or finds on
// the page, in details and with hidden=until-found, is seen.
func hidingOf(name, tag string) hiding {
	var style inlineStyle
	var hidden, open, shadow, named, styled bool
	for attribute, text := range attributes(tag) {
		if strings.ContainsAny(attribute, "{}") {
			return hidesNothing // code decides about the attributes
		}
		code := strings.HasPrefix(string(text), "{")
		switch attribute {
		case "hidden":
			hidden = hidden || !named && !code && !strings.EqualFold(text.value(), "until-found")
			named = true
		case "open":
			open = true
		case "shadowrootmode":
			shadow = true
		case "style":
			if !styled && !code {
				style = readStyle(text.value())
			}
			styled = true // only the first of two attributes counts
		}
	}
	hidden = hidden && name != "svg" && name != "math" || name == "dialog" && !open
	switch {
	case name == "noscript", name == "template" && !shadow, style.display == "none", style.display == "" && hidden:
		return hidesElement
	case style.visibility == "hidden" || style.visibility == "collapse":
		return hidesUnlessVisible
	case style.visibility != "":
		return showsAgain
	}
	return hidesNothing
}

// roleOf returns the first name in the role attribute of an opening tag, or "".
func roleOf(tag string) string {
	for attribute, text := range attributes(tag) {
		if attribute == "role" {
			if roles := strings.Fields(strings.ToLower(text.value())); len(roles) > 0 {
				return roles[0]
			}
			break
		}
	}
	return ""
}

// isControl reports whether an element is a control. Its role counts before its name.
func isControl(name, role string) bool {
	return ariaControls[role] || htmlControls[name] && (role == "" || role == name)
}

// openElement is an element whose end is not read yet.
type openElement struct {
	name    string
	hiding  hiding // hidesNothing if its text stays
	start   int
	content int      // end of the start tag
	shown   int      // elements before it that showsAgain
	control int      // index in the stack of the control that it is or stands in, or -1
	waiting []region // hidden elements in this control
}

// hiddenFinder finds the hidden elements of a page while its tags are read.
type hiddenFinder struct {
	stack  []openElement
	places map[string][]int // indexes in stack by name
	shown  int              // elements that showsAgain
	hidden []region
}

// removeUnseen removes the hidden elements of a page that are certainly no content: those
// that only a script or a browser without one reads, and those that are or stand in one
// of htmlControls. Any other hidden element stays, because a reader can often open it, as
// a tab or an answer. So does one without an end tag, which could hold the whole page.
func removeUnseen(s string) string {
	var b strings.Builder
	last := 0
	for _, r := range hiddenRegions(s) {
		if r.start >= last {
			b.WriteString(s[last:r.start])
			last = r.end
		}
	}
	b.WriteString(s[last:])
	return b.String()
}

// hiddenRegions returns the elements that removeUnseen removes, each before those in it.
func hiddenRegions(s string) []region {
	f := hiddenFinder{places: map[string][]int{}}
	for loc := range elements(s, true) {
		tag := s[loc[0]:loc[1]]
		if name, closing := tagName(tag); closing {
			f.end(name, loc[0], loc[1])
		} else {
			f.start(name, tag, loc[0], loc[1])
		}
	}
	slices.SortFunc(f.hidden, func(a, b region) int { return cmp.Or(a.start-b.start, b.end-a.end) })
	return f.hidden
}

// lastOf returns the greatest index in the stack of an element with one of names, or -1.
func (f *hiddenFinder) lastOf(names []string) int {
	last := -1
	for _, name := range names {
		if places := f.places[name]; len(places) > 0 {
			last = max(last, places[len(places)-1])
		}
	}
	return last
}

// controlAt returns the index of the control around the place i in the stack, or -1.
func (f *hiddenFinder) controlAt(i int) int {
	if i == 0 {
		return -1
	}
	return f.stack[i-1].control
}

func (f *hiddenFinder) start(name, tag string, start, end int) {
	if name == "form" && (len(f.places[name]) > 0 || len(f.stack) > 0 && slices.Contains(htmlTableRows, f.stack[len(f.stack)-1].name)) {
		return // a browser reads no form in a form, and none between the rows and cells of a table
	}
	f.endBefore(name)
	if htmlVoid[name] || strings.HasSuffix(tag, "/>") {
		return
	}
	at := len(f.stack)
	e := openElement{name: name, hiding: hidingOf(name, tag), start: start, content: end, shown: f.shown, control: f.controlAt(at)}
	switch role := roleOf(tag); {
	case isControl(name, role):
		e.control = at
	case htmlPanels[cmp.Or(role, name)]:
		e.control = -1
	}
	if e.hiding == showsAgain {
		f.shown++
	}
	if e.control < 0 && !isUnread(name) {
		e.hiding = hidesNothing
	}
	if note := f.lastOf([]string{"noscript"}); note >= 0 && slices.Contains(htmlHeadings, name) {
		f.stack[note].hiding = hidesNothing // the page itself, not a request to turn on scripts
	}
	f.places[name] = append(f.places[name], at)
	f.stack = append(f.stack, e)
}

// endBefore ends the elements that the start of an element ends.
func (f *hiddenFinder) endBefore(name string) {
	if last := len(f.stack) - 1; last >= 0 && slices.Contains(htmlHeadings, f.stack[last].name) && slices.Contains(htmlHeadings, name) {
		f.closeTo(last)
	}
	ends := htmlImpliedEnds[name]
	for _, open := range ends.names {
		at := f.lastOf([]string{open})
		if at > max(f.lastOf(ends.within), f.lastOf(htmlTableScopes)) && (htmlTableParts[name] || at > f.lastOf(htmlScopes)) {
			f.closeTo(at)
		}
	}
}

// end reads the end tag of an element, which stands from start to end.
func (f *hiddenFinder) end(name string, start, end int) {
	names, scopes := []string{name}, htmlScopes
	if htmlTableParts[name] {
		scopes = htmlTableScopes
	}
	if slices.Contains(htmlHeadings, name) {
		names = htmlHeadings // the end tag of any heading ends the last one
	}
	at := f.lastOf(names)
	if at < 0 || at < f.lastOf(scopes) {
		return
	}
	f.closeTo(at + 1)
	e := &f.stack[at]
	f.hidden = append(f.hidden, e.waiting...)
	e.waiting = nil
	if e.hiding == hidesElement {
		f.hide(at, region{e.start, end})
	} else if e.hiding == hidesUnlessVisible && e.shown == f.shown {
		f.hide(at, region{e.content, start}) // its place stays empty, as that of a cell
	}
	f.closeTo(at)
}

// isUnread reports whether only scripts or browsers without them read an element.
func isUnread(name string) bool { return name == "template" || name == "noscript" }

// hide removes r, the element at the index at, if the control around it has an end tag too.
func (f *hiddenFinder) hide(at int, r region) {
	if control := f.stack[at].control; control == at || isUnread(f.stack[at].name) {
		f.hidden = append(f.hidden, r)
	} else {
		f.stack[control].waiting = append(f.stack[control].waiting, r)
	}
}

// closeTo ends the elements from the index at in the stack. Those with hidden elements
// waiting have no end tag, so the control around them decides.
func (f *hiddenFinder) closeTo(at int) {
	for i := len(f.stack) - 1; i >= at; i-- {
		e := f.stack[i]
		f.places[e.name] = f.places[e.name][:len(f.places[e.name])-1]
		if control := f.controlAt(i); control >= 0 && len(e.waiting) > 0 {
			outer := &f.stack[control].waiting
			if len(*outer) < len(e.waiting) {
				*outer, e.waiting = e.waiting, *outer
			}
			*outer = append(*outer, e.waiting...)
		}
		f.stack = f.stack[:i]
	}
}
