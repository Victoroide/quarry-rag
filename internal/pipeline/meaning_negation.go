package pipeline

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Korean 안 and 못 and Japanese ない are negators only in some contexts. 안 is
// also the noun "interior", 못 the noun "nail", and ない closes adjectives such
// as もったいない. A short negator therefore overrides overlap in only two
// ways: a Korean predicate ending that follows it, or a matched edit, where the
// other text holds the same words with the negator removed or the Japanese
// ending rewritten to its affirmative counterpart.
//
// The grammar here is a heuristic for the opt-in diverse selector. It covers a
// closed set of endings, so an unknown ending keeps the overlap penalty.

const (
	// negatorAnchorWidth is the number of runes kept on each side of an edit.
	negatorAnchorWidth = 2
	// maxNegatorAlternatives bounds the rewrites tried for one occurrence
	// (the largest set, 必要ない, yields る, ます, な, ある and あります).
	maxNegatorAlternatives = 5
)

// negatorEdit is one proof that a negator was added or removed. original is the
// text around the negator and replaced the same text with the negator edited
// out. An edge flag marks an anchor shortened by a line boundary, which only
// matches at a line boundary of the other text.
type negatorEdit struct {
	original, replaced  string
	leftEdge, rightEdge bool
}

// negatorOccurrence holds the rewrites of one ambiguous negator.
type negatorOccurrence struct {
	edits [maxNegatorAlternatives]negatorEdit
	n     int
}

// denseNegators holds the ambiguous Korean and Japanese negators of a text, in
// source order, at most maxAlignedEdits per script. Later occurrences never
// override. lineText is the text with its line separators kept. It is set only
// when the text has Hangul or Hiragana and a line separator.
type denseNegators struct {
	lineText         string
	korean, japanese []negatorOccurrence
}

var koreanPredicateEndings = runeLists(
	"습니다", "습니까", "니다", "니까", "는다", "었다", "았다", "했다", "였다", "한다", "하다", "된다", "이다",
	"어요", "아요", "해요", "하고", "해서", "하면", "하며", "하니", "하지", "하게",
	"할까요", "했다면", "았어요", "었어요", "하세요", "하십시오",
)

// koreanWholePredicates are endings that form a predicate by themselves.
var koreanWholePredicates = runeLists(
	"해", "해요", "해라", "해도", "하다", "한다", "했다", "하고", "해서", "하면", "하며", "하니", "하지", "하게",
)

// koreanCopulaShapes are endings that the copula 이다 shares with verbs whose
// stem ends in 이, as in 내용이다 and 보입니다. After 안 or 못 they count only
// with a matched deletion, because 안 before a noun is the noun "interior" and
// 못 the noun "nail".
var koreanCopulaShapes = runeLists(
	"이다", "입니다", "입니까", "이니까", "이었다", "였다", "이었었다", "였었다",
	"이었습니다", "였습니다", "이었습니까", "였습니까", "이었었습니다", "였었습니다",
	"이었어요", "였어요", "이었었어요", "였었어요", "이십니다", "이십니까", "이셨습니다", "이셨어요",
)

// koreanCopulaShaped reports whether word ends in a copula shape. 하였다 and
// the other 하였- forms are the verb 하다 and are not copula-shaped.
func koreanCopulaShaped(word []rune) bool {
	for _, shape := range koreanCopulaShapes {
		if hasRuneSuffix(word, shape) {
			rest := len(word) - len(shape)
			return shape[0] != '였' || rest == 0 || word[rest-1] != '하'
		}
	}
	return false
}

// japaneseLexicalNai lists words that end in ない without being negations.
var japaneseLexicalNai = runeLists(
	"少ない", "危ない", "切ない", "すくない", "あぶない", "せつない", "おさない", "きたない", "つたない", "はかない",
	"もったいない", "勿体ない", "だらしない", "とんでもない",
)

func runeLists(words ...string) [][]rune {
	out := make([][]rune, len(words))
	for i, word := range words {
		out[i] = []rune(word)
	}
	return out
}

func hasRuneSuffix(runes, suffix []rune) bool {
	return len(runes) >= len(suffix) && slices.Equal(runes[len(runes)-len(suffix):], suffix)
}

func isHangul(r rune) bool { return r >= 0x1100 && unicode.Is(unicode.Hangul, r) }

