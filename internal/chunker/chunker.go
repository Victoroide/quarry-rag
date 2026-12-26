// Package chunker splits raw documents into token-bounded chunks
// with semantic-boundary awareness. The chunker first normalizes the
// raw extract (NFC, width folding, hyphenation, decoration noise), then walks
// paragraphs and sentences building chunks that try to honor structure
// instead of slicing mid-word. Each chunk is tagged with a (kind,
// quality) classification that retrieval can use to de-prioritize
// header / contact noise without losing it.
package chunker

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/Victoroide/quarry-rag/internal/textutil"
)

// Chunker splits raw text into Chunks using semantic-aware boundaries.
type Chunker struct {
	chunkSize int
	overlap   int
	extracted bool
	message   bool
}

// NewChunker creates a Chunker with estimated token budgets. Sizes below two
// are treated as two, the minimum estimate for a non-dense character.
// Overlap is clamped between zero and half the effective size, rounded down.
func NewChunker(chunkSize, overlap int) *Chunker {
	chunkSize = max(2, chunkSize)
	return &Chunker{
		chunkSize: chunkSize,
		overlap:   min(max(0, overlap), chunkSize/2),
	}
}

// ForExtractedText returns a Chunker for text that was read from a Word, PowerPoint or PDF file. The
// extractor has numbered its lists and marked its tables. Tabs and tags in it are words
// and layout of the document, so they tell of no table, list, equation or hidden element.
func (c *Chunker) ForExtractedText() *Chunker {
	extracted := *c
	extracted.extracted = true
	return &extracted
}

type textUnit struct {
	text      string
	separator string
	estimate  tokenEstimate
	byteStart int
	byteEnd   int
}

// Chunk splits normalized text at paragraph, sentence, word and rune boundaries.
// Every chunk stays within the estimated token and byte limits, and overlapping
// windows always include previously unemitted text.
func (c *Chunker) Chunk(docID domain.DocumentID, text string) []domain.Chunk {
	chunks, _ := c.ChunkForEmbedding(context.Background(), docID, text, nil)
	return chunks
}

// ChunkForEmbedding validates chunk text against the embedding input profile.
// On failure it returns no chunks, even if earlier windows fit.
func (c *Chunker) ChunkForEmbedding(ctx context.Context, docID domain.DocumentID, text string, profile *embeddinginput.Profile) ([]domain.Chunk, error) {
	return c.chunkForEmbedding(ctx, docID, text, profile, false)
}

// ChunkForEmbeddingWithLineBoundaries also records retained source separators.
func (c *Chunker) ChunkForEmbeddingWithLineBoundaries(ctx context.Context, docID domain.DocumentID, text string, profile *embeddinginput.Profile) ([]domain.Chunk, error) {
	return c.chunkForEmbedding(ctx, docID, text, profile, true)
}

// ForMessage returns a Chunker for the text of an e-mail message. The extractor has read its
// page, and a tag that is still there is what the writer means, so all of the text stays. As in
// other texts, a table between tabs keeps its empty cells.
func (c *Chunker) ForMessage() *Chunker {
	message := *c
	message.message = true
	return &message
}

// readMarkup returns the text without its markup, which means something else in extracted text.
func readMarkup(text string, extracted bool) string {
	if !extracted {
		text = markEmptyColumns(text)
	}
	return stripMarkup(text, extracted)
}

// normalizeSource normalizes a text without markup.
func normalizeSource(ctx context.Context, text string, capture bool) (string, []domain.SourceLineBoundary, error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if capture {
		return textutil.NormalizeForIngestWithLineBoundaries(ctx, text)
	}
	return textutil.NormalizeForIngest(text), nil, nil
}

func (c *Chunker) chunkForEmbedding(ctx context.Context, docID domain.DocumentID, text string, profile *embeddinginput.Profile, capture bool) ([]domain.Chunk, error) {
	if c.message {
		text = markEmptyColumns(text)
	} else {
		text = readMarkup(text, c.extracted)
	}
	cleaned, marks, err := normalizeSource(ctx, text, capture)
	if err != nil {
		return nil, err
	}
	chunks, _, err := c.chunkNormalized(ctx, docID, cleaned, profile, "", marks)
	return chunks, err
}

