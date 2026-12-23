package pipeline

import (
	"maps"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
	"golang.org/x/text/width"
)

// stopWords are common English words that should not be treated as named entities
// even when capitalised (e.g. at the start of a sentence or title).
var stopWords = map[string]bool{
	"a": true, "an": true, "the": true, "and": true, "or": true,
	"for": true, "in": true, "on": true, "at": true, "to": true,
	"of": true, "with": true, "by": true, "from": true, "is": true,
	"are": true, "was": true, "were": true, "be": true, "been": true,
	"document": true, "reference": true, "guide": true, "report": true,
	"title": true, "section": true, "summary": true, "overview": true,
	"what": true, "how": true, "which": true, "who": true, "find": true, "list": true,

	"describe": true, "tell": true, "compare": true, "best": true,
}

// evidenceStopWords adds Spanish title/question words and folded variants for evidence routing.
var evidenceStopWords = map[string]bool{
	"el": true, "la": true, "los": true, "las": true, "un": true, "una": true,
	"para": true, "por": true, "con": true, "en": true, "sobre": true, "sin": true,
	"documento": true, "documentos": true, "referencia": true, "guia": true,
	"informe": true, "informes": true, "reporte": true, "titulo": true,
	"seccion": true, "resumen": true, "que": true, "cual": true, "cuales": true,
	"como": true, "quien": true, "donde": true, "cuando": true, "buscar": true,
	"listar": true, "compara": true, "comparar": true, "mejor": true,
}

func isEvidenceStopWord(word string) bool {
	clean := strings.Trim(word, ":;,.-!?¡¿\"'«»“”‘’()[]{}（）「」『』、。！？；：")
	clean = strings.TrimSuffix(strings.TrimSuffix(clean, "'s"), "’s")
	if isStopWord(clean) {
		return true
	}
	folded := foldLatinMarks(strings.ToLower(width.Fold.String(norm.NFC.String(clean))))
	return stopWords[folded] || evidenceStopWords[folded]
}

// isStopWord returns true if the lowercased word is a generic stop word.
func isStopWord(word string) bool {
	// Strip trailing punctuation before checking.
	clean := strings.TrimRight(strings.ToLower(word), ":;,.-!?")
	return stopWords[clean]
}

// isCapitalised returns true if the first rune of word is an uppercase letter.
func isCapitalised(word string) bool {
	if word == "" {
		return false
	}
	r, _ := utf8.DecodeRuneInString(word)
	return unicode.IsLetter(r) && unicode.IsUpper(r)
}

// matchDocumentName finds the document that the query names, for the default
// policy and explicit local mode. A name wins over every score there, so names
// come only from the first line of a document and not from its text. Without a
// match on several words of a name, one capitalised query word names a document
// when no other candidate has that word in its name.
func matchDocumentName(query string, previews map[string]string, order []string) EntityMatch {
	titles := documentTitles(previews, order)
	names := newNameQuery(query)
	match := matchNamesInQuery(names, titles, order)
	if match.OtherName {
		return EntityMatch{Ambiguous: true}
	}
	if match.DocumentID != "" || match.Ambiguous || match.Negated {
		return match
	}
	for _, hit := range matchNameWords(names, capitalisedNameWords(query, titles), titles, order) {
		if hit.excluded {
			return EntityMatch{Negated: true}
		}
		if match.DocumentID == "" {
			match = EntityMatch{Entity: hit.entity, DocumentID: hit.docID, MatchedDocs: 1}
		} else if match.DocumentID != hit.docID {
			match.Ambiguous = true
		}
	}
	if match.Ambiguous {
		return EntityMatch{Ambiguous: true}
	}
	return match
}

// documentTitles returns the first line of each preview.
func documentTitles(previews map[string]string, order []string) map[string]string {
	titles := make(map[string]string, len(order))
	for _, id := range order {
		title := strings.TrimSpace(previews[id])
		if end := strings.IndexAny(title, "\r\n"); end >= 0 {
			title = title[:end]
		}
		titles[id] = title
	}
	return titles
}

// matchNameWords finds the given words of the query in the names of documents.
func matchNameWords(names *nameQuery, words map[string]bool, titles map[string]string, order []string) []docEntityCandidate {
	if len(words) == 0 {
		return nil
	}
	var hits []docEntityCandidate
	for _, id := range order {
		known := make(map[int]int) // the hit of this document at a query position
		for _, phrase := range extractNamedEntityPhrases(titles[id]) {
			title := entityWords(phrase)
			for t, word := range title {
				if !words[word] {
					continue
				}
				for q, token := range names.tokens {
					if token.norm != word {
						continue
					}
					i, repeated := known[q]
					if repeated && !hits[i].otherName || conflictingTitleNumber(names.tokens, title, q, t, 1) {
						continue
					}
					otherName := names.otherExcludedName(title, q, t)
					if repeated {
						hits[i].otherName = otherName
						continue
					}
					known[q] = len(hits)
					hits = append(hits, docEntityCandidate{
						docID: id, entity: phrase, matchClass: 1, spanStart: q, spanEnd: q + 1, tokenCount: 1,
						otherName: otherName, excluded: names.excludes(q, q+1),
					})
				}
			}
		}
	}
	return hits
}

func entityWords(text string) []string {
	var words []string
	for _, token := range tokenizeForEvidenceEntity(text) {
		words = append(words, token.norm)
	}
	return words
}

// localNames is what the query says about the names of the documents.
type localNames struct {
	excluded map[string]bool
	// asked is the only document that the query names without excluding it.
	asked EntityMatch
}

// matchLocalNames tells which documents the query excludes by name. It uses the
// rules of matchDocumentName, but relates each exclusion to its document: words
// that belong to a longer name in the query count only for that name, and a
// number or a negator inside a title is a part of the name.
func matchLocalNames(query string, previews map[string]string, order []string) localNames {
	titles := documentTitles(previews, order)
	names := newNameQuery(query)
	capitalised := capitalisedNameWords(query, titles)
	// reach is the furthest end of the names that start at a position.
	reach := make([]int, len(names.tokens)+1)
	var hits []docEntityCandidate
	for _, id := range order {
		var found []docEntityCandidate
		for _, phrase := range extractNamedEntityPhrases(titles[id]) {
			parts, _ := matchPhraseInQuery(id, phrase, names)
			found = append(found, parts...)
		}
		title := entityWords(titles[id])
		found = append(found, names.wholeTitle(id, title)...)
		found = append(found, names.numberedWords(id, title)...)
		found = append(found, matchNameWords(names, capitalised, titles, []string{id})...)
		hits = append(hits, names.longestNames(found, title, reach)...)
	}
	reachBefore := make([]int, len(reach))
	for i := 1; i < len(reach); i++ {
		reachBefore[i] = max(reachBefore[i-1], reach[i-1])
	}
	best := make(map[string]docEntityCandidate)
	for _, hit := range hits {
		if reach[hit.spanStart] > hit.spanEnd || reachBefore[hit.spanStart] >= hit.spanEnd {
			continue
		}
		known, ok := best[hit.docID]
		if !ok || hit.tokenCount > known.tokenCount || hit.tokenCount == known.tokenCount && hit.excluded && !known.excluded {
			best[hit.docID] = hit
		}
	}

	result := localNames{excluded: make(map[string]bool)}
	var asked []docEntityCandidate
	for _, id := range order {
		hit, ok := best[id]
		switch {
		case !ok:
		case hit.excluded:
			result.excluded[id] = true
		case len(asked) == 0 || (hit.tokenCount > 1) == (asked[0].tokenCount > 1):
			asked = append(asked, hit)
		case hit.tokenCount > 1:
			asked = []docEntityCandidate{hit}
		}
	}
	if len(asked) == 1 {
		result.asked = EntityMatch{Entity: asked[0].entity, DocumentID: asked[0].docID, MatchedDocs: 1, VariantMatch: asked[0].variant}
	}
	return result
}

// capitalisedNameWords returns the normalized query words whose capital letter
// marks a name. The first word of a sentence and a query without lower-case
// letters are capitalised for other reasons, and so are the nouns of a German
// question.
func capitalisedNameWords(query string, titles map[string]string) map[string]bool {
	if !strings.ContainsFunc(query, unicode.IsLower) {
		return nil
	}
	words := make(map[string]bool)
	language := questionLanguage{titles: titles}
	for line := range strings.Lines(query) {
		startsSentence := true
		beforeQuote, inQuote := language.functionWords, false
		previous := ""
		for _, field := range strings.Fields(line) {
			startsSentence = startsSentence || strings.HasPrefix(field, "¿") || strings.HasPrefix(field, "¡")
			if first, _ := utf8.DecodeRuneInString(field); !inQuote && strings.ContainsRune("\"'“„«‘‚", first) {
				beforeQuote, inQuote = language.functionWords, true
			}
			word := cleanEntityWord(trimSurroundingPunct(field))
			if word != "" {
				normalized := ""
				if tokens := tokenizeForEvidenceEntity(word); len(tokens) == 1 {
					normalized = tokens[0].norm
				}
				switch {
				case normalized == "":
				case !isCapitalised(word) || startsSentence && strings.ContainsFunc(word, unicode.IsLower):
					language.add(previous, normalized)
				case !startsSentence && utf8.RuneCountInString(word) > 2 && !nameConnectors[normalized]:
					words[normalized] = true
				}
				previous = normalized
				startsSentence = strings.ContainsAny(field[strings.LastIndex(field, word)+len(word):], ".?!:。！？：")
			}
			// A quotation can be in another language than the question.
			if last, _ := utf8.DecodeLastRuneInString(strings.TrimRight(field, ".,;:!?")); inQuote && strings.ContainsRune("\"'”“»’‘", last) {
				language.functionWords, inQuote = beforeQuote, false
			}
		}
	}
	if language.german > language.other {
		return nil
	}
	return words
}

