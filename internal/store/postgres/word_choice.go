package postgres

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

const (
	// rarestShare is the smallest share of the chunks that a word counts for. A sample
	// says little about rarer words, and a higher weight for them brings no more hits.
	rarestShare = 0.003
	// chosenShare is the part of the chunks up to which a search of a large store widens
	// its choice, as far as a sample can tell. A smaller part loses hits in a store about
	// one subject, and a larger one takes more time.
	chosenShare = 0.04
)

// wordSample tells how many of the read chunks hold each word of a question.
type wordSample struct {
	read   int
	counts []int
	// holders has the positions of these chunks for each word, in ascending order. Only
	// the sample of the whole store has them, for chooseWords.
	holders [][]int32
}

// questionWord is a word of a question with its share of the searched chunks.
type questionWord struct {
	number  int32
	share   float64
	holders []int32
}

// weight is the weight of BM25 for a word with this share.
func (w questionWord) weight() float64 { return -math.Log(w.share) }

// weighWords returns the words with their shares, the rarest first.
func weighWords(numbers []int32, sample wordSample) []questionWord {
	words := make([]questionWord, len(numbers))
	for i, number := range numbers {
		share := (float64(sample.counts[i]) + 0.5) / float64(sample.read+1)
		words[i] = questionWord{number: number, share: max(share, rarestShare)}
		if sample.holders != nil {
			words[i].holders = sample.holders[i]
		}
	}
	slices.SortStableFunc(words, func(a, b questionWord) int { return cmp.Compare(a.share, b.share) })
	return words
}

// weightVector returns the weights of the words as a sparsevec literal.
func weightVector(words []questionWord) string {
	ordered := slices.Clone(words)
	slices.SortFunc(ordered, func(a, b questionWord) int { return cmp.Compare(a.number, b.number) })
	b := []byte{'{'}
	for i, word := range ordered {
		if i > 0 {
			b = append(b, ',')
		}
		b = strconv.AppendInt(b, int64(word.number), 10)
		b = append(b, ':')
		b = strconv.AppendFloat(b, word.weight(), 'g', -1, 32)
	}
	return string(b) + "}/" + strconv.Itoa(wordNumbers)
}

// wordChoice selects the chunks that hold one of the words in one, or two of the words
// in one and two together, or every word of one entry of all.
type wordChoice struct {
	one, two []int32
	all      [][]int32
}

// choiceSteps are the widths that chooseWords tries. The shares of the words that select
// a chunk in pairs add up to such a number, those of the words that do it alone to
// a pairedPart of it.
var choiceSteps = []float64{0.06, 0.12, 0.18, 0.25, 0.35, 0.45, 0.6, 0.8, 1, 1.5, 2, 3}

const pairedPart = 24

// chooseWords returns the widest choice that selects at most limit of the sampled chunks,
// and how many of them it selects. A chunk without a rare word seldom is among the best, so most of them need no
// score. How many hold a rare word differs with the store: in one about a single subject
// most words are common.
//
// The narrowest choice counts in any case. It selects more if even the rarest word is
// common, and none of the sample if its words are too rare to be in it. These are the
// words that a question for a code needs, so common words are not added for them. If no
// chunk holds them, as with a misspelled word, the choice selects nothing.
func chooseWords(words []questionWord, read int, limit float64) (choice wordChoice, selected int) {
	choice, selected = widen(words, read, choiceSteps[0])
	for _, step := range choiceSteps[1:] {
		wider, more := widen(words, read, step)
		if float64(more) > limit {
			return choice, selected
		}
		choice, selected = wider, more
	}
	all := wordChoice{}
	held := make([]bool, read)
	holders := 0
	for _, word := range words {
		all.one = append(all.one, word.number)
		for _, position := range word.holders {
			if !held[position] {
				held[position] = true
				holders++
			}
		}
	}
	if float64(holders) > limit {
		return choice, selected
	}
	return all, holders
}

// widen returns the choice of one step and how many of the sampled chunks it selects. The
// rarest word always selects alone, and so does each one of the smallest share, whatever
// their order in the question. At least two words can select together.
func widen(words []questionWord, read int, step float64) (choice wordChoice, selected int) {
	held := make([]uint8, read)
	sum := 0.0
	for i, word := range words {
		sum += word.share
		alone := i == 0 || word.share <= rarestShare || sum <= step/pairedPart
		switch {
		case alone:
			choice.one = append(choice.one, word.number)
		case i == 1 || sum <= step:
			choice.two = append(choice.two, word.number)
		default:
			return choice, selected
		}
		for _, position := range word.holders {
			before := held[position]
			held[position] = min(2, before+1)
			if alone {
				held[position] = 2
			}
			if before < 2 && held[position] == 2 {
				selected++
			}
		}
	}
	return choice, selected
}

// condition returns the choice as a condition that the index on the words answers.
func (c wordChoice) condition(args []any) (sql string, next []any) {
	holds := func(numbers []int32) string {
		args = append(args, numbers)
		return fmt.Sprintf("%s && $%d::int4[]", wordNumbersSQL, len(args))
	}
	parts := []string{holds(c.one)}
	for i := range c.two[:max(0, len(c.two)-1)] {
		parts = append(parts, holds(c.two[i:i+1])+" AND "+holds(c.two[i+1:]))
	}
	for _, words := range c.all {
		every := make([]string, len(words))
		for i := range words {
			every[i] = holds(words[i : i+1])
		}
		parts = append(parts, strings.Join(every, " AND "))
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}
