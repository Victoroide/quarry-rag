package extractor

import (
	"fmt"
	"strings"
	"testing"
)

const odtListStyles = `<text:list-style style:name="Numbers">` +
	`<text:list-level-style-number text:level="1" style:num-format="1" style:num-suffix="."/>` +
	`<text:list-level-style-number text:level="2" style:num-format="a" style:num-suffix=")"/>` +
	`<text:list-level-style-number text:level="3" style:num-format="1" text:display-levels="3"/></text:list-style>` +
	`<text:list-style style:name="Bullets"><text:list-level-style-bullet text:level="1" text:bullet-char="•"/></text:list-style>` +
	`<text:outline-style style:name="Outline">` +
	`<text:outline-level-style text:level="1" style:num-format="1" style:num-suffix="."/>` +
	`<text:outline-level-style text:level="2" style:num-format="1" text:display-levels="2"/>` +
	`<text:outline-level-style text:level="3" style:num-format=""/></text:outline-style>`

func TestODTText(t *testing.T) {
	const hiddenStyles = `<style:style style:name="Hide" style:family="text"><style:text-properties text:display="none"/></style:style>` +
		`<style:style style:name="HideP" style:family="paragraph"><style:text-properties text:display="none"/></style:style>` +
		`<style:style style:name="Child" style:family="text" style:parent-style-name="Hide"/>` +
		`<style:style style:name="Chapter" style:family="paragraph" style:list-style-name="Numbers"/>` +
		`<style:style style:name="Plain" style:family="paragraph" style:list-style-name=""/>`
	tests := []struct{ name, styles, body, want string }{
		{"paragraphs", "", `<text:p>First paragraph.</text:p><text:p>Second   <text:s text:c="2"/>one.</text:p>`, "First paragraph.\n\nSecond   one."},
		{"white space of the file", "", "<text:p>\n   A  \t b\n</text:p>", "A b"},
		{"tabs and line breaks", "", `<text:p>a<text:tab/>b<text:line-break/>c</text:p>`, "a\tb\nc"},
		{"empty paragraphs", "", `<text:p/><text:p>text of it</text:p><text:p>  </text:p>`, "text of it"},
		{"spans and links", "", `<text:p><text:span>one </text:span><text:a xlink:href="x">two</text:a> three</text:p>`, "one two three"},
		{"headings", "", `<text:h text:outline-level="1">Intro</text:h><text:h text:outline-level="2">Details</text:h><text:h text:outline-level="2">More</text:h><text:h text:outline-level="1">Next</text:h><text:h text:outline-level="2">Again</text:h><text:h text:outline-level="3">Deep</text:h>`,
			"1. Intro\n\n1.1 Details\n\n1.2 More\n\n2. Next\n\n2.1 Again\n\nDeep"},
		{"heading with the list style of its paragraph style", hiddenStyles, `<text:h text:outline-level="1" text:style-name="Chapter">Own</text:h><text:h text:outline-level="1" text:style-name="Chapter">Two</text:h><text:h text:outline-level="1" text:style-name="Plain">None</text:h>`,
			"1. Own\n\n2. Two\n\nNone"},
		{"lists", "", `<text:list text:style-name="Numbers"><text:list-item><text:p>One</text:p><text:list><text:list-item><text:p>Sub</text:p></text:list-item><text:list-item><text:p>Sub two</text:p><text:list><text:list-item><text:p>Deep</text:p></text:list-item></text:list></text:list-item></text:list></text:list-item><text:list-item><text:p>Two</text:p></text:list-item></text:list>`,
			"1. One\n\na) Sub\n\nb) Sub two\n\n1.b.1 Deep\n\n2. Two"},
		{"lists restart and continue", "", `<text:list text:style-name="Numbers"><text:list-item><text:p>a</text:p></text:list-item><text:list-item><text:p>b</text:p></text:list-item></text:list><text:p>in between</text:p>` +
			`<text:list text:style-name="Numbers"><text:list-item><text:p>c</text:p></text:list-item></text:list>` +
			`<text:list text:style-name="Numbers" text:continue-numbering="true"><text:list-item><text:p>d</text:p></text:list-item><text:list-item text:start-value="9"><text:p>e</text:p></text:list-item><text:list-item><text:p>f</text:p></text:list-item></text:list>`,
			"1. a\n\n2. b\n\nin between\n\n1. c\n\n2. d\n\n9. e\n\n10. f"},
		{"bullets and lists without a style have no number", "", `<text:list text:style-name="Bullets"><text:list-item><text:p>bullet</text:p></text:list-item></text:list><text:list><text:list-item><text:p>plain item</text:p></text:list-item></text:list>`,
			"bullet\n\nplain item"},
		{"only the first paragraph of an item has its number", "", `<text:list text:style-name="Numbers"><text:list-item><text:p>first</text:p><text:p>second</text:p></text:list-item></text:list>`, "1. first\n\nsecond"},
		{"a list header has no number", "", `<text:list text:style-name="Numbers"><text:list-header><text:p>Header</text:p></text:list-header><text:list-item><text:p>one</text:p></text:list-item></text:list>`, "Header\n\n1. one"},
		{"a list inside an item goes on after a paragraph", "", `<text:list text:style-name="Numbers"><text:list-item><text:p>One</text:p><text:list><text:list-item><text:p>Sub</text:p></text:list-item></text:list></text:list-item></text:list><text:p>in between</text:p>` +
			`<text:list text:style-name="Numbers" text:continue-numbering="true"><text:list-item><text:list><text:list-item><text:p>Sub two</text:p></text:list-item></text:list></text:list-item><text:list-item><text:p>Two</text:p><text:list><text:list-item><text:p>x</text:p></text:list-item></text:list><text:list><text:list-item><text:p>y</text:p></text:list-item></text:list></text:list-item></text:list>`,
			"1. One\n\na) Sub\n\nin between\n\nb) Sub two\n\n2. Two\n\na) x\n\na) y"},
		{"a level that is shown before it has a paragraph counts", "", `<text:h text:outline-level="2">First</text:h><text:h text:outline-level="1">Second</text:h>`, "1.1 First\n\n2. Second"},
		{"headings that name the outline", `<style:style style:name="Head" style:family="paragraph" style:list-style-name="Outline"/>`, `<text:h text:style-name="Head" text:outline-level="1">A</text:h><text:list text:style-name="Outline" text:continue-numbering="true"><text:list-item><text:list><text:list-item><text:h text:outline-level="2">B</text:h></text:list-item></text:list></text:list-item></text:list><text:h text:outline-level="1">C</text:h>`, "1. A\n\n1.1 B\n\n2. C"},
		{"formats and starts of levels", `<text:list-style style:name="Mix"><text:list-level-style-number text:level="1" style:num-format="A" text:start-value="3"/><text:list-level-style-number text:level="2" style:num-format="i"/><text:list-level-style-number text:level="3" style:num-format="I" text:display-levels="9"/><text:list-level-style-number text:level="4" style:num-format="?"/></text:list-style>`, `<text:list text:style-name="Mix"><text:list-item><text:p>a</text:p><text:list><text:list-item><text:p>b</text:p><text:list><text:list-item><text:p>c</text:p><text:list><text:list-item><text:p>d</text:p></text:list-item></text:list></text:list-item></text:list></text:list-item></text:list></text:list-item></text:list>`, "C a\n\ni b\n\nC.i.I c\n\nd"},
		{"a heading that starts again", "", `<text:h text:outline-level="1">A</text:h><text:h text:outline-level="1" text:restart-numbering="true" text:start-value="5">B</text:h><text:h text:outline-level="1">C</text:h>`, "1. A\n\n5. B\n\n6. C"},
		{"a heading without its number", "", `<text:h text:outline-level="1">A</text:h><text:h text:outline-level="1" text:is-list-header="true">B</text:h><text:h text:outline-level="1">C</text:h>`, "1. A\n\nB\n\n2. C"},
		{"a level above without a number, zeros and a start at 0", `<text:list-style style:name="Gap"><text:list-level-style-number text:level="1" style:num-format=""/><text:list-level-style-number text:level="2" style:num-format="01, 02, 03, ..." text:display-levels="2"/></text:list-style>`, `<text:list text:style-name="Gap"><text:list-item><text:p>One</text:p><text:list><text:list-item><text:p>Sub</text:p></text:list-item><text:list-item text:start-value="0"><text:p>Zero</text:p></text:list-item></text:list></text:list-item></text:list>`, "One\n\n01 Sub\n\n00 Zero"},
		{"a list in a frame of an item is a list of its own", "", `<text:list text:style-name="Numbers"><text:list-item><text:p>outer<draw:frame><draw:text-box><text:list text:style-name="Bullets"><text:list-item><text:p>inner</text:p></text:list-item></text:list><text:h text:outline-level="1">boxed</text:h></draw:text-box></draw:frame></text:p></text:list-item><text:list-item><text:p>next</text:p></text:list-item></text:list>`, "inner\n\n1. boxed\n\n1. outer\n\n2. next"},
		{"elements of LibreOffice and of others", "", `<text:p>Name <loext:content-control>Ada <text:span>Lovelace</text:span></loext:content-control><draw:custom-shape><loext:table><loext:table-row><loext:table-cell><text:p>x1</text:p></loext:table-cell><loext:table-cell><text:p>x2</text:p></loext:table-cell></loext:table-row></loext:table></draw:custom-shape>.</text:p>`, "x1\tx2\n\nName Ada Lovelace."},
		{"a frame with a link", "", `<text:p>Anchor<draw:a xlink:href="x"><draw:frame><draw:text-box><text:p>Boxed text.</text:p></draw:text-box></draw:frame></draw:a></text:p>`, "Boxed text.\n\nAnchor"},
		{"a space after a tab or a line break", "", `<text:p>a<text:tab/> b<text:line-break/> c</text:p>`, "a\t b\n c"},
		{"tables", "", `<table:table><table:table-column/><table:table-row><table:table-cell><text:p>a1</text:p></table:table-cell><table:table-cell><text:p>b1</text:p></table:table-cell></table:table-row>` +
			`<table:table-row><table:table-cell><text:p>a2</text:p></table:table-cell><table:table-cell/><table:table-cell><text:p>c2</text:p></table:table-cell></table:table-row></table:table><text:p>after table</text:p>`,
			"a1\tb1\n\na2\tc2\n\nafter table"},
		{"merged and covered cells", "", `<table:table><table:table-row><table:table-cell table:number-columns-spanned="2"><text:p>wide cell</text:p></table:table-cell><table:covered-table-cell><text:p>covered text</text:p></table:covered-table-cell></table:table-row></table:table>`, "wide cell"},
		{"a table in a table", "", `<table:table><table:table-row><table:table-cell><text:p>outer</text:p><table:table><table:table-row><table:table-cell><text:p>i1</text:p></table:table-cell><table:table-cell><text:p>i2</text:p></table:table-cell></table:table-row></table:table><text:p>rest</text:p></table:table-cell><table:table-cell><text:p>o2</text:p></table:table-cell></table:table-row></table:table>`,
			"outer\n\ni1\ti2\n\nrest\to2"},
		{"table header rows and groups", "", `<table:table><table:table-header-rows><table:table-row><table:table-cell><text:p>H1</text:p></table:table-cell><table:table-cell><text:p>H2</text:p></table:table-cell></table:table-row></table:table-header-rows><table:table-rows><table:table-row><table:table-cell><text:p>x</text:p></table:table-cell></table:table-row></table:table-rows></table:table>`,
			"H1\tH2\n\nx"},
		{"footnotes and endnotes follow the body", "", `<text:p>Body one<text:note text:note-class="endnote"><text:note-citation>i</text:note-citation><text:note-body><text:p>End note.</text:p></text:note-body></text:note> text.</text:p>` +
			`<text:p>Body two<text:note text:note-class="footnote"><text:note-citation>1</text:note-citation><text:note-body><text:p>Foot one.</text:p><text:p>Foot two.</text:p></text:note-body></text:note>.</text:p>`,
			"Body one text.\n\nBody two.\n\nFoot one.\n\nFoot two.\n\nEnd note."},
		{"text in frames comes before the paragraph that holds it", "", `<text:p>Anchor<draw:frame><draw:text-box><text:p>Boxed text.</text:p></draw:text-box></draw:frame> text.</text:p>`, "Boxed text.\n\nAnchor text."},
		{"pictures and objects hold no text", "", `<text:p>x1<draw:frame><draw:image><office:binary-data>QUJD</office:binary-data></draw:image><svg:title>alt title</svg:title></draw:frame><draw:frame><draw:object/></draw:frame>y2</text:p>`, "x1y2"},
		{"tracked changes and comments", "", `<text:tracked-changes><text:changed-region text:id="c1"><text:deletion><office:change-info/><text:p>Deleted paragraph.</text:p></text:deletion></text:changed-region></text:tracked-changes>` +
			`<text:p>Kept <text:change-start text:change-id="c1"/>and<text:change-end text:change-id="c1"/> <office:annotation><dc:creator>A</dc:creator><text:p>Comment text.</text:p></office:annotation>words.<office:annotation-end/></text:p>`,
			"Kept and words."},
		{"hidden text", hiddenStyles, `<text:p>a<text:span text:style-name="Hide">HIDDEN</text:span><text:span text:style-name="Child">ALSO</text:span>b</text:p><text:p text:style-name="HideP">hidden paragraph</text:p><text:p>c<text:hidden-text text:is-hidden="true">no</text:hidden-text><text:hidden-text text:is-hidden="false">yes</text:hidden-text></text:p><text:p>keep<text:hidden-paragraph text:is-hidden="true"/></text:p>`, "ab\n\ncyes"},
		{"hidden section", "", `<text:section text:display="none"><text:p>secret section</text:p></text:section><text:section text:display="condition" text:is-hidden="true"><text:p>secret by its condition</text:p></text:section><text:section><text:p>shown section</text:p></text:section>`, "shown section"},
		{"hidden and shown by styles and fields", hiddenStyles + `<style:style style:name="Back" style:family="text" style:parent-style-name="Hide"><style:text-properties text:display="true"/></style:style>`, `<text:p>a<text:span text:style-name="Back">seen</text:span><text:variable-set text:display="none">7</text:variable-set><text:script>code</text:script>b</text:p>`, "aseenb"},
		{"phonetic guides", "", `<text:p><text:ruby><text:ruby-base>東京</text:ruby-base><text:ruby-text>とうきょう</text:ruby-text></text:ruby>は日本の首都です</text:p>`, "東京は日本の首都です"},
		{"fields show their text", "", `<text:p>Page <text:page-number>3</text:page-number> of <text:title>My title</text:title></text:p>`, "Page 3 of My title"},
		{"table of contents keeps its entries", "", `<text:table-of-content><text:table-of-content-source><text:index-title-template>Template</text:index-title-template></text:table-of-content-source><text:index-body><text:index-title><text:p>Contents</text:p></text:index-title><text:p>Chapter one<text:tab/>4</text:p></text:index-body></text:table-of-content>`, "Contents\n\nChapter one\t4"},
		{"a frame in a cell is outside the cell", "", `<table:table><table:table-row><table:table-cell><text:p>a1<draw:frame><draw:text-box><text:p>boxed</text:p></draw:text-box></draw:frame></text:p></table:table-cell><table:table-cell><text:p>b1</text:p></table:table-cell></table:table-row></table:table>`,
			"boxed\n\na1\tb1"},
		{"a note in a cell is outside the cell", "", `<table:table><table:table-row><table:table-cell><text:p>a1<text:note text:note-class="footnote"><text:note-body><text:p>Foot.</text:p></text:note-body></text:note></text:p></table:table-cell><table:table-cell><text:p>b1</text:p></table:table-cell></table:table-row></table:table>`,
			"a1\tb1\n\nFoot."},
		{"a paragraph of a table in a frame has no cell", "", `<draw:frame><draw:text-box><table:table><table:table-row><table:table-cell><text:p>f1</text:p></table:table-cell><table:table-cell><text:p>f2</text:p></table:table-cell></table:table-row></table:table></draw:text-box></draw:frame>`, "f1\tf2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			text, err := readODT(t, odt(t, tt.styles, odtListStyles, tt.body+`<text:p>padding for the check</text:p>`))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Replace(text, "\n\npadding for the check", "", 1); got != tt.want {
				t.Errorf("text = %q\nwant   %q", got, tt.want)
			}
		})
	}
}