// germanFunctionWords tell a German question from the other languages. The words
// of sharedFunctionWords are also English, Spanish or Portuguese and tell nothing.
var germanFunctionWords = foldedWords(
	"der", "die", "den", "dem", "das", "ein", "eine", "einem", "einen", "einer", "eines",
	"kein", "keine", "keinen", "keinem", "keiner", "dieser", "diese", "dieses", "diesen", "diesem",
	"ist", "sind", "wird", "werden", "wurde", "wurden", "habe", "haben", "habt", "gibt",
	"kann", "können", "darf", "dürfen", "muss", "müssen", "soll", "sollen", "sollte",
	"und", "oder", "aber", "nicht", "auch", "wenn", "dass", "weil",
	"für", "mit", "auf", "bei", "beim", "zu", "zum", "zur", "vom", "im", "ins", "nach", "aus", "über",
	"unter", "durch", "gegen", "ohne", "seit", "zwischen",
	"wie", "wann", "wer", "wem", "wen", "wo", "woher", "wohin", "warum", "wieso", "weshalb", "wieviel",
	"welche", "welcher", "welches", "welchen", "welchem",
	"ich", "wir", "ihr", "sie", "mir", "mich", "euch", "mein", "meine", "meinen", "unser", "unsere")

var sharedFunctionWords = foldedWords("in", "an", "am", "was", "es")

// otherFunctionWords outweigh the German words that are also Portuguese ("das"),
// Danish, Norwegian and Swedish ("den", "der") or Dutch ("die", "wie").
var otherFunctionWords = foldedWords(
	"o", "os", "em", "na", "nas", "nos", "dos", "ao", "aos", "com", "uma",
	"det", "og", "och", "som", "til", "på", "av", "af", "med", "har", "ved", "vid", "i",
	"hva", "hvad", "hvem", "hvor", "vad", "vem", "hur",
	"het", "een", "met", "voor", "naar", "op", "wat", "hoe")

type functionWords struct{ german, other int }

// questionLanguage counts the function words of a question.
type questionLanguage struct {
	functionWords
	titles     map[string]string
	titleWords map[string]bool // German function words of the titles after their previous word
}

func (l *questionLanguage) add(previous, word string) {
	switch {
	case sharedFunctionWords[word]:
	case germanFunctionWords[word]:
		// "Garantie für" in a title is a name in every language.
		if !l.inTitle(previous, word) {
			l.german++
		}
	case isFunctionWord(word) || otherFunctionWords[word]:
		l.other++
	}
}

func (l *questionLanguage) inTitle(previous, word string) bool {
	if l.titleWords == nil {
		l.titleWords = make(map[string]bool)
		for _, title := range l.titles {
			tokens := tokenizeForEvidenceEntity(title)
			for i := 1; i < len(tokens); i++ {
				if germanFunctionWords[tokens[i].norm] {
					l.titleWords[tokens[i-1].norm+" "+tokens[i].norm] = true
				}
			}
		}
	}
	return l.titleWords[previous+" "+word]
}

// EntityMatch summarizes evidence-mode entity matching across visible candidate previews.
type EntityMatch struct {
	Entity          string
	DocumentID      string
	Ambiguous       bool
	Negated         bool
	MatchedDocs     int
	NegativeChecked bool
	VariantMatch    bool
	// OtherName tells that the query has another word where the name continues
	// to the left, as in "Osprey Station Manual" for "Heron Station Manual".
	OtherName bool
}

type entityQueryToken struct {
	norm     string
	clauseID int
	dash     bool // a dash between spaces comes before the token
}

type docEntityCandidate struct {
	docID      string
	entity     string
	matchClass int // 3 = exact full phrase, 2 = variant or 2+ contiguous sub-phrase
	spanStart  int
	spanEnd    int
	tokenCount int
	runeLen    int
	variant    bool
	otherName  bool
	excluded   bool // the query excludes the name
}

var nameConnectors = map[string]bool{
	"de": true, "del": true, "la": true, "von": true, "van": true, "der": true,
}

// MatchNamedEntityEvidence evaluates named-entity matches over visible candidate previews,
// handling Unicode spelling variants, mixed scripts, named homonyms and entity exclusion.
func MatchNamedEntityEvidence(query string, previews map[string]string, order []string) EntityMatch {
	return matchNamesInQuery(newNameQuery(query), previews, order)
}

func matchNamesInQuery(query *nameQuery, previews map[string]string, order []string) EntityMatch {
	if len(query.tokens) == 0 || len(order) == 0 || len(previews) == 0 {
		return EntityMatch{}
	}

	allPreviewsChecked := true
	var matched []docEntityCandidate
	seenDocs := make(map[string]struct{}, len(order))
	for _, id := range order {
		if _, dup := seenDocs[id]; dup {
			continue
		}
		seenDocs[id] = struct{}{}
		preview := previews[id]
		if strings.TrimSpace(preview) == "" {
			allPreviewsChecked = false
			continue
		}
		phrases := extractNamedEntityPhrases(preview)
		if len(phrases) == 0 {
			continue
		}
		for _, phrase := range phrases {
			hits, excluded := matchPhraseInQuery(id, phrase, query)
			if excluded {
				return EntityMatch{Negated: true}
			}
			matched = append(matched, hits...)
		}
	}

	if len(matched) == 0 {
		return EntityMatch{NegativeChecked: allPreviewsChecked}
	}

	// Longer or more exact matches can suppress another name only at
	// the same query location. Retain same-span ties and independent mentions.
	sort.SliceStable(matched, func(i, j int) bool {
		a, b := matched[i], matched[j]
		if a.spanStart != b.spanStart {
			return a.spanStart < b.spanStart
		}
		if a.spanEnd != b.spanEnd {
			return a.spanEnd > b.spanEnd
		}
		return a.matchClass > b.matchClass
	})
	var furthest [4]docEntityCandidate
	byDoc := make(map[string]docEntityCandidate)
	otherName := false
	for _, hit := range matched {
		subsumed := false
		for class := hit.matchClass; class < len(furthest); class++ {
			other := furthest[class]
			if other.spanEnd > hit.spanEnd || other.spanEnd == hit.spanEnd &&
				(other.spanStart < hit.spanStart || class > hit.matchClass) {
				subsumed = true
				break
			}
		}
		if subsumed {
			continue
		}
		if hit.spanEnd > furthest[hit.matchClass].spanEnd {
			furthest[hit.matchClass] = hit
		}
		otherName = otherName || hit.otherName
		if best, exists := byDoc[hit.docID]; !exists || betterEntityCandidate(hit, best) {
			byDoc[hit.docID] = hit
		}
	}
	if len(byDoc) > 1 {
		return EntityMatch{Ambiguous: true, MatchedDocs: len(byDoc)}
	}
	for _, hit := range byDoc {
		return EntityMatch{Entity: hit.entity, DocumentID: hit.docID, MatchedDocs: 1, VariantMatch: hit.variant, OtherName: otherName}
	}
	return EntityMatch{NegativeChecked: allPreviewsChecked}
}

func betterEntityCandidate(a, b docEntityCandidate) bool {
	if a.matchClass != b.matchClass {
		return a.matchClass > b.matchClass
	}
	if a.tokenCount != b.tokenCount {
		return a.tokenCount > b.tokenCount
	}
	return a.runeLen > b.runeLen
}

// matchPhraseInQuery finds a name and its parts in the query. The second value
// tells whether the query excludes one of them.
func matchPhraseInQuery(docID, phrase string, query *nameQuery) ([]docEntityCandidate, bool) {
	qTokens := query.tokens
	pTokens := entityWords(phrase)
	if len(pTokens) < 2 {
		return nil, false
	}

	var hits []docEntityCandidate
	trySpan := func(start, length, class int, variant, otherName bool, label string) {
		end := start + length
		clause := qTokens[start].clauseID
		for k := start + 1; k < end; k++ {
			if qTokens[k].clauseID != clause {
				return
			}
		}
		cand := docEntityCandidate{
			docID:      docID,
			entity:     label,
			matchClass: class,
			spanStart:  start,
			spanEnd:    end,
			tokenCount: length,
			runeLen:    utf8.RuneCountInString(label),
			variant:    variant,
			otherName:  otherName,
			excluded:   query.excludes(start, end),
		}
		hits = append(hits, cand)
	}

	// Full phrase match (exact or 1-variant on 2+ token phrases with at least 1 exact token).
	for start := 0; start+len(pTokens) <= len(qTokens); start++ {
		exactCount, variantCount := 0, 0
		allMatched := true
		for i, pt := range pTokens {
			matched, isVar := tokensMatchOrVariant(qTokens[start+i].norm, pt)
			if !matched {
				allMatched = false
				break
			}
			if isVar {
				variantCount++
				if variantCount > 1 {
					break
				}
			} else {
				exactCount++
			}
		}
		if allMatched && exactCount >= 1 && variantCount <= 1 {
			class := 3
			if variantCount > 0 {
				class = 2
			}
			trySpan(start, len(pTokens), class, variantCount > 0, false, phrase)
		}
	}

	// Contiguous 2+ proper-token sub-phrase match for multi-word titles like "Cedar Archive North".
	// Each run of equal words adds one hit, because its longest sub-phrase
	// covers the shorter ones. Every sub-phrase still counts for exclusions.
	if len(pTokens) >= 3 {
		for offset := 1 - len(pTokens); offset < len(qTokens); offset++ {
			for t := max(0, -offset); t < len(pTokens) && t+offset < len(qTokens); {
				if qTokens[t+offset].norm != pTokens[t] {
					t++
					continue
				}
				from := t
				t++
				for t < len(pTokens) && t+offset < len(qTokens) && qTokens[t+offset].norm == pTokens[t] &&
					qTokens[t+offset].clauseID == qTokens[from+offset].clauseID {
					t++
				}
				if t-from < 2 || conflictingTitleNumber(qTokens, pTokens, from+offset, from, t-from) {
					continue
				}
				if query.excludesWithin(from+offset, t+offset) {
					hits = append(hits, docEntityCandidate{
						docID: docID, entity: phrase, matchClass: 2, spanStart: from + offset, spanEnd: t + offset, tokenCount: t - from,
						otherName: query.otherExcludedName(pTokens, from+offset, from), excluded: true,
					})
					continue
				}
				for from < t && isNumericComponent(pTokens[from]) {
					from++
				}
				if t-from < len(pTokens) && query.properWords(from+offset, t+offset) >= 2 {
					otherName := otherNameBefore(qTokens, pTokens, from+offset, from)
					trySpan(from+offset, t-from, 2, false, otherName, strings.Join(pTokens[from:t], " "))
				}
			}
		}
	}

	return hits, slices.ContainsFunc(hits, func(hit docEntityCandidate) bool { return hit.excluded })
}

