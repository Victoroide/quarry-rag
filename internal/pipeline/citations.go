package pipeline

import (
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/citationsupport"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/textutil"
	"golang.org/x/text/unicode/norm"
	"golang.org/x/text/width"
)

// Citation reports the lexical overlap of a sentence with a numbered excerpt.
type Citation struct {
	Excerpt    int
	DocumentID domain.DocumentID
	ChunkIndex int
	Offset     int
	Verified   bool
	Overlap    float64
	// UnmatchedNumbers lists the numbers before the marker, as written, that no
	// excerpt cited there contains. It is nil when there are none.
	UnmatchedNumbers []string
	Support          *citationsupport.Assessment
	// TableHeading is the sheet and the titles of the table that the cited chunk has rows of.
	TableHeading string
	markerByte   int
}

// VerifyCitations cleans excerpt markers and checks their lexical overlap.
func VerifyCitations(answer string, excerpts []domain.ScoredChunk) (string, []Citation) {
	cleaned := cleanCitationMarkers(answer, len(excerpts))
	return cleaned, verifyCitationMarkers(cleaned, excerpts, nil, nil)
}

// VerifyStreamCitations checks valid references without rewriting streamed text.
func VerifyStreamCitations(answer string, excerpts []domain.ScoredChunk) []Citation {
	return verifyCitationMarkers(answer, excerpts, nil, nil)
}

// verifyCitationMarkers checks every in-range marker except those that touch a
// literal byte range; skipped markers stay in the sentence text.
func verifyCitationMarkers(cleaned string, excerpts []domain.ScoredChunk, truncated []bool, literal [][2]int) []Citation {
	citations := make([]Citation, 0)
	excerptForms := make(map[int]map[string]bool)
	// The overlaps of a run if another form of a number or day counts. They hold only for a
	// run without an unmatched number, so that no wrong number gains by a right one.
	rewritten := make(map[int]float64)
	excerptTokens := make(map[int]map[string]struct{})
	var sentence strings.Builder
	ended := "" // the last complete sentence on the current line
	previous, byteOffset, runeOffset := 0, 0, 0
	sentenceStart, endedStart, citedEnd := 0, 0, 0
	excerptValues := make(map[int]*excerptNumbers)
	cited, tables := &citedNumbers{}, partialTables(excerpts, truncated)
	closeRun := func() {
		cited.dropRows(tables)
		if missing := cited.missing(excerpts, excerptValues); missing != nil {
			for _, i := range cited.citations {
				citations[i].UnmatchedNumbers = missing
			}
		} else {
			for i, overlap := range rewritten {
				citations[i].Overlap, citations[i].Verified = overlap, overlap >= minVerifiedOverlap
			}
		}
		clear(rewritten)
	}
	for _, match := range citationMarker.FindAllStringIndex(cleaned, -1) {
		if overlapsCitationCode(match[0], match[1], literal) {
			continue
		}
		start := previous
		for pos := previous; pos < match[0]; {
			r, size := utf8.DecodeRuneInString(cleaned[pos:])
			end, boundary := sentenceEnd(cleaned, pos)
			if !boundary {
				end = pos + size
				// A mark right after a marker ends the cited sentence even without a space.
				boundary = r == '\n' || (pos == previous && pos > 0 && textutil.IsSentenceTerminal(r))
			}
			if boundary {
				sentence.WriteString(cleaned[start:end])
				if r == '\n' {
					ended = ""
				} else if text := sentence.String(); strings.ContainsFunc(text, unicode.IsLetter) {
					ended, endedStart = text, sentenceStart
				} else if strings.ContainsFunc(text, unicode.IsDigit) {
					ended = "" // a list number
				}
				sentence.Reset()
				start, sentenceStart = end, end
			}
			pos = end
		}
		sentence.WriteString(cleaned[start:match[0]])
		compared, comparedStart := sentence.String(), sentenceStart
		if !strings.ContainsFunc(compared, citationWordRune) {
			compared, comparedStart = ended, endedStart
			if ended == "" {
				comparedStart = match[0]
			}
		}
		tokens, written := citationTokens(compared), textutil.WrittenValues(width.Fold.String(compared))
		runeOffset += utf8.RuneCountInString(cleaned[byteOffset:match[0]])
		byteOffset = match[0]
		numbers := citationNumbers(cleaned[match[0]:match[1]])
		opened := false
		for i, number := range numbers {
			if number < 1 || number > len(excerpts) || slices.Contains(numbers[:i], number) {
				continue
			}
			if !opened {
				// Numbers belong to the next marker; adjacent markers share them.
				from := max(comparedStart, citedEnd)
				own := cleaned[from:match[0]]
				if from != citedEnd || citedEnd == 0 || strings.ContainsFunc(citationMarker.ReplaceAllString(own, ""), citationWordRune) {
					closeRun()
					cited = newCitedNumbers(own, from == 0 || cleaned[from-1] == '\n')
				}
				opened, citedEnd = true, match[1]
			}
			if !slices.Contains(cited.excerpts, number) {
				cited.excerpts = append(cited.excerpts, number)
				cited.citations = append(cited.citations, len(citations))
			}
			if _, ok := excerptTokens[number]; !ok {
				excerptTokens[number] = citationTokens(excerpts[number-1].Chunk.Text)
				excerptForms[number] = writtenForms(excerpts[number-1].Chunk.Text)
			}
			overlap := tokenOverlap(tokens, excerptTokens[number], nil)
			if stored, plain := storedTokens(tokens, written, excerptForms[number]); plain != nil {
				rewritten[len(citations)] = max(overlap, tokenOverlap(stored, excerptTokens[number], plain))
			}
			excerpt := excerpts[number-1].Chunk
			citations = append(citations, Citation{Excerpt: number, DocumentID: excerpt.DocumentID, ChunkIndex: excerpt.Index, Offset: runeOffset, Verified: overlap >= minVerifiedOverlap, Overlap: overlap, TableHeading: excerpt.TableHeading(), markerByte: match[0]})
		}
		previous = match[1]
	}
	closeRun()
	return citations
}

