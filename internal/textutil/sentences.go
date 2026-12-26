package textutil

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The marks that can end a sentence are those with the Unicode property
// Sentence_Terminal and the ellipsis. The full-width semicolon is none: like a
// comma, Unicode lists it among the marks after which a sentence goes on. The
// marks of each group below need something else around them than the others,
// which end a sentence before white space only.
const (
	latinMarks = ".!?…"
	// wideMarks belong to scripts without spaces. They end a sentence whatever follows.
	wideMarks = "。｡︒！？︕︖﹖﹗"
	// unspacedMarks never stand in a word or an abbreviation, so a letter can follow:
	// the dandas of Indic scripts and the full stops of Burmese and Ethiopic.
	unspacedMarks = "।॥။።፧፨"
	// commaMarks have the property too, but do the work of a comma in Burmese,
	// Balinese and Javanese. The one dot leader fills a line up to a page number and
	// is the semicolon of Armenian.
	commaMarks = "၊᭎᭞꧈․"
	// arabicFullStop also stands behind the letters of an abbreviation.
	arabicFullStop = "۔"

	// goesOn are marks after which a sentence with a closing mark goes on.
	goesOn = ",，、;；:："
)

// verseNumberRe matches the number of a verse and its closing mark, if it has one, behind
// a double danda, as in "॥ १ ॥" and "॥१". tightNumberRe does so behind a single danda, as
// in "।१।". With white space there, it can be the number of the next list item.
var (
	verseNumberRe = regexp.MustCompile(`^\s*(?:\p{Nd}[\p{Nd}.,:–-]*\s*(?:॥|।।)|\p{Nd}+(?:[.,:–-]\p{Nd}+)*(?:\s|$))`)
	tightNumberRe = regexp.MustCompile(`^\p{Nd}+।(?:\s|$)`)
)

// SplitSentences splits after the marks that end a sentence, keeping them attached.
// A missed end only moves a cut to another sentence, while a wrong one can cut in a
// sentence, so a doubtful mark ends none.
func SplitSentences(paragraph string) []string {
	if paragraph == "" {
		return nil
	}
	var out []string
	add := func(piece string) {
		if piece = strings.TrimSpace(piece); piece != "" {
			out = append(out, piece)
		}
	}
	start, read := 0, 0 // of the sentence, and the end of what is searched for letters
	letters := 0        // in the sentence, at least up to two
	for pos := 0; pos < len(paragraph); {
		n := strings.IndexFunc(paragraph[pos:], isSentenceMark)
		if n < 0 {
			break
		}
		mark := pos + n
		for _, r := range paragraph[read:mark] {
			if letters > 1 {
				break
			}
			if unicode.IsLetter(r) {
				letters++
			}
		}
		pos = marksEnd(paragraph, mark)
		read = pos
		if end := sentenceEnd(paragraph, mark, pos, letters < 2); end > 0 {
			add(paragraph[start:end])
			start, pos, read, letters = end, end, end, 0
		}
	}
	if start == 0 {
		return []string{paragraph}
	}
	add(paragraph[start:])
	return out
}

// marksEnd returns the end of the marks at the start of s[mark:]. With a wide mark among
// them, the closing marks behind it and further marks belong to them, so that no
// later step reads the same marks again.
func marksEnd(s string, mark int) int {
	rest := strings.TrimLeftFunc(s[mark:], isSentenceMark)
	if end := len(s) - len(rest); !strings.ContainsAny(s[mark:end], wideMarks) {
		return end
	}
	return len(s) - len(strings.TrimLeftFunc(rest, func(r rune) bool { return isClosing(r) || isSentenceMark(r) }))
}

func isSentenceMark(r rune) bool {
	if r < utf8.RuneSelf {
		return r == '.' || r == '!' || r == '?'
	}
	return r == '…' || IsSentenceTerminal(r)
}