// scanDenseNegators reads the Korean and Japanese negators. It runs on the
// normalized runes before line separators are flattened, so no anchor crosses
// a line.
func (x *meaningSignals) scanDenseNegators() {
	var hangul, hiragana bool
	for _, r := range x.runes {
		if r < 0x1100 {
			continue
		}
		hangul = hangul || isHangul(r)
		hiragana = hiragana || unicode.Is(unicode.Hiragana, r)
	}
	if !hangul && !hiragana {
		return
	}
	if slices.ContainsFunc(x.runes, isLineSeparator) {
		x.dense.lineText = string(x.runes)
	}
	if hangul {
		x.scanKorean()
	}
	if hiragana {
		x.scanJapanese()
	}
}

func (x *meaningSignals) scanKorean() {
	runes := x.runes
	for i := 0; i < len(runes); {
		if !isHangul(runes[i]) {
			i++
			continue
		}
		start := i
		for i < len(runes) && isHangul(runes[i]) {
			i++
		}
		switch {
		case i-start == 1 && (runes[start] == '안' || runes[start] == '못'):
			x.scanKoreanShortNegator(start, i)
		case i-start >= 2 && runes[start] == '못':
			x.scanKoreanAttachedAbility(start, i)
		}
	}
}

// scanKoreanShortNegator reads a one-syllable 안 or 못 token that stands before
// the predicate it negates. The predicate is the next Hangul word, after one
// space and no punctuation or line break. A supported ending confirms the
// negator unless it has the shape of the copula 이다. Copula-shaped words,
// casual endings, 하다 attributives and any other regular stem ending in 다 or
// 요 are kept as candidates that need an edit.
func (x *meaningSignals) scanKoreanShortNegator(start, end int) {
	runes := x.runes
	next := end + 1
	if next >= len(runes) || runes[end] != ' ' || !isHangul(runes[next]) {
		return
	}
	stop := next
	for stop < len(runes) && isHangul(runes[stop]) {
		stop++
	}
	predicate := runes[next:stop]
	copula := koreanCopulaShaped(predicate)
	switch last := predicate[len(predicate)-1]; {
	case !copula && koreanPredicate(predicate),
		runes[start] == '못' && x.followsJi(start) && isKoreanAbilityStem(predicate[0]):
		x.addTerm(string(runes[start]))
	case (copula || len(predicate) >= 2 && (last == '다' || last == '요') || koreanCasualEnding(last) || koreanHaAttributive(predicate)) && len(x.dense.korean) < maxAlignedEdits:
		if edit, ok := x.anchoredEdit(start, stop, string(predicate)); ok {
			x.dense.korean = append(x.dense.korean, negatorOccurrence{edits: [maxNegatorAlternatives]negatorEdit{edit}, n: 1})
		}
	}
}

// scanKoreanAttachedAbility reads 못 at the start of a longer Hangul word, as in
// 못합니다. After a word ending in 지 it is the long form of a negation, as in
// 열지 못합니다. Elsewhere it needs a closed form or a supported ending.
func (x *meaningSignals) scanKoreanAttachedAbility(start, end int) {
	word := x.runes[start:end]
	if !isKoreanAbilityStem(word[1]) {
		return
	}
	closed := len(word) == 2 && (word[1] == '해' || word[1] == '함')
	if x.followsJi(start) || closed || len(word) >= 3 && koreanPredicate(word) {
		x.addTerm("못")
		return
	}
	// An attributive form such as 못하는 or 못할 counts only when the other text
	// holds the same word without 못 between the same anchors.
	if (len(word) == 2 && (word[1] == '한' || word[1] == '할') || koreanHaAttributive(word[1:])) && len(x.dense.korean) < maxAlignedEdits {
		if edit, ok := x.anchoredEdit(start, start+1, ""); ok {
			x.dense.korean = append(x.dense.korean, negatorOccurrence{edits: [maxNegatorAlternatives]negatorEdit{edit}, n: 1})
		}
	}
}

// koreanCasualEnding reports whether a syllable can close an informal
// predicate in -아 or -어 without a final consonant, as in 가, 봐, 먹어 or 해.
// Syllables in ㅔ, such as the numeral 세, are not included.
func koreanCasualEnding(r rune) bool {
	if r < 0xAC00 || r > 0xD7A3 {
		return false
	}
	s := r - 0xAC00
	if s%28 != 0 {
		return false
	}
	switch (s / 28) % 21 {
	case 0, 1, 4, 6, 9, 10, 14: // ㅏ ㅐ ㅓ ㅕ ㅘ ㅙ ㅝ
		return true
	}
	return false
}

// koreanHaAttributive reports whether word is an attributive form of 하다 that
// is neither a numeral nor a noun: 하는, 할, 하던 or 했던.
func koreanHaAttributive(word []rune) bool {
	switch string(word) {
	case "하는", "할", "하던", "했던":
		return true
	}
	return false
}

