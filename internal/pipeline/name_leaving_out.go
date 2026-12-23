package pipeline

import (
	"slices"
	"strings"
)

// verbUse tells what a verb does with the document that is its object.
type verbUse int

const (
	usesSource verbUse = iota + 1 // excludes the document when it is negated: "do not read"
	leavesOut                     // excludes the document unless it is negated: "ignore"
	placesOut                     // leavesOut with a word such as "out" or "aside"
	takesAway                     // leavesOut at the end of a request or before "from"
	takesInto                     // usesSource together with "into account"
)

// verbForm is the part of a verb form that matters for a request.
type verbForm int

const (
	formBase        verbForm = iota + 1 // imperative; in Spanish also the third person: "ignora"
	formSubjunctive                     // only a request after "no" or "que": "ignores"
	formInfinitive
	formGerund
)

type sourceVerb struct {
	use  verbUse
	link bool // a preposition can come before the object: "look at", "olvidate de"
}

var englishVerbs = map[string]sourceVerb{
	"use": {use: usesSource}, "consider": {use: usesSource}, "count": {use: usesSource}, "consult": {use: usesSource},
	"check": {use: usesSource}, "read": {use: usesSource}, "base": {usesSource, true}, "cite": {use: usesSource}, "quote": {use: usesSource},
	"open": {use: usesSource}, "search": {usesSource, true}, "look": {usesSource, true}, "refer": {usesSource, true},
	"rely": {usesSource, true}, "take": {use: takesInto},
	"ignore": {use: leavesOut}, "skip": {use: leavesOut}, "omit": {use: leavesOut}, "exclude": {use: leavesOut},
	"disregard": {use: leavesOut}, "avoid": {use: leavesOut}, "discard": {use: leavesOut},
	"dismiss": {use: leavesOut}, "bypass": {use: leavesOut}, "forget": {leavesOut, true},
	"drop": {use: takesAway}, "remove": {use: takesAway},
	"leave": {use: placesOut}, "keep": {use: placesOut}, "set": {use: placesOut}, "put": {use: placesOut},
}

// spanishStem is a verb without its ending. Verbs in -ar and in -er or -ir
// exchange "a" and "e" between the indicative and the subjunctive.
type spanishStem struct {
	sourceVerb
	ar bool
}

var spanishStems = map[string]spanishStem{
	"us": {sourceVerb{use: usesSource}, true}, "utiliz": {sourceVerb{use: usesSource}, true}, "utilic": {sourceVerb{use: usesSource}, true},
	"consider": {sourceVerb{use: usesSource}, true}, "cont": {sourceVerb{use: usesSource}, true}, "cuent": {sourceVerb{use: usesSource}, true},
	"consult": {sourceVerb{use: usesSource}, true}, "cit": {sourceVerb{use: usesSource}, true}, "revis": {sourceVerb{use: usesSource}, true},
	"mir": {sourceVerb{usesSource, true}, true}, "busc": {sourceVerb{usesSource, true}, true}, "busqu": {sourceVerb{usesSource, true}, true},
	"bas": {sourceVerb{usesSource, true}, true}, "apoy": {sourceVerb{usesSource, true}, true}, "fij": {sourceVerb{usesSource, true}, true}, "le": {sourceVerb{use: usesSource}, false}, "abr": {sourceVerb{use: usesSource}, false},
	"tom": {sourceVerb{use: takesInto}, true}, "ten": {sourceVerb{use: takesInto}, false}, "teng": {sourceVerb{use: takesInto}, false},
	"ignor": {sourceVerb{use: leavesOut}, true}, "descart": {sourceVerb{use: leavesOut}, true}, "salt": {sourceVerb{use: leavesOut}, true},
	"evit": {sourceVerb{use: leavesOut}, true}, "olvid": {sourceVerb{leavesOut, true}, true},
	"omit": {sourceVerb{use: leavesOut}, false}, "exclu": {sourceVerb{use: leavesOut}, false}, "prescind": {sourceVerb{leavesOut, true}, false},
	"exceptu": {sourceVerb{use: leavesOut}, true}, "obvi": {sourceVerb{use: leavesOut}, true},
	"quit": {sourceVerb{use: takesAway}, true}, "elimin": {sourceVerb{use: takesAway}, true},
	"dej": {sourceVerb{use: placesOut}, true}, "pas": {sourceVerb{use: placesOut}, true},
}

