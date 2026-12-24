package extractor

import (
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/testutil/docxtest"
	"github.com/Victoroide/quarry-rag/internal/wordprocessingml"
	"github.com/stretchr/testify/require"
)

const (
	chartPart   = "ppt/charts/chart1.xml"
	diagramPart = "ppt/diagrams/data1.xml"
)

// graphicDeck has a slide with a title, a chart, a diagram, a text box and notes.
func graphicDeck(chart, points string) map[string]string {
	frame := func(inside string) string {
		return `<p:graphicFrame><p:nvGraphicFramePr><p:cNvPr id="9" name="Graphic"/></p:nvGraphicFramePr><a:graphic><a:graphicData>` + inside + `</a:graphicData></a:graphic></p:graphicFrame>`
	}
	var graphics, relationships []string
	office := wordprocessingml.OfficeRelationships
	if chart != "" {
		graphics = append(graphics, frame(`<c:chart xmlns:c="`+wordprocessingml.Chart+`" r:id="c1"/>`))
		relationships = append(relationships, docxtest.Relationship(office, "chart", "c1", "../charts/chart1.xml"))
	}
	if points != "" {
		graphics = append(graphics, frame(`<dgm:relIds xmlns:dgm="`+wordprocessingml.Diagram+`" r:dm="d1" r:lo="d2" r:qs="d3" r:cs="d4"/>`))
		relationships = append(relationships, docxtest.Relationship(office, "diagramData", "d1", "../diagrams/data1.xml"))
	}
	parts := testutil.PPTXDeck(strings.Join(graphics, "") + testutil.PPTXBox("A text box") + testutil.PPTXTitle("Sales"))
	testutil.AddPPTXNotes(parts, 1, "The notes.")
	name := testutil.PPTXSlideRelationshipsName(1)
	parts[name] = strings.Replace(parts[name], "</Relationships>", strings.Join(relationships, "")+"</Relationships>", 1)
	parts[chartPart] = fmt.Sprintf(`<c:chartSpace xmlns:c=%q xmlns:a=%q><c:chart>%s</c:chart></c:chartSpace>`, wordprocessingml.Chart, wordprocessingml.Drawing, chart)
	parts[diagramPart] = fmt.Sprintf(`<dgm:dataModel xmlns:dgm=%q xmlns:a=%q><dgm:ptLst>%s</dgm:ptLst><dgm:cxnLst><dgm:cxn/></dgm:cxnLst></dgm:dataModel>`, wordprocessingml.Diagram, wordprocessingml.Drawing, points)
	return parts
}

func graphicText(t *testing.T, parts map[string]string) string {
	t.Helper()
	text, err := extractPPTX(t, parts)
	require.NoError(t, err)
	text, found := strings.CutPrefix(text, "Sales\n\nA text box\n\n")
	require.True(t, found, text)
	text, found = strings.CutSuffix(text, "[Notes]\nThe notes.")
	require.True(t, found, text)
	return strings.TrimSpace(text)
}

func chartCache(kind, format string, values ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `<c:%sRef><c:f>Sheet1!$A$1</c:f><c:%sCache>`, kind, kind)
	if format != "" {
		b.WriteString(`<c:formatCode>` + format + `</c:formatCode>`)
	}
	fmt.Fprintf(&b, `<c:ptCount val="%d"/>`, len(values))
	for i, value := range values {
		if value != "" {
			fmt.Fprintf(&b, `<c:pt idx="%d"><c:v>%s</c:v></c:pt>`, i, value)
		}
	}
	return b.String() + fmt.Sprintf(`</c:%sCache></c:%sRef>`, kind, kind)
}

func chartSeries(name, categories, values string) string {
	return `<c:ser><c:tx>` + chartCache("str", "", name) + `</c:tx><c:dLbls><c:dLbl><c:tx>` + chartCache("str", "", "label") + `</c:tx></c:dLbl></c:dLbls><c:cat>` + categories + `</c:cat><c:val>` + values + `</c:val></c:ser>`
}

func chartTitle(runs ...string) string {
	return `<c:title><c:tx><c:rich><a:p><a:r><a:t>` + strings.Join(runs, `</a:t></a:r><a:r><a:t>`) + `</a:t></a:r></a:p></c:rich></c:tx></c:title>`
}

