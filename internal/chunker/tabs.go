package chunker

import "strings"

// tabLine is a line of a text and what its cells tell.
type tabLine struct {
	region
	cells int
	used  int  // cells up to the last one with text
	lead  bool // the first cell is empty
	gap   bool // an empty cell stands before one with text
}

func readTabLine(s string, start int) tabLine {
	line := tabLine{region: region{start, start + len(s)}}
	empty := false
	for cell := range strings.SplitSeq(s, "\t") {
		line.cells++
		if strings.TrimSpace(cell) == "" {
			empty = true
			line.lead = line.lead || line.cells == 1
			continue
		}
		line.used, line.gap = line.cells, line.gap || empty
	}
	return line
}

// markEmptyColumns writes "|" into each empty cell of a tab-separated table that a cell
// with text follows in its line, as markEmptyCells does for HTML tables.
func markEmptyColumns(s string) string {
	if !strings.Contains(s, "\t") || declaresHTML(s) {
		return s
	}
	var marks []int
	var block []tabLine
	flush := func() {
		marks = append(marks, emptyColumns(s, block)...)
		block = block[:0]
	}
	for start := 0; start < len(s); {
		end, next := len(s), len(s)
		if n := strings.IndexAny(s[start:], "\r\n"); n >= 0 {
			end = start + n
			next = end + 1
			if strings.HasPrefix(s[end:], "\r\n") {
				next++
			}
		}
		line := s[start:end]
		switch {
		case strings.TrimSpace(line) != "":
			block = append(block, readTabLine(line, start))
		case !strings.Contains(line, "\t"): // else it is a row without text
			flush()
		}
		start = next
	}
	flush()
	if len(marks) == 0 {
		return s
	}
	marks = outsideCode(s, marks)
	var b strings.Builder
	last := 0
	for _, at := range marks {
		b.WriteString(s[last:at])
		b.WriteByte('|')
		last = at
	}
	b.WriteString(s[last:])
	return b.String()
}

// emptyColumns returns the places of the empty cells of a block of lines, if it is a
// table: its first line with tabs names at least three columns and leaves none out, no
// line has text after the last of them, and most have as many cells. Lines that begin with
// a tab count as indented unless all lines have as many cells and the first cell of one
// has text.
func emptyColumns(s string, block []tabLine) []int {
	for len(block) > 1 && !block[0].gap &&
		(block[0].used == 1 || block[0].used < block[0].cells && block[0].used < block[1].used) {
		block = block[1:] // a title above the table
	}
	if len(block) < 2 || block[0].gap || block[0].used < 3 {
		return nil
	}
	rows, columns := block[1:], block[0].used
	same, gaps, leads := 0, false, 0
	for _, row := range rows {
		if row.used > columns {
			return nil
		}
		if row.cells >= columns {
			same++
		}
		if row.lead {
			leads++
		}
		gaps = gaps || row.gap
	}
	if !gaps || 2*same <= len(rows) || leads > 0 && (same < len(rows) || leads == len(rows)) {
		return nil
	}
	var marks []int
	for _, row := range rows {
		at := row.start
		var empty []int
		for cell := range strings.SplitSeq(s[row.start:row.end], "\t") {
			if strings.TrimSpace(cell) == "" {
				empty = append(empty, at)
			} else {
				marks = append(marks, empty...)
				empty = empty[:0]
			}
			at += len(cell) + 1
		}
	}
	return marks
}

// outsideCode returns the marks that do not stand in Markdown code.
func outsideCode(s string, marks []int) []int {
	kept := marks[:0]
	code := codeRegions(s)
	for _, at := range marks {
		for len(code) > 0 && code[0].end <= at {
			code = code[1:]
		}
		if len(code) == 0 || at < code[0].start {
			kept = append(kept, at)
		}
	}
	return kept
}