// followsJi reports whether a Hangul word ending in 지 and one space precede
// the word at start.
func (x *meaningSignals) followsJi(start int) bool {
	return start >= 2 && x.runes[start-1] == ' ' && x.runes[start-2] == '지'
}

func isKoreanAbilityStem(r rune) bool {
	switch r {
	case '하', '한', '해', '했', '할', '합', '함':
		return true
	}
	return false
}

// koreanPredicate reports whether word ends in a supported predicate ending
// with at least one syllable before it, or is a whole predicate by itself.
func koreanPredicate(word []rune) bool {
	for _, ending := range koreanPredicateEndings {
		if len(word) > len(ending) && hasRuneSuffix(word, ending) {
			return true
		}
	}
	for _, whole := range koreanWholePredicates {
		if slices.Equal(word, whole) {
			return true
		}
	}
	return false
}

func (x *meaningSignals) scanJapanese() {
	runes := x.runes
	for i := 1; i+1 < len(runes) && len(x.dense.japanese) < maxAlignedEdits; i++ {
		if runes[i] != 'な' || runes[i+1] != 'い' || !unicode.In(runes[i-1], unicode.Hiragana, unicode.Han) {
			continue
		}
		if slices.ContainsFunc(japaneseLexicalNai, func(word []rune) bool { return hasRuneSuffix(runes[:i+2], word) }) {
			continue
		}
		var occurrence negatorOccurrence
		rewrites, count, _ := japaneseNaiRewrites(runes, i)
		for _, rewrite := range rewrites[:count] {
			if edit, ok := x.anchoredEdit(rewrite.start, rewrite.end, rewrite.text); ok {
				occurrence.edits[occurrence.n] = edit
				occurrence.n++
			}
		}
		if occurrence.n > 0 {
			x.dense.japanese = append(x.dense.japanese, occurrence)
		}
	}
}

// naiRewrite replaces runes[start:end] with text.
type naiRewrite struct {
	start, end int
	text       string
}

// japaneseNaiRewrites lists the affirmative forms of the ない at runes[i:i+2].
// An irregular or copular rule is the only rewrite when it matches. Otherwise
// each regular rule that fits is tried, up to maxNegatorAlternatives: the
// inflection rules and the existential ない, whose counterpart is ある. か
// after 行 gives the te form って; after hiragana い, 逝 or 往 it gives both
// って and いて. total is the number of rewrites the rules produced before the
// cap.
func japaneseNaiRewrites(runes []rune, i int) (rewrites [maxNegatorAlternatives]naiRewrite, n, total int) {
	add := func(start, end int, text string) {
		total++
		if n < len(rewrites) {
			rewrites[n] = naiRewrite{start, end, text}
			n++
		}
	}
	plain := i + 2
	end := plain
	polite := i+3 < len(runes) && runes[i+2] == 'で' && runes[i+3] == 'す'
	te := !polite && i+2 < len(runes) && runes[i+2] == 'で' && (i+3 >= len(runes) || runes[i+3] != 'し')
	if polite {
		end = i + 4
	}
	copula := func(start int) {
		add(start, end, "だ")
		add(start, end, "です")
		add(start, end, "である")
	}
	prev := runes[i-1]
	switch {
	case prev == 'は' && i >= 2 && runes[i-2] == 'で', prev == 'ゃ' && i >= 2 && runes[i-2] == 'じ':
		copula(i - 2)
		return
	case prev == 'で':
		copula(i - 1)
		return
	case prev == 'し' || prev == 'こ':
		stem, dictionary := "し", "する"
		if prev == 'こ' {
			stem, dictionary = "き", "くる"
		}
		switch {
		case te:
			add(i-1, i+3, stem+"て")
		case polite:
			add(i-1, end, stem+"ます")
		default:
			add(i-1, plain, dictionary)
			add(i-1, plain, stem+"ます")
		}
		return
	}
	if godan, ok := godanForms(prev); ok {
		switch {
		case te:
			switch {
			case prev == 'か' && i >= 2 && runes[i-2] == '行':
				// 行く has only the irregular te form.
				add(i-1, i+3, "って")
			case prev == 'か' && i >= 2 && strings.ContainsRune("い逝往", runes[i-2]):
				// いく, 逝く and 往く take the irregular te form; the regular one is
				// kept as well because some spellings and readings conjugate regularly.
				add(i-1, i+3, "って")
				add(i-1, i+3, godan.te)
			default:
				add(i-1, i+3, godan.te)
			}
		case polite:
			add(i-1, end, string(godan.stem)+"ます")
		default:
			add(i-1, plain, string(godan.dictionary))
			add(i-1, plain, string(godan.stem)+"ます")
		}
	}
	if prev == 'く' {
		add(i-1, plain, "い")
		if i >= 2 && runes[i-2] == 'よ' {
			add(i-2, plain, "いい")
		}
	}
	if isVowelStemEnd(prev) {
		switch {
		case te:
			add(i, i+3, "て")
		case polite:
			add(i, end, "ます")
		default:
			add(i, plain, "る")
			add(i, plain, "ます")
		}
	}
	if !polite && i >= 2 && (runes[i-2] == '必' || runes[i-2] == '不') && prev == '要' {
		add(i, plain, "な")
	}
	if !polite {
		add(i, plain, "ある")
	}
	add(i, end, "あります")
	return
}

