// Package textutil provides text normalization helpers used by the
// ingestion pipeline. The goal is to clean noise that hurts retrieval
// quality (PDF extraction artifacts, decorative junk, soft line breaks)
// while preserving semantic context — paragraph structure, real words,
// section meaning. Nothing in here is destructive: we never delete real
// prose, only re-flow it.
package textutil

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
	"golang.org/x/text/width"
)

// NormalizeForIngest cleans a freshly extracted document so that the
// chunker downstream sees well-formed prose. The order of operations
// matters and is deliberately conservative:
//
//  1. Normalize line endings, then apply width folding without changing
//     superscripts, fractions or circled numbers.
//  2. Fold common ligatures and space variants, remove Unicode format
//     characters, and replace controls except newlines and tabs with spaces.
//  3. Fix soft hyphenation across line breaks ("docu-\n  ments" →
//     "documents"). PDF extractors emit these because the original
//     document was justified. Only a hyphen that follows a letter and
//     precedes a lower-case letter is a division; any other hyphen at
//     the end of a line (an empty table cell, a rule, a number range)
//     is kept.
//  4. Collapse runs of decorative ASCII (---, ===, ...) and bullet
//     character runs (•••, ▪▪) into a single space so they don't dilute
//     the embedding. Then apply NFC last, so that marks left separate by
//     the earlier steps are composed.
//  5. Convert single soft line breaks inside a paragraph to a space.
//     Two or more consecutive newlines are paragraph separators and are
//     preserved as a single "\n\n" so the chunker can see structure.
//  6. Trim trailing whitespace on each line.
//
// The returned string is suitable for both human reading (cleaner) and
// for embedding (less noise per chunk).
func NormalizeForIngest(raw string) string {
	if raw == "" {
		return ""
	}
	s := normalizeIngestPrefix(raw)
	// 5. Re-flow paragraphs:
	//    - collapse 2+ newlines to a single placeholder so we don't
	//      eat real paragraph boundaries when we join soft lines
	s = paragraphBreakRe.ReplaceAllString(s, paragraphPlaceholder)
	// Now any remaining single \n is a soft wrap inside a paragraph.
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, paragraphPlaceholder, "\n\n")
	// 6. Final tidy: collapse runs of horizontal whitespace, trim each
	//    line, trim outer.
	s = horizontalSpaceRe.ReplaceAllString(s, " ")
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSpace(line)
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// NormalizeCell cleans the text of one cell of a table for a chunk. Unlike in running text, a
// run of dashes or stars is a value and a hyphen before a line end stays.
func NormalizeCell(raw string) string {
	s := width.Fold.String(ingestLineEndings.Replace(raw))
	s = stripControlExceptStructure(ingestCharacterFolds.Replace(s))
	return norm.NFC.String(strings.Join(strings.Fields(s), " "))
}

func normalizeIngestPrefix(raw string) string {
	// 1. Preserve line structure before filtering controls.
	s := ingestLineEndings.Replace(raw)
	s = width.Fold.String(s)
	// 2. Fold selected compatibility characters and filter controls.
	s = ingestCharacterFolds.Replace(s)
	s = stripControlExceptStructure(s)
	// 3. Fix hyphenation across line breaks.
	s = joinDividedWords(s)
	// 4. Collapse decorative runs, then compose.
	s = decorationRunRe.ReplaceAllString(s, " ")
	return norm.NFC.String(bulletRunRe.ReplaceAllString(s, " "))
}

// joinDividedWords removes the hyphen and the white space of a word divided
// at the end of a line, a paragraph or a page. A letter, possibly followed
// by combining marks, must precede the hyphen and a lower-case letter must
// follow the break. Decisions are taken on the original text, so a chain of
// divisions in a row joins completely.
func joinDividedWords(s string) string {
	var out strings.Builder
	copied := 0
	for _, m := range hyphenLineBreakRe.FindAllStringIndex(s, -1) {
		if !endsWithLetter(s[:m[0]]) || !startsWithLower(s[m[1]:]) {
			continue
		}
		out.WriteString(s[copied:m[0]])
		copied = m[1]
	}
	if copied == 0 {
		return s
	}
	out.WriteString(s[copied:])
	return out.String()
}

// endsWithLetter reports whether the last base character of s is a letter,
// looking through combining marks.
func endsWithLetter(s string) bool {
	for s != "" {
		r, size := utf8.DecodeLastRuneInString(s)
		if !unicode.IsMark(r) {
			return unicode.IsLetter(r)
		}
		s = s[:len(s)-size]
	}
	return false
}

func startsWithLower(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return unicode.IsLower(r)
}

const paragraphPlaceholder = "\x00P\x00"

var (
	ingestLineEndings    = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\u2028", "\n", "\u2029", "\n\n")
	ingestCharacterFolds = strings.NewReplacer(
		"\ufb00", "ff", "\ufb01", "fi", "\ufb02", "fl", "\ufb03", "ffi",
		"\ufb04", "ffl", "\ufb05", "st", "\ufb06", "st",
		"\u00a0", " ", "\u2007", " ", "\u202f", " ", "\u3000", " ",
	)
	// hyphenLineBreakRe matches a hyphen at end-of-line followed by
	// whitespace, which may cross blank lines and page breaks. The
	// characters around it decide whether it divides a word.
	hyphenLineBreakRe = regexp.MustCompile(`-\s*\n\s*`)
	// decorationRunRe matches 3+ of the same decoration char run
	// (---, ===, ___, ***, ~~~, ...) which never carry meaning.
	decorationRunRe = regexp.MustCompile(`(?:[\-=_*~]{3,})|(?:\.{4,})`)
	// bulletRunRe matches runs of bullet-like characters.
	bulletRunRe = regexp.MustCompile(`[•●◦▪▫■□★☆·]{2,}`)
	// paragraphBreakRe matches 2+ newlines, possibly mixed with
	// horizontal whitespace.
	paragraphBreakRe = regexp.MustCompile(`\n[\t ]*(?:\n[\t ]*)+`)
	// horizontalSpaceRe matches runs of horizontal whitespace (NOT
	// newlines) so we don't accidentally collapse paragraph breaks.
	horizontalSpaceRe = regexp.MustCompile(`[\t ]+`)
)

func stripControlExceptStructure(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case unicode.Is(unicode.Cf, r):
			continue
		case unicode.IsControl(r):
			// Replace control chars with a space so word boundaries
			// survive (e.g. "archive\x0crecords" becomes "archive records").
			b.WriteRune(' ')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// SanitizeForPrompt removes Unicode format characters and controls except
// newlines and tabs, preserving all other text and whitespace.
func SanitizeForPrompt(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) || (unicode.IsControl(r) && r != '\n' && r != '\t') {
			return -1
		}
		return r
	}, s)
}

// SplitParagraphs returns the paragraphs of a normalized document.
// Empty paragraphs are dropped. Callers should pass a string that has
// already been through NormalizeForIngest.
func SplitParagraphs(text string) []string {
	if text == "" {
		return nil
	}
	parts := strings.Split(text, "\n\n")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
