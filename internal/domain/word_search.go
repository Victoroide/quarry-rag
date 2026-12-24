package domain

// WordSearchStatus tells how a search for words ended. Only WordSearchOK gives hits.
type WordSearchStatus string

// Outcomes of a search for words.
const (
	WordSearchOK         WordSearchStatus = "ok"
	WordSearchNoMatch    WordSearchStatus = "no_match"   // It took part and found no chunk.
	WordSearchIncomplete WordSearchStatus = "incomplete" // Some chunks have no words yet.
	WordSearchTooBroad   WordSearchStatus = "too_broad"  // It would score too many chunks.
	WordSearchUnspaced   WordSearchStatus = "unspaced"   // The question is in a script without spaces.
	WordSearchTimeout    WordSearchStatus = "timeout"
	WordSearchCanceled   WordSearchStatus = "canceled"
	WordSearchError      WordSearchStatus = "error"
)

// WordQuery asks for the chunks whose words fit a question best.
type WordQuery struct {
	Question  string
	Embedding []float32 // The hits get their similarity to it as score.
	Limit     int
	Filter    VectorFilter
	// Document is the one that the routing picked. It limits the hits, while the filter
	// alone decides which words are rare. A document that a request names belongs in
	// the filter instead.
	Document string
}