// spanishEndings maps the endings of -ar verbs. For the other verbs the first
// vowel is exchanged, and "y" can come before it: "excluye".
var spanishEndings = map[string]verbForm{
	"a": formBase, "e": formBase, "en": formBase, "emos": formBase, "ad": formBase,
	"es": formSubjunctive, "aras": formSubjunctive, "ar": formInfinitive, "ando": formGerund,
}

var spanishEndingsEr = map[string]verbForm{
	"e": formBase, "a": formBase, "an": formBase, "amos": formBase, "id": formBase, "ed": formBase,
	"as": formSubjunctive, "ieras": formSubjunctive, "eras": formSubjunctive, "er": formInfinitive, "ir": formInfinitive, "iendo": formGerund, "endo": formGerund,
}

var spanishClitics = []string{
	"melo", "mela", "telo", "tela", "telos", "telas", "selo", "sela", "noslo", "nosla",
	"los", "las", "nos", "lo", "la", "te", "se", "me",
}

func isClitic(word string) bool { return slices.Contains(spanishClitics, word) }

// requestVerb is a verb form of a request about a source.
type requestVerb struct {
	sourceVerb
	form    verbForm
	spanish bool
	// indicative tells that the form can also describe a third person, and
	// object that a pronoun at the end is the object: "ignoralo".
	indicative, object bool
}

func parseRequestVerb(word string) requestVerb {
	if verb, form := parseEnglishVerb(word); verb.use != 0 {
		return requestVerb{sourceVerb: verb, form: form}
	}
	if verb := parseSpanishVerb(word); verb.use != 0 {
		return verb
	}
	for _, clitic := range spanishClitics {
		stem, found := strings.CutSuffix(word, clitic)
		if !found {
			continue
		}
		if verb := parseSpanishVerb(stem); verb.use != 0 && verb.form != formSubjunctive {
			last := clitic[max(0, len(clitic)-2):]
			verb.object = last == "lo" || last == "la" || last == "os" && clitic != "nos" || last == "as"
			verb.indicative = false
			return verb
		}
	}
	return requestVerb{}
}

func parseEnglishVerb(word string) (sourceVerb, verbForm) {
	if verb := englishVerbs[word]; verb.use != 0 {
		return verb, formBase
	}
	stem, found := strings.CutSuffix(word, "ing")
	if !found || len(stem) < 2 {
		return sourceVerb{}, 0
	}
	for _, base := range []string{stem, stem + "e", stem[:len(stem)-1]} { // reading, using, skipping
		if verb := englishVerbs[base]; verb.use != 0 && (base != stem[:len(stem)-1] || stem[len(stem)-1] == stem[len(stem)-2]) {
			return verb, formGerund
		}
	}
	return sourceVerb{}, 0
}

func parseSpanishVerb(word string) requestVerb {
	for size := 2; size < len(word) && size <= len("prescind"); size++ {
		stem, known := spanishStems[word[:size]]
		if !known {
			continue
		}
		ending, form := word[size:], verbForm(0)
		if stem.ar {
			form = spanishEndings[ending]
		} else {
			form = spanishEndingsEr[strings.TrimPrefix(ending, "y")]
		}
		if form == 0 {
			continue
		}
		indicative := form == formBase && (ending == "a") == stem.ar && len(strings.TrimPrefix(ending, "y")) == 1
		return requestVerb{sourceVerb: stem.sourceVerb, form: form, spanish: true, indicative: indicative}
	}
	return requestVerb{}
}