// conflictingTitleNumber checks both ends of an exact sub-phrase. A shorter
// match cannot bypass an explicit number in the surrounding title words.
func conflictingTitleNumber(query []entityQueryToken, title []string, qStart, tStart, length int) bool {
	clause := query[qStart].clauseID
	scan := func(q, t, step int) bool {
		for q >= 0 && q < len(query) && t >= 0 && t < len(title) && query[q].clauseID == clause {
			if query[q].norm != title[t] {
				return isNumericComponent(query[q].norm) && isNumericComponent(title[t])
			}
			q += step
			t += step
		}
		return false
	}
	return scan(qStart-1, tStart-1, -1) || scan(qStart+length, tStart+length, 1)
}

// determiners point at a name without being a part of it. The lists for
// exclusions do not have them.
var determiners = map[string]bool{
	"my": true, "your": true, "his": true, "her": true, "its": true, "our": true, "their": true,
	"this": true, "these": true, "those": true, "mi": true, "mis": true, "tu": true, "tus": true,
	"su": true, "sus": true, "nuestro": true, "nuestra": true, "nuestros": true, "nuestras": true,
	"este": true, "estos": true, "estas": true, "ese": true, "esa": true, "esos": true, "esas": true,
	"segun": true,
}

// otherNameBefore reports whether the query has another content word directly
// before a part of a title, where the title has a different word.
func otherNameBefore(query []entityQueryToken, title []string, qStart, tStart int) bool {
	q, t := qStart-1, tStart-1
	if q > 0 && query[q].norm == "s" {
		q-- // possessive
	}
	for t >= 0 && nameConnectors[title[t]] {
		t--
	}
	if q < 0 || t < 0 || query[q].clauseID != query[qStart].clauseID {
		return false
	}
	word := query[q].norm
	if isFunctionWord(word) {
		return false
	}
	same, _ := tokensMatchOrVariant(word, title[t])
	return !same
}

// isFunctionWord reports the English and Spanish words that belong to no name.
func isFunctionWord(word string) bool {
	return stopWords[word] || evidenceStopWords[word] || determiners[word] || nameConnectors[word] ||
		transparentTokens[word] || objectLinkers[word] || objectBoundaries[word]
}

// exclusionScope describes how far an exclusion marker reaches toward the
// name that follows it.
type exclusionScope int

const (
	// scopeObject markers govern their object phrase, including noun
	// modifiers attached with of, for, from or about.
	scopeObject exclusionScope = iota + 1
	// scopeComplement markers govern a complement that ends at the first
	// preposition: an entry without a badge permitted at Cedar Archive
	// excludes the badge.
	scopeComplement
	// scopeParticiple markers name the excluded item before them. A name that
	// follows the participle is governed only when nothing separates them, so
	// the source in "excluded from Cedar Archive" stays included.
	scopeParticiple
)

var exclusionMarkers = map[string]exclusionScope{
	"neither": scopeObject, "nor": scopeObject, "ni": scopeObject, "tampoco": scopeObject,
	"ninguno": scopeObject, "ninguna": scopeObject, "besides": scopeObject,
	"except": scopeObject, "excepting": scopeObject, "excepto": scopeObject, "salvo": scopeObject,
	"excluding": scopeObject, "exclude": scopeObject, "excludes": scopeObject,
	"excluyendo": scopeObject, "excluir": scopeObject, "excluye": scopeObject,
	"omit": scopeObject, "omitting": scopeObject, "ignore": scopeObject, "ignoring": scopeObject,
	"skip": scopeObject, "skipping": scopeObject,
	"without": scopeComplement, "sin": scopeComplement,
	"excluded": scopeParticiple,
}

// exclusionPhrases are two-word markers keyed by their normalized tokens.
var exclusionPhrases = map[string]bool{
	"other than": true, "apart from": true, "instead of": true, "rather than": true,
	"fuera de": true, "en lugar": true,
}

// objectLinkers attach a noun modifier, such as a source or a location, to the
// noun before them. An exclusion reaches through them; a complement ends at them.
var objectLinkers = map[string]bool{
	"of": true, "for": true, "from": true, "about": true, "in": true, "at": true, "on": true, "within": true,
	"de": true, "del": true, "para": true, "sobre": true, "en": true,
}

// objectBoundaries begin a new constituent: prepositions that attach to a verb,
// auxiliaries, copulas and subordinators. An exclusion does not reach past them.
var objectBoundaries = map[string]bool{
	"to": true, "into": true, "onto": true, "with": true,
	"by": true, "as": true, "per": true, "via": true, "under": true,
	"over": true, "during": true, "after": true, "before": true, "between": true,
	"among": true, "through": true, "across": true, "against": true, "toward": true,
	"towards": true, "is": true, "are": true, "was": true, "were": true, "am": true,
	"be": true, "been": true, "being": true, "do": true, "does": true, "did": true,
	"can": true, "could": true, "will": true, "would": true, "shall": true,
	"should": true, "may": true, "might": true, "must": true, "has": true,
	"have": true, "had": true, "that": true, "which": true, "who": true, "whom": true,
	"whose": true, "where": true, "when": true, "while": true, "if": true,
	"because": true, "since": true, "whether": true, "then": true,
	"con": true, "por": true, "al": true, "ante": true, "bajo": true,
	"entre": true, "hacia": true, "hasta": true, "desde": true, "durante": true,
	"tras": true, "es": true, "son": true, "era": true, "eran": true, "fue": true,
	"fueron": true, "ser": true, "esta": true, "estan": true, "puede": true,
	"pueden": true, "debe": true, "deben": true, "tiene": true, "tienen": true,
	"hay": true, "que": true, "quien": true, "donde": true, "cuando": true,
	"si": true, "porque": true, "como": true, "pues": true,
}

// transparentTokens are determiners and inclusion words that do not separate an
// exclusion marker from the name it governs.
var transparentTokens = map[string]bool{
	"a": true, "an": true, "the": true, "any": true, "all": true, "every": true,
	"each": true, "some": true, "including": true, "include": true, "includes": true,
	"el": true, "la": true, "los": true, "las": true, "un": true, "una": true,
	"unos": true, "unas": true, "todo": true, "toda": true, "todos": true,
	"todas": true, "cualquier": true, "incluyendo": true, "incluir": true, "incluye": true,
}

var exclusionParticiples = map[string]bool{
	"excluded": true, "omitted": true, "excluido": true, "excluida": true,
	"omitido": true, "omitida": true,
}

var inclusionParticiples = map[string]bool{
	"included": true, "incluido": true, "incluida": true,
}

type inclusionForm int

const (
	inclusionFinite inclusionForm = iota + 1
	inclusionParticiple
)

// inclusionVerbs introduce a named object that the request wants kept. A
// negator in the same predicate makes the request an exclusion. A base or
// finite form also starts a new constituent, so an earlier exclusion marker
// does not reach a name that a later inclusion verb governs, unless the verb
// is the marker's own object, as in "sin incluir". The gerund forms attach to
// the marker before them.
var inclusionVerbs = map[string]inclusionForm{
	"include": inclusionFinite, "includes": inclusionFinite,
	"incluir": inclusionFinite, "incluye": inclusionFinite, "incluya": inclusionFinite,
	"incluyas": inclusionFinite, "incluyan": inclusionFinite,
	"including": inclusionParticiple, "incluyendo": inclusionParticiple,
}

// objectStarts are the words that can begin the object of a negator, for English
// and for Spanish. The language matters for "no": "no the" is not an exclusion,
// and "no files in Cedar Archive" asks about the archive.
var objectStarts = map[string]map[string]bool{
	"not": {
		"the": true, "my": true, "your": true, "his": true, "her": true, "its": true, "our": true,
		"their": true, "this": true, "that": true, "these": true, "those": true,
		"of": true, "for": true, "from": true, "about": true, "in": true, "at": true, "on": true, "within": true,
	},
	"no": {
		"el": true, "la": true, "los": true, "las": true, "lo": true, "mi": true, "mis": true, "tu": true,
		"tus": true, "su": true, "sus": true, "nuestro": true, "nuestra": true, "nuestros": true,
		"nuestras": true, "este": true, "ese": true, "esa": true, "esos": true, "esas": true, "segun": true,
		"de": true, "del": true, "para": true, "sobre": true, "en": true,
	},
}

