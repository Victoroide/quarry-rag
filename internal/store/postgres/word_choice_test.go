package postgres

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWeighWords(t *testing.T) {
	sample := wordSample{read: 99, counts: []int{99, 0, 9}}
	words := weighWords([]int32{30, 20, 10}, sample)
	assert.Equal(t, []int32{20, 10, 30}, []int32{words[0].number, words[1].number, words[2].number}, "the rarest first")
	assert.InDelta(t, 0.005, words[0].share, 1e-9)
	assert.InDelta(t, 0.095, words[1].share, 1e-9)
	assert.InDelta(t, 0.995, words[2].share, 1e-9)
	assert.InDelta(t, -math.Log(0.095), words[1].weight(), 1e-9)
	assert.Positive(t, words[2].weight(), "a word in every chunk still counts a little")
	assert.Equal(t, "{10:2.3538785,20:5.2983174,30:0.005012542}/1000000000", weightVector(words), "in the order of the numbers")
	rare := weighWords([]int32{1}, wordSample{read: 100_000, counts: []int{0}})
	assert.InDelta(t, rarestShare, rare[0].share, 1e-12)
}

// positions returns the numbers from a up to b.
func positions(a, b int32) (out []int32) {
	for ; a < b; a++ {
		out = append(out, a)
	}
	return out
}

// storeSampleOf returns a sample whose words are held by the given chunks.
func storeSampleOf(read int, holders ...[]int32) wordSample {
	sample := wordSample{read: read, holders: holders}
	for _, chunks := range holders {
		sample.counts = append(sample.counts, len(chunks))
	}
	return sample
}

func TestChooseWordsKeepsTheScoredPartSmall(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2)) // #nosec G404 -- repeatable test data.
	const read = 2000
	for _, shares := range [][]float64{
		{0.001, 0.002, 0.01, 0.04, 0.3, 0.6}, {0.02, 0.05, 0.1, 0.2, 0.3, 0.4, 0.5, 0.9}, {0.001}, {0.01, 0.02}, {0.03, 0.9},
	} {
		var held [][]int32
		var numbers []int32
		for i, share := range shares {
			var holders []int32
			for position := range int32(read) {
				if random.Float64() < share {
					holders = append(holders, position)
				}
			}
			numbers, held = append(numbers, int32(i+1)), append(held, holders)
		}
		words := weighWords(numbers, storeSampleOf(read, held...))
		choice, told := chooseWords(words, read, chosenShare*read)
		weight := map[int32]int{}
		for i, holders := range held {
			step := 0
			switch {
			case slices.Contains(choice.one, int32(i+1)):
				step = 2
			case slices.Contains(choice.two, int32(i+1)):
				step = 1
			}
			for _, position := range holders {
				weight[position] += step
			}
		}
		selected := 0
		for _, n := range weight {
			if n >= 2 {
				selected++
			}
		}
		assert.LessOrEqual(t, float64(selected), chosenShare*read, "shares %v", shares)
		assert.Equal(t, selected, told, "shares %v", shares)
		assert.Positive(t, selected, "shares %v", shares)
		assert.Contains(t, choice.one, words[0].number, "the rarest word selects alone")
	}

	// If even the rarest word is common, it selects alone all the same.
	common := weighWords([]int32{1, 2}, storeSampleOf(100, positions(0, 40), positions(0, 60)))
	choice, selected := chooseWords(common, 100, chosenShare*100)
	assert.Equal(t, []int32{1}, choice.one)
	assert.Equal(t, 40, selected)
	// In a question with rare words only, each one selects alone. Equal shares keep the order.
	rare := weighWords([]int32{1, 2, 3}, storeSampleOf(2000, []int32{1}, []int32{2}, nil))
	choice, selected = chooseWords(rare, 2000, chosenShare*2000)
	assert.Equal(t, wordChoice{one: []int32{1, 2, 3}}, choice)
	assert.Equal(t, 2, selected)
}