// misspelledVerb returns the verb of leaving out that a word with a typing
// mistake stands for: two exchanged letters, or one letter in English. A real
// form of the verb, as in "ignored" and "forgot", is no mistake.
func misspelledVerb(word string) requestVerb {
	if len(word) < 5 {
		return requestVerb{}
	}
	letters := []byte(word)
	for i := 1; i < len(letters); i++ {
		letters[i-1], letters[i] = letters[i], letters[i-1]
		if verb := parseRequestVerb(string(letters)); verb.use == leavesOut {
			return verb
		}
		letters[i-1], letters[i] = letters[i], letters[i-1]
	}
	if len(word) > 5 && !strings.HasSuffix(word, "d") && !strings.HasSuffix(word, "s") && !strings.HasPrefix(word, "forg") {
		for base, verb := range englishVerbs {
			if verb.use == leavesOut && len(base) > 5 && editDistanceAtMostOne([]rune(word), []rune(base)) {
				return requestVerb{sourceVerb: verb, form: formBase}
			}
		}
	}
	return requestVerb{}
}

// nameTail is what has to follow a name so that the words before it exclude it.
type nameTail int

const (
	tailNoSubject nameTail = iota + 1 // no words that make the name a subject: "¿Ignora la politica los gastos?"
	tailEnd                           // the end of the clause
	tailFragment                      // the end of the clause, with a question after it: "Not from the guide: who ...?"
	tailAway                          // the end of the clause, or "from"
	tailOut                           // "out", "aside", "fuera"
	tailAccount                       // "into account", "en cuenta"
)

// placesOutside are the words of placesOut at their last word, with the words before.
var placesOutside = map[string][]string{
	"out": nil, "aside": nil, "fuera": nil, "afuera": nil, "aparte": nil,
	"lado": {"de", "un"}, "alto": {"por"},
}

// partWords name a part of a document. Leaving it out keeps the document.
var partWords = foldedWords("section", "chapter", "page", "text", "content", "data", "information",
	"sección", "capítulo", "página", "texto", "contenido", "dato", "información")

// politeWords come before a request without changing it.
var politeWords = map[string]bool{
	"please": true, "pls": true, "plz": true, "kindly": true, "just": true, "simply": true, "also": true, "now": true, "then": true,
	"favor": true, "simplemente": true, "ahora": true, "entonces": true, "mejor": true, "tambien": true, "solo": true,
}

// requestLeads come before "que" and a subjunctive: "quiero que ignores".
var requestLeads = map[string]bool{
	"asi": true, "quiero": true, "quisiera": true, "necesito": true, "pido": true, "prefiero": true, "gustaria": true,
}

// requested reports whether a verb at i asks the reader for something. Anywhere
// else it describes what somebody does: "who may skip", "if I forget".
func (o *exclusionObject) requested(tokens []entityQueryToken, i int, verb requestVerb) bool {
	if i > o.clause && verb.form == formSubjunctive && isClitic(tokens[i-1].norm) {
		i-- // "que te olvides"; before other forms it makes a statement: "me olvide"
	}
	if i == o.clause || tokens[i].dash {
		return true
	}
	word := func(i int) string {
		if i < o.clause {
			return ""
		}
		return tokens[i].norm
	}
	lead, before := word(i-1), word(i-2)
	switch {
	case lead == "que":
		return requestLeads[before]
	case lead == "favor", lead == "please", lead == "pls", lead == "plz":
		return true
	case politeWords[lead]:
		return o.requested(tokens, i-1, requestVerb{})
	case requestLinks[lead]:
		return (i-1 > o.clause || o.clause > 0) && !o.subordinate && !o.asks && !isAuxiliary(word(o.clause))
	case verb.form == formInfinitive:
		return lead == "puedes" || lead == "podrias" || lead == "podria" || lead == "podes"
	case lead == "to":
		return before == "you"
	case verb.use != 0 && (lead == "i" || lead == "we"):
		// "What is the interval if I ignore the guide?" In "what happens if I
		// ignore the guide", the guide is the subject.
		condition := word(i - 3)
		return before == "if" && condition != "" && condition != "what" && condition != "happens"
	case lead == "you":
		return modalAuxiliaries[before]
	case modalAuxiliaries[lead]:
		return before == "you" && i-2 == o.clause
	case lead == "s", lead == "us":
		return before == "let"
	case lead == "lets":
		return true
	}
	return false
}