func TestPPTXCharts(t *testing.T) {
	regions := chartCache("str", "", "North", "South", "West")
	level := func(points ...string) string {
		var b strings.Builder
		for i, point := range points {
			if point != "" {
				fmt.Fprintf(&b, `<c:pt idx="%d"><c:v>%s</c:v></c:pt>`, i, point)
			}
		}
		return `<c:lvl>` + b.String() + `</c:lvl>`
	}
	quarters := `<c:multiLvlStrRef><c:multiLvlStrCache>` + level("Q1", "Q2", "Q1", "Q2") + level("2025", "", "2026") + `</c:multiLvlStrCache></c:multiLvlStrRef>`
	xy := func(name, x, y string) string {
		return `<c:ser><c:tx><c:v>` + name + `</c:v></c:tx><c:xVal>` + x + `</c:xVal><c:yVal>` + y + `</c:yVal></c:ser>`
	}
	for _, tt := range []struct{ name, chart, want string }{
		{"titles, series and values", chartTitle("Share ", "by region") + `<c:plotArea><c:barChart>` +
			chartSeries("2025", regions, chartCache("num", "0%", "0.28999999999999998", "0.5", "0.21")) + chartSeries("2026", regions, chartCache("num", "0.0%", "0.33300000000000002", "", "0.1")) +
			`</c:barChart><c:catAx>` + chartTitle("Region") + `</c:catAx><c:valAx><c:title><c:tx>` + chartCache("str", "", "Share of sales") + `</c:tx></c:title></c:valAx></c:plotArea>`,
			"Share by region\n\nRegion\n\nShare of sales\n\n2025\t2026\n\nNorth\t29%\t33.3%\n\nSouth\t50%\n\nWest\t21%\t10%"},
		{"a missing first value", chartSeries("a", regions, chartCache("num", "General", "", "2")) + chartSeries("b", regions, chartCache("num", "General", "3", "4")), "a\tb\n\nNorth\t|\t3\n\nSouth\t2\t4"},
		{"numbers", chartSeries("n", "", chartCache("num", "General", "17.600000000000001", "1234567.5", "-3", "1e300", "1e-300", "text")), "n\n\n1\t17.6\n\n2\t1234567.5\n\n3\t-3\n\n4\t1e300\n\n5\t1e-300\n\n6\ttext"},
		{"dates", chartSeries("n", chartCache("num", "yyyy\\-mm\\-dd", "45292", "45658"), chartCache("num", "General", "1", "2")), "n\n\n2024-01-01\t1\n\n2025-01-01\t2"},
		{"years", chartSeries("n", chartCache("num", "General", "2024"), chartCache("num", "General", "1")), "n\n\n2024\t1"},
		{"points", `<c:scatterChart>` + xy("first", chartCache("num", "General", "1", "2"), chartCache("num", "General", "10", "20")) + xy("second", chartCache("num", "General", "5"), chartCache("num", "General", "50")) + `</c:scatterChart>`,
			"first\n\n1\t10\n\n2\t20\n\nsecond\n\n5\t50"},
		{"groups with the same categories", `<c:barChart>` + chartSeries("bars", regions, chartCache("num", "", "1", "2", "3")) + `</c:barChart><c:lineChart>` + chartSeries("line", regions, chartCache("num", "", "4", "5", "6")) + `</c:lineChart>`,
			"bars\tline\n\nNorth\t1\t4\n\nSouth\t2\t5\n\nWest\t3\t6"},
		{"groups with their own categories", `<c:barChart>` + chartSeries("bars", regions, chartCache("num", "", "1", "2")) + chartSeries("more bars", regions, chartCache("num", "", "3")) + `</c:barChart><c:lineChart>` +
			chartSeries("line", chartCache("str", "", "North", "East"), chartCache("num", "", "7", "8")) + chartSeries("second line", chartCache("str", "", "not shown"), chartCache("num", "", "9")) + `</c:lineChart>`,
			"bars\tmore bars\n\nNorth\t1\t3\n\nSouth\t2\n\nline\tsecond line\n\nNorth\t7\t9\n\nEast\t8"},
		{"a group with more categories", `<c:barChart>` + chartSeries("bars", chartCache("str", "", "North"), chartCache("num", "", "1")) + `</c:barChart><c:lineChart>` + chartSeries("line", regions, chartCache("num", "", "4", "5")) + `</c:lineChart>`,
			"bars\tline\n\nNorth\t1\t4\n\nSouth\t|\t5"},
		{"bars and points", chartSeries("bars", regions, chartCache("num", "", "1", "2")) + xy("points", chartCache("num", "", "7"), chartCache("num", "", "8")), "bars\n\nNorth\t1\n\nSouth\t2\n\npoints\n\n7\t8"},
		{"levels of categories", chartSeries("n", `<c:multiLvlStrRef><c:multiLvlStrCache><c:lvl><c:pt idx="0"><c:v>May</c:v></c:pt></c:lvl><c:lvl><c:pt idx="0"><c:v>2026</c:v></c:pt></c:lvl></c:multiLvlStrCache></c:multiLvlStrRef>`, chartCache("num", "", "1")), "n\n\n2026\n\nMay\t1"},
		{"two years of quarters", chartSeries("a", quarters, chartCache("num", "", "1", "2", "3", "4")) + chartSeries("b", quarters, chartCache("num", "", "5", "6", "7", "8")),
			"a\tb\n\n2025\n\nQ1\t1\t5\n\nQ2\t2\t6\n\n2026\n\nQ1\t3\t7\n\nQ2\t4\t8"},
		{"a series without a name", strings.Replace(chartSeries("none", regions, chartCache("num", "", "1")), "<c:v>none</c:v>", "", 1) + chartSeries("b", regions, chartCache("num", "", "2")), "|\tb\n\nNorth\t1\t2"},
		{"decimal places of a share", chartSeries("n", regions, chartCache("num", `0.00%_);\(0.00%\)`, "0.0525", "0.0004", "0.99951")), "n\n\nNorth\t5.25%\n\nSouth\t0.04%\n\nWest\t99.95%"},
		{"a percent sign as text", chartSeries("n", regions, chartCache("num", `0\%`, "29")) + chartSeries("m", regions, chartCache("num", `0"%"`, "7")), "n\tm\n\nNorth\t29\t7"},
		{"all digits", chartSeries("n", regions, chartCache("num", "General", "1234567890123", "1234567890.1234", "0.30000000000000004")), "n\n\nNorth\t1234567890123\n\nSouth\t1234567890.1234\n\nWest\t0.3"},
		{"categories of digits", chartSeries("n", chartCache("str", "", "1.10", "007"), chartCache("num", "", "1", "2")), "n\n\n1.10\t1\n\n007\t2"},
		{"dates without a year", chartSeries("n", chartCache("num", `[$-409]d\-mmm;@`, "45292"), chartCache("num", "", "1")), "n\n\n2024-01-01\t1"},
		{"a title of two lines", strings.Replace(chartTitle("Sales", "2026"), "</a:r><a:r>", "</a:r><a:br/><a:r>", 1), "Sales 2026"},
		{"a filtered series", chartSeries("shown", regions, chartCache("num", "", "1")) + `<c:extLst><c:ext>` + chartSeries("filtered", regions, chartCache("num", "", "2")) + `</c:ext></c:extLst>`, "shown\n\nNorth\t1"},
		{"no text", `<c:autoTitleDeleted val="1"/>`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) { require.Equal(t, tt.want, graphicText(t, graphicDeck(tt.chart, ""))) })
	}
}

