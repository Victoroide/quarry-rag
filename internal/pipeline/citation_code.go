package pipeline

import (
	"sort"
	"strings"
)

// asciiPunctuation lists the characters a backslash can escape in Markdown.
const asciiPunctuation = "!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~"

// citationCodeRanges returns the sorted, non-overlapping byte ranges of
// Markdown code in text: fenced and indented code blocks in every container,
// including list items and block quotes, as CommonMark 0.31.2 defines them,
// and single-line inline code spans on the other lines. An unclosed fence ends
// with its container, which at top level is the end of the text. HTML blocks
// and HTML code elements are not code. Lines end at a line feed, a carriage
// return and line feed, or a carriage return alone. Text longer than
// maxCodeStructureBytes, or nested more than maxCodeStructureDepth containers
// deep, is not parsed and is code as a whole, so nothing in it is ever edited.
func citationCodeRanges(text string) [][2]int {
	if text == "" {
		return nil
	}
	return measuredCodeRanges(text, measureCodeStructure(text))
}

// measuredCodeRanges is citationCodeRanges with the structure already measured.
func measuredCodeRanges(text string, structure codeStructure) [][2]int {
	if text == "" {
		return nil
	}
	if structure.limited() {
		return [][2]int{{0, len(text)}}
	}
	blocks := markdownCodeBlocks(text)
	var spans [][2]int
	next := 0
	lines := newLineScanner(text)
	for lineStart := 0; lineStart < len(text); {
		lineEnd, following := lines.lineBreak(lineStart)
		for next < len(blocks) && blocks[next][1] <= lineStart {
			next++
		}
		// A line that holds any part of a code block has no inline code of its own.
		if next == len(blocks) || blocks[next][0] >= lineEnd {
			spans = appendInlineCode(spans, text[lineStart:lineEnd], lineStart)
		}
		lineStart = following
	}
	return mergeCodeRanges(blocks, spans)
}

// mergeCodeRanges merges two sorted, mutually disjoint lists of ranges.
func mergeCodeRanges(a, b [][2]int) [][2]int {
	if len(b) == 0 {
		return a
	}
	merged := make([][2]int, 0, len(a)+len(b))
	for len(a) > 0 && len(b) > 0 {
		if a[0][0] < b[0][0] {
			merged, a = append(merged, a[0]), a[1:]
		} else {
			merged, b = append(merged, b[0]), b[1:]
		}
	}
	return append(append(merged, a...), b...)
}

type backtickRun struct{ start, length int }

// appendInlineCode appends the code spans of one line. A backtick run that is
// not escaped opens a span closed by the next run of exactly the same length on
// the same line; backslashes are literal inside a span, and an opener without a
// closer is literal text. Closers come from a per-length index, so the cost is
// linear in the line length plus a logarithmic lookup per opener.
func appendInlineCode(ranges [][2]int, line string, base int) [][2]int {
	if !strings.Contains(line, "`") {
		return ranges
	}
	var runs []backtickRun
	byLength := make(map[int][]int)
	for i := 0; i < len(line); {
		if line[i] != '`' {
			i++
			continue
		}
		j := i
		for j < len(line) && line[j] == '`' {
			j++
		}
		byLength[j-i] = append(byLength[j-i], len(runs))
		runs = append(runs, backtickRun{start: i, length: j - i})
		i = j
	}
	current := 0
	for i := 0; i < len(line); {
		switch {
		case line[i] == '\\' && i+1 < len(line) && strings.IndexByte(asciiPunctuation, line[i+1]) >= 0:
			i += 2
		case line[i] == '`':
			for runs[current].start+runs[current].length <= i {
				current++
			}
			runEnd := runs[current].start + runs[current].length
			// An escaped first backtick leaves a shorter opener inside its run.
			length := runEnd - i
			candidates := byLength[length]
			next := sort.SearchInts(candidates, current+1)
			if next == len(candidates) {
				i = runEnd
				continue
			}
			end := runs[candidates[next]].start + length
			ranges = append(ranges, [2]int{base + i, base + end})
			i = end
		default:
			i++
		}
	}
	return ranges
}

// inCitationCode reports whether the byte offset lies inside one of the ranges.
func inCitationCode(pos int, ranges [][2]int) bool {
	return overlapsCitationCode(pos, pos+1, ranges)
}

// overlapsCitationCode reports whether any byte of [start, end) lies inside one
// of the ranges.
func overlapsCitationCode(start, end int, ranges [][2]int) bool {
	i := sort.Search(len(ranges), func(i int) bool { return ranges[i][1] > start })
	return i < len(ranges) && ranges[i][0] < end
}