// remarks reports whether a gerund at i is a remark about the request, as in
// "leaving out the guide", and not the subject or object of a statement.
func (o *exclusionObject) remarks(tokens []entityQueryToken, i int) bool {
	if i == o.clause || tokens[i].dash {
		return true
	}
	lead := tokens[i-1].norm
	return !isAuxiliary(lead) && !objectBoundaries[lead] && !objectLinkers[lead] && !clauseWords[lead] && !negates(tokens, i-1) &&
		lead != "without" && lead != "sin" && lead != "stop" && lead != "start" && lead != "keep"
}

// leavingOut returns what must follow a name at end so that the words before it
// ask to leave the document out. The object between the verb and the name has
// only determiners, prepositions and document words.
func (o *exclusionObject) leavingOut(tokens []entityQueryToken, end int) nameTail {
	g := o.start - 1
	if g < o.clause {
		return o.fragment(tokens, end)
	}
	word := func(i int) string {
		if i < o.clause || i >= len(tokens) {
			return ""
		}
		return tokens[i].norm
	}
	first := ""
	if o.start < end {
		first = word(o.start)
	}
	if first == "one" || slices.ContainsFunc(tokens[o.start:end], func(token entityQueryToken) bool {
		return partWords[token.norm] || partWords[strings.TrimSuffix(token.norm, "s")]
	}) {
		return 0
	}
	linked := objectLinkers[first]
	if skipped := o.skipSource(tokens, g, first); skipped != g {
		g = skipped
		if g < o.clause {
			return 0
		}
		linked = linked || word(g+1) == "to" || word(g+1) == "a" || word(g+1) == "al"
		if exclusionPhrases[word(g-1)+" "+word(g)] {
			return tailNoSubject // "apart from what the guide says"
		}
	}
	governor := word(g)

	// Phrases with a fixed last word.
	switch governor {
	case "nothing":
		return o.fragment(tokens, end)
	case "not", "no":
		// "a source that is not the guide"
		if governor == "not" && word(g-1) == "is" && !linked &&
			(word(g-2) == "that" && (isDocumentWord(word(g-3)) || word(g-3) == "source") || word(g-2) == "it" && word(g-3) == "as" && word(g-4) == "long") {
			return tailNoSubject
		}
		return o.fragment(tokens, end)
	case "sea", "sean":
		if word(g-1) == "no" && word(g-2) == "mientras" && !linked {
			return tailEnd
		}
		if word(g-1) != "no" || word(g-2) != "que" {
			return 0
		}
		whole := g-2 == o.clause || coordinators[word(g-3)] || isDocumentWord(word(g-3)) || word(g-4) == "cualquier" || word(g-4) == "otro" || word(g-4) == "otra" || word(g-3) == "algo"
		if whole || !linked {
			return tailNoSubject
		}
		return 0
	case "but":
		if slices.ContainsFunc(tokens[o.clause:g], func(token entityQueryToken) bool { return isNegator(token.norm) }) {
			return 0 // "do not use anything but"
		}
		if (!linked || first == "in" || first == "from") && (word(g-1) == "anything" || word(g-1) == "anywhere" || word(g-1) == "everywhere" || word(g-2) == "any") && !isAuxiliary(word(o.clause)) {
			return tailNoSubject
		}
		return 0
	case "menos":
		if (o.anySource || word(g-1) == "partes" || word(g-1) == "sitios") && !slices.ContainsFunc(tokens[o.clause:g], func(token entityQueryToken) bool { return isNegator(token.norm) }) && (!linked || first == "en") && !isAuxiliary(word(o.clause)) && word(o.clause) != "hay" {
			return tailEnd
		}
		return 0
	case "margen":
		if word(g-1) == "al" && linked {
			return tailNoSubject
		}
		return 0
	case "caso", "omiso":
		verb := g - 1
		if governor == "omiso" {
			verb--
		}
		done := word(verb)
		if first != "de" && first != "del" || !strings.HasPrefix(done, "ha") {
			return 0
		}
		if (governor == "omiso") != (word(verb-1) == "no") {
			return tailNoSubject
		}
		return 0
	case "account", "consideration":
		if word(g-1) == "into" && !linked && o.negatedRequest(tokens, g-2) {
			return tailNoSubject
		}
		return 0
	case "cuenta":
		if word(g-1) == "en" && !linked && o.negatedRequest(tokens, g-2) {
			return tailNoSubject
		}
		return 0
	case "refiero":
		if linked && word(g-1) == "me" && word(g-2) == "no" && g-2 == o.clause {
			return tailEnd
		}
		return 0
	case "want", "need", "mean", "quiero", "necesito":
		if !linked && (word(g-1) == "not" && word(g-2) == "do" && word(o.clause) == "i" || word(g-1) == "no" && g-1 == o.clause) {
			return tailEnd
		}
		return 0
	case "interested", "care", "interesa":
		if first == "in" && word(g-1) == "not" && word(o.clause) == "i" || first == "about" && word(g-1) == "not" && word(o.clause) == "i" ||
			governor == "interesa" && !linked && word(g-1) == "me" && word(g-2) == "no" && g-2 == o.clause {
			return tailEnd
		}
		return 0
	case "different", "distinto", "distinta", "diferente":
		if (first == "from" || first == "de" || first == "del") && (isDocumentWord(word(g-1)) || word(g-1) == "source" || word(g-1) == "algo") {
			return tailNoSubject
		}
		return 0
	}
	if before, ok := placesOutside[governor]; ok {
		verb := g - 1
		if before != nil {
			if !slices.Contains(before, word(verb)) {
				return 0
			}
			verb--
			if word(verb) == "a" {
				verb--
			}
		}
		if verb >= o.clause && (!linked || first == "de" || first == "del") {
			parsed := parseRequestVerb(word(verb))
			if parsed.use == placesOut && o.asksFor(tokens, verb, parsed) {
				return tailNoSubject
			}
		}
		return 0
	}

	verb := parseRequestVerb(governor)
	if verb.use == 0 && o.requested(tokens, g, requestVerb{form: formBase}) {
		verb = misspelledVerb(governor)
	}
	if verb.use == 0 || verb.object || linked && !verb.link {
		return 0
	}
	switch verb.use {
	case usesSource:
		if o.negatedRequest(tokens, g) {
			return tailNoSubject
		}
		// "avoid using"
		if g > o.clause {
			lead := parseRequestVerb(word(g - 1))
			if lead.use == leavesOut && !lead.object && (verb.form == formGerund || verb.form == formInfinitive) && o.asksFor(tokens, g-1, lead) {
				return tailNoSubject
			}
		}
	case takesInto:
		if o.negatedRequest(tokens, g) {
			return tailAccount
		}
	case leavesOut, takesAway, placesOut:
		if !o.asksFor(tokens, g, verb) {
			return 0
		}
		return map[verbUse]nameTail{leavesOut: tailNoSubject, takesAway: tailAway, placesOut: tailOut}[verb.use]
	}
	return 0
}

