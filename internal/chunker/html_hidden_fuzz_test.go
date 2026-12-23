package chunker

import (
	"regexp"
	"strings"
	"testing"
)

// shownTree writes a page from data, in which each word says whether a reader sees it.
type shownTree struct {
	b    strings.Builder
	data []byte
}

func (w *shownTree) next() int {
	if len(w.data) == 0 {
		return 0
	}
	c := w.data[0]
	w.data = w.data[1:]
	return int(c)
}

// treePair is an element of a tree and what it means for the text in it.
type treePair struct {
	opening, closing string
	hides            bool // everywhere
	inControl        bool // hides only in a control
	control, content bool
}

var (
	treePairs = []treePair{
		{opening: "<nav hidden>", closing: "</nav>", hides: true},
		{opening: "<menu style='color:red;display:none'>", closing: "</menu>", hides: true},
		{opening: "<dialog>", closing: "</dialog>", hides: true},
		{opening: "<template>", closing: "</template>", hides: true},
		{opening: "<noscript>", closing: "</noscript>", hides: true},
		{opening: "<div role=alertdialog hidden=''>", closing: "</div>", hides: true},
		{opening: "<b role=status style='visibility:hidden'>", closing: "</b>", hides: true},
		{opening: "<div hidden>", closing: "</div>", inControl: true},
		{opening: "<b style=display:none>", closing: "</b>", inControl: true},
		{opening: "<ul hidden><li>", closing: "</ul>", inControl: true},
		{opening: "<table hidden><tr><td>", closing: "</table>", inControl: true},
		{opening: "<section style='visibility:hidden'>", closing: "</section>", inControl: true},
		{opening: "<nav>", closing: "</nav>", control: true},
		{opening: "<dialog open>", closing: "</dialog>", control: true},
		{opening: "<div role=menu><ol start=3><li>", closing: "</ol></div>", control: true},
		{opening: "<div role=tabpanel hidden>", closing: "</div>", content: true},
		{opening: "<main>", closing: "</main>", content: true},
		{opening: "<div>", closing: "</div>"},
		{opening: "<ul><li>", closing: "<li></ul>"},
		{opening: "<table><tr><td>", closing: "<td></table>"},
		{opening: "<details>", closing: "</details>"},
		{opening: "<div hidden style='display:block'>", closing: "</div>"},
		{opening: "<p>", closing: "</p>"},
	}
	treeWordRe = regexp.MustCompile(`SEEN|SECRET`)
)

func (w *shownTree) write(depth int, hidden, control bool) {
	for range w.next() % 4 {
		if w.next()%3 == 0 || depth == 0 {
			word := " SEEN "
			if hidden {
				word = " SECRET "
			}
			w.b.WriteString(word)
			continue
		}
		pair := treePairs[w.next()%len(treePairs)]
		w.b.WriteString(pair.opening)
		if pair.opening == "<p>" {
			w.write(0, hidden, control) // a block would end it
		} else {
			w.write(depth-1, hidden || pair.hides || pair.inControl && control, pair.control || control && !pair.content)
		}
		w.b.WriteString(pair.closing)
	}
}

// Whole pages lose the text of their hidden elements and nothing else. A page that was
// cut loses nothing that a reader sees.
func FuzzPageShowsWhatAReaderSees(f *testing.F) {
	for i := range treePairs {
		f.Add([]byte{3, 1, byte(i), 3, 0, 2, byte(i), 1, 0, 1, byte(i + 12), 2, 0, 2, 4, 1, 0, 0}, uint16(0))
		f.Add([]byte{3, 2, byte(i), 3, 1, byte(i), 2, 0, 0, 0, 2, byte(i), 1, 0}, uint16(40+10*i))
	}
	f.Fuzz(func(t *testing.T, data []byte, cut uint16) {
		if len(data) > 200 {
			t.Skip()
		}
		w := shownTree{data: data}
		w.write(6, false, false)
		tree := w.b.String()
		page := "<!DOCTYPE html><body>" + tree + "<p>SEEN</p>"
		if cut > 0 {
			page = page[:len(page)-int(cut)%len(page)]
		}
		want := strings.Join(treeWordRe.FindAllString(strings.ReplaceAll(page, "SECRET", ""), -1), " ")
		got := treeWordRe.FindAllString(stripHTML(page), -1)
		if cut == 0 && strings.Join(got, " ") != want {
			t.Fatalf("page %q\ngot  %q\nwant %q", tree, got, want)
		}
		if seen := strings.ReplaceAll(strings.Join(got, " "), "SECRET ", ""); strings.Count(seen, "SEEN") != strings.Count(want, "SEEN") {
			t.Fatalf("cut page %q\ngot  %q\nwant %q", page[len(page)-min(len(page), len(tree)):], got, want)
		}
	})
}