// documentWords stand for a document or its content between an exclusion and
// the name, as in "not the one from" or "no la version de".
var documentWords = foldedWords("one", "anything", "everything", "nada",
	"manual", "document", "file", "policy", "policies", "plan", "guide", "report", "handbook",
	"version", "edition", "section", "chapter", "page", "text", "content", "data", "information",
	"documento", "archivo", "política", "guía", "informe", "reglamento", "edición", "sección",
	"capítulo", "página", "texto", "contenido", "dato", "información")

func foldedWords(words ...string) map[string]bool {
	set := make(map[string]bool, len(words))
	for _, word := range words {
		set[foldLatinMarks(word)] = true
	}
	return set
}

// isDocumentWord also accepts the regular plurals of both languages.
func isDocumentWord(word string) bool {
	return documentWords[word] || documentWords[strings.TrimSuffix(word, "s")] ||
		documentWords[strings.TrimSuffix(word, "es")]
}

var coordinators = map[string]bool{"but": true, "and": true, "pero": true, "y": true, "e": true}

// wholeWords come before "but" or "menos" when these mean "except".
var wholeWords = map[string]bool{
	"all": true, "everything": true, "everyone": true, "everybody": true,
	"todo": true, "toda": true, "todos": true, "todas": true,
}

// clauseWords make a clause a question or a subordinate clause, where a negated
// verb describes something and requests nothing.
var clauseWords = map[string]bool{
	"what": true, "which": true, "who": true, "whom": true, "whose": true, "when": true, "where": true,
	"why": true, "how": true, "that": true, "if": true, "whether": true, "while": true, "since": true,
	"que": true, "quien": true, "quienes": true, "cual": true, "cuales": true, "cuando": true,
	"donde": true, "como": true, "si": true,
}

// exceptionMarkers are the exclusion markers and phrases that keep the name after
// a word such as "nothing". The value tells whether the marker is English.
var exceptionMarkers = map[string]bool{
	"except": true, "excepting": true, "besides": true, "other than": true, "apart from": true,
	"excepto": false, "salvo": false, "fuera de": false,
}

// emptyWords leave nothing before an exception, as in "nothing except".
var emptyWords = map[string]bool{
	"nothing": true, "none": true, "nobody": true,
	"nada": true, "nadie": true, "ninguno": true, "ninguna": true,
}

// predicateLeads come directly before a negator that belongs to a verb or to
// "or not", so it does not exclude what follows.
var predicateLeads = map[string]bool{
	"do": true, "does": true, "did": true, "i": true, "you": true, "he": true, "she": true, "it": true,
	"we": true, "they": true, "this": true, "or": true, "o": true,
}

func isNegator(token string) bool {
	return token == "not" || token == "no" || token == "never"
}

func isAuxiliary(word string) bool {
	return passiveAuxiliaries[word] || perfectAuxiliaries[word] || modalAuxiliaries[word]
}

// leadsPredicate reports whether the word can begin a question or stand before
// a negated verb.
func leadsPredicate(word string) bool {
	return isAuxiliary(word) || word == "do" || word == "does" || word == "did"
}

func isPredicateModifier(word string) bool {
	return word == "also" || word == "already" || word == "ever" || strings.HasSuffix(word, "ly")
}

// startsNotOnly recognizes the affirmative opening of "not only ... but ...".
func startsNotOnly(tokens []entityQueryToken, i int) bool {
	return i+1 < len(tokens) && tokens[i].norm == "not" &&
		tokens[i+1].clauseID == tokens[i].clauseID && tokens[i+1].norm == "only"
}

// followsExclusionMarker reports whether the token at i directly follows an
// exclusion marker of the same clause.
func followsExclusionMarker(tokens []entityQueryToken, i int) bool {
	if i == 0 || tokens[i-1].clauseID != tokens[i].clauseID {
		return false
	}
	if exclusionMarkers[tokens[i-1].norm] != 0 {
		return true
	}
	return i > 1 && tokens[i-2].clauseID == tokens[i].clauseID && exclusionPhrases[tokens[i-2].norm+" "+tokens[i-1].norm]
}

func exclusionIsNegated(tokens []entityQueryToken, start int) bool {
	for i := start - 1; i >= 0 && tokens[i].clauseID == tokens[start].clauseID; i-- {
		word := tokens[i].norm
		if isNegator(word) {
			return !startsNotOnly(tokens, i)
		}
		if !isPredicateModifier(word) {
			break
		}
	}
	return false
}

var perfectAuxiliaries = map[string]bool{
	"has": true, "have": true, "had": true, "ha": true, "han": true, "habia": true, "habian": true,
}

var modalAuxiliaries = map[string]bool{
	"can": true, "could": true, "will": true, "would": true, "shall": true,
	"should": true, "may": true, "might": true, "must": true,
}

var passiveAuxiliaries = map[string]bool{
	"am": true, "is": true, "are": true, "was": true, "were": true,
	"es": true, "son": true, "era": true, "eran": true, "fue": true, "fueron": true,
	"esta": true, "estan": true, "estaba": true, "estaban": true,
}

// nameQuery holds the words of one query. The exclusion rules depend only on
// the position of a name, so their results are prepared at the first match and
// reused for every name and document.
type nameQuery struct {
	tokens   []entityQueryToken
	prepared bool

	// excludedBefore tells whether the words before a position exclude a name
	// that starts there. The second value ignores a negator directly before it.
	excludedBefore [][2]bool
	// leftOut tells what must follow a name at a position so that the request
	// before it leaves the name out.
	leftOut []nameTail
	// dismissals are the requests that leave out a document named before them.
	dismissals []int
	// requestVerb tells which words are verbs of a request about a source.
	requestVerb []bool
	// afterModifiers is the position after the modifiers that start at a
	// position, and negatedAhead tells whether one of them is a negator.
	afterModifiers []int
	negatedAhead   []bool
	// participleAhead tells whether the clause has an exclusion or inclusion
	// participle at or after a position.
	participleAhead []bool
	// properBefore counts the proper name words before a position.
	properBefore []int
	// checkedTo is the last end of a sub-phrase that starts at a position and
	// is known not to be excluded.
	checkedTo []int
	// runs compares the query with one title at a time.
	runs titleRuns
	// outside keeps the results of outsideExclusion: 1 for no and 2 for yes.
	outside  []uint8
	requests *nameQuery
}

func newNameQuery(query string) *nameQuery {
	return &nameQuery{tokens: tokenizeForEvidenceEntity(query)}
}

// trailingExclusion checks whether a following participle governs the
// name. A perfect auxiliary by itself marks an active subject, even when the
// auxiliary comes before the subject in a question.
func (n *nameQuery) trailingExclusion(start, end int) (excluded, negatorBeforeSubject bool) {
	tokens := n.tokens
	if end >= len(tokens) || !n.participleAhead[end] {
		return false, false
	}
	clause := tokens[start].clauseID
	token := func(i int) string {
		if i < 0 || i >= len(tokens) || tokens[i].clauseID != clause {
			return ""
		}
		return tokens[i].norm
	}
	before := start - 1
	if token(before) == "the" {
		before--
	}
	preposedNegator := isNegator(token(before))
	if preposedNegator {
		before--
	}
	aux := token(before)
	inverted := isAuxiliary(aux)
	i := end
	if !inverted {
		aux = token(i)
		if isAuxiliary(aux) {
			i++
		}
	}
	negative := inverted && preposedNegator
	// Modifiers can appear on either side of a secondary auxiliary. Negation
	// among them applies to the participle.
	skipModifiers := func() {
		if token(i) != "" {
			negative = negative || n.negatedAhead[i]
			i = n.afterModifiers[i]
		}
	}
	skipModifiers()

	passive := passiveAuxiliaries[aux]
	switch token(i) {
	case "been", "sido", "estado":
		passive = perfectAuxiliaries[aux]
		i++
	case "be":
		passive = modalAuxiliaries[aux]
		i++
	case "being", "siendo", "estando":
		i++
	}
	skipModifiers()

	participle := token(i)
	exclusion := exclusionParticiples[participle]
	inclusion := inclusionParticiples[participle]
	if !exclusion && !inclusion {
		return false, false
	}
	// A clause-initial name can head a reduced passive, as in
	// "Cedar Archive excluded from the schedule".
	if !isAuxiliary(aux) && token(before) == "" && !preposedNegator {
		link := token(i + 1)
		passive = exclusion && (link == "from" || link == "by" || link == "de" || link == "por") ||
			inclusion && (link == "in" || link == "en")
	}
	return passive && exclusion != negative, inverted && preposedNegator
}