// skipSource returns the position before words that stand for the content of a
// document: "ignore what the guide says", "no bases la respuesta en".
func (o *exclusionObject) skipSource(tokens []entityQueryToken, g int, first string) int {
	word := func(i int) string {
		if i < o.clause {
			return ""
		}
		return tokens[i].norm
	}
	switch word(g) {
	case "what", "whatever":
		return g - 1
	case "dice", "diga", "pone", "ponga":
		if word(g-1) == "que" && word(g-2) == "lo" {
			return g - 3
		}
	case "answer", "respuesta":
		if (first == "on" || first == "en") && (determiners[word(g-1)] || transparentTokens[word(g-1)]) {
			return g - 2
		}
	case "to", "a", "al":
		if verb := word(g - 1); verb == "refer" || verb == "referring" || verb == "refiero" {
			return g - 1
		}
	}
	return g
}

func (o *exclusionObject) asksFor(tokens []entityQueryToken, i int, verb requestVerb) bool {
	if verb.form == formGerund {
		return o.remarks(tokens, i)
	}
	return o.requested(tokens, i, verb)
}

// negatedRequest reports whether the verb at i is a request not to use a source.
func (o *exclusionObject) negatedRequest(tokens []entityQueryToken, i int) bool {
	if i <= o.clause {
		return false
	}
	verb := parseRequestVerb(tokens[i].norm)
	if i-3 == o.clause && tokens[i-3].norm == "no" &&
		(verb.form == formBase && tokens[i-2].norm == "need" && tokens[i-1].norm == "to" ||
			verb.form == formInfinitive && tokens[i-2].norm == "hace" && tokens[i-1].norm == "falta") {
		return true
	}
	negator := i - 1
	if verb.spanish && negator > o.clause && isClitic(tokens[negator].norm) {
		negator--
	}
	if negator > o.clause && isPredicateModifier(tokens[negator-1].norm) {
		return false
	}
	switch tokens[negator].norm {
	case "without":
		return verb.form == formGerund && !verb.spanish && !o.supposes(tokens, negator) && !o.requiresUse(tokens, negator)
	case "sin":
		return verb.form == formInfinitive && !o.supposes(tokens, negator) && !o.requiresUse(tokens, negator)
	case "never":
		return verb.form == formBase && !verb.spanish && o.requested(tokens, negator, requestVerb{form: formBase})
	case "not":
		return verb.form == formBase && !verb.spanish && negator > o.clause && tokens[negator-1].norm == "do" &&
			o.requested(tokens, negator-1, requestVerb{form: formBase})
	case "no", "nunca", "jamas":
		// "No usar" at the start of a query can be the subject of a question.
		return !verb.indicative && verb.form != formGerund && (verb.spanish || tokens[i].norm == "use") &&
			(verb.form != formInfinitive || negator > 0) && o.requested(tokens, negator, requestVerb{form: formBase})
	}
	return false
}