func TestPPTXChartDatesFrom1904(t *testing.T) {
	parts := graphicDeck(chartSeries("n", chartCache("num", "yyyy", "43830"), chartCache("num", "", "1")), "")
	for setting, want := range map[string]string{"": "2024-01-01", ` val="1"`: "2024-01-01", ` val="0"`: "2019-12-31"} {
		changed := maps.Clone(parts)
		changed[chartPart] = strings.Replace(parts[chartPart], "<c:chart>", "<c:date1904"+setting+"/><c:chart>", 1)
		require.Equal(t, "n\n\n"+want+"\t1", graphicText(t, changed))
	}
}

// A long number format is examined once, not for every value.
func TestPPTXChartWithALongFormat(t *testing.T) {
	values := strings.Split(strings.Repeat("1 ", 40_000), " ")
	start := time.Now()
	text := graphicText(t, graphicDeck(chartSeries("n", "", chartCache("num", strings.Repeat("0", 900_000)+"%", values...)), ""))
	require.Contains(t, text, "\n\n40000\t100%")
	require.Less(t, time.Since(start), 20*time.Second)
}

func TestPPTXDiagrams(t *testing.T) {
	point := func(attributes, properties, text string) string {
		return `<dgm:pt modelId="1"` + attributes + `><dgm:prSet` + properties + `/><dgm:spPr/><dgm:t><a:bodyPr/>` + testutil.PPTXParagraph(text) + `</dgm:t></dgm:pt>`
	}
	points := point(` type="doc"`, "", "document") + point("", "", "Plan") + point(` type="node"`, ` phldr="0"`, "Build") + point(` type="parTrans"`, "", "transition") +
		point("", ` phldrT="[Text]" phldr="1"`, "[Text]") + point(` type="asst"`, "", "Assistant") + point(` type="pres"`, "", "layout")
	require.Equal(t, "Plan\n\nBuild\n\nAssistant", graphicText(t, graphicDeck("", points)))
	chart := chartSeries("n", "", chartCache("num", "", "1"))
	require.Equal(t, "n\n\n1\t1\n\nPlan", graphicText(t, graphicDeck(chart, point("", "", "Plan"))))

	hidden := graphicDeck(chart, points)
	hidden[testutil.PPTXSlideName(1)] = strings.ReplaceAll(hidden[testutil.PPTXSlideName(1)], `name="Graphic"`, `name="Graphic" hidden="1"`)
	require.Empty(t, graphicText(t, hidden))
}