func (n *nameQuery) prepare() {
	if n.prepared {
		return
	}
	n.prepared = true
	size := len(n.tokens)
	n.excludedBefore, n.leftOut = make([][2]bool, size), make([]nameTail, size)
	n.requestVerb = make([]bool, size)
	n.afterModifiers, n.checkedTo = make([]int, size), make([]int, size)
	n.negatedAhead, n.participleAhead = make([]bool, size), make([]bool, size)
	n.properBefore = make([]int, size+1)

	// before[linked][adjacent] is the result of a walk that continues, in that
	// state, before the last word of the clause so far.
	var before [2][2]bool
	object := exclusionObject{negator: -1}
	for i, token := range n.tokens {
		n.properBefore[i+1] = n.properBefore[i]
		if !nameConnectors[token.norm] && !evidenceStopWords[token.norm] && !stopWords[token.norm] {
			n.properBefore[i+1]++
		}
		verb := parseRequestVerb(token.norm)
		n.requestVerb[i] = verb.use != 0
		if i == 0 || n.tokens[i-1].clauseID != token.clauseID {
			before = [2][2]bool{}
			object.startClause(n.tokens, i)
			n.dismissals = object.appendDismissal(n.dismissals, n.tokens, i, verb)
		} else {
			last := i - 1
			object.extend(n.tokens, last)
			step := object.stepAt(n.tokens, last)
			excluded := step.next(false, true, before)
			n.excludedBefore[i] = [2]bool{excluded, excluded}
			switch word := n.tokens[last].norm; {
			case isNegator(word):
				n.excludedBefore[i][0] = true
			case !step.ends(false, true) && (word == "the" || word == "el" || word == "la") &&
				last > 0 && n.tokens[last-1].clauseID == token.clauseID && isNegator(n.tokens[last-1].norm):
				n.excludedBefore[i][0] = true
			}
			if object.excluded(n.tokens, i) {
				n.excludedBefore[i] = [2]bool{true, true}
			}
			n.leftOut[i] = object.leavingOut(n.tokens, i)
			n.dismissals = object.appendDismissal(n.dismissals, n.tokens, i, verb)
			var walk [2][2]bool
			for linked := range 2 {
				for adjacent := range 2 {
					walk[linked][adjacent] = step.next(linked == 1, adjacent == 1, before)
				}
			}
			before = walk
		}
	}
	for i := size - 1; i >= 0; i-- {
		word := n.tokens[i].norm
		more := i+1 < size && n.tokens[i+1].clauseID == n.tokens[i].clauseID
		n.participleAhead[i] = more && n.participleAhead[i+1] || exclusionParticiples[word] || inclusionParticiples[word]
		notOnly := startsNotOnly(n.tokens, i)
		negator := isNegator(word) && !notOnly
		if !negator && !notOnly && !isPredicateModifier(word) {
			n.afterModifiers[i] = i
			continue
		}
		n.afterModifiers[i], n.negatedAhead[i] = i+1, negator
		if more {
			n.afterModifiers[i] = n.afterModifiers[i+1]
			n.negatedAhead[i] = negator || n.negatedAhead[i+1]
		}
	}
}

func (n *nameQuery) properWords(start, end int) int {
	n.prepare()
	return n.properBefore[end] - n.properBefore[start]
}

// excludes reports whether an exclusion governs the name span.
// A marker governs the name only through its own object phrase, so a marker
// elsewhere in the clause does not discard a name it does not govern.
func (n *nameQuery) excludes(start, end int) bool {
	n.prepare()
	if n.leftOut[start] != 0 && n.followedBy(n.leftOut[start], end) {
		return true
	}
	excluded, negatorBeforeSubject := n.trailingExclusion(start, end)
	if negatorBeforeSubject {
		return excluded || n.excludedBefore[start][1]
	}
	return excluded || n.excludedBefore[start][0]
}

// excludesWithin reports whether an exclusion governs a sub-phrase of the span
// that has two proper words and does not start with a number.
func (n *nameQuery) excludesWithin(start, end int) bool {
	n.prepare()
	for from := start; from < end; from++ {
		if n.checkedTo[from] >= end || isNumericComponent(n.tokens[from].norm) {
			continue
		}
		for to := max(from+2, n.checkedTo[from]+1); to <= end; to++ {
			if n.properWords(from, to) >= 2 && n.excludes(from, to) {
				return true
			}
		}
		n.checkedTo[from] = end
	}
	return false
}

// mayExclude reports whether the query has any words that can exclude a name.
func (n *nameQuery) mayExclude() bool {
	n.prepare()
	return slices.Contains(n.participleAhead, true) || len(n.dismissals) != 0 ||
		slices.ContainsFunc(n.leftOut, func(tail nameTail) bool { return tail != 0 }) ||
		slices.ContainsFunc(n.tokens, func(token entityQueryToken) bool { return asideWords[token.norm] }) ||
		slices.ContainsFunc(n.excludedBefore, func(excluded [2]bool) bool { return excluded[0] })
}

// otherExcludedName reports whether an excluded part of a title belongs to
// another name, as "Station Manual" in "excluding the Osprey Station Manual". A
// word before the part that belongs to the exclusion itself is no name.
func (n *nameQuery) otherExcludedName(title []string, qStart, tStart int) bool {
	n.prepare()
	return otherNameBefore(n.tokens, title, qStart, tStart) &&
		(!n.excludedBefore[qStart][0] && n.leftOut[qStart] == 0 || n.excludedBefore[qStart-1][1] || n.leftOut[qStart-1] != 0)
}

// outsideExclusion reports whether an exclusion before a name does not remove
// the document: a new request asks for it, as in "instead of the first use", or
// the query asks what happens without it. A question to the reader, as in "can
// you answer without", is a request.
func (n *nameQuery) outsideExclusion(start int) bool {
	if n.outside == nil {
		n.outside = make([]uint8, len(n.tokens))
		n.requests = n.splitRequests()
	}
	if n.outside[start] == 0 {
		n.outside[start] = 1
		if n.excludedBefore[start][0] && !n.requests.excludedBefore[start][0] || n.startsOutsideExclusion(start) {
			n.outside[start] = 2
		}
	}
	return n.outside[start] == 2
}

// splitRequests returns the query with a new clause at each request that follows
// other words, because an exclusion does not reach into the next request.
func (n *nameQuery) splitRequests() *nameQuery {
	split := &nameQuery{tokens: slices.Clone(n.tokens)}
	added := 0
	for i := 1; i < len(n.tokens); i++ {
		previous := n.tokens[i-1].norm
		if n.tokens[i-1].clauseID == n.tokens[i].clauseID && requestVerbs[n.tokens[i].norm] &&
			!negates(n.tokens, i-1) && !continuesRequest(previous) && exclusionMarkers[previous] == 0 &&
			parseRequestVerb(previous).use == 0 {
			added++
		}
		split.tokens[i].clauseID += added
	}
	split.prepare()
	return split
}

func (n *nameQuery) startsOutsideExclusion(start int) bool {
	clause := start
	for clause > 0 && n.tokens[clause-1].clauseID == n.tokens[start].clauseID {
		clause--
	}
	marker := start - 1
	for ; marker > clause; marker-- {
		word := n.tokens[marker].norm
		if isNegator(word) {
			return false
		}
		if exclusionMarkers[word] != 0 {
			break
		}
	}
	if marker <= clause {
		return false
	}
	opener := n.tokens[clause].norm
	if opener == "se" && marker-1 > clause {
		opener = n.tokens[clause+1].norm
	}
	possible := isAuxiliary(opener) || opener == "puede" || opener == "puedo" || opener == "podemos" || opener == "pueden"
	question := possible
	for i, token := range n.tokens[clause:marker] {
		word := token.norm
		if word == "you" || requestVerbs[word] {
			return false
		}
		question = question || clauseWords[word] || i == 0 && (word == "when" || word == "where")
	}
	switch n.tokens[marker].norm {
	case "without", "sin":
		return possible || question && marker == clause+2 ||
			(question || opener == "how") && modalAuxiliaries[n.tokens[clause+1].norm]
	}
	return false
}

// numberedWords finds a number of a title next to another word of that title, as
// in "the 2024 plan" for "Expense Plan 2024". Such words exclude a document only
// as a complete phrase with a year or a document word:
// "except valve 7" is not about "Valve Book 7", and "excluding 2024 plan
// changes" is not about the plan.
func (n *nameQuery) numberedWords(docID string, title []string) []docEntityCandidate {
	var hits []docEntityCandidate
	for i := range n.tokens {
		last := i + 1
		if last < len(n.tokens) && (n.tokens[last].norm == "de" || n.tokens[last].norm == "of" || n.tokens[last].norm == "from") {
			last++ // "manual de 2023"
		}
		if last >= len(n.tokens) || n.tokens[i].clauseID != n.tokens[last].clauseID {
			continue
		}
		number, word := n.tokens[i].norm, n.tokens[last].norm
		if !isNumericComponent(number) {
			number, word = word, number
		}
		if !isNumericComponent(number) || isNumericComponent(word) ||
			isFunctionWord(word) && !isDocumentWord(word) ||
			!slices.Contains(title, number) || !slices.Contains(title, word) {
			continue
		}
		excluded := n.excludes(i, last+1)
		if excluded && (!n.endsPhrase(last, title) || !isDocumentWord(word) && !isYear(number)) {
			continue
		}
		hits = append(hits, docEntityCandidate{
			docID: docID, entity: number + " " + word, matchClass: 2, spanStart: i, spanEnd: last + 1, tokenCount: 2,
			excluded: excluded,
		})
	}
	return hits
}

// wholeTitle finds the complete title, also when it has too few capitalised
// words for a name, as in "Guia de VPN".
func (n *nameQuery) wholeTitle(docID string, title []string) []docEntityCandidate {
	if len(title) < 2 || !slices.ContainsFunc(title, func(word string) bool { return !isFunctionWord(word) && !isDocumentWord(word) }) {
		return nil
	}
	var hits []docEntityCandidate
	for i := 0; i+len(title) <= len(n.tokens); i++ {
		end := i + len(title)
		if n.tokens[i].clauseID == n.tokens[end-1].clauseID && slices.EqualFunc(n.tokens[i:end], title,
			func(token entityQueryToken, word string) bool { return token.norm == word }) {
			hits = append(hits, docEntityCandidate{
				docID: docID, entity: strings.Join(title, " "), matchClass: 3, spanStart: i, spanEnd: end, tokenCount: len(title),
			})
		}
	}
	return hits
}