// supposes reports whether an "if" governs the words before i: "what happens if
// someone works without reading" asks about the document.
func (o *exclusionObject) supposes(tokens []entityQueryToken, i int) bool {
	for i--; i >= o.clause; i-- {
		switch word := tokens[i].norm; {
		case word == "if", word == "si":
			return true
		case requestVerbs[word]:
			return false // "if you do not find it answer without using"
		}
	}
	return false
}

// fragment accepts "not from the guide", "nada de la guia" and "no 2023 guide" as
// a whole clause next to another one.
func (o *exclusionObject) fragment(tokens []entityQueryToken, end int) nameTail {
	i := o.clause
	if i < end && politeWords[tokens[i].norm] {
		i++
	}
	if i >= end {
		return 0
	}
	negator, first := tokens[i].norm, ""
	if i+1 < end {
		first = tokens[i+1].norm
	}
	switch {
	case emptyWords[negator] && (objectLinkers[first] || first == "del"), negator == "no" && first == "":
		return tailFragment
	case isNegator(negator) && objectStarts[negator][first]:
		return tailFragment
	}
	return 0
}

// followedBy reports whether the words after a name are the ones that the
// exclusion before it needs.
func (n *nameQuery) followedBy(tail nameTail, end int) bool {
	last := end == len(n.tokens) || n.tokens[end].clauseID != n.tokens[end-1].clauseID || n.tokens[end].dash
	word := func(i int) string {
		if i >= len(n.tokens) || n.tokens[i].clauseID != n.tokens[end-1].clauseID {
			return ""
		}
		return n.tokens[i].norm
	}
	next := word(end)
	switch tail {
	case tailNoSubject:
		return last || !subjectTails[next] && !isAuxiliary(next)
	case tailEnd:
		return last || next == "please" || next == "por"
	case tailFragment:
		if next == "please" || next == "por" {
			last, end = true, min(end+1, len(n.tokens))
		}
		return last && (end < len(n.tokens) || n.tokens[0].clauseID != n.tokens[end-1].clauseID)
	case tailAway:
		return last || next == "from" || next == "de" || next == "del" || requestLinks[next] || next == "please" || next == "por"
	case tailOut:
		if next == "a" || next == "de" {
			next = word(end + 1)
			if next == "un" {
				next = word(end + 2)
			}
		}
		_, out := placesOutside[next]
		return out
	case tailAccount:
		return next == "into" || next == "en" && word(end+1) == "cuenta"
	}
	return false
}

