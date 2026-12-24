package chunker

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/stretchr/testify/require"
)

// words returns a text of n different words.
func words(prefix string, n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "%s%d ", prefix, i)
	}
	return strings.TrimSpace(b.String())
}

type slideChunk struct {
	pages []int
	text  string
}

func slideChunks(t *testing.T, chunks []domain.Chunk) []slideChunk {
	t.Helper()
	ids := make(map[domain.ChunkID]bool)
	out := make([]slideChunk, 0, len(chunks))
	for i, chunk := range chunks {
		require.Equal(t, i, chunk.Index)
		require.False(t, ids[chunk.ID], "chunk IDs repeat")
		ids[chunk.ID] = true
		pages, _ := chunk.Metadata[domain.LayoutPagesKey].([]int)
		out = append(out, slideChunk{pages, chunk.Text})
	}
	return out
}

func deck(slides ...string) string { return strings.Join(slides, domain.SlideBreak) }

func TestChunkSlidesJoinsWholeSlides(t *testing.T) {
	small, middle, large := words("small", 10), words("middle", 60), words("large", 150)
	text := deck("", small, "Costs\n\nNorth\t7\n\n[Notes]\nSay this.", "", middle, large, small)
	chunks, err := NewChunker(512, 64).ChunkSlides(t.Context(), "deck", text, nil)
	require.NoError(t, err)
	require.Equal(t, []slideChunk{
		{[]int{2, 3, 5}, small + "\n\nCosts\n\nNorth 7\n\n[Notes] Say this.\n\n" + middle},
		{[]int{6}, large},
		{[]int{7}, small},
	}, slideChunks(t, chunks))
	for _, size := range []int{EstimateTokens(chunks[0].Text), EstimateTokens(chunks[2].Text)} {
		require.LessOrEqual(t, size, slideGroupTokens)
	}
	require.Greater(t, EstimateTokens(large), slideGroupTokens)
}

// A group is not larger than a chunk.
func TestChunkSlidesJoinsUpToASmallChunkSize(t *testing.T) {
	slides := []string{words("a", 4), words("b", 4), words("c", 4)}
	size := EstimateTokens(slides[0] + "\n\n" + slides[1])
	chunks, err := NewChunker(size, 0).ChunkSlides(t.Context(), "deck", deck(slides...), nil)
	require.NoError(t, err)
	require.Equal(t, []slideChunk{{[]int{1, 2}, slides[0] + "\n\n" + slides[1]}, {[]int{3}, slides[2]}}, slideChunks(t, chunks))
}

// No chunk holds a part of a slide that fits into the chunk size, whatever that size is.
func TestChunkSlidesCutsOnlyLargeSlides(t *testing.T) {
	for _, size := range []int{16, 48, 100, 200, 512} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			var slides []string
			for i := range 40 {
				slides = append(slides, words(fmt.Sprintf("s%dw", i), 1+i*7))
			}
			chunks, err := NewChunker(size, size/8).ChunkSlides(t.Context(), "deck", deck(slides...), nil)
			require.NoError(t, err)
			parts := make(map[int]int)
			for _, chunk := range slideChunks(t, chunks) {
				require.LessOrEqual(t, EstimateTokens(chunk.text), size)
				if len(chunk.pages) > 1 {
					require.LessOrEqual(t, EstimateTokens(chunk.text), slideGroupTokens)
				}
				for _, page := range chunk.pages {
					parts[page]++
					if len(chunk.pages) > 1 {
						require.Contains(t, chunk.text, slides[page-1])
					}
				}
			}
			for i, slide := range slides {
				if EstimateTokens(slide) <= size {
					require.Equal(t, 1, parts[i+1], "slide %d", i+1)
				} else {
					require.Greater(t, parts[i+1], 1, "slide %d", i+1)
				}
			}
		})
	}
}

// A model with lower limits than the estimate gets whole slides too.
func TestChunkSlidesWithAnEmbeddingProfile(t *testing.T) {
	profile := chunkInputProfile(t, `{"provider":"openai","model":"embed","revision":"r1","max_bytes":60}`,
		embeddinginput.Target{Provider: "openai", Model: "embed"})
	slides := []string{"The gates open at six.", "The gates close at nine in summer.", words("long", 30)}
	chunks, err := NewChunker(512, 0).ChunkSlides(t.Context(), "deck", deck(slides...), profile)
	require.NoError(t, err)
	got := slideChunks(t, chunks)
	require.Equal(t, slideChunk{[]int{1}, slides[0]}, got[0])
	require.Equal(t, slideChunk{[]int{2}, slides[1]}, got[1])
	require.Greater(t, len(got), 3)
	for _, chunk := range got[2:] {
		require.Equal(t, []int{3}, chunk.pages)
	}
	want := slideChunks(t, chunks)
	for i := range chunks {
		chunks[i].Metadata = nil
	}
	require.NoError(t, AttachSlidePages(t.Context(), chunks, deck(slides...)))
	require.Equal(t, want, slideChunks(t, chunks))
}

func TestChunkSlidesRecordsLineBoundaries(t *testing.T) {
	text := deck("First\nline", "Second slide")
	c := NewChunker(512, 64)
	with, err := c.ChunkSlidesWithLineBoundaries(t.Context(), "deck", text, nil)
	require.NoError(t, err)
	without, err := c.ChunkSlides(t.Context(), "deck", text, nil)
	require.NoError(t, err)
	require.Equal(t, slideChunks(t, without), slideChunks(t, with))
	require.Equal(t, []domain.SourceLineBoundary{{Offset: 5, Kind: domain.SourceLineBreak}, {Offset: 10, Kind: domain.SourceParagraphBreak}}, with[0].SourceLineBoundaries)
}