func TestPPTXRefusesDamagedGraphics(t *testing.T) {
	chart := chartSeries("n", "", chartCache("num", "", "1"))
	slide := testutil.PPTXSlideName(1)
	relationships := testutil.PPTXSlideRelationshipsName(1)
	for name, tt := range map[string]struct {
		change func(parts map[string]string)
		want   string
	}{
		"missing chart": {func(parts map[string]string) { delete(parts, chartPart) }, "missing part"},
		"unknown chart": {func(parts map[string]string) {
			parts[slide] = strings.Replace(parts[slide], `r:id="c1"`, `r:id="c7"`, 1)
		}, "missing DOCX chart relationship"},
		"chart that is a slide": {func(parts map[string]string) { parts[chartPart] = parts[slide] }, "expected a single chartSpace XML root"},
		"external diagram": {func(parts map[string]string) {
			parts[relationships] = strings.Replace(parts[relationships], `Target="../diagrams/data1.xml"`, `Target="https://example.invalid/" TargetMode="External"`, 1)
		}, "not internal"},
		"sample text outside a point": {func(parts map[string]string) {
			parts[diagramPart] = strings.Replace(parts[diagramPart], `<dgm:ptLst>`, `<dgm:ptLst><dgm:prSet phldr="1"/>`, 1)
		}, "outside a shape"},
		"sample text in a run": {func(parts map[string]string) {
			parts[diagramPart] = strings.Replace(parts[diagramPart], `<dgm:ptLst>`, `<dgm:ptLst><dgm:pt><a:r><a:rPr><dgm:prSet phldr="1"/></a:rPr></a:r></dgm:pt>`, 1)
		}, "outside a shape"},
		"sample text after text": {func(parts map[string]string) {
			parts[diagramPart] = strings.Replace(parts[diagramPart], `</dgm:t>`, `<a:p><dgm:prSet phldr="1"/></a:p></dgm:t>`, 1)
		}, "after its text"},
		"value far away": {func(parts map[string]string) {
			parts[chartPart] = strings.ReplaceAll(parts[chartPart], `idx="0"`, `idx="2000000000"`)
		}, ErrContentTooLarge.Error()},
		"many series": {func(parts map[string]string) {
			parts[chartPart] = strings.Replace(parts[chartPart], `<c:ser>`, strings.Repeat(`<c:ser/>`, 1_000_000)+`<c:ser>`, 1)
		}, ErrContentTooLarge.Error()},
		"long value": {func(parts map[string]string) {
			parts[chartPart] = strings.Replace(parts[chartPart], `>1<`, `>`+strings.Repeat("1", 1_000_001)+`<`, 1)
		}, ErrContentTooLarge.Error()},
		// The reader stops at the limit and does not come to the damaged end.
		"many series without a value": {func(parts map[string]string) {
			parts[chartPart] = strings.TrimSuffix(parts[chartPart], "</c:chartSpace>") + "</damaged>"
			parts[chartPart] = strings.Replace(parts[chartPart], `</c:ser>`, `</c:ser>`+strings.Repeat(`<c:ser/>`, 1_000_000), 1)
		}, ErrContentTooLarge.Error()},
		"wide rows": {func(parts map[string]string) {
			parts[chartPart] = strings.TrimSuffix(parts[chartPart], "</c:chartSpace>") + "</damaged>"
			parts[chartPart] = strings.Replace(parts[chartPart], `<c:ser>`, strings.Repeat(`<c:ser/>`, 2_000)+chartSeries("n", "", chartCache("num", "", strings.Split(strings.Repeat("1 ", 2_000), " ")...))+`<c:ser>`, 1)
		}, ErrContentTooLarge.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			parts := graphicDeck(chart, `<dgm:pt><dgm:t>`+testutil.PPTXParagraph("Plan")+`</dgm:t></dgm:pt>`)
			_, err := extractPPTX(t, parts)
			require.NoError(t, err)
			tt.change(parts)
			_, err = extractPPTX(t, parts)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

// A chart that a slide shows many times is looked up and read once, also when many
// relationships have its ID.
func TestPPTXReadsAChartOnce(t *testing.T) {
	parts := graphicDeck(chartSeries("n", "", chartCache("num", "", "1")), "")
	relationships := testutil.PPTXSlideRelationshipsName(1)
	link := docxtest.Relationship(wordprocessingml.OfficeRelationships, "chart", "c1", "../charts/chart1.xml")
	parts[relationships] = strings.Replace(parts[relationships], link, strings.Repeat(link, 5_000), 1)
	name := testutil.PPTXSlideName(1)
	frame := parts[name][strings.Index(parts[name], "<p:graphicFrame>") : strings.Index(parts[name], "</p:graphicFrame>")+len("</p:graphicFrame>")]
	parts[name] = strings.Replace(parts[name], frame, strings.Repeat(frame, 40_000), 1)
	start := time.Now()
	require.Equal(t, "n\n\n1\t1", graphicText(t, parts))
	require.Less(t, time.Since(start), 20*time.Second)
}

// chartSlides has two slides that show the same chart, and a third slide.
func chartSlides(chart, third string) map[string]string {
	frame := `<p:graphicFrame><a:graphic><a:graphicData><c:chart xmlns:c="` + wordprocessingml.Chart + `" r:id="c1"/></a:graphicData></a:graphic></p:graphicFrame>`
	parts := testutil.PPTXDeck(frame, frame, third)
	for number := range 2 {
		parts[testutil.PPTXSlideRelationshipsName(number+1)] = docxtest.Relationships(docxtest.Relationship(wordprocessingml.OfficeRelationships, "chart", "c1", "../charts/chart1.xml"))
	}
	parts[chartPart] = `<c:chartSpace xmlns:c="` + wordprocessingml.Chart + `">` + chart + `</c:chartSpace>`
	return parts
}

func TestPPTXChartOfTwoSlides(t *testing.T) {
	text, err := extractPPTX(t, chartSlides(chartSeries("Share", chartCache("str", "", "North"), chartCache("num", "", "1")), ""))
	require.NoError(t, err)
	require.Equal(t, []string{"Share\n\nNorth\t1", "", ""}, strings.Split(text, domain.SlideBreak))
}

// The text of a chart counts, so the reader does not come to the damaged slide.
func TestPPTXCountsTheTextOfCharts(t *testing.T) {
	half := strings.Repeat("a", domain.MaxContentBytes/2+1)
	parts := chartSlides(chartSeries(half, "", chartCache("num", "", "1")), testutil.PPTXBox(half)+"</damaged>")
	_, err := extractPPTX(t, parts)
	require.ErrorIs(t, err, ErrContentTooLarge)
}