var citationMarker = regexp.MustCompile(`\[\d{1,3}(?:\s*,\s*\d{1,3})*\]`)

func citationNumbers(marker string) []int {
	parts := strings.Split(marker[1:len(marker)-1], ",")
	numbers := make([]int, 0, len(parts))
	for _, part := range parts {
		number, _ := strconv.Atoi(strings.TrimSpace(part))
		numbers = append(numbers, number)
	}
	return numbers
}

func cleanCitationMarkers(answer string, count int) string {
	cleaned, _ := cleanCitationMarkersInto(answer, count, nil, nil)
	return cleaned
}

type citationCleanup struct {
	origins       map[int]int      // cleaned marker offset to raw marker offset
	editedMarkers map[int]struct{} // raw offsets of rewritten or removed markers
}

func cleanCitationMarkersForAssessment(answer string, count int) (string, *citationCleanup) {
	cleanup := &citationCleanup{origins: make(map[int]int), editedMarkers: make(map[int]struct{})}
	cleaned, _ := cleanCitationMarkersInto(answer, count, cleanup, nil)
	return cleaned, cleanup
}

// cleanCitationMarkersInto removes or canonicalizes bracketed numbers. With
// code ranges from citationCodeRanges, that code is copied byte for byte,
// bracketed numbers inside it are left alone, and the returned ranges locate
// that code in the cleaned answer. A bracket that encloses code is never a
// marker, because indented code can hold only digits and commas, so the ranges
// are never edited afterwards.
func cleanCitationMarkersInto(answer string, count int, cleanup *citationCleanup, code [][2]int) (cleaned string, literal [][2]int) {
	type opening struct {
		start   int
		source  int
		blocked bool
	}
	var stack []opening
	// Openings below this depth enclose code copied since they were opened.
	enclosing := 0
	out := make([]byte, 0, len(answer))
	for i := 0; i < len(answer); i++ {
		if len(code) > 0 && i == code[0][0] {
			start := len(out)
			out = append(out, answer[code[0][0]:code[0][1]]...)
			literal = append(literal, [2]int{start, len(out)})
			enclosing = len(stack)
			i = code[0][1] - 1
			code = code[1:]
			continue
		}
		switch answer[i] {
		case '[':
			stack = append(stack, opening{start: len(out), source: i})
			out = append(out, '[')
		case ']':
			out = append(out, ']')
			if len(stack) == 0 {
				continue
			}
			open := stack[len(stack)-1]
			open.blocked = open.blocked || len(stack) <= enclosing
			stack = stack[:len(stack)-1]
			enclosing = min(enclosing, len(stack))
			candidate := out[open.start:]
			var match []int
			if !open.blocked {
				match = citationMarker.FindIndex(candidate)
			}
			if len(match) == 2 && match[0] == 0 && match[1] == len(candidate) {
				numbers := citationNumbers(string(candidate))
				out = out[:open.start]
				kept := 0
				for j, number := range numbers {
					if number < 1 || number > count || slices.Contains(numbers[:j], number) {
						continue
					}
					if kept == 0 {
						out = append(out, '[')
					} else {
						out = append(out, ',')
					}
					out = strconv.AppendInt(out, int64(number), 10)
					kept++
				}
				if kept > 0 {
					out = append(out, ']')
				}
				if cleanup != nil {
					if string(out[open.start:]) != answer[open.source:i+1] {
						cleanup.editedMarkers[open.source] = struct{}{}
					}
					// Semantic eligibility is checked against the raw answer. Preserve
					// the origin of raw markers even when lexical cleanup is nested.
					if kept > 0 && !strings.ContainsAny(answer[open.source+1:i], "[]") {
						cleanup.origins[open.start] = open.source
					}
				}
				if kept == 0 {
					if len(out) > 0 && out[len(out)-1] == ' ' {
						out = out[:len(out)-1]
					}
					continue
				}
			}
			// A parent that keeps a nested bracket cannot be a marker; skip rescanning it.
			if len(stack) > 0 {
				stack[len(stack)-1].blocked = true
			}
		default:
			out = append(out, answer[i])
		}
	}
	return string(out), literal
}

func citationWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

// minVerifiedOverlap is the overlap from which a citation counts as verified.
const minVerifiedOverlap = .3

// tokenOverlap returns the share of the tokens that the excerpt or plain holds.
func tokenOverlap(tokens, excerpt, plain map[string]struct{}) float64 {
	if len(tokens) == 0 {
		return 0
	}
	shared := 0
	for token := range tokens {
		_, held := excerpt[token]
		if _, equal := plain[token]; held || equal {
			shared++
		}
	}
	return math.Round(100*float64(shared)/float64(len(tokens))) / 100
}

// writtenForms holds the numbers and days of an excerpt in their plain form. The value says
// that one is a day or has separators between its groups of digits. A number such as 1.234
// is left out, because a workbook stores a decimal like that.
func writtenForms(text string) map[string]bool {
	forms := make(map[string]bool)
	for _, value := range textutil.WrittenValues(width.Fold.String(text)) {
		if value.Grouped && strings.Count(value.Text, ".") == 1 && strings.Trim(value.Text, "0123456789") == "." {
			continue
		}
		forms[value.Plain] = forms[value.Plain] || value.Grouped || value.Day
	}
	return forms
}

// storedTokens returns the tokens of a sentence as if it wrote its numbers and days in their
// plain form where the excerpt has them in another one: 1234567 for 1,234,567, and 2024-03-01
// for March 1, 2024. So the three groups of a number count no more than the stored number.
// plain has the tokens of these forms, and is nil if there are none.
func storedTokens(tokens map[string]struct{}, written []textutil.Written, excerpt map[string]bool) (stored, plain map[string]struct{}) {
	for _, value := range written {
		if other, held := excerpt[value.Plain]; held && (other || value.Grouped || value.Day) {
			if plain == nil {
				stored, plain = maps.Clone(tokens), make(map[string]struct{})
			}
			for token := range citationTokens(value.Text) {
				delete(stored, token)
			}
			maps.Copy(plain, citationTokens(value.Plain))
		}
	}
	maps.Copy(stored, plain)
	return stored, plain
}

func citationTokens(text string) map[string]struct{} {
	tokens := make(map[string]struct{})
	var run []rune
	dense, digit := false, false
	flush := func() {
		if dense {
			for i := 1; i < len(run); i++ {
				tokens[string(run[i-1:i+1])] = struct{}{}
			}
		} else if len(run) >= 3 || digit {
			tokens[string(run)] = struct{}{}
		}
		run, digit = run[:0], false
	}
	for _, r := range strings.ToLower(norm.NFC.String(width.Fold.String(text))) {
		// Excerpts lose format characters before synthesis, so they never split words.
		if unicode.Is(unicode.Cf, r) {
			continue
		}
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) {
			flush()
			continue
		}
		isDense := textutil.IsDenseScript(r)
		// Combining marks and script-neutral letters such as ー stay in the run they follow.
		if len(run) > 0 && !unicode.IsDigit(r) && unicode.In(r, unicode.Common, unicode.Inherited) {
			isDense = dense
		}
		if len(run) > 0 && dense != isDense {
			flush()
		}
		dense = isDense
		digit = digit || unicode.IsDigit(r)
		run = append(run, r)
	}
	flush()
	return tokens
}
