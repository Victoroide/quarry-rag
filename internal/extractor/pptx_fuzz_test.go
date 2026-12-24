package extractor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/testutil/docxtest"
)

// FuzzPPTXSlide changes the markup of a slide and of its notes. A changed package would
// rarely pass the checksum of its parts.
func FuzzPPTXSlide(f *testing.F) {
	numbers := `<a:p><a:pPr lvl="1"><a:buAutoNum type="romanLcParenR" startAt="3"/></a:pPr><a:r><a:rPr baseline="-1"/><a:t>x</a:t></a:r><a:br/><a:fld type="TxLink"><a:pPr/><a:t>y</a:t></a:fld></a:p>`
	table := `<p:graphicFrame><p:nvGraphicFramePr><p:cNvPr id="1" name=""/></p:nvGraphicFramePr><a:tbl><a:tr><a:tc gridSpan="2"><a:txBody>` + numbers + `</a:txBody></a:tc><a:tc hMerge="1"/></a:tr></a:tbl></p:graphicFrame>`
	equation := testutil.PPTXShape("", `<a:p><a14:m><m:oMath><m:d><m:e><m:r><a:rPr/><m:t>a+1</m:t></m:r></m:e></m:d></m:oMath></a14:m></a:p>`)
	for _, tree := range []string{
		testutil.PPTXTitle("Title") + testutil.PPTXShape("", numbers),
		table + `<p:grpSp><p:nvGrpSpPr><p:cNvPr id="1" name="" hidden="1"/></p:nvGrpSpPr>` + testutil.PPTXBox("grouped") + `</p:grpSp>`,
		`<mc:AlternateContent><mc:Choice Requires="a14">` + equation + `</mc:Choice><mc:Fallback>` + testutil.PPTXBox("picture") + `</mc:Fallback></mc:AlternateContent>`,
		testutil.PPTXShape(`type="body"`, testutil.PPTXParagraph("Notes")) + testutil.PPTXShape(`type="ftr"`, testutil.PPTXParagraph("Footer")),
		`<p:sp><a:p><a:r><p:cNvPr hidden="1"/></a:r></a:p></p:sp>`,
		`<p:sp><a:r><a:rPr><p:ph type="ftr"/></a:rPr></a:r></p:sp>`,
	} {
		f.Add(tree)
	}
	f.Fuzz(func(t *testing.T, tree string) {
		if len(tree) > 64<<10 || strings.Contains(tree, "</p:spTree") {
			t.Skip()
		}
		// Whatever stands before it, a box at the end of a slide is read or the file refused.
		const last = "Last box of the slide"
		parts := testutil.PPTXDeck(tree+testutil.PPTXBox(last), testutil.PPTXBox("Last slide of the deck"))
		testutil.AddPPTXNotes(parts, 2, "Notes")
		parts["ppt/notesSlides/notesSlide2.xml"] = testutil.PPTXStory("notes", tree)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		text, err := New(FileTypePPTX).Extract(ctx, strings.NewReader(string(docxtest.Package(t, parts))))
		if errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("extraction took 5 seconds")
		}
		if err != nil {
			return
		}
		if !utf8.ValidString(text) || strings.ContainsRune(text, 0) || len(text) > domain.MaxContentBytes {
			t.Fatalf("invalid or excessive text of %d bytes", len(text))
		}
		slides := strings.Split(text, "\f")
		if len(slides) != 2 || !strings.HasPrefix(slides[1], "Last slide of the deck") {
			t.Fatalf("%d slides, the last is %q", len(slides), slides[len(slides)-1])
		}
		if !strings.HasSuffix(strings.TrimSpace(slides[0]), last) {
			t.Fatalf("the first slide ends with %q", slides[0][max(0, len(slides[0])-100):])
		}
	})
}