// IsSentenceTerminal reports whether r has the Unicode property Sentence_Terminal and
// ends a sentence: it leaves out the marks that do the work of a comma or a leader.
func IsSentenceTerminal(r rune) bool {
	return unicode.Is(unicode.Sentence_Terminal, r) && !strings.ContainsRune(commaMarks, r)
}

// sentenceEnd returns the end of the sentence, with the white space behind it, that the
// marks from mark to end finish, or 0. label tells that the sentence holds at most one
// letter, so it can be the number of a list item.
func sentenceEnd(s string, mark, end int, label bool) int {
	marks := s[mark:end]
	before, _ := utf8.DecodeLastRuneInString(s[:mark])
	next, _ := utf8.DecodeRuneInString(s[end:])
	switch {
	case strings.ContainsAny(marks, wideMarks):
		// A particle follows the closing mark in "（…を除く。）は" and "「…。」と".
		last, _ := utf8.DecodeLastRuneInString(marks)
		if strings.ContainsRune(goesOn, next) || isClosing(last) && unicode.Is(unicode.Hiragana, next) {
			return 0
		}
		return skipSpace(s, end)
	case strings.Trim(marks, latinMarks) == "":
		// Normalization has folded the full-width marks "！" and "？" to these.
		if isASCIISpace(next) || strings.Trim(marks, "!?") == "" && isUnspaced(before) && isUnspaced(next) {
			return skipSpace(s, end)
		}
		return 0
	case label:
		return 0
	}
	number := ""
	switch {
	case strings.HasSuffix(marks, "॥") || strings.HasSuffix(marks, "।।"):
		number = verseNumberRe.FindString(s[end:])
	case marks == "।":
		number = tightNumberRe.FindString(s[end:])
	}
	if number != "" {
		end += len(strings.TrimRightFunc(number, unicode.IsSpace))
		next, _ = utf8.DecodeRuneInString(s[end:])
	}
	last, _ := utf8.DecodeLastRuneInString(marks)
	switch {
	case unicode.IsSpace(next):
		if marks == arabicFullStop && isAbbreviated(s, mark, end) {
			return 0
		}
		return skipSpace(s, end)
	case strings.ContainsRune(unspacedMarks, last) && (unicode.IsLetter(next) || unicode.IsDigit(next) && !unicode.IsDigit(before)):
		return end
	}
	return 0
}

func skipSpace(s string, end int) int {
	return len(s) - len(strings.TrimLeftFunc(s[end:], unicode.IsSpace))
}

func isASCIISpace(r rune) bool { return r < utf8.RuneSelf && unicode.IsSpace(r) }

// isClosing recognizes a mark that belongs to the sentence before it. A straight
// quotation mark can also open the next one.
func isClosing(r rune) bool { return unicode.In(r, unicode.Pe, unicode.Pf) }

// isUnspaced reports whether r is a letter of Chinese or Japanese.
func isUnspaced(r rune) bool {
	return r == 'ー' || unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana)
}

// isAbbreviated reports whether the Arabic full stop from mark to end is one of several
// that each follow the short name of a letter, as in "پی۔ ایچ۔ ڈی۔".
func isAbbreviated(s string, mark, end int) bool {
	const longest = 3 // letters in the name of a letter
	next := strings.TrimLeftFunc(s[end:], unicode.IsSpace)
	if after := trimLetters(next, longest); len(after) < len(next) && strings.HasPrefix(after, arabicFullStop) {
		return true
	}
	word := s[:mark]
	for range longest {
		if r, size := utf8.DecodeLastRuneInString(word); unicode.IsLetter(r) {
			word = word[:len(word)-size]
		}
	}
	return len(word) < mark && strings.HasSuffix(strings.TrimRightFunc(word, unicode.IsSpace), arabicFullStop)
}

// trimLetters removes at most limit letters from the start of s.
func trimLetters(s string, limit int) string {
	for range limit {
		if r, size := utf8.DecodeRuneInString(s); unicode.IsLetter(r) {
			s = s[size:]
		}
	}
	return s
}
