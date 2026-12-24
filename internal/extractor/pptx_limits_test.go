package extractor

import (
	"context"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/testutil/docxtest"
	"github.com/Victoroide/quarry-rag/internal/wordprocessingml"
	"github.com/stretchr/testify/require"
)

func nestedGroups(depth int, inside string) string {
	return strings.Repeat(`<p:grpSp><p:nvGrpSpPr><p:cNvPr id="1" name="g"/></p:nvGrpSpPr>`, depth) + inside + strings.Repeat(`</p:grpSp>`, depth)
}

func TestPPTXRefusesDamagedPackages(t *testing.T) {
	office := wordprocessingml.OfficeRelationships
	const list = "ppt/_rels/presentation.xml.rels"
	slideRelationships := func(second string) string {
		return docxtest.Relationships(docxtest.Relationship(office, "slide", "r1", "slides/slide1.xml"), second)
	}
	late := `<p:cNvPr id="1" name="x" hidden="1"/>`
	for name, tt := range map[string]struct {
		change func(parts map[string]string)
		want   string
	}{
		"slide listed twice": {func(parts map[string]string) {
			parts[list] = slideRelationships(docxtest.Relationship(office, "slide", "r2", "slides/slide1.xml"))
		}, "listed twice"},
		"main part as a slide": {func(parts map[string]string) {
			parts[list] = slideRelationships(docxtest.Relationship(office, "slide", "r2", "presentation.xml"))
		}, "listed twice"},
		"external slide": {func(parts map[string]string) {
			parts[list] = slideRelationships(`<Relationship Id="r2" Type="` + office + `/slide" Target="https://example.invalid/s.xml" TargetMode="External"/>`)
		}, "not internal"},
		"slide outside the package": {func(parts map[string]string) {
			parts[list] = slideRelationships(docxtest.Relationship(office, "slide", "r2", "../../slide2.xml"))
		}, "invalid package target"},
		"no relationship for a slide": {func(parts map[string]string) { parts[list] = slideRelationships("") }, "missing DOCX slide relationship"},
		"missing slide":               {func(parts map[string]string) { delete(parts, testutil.PPTXSlideName(2)) }, "missing part"},
		"notes that are a slide": {func(parts map[string]string) {
			parts[testutil.PPTXSlideRelationshipsName(1)] = docxtest.Relationships(docxtest.Relationship(office, "notesSlide", "n1", "slide2.xml"))
		}, "expected a single notes XML root"},
		"document type": {func(parts map[string]string) {
			parts[testutil.PPTXSlideName(1)] = "<!DOCTYPE x>" + parts[testutil.PPTXSlideName(1)]
		}, "directives are unsupported"},
		"truncated slide": {func(parts map[string]string) {
			parts[testutil.PPTXSlideName(1)] = strings.TrimSuffix(parts[testutil.PPTXSlideName(1)], "</p:sld>")
		}, "incomplete sld XML"},
		"slide break in the text": {func(parts map[string]string) {
			parts[testutil.PPTXSlideName(1)] = testutil.PPTXStory("sld", testutil.PPTXBox("one\ftwo"))
		}, "parse XML"},
		"slide break as a reference": {func(parts map[string]string) {
			parts[testutil.PPTXSlideName(1)] = testutil.PPTXStory("sld", testutil.PPTXBox("one&#12;two"))
		}, "parse XML"},
		"markup that must be understood": {func(parts map[string]string) {
			parts[testutil.PPTXSlideName(1)] = testutil.PPTXStory("sld", `<p:sp xmlns:x="urn:x" mc:MustUnderstand="x"/>`)
		}, "unsupported namespace"},
		"deep groups": {func(parts map[string]string) {
			parts[testutil.PPTXSlideName(1)] = testutil.PPTXStory("sld", nestedGroups(300, testutil.PPTXBox("deep")))
		}, "maximum depth"},
		"placeholder after text": {func(parts map[string]string) {
			parts[testutil.PPTXSlideName(1)] = testutil.PPTXStory("sld", testutil.PPTXShape("", `<a:p><a:r><p:ph type="ftr"/><a:t>a</a:t></a:r></a:p>`))
		}, "after its text"},
		"hidden after text": {func(parts map[string]string) {
			parts[testutil.PPTXSlideName(1)] = testutil.PPTXStory("sld", testutil.PPTXShape("", `<a:p><a:r><a:t>a</a:t>`+late+`</a:r></a:p>`)+testutil.PPTXBox("b"))
		}, "after its text"},
		"hidden in a bare paragraph": {func(parts map[string]string) {
			parts[testutil.PPTXSlideName(1)] = testutil.PPTXStory("sld", `<p:sp><a:p><a:r>`+late+`</a:r></a:p></p:sp>`+testutil.PPTXBox("b"))
		}, "after its text"},
		"group hidden after text": {func(parts map[string]string) {
			parts[testutil.PPTXSlideName(1)] = testutil.PPTXStory("sld", `<p:grpSp>`+testutil.PPTXBox("b")+late+`</p:grpSp>`)
		}, "after its text"},
		"hidden in equations": {func(parts map[string]string) {
			math := `<a:p><a14:m><m:oMath><m:d><m:e>` + late + `</m:e></m:d></m:oMath></a14:m></a:p>`
			parts[testutil.PPTXSlideName(1)] = testutil.PPTXStory("sld", strings.Repeat(testutil.PPTXShape("", math), 300)+testutil.PPTXBox("b"))
		}, "after its text"},
		"footer around an equation": {func(parts map[string]string) {
			math := `<p:sp><m:d><m:e><p:ph type="ftr"/></m:e></m:d></p:sp>`
			parts[testutil.PPTXSlideName(1)] = testutil.PPTXStory("sld", testutil.PPTXShape("", `<a:p>`+strings.Repeat(math, 300)+`</a:p>`)+testutil.PPTXBox("b"))
		}, "after its text"},
		"hidden in the properties of a run": {func(parts map[string]string) {
			parts[testutil.PPTXSlideName(1)] = testutil.PPTXStory("sld", `<p:sp><a:r><a:rPr>`+late+`</a:rPr></a:r></p:sp>`+testutil.PPTXBox("b"))
		}, "after its text"},
		"placeholder far below its shape": {func(parts map[string]string) {
			parts[testutil.PPTXSlideName(1)] = testutil.PPTXStory("sld", `<p:sp><p:x><p:x><p:x><p:ph type="ftr"/></p:x></p:x></p:x></p:sp>`+testutil.PPTXBox("b"))
		}, "after its text"},
		"footer in the text of a run": {func(parts map[string]string) {
			run := `<p:sp><a:r><a:t><p:ph type="ftr"/></a:t></a:r></p:sp>`
			parts[testutil.PPTXSlideName(1)] = testutil.PPTXStory("sld", testutil.PPTXShape("", `<a:p>`+run+`</a:p>`)+testutil.PPTXBox("b"))
		}, "after its text"},
	} {
		t.Run(name, func(t *testing.T) {
			parts := testutil.PPTXDeck(testutil.PPTXBox("First slide"), testutil.PPTXBox("Second slide"))
			tt.change(parts)
			_, err := extractPPTX(t, parts)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

// Notes that two slides share, or that lead back to a slide, are read once.
func TestPPTXReadsEachPartOnce(t *testing.T) {
	parts := testutil.PPTXDeck(testutil.PPTXBox("First slide"), testutil.PPTXBox("Second slide"), testutil.PPTXBox("Third slide"))
	testutil.AddPPTXNotes(parts, 1, "Shared notes.")
	parts[testutil.PPTXSlideRelationshipsName(2)] = parts[testutil.PPTXSlideRelationshipsName(1)]
	parts[testutil.PPTXSlideRelationshipsName(3)] = docxtest.Relationships(docxtest.Relationship(wordprocessingml.OfficeRelationships, "notesSlide", "n1", "slide3.xml"))
	text, err := extractPPTX(t, parts)
	require.NoError(t, err)
	require.Equal(t, "First slide\n\n[Notes]\nShared notes."+domain.SlideBreak+"Second slide"+domain.SlideBreak+"Third slide", text)
}

func TestPPTXSlideLimit(t *testing.T) {
	trees := make([]string, domain.MaxPDFPages+1)
	for i := range trees {
		trees[i] = testutil.PPTXBox("text")
	}
	_, err := extractPPTX(t, testutil.PPTXDeck(trees...))
	require.ErrorContains(t, err, "maximum of 1000 slides")
	text, err := extractPPTX(t, testutil.PPTXDeck(trees[1:]...))
	require.NoError(t, err)
	require.Equal(t, domain.MaxPDFPages-1, strings.Count(text, domain.SlideBreak))
}

func TestPPTXTextLimit(t *testing.T) {
	half := testutil.PPTXBox(strings.Repeat("a", domain.MaxContentBytes/2))
	text, err := extractPPTX(t, testutil.PPTXDeck(half, testutil.PPTXBox(strings.Repeat("b", domain.MaxContentBytes/2-len(domain.SlideBreak)))))
	require.NoError(t, err)
	require.Len(t, text, domain.MaxContentBytes)
	_, err = extractPPTX(t, testutil.PPTXDeck(half, half))
	require.ErrorIs(t, err, ErrContentTooLarge)
	// The reader stops at the limit and does not come to the damaged slide.
	parts := testutil.PPTXDeck(half, half, testutil.PPTXBox("a"), "")
	parts[testutil.PPTXSlideName(4)] = "damaged"
	_, err = extractPPTX(t, parts)
	require.ErrorIs(t, err, ErrContentTooLarge)
	numbers := testutil.PPTXShape("", strings.Repeat(numbered("arabicPeriod", "", "1"), 130_000))
	_, err = extractPPTX(t, testutil.PPTXDeck(numbers))
	require.ErrorIs(t, err, ErrContentTooLarge)
}

// What detection has read counts against the limit of the XML.
func TestPPTXCountsTheWorkOfDetection(t *testing.T) {
	deck := string(testutil.PPTXPackage(t, testutil.PPTXBox("First slide")))
	_, err := New(FileTypePPTX).Extract(withDOCXDetectionWork(t.Context(), maxDOCXXMLWorkBytes-1), strings.NewReader(deck))
	require.ErrorContains(t, err, "cumulative DOCX XML")
}

// Every depth gives the text or the error, also where the reader adds a level.
func TestPPTXDepthLimit(t *testing.T) {
	shape := testutil.PPTXShape("", `<a:p><a:r><a:rPr baseline="1"/><a:t>readable text</a:t></a:r><a:br/></a:p>`)
	refused := 0
	for depth := 235; depth < 260; depth++ {
		text, err := extractPPTX(t, testutil.PPTXDeck(nestedGroups(depth, shape)))
		if err != nil {
			require.ErrorContains(t, err, "maximum depth")
			refused++
			continue
		}
		require.Zero(t, refused)
		require.Equal(t, "readable text", text)
	}
	require.Positive(t, refused)
	require.Less(t, refused, 25)
}

func TestPPTXStopsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := New(FileTypePPTX).Extract(ctx, strings.NewReader(string(testutil.PPTXPackage(t, testutil.PPTXBox("First slide")))))
	require.ErrorIs(t, err, context.Canceled)
}