func TestODTWithoutTextHasNoText(t *testing.T) {
	for name, body := range map[string]string{
		"empty":        ``,
		"only a table": `<table:table><table:table-row><table:table-cell/></table:table-row></table:table>`,
		"short":        `<text:p>tiny</text:p>`,
	} {
		if _, err := readODT(t, odt(t, "", "", body)); !strings.Contains(err.Error(), "no readable text") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// TestODTAsLibreOfficeWritesIt reads a text with the markup around the paragraphs that
// LibreOffice writes: scripts, fonts, declarations of fields, bookmarks and page breaks.
func TestODTAsLibreOfficeWritesIt(t *testing.T) {
	body := `<text:sequence-decls><text:sequence-decl text:display-outline-level="0" text:name="Illustration"/></text:sequence-decls>` +
		`<text:h text:style-name="P1" text:outline-level="1"><text:bookmark-start text:name="__RefHeading"/>Scope<text:bookmark-end text:name="__RefHeading"/></text:h>` +
		`<text:p text:style-name="Standard">The <text:span text:style-name="T1">report</text:span> covers <text:a xlink:type="simple" xlink:href="#x" text:style-name="Internet_20_link">two</text:a> things.<text:soft-page-break/></text:p>` +
		`<text:list xml:id="list1" text:style-name="Numbers"><text:list-item><text:p text:style-name="P2">First point</text:p></text:list-item></text:list>`
	text, err := readODT(t, odt(t, `<style:style style:name="T1" style:family="text"><style:text-properties fo:font-weight="bold"/></style:style>`, odtListStyles, body))
	if err != nil {
		t.Fatal(err)
	}
	if want := "1. Scope\n\nThe report covers two things.\n\n1. First point"; text != want {
		t.Errorf("text = %q, want %q", text, want)
	}
}

func TestODTListsWithoutNumbersCanHoldLists(t *testing.T) {
	const nested = `<text:list-item><text:p>outer</text:p><text:list%s><text:list-item><text:p>inner</text:p><text:list%s><text:list-item><text:p>deep</text:p></text:list-item></text:list></text:list-item></text:list></text:list-item>`
	tests := []struct{ name, outer, inner, deep, want string }{
		{"a list without a style", "", "", "", "outer\n\ninner\n\ndeep"},
		{"a style that is not defined", ` text:style-name="Nothing"`, "", "", "outer\n\ninner\n\ndeep"},
		{"styled lists in a list without numbers", "", ` text:style-name="Numbers"`, ` text:style-name="Numbers" text:continue-numbering="true"`, "outer\n\na) inner\n\n1.a.1 deep"},
		{"continued numbering", ` text:style-name="Numbers"`, ` text:continue-numbering="true"`, ` text:continue-list="x"`, "1. outer\n\na) inner\n\n1.a.1 deep"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := fmt.Sprintf(`<text:list%s>`+nested+`</text:list>`, tt.outer, tt.inner, tt.deep)
			text, err := readODT(t, odt(t, "", odtListStyles, body+`<text:p>padding for the check</text:p>`))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.TrimSuffix(text, "\n\npadding for the check"); got != tt.want {
				t.Errorf("text = %q\nwant   %q", got, tt.want)
			}
		})
	}
}

func TestODTNumbersAreBounded(t *testing.T) {
	long := strings.Repeat("x", 1<<20) // A paragraph that built such a number would take part of a millisecond.
	styles := `<text:list-style style:name="Long"><text:list-level-style-number text:level="1" style:num-format="1" style:num-prefix="` + long + `"/></text:list-style>`
	body := `<text:list text:style-name="Long"><text:list-item><text:p>one</text:p></text:list-item>` + strings.Repeat(`<text:list-item><text:p/></text:list-item>`, 100000) + `</text:list><text:p>padding for the check</text:p>`
	text, err := bounded(t, &odtExtractor{}, odt(t, "", styles, body))
	if err != nil || text != "one\n\npadding for the check" {
		t.Fatalf("text = %q, err = %v", text, err)
	}
}

func TestODTMarksRaisedAndLoweredText(t *testing.T) {
	styles := `<style:style style:name="Up" style:family="text"><style:text-properties style:text-position="super 58%"/></style:style>` +
		`<style:style style:name="Percent" style:family="text"><style:text-properties style:text-position="33% 58%"/></style:style>` +
		`<style:style style:name="Down" style:family="text"><style:text-properties style:text-position="sub 58%"/></style:style>` +
		`<style:style style:name="Level" style:family="text"><style:text-properties style:text-position="0% 100%"/></style:style>` +
		`<style:style style:name="Child" style:family="text" style:parent-style-name="Up"/>` +
		`<style:style style:name="Back" style:family="text" style:parent-style-name="Up"><style:text-properties style:text-position="0% 100%"/></style:style>`
	span := func(style, text string) string {
		return `<text:span text:style-name="` + style + `">` + text + `</text:span>`
	}
	tests := []struct{ name, body, want string }{
		{"a raised number after text", `<text:p>Yaser KIANFAR` + span("Up", "1") + ` Pouneh</text:p>`, "Yaser KIANFAR^1 Pouneh"},
		{"the same by percent and by a child style", `<text:p>10` + span("Percent", "6") + ` and 10` + span("Child", "6") + `</text:p>`, "10^6 and 10^6"},
		{"a raised word keeps its form", `<text:p>the 1` + span("Up", "st") + ` and H` + span("Down", "2") + `O</text:p>`, "the 1st and H2O"},
		{"a lowered number after a digit", `<text:p>1010` + span("Down", "2") + `</text:p>`, "1010_2"},
		{"a sign counts as a digit", `<text:p>10` + span("Up", "-19") + `</text:p>`, "10^-19"},
		{"a raised text that starts the paragraph", `<text:p>` + span("Up", "1") + ` Note</text:p>`, "1 Note"},
		{"text that is back on the line", `<text:p>a` + span("Back", "1") + `b2</text:p>`, "a1b2"},
		{"a style that says nothing", `<text:p>a` + span("Level", "1") + `</text:p>`, "a1"},
		{"the mark comes once for one run", `<text:p>10` + span("Up", "2<text:s/>3") + `</text:p>`, "10^2 3"},
		{"a raised text that starts with a space", `<text:p>Ph.D.` + span("Up", " 1, 2") + `</text:p>`, "Ph.D. 1, 2"},
		{"a frame in a raised text", `<text:p>words` + span("Up", `<draw:frame><draw:text-box><text:p>In m`+span("Up", "2")+span("Level", " or")+` 3m2</text:p></draw:text-box></draw:frame>`) + `</text:p>`, "In m^2 or 3m2\n\nwords"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			text, err := readODT(t, odt(t, styles, "", tt.body+`<text:p>padding for the check</text:p>`))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.TrimSuffix(text, "\n\npadding for the check"); got != tt.want {
				t.Errorf("text = %q, want %q", got, tt.want)
			}
		})
	}
}