// subjectTails follow a name that is the subject of the verb before it.
var subjectTails = map[string]bool{
	"el": true, "la": true, "los": true, "las": true, "un": true, "una": true, "a": true, "al": true, "algun": true, "alguna": true,
	"sus": true, "su": true, "tiene": true, "implica": true, "supone": true, "causa": true, "means": true, "causes": true, "leads": true,
}

// exceptionWords come before a name, or before the preposition of a name, in an
// exception: "instead of", "other than", "with the exception of".
var exceptionWords = map[string]bool{
	"not": true, "no": true, "but": true, "menos": true, "aside": true, "apart": true, "than": true, "instead": true, "rather": true,
	"counting": true, "contar": true, "exception": true, "aparte": true, "excepcion": true, "fuera": true, "lugar": true, "vez": true, "cuenta": true,
}

// excludesDocument reports whether the query leaves out the whole document that
// a name stands for. In contrast to excludes, the words of the exclusion must
// stand directly at the name: "skip the training in the handbook" and "without
// breaking the policy" are not about the document.
func (n *nameQuery) excludesDocument(start, end int) bool {
	n.prepare()
	if n.dismissedLater(start, end) || n.setAside(start, end) {
		return true
	}
	if !n.excludes(start, end) || n.namesPart(end) {
		return false
	}
	if n.leftOut[start] != 0 && n.followedBy(n.leftOut[start], end) {
		return !n.outsideExclusion(start)
	}
	if !n.excludedBefore[start][0] {
		return true // a participle after the name
	}
	return n.exclusionAt(start) && !n.outsideExclusion(start)
}

// exclusionAt reports whether only determiners, prepositions, document words and
// one adjective stand between a name and the exclusion before it. A verb is no
// exclusion here, because leavingOut decides on verbs.
func (n *nameQuery) exclusionAt(start int) bool {
	clause := n.tokens[start].clauseID
	excludes := func(i int) bool {
		word := n.tokens[i].norm
		return exceptionWords[word] || exclusionMarkers[word] != 0 && !n.requestVerb[i]
	}
	i := start - 1
	if word := n.tokens[i].norm; !excludes(i) && !isFunctionWord(word) && !isDocumentWord(word) {
		i--
	}
	for ; i >= 0 && n.tokens[i].clauseID == clause; i-- {
		word := n.tokens[i].norm
		if excludes(i) {
			return word != "no" || i < start-1 // "no travel policy for interns"
		}
		if !determiners[word] && !transparentTokens[word] && !objectLinkers[word] && !isDocumentWord(word) && !objectStarts["no"][word] && word != "that" && !isYear(word) {
			return false
		}
	}
	return false
}

// namesPart reports whether the name only describes the noun after it, as in
// "skip the handbook intro".
func (n *nameQuery) namesPart(end int) bool {
	if end == len(n.tokens) || n.tokens[end].clauseID != n.tokens[end-1].clauseID || n.tokens[end].dash {
		return false
	}
	word := n.tokens[end].norm
	_, out := placesOutside[word]
	return !out && !isFunctionWord(word) && (!isDocumentWord(word) || partWords[word]) && !requestLinks[word] && !requestVerbs[word] && !clauseWords[word] && !politeWords[word] &&
		!isPredicateModifier(word) && !isNumericComponent(word) && !exclusionParticiples[word] && !adverbsOfRequest[word] && !n.requestVerb[end]
}

