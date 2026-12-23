package chunker

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTabSeparatedTableShowsEmptyCells(t *testing.T) {
	const header = "Article\tAmount\tPrice\tTax\n"
	testShown(t, "", []shownCase{
		{"one row", header + "Screw\t100\t\t15\n", "Article Amount Price Tax Screw 100 | 15"},
		{"Windows line ends", "Article\tAmount\tPrice\r\nScrew\t\t15\r\n", "Article Amount Price Screw | 15"},
		{"two empty cells, one with a space", header + "Screw\t \t\t15\n", "Article Amount Price Tax Screw | | 15"},
		{"empty cells at the end", header + "Screw\t100\t\t\nNut\t\t2\t1", "Article Amount Price Tax Screw 100 Nut | 2 1"},
		{"left out cells at the end", header + "Nut\t\t2\t1\nScrew\t100\t2\t1\nBolt\t5\n", "Article Amount Price Tax Nut | 2 1 Screw 100 2 1 Bolt 5"},
		{"empty first cell", header + "Screw\t100\t2\t1\n\t50\t3\t1\n", "Article Amount Price Tax Screw 100 2 1 | 50 3 1"},
		{"tab after each line", "Article\tAmount\tPrice\t\nScrew\t\t5\t\nNut\t1\t2\t\n", "Article Amount Price Screw | 5 Nut 1 2"},
		{"tab after one line", header + "Screw\t100\t\t15\t\n", "Article Amount Price Tax Screw 100 | 15"},
		{"row without text", header + "Nut\t1\t2\t3\n\t\t\t\nScrew\t100\t\t15\n", "Article Amount Price Tax Nut 1 2 3\n\nScrew 100 | 15"},
		{"title above", "Stock\t\t\t\n" + header + "Nut\t\t2\t1\n", "Stock Article Amount Price Tax Nut | 2 1"},
	})
}

func TestOtherTextWithTabsStays(t *testing.T) {
	for name, text := range map[string]string{
		"indented":              "Notes\n\tfirst\tsecond\tthird\n\t\tdeeper\ttext\n",
		"indented code":         "func f() {\n\tif x {\n\t\treturn\t// done\n\t}\n}\n",
		"aligned":               "Name\t\tAge\tCity\nBob\t\t5\tRome\nElizabeth\t7\tParis\n",
		"aligned under a name":  "Option\tType\tDefault\nverbose\tbool\t\tfalse\n",
		"hanging lines":         "Usage:\tread\tfile\n\twrite\tfile\n\tcopy\tfile\n",
		"two columns":           "Term\tMeaning\nGate\tDoor to a platform\n\tAlso a line of tickets\n",
		"list":                  "1.\tFirst\n2.\tSecond\n\t\tmore of it\n",
		"log":                   "10:45\tINFO\t\tstarted\n10:46\tWARN\t\tslow\n",
		"a row with more cells": "a\tb\tc\nd\t\te\nf\t\tg\nh\t\ti\tj\n",
		"indented in a table":   "a\tb\tc\nd\te\tf\n\tg\th\ni\tj\n",
		"rows of other lengths": "a\tb\tc\td\ne\t\tf\ng\th\n",
		"Word table":            "Name\tMin\tMax\n\nAlice\t\t42\n\nBob\t1\t2",
		"Markdown code":         "Text\n\n```\na\tb\tc\nd\t\te\nf\t\tg\n```\n",
		"page":                  "<!DOCTYPE html><pre>a\tb\tc\nd\t\te</pre>",
	} {
		assert.Equal(t, text, markEmptyColumns(text), name)
	}
}

func TestExtractedTextLosesOnlyItsTags(t *testing.T) {
	const text = "<!DOCTYPE html>\n<nav hidden>kept</nav>\n<ol><li>one</li></ol>\n<math><mfrac><mn>1</mn><mn>2</mn></mfrac></math>"
	const table = "a\tb\tc\nd\t\te"
	c := NewChunker(1<<20, 0)
	assert.Equal(t, "<!DOCTYPE html>\n\nkept\n\none\n\n12", c.ForExtractedText().Chunk("document", text)[0].Text)
	assert.Equal(t, "<!DOCTYPE html>\n\n1. one\n\n1/2", c.Chunk("document", text)[0].Text)
	assert.Equal(t, "a b c d e", c.ForExtractedText().Chunk("document", table)[0].Text)
	assert.Equal(t, "a b c d | e", c.Chunk("document", table)[0].Text)
}

// Marks in a table with tabs change nothing but its empty cells.
func FuzzTabsKeepTheText(f *testing.F) {
	pieces := []string{"a", "b c", "\t", "\t\t", "\n", "\r\n", " ", "`", "\n\n", "<b>", "\t\n", "7"}
	f.Add([]byte{0, 2, 1, 2, 11, 4, 0, 3, 11})
	f.Add([]byte{0, 2, 1, 2, 11, 5, 0, 2, 6, 2, 11, 10, 0, 2, 0, 2, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64 {
			t.Skip()
		}
		var b strings.Builder
		for _, c := range data {
			b.WriteString(pieces[int(c)%len(pieces)])
		}
		input := b.String()
		got := markEmptyColumns(input)
		if strings.ReplaceAll(got, "|", "") != input {
			t.Fatalf("input %q\ngot   %q", input, got)
		}
		for line := range strings.Lines(got) {
			for cell := range strings.SplitSeq(line, "\t") {
				if strings.Contains(cell, "|") && strings.Trim(cell, " |") != "" {
					t.Fatalf("a cell with text has a mark\ninput %q\ngot   %q", input, got)
				}
			}
		}
	})
}
