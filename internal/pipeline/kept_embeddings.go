package pipeline

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
)

// maxKeptBytes bounds the memory of the embeddings that wait for the next attempt of their documents.
const maxKeptBytes = 64 << 20

const (
	// keptEmbeddingBytes is the size of a keptEmbedding without its numbers.
	keptEmbeddingBytes = sha256.Size + 24
	// keptDocumentBytes covers a keptDocument without its texts, and its place in the list.
	keptDocumentBytes = 256
	// numberBytes is the size of one number of an embedding.
	numberBytes = 4
)

// keptEmbedding is a finished embedding and the digest of all that it was made from.
type keptEmbedding struct {
	digest [sha256.Size]byte
	vector []float32
}

// keptDocument holds the finished embeddings of one incarnation of a document. It does not change once it is stored.
type keptDocument struct {
	id          domain.DocumentID
	incarnation string
	since       time.Time
	embeddings  []keptEmbedding
	bytes       int
	// finished is the highest number of different chunks that one attempt had, also of those without room here.
	finished int
}

// keptEmbeddings holds finished embeddings between the attempts of a document, in the memory of this process.
//
// It belongs to one EmbedStage, whose provider never changes. Model, dimensions and every other setting that
// shapes a vector are therefore the same for all entries, and only the document and the text tell them apart.
type keptEmbeddings struct {
	limit int

	mu    sync.Mutex
	bytes int
	// documents are in the order in which they were first kept.
	documents []*keptDocument
}

// newKeptDocument collects the finished embeddings of an attempt, up to limit bytes. It returns nil without any.
func newKeptDocument(ic *IngestContext, limit int) *keptDocument {
	d := &keptDocument{
		id: ic.DocumentID, incarnation: ic.Incarnation, since: time.Now(),
		bytes: keptDocumentBytes + len(ic.DocumentID) + len(ic.Incarnation),
	}
	seen := make(map[[sha256.Size]byte]bool)
	var found []keptEmbedding
	full := false
	for i := range ic.Chunks {
		vector := ic.Chunks[i].Embedding
		// A vector store refuses a vector of zeros, so only another request can help its document.
		if !slices.ContainsFunc(vector, func(value float32) bool { return value != 0 }) {
			continue
		}
		digest := vectorDigest(ic, i, ic.isMixed(i))
		if seen[digest] {
			continue
		}
		seen[digest] = true
		size := keptEmbeddingBytes + numberBytes*cap(vector)
		if full = full || d.bytes+size > limit; full {
			continue
		}
		found = append(found, keptEmbedding{digest, vector})
		d.bytes += size
	}
	if len(found) == 0 {
		return nil
	}
	// The list grew in steps. Its copy has no unused room.
	d.embeddings = make([]keptEmbedding, len(found))
	copy(d.embeddings, found)
	d.finished = max(len(seen), ic.finishedBefore)
	return d
}

// keep stores the finished embeddings of an attempt in place of those of the attempt before, which it used. The
// documents kept first make room. It returns how many embeddings the document has now, and notes in ic whether the
// attempt got further than the earlier ones.
func (k *keptEmbeddings) keep(ic *IngestContext) int {
	if ic.Incarnation == "" {
		return 0
	}
	d := newKeptDocument(ic, k.limit)
	k.mu.Lock()
	defer k.mu.Unlock()
	i := k.index(ic.Incarnation)
	ic.Further = d != nil && d.finished > ic.finishedBefore
	switch {
	case d == nil && i < 0:
		return 0
	case d == nil: // The attempt ended before its first embedding.
		return len(k.documents[i].embeddings)
	case i < 0:
		k.documents = append(k.documents, d)
	default:
		d.since = k.documents[i].since
		k.bytes -= k.documents[i].bytes
		k.documents[i] = d
	}
	k.bytes += d.bytes
	for k.bytes > k.limit {
		k.remove(0)
	}
	if k.index(ic.Incarnation) < 0 {
		return 0
	}
	return len(d.embeddings)
}

// use gives the chunks of ic their kept embeddings, marks them in done and returns their number.
func (k *keptEmbeddings) use(ic *IngestContext, done []bool) (used int) {
	k.mu.Lock()
	i := k.index(ic.Incarnation)
	if i < 0 {
		k.mu.Unlock()
		return 0
	}
	d := k.documents[i]
	k.mu.Unlock()
	ic.finishedBefore = d.finished
	vectors := make(map[[sha256.Size]byte][]float32, len(d.embeddings))
	for _, e := range d.embeddings {
		vectors[e.digest] = e.vector
	}
	for i := range ic.Chunks {
		vector, ok := vectors[vectorDigest(ic, i, false)]
		if ic.Chunks[i].SheetLine != nil {
			if finished, found := vectors[vectorDigest(ic, i, true)]; found {
				vector, ok, ic.mixed[i] = finished, true, true
			}
		}
		if ok {
			ic.Chunks[i].Embedding, done[i] = vector, true
			used++
		}
	}
	return used
}

// vectorDigest identifies what the vector of a chunk was made from: the text that is sent for it, so that another
// name of the document needs another request. A mixed vector also has the text that was sent for the line of its
// sheet, so that no attempt takes it for the vector of the text alone.
func vectorDigest(ic *IngestContext, i int, mixed bool) [sha256.Size]byte {
	input := domain.EmbeddingInput(ic.EmbeddedName, ic.Chunks[i].Text)
	if !mixed {
		return sha256.Sum256([]byte(input))
	}
	line := ic.Chunks[ic.Chunks[i].SheetLine.Chunk].Text
	return sha256.Sum256(fmt.Appendf(nil, "quarry.mixed.v1\x00%d\x00%s%s", len(line), line, input))
}

// isMixed reports whether the vector of a chunk holds the line of its sheet.
func (ic *IngestContext) isMixed(i int) bool { return i < len(ic.mixed) && ic.mixed[i] }

func (k *keptEmbeddings) forget(incarnation string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if i := k.index(incarnation); i >= 0 {
		k.remove(i)
	}
}

// keptSince removes the documents first kept before oldest and returns the others by their incarnation.
func (k *keptEmbeddings) keptSince(oldest time.Time) map[string]domain.DocumentID {
	k.mu.Lock()
	defer k.mu.Unlock()
	for len(k.documents) > 0 && k.documents[0].since.Before(oldest) {
		k.remove(0)
	}
	if len(k.documents) == 0 {
		return nil
	}
	kept := make(map[string]domain.DocumentID, len(k.documents))
	for _, d := range k.documents {
		kept[d.incarnation] = d.id
	}
	return kept
}

func (k *keptEmbeddings) index(incarnation string) int {
	return slices.IndexFunc(k.documents, func(d *keptDocument) bool { return d.incarnation == incarnation })
}

func (k *keptEmbeddings) remove(i int) {
	k.bytes -= k.documents[i].bytes
	k.documents = slices.Delete(k.documents, i, i+1)
}
