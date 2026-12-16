package pipeline

import (
	"unicode"
	"unicode/utf8"
)

// anchorStop tells why an anchor window ended.
type anchorStop uint8

const (
	anchorFull anchorStop = iota
	anchorClause
	anchorEdge
)

// edgeSide tells which text edges a number's window reaches.
type edgeSide uint8

const (
	edgeStart edgeSide = 1 << iota
	edgeEnd
)

// boundNumberAnchors sets the anchor windows of the eligible numbers while
// line separators are still in place. Each window holds up to
// numberAnchorWidth runes of the number's own clause. A left window that
// starts at its clause holds the one space after the clause mark; a clause
// that starts directly after its mark gets that space in its key. When one
// side ends at its clause first, the other side may take its unused runes. A
// window that reaches a text edge first marks the number, because a chunk or
// cut edge does not show where the number sits in its source. The edge side
// cannot show whether its window would have stopped at a clause either, so
// the other side takes the longest window it could have had.
func (x *meaningSignals) boundNumberAnchors() {
	for i := range x.tokens {
		t := &x.tokens[i]
		if t.class.incidental() || t.start >= t.end {
			continue
		}
		var left, right anchorStop
		t.left, left = anchorStart(x.runes, t.valueStart(), numberAnchorWidth)
		t.right, right = anchorEnd(x.runes, t.end, numberAnchorWidth)
		switch {
		case left == anchorFull && right == anchorClause:
			t.left, left = anchorStart(x.runes, t.valueStart(), 2*numberAnchorWidth-(t.right-t.end))
		case left == anchorClause && right == anchorFull:
			space := 0
			if tightClauseStart(x.runes, t.left) {
				space = 1
			}
			t.right, right = anchorEnd(x.runes, t.end, 2*numberAnchorWidth-(t.valueStart()-t.left)-space)
		case left == anchorEdge && right == anchorFull:
			t.right, right = anchorEnd(x.runes, t.end, 2*numberAnchorWidth)
		case left == anchorFull && right == anchorEdge:
			t.left, left = anchorStart(x.runes, t.valueStart(), 2*numberAnchorWidth)
		}
		t.edgeAt = 0
		if left == anchorEdge {
			t.edgeAt |= edgeStart
		}
		if right == anchorEdge {
			t.edgeAt |= edgeEnd
		}
		t.edge = left == anchorEdge || right == anchorEdge
		t.clauseSpace = left == anchorClause && tightClauseStart(x.runes, t.left)
	}
}

// anchorStart scans left from start for up to limit runes. It stops at the
// end of the previous clause and keeps the one space or line separator after
// it, so a label at the start of a clause has the same window as the same
// label after a space.
func anchorStart(runes []rune, start, limit int) (int, anchorStop) {
	left := start
	for start-left < limit {
		if left == 0 {
			return left, anchorEdge
		}
		before := left - 1
		if endsClause(runes, before) {
			if isLineSeparator(runes[before]) {
				return before, anchorClause
			}
			return left, anchorClause
		}
		left--
	}
	return left, anchorFull
}

// tightClauseStart reports whether a left window that stopped at a clause
// starts directly after the mark, with no space or line separator.
func tightClauseStart(runes []rune, left int) bool {
	return left > 0 && left < len(runes) && runes[left] != ' ' && !isLineSeparator(runes[left])
}

// anchorEnd scans right from end for up to limit runes and stops before the
// rune that ends the clause.
func anchorEnd(runes []rune, end, limit int) (int, anchorStop) {
	right := end
	for right-end < limit {
		if right == len(runes) {
			return right, anchorEdge
		}
		// A final '.' or ',' does not show whether the clause ends there,
		// because that depends on the rune after it. Stop before it and treat
		// the number as ending its text, whatever the window limit is.
		if right == len(runes)-1 && (runes[right] == '.' || runes[right] == ',') {
			return right, anchorEdge
		}
		if endsClause(runes, right) {
			return right, anchorClause
		}
		// A space before the mark belongs to neither clause.
		if runes[right] == ' ' && right+1 < len(runes) && endsClause(runes, right+1) {
			return right, anchorClause
		}
		right++
	}
	return right, anchorFull
}

// endsClause reports whether runes[i] ends a clause: a line break before a
// line that does not start with a number, a paragraph break, '!', '?', ';',
// '。' or '、', a '.' followed by a space or a line break, a ',' followed by
// a space or line break and then anything but a number, or a ',' directly
// followed by anything but a number. A comma before a number separates items
// of one list, which share the list's label.
func endsClause(runes []rune, i int) bool {
	next := rune(0)
	if i+1 < len(runes) {
		next = runes[i+1]
	}
	switch runes[i] {
	case '\n':
		return !startsNumber(runes, i+1)
	case paragraphRune, '!', '?', ';', '。', '、':
		return true
	case '.':
		return next == ' ' || isLineSeparator(next)
	case ',':
		if next == ' ' || isLineSeparator(next) {
			return !startsNumber(runes, i+2)
		}
		// A comma joined to the next word separates clauses like a semicolon.
		return next != 0 && !startsNumber(runes, i+1)
	}
	return false
}

// startsNumber reports whether runes[i:] starts with a digit, or with a '-',
// '+' or minus sign attached to one.
func startsNumber(runes []rune, i int) bool {
	if i < len(runes) && (runes[i] == '-' || runes[i] == '+' || runes[i] == '\u2212') {
		i++
	}
	return i < len(runes) && unicode.IsDigit(runes[i])
}

// valueStart returns the offset of the sign before t, or of t without one.
func (t numberToken) valueStart() int {
	if t.sign != 0 {
		return t.start - 1
	}
	return t.start
}

// leftWindow returns the normalized left anchor text of t, adding the one
// space that follows a clause mark when the clause began directly after it.
func (t numberToken) leftWindow(runes []rune) string {
	if t.clauseSpace {
		return " " + string(runes[t.left:t.valueStart()])
	}
	return string(runes[t.left:t.valueStart()])
}

// appendValue appends the normalized value of t: a minus sign as '-', then a
// year-first numeric date as its digit runs, or any other number as its text
// without spaces and with range dashes as '-'. A plus sign is dropped.
func (t numberToken) appendValue(value, runes []rune) []rune {
	if t.sign == '-' {
		value = append(value, '-')
	}
	if t.yearFirstDate() {
		for i, run := range t.runs {
			if i > 0 {
				value = append(value, '-')
			}
			for _, r := range run {
				value = append(value, r)
			}
		}
		return value
	}
	for _, r := range runes[t.start:t.end] {
		switch {
		case r == ' ':
		case isNumberRangeDash(r) || r == '—':
			value = append(value, '-')
		default:
			value = append(value, r)
		}
	}
	return value
}

// yearFirstDate reports whether t is a numeric date that starts with a
// four-digit year, such as 2026-03-15. Its separators carry no field order.
func (t numberToken) yearFirstDate() bool {
	return t.class == numberDate && len(t.runs) == 3 && utf8.RuneCountInString(t.runs[0]) == 4
}