type chunkSpan struct {
	start int
	end   int
}

func (c *Chunker) chunkNormalized(ctx context.Context, docID domain.DocumentID, cleaned string, profile *embeddinginput.Profile, baseVersion string, marks []domain.SourceLineBoundary) ([]domain.Chunk, []chunkSpan, error) {
	if profile != nil {
		return c.chunkProfiled(ctx, docID, cleaned, profile, baseVersion, marks)
	}
	units, err := c.textUnits(ctx, cleaned)
	if err != nil {
		return nil, nil, err
	}
	var unitMarks []unitBoundaries
	if marks != nil {
		unitMarks, err = indexUnitBoundaries(ctx, cleaned, units, marks)
		if err != nil {
			return nil, nil, err
		}
	}

	var chunks []domain.Chunk
	var spans []chunkSpan
	start, nextNew := 0, 0
	for nextNew < len(units) {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		end, size, estimate := c.window(units, start)
		if end <= nextNew {
			if start < nextNew {
				start = nextNew
				continue
			}
			return nil, nil, errEmbeddingChunkBoundary
		}
		var windowMarks []unitBoundaries
		if unitMarks != nil {
			windowMarks = unitMarks[start:end]
		}
		window, boundaries := joinUnits(units[start:end], size, windowMarks)
		chunk := makeChunk(docID, len(chunks), window, baseVersion)
		attachSourceLineBoundaries(&chunk, boundaries)
		chunks = append(chunks, chunk)
		spans = append(spans, chunkSpan{start: units[start].byteStart, end: units[end-1].byteEnd})
		nextNew = end
		if end == len(units) {
			break
		}
		start = c.overlapStart(units, start, end, size, estimate)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return chunks, spans, nil
}

func (c *Chunker) textUnits(ctx context.Context, cleaned string) ([]textUnit, error) {
	var units []textUnit
	paragraphOffset := 0
	for i, paragraph := range textutil.SplitParagraphs(cleaned) {
		paragraphStart := paragraphOffset + strings.Index(cleaned[paragraphOffset:], paragraph)
		offset := 0
		for j, sentence := range textutil.SplitSentences(paragraph) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			sentenceStart := offset + strings.Index(paragraph[offset:], sentence)
			separator := paragraph[offset:sentenceStart]
			if i > 0 && j == 0 {
				separator = "\n\n"
			}
			units = c.appendSentence(units, sentence, separator, paragraphStart+sentenceStart)
			offset = sentenceStart + len(sentence)
		}
		paragraphOffset = paragraphStart + len(paragraph)
	}
	return units, nil
}

func (c *Chunker) window(units []textUnit, start int) (end, size int, estimate tokenEstimate) {
	for end = start; end < len(units); end++ {
		unit := units[end]
		separator := ""
		if end > start {
			separator = unit.separator
		}
		nextEstimate := estimate.append(unit.estimate, separator != "")
		nextSize := size + len(separator) + len(unit.text)
		if nextEstimate.count() > c.chunkSize || nextSize > MaxChunkBytes {
			break
		}
		estimate, size = nextEstimate, nextSize
	}
	return end, size, estimate
}

func joinUnits(units []textUnit, size int, unitMarks []unitBoundaries) (string, []domain.SourceLineBoundary) {
	var b strings.Builder
	var marks []domain.SourceLineBoundary
	if unitMarks != nil {
		marks = []domain.SourceLineBoundary{}
	}
	b.Grow(size)
	for i, unit := range units {
		if i > 0 {
			if unitMarks != nil {
				if kind := unitMarks[i].folded; kind != 0 {
					marks = append(marks, domain.SourceLineBoundary{Offset: b.Len(), Kind: kind})
				}
				for _, mark := range unitMarks[i].gap {
					mark.Offset += b.Len() - units[i-1].byteEnd
					marks = append(marks, mark)
				}
			}
			b.WriteString(unit.separator)
		}
		if unitMarks != nil {
			for _, mark := range unitMarks[i].inside {
				mark.Offset += b.Len() - unit.byteStart
				marks = append(marks, mark)
			}
		}
		b.WriteString(unit.text)
	}
	return b.String(), marks
}