type godanForm struct {
	dictionary, stem rune
	te               string
}

// godanForms maps the final kana of a godan negative stem to the endings of
// its dictionary form, its ます stem and its て form: 書かない to 書く, 書き
// and 書いて.
func godanForms(r rune) (godanForm, bool) {
	switch r {
	case 'か':
		return godanForm{'く', 'き', "いて"}, true
	case 'が':
		return godanForm{'ぐ', 'ぎ', "いで"}, true
	case 'さ':
		return godanForm{'す', 'し', "して"}, true
	case 'た':
		return godanForm{'つ', 'ち', "って"}, true
	case 'な':
		return godanForm{'ぬ', 'に', "んで"}, true
	case 'ば':
		return godanForm{'ぶ', 'び', "んで"}, true
	case 'ま':
		return godanForm{'む', 'み', "んで"}, true
	case 'ら':
		return godanForm{'る', 'り', "って"}, true
	case 'わ':
		return godanForm{'う', 'い', "って"}, true
	}
	return godanForm{}, false
}

// isVowelStemEnd reports whether r can end the stem of a vowel-stem verb: a Han
// character or a Hiragana syllable of the い or え row.
func isVowelStemEnd(r rune) bool {
	return unicode.Is(unicode.Han, r) || strings.ContainsRune("いきしちにひみりぎじぢびぴえけせてねへめれげぜでべぺ", r)
}

// anchoredEdit builds the edit that replaces runes[start:end] with replacement
// between the anchors on the same line. It reports false when both anchors are
// empty, since two empty anchors share no text.
func (x *meaningSignals) anchoredEdit(start, end int, replacement string) (negatorEdit, bool) {
	runes := x.runes
	left := start
	for left > 0 && start-left < negatorAnchorWidth && !isLineSeparator(runes[left-1]) {
		left--
	}
	right := end
	for right < len(runes) && right-end < negatorAnchorWidth && !isLineSeparator(runes[right]) {
		right++
	}
	if left == start && right == end {
		return negatorEdit{}, false
	}
	return negatorEdit{
		original:  string(runes[left:right]),
		replaced:  string(runes[left:start]) + replacement + string(runes[end:right]),
		leftEdge:  start-left < negatorAnchorWidth,
		rightEdge: right-end < negatorAnchorWidth,
	}, true
}

// negatorEdited reports whether an ambiguous negator of x was added to or
// removed from y. A rewrite proves it when y holds the rewritten text between
// the same anchors and does not hold x's own text there.
func negatorEdited(x, y *meaningSignals) bool {
	for _, occurrences := range [][]negatorOccurrence{x.dense.korean, x.dense.japanese} {
		for i := range occurrences {
			occurrence := &occurrences[i]
			for _, edit := range occurrence.edits[:occurrence.n] {
				if !y.containsAnchored(edit.original, edit.leftEdge, edit.rightEdge) &&
					y.containsAnchored(edit.replaced, edit.leftEdge, edit.rightEdge) {
					return true
				}
			}
		}
	}
	return false
}

// containsAnchored reports whether the line view holds needle. A needle with
// an edge flag must also begin or end at a line boundary.
func (x *meaningSignals) containsAnchored(needle string, leftEdge, rightEdge bool) bool {
	text := x.text
	if x.dense.lineText != "" {
		text = x.dense.lineText
	}
	for from := 0; from < len(text); {
		at := strings.Index(text[from:], needle)
		if at < 0 {
			return false
		}
		at += from
		end := at + len(needle)
		if (!leftEdge || atLineStart(text, at)) && (!rightEdge || atLineEnd(text, end)) {
			return true
		}
		from = at + 1
	}
	return false
}

func atLineStart(text string, at int) bool {
	if at == 0 {
		return true
	}
	r, _ := utf8.DecodeLastRuneInString(text[:at])
	return isLineSeparator(r)
}

func atLineEnd(text string, at int) bool {
	if at == len(text) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(text[at:])
	return isLineSeparator(r)
}