// endsPhrase reports whether no other noun follows the word at i.
func (n *nameQuery) endsPhrase(i int, title []string) bool {
	if i+1 == len(n.tokens) || n.tokens[i+1].clauseID != n.tokens[i].clauseID {
		return true
	}
	next := n.tokens[i+1].norm
	return isFunctionWord(next) || requestLinks[next] || requestVerbs[next] || slices.Contains(title, next)
}

func isYear(number string) bool {
	return len(number) == 4 && (strings.HasPrefix(number, "19") || strings.HasPrefix(number, "20"))
}

// titleRuns holds the lengths of the equal words of a query and a title, after
// and before each pair of positions.
type titleRuns struct {
	width         int
	after, before []int32
}

func (r *titleRuns) compare(tokens []entityQueryToken, title []string) {
	r.width = len(title) + 1
	size := (len(tokens) + 1) * r.width
	r.after = slices.Grow(r.after[:0], size)[:size]
	r.before = slices.Grow(r.before[:0], size)[:size]
	clear(r.after)
	clear(r.before)
	sameClause := func(q int) bool { return q > 0 && q < len(tokens) && tokens[q-1].clauseID == tokens[q].clauseID }
	for q := len(tokens) - 1; q >= 0; q-- {
		for t, word := range title {
			if tokens[q].norm == word {
				r.after[q*r.width+t] = 1
				if sameClause(q + 1) {
					r.after[q*r.width+t] += r.after[(q+1)*r.width+t+1]
				}
			}
		}
	}
	for q := 1; q < len(tokens); q++ {
		if !sameClause(q) {
			continue
		}
		for t := 1; t < r.width; t++ {
			if tokens[q-1].norm == title[t-1] {
				r.before[q*r.width+t] = 1 + r.before[(q-1)*r.width+t-1]
			}
		}
	}
}

// longestNames extends the names found for one document over the words around
// them that its title has too, records their reach, and returns the longest
// name at each position without the names of other documents.
func (n *nameQuery) longestNames(found []docEntityCandidate, title []string, reach []int) []docEntityCandidate {
	if len(found) == 0 {
		return nil
	}
	n.runs.compare(n.tokens, title)
	numbered := slices.ContainsFunc(title, isNumericComponent)
	longest := make(map[int]docEntityCandidate)
	for _, hit := range found {
		n.includeTitleWords(&hit, title, numbered)
		reach[hit.spanStart] = max(reach[hit.spanStart], hit.spanEnd)
		if known, ok := longest[hit.spanStart]; !hit.otherName && (!ok || hit.spanEnd > known.spanEnd) {
			longest[hit.spanStart] = hit
		}
	}
	names := make([]docEntityCandidate, 0, len(longest))
	for _, start := range slices.Sorted(maps.Keys(longest)) {
		names = append(names, longest[start])
	}
	return names
}

// includeTitleWords extends a name over the words around it that its title has
// too, and checks the exclusion again. The "not" in "Do Not Disturb Policy"
// excludes nothing. A name next to a number that its title does not have is
// another name when the title has a different number.
func (n *nameQuery) includeTitleWords(hit *docEntityCandidate, title []string, numbered bool) {
	start, end, first := hit.spanStart, hit.spanEnd, 0
	row := hit.spanStart * n.runs.width
	for t := range title {
		to := hit.spanStart + int(n.runs.after[row+t])
		before := int(n.runs.before[row+t])
		if from := hit.spanStart - before; to >= hit.spanEnd && to-from > end-start {
			start, end, first = from, to, t-before
		}
	}
	if start < hit.spanStart {
		hit.otherName = n.otherExcludedName(title, start, first)
	}
	hit.spanStart, hit.spanEnd, hit.tokenCount = start, end, end-start
	hit.excluded = n.excludesDocument(start, end)
	if !numbered {
		return
	}
	for _, q := range []int{start - 1, end} {
		if q >= 0 && q < len(n.tokens) && n.tokens[q].clauseID == n.tokens[start].clauseID &&
			isNumericComponent(n.tokens[q].norm) && !slices.Contains(title, n.tokens[q].norm) {
			hit.otherName = true
		}
	}
}

// exclusionStep is the effect of one word on the walk from a name back to an
// exclusion marker. The walk ends at the word, or continues before it.
type exclusionStep struct {
	scope         exclusionScope
	negated       bool // the marker is negated, as in "do not omit"
	end, excluded bool // the walk ends here in every state, with this result
	links, breaks bool // the word links a modifier, or separates the marker
}

func (s exclusionStep) ends(linked, adjacent bool) bool {
	return s.end || s.governs(linked, adjacent)
}

func (s exclusionStep) governs(linked, adjacent bool) bool {
	return s.scope == scopeObject || s.scope == scopeComplement && !linked || s.scope == scopeParticiple && adjacent
}

// next returns the result of a walk that reaches the word in the given state,
// from the results for the word before it.
func (s exclusionStep) next(linked, adjacent bool, before [2][2]bool) bool {
	if s.governs(linked, adjacent) {
		return !s.negated
	}
	if s.end {
		return s.excluded
	}
	l, a := 0, 0
	if linked || s.links {
		l = 1
	}
	if adjacent && !s.breaks {
		a = 1
	}
	return before[l][a]
}

// exclusionObject follows the words between an exclusion and the position of a
// name: determiners, prepositions and document words. All other words end the
// object, because they are the predicate or the noun that the exclusion governs,
// as in "not listed in" and "not the filters of". It keeps only the state of the
// current clause, so every position takes the same small number of steps.
type exclusionObject struct {
	clause int // the first word of the clause
	start  int // the first word of the object; the word before it can exclude
	// asksWhy, asks and whole describe the clause before the word at start-1.
	asksWhy, asks, whole bool
	// anySource tells that "cualquier" stands before that word.
	anySource bool
	// why tells that the query has asked for a reason before that word.
	why bool
	// negator is the last word that negates the present request, or -1.
	negator int
	// distance counts the content words after the negator.
	distance int
	// subordinate tells that the words follow "if" or a similar word. A negator
	// there governs no request: "if it does not load answer without".
	subordinate bool
}

// requestLinks join two requests, so a negator before them does not govern the
// second one: "do not guess and answer without".
var requestLinks = map[string]bool{
	"but": true, "and": true, "so": true, "or": true, "then": true, "therefore": true,
	"pero": true, "y": true, "e": true, "o": true, "u": true, "asi": true, "entonces": true,
	"luego": true, "pues": true, "sino": true,
}

// requestVerbs begin a request also when no word joins it to the one before.
var requestVerbs = map[string]bool{
	"use": true, "answer": true, "reply": true, "respond": true, "tell": true, "show": true, "give": true,
	"find": true, "search": true, "look": true, "check": true, "read": true, "list": true, "explain": true,
	"describe": true, "summarize": true, "compare": true, "write": true, "quote": true, "cite": true,
	"usa": true, "utiliza": true, "responde": true, "contesta": true, "dime": true, "dame": true,
	"muestra": true, "muestrame": true, "busca": true, "encuentra": true, "consulta": true, "lee": true,
	"lista": true, "haz": true, "explica": true, "resume": true, "compara": true,
	"escribe": true, "indica": true, "cita": true,
}

// subordinators begin a clause that describes something. Question words do so
// only after the first word: "what can't be done without" is one question.
var subordinators = map[string]bool{
	"if": true, "when": true, "while": true, "since": true, "because": true, "as": true, "although": true,
	"though": true, "unless": true, "until": true, "where": true,
	"si": true, "cuando": true, "porque": true, "como": true, "aunque": true, "mientras": true, "donde": true,
}

func (o *exclusionObject) startClause(tokens []entityQueryToken, i int) {
	if i > 0 {
		o.passGovernor(tokens)
	}
	*o = exclusionObject{clause: i, start: i, why: o.why, negator: o.negator, distance: o.distance}
}

// passGovernor adds the word before the object to the state of the clause.
func (o *exclusionObject) passGovernor(tokens []entityQueryToken) {
	if o.start == o.clause {
		return
	}
	word := tokens[o.start-1].norm
	if word == "why" || word == "que" && o.start-2 >= o.clause && tokens[o.start-2].norm == "por" {
		o.asksWhy, o.why = true, true
	}
	o.asks = o.asks || clauseWords[word]
	o.whole = o.whole || wholeWords[word]
	o.anySource = o.anySource || word == "cualquier" || word == "cualquiera"
}

// extend adds the word at i, which is in the same clause as the next word.
func (o *exclusionObject) extend(tokens []entityQueryToken, i int) {
	word := tokens[i].norm
	o.trackNegator(tokens, i)
	inside := objectStarts["not"][word] || objectStarts["no"][word] || isDocumentWord(word) || isYear(word)
	switch {
	case word == "that":
		// "that of" is a pronoun, and "that" begins a clause elsewhere.
		inside = tokens[i+1].clauseID == tokens[i].clauseID && objectLinkers[tokens[i+1].norm]
	case i > o.start && isDocumentWord(tokens[i-1].norm) &&
		(word == "el" || word == "la" || word == "los" || word == "las"):
		// An article after a noun starts another one: "aparte de los datos el plan".
		inside = false
	case objectLinkers[word] && i > o.start && objectLinkers[tokens[i-1].norm]:
		// The first of two prepositions is a verb or an adverb: "no para en".
		inside = false
	}
	if !inside {
		o.passGovernor(tokens)
		o.start = i + 1
	}
}