// Slides of few different words, of which many repeat, get back the pages of their chunks.
func TestAttachSlidePagesOfRandomDecks(t *testing.T) {
	vocabulary := []string{"agenda", "gate.", "x", "seven", "North\t7", "costs", "\n\n", "\n"}
	for seed := range int64(400) {
		random := rand.New(rand.NewSource(seed)) // #nosec G404 -- test data.
		var slides []string
		for range 1 + random.Intn(12) {
			var b strings.Builder
			for range random.Intn([]int{12, 60, 400}[random.Intn(3)]) {
				b.WriteString(vocabulary[random.Intn(len(vocabulary))] + " ")
			}
			slides = append(slides, b.String())
			if random.Intn(3) == 0 {
				slides = append(slides, slides[random.Intn(len(slides))])
			}
		}
		chunks, err := NewChunker(16+random.Intn(300), random.Intn(40)).ChunkSlides(t.Context(), "deck", deck(slides...), nil)
		require.NoError(t, err)
		want := slideChunks(t, chunks)
		for i := range chunks {
			chunks[i].Metadata = nil
		}
		require.NoError(t, AttachSlidePages(t.Context(), chunks, deck(slides...)))
		require.Equal(t, want, slideChunks(t, chunks), "seed %d", seed)
	}
}

// A slide above the chunk size that repeats its lines can lose its number, and those of
// the later chunks, but no chunk gets the number of another slide.
func TestAttachSlidePagesNamesNoOtherSlide(t *testing.T) {
	profile := chunkInputProfile(t, `{"provider":"openai","model":"embed","revision":"r1","max_bytes":60}`,
		embeddinginput.Target{Provider: "openai", Model: "embed"})
	lines := []string{"North\t7", "Total\t0", "Questions?", "Thank you", "The gate closes at nine."}
	all, found := 0, 0
	for seed := range int64(600) {
		random := rand.New(rand.NewSource(seed)) // #nosec G404 -- test data.
		var slides []string
		for range 2 + random.Intn(8) {
			var b strings.Builder
			for range 1 + random.Intn([]int{3, 60}[random.Intn(2)]) {
				b.WriteString(lines[random.Intn(len(lines))] + "\n\n")
			}
			slides = append(slides, b.String())
		}
		limits := []*embeddinginput.Profile{nil, profile}[seed%2]
		chunks, err := NewChunker(16+random.Intn(100), 0).ChunkSlides(t.Context(), "deck", deck(slides...), limits)
		require.NoError(t, err)
		want := slideChunks(t, chunks)
		for i := range chunks {
			chunks[i].Metadata = nil
		}
		require.NoError(t, AttachSlidePages(t.Context(), chunks, deck(slides...)))
		for i, got := range slideChunks(t, chunks) {
			all++
			if got.pages != nil {
				found++
				require.Equal(t, want[i], got, "seed %d, chunk %d", seed, i)
			}
		}
	}
	require.Greater(t, found, all*9/10)
}

// The limit of a profile holds for the presentation, not for each slide.
func TestChunkSlidesKeepsTheLimitOfAProfile(t *testing.T) {
	profile := chunkInputProfile(t, `{"provider":"openai","model":"embed","revision":"r1","max_bytes":8}`,
		embeddinginput.Target{Provider: "openai", Model: "embed"})
	slide := strings.Repeat("1234567 ", maxProfileChunks/2)
	_, err := NewChunker(512, 0).ChunkSlides(t.Context(), "deck", deck(slide, slide), profile)
	require.NoError(t, err)
	_, err = NewChunker(512, 0).ChunkSlides(t.Context(), "deck", deck(slide, slide, "End"), profile)
	require.ErrorIs(t, err, errEmbeddingChunkCount)
}

func TestAttachSlidePages(t *testing.T) {
	same, long := words("same", 90), words("long", 300)
	for name, text := range map[string]string{
		"groups":                       deck("", "One", "Two", "", words("three", 100), "Four"),
		"equal slides":                 deck("Agenda", same, "Agenda", "Agenda", same, "Agenda", same),
		"slides that begin alike":      deck(same, same+" more", same+"\n\n"+same, same),
		"a slide of one sentence":      deck("Cover", strings.Repeat("Agenda. ", 400), "Next steps", "End"),
		"slides without words":         deck("Cover", "____", "Plan", "\u200b", long, "•••", "End"),
		"thin spaces in a large slide": deck("Cover", strings.ReplaceAll(words("thin", 300), " ", "\u2009"), "Small\u2009slide", "End"),
		"large slides":                 deck("Cover", long, "", long, "End", long+" "+long, "End"),
	} {
		t.Run(name, func(t *testing.T) {
			for _, size := range []int{32, 200, 512} {
				chunks, err := NewChunker(size, size/8).ChunkSlides(t.Context(), "deck", text, nil)
				require.NoError(t, err)
				want := slideChunks(t, chunks)
				for i := range chunks {
					chunks[i].Metadata = nil
				}
				require.NoError(t, AttachSlidePages(t.Context(), chunks, text))
				require.Equal(t, want, slideChunks(t, chunks), "size %d", size)
			}
		})
	}
	// An older release cuts a presentation as any text. Its chunks get no slide numbers.
	text := deck(words("one", 300), words("two", 300))
	chunks := NewChunker(100, 12).Chunk("deck", strings.ReplaceAll(text, "\f", ""))
	other := append([]domain.Chunk{{Text: "from another text"}}, chunks...)
	require.NoError(t, AttachSlidePages(t.Context(), other, text))
	for _, chunk := range other {
		require.NotContains(t, chunk.Metadata, domain.LayoutPagesKey)
	}
	require.NoError(t, AttachSlidePages(t.Context(), nil, text))
	require.NoError(t, AttachSlidePages(t.Context(), chunks[:1], ""))
}