// TestAWordThatTheSampleMissesSelectsAlone has questions like "What is the KX-200?". Nearly every
// chunk has two of the common words, and scoring them all would find the code no better.
func TestAWordThatTheSampleMissesSelectsAlone(t *testing.T) {
	const read = 5000
	common := [][]int32{positions(0, 4500), positions(200, 4900), positions(0, 4000)}
	choice, _ := chooseWords(weighWords([]int32{1, 2, 3, 9}, storeSampleOf(read, append(common, nil)...)), read, chosenShare*read)
	assert.Equal(t, []int32{9}, choice.one)
	assert.Less(t, len(choice.two), 2, "no two common words select a chunk")

	// Several of them select alone each, in whatever order the question names them. A tenth of
	// the chunks has both of the other words.
	seldom := [][]int32{positions(0, 1500), positions(1000, 2600)}
	codes := []int32{11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22}
	for range 2 {
		slices.Reverse(codes)
		choice, _ = chooseWords(weighWords(append([]int32{1, 2}, codes...), storeSampleOf(read, append(seldom, make([][]int32, len(codes))...)...)), read, chosenShare*read)
		assert.ElementsMatch(t, codes, choice.one)
	}
}

func TestWordChoiceCondition(t *testing.T) {
	sql, args := wordChoice{one: []int32{1, 2}, two: []int32{3, 4, 5}}.condition([]any{"first"})
	const n = wordNumbersSQL
	assert.Equal(t, "("+n+" && $2::int4[] OR "+n+" && $3::int4[] AND "+n+" && $4::int4[] OR "+n+" && $5::int4[] AND "+n+" && $6::int4[])", sql)
	assert.Equal(t, []any{"first", []int32{1, 2}, []int32{3}, []int32{4, 5}, []int32{4}, []int32{5}}, args)
	sql, args = wordChoice{one: []int32{1}, two: []int32{2}}.condition(nil)
	assert.Equal(t, "("+n+" && $1::int4[])", sql, "one word makes no pair")
	assert.Equal(t, []any{[]int32{1}}, args)
}

func TestAddRare(t *testing.T) {
	const read = 1000
	words := weighWords([]int32{1, 2}, storeSampleOf(read, positions(0, 20), positions(10, 40)))
	choice, selected := chooseWords(words, read, 40)
	before := wordChoice{one: slices.Clone(choice.one), two: slices.Clone(choice.two)}
	// The rare forms select alone, also one that the sample misses. A common one does not.
	forms := weighWords([]int32{7, 8, 9}, storeSampleOf(read, positions(0, 100), []int32{5, 6}, nil))
	choice.addRare(forms, selected, 60)
	assert.Equal(t, append(before.one, 8, 9), choice.one)
	assert.Equal(t, before.two, choice.two)
	// They never select more than the limit.
	choice = wordChoice{one: []int32{1}}
	choice.addRare(forms, 39, 40)
	assert.Equal(t, []int32{1, 9}, choice.one)
}

// The words of a day are common in a store with many days, but few chunks hold all three.
func TestADaySelectsTheChunksWithAllItsWords(t *testing.T) {
	const read = 1000
	year, month, day := indexedNumber("2024"), indexedNumber("03"), indexedNumber("01")
	known := &wordKnowledge{read: read, holders: map[int32][]int32{year: positions(0, 300), month: positions(100, 200), day: positions(195, 260)}}
	for _, question := range []string{"ends 01.03.2024", "ends March 1, 2024"} {
		numbers, _ := questionNumbers(question)
		forms, days := otherForms(question, numbers)
		require.Equal(t, [][]int32{{year, month, day}}, days)
		choice, selected := chooseWords(weighWords(numbers, known.sample(numbers)), read, 40)
		selected = choice.addRare(weighWords(forms, known.sample(forms)), selected, 40)
		assert.Zero(t, selected)
		without, args := choice.condition(nil)
		choice.addDays(days, known, selected, 40)
		assert.Equal(t, days, choice.all)
		sql, _ := choice.condition(nil)
		n := func(i int) string { return fmt.Sprintf("%s && $%d::int4[]", wordNumbersSQL, len(args)+i) }
		assert.Equal(t, strings.TrimSuffix(without, ")")+" OR "+n(1)+" AND "+n(2)+" AND "+n(3)+")", sql)
		// Five chunks hold the day, which is too many for this limit.
		choice.all = nil
		choice.addDays(days, known, selected, 4)
		assert.Empty(t, choice.all)
	}
}