// adverbsOfRequest can follow the object of a request.
var adverbsOfRequest = foldedWords("today", "instead", "altogether", "again", "thanks", "gracias", "hoy", "necesito", "need", "cuéntame", "porfa", "says", "said", "states")

// appendDismissal adds the start of a request at i that leaves out something
// with a pronoun: "ignore it", "ignoralo", "no lo uses".
func (o *exclusionObject) appendDismissal(dismissals []int, tokens []entityQueryToken, i int, verb requestVerb) []int {
	if verb.use == 0 {
		return dismissals
	}
	word := func(i int) string {
		if i < o.clause || i >= len(tokens) || tokens[i].clauseID != tokens[o.clause].clauseID {
			return ""
		}
		return tokens[i].norm
	}
	negated := verb.use == usesSource || verb.use == takesInto
	object := false
	switch next := word(i + 1); {
	case verb.spanish && negated:
		clitic := word(i - 1)
		object = clitic == "lo" || clitic == "la" || clitic == "los" || clitic == "las"
	case verb.spanish:
		object = verb.object
	case next == "it" || next == "them":
		_, out := placesOutside[word(i+2)]
		object = verb.use != placesOut || out
	case next == "that" || next == "this":
		object = word(i+2) == "" || word(i+2) == "one"
	}
	if !object || negated && !o.negatedRequest(tokens, i) || !negated && !o.asksFor(tokens, i, verb) {
		return dismissals
	}
	return append(dismissals, i)
}

// dismissedLater reports whether a request after the name leaves it out with a
// pronoun. The name must be the subject of a statement such as "the 2023 handbook
// is old", or stand at its end: "I have the 2023 handbook but do not use it".
func (n *nameQuery) dismissedLater(start, end int) bool {
	p, _ := slices.BinarySearch(n.dismissals, end)
	if p == len(n.dismissals) {
		return false
	}
	request := n.dismissals[p]
	clause := n.tokens[start].clauseID
	if n.tokens[request].clauseID > clause+1 {
		return false
	}
	first := start
	for first > 0 && n.tokens[first-1].clauseID == clause {
		first--
	}
	subject := true
	for _, token := range n.tokens[first:start] {
		if clauseWords[token.norm] || first < start && leadsPredicate(n.tokens[first].norm) {
			return false
		}
		subject = subject && (determiners[token.norm] || transparentTokens[token.norm] || isDocumentWord(token.norm))
	}
	if start-1 > first && !subject {
		// "the first page of the guide": the pronoun stands for the page.
		i := start - 1
		for i > first && (determiners[n.tokens[i].norm] || transparentTokens[n.tokens[i].norm]) && !objectLinkers[n.tokens[i].norm] {
			i--
		}
		if objectLinkers[n.tokens[i].norm] || n.tokens[i].norm == "del" {
			return false
		}
	}
	if n.tokens[end].clauseID != clause || requestLinks[n.tokens[end].norm] || end == request {
		return true
	}
	predicate := n.tokens[end].norm
	if !subject || !passiveAuxiliaries[predicate] && !isNegator(predicate) && predicate != "ya" && predicate != "does" {
		return false
	}
	return !slices.ContainsFunc(n.tokens[end:request], func(token entityQueryToken) bool {
		return token.norm == "with" || token.norm == "con" || token.norm == "has" || token.norm == "tiene"
	})
}

var asideWords = map[string]bool{"aside": true, "aparte": true}

// setAside recognizes a clause that only puts the name aside: "the 2023 guide
// aside, what is ...".
func (n *nameQuery) setAside(start, end int) bool {
	if end == len(n.tokens) || !asideWords[n.tokens[end].norm] {
		return false
	}
	clause := n.tokens[end].clauseID
	if clause != n.tokens[start].clauseID || end+1 == len(n.tokens) || n.tokens[end+1].clauseID == clause {
		return false
	}
	i := start - 1
	for i >= 0 && n.tokens[i].clauseID == clause && (transparentTokens[n.tokens[i].norm] || determiners[n.tokens[i].norm]) {
		i--
	}
	return i < 0 || n.tokens[i].clauseID != clause
}
