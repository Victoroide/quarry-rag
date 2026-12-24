package testutil

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/testutil/docxtest"
	"github.com/Victoroide/quarry-rag/internal/wordprocessingml"
)

// PPTXMain is the name of the main part of a deck.
const PPTXMain = "ppt/presentation.xml"

// PPTXSlideName returns the name of the part of a slide, counted from one.
func PPTXSlideName(number int) string { return fmt.Sprintf("ppt/slides/slide%d.xml", number) }

// PPTXSlideRelationshipsName returns the name of the relationship part of a slide.
func PPTXSlideRelationshipsName(number int) string {
	return fmt.Sprintf("ppt/slides/_rels/slide%d.xml.rels", number)
}

// PPTXDeck returns the parts of a presentation whose slides have the given shape trees.
func PPTXDeck(trees ...string) map[string]string {
	office := wordprocessingml.OfficeRelationships
	parts := map[string]string{
		"_rels/.rels": docxtest.Relationships(docxtest.Relationship(office, "officeDocument", "r1", PPTXMain)),
	}
	var list strings.Builder
	slides := make([]string, 0, len(trees))
	for i, tree := range trees {
		id := fmt.Sprintf("r%d", i+1)
		slides = append(slides, docxtest.Relationship(office, "slide", id, fmt.Sprintf("slides/slide%d.xml", i+1)))
		fmt.Fprintf(&list, `<p:sldId id="%d" r:id="%s"/>`, 256+i, id)
		parts[PPTXSlideName(i+1)] = PPTXStory("sld", tree)
	}
	parts["ppt/_rels/presentation.xml.rels"] = docxtest.Relationships(slides...)
	parts[PPTXMain] = fmt.Sprintf(`<p:presentation xmlns:p=%q xmlns:r=%q><p:sldIdLst>%s</p:sldIdLst></p:presentation>`,
		wordprocessingml.Presentation, office, list.String())
	return parts
}

// PPTXPackage writes the parts of a deck with these shape trees to a ZIP archive.
func PPTXPackage(t testing.TB, trees ...string) []byte {
	t.Helper()
	return docxtest.Package(t, PPTXDeck(trees...))
}

// PPTXStory wraps a shape tree in a slide (sld) or notes root.
func PPTXStory(root, tree string) string {
	return fmt.Sprintf(`<p:%s xmlns:p=%q xmlns:a=%q xmlns:r=%q xmlns:m=%q xmlns:mc=%q xmlns:a14=%q>`+
		`<p:cSld><p:spTree><p:nvGrpSpPr><p:cNvPr id="1" name=""/></p:nvGrpSpPr>%s</p:spTree></p:cSld></p:%s>`,
		root, wordprocessingml.Presentation, wordprocessingml.Drawing, wordprocessingml.OfficeRelationships,
		wordprocessingml.Math, wordprocessingml.Compatibility, wordprocessingml.Drawing2010, tree, root)
}

// HidePPTXSlide makes a slide hidden.
func HidePPTXSlide(parts map[string]string, number int) {
	name := PPTXSlideName(number)
	parts[name] = strings.Replace(parts[name], "<p:sld ", `<p:sld show="0" `, 1)
}

// AddPPTXNotes gives a slide speaker notes with one paragraph. The page number and the
// free box beside them are not part of the notes.
func AddPPTXNotes(parts map[string]string, number int, text string) {
	name := fmt.Sprintf("notesSlide%d.xml", number)
	parts["ppt/notesSlides/"+name] = PPTXStory("notes", PPTXShape(`type="sldNum"`, PPTXParagraph("7"))+PPTXShape(`type="body" idx="1"`, PPTXParagraph(text))+PPTXBox("Box on the notes page"))
	parts[PPTXSlideRelationshipsName(number)] = docxtest.Relationships(
		docxtest.Relationship(wordprocessingml.OfficeRelationships, "notesSlide", "n1", "../notesSlides/"+name))
}

// PPTXShape returns a shape with a text body. placeholder holds the attributes of its
// placeholder and is empty for a plain text box.
func PPTXShape(placeholder, paragraphs string) string {
	if placeholder != "" {
		placeholder = "<p:ph " + placeholder + "/>"
	}
	return `<p:sp><p:nvSpPr><p:cNvPr id="2" name="Shape"/><p:cNvSpPr/><p:nvPr>` + placeholder + `</p:nvPr></p:nvSpPr>` +
		`<p:spPr/><p:txBody><a:bodyPr/><a:lstStyle/>` + paragraphs + `</p:txBody></p:sp>`
}

// PPTXTitle returns the title shape of a slide.
func PPTXTitle(text string) string { return PPTXShape(`type="title"`, PPTXParagraph(text)) }

// PPTXBox returns a text box with one paragraph.
func PPTXBox(text string) string { return PPTXShape("", PPTXParagraph(text)) }

// PPTXParagraph wraps text in a DrawingML paragraph and run.
func PPTXParagraph(text string) string {
	return `<a:p><a:r><a:rPr lang="en-US"/><a:t>` + text + `</a:t></a:r></a:p>`
}