// stepAt returns the effect of the last word that was added to the object.
func (o *exclusionObject) stepAt(tokens []entityQueryToken, i int) exclusionStep {
	word := tokens[i].norm
	if form := inclusionVerbs[word]; form != 0 {
		if exclusionIsNegated(tokens, i) {
			return exclusionStep{end: true, excluded: true}
		}
		if form == inclusionFinite && !followsExclusionMarker(tokens, i) {
			return exclusionStep{end: true}
		}
	}
	keepsOnly := func(marker string, start int) bool {
		english, exception := exceptionMarkers[marker]
		return exception && o.keepsOnly(tokens, start, english)
	}
	if i > 0 && tokens[i-1].clauseID == tokens[i].clauseID {
		if phrase := tokens[i-1].norm + " " + word; exclusionPhrases[phrase] {
			return exclusionStep{end: true, excluded: !exclusionIsNegated(tokens, i-1) && !keepsOnly(phrase, i-1)}
		}
	}
	scope := exclusionMarkers[word]
	return exclusionStep{
		scope: scope,
		negated: scope != 0 && (exclusionIsNegated(tokens, i) || keepsOnly(word, i) ||
			scope == scopeComplement && o.requiresUse(tokens, i)),
		end:    objectBoundaries[word],
		links:  objectLinkers[word],
		breaks: !transparentTokens[word],
	}
}

// trackNegator keeps the negator that governs the present request.
func (o *exclusionObject) trackNegator(tokens []entityQueryToken, i int) {
	word, previous := tokens[i].norm, ""
	if i > o.clause {
		previous = tokens[i-1].norm
	}
	switch {
	case negates(tokens, i):
		if !o.subordinate {
			o.negator, o.distance = i, 0
		}
	case requestLinks[word],
		requestVerbs[word] && previous != "" && !negates(tokens, i-1) && !continuesRequest(previous):
		o.negator, o.subordinate = -1, false
	case subordinators[word], clauseWords[word] && previous != "" && previous != "por":
		o.negator, o.subordinate = -1, true
	case word == "without" || word == "sin":
		// A verb and its object fit in between. More words are another request,
		// as in "do not write tables translate without".
		if o.distance > 2 {
			o.negator = -1
		}
	case word == "any" || word == "anything" || word == "anyone":
		// Only the verb fits in between: "do not consult anything".
		if o.distance > 1 {
			o.negator = -1
		}
	case o.negator >= o.clause && !isFunctionWord(word) && exclusionMarkers[word] == 0:
		o.distance++
	}
}

func negates(tokens []entityQueryToken, i int) bool {
	word := tokens[i].norm
	return isNegator(word) && !startsNotOnly(tokens, i) || emptyWords[word] || word == "nunca" || word == "jamas"
}

// continuesRequest reports the words before a verb or noun that belongs to the
// request before it: "do not try to answer", "do not give an answer".
func continuesRequest(word string) bool {
	return word == "to" || isAuxiliary(word) || isPredicateModifier(word) || predicateLeads[word] ||
		determiners[word] || transparentTokens[word]
}

// excluded reports whether the word before the object excludes a name at end.
func (o *exclusionObject) excluded(tokens []entityQueryToken, end int) bool {
	g := o.start - 1
	if g < o.clause {
		return false
	}
	// word returns a word of the clause before the object.
	word := func(i int) string {
		if i < o.clause {
			return ""
		}
		return tokens[i].norm
	}
	first := ""
	if o.start < end {
		first = tokens[o.start].norm
	}
	if first == "one" {
		return false // "not one of" and "all but one of" count parts of the name
	}
	linked := objectLinkers[first]
	governor := tokens[g].norm
	switch governor {
	case "not", "no":
		if !objectStarts[governor][first] {
			return false
		}
		if !linked {
			return o.contrasts(tokens, g)
		}
		// "Not in" needs an earlier statement to contrast with.
		return !o.why && (o.coordinated(tokens, g) || g == o.clause && g > 0)
	case "counting":
		return word(g-1) == "not" && !linked && o.contrasts(tokens, g-1)
	case "but":
		return wholeWords[word(g-1)] && !linked
	case "menos":
		// After a comma, "menos texto del" compares amounts.
		whole := o.whole || g == o.clause && g > 0 && !isDocumentWord(first)
		return whole && !linked && word(g-1) != "al" && word(g-1) != "o"
	case "aside":
		verb := word(g - 1)
		return verb == "leaving" ||
			first == "from" && verb != "set" && verb != "put" && !o.keepsOnly(tokens, g, true)
	case "aparte":
		return (first == "de" || first == "del") && !o.keepsOnly(tokens, g, false)
	case "fuera":
		return first == "del" && !strings.HasPrefix(word(g-1), "qued") && !isAuxiliary(word(g-1)) && !o.keepsOnly(tokens, g, false)
	case "vez":
		return word(g-1) == "en" && (first == "de" || first == "del")
	case "exception":
		return first == "of" && word(g-1) == "the" && word(g-2) == "with" && !o.keepsOnly(tokens, g-2, true)
	case "excepcion":
		lead := g - 1
		if word(lead) == "la" {
			lead--
		}
		return (first == "de" || first == "del") && (word(lead) == "a" || word(lead) == "con") &&
			!o.keepsOnly(tokens, lead, false)
	}

	return false
}

// keepsOnly reports whether the words before an exception at i leave only the
// name: "nothing aside from", "do not use any source except".
func (o *exclusionObject) keepsOnly(tokens []entityQueryToken, i int, english bool) bool {
	opener := tokens[o.clause].norm
	if i > o.clause {
		// "Is there nothing besides" and "no hay nada aparte de" ask for others.
		next := tokens[o.clause+1].norm
		if leadsPredicate(opener) && (opener != "do" || next != "not") || opener == "no" && next == "hay" {
			return false
		}
	}
	i--
	if i > 0 && (tokens[i].norm == "else" || tokens[i].norm == "mas") {
		i--
	}
	if i < 0 {
		return false
	}
	word := tokens[i].norm
	negated := o.negator >= 0 && o.negator < i && tokens[o.negator].clauseID == tokens[i].clauseID
	if emptyWords[word] || negated && (word == "anything" || word == "anyone") {
		return true
	}
	if i == 0 || tokens[i-1].clauseID != tokens[i].clauseID {
		return false
	}
	switch tokens[i-1].norm {
	case "any":
		return negated
	case "ningun", "ninguna":
		return true
	case "no":
		return english // before a Spanish exception it can negate a verb
	}
	return false
}

// requiresUse reports whether an earlier negator turns "without" at i into a
// requirement: "do not answer without using".
func (o *exclusionObject) requiresUse(tokens []entityQueryToken, i int) bool {
	if exclusionIsNegated(tokens, i) {
		return true
	}
	if o.negator < o.clause || o.negator >= i {
		return false
	}
	if i+1 < len(tokens) && tokens[i+1].clauseID == tokens[i].clauseID {
		switch tokens[i+1].norm {
		case "counting", "contar":
			return false // a remark about the scope, whatever the verb is
		case "including", "incluir", "considering", "considerar", "taking", "tener", "tomar":
			return !o.asks || o.asksWhy // the same remark in a question
		}
	}
	return true
}

// contrasts reports whether the negator at i sets its object against an earlier
// statement. Otherwise it negates a verb: "is the limit not the one from".
func (o *exclusionObject) contrasts(tokens []entityQueryToken, i int) bool {
	if o.asksWhy {
		return false
	}
	if i == o.clause || o.coordinated(tokens, i) {
		return true
	}
	lead := tokens[i-1].norm
	if coordinators[lead] || leadsPredicate(lead) || predicateLeads[lead] || clauseWords[lead] || isPredicateModifier(lead) {
		return false
	}
	switch opener := tokens[o.clause].norm; opener {
	case "when", "where", "if", "whether", "while", "since", "si", "cuando", "donde", "como":
		return false
	case "how":
		return !leadsPredicate(tokens[o.clause+1].norm)
	default:
		return !leadsPredicate(opener)
	}
}

// coordinated reports whether the word at i follows "but" or "and" after an
// earlier statement. At the start of a query, "and not in" asks about the name.
func (o *exclusionObject) coordinated(tokens []entityQueryToken, i int) bool {
	return i-1 > 0 && i > o.clause && coordinators[tokens[i-1].norm]
}