func (c *Chunker) overlapStart(units []textUnit, start, end, size int, estimate tokenEstimate) int {
	overlapStart := end
	suffixSize := 0
	var suffix tokenEstimate
	for i := end - 1; i > start; i-- {
		nextSuffix := units[i].estimate
		nextSize := len(units[i].text)
		if i < end-1 {
			nextSuffix = nextSuffix.append(suffix, units[i+1].separator != "")
			nextSize += len(units[i+1].separator) + suffixSize
		}
		// Discard at least half of this window in tokens and bytes,
		// while leaving room for the first new unit.
		withNew := nextSuffix.append(units[end].estimate, units[end].separator != "")
		if nextSuffix.count() > min(c.overlap, estimate.count()/2) || nextSize > size/2 ||
			withNew.count() > c.chunkSize ||
			nextSize+len(units[end].separator)+len(units[end].text) > MaxChunkBytes {
			break
		}
		suffix = nextSuffix
		suffixSize = nextSize
		overlapStart = i
	}
	return overlapStart
}

func (c *Chunker) appendSentence(units []textUnit, sentence, separator string, baseOffset int) []textUnit {
	estimate := measureTokens(sentence)
	if estimate.count() <= c.chunkSize && len(sentence) <= MaxChunkBytes {
		return append(units, textUnit{text: sentence, separator: separator, estimate: estimate, byteStart: baseOffset, byteEnd: baseOffset + len(sentence)})
	}
	wordOffset := 0
	for i, word := range strings.Fields(sentence) {
		if i > 0 {
			separator = " "
		}
		rel := strings.Index(sentence[wordOffset:], word)
		wordStart := wordOffset + rel
		wordOffset = wordStart + len(word)
		estimate = measureTokens(word)
		if estimate.count() <= c.chunkSize && len(word) <= MaxChunkBytes {
			units = append(units, textUnit{text: word, separator: separator, estimate: estimate, byteStart: baseOffset + wordStart, byteEnd: baseOffset + wordOffset})
			continue
		}
		units = c.appendWord(units, word, separator, baseOffset+wordStart)
	}
	return units
}

func (c *Chunker) appendWord(units []textUnit, word, separator string, baseOffset int) []textUnit {
	// Smaller fragments let successive windows share part of a long word.
	fragmentSize := c.chunkSize
	if c.overlap > 0 {
		fragmentSize = c.overlap
	}
	start := 0
	var estimate tokenEstimate
	for offset, r := range word {
		next := estimate
		next.addRune(r)
		if offset > start && (next.count() > fragmentSize || offset-start+len(string(r)) > MaxChunkBytes) {
			units = append(units, textUnit{text: word[start:offset], separator: separator, estimate: estimate, byteStart: baseOffset + start, byteEnd: baseOffset + offset})
			start, separator, estimate = offset, "", tokenEstimate{}
			estimate.addRune(r)
		} else {
			estimate = next
		}
	}
	return append(units, textUnit{text: word[start:], separator: separator, estimate: estimate, byteStart: baseOffset + start, byteEnd: baseOffset + len(word)})
}

func makeChunk(docID domain.DocumentID, index int, text, version string) domain.Chunk {
	kind, quality := Classify(text)
	return domain.Chunk{
		ID:         domain.ChunkID(chunkID(version+string(docID), index)),
		DocumentID: docID,
		Index:      index,
		Text:       text,
		TokenCount: EstimateTokens(text),
		Metadata: map[string]any{
			"kind":    string(kind),
			"quality": string(quality),
		},
	}
}

// Fingerprint computes a SHA-256 hex fingerprint for the given content.
func Fingerprint(content string) string {
	h := sha256.Sum256([]byte(content))
	return fmt.Sprintf("%x", h)
}

// ScopedFingerprint preserves default fingerprints and isolates named collections.
func ScopedFingerprint(collection, content string) string {
	if collection == "" {
		return Fingerprint(content)
	}
	return Fingerprint("quarry.collection.v1\x00" + collection + "\x00" + content)
}

func chunkID(docID string, index int) string {
	h := sha256.Sum256([]byte(docID + strconv.Itoa(index)))
	return fmt.Sprintf("%x", h[:16])
}
