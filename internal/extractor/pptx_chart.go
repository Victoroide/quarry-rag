package extractor

import (
	"cmp"
	"encoding/xml"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// slideChart reads a chart: its titles, the names of its series, and the stored values
// as one row for each category. A chart of points has one block of rows for each series,
// and so has a group of series, such as the lines above bars, with categories of its own.
type slideChart struct {
	textBytes int
	written   int // Of the chart alone.
	path      []string
	value     strings.Builder // Of the open element.
	format    chartFormat     // Of the values that follow.
	point     int             // The index of the open value.
	level     int             // Of the open categories, from 1 for the closest, or zero.
	day0      int             // What the dates of the file add to those from 1900.

	titles []string
	title  strings.Builder
	names  []string // Of the series of the open block.
	rows   []chartRow
	points bool // The open series has values on both axes.
	blocks []string

	groupStarts bool       // No series of the open group has ended.
	shared      []chartRow // Of the groups before, while the first categories of a group are read.
	sharedBytes [2]int     // The text and the written bytes before these categories.
}

type chartRow struct {
	above []string // The higher levels that begin here, the closest first.
	name  string
	cells []byte // Each value after a tab.
	count int    // Of the tabs.
}

// chartGap stands for a missing value or name before others. White space is not kept
// in chunks, so the values after it would move to another series.
const chartGap = "|"

func (c *slideChart) in(name string) bool { return slices.Contains(c.path, name) }

func (c *slideChart) add(n int) error {
	c.textBytes += n
	c.written += n
	return checkTextLimit(c.textBytes)
}

func (c *slideChart) visit(token xml.Token, _ int) error {
	switch element := token.(type) {
	case xml.StartElement:
		name := element.Name.Local
		c.path = append(c.path, name)
		c.value.Reset()
		if c.in("extLst") {
			return nil // Such as the series that a filter hides.
		}
		switch name {
		case "barChart", "bar3DChart", "lineChart", "line3DChart", "areaChart", "area3DChart", "pieChart", "pie3DChart", "doughnutChart",
			"ofPieChart", "radarChart", "stockChart", "surfaceChart", "surface3DChart":
			c.groupStarts = true
		case "cat":
			if c.groupStarts && len(c.rows) > 0 {
				c.shared, c.rows, c.sharedBytes = c.rows, nil, [2]int{c.textBytes, c.written}
			}
		case "ser":
			c.names = append(c.names, "")
			return c.add(1 + len(chartGap))
		case "date1904":
			if value := plainAttr(element, "val"); value == "" || isXMLTrue(value) {
				c.day0 = 1462
			}
		case "xVal":
			c.endBlockBefore() // Such as that of the bars of the same chart.
			c.points = true
		case "numCache", "numLit":
			c.format, c.point, c.level = chartFormat{}, -1, 0
		case "strCache", "strLit", "multiLvlStrCache":
			c.format, c.point, c.level = chartFormat{kind: chartText}, -1, 0
		case "lvl":
			c.level++
		case "pt":
			index, err := strconv.Atoi(plainAttr(element, "idx"))
			if err != nil {
				index = -1
			}
			c.point = index
		}
	case xml.CharData:
		if len(c.path) > 0 {
			switch c.path[len(c.path)-1] {
			case "t", "v", "formatCode":
				if err := checkTextLimit(c.textBytes + c.value.Len() + len(element)); err != nil {
					return err
				}
				c.value.Write(element)
			}
		}
	case xml.EndElement:
		if len(c.path) == 0 {
			return nil
		}
		err := c.end(element.Name.Local, c.value.String())
		c.path = c.path[:len(c.path)-1]
		c.value.Reset()
		return err
	}
	return nil
}

func (c *slideChart) end(name, value string) error {
	if c.in("extLst") {
		return nil
	}
	switch name {
	case "t":
		if c.in("title") {
			c.title.WriteString(value)
			return c.add(len(value))
		}
	case "p", "br":
		if c.in("title") {
			c.title.WriteByte(' ')
		}
	case "title":
		if title := strings.Join(strings.Fields(c.title.String()), " "); title != "" {
			c.titles = append(c.titles, title)
		}
		c.title.Reset()
	case "formatCode":
		c.format = newChartFormat(value)
	case "v":
		return c.endValue(strings.TrimSpace(value))
	case "cat":
		c.endCategories()
	case "ser":
		c.groupStarts = false
		if c.points {
			c.endBlock()
		}
	}
	return nil
}

// endCategories joins a new group of series with the groups before it if the categories
// are the same, and gives it a block of its own if not.
func (c *slideChart) endCategories() {
	if c.shared == nil {
		return
	}
	own, shared := c.rows, c.shared
	c.rows, c.shared = shared, nil
	common := min(len(own), len(shared))
	if !slices.EqualFunc(own[:common], shared[:common], func(a, b chartRow) bool {
		return a.name == b.name && slices.Equal(a.above, b.above)
	}) {
		c.endBlockBefore()
		c.rows = own
		return
	}
	if common < len(own) {
		c.rows = slices.Concat(shared, own[common:])
		return
	}
	c.textBytes, c.written = c.sharedBytes[0], c.sharedBytes[1] // They are written once.
}

// endBlockBefore ends the block of the series before the open one.
func (c *slideChart) endBlockBefore() {
	last := len(c.names) - 1
	if last < 0 {
		return
	}
	own := c.names[last]
	c.names = c.names[:last]
	c.endBlock()
	c.names = []string{own}
}

func (c *slideChart) endValue(value string) error {
	series := len(c.names) - 1
	switch {
	case c.in("title"): // Of a cell of the workbook.
		c.title.WriteString(value)
		return c.add(len(value))
	case series < 0 || value == "" || c.in("dLbls"):
		return nil
	case c.in("tx"):
		c.names[series] = value
		return c.add(len(value))
	case c.point < 0:
		return nil
	case c.in("cat"), c.in("xVal"):
		row, err := c.row(c.point)
		switch {
		case err != nil:
			return err
		case c.level > 1:
			if len(row.above) >= c.level-1 {
				return nil
			}
			row.above = append(row.above, value)
			return c.add(len(value))
		case row.name != "":
			return nil // All series share the categories.
		}
		row.name = c.shown(value)
		return c.add(len(row.name))
	case c.in("val"), c.in("yVal"):
		row, err := c.row(c.point)
		if err != nil || row.count > series {
			return err
		}
		gaps := series - row.count
		value = c.shown(value)
		if err := c.add(gaps*len("\t"+chartGap) + len("\t") + len(value)); err != nil {
			return err
		}
		row.cells = append(append(row.cells, strings.Repeat("\t"+chartGap, gaps)+"\t"...), value...)
		row.count = series + 1
	}
	return nil
}

func (c *slideChart) row(index int) (*chartRow, error) {
	for len(c.rows) <= index {
		if err := c.add(1); err != nil {
			return nil, err
		}
		c.rows = append(c.rows, chartRow{})
	}
	return &c.rows[index], nil
}

// endBlock writes the names of the series and the rows below them.
func (c *slideChart) endBlock() {
	var lines []string
	if slices.ContainsFunc(c.names, func(name string) bool { return name != "" }) {
		for i, name := range c.names {
			c.names[i] = cmp.Or(name, chartGap)
		}
		lines = append(lines, strings.Join(c.names, "\t"))
	}
	for i, row := range c.rows {
		for _, name := range slices.Backward(row.above) {
			lines = append(lines, name)
		}
		if row.count == 0 {
			continue // A category without a value.
		}
		if row.name == "" {
			row.name = strconv.Itoa(i + 1) // As a chart without categories shows it.
		}
		lines = append(lines, row.name+string(row.cells))
	}
	if len(lines) > 0 {
		c.blocks = append(c.blocks, strings.Join(lines, docxParagraphBreak))
	}
	c.names, c.rows, c.points = nil, nil, false
}

func (c *slideChart) text() string {
	c.endBlock()
	return strings.TrimSpace(strings.Join(slices.Concat(c.titles, c.blocks), docxParagraphBreak))
}

type chartKind uint8

const (
	chartNumber chartKind = iota
	chartText
	chartShare
	chartDate
)

// chartFormat is what a number format says about a value.
type chartFormat struct {
	kind     chartKind
	decimals int // Of a share.
}

// newChartFormat reads the section for positive numbers, without its texts, its escaped
// characters and what stands in brackets.
func newChartFormat(code string) chartFormat {
	var plain strings.Builder
	for i := 0; i < len(code) && code[i] != ';'; i++ {
		switch code[i] {
		case '"', '[':
			closing := byte('"')
			if code[i] == '[' {
				closing = ']'
			}
			end := strings.IndexByte(code[i+1:], closing)
			if end < 0 {
				return chartFormat{}
			}
			i += 1 + end
		case '\\', '_', '*':
			i++
		default:
			plain.WriteByte(code[i])
		}
	}
	format := strings.ToLower(plain.String())
	switch {
	case strings.Contains(format, "%"):
		_, decimals, _ := strings.Cut(format, ".")
		return chartFormat{chartShare, min(10, len(decimals)-len(strings.TrimLeft(decimals, "0#?")))}
	case strings.Contains(format, "yy"), strings.Contains(format, "mmm"):
		return chartFormat{kind: chartDate}
	}
	return chartFormat{}
}

// shown writes a stored value as the chart shows it: a share as a percentage with at least
// one decimal place if it has one, a date as a date, and any other number without the
// digits of its binary form.
func (c *slideChart) shown(value string) string {
	number, err := strconv.ParseFloat(value, 64)
	if err != nil || c.format.kind == chartText {
		return value
	}
	switch size := math.Abs(number); {
	case c.format.kind == chartShare && size < 1e9:
		scale := math.Pow10(max(1, c.format.decimals))
		return strconv.FormatFloat(math.Round(number*100*scale)/scale+0, 'f', -1, 64) + "%"
	case c.format.kind == chartDate && number >= 1 && number < 2958466: // Before the year 10000.
		return time.Date(1899, 12, 30+c.day0+int(number), 0, 0, 0, 0, time.UTC).Format(time.DateOnly)
	case size > 1e15 || size < 1e-9 && size > 0:
		return value // Its long form can have 300 digits.
	}
	// A workbook keeps 15 digits.
	if short, err := strconv.ParseFloat(strconv.FormatFloat(number, 'g', 15, 64), 64); err == nil {
		number = short
	}
	return strconv.FormatFloat(number, 'f', -1, 64)
}