func extractNamedEntityPhrases(text string) []string {
	const previewCharacters = 120
	seenCharacters := 0
	for offset := range text {
		if seenCharacters == previewCharacters {
			text = text[:offset]
			break
		}
		seenCharacters++
	}
	cleaned := stripFormatChars(width.Fold.String(norm.NFC.String(text)))
	characters := []rune(cleaned)
	for i := range characters {
		if strings.ContainsRune(".,;:!?。！？；：()[]{}（）「」『』【】\"«»“”/|\n\r\t—–", characters[i]) && !isDecimalPoint(characters, i) {
			characters[i] = '\n'
		}
	}
	segments := strings.Split(string(characters), "\n")
	var phrases []string
	seen := make(map[string]struct{})
	for _, seg := range segments {
		words := strings.Fields(strings.Join(splitByScriptRuns(seg), " "))
		i := 0
		for i < len(words) {
			word := trimSurroundingPunct(words[i])
			if word == "" || isEvidenceStopWord(word) || !isEvidenceNameWord(word) {
				i++
				continue
			}
			entityWords := []string{cleanEntityWord(word)}
			properWords := 1
			numberAllowed := true
			i++
			for i < len(words) {
				next := trimSurroundingPunct(words[i])
				if next == "" {
					i++
					continue
				}
				lower := foldLatinMarks(strings.ToLower(next))
				isConn := nameConnectors[lower]
				isNumber := numberAllowed && isNumericComponent(next)
				if isConn || isNumber || (isEvidenceNameWord(next) && !isEvidenceStopWord(next)) {
					entityWords = append(entityWords, cleanEntityWord(next))
					if !isConn {
						properWords++
					}
					// A number completes the title word before it but never
					// follows a connector or another number.
					numberAllowed = !isConn && !isNumber
					i++
				} else {
					break
				}
			}
			if properWords >= 2 {
				phrase := strings.ToLower(strings.Join(entityWords, " "))
				if _, ok := seen[phrase]; !ok {
					phrases = append(phrases, phrase)
					seen[phrase] = struct{}{}
				}
			}
		}
	}
	return phrases
}

// isNumericComponent reports whether a title word is a number or numbered
// designator such as 11 or 2B. It can complete a title but never begin one.
func isNumericComponent(word string) bool {
	word = cleanEntityWord(word)
	if len(word) > 1 && (word[0] == 'v' || word[0] == 'V') {
		word = word[1:]
	}
	r, _ := utf8.DecodeRuneInString(word)
	return unicode.IsDigit(r)
}

func isEvidenceNameWord(word string) bool {
	r, _ := utf8.DecodeRuneInString(word)
	return isCapitalised(word) || unicode.IsLetter(r) && isDenseScriptRune(r)
}

func cleanEntityWord(word string) string {
	word = strings.TrimSuffix(strings.TrimSuffix(word, "'s"), "’s")
	return word
}

func trimSurroundingPunct(word string) string {
	return strings.TrimFunc(word, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

func splitByScriptRuns(s string) []string {
	var parts []string
	var cur strings.Builder
	prevDense := false
	hasPrev := false
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) {
			cur.WriteRune(r)
			continue
		}
		dense := isDenseScriptRune(r)
		if hasPrev && !unicode.IsDigit(r) && !unicode.In(r, unicode.Common, unicode.Inherited) && dense != prevDense {
			if cur.Len() > 0 {
				parts = append(parts, cur.String())
				cur.Reset()
			}
		}
		if !unicode.In(r, unicode.Common, unicode.Inherited) {
			prevDense = dense
			hasPrev = true
		}
		cur.WriteRune(r)
	}
	if cur.Len() > 0 {
		parts = append(parts, cur.String())
	}
	return parts
}

// contractionStems restores the stem of the irregular English negative
// contractions: can't, won't, shan't and ain't.
var contractionStems = map[string]string{"ca": "can", "wo": "will", "sha": "shall", "ai": "be"}

// isApostrophe reports straight and typographic apostrophes, and the marks
// people type in their place.
func isApostrophe(r rune) bool {
	switch r {
	case '\'', '\u2019', '\u2018', '\u02bc', '\u2032', '\u00b4', '`':
		return true
	}
	return false
}

// negativeContractionAt reports whether an apostrophe after word closes the
// English contraction n't: a Latin stem ending in n, then t as a whole word.
func negativeContractionAt(word, rest []rune) bool {
	if len(word) < 2 || len(rest) == 0 || unicode.ToLower(rest[0]) != 't' || unicode.ToLower(word[len(word)-1]) != 'n' {
		return false
	}
	if len(rest) > 1 && (unicode.IsLetter(rest[1]) || unicode.IsDigit(rest[1]) || unicode.IsMark(rest[1])) {
		return false
	}
	for _, r := range word {
		if !unicode.Is(unicode.Latin, r) {
			return false
		}
	}
	return true
}

// tokenizeForEvidenceEntity splits text into folded tokens with clause numbers.
// English negative contractions become the stem and not, so that "don't" and
// "do not" reach the polarity checks as the same tokens.
func tokenizeForEvidenceEntity(text string) []entityQueryToken {
	cleaned := []rune(stripFormatChars(width.Fold.String(norm.NFC.String(text))))
	var tokens []entityQueryToken
	var run []rune
	clauseID := 0
	prevGroup := 0 // 1 = dense, 2 = alphabetic/numeric
	dash := false
	emit := func(tok string) {
		switch {
		case tok == "cannot":
			tokens = append(tokens, entityQueryToken{norm: "can", clauseID: clauseID, dash: dash})
			tok, dash = "not", false
		case tok == "dont":
			tokens = append(tokens, entityQueryToken{norm: "do", clauseID: clauseID, dash: dash})
			tok, dash = "not", false
		case len(tok) > 1 && tok[0] == 'v' && tok[1] >= '0' && tok[1] <= '9':
			tok = tok[1:] // "v3.2" and "3.2" are the same version
		}
		tokens = append(tokens, entityQueryToken{norm: tok, clauseID: clauseID, dash: dash})
		dash = false
	}
	flush := func() {
		if len(run) == 0 {
			return
		}
		if tok := foldLatinMarks(strings.ToLower(string(run))); tok != "" {
			emit(tok)
		}
		run = run[:0]
		prevGroup = 0
	}
	for i := 0; i < len(cleaned); i++ {
		r := cleaned[i]
		if isApostrophe(r) && negativeContractionAt(run, cleaned[i+1:]) {
			stem := strings.ToLower(string(run[:len(run)-1]))
			if full, irregular := contractionStems[stem]; irregular {
				stem = full
			}
			run = append(run[:0], []rune(stem)...)
			flush()
			emit("not")
			i++
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) {
			group := 2
			if isDenseScriptRune(r) {
				group = 1
			} else if prevGroup != 0 && (unicode.IsMark(r) || unicode.In(r, unicode.Common, unicode.Inherited)) {
				group = prevGroup
			}
			if prevGroup != 0 && prevGroup != group {
				flush()
			}
			prevGroup = group
			run = append(run, r)
			continue
		}
		if isDecimalPoint(cleaned, i) {
			run = append(run, r)
			continue
		}
		flush()
		if strings.ContainsRune(".,;:!?。！？；：()[]{}（）「」『』—–/|\n\r", r) {
			clauseID++
		}
		dash = dash || r == '-' && i > 0 && i+1 < len(cleaned) && unicode.IsSpace(cleaned[i-1]) && unicode.IsSpace(cleaned[i+1])
	}
	flush()
	return tokens
}

// isDecimalPoint reports a point between two digits, as in "3.2".
func isDecimalPoint(text []rune, i int) bool {
	return text[i] == '.' && i > 0 && i+1 < len(text) && unicode.IsDigit(text[i-1]) && unicode.IsDigit(text[i+1])
}

func isDenseScriptRune(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul,
		unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar, unicode.Tibetan)
}

func stripFormatChars(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.Is(unicode.Cf, r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// foldLatinMarks removes non-spacing combining marks attached to Latin base letters
// while preserving combining marks on non-Latin scripts such as Japanese dakuten.
func foldLatinMarks(s string) string {
	decomposed := norm.NFD.String(s)
	var out []rune
	lastBaseLatin := false
	for _, r := range decomposed {
		if unicode.Is(unicode.Mn, r) {
			if lastBaseLatin {
				continue
			}
			out = append(out, r)
			continue
		}
		lastBaseLatin = unicode.Is(unicode.Latin, r)
		out = append(out, r)
	}
	return norm.NFC.String(string(out))
}

func tokensMatchOrVariant(a, b string) (matched, variant bool) {
	if a == b {
		return true, false
	}
	// A different number names a different title, so numbers match exactly.
	if strings.ContainsFunc(a, unicode.IsDigit) || strings.ContainsFunc(b, unicode.IsDigit) {
		return false, false
	}
	ra, rb := []rune(a), []rune(b)
	if len(ra) < 5 || len(rb) < 5 {
		return false, false
	}
	if editDistanceAtMostOne(ra, rb) {
		return true, true
	}
	if canonicalSpellingVariant(a) == canonicalSpellingVariant(b) {
		return true, true
	}
	return false, false
}

func canonicalSpellingVariant(tok string) string {
	if strings.HasSuffix(tok, "ogue") && len(tok) > 5 {
		return strings.TrimSuffix(tok, "ue")
	}
	if strings.HasSuffix(tok, "our") && len(tok) > 5 {
		return strings.TrimSuffix(tok, "our") + "or"
	}
	if strings.HasSuffix(tok, "tre") && len(tok) > 5 {
		return strings.TrimSuffix(tok, "tre") + "ter"
	}
	if strings.HasSuffix(tok, "ise") && len(tok) > 5 {
		return strings.TrimSuffix(tok, "ise") + "ize"
	}
	return tok
}

func editDistanceAtMostOne(a, b []rune) bool {
	la, lb := len(a), len(b)
	if la-lb > 1 || lb-la > 1 {
		return false
	}
	if la == lb {
		diffs := 0
		for i := range a {
			if a[i] != b[i] {
				diffs++
				if diffs > 1 {
					return false
				}
			}
		}
		return diffs == 1
	}
	if la > lb {
		a, b = b, a
	}
	i, j, skipped := 0, 0, false
	for i < len(a) && j < len(b) {
		if a[i] == b[j] {
			i++
			j++
			continue
		}
		if skipped {
			return false
		}
		skipped = true
		j++
	}
	return true
}
