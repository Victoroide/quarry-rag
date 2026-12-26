package chunker

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"unicode"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
)

const (
	slideChunkVersion = "quarry.chunk.slides.v1\x00"
	// slideGroupTokens is the size up to which whole slides share a chunk. The text of
	// a slide is short, and a small chunk names the slide that holds the answer.
	slideGroupTokens = 200
)

// ChunkSlides cuts the stored text of a presentation between its slides and records the
// slides of each chunk as its pages. Only a slide that does not fit into one chunk is cut.
func (c *Chunker) ChunkSlides(ctx context.Context, docID domain.DocumentID, text string, profile *embeddinginput.Profile) ([]domain.Chunk, error) {
	return c.chunkSlides(ctx, docID, text, profile, false)
}

// ChunkSlidesWithLineBoundaries also records retained source separators.
func (c *Chunker) ChunkSlidesWithLineBoundaries(ctx context.Context, docID domain.DocumentID, text string, profile *embeddinginput.Profile) ([]domain.Chunk, error) {
	return c.chunkSlides(ctx, docID, text, profile, true)
}

func (c *Chunker) chunkSlides(ctx context.Context, docID domain.DocumentID, text string, profile *embeddinginput.Profile, capture bool) ([]domain.Chunk, error) {
	var chunks []domain.Chunk
	add := func(slides []domain.LayoutSection) error {
		cut, err := c.chunkSections(ctx, docID, slides, profile, slideChunkVersion+strconv.Itoa(len(chunks))+"\x00", capture)
		if err != nil {
			return err
		}
		if len(cut) > 1 && len(slides) > 1 {
			return errSlideGroup
		}
		if profile != nil && len(chunks)+len(cut) > maxProfileChunks {
			return errEmbeddingChunkCount
		}
		for i := range cut {
			cut[i].Index += len(chunks)
		}
		chunks = append(chunks, cut...)
		return nil
	}
	groups, err := c.slideGroups(ctx, domain.SlideSections(text))
	if err != nil {
		return nil, err
	}
	for _, group := range groups {
		err := add(group)
		if errors.Is(err, errSlideGroup) {
			// The limits of the embedding model are lower than the estimate.
			for i := range group {
				if err = add(group[i : i+1]); err != nil {
					break
				}
			}
		}
		if err != nil {
			return nil, err
		}
	}
	return chunks, nil
}

var errSlideGroup = errors.New("slides do not fit into one chunk")

// slideGroups joins consecutive slides up to the size of a group. A larger slide is a
// group of its own.
func (c *Chunker) slideGroups(ctx context.Context, slides []domain.LayoutSection) ([][]domain.LayoutSection, error) {
	limit := min(slideGroupTokens, c.chunkSize)
	var groups [][]domain.LayoutSection
	var size tokenEstimate
	for i, slide := range slides {
		cleaned, _, err := normalizeSource(ctx, readMarkup(slide.Text, true), false)
		if err != nil {
			return nil, err
		}
		estimate := measureTokens(cleaned)
		joined := size.append(estimate, true)
		if last := len(groups) - 1; last >= 0 && joined.count() <= limit {
			groups[last] = append(groups[last], slides[i])
			size = joined
			continue
		}
		groups = append(groups, slides[i:i+1:i+1])
		size = estimate
	}
	return groups, nil
}

// AttachSlidePages restores the slides of ordered chunks from the stored text of their
// presentation. It leaves out the numbers from the first chunk on that does not follow
// from that text, such as one that another cutting made.
func AttachSlidePages(ctx context.Context, chunks []domain.Chunk, text string) error {
	var slides []domain.LayoutSection
	for _, slide := range domain.SlideSections(text) {
		cleaned, _, err := normalizeSource(ctx, readMarkup(slide.Text, true), false)
		if err != nil {
			return err
		}
		if cleaned = foldSpaces(cleaned); cleaned != "" { // A slide with a line of dashes alone is in no chunk.
			slides = append(slides, domain.LayoutSection{Page: slide.Page, Text: cleaned})
		}
	}
	position := slidePosition{slides: slides}
	for i := range chunks {
		pages := position.next(foldSpaces(chunks[i].Text))
		if pages == nil {
			return nil
		}
		if chunks[i].Metadata == nil {
			chunks[i].Metadata = make(map[string]any)
		}
		chunks[i].Metadata[domain.LayoutPagesKey] = pages
	}
	return nil
}

// foldSpaces writes each run of spaces within a line as one space. The cutting does so in
// a sentence that does not fit into a chunk, also with thin and other special spaces.
func foldSpaces(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	space := false
	for _, r := range text {
		folded := r != '\n' && unicode.IsSpace(r)
		if folded && !space {
			b.WriteByte(' ')
		}
		if !folded {
			b.WriteRune(r)
		}
		space = folded
	}
	return b.String()
}

// slidePosition is the place in a presentation that the chunks have reached: the slides
// that are left, and in the first of them its last part. The text of a part can stand more
// than once in its slide, so the next one starts between two places.
type slidePosition struct {
	slides    []domain.LayoutSection
	part      string
	from, end int // The earliest start of the next part, and the earliest end of the last one.
	to        int // The latest start of the next part.
}

// next returns the slides of the next chunk, or nil if the text does not follow or can
// belong to two slides.
func (p *slidePosition) next(text string) []int {
	if len(p.slides) == 0 || text == "" {
		return nil
	}
	if pages := wholeSlides(text, p.slides); pages != nil {
		*p = slidePosition{slides: p.slides[len(pages):]}
		return pages
	}
	slide, later := p.slides[0], p.slides[1:]
	// Each part ends behind the one before it, and no words are left out between them.
	from := max(p.from, p.end+1-len(text))
	at := strings.Index(slide.Text[from:max(from, min(p.to+len(text), len(slide.Text)))], text)
	ended := p.part != "" && p.to == len(slide.Text) && strings.HasSuffix(slide.Text, p.part)
	switch {
	case at < 0 && ended:
		*p = slidePosition{slides: later}
		return p.next(text)
	case at < 0 || ended && len(later) > 0 && (strings.HasPrefix(later[0].Text, text) || wholeSlides(text, later) != nil):
		return nil
	}
	start := from + at
	p.part, p.from, p.end = text, start+1, start+len(text)
	if p.end == len(slide.Text) {
		*p = slidePosition{slides: later}
		return []int{slide.Page}
	}
	rest := slide.Text[min(p.to+len(text), len(slide.Text)):]
	p.to = len(slide.Text) - len(strings.TrimLeftFunc(rest, unicode.IsSpace))
	return []int{slide.Page}
}

// wholeSlides returns the pages of the first slides if text consists of exactly these.
func wholeSlides(text string, slides []domain.LayoutSection) []int {
	var pages []int
	for _, slide := range slides {
		rest, found := strings.CutPrefix(text, slide.Text)
		if !found {
			return nil
		}
		pages = append(pages, slide.Page)
		if rest == "" {
			return pages
		}
		if text, found = strings.CutPrefix(rest, "\n\n"); !found {
			return nil
		}
	}
	return nil
}
