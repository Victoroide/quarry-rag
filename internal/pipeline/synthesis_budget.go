package pipeline

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/textutil"
	"github.com/clipperhouse/uax29/v2/graphemes"
)

type synthesisPromptBuilder struct {
	question         string
	includeCitations bool
	boundary         string
	guardrail        bool
	modelID          string
	maxTokens        int
	evidenceCheck    func(context.Context, []domain.ScoredChunk) error
}

func (b synthesisPromptBuilder) build(chunks []domain.ScoredChunk, truncated []bool) (req llm.Request, system, prompt string) {
	system, parts := buildSynthesisPrompt(b.question, chunks, truncated, b.boundary)
	if b.includeCitations {
		system += "\n" + synthesisCitationInstruction
	}
	prompt = strings.Join(parts[:], "")
	content := synthesisMessageContent(parts, prompt, b.guardrail)
	req = llm.Request{
		Model:       b.modelID,
		System:      system,
		Messages:    []llm.Message{{Role: "user", Content: content}},
		Temperature: 0.2,
		MaxTokens:   b.maxTokens,
	}
	return req, system, prompt
}

type strictBudgetOutcome struct {
	chunks    []domain.ScoredChunk
	truncated []bool
	request   llm.Request
	system    string
	prompt    string
	count     llm.CountResult
}

func translatePipelineCountError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, domain.ErrEvidenceCheck) {
		return err
	}
	switch {
	case errors.Is(err, llm.ErrUnsupportedProfile),
		errors.Is(err, llm.ErrUnsupportedRegion),
		errors.Is(err, llm.ErrUnsupportedInputShape):
		return fmt.Errorf("%w: %w", ErrSynthesisProfileUnsupported, err)
	case errors.Is(err, llm.ErrProviderCountFailed),
		errors.Is(err, llm.ErrInvalidTokenCount),
		errors.Is(err, llm.ErrCountAttemptsExceeded):
		return fmt.Errorf("%w: %w", ErrSynthesisCountFailed, err)
	default:
		return fmt.Errorf("%w: %w", ErrSynthesisCountFailed, err)
	}
}

func resolveReservedOutput(profile llm.ModelProfile, requested int) (int, error) {
	reserved := requested
	if reserved <= 0 {
		reserved = profile.OutputReserve
	}
	if profile.OutputReserve > reserved {
		reserved = profile.OutputReserve
	}
	if reserved <= 0 {
		reserved = llm.DefaultMaxTokens
	}
	if profile.MaxOutputTokens > 0 && reserved > profile.MaxOutputTokens {
		return 0, fmt.Errorf("%w: output reserve %d exceeds model max %d", ErrSynthesisProfileUnsupported, reserved, profile.MaxOutputTokens)
	}
	return reserved, nil
}

func budgetStrictSynthesisInput(
	ctx context.Context,
	amb *llm.Ambassador,
	cfg *config.Config,
	builder synthesisPromptBuilder,
	profile llm.ModelProfile,
	inputBudget int,
	chunks []domain.ScoredChunk,
	truncated []bool,
) (strictBudgetOutcome, error) {
	if !profile.IsRemote() {
		return budgetLocalStrictInput(ctx, amb, cfg, builder, inputBudget, chunks, truncated)
	}
	return budgetRemoteStrictInput(ctx, amb, cfg, builder, inputBudget, chunks, truncated)
}

func (b synthesisPromptBuilder) disclosureContext(ctx context.Context, chunks []domain.ScoredChunk) context.Context {
	if b.evidenceCheck == nil {
		return ctx
	}
	return domain.WithEvidenceCheck(ctx, func(ctx context.Context) error { return b.evidenceCheck(ctx, chunks) })
}

func (b synthesisPromptBuilder) measure(
	ctx context.Context, amb *llm.Ambassador, cfg *config.Config, budget *llm.CountBudget,
	chunks []domain.ScoredChunk, truncated []bool,
) (strictBudgetOutcome, error) {
	if err := ctx.Err(); err != nil {
		return strictBudgetOutcome{}, err
	}
	req, system, prompt := b.build(chunks, truncated)
	if budget != nil && len(chunks) != 0 {
		ctx = b.disclosureContext(ctx, chunks)
		if err := domain.CheckEvidenceBeforeSend(ctx); err != nil {
			return strictBudgetOutcome{}, err
		}
	}
	count, err := amb.CountInput(ctx, cfg, req, budget)
	if err != nil {
		return strictBudgetOutcome{}, translatePipelineCountError(err)
	}
	return strictBudgetOutcome{chunks, truncated, req, system, prompt, count}, nil
}

func budgetLocalStrictInput(
	ctx context.Context,
	amb *llm.Ambassador,
	cfg *config.Config,
	builder synthesisPromptBuilder,
	inputBudget int,
	chunks []domain.ScoredChunk,
	truncated []bool,
) (strictBudgetOutcome, error) {
	// Every trial repeats the start of the full request, so count that part once.
	ctx = llm.WithCountReuse(ctx)
	measure := func(chunks []domain.ScoredChunk, cuts []bool) (strictBudgetOutcome, error) {
		return builder.measure(ctx, amb, cfg, nil, chunks, cuts)
	}
	full, err := measure(chunks, truncated)
	if err != nil || full.count.InputTokens <= inputBudget {
		return full, err
	}
	base, err := measure(nil, nil)
	if err != nil {
		return strictBudgetOutcome{}, err
	}
	if base.count.InputTokens > inputBudget {
		return strictBudgetOutcome{}, baseInputTooLarge(base.count.InputTokens, inputBudget)
	}

	best := base
	lo, hi := 0, len(chunks)-1
	for lo < hi {
		mid := (lo + hi + 1) / 2
		trial, err := measure(chunks[:mid], truncated[:mid])
		if err != nil {
			return strictBudgetOutcome{}, err
		}
		if trial.count.InputTokens <= inputBudget {
			lo, best = mid, trial
		} else {
			hi = mid - 1
		}
	}
	candidate := chunks[lo]
	runes := []rune(candidate.Chunk.Text)
	text := string(runes)
	numbers := findNumbers(text)
	byteEnds := make([]int, len(runes)+1)
	for i, r := range runes {
		byteEnds[i+1] = byteEnds[i] + utf8.RuneLen(r)
	}
	trialChunks := slices.Concat(chunks[:lo], []domain.ScoredChunk{candidate})
	trialCuts := append(slices.Clone(truncated[:lo]), true)
	longest := 0
	tried := make(map[string]bool)
	testCut := func(n int) (bool, error) {
		body, ok := cleanExcerptCut(text, numbers, byteEnds[n], lo > 0)
		if !ok {
			return false, nil
		}
		if fits, seen := tried[body]; seen {
			return fits, nil
		}
		trialChunks[lo].Chunk.Text = body
		trial, err := measure(trialChunks, trialCuts)
		if err != nil {
			return false, err
		}
		fits := trial.count.InputTokens <= inputBudget
		tried[body] = fits
		if fits && len(body) > longest {
			longest = len(body)
			trial.chunks = slices.Clone(trialChunks)
			best = trial
		}
		return fits, nil
	}

	// Only search prefixes long enough to yield a clean cut. An ineligible
	// short prefix says nothing about the measured size of a longer one.
	firstEligible := sort.Search(len(runes), func(n int) bool {
		_, ok := cleanExcerptCut(text, numbers, byteEnds[n], lo > 0)
		return ok
	})
	// Bisection locates the approximate cut. Byte-pair merges make
	// adjacent UTF-8 prefixes nonmonotone, so check the neighborhood as
	// well as the shortest prefixes when no whole excerpt fits.
	left, right := firstEligible-1, len(runes)-1
	for left < right {
		mid := (left + right + 1) / 2
		fits, err := testCut(mid)
		if err != nil {
			return strictBudgetOutcome{}, err
		}
		if fits {
			left = mid
		} else {
			right = mid - 1
		}
	}
	const mergeNeighborhood = 8
	for n := min(len(runes)-1, left+mergeNeighborhood); n > left; n-- {
		if fits, err := testCut(n); err != nil {
			return strictBudgetOutcome{}, err
		} else if fits {
			break
		}
	}
	if len(best.chunks) == 0 {
		// The verified vocabulary has no mergeable token longer than 128 bytes.
		// A short fit may lie on the far side of an overflowing rune prefix.
		for n := left + mergeNeighborhood + 1; n <= min(len(runes)-1, 128); n++ {
			if _, err := testCut(n); err != nil {
				return strictBudgetOutcome{}, err
			}
		}
	}
	if len(best.chunks) == 0 {
		return strictBudgetOutcome{}, fmt.Errorf("%w: no excerpt fits remaining budget", ErrSynthesisInputTooLarge)
	}
	return best, nil
}

func budgetRemoteStrictInput(
	ctx context.Context,
	amb *llm.Ambassador,
	cfg *config.Config,
	builder synthesisPromptBuilder,
	inputBudget int,
	chunks []domain.ScoredChunk,
	truncated []bool,
) (strictBudgetOutcome, error) {
	budget := llm.NewCountBudget(llm.MaxRemoteCountAttempts)
	measure := func(chunks []domain.ScoredChunk, cuts []bool) (strictBudgetOutcome, error) {
		return builder.measure(ctx, amb, cfg, budget, chunks, cuts)
	}

	full, err := measure(chunks, truncated)
	if err != nil || full.count.InputTokens <= inputBudget {
		return full, err
	}
	if len(chunks) == 0 {
		return strictBudgetOutcome{}, baseInputTooLarge(full.count.InputTokens, inputBudget)
	}
	minimal, minimalCuts := minimumEvidence(chunks, truncated)
	if len(minimal) == 0 {
		return strictBudgetOutcome{}, fmt.Errorf("%w: no excerpt fits remaining budget", ErrSynthesisInputTooLarge)
	}
	if budget.Remaining() == 0 {
		return strictBudgetOutcome{}, verificationExhausted()
	}
	if sameExcerptBodies(minimal, chunks) {
		base, baseErr := measure(nil, nil)
		if baseErr != nil {
			return strictBudgetOutcome{}, baseErr
		}
		if base.count.InputTokens > inputBudget {
			return strictBudgetOutcome{}, baseInputTooLarge(base.count.InputTokens, inputBudget)
		}
		return strictBudgetOutcome{}, fmt.Errorf("%w: the smallest excerpt exceeds the remaining budget", ErrSynthesisInputTooLarge)
	}

	if budget.Remaining() == 1 {
		trial, trialErr := measure(minimal, minimalCuts)
		if trialErr != nil || trial.count.InputTokens <= inputBudget {
			return trial, trialErr
		}
		return strictBudgetOutcome{}, verificationExhausted()
	}

	wrapperWeight, weights, fullWeight := measureExcerptWeights(builder.boundary, chunks)
	ratio := float64(inputBudget) / float64(full.count.InputTokens)
	// Aggregate density can underestimate the leading excerpts. Confirm a
	// conservative prefix first and keep it if an expansion fails to fit.
	target := int(float64(fullWeight) * min(0.5, ratio*0.75))
	candidate, cuts, usedWeight := selectExcerptsByWeight(chunks, truncated, wrapperWeight, weights, target)
	if len(candidate) == 0 {
		candidate, cuts = minimal, minimalCuts
	}
	fallback, err := measure(candidate, cuts)
	if err != nil {
		return strictBudgetOutcome{}, err
	}
	if fallback.count.InputTokens <= inputBudget {
		if budget.Remaining() == 0 || usedWeight == 0 {
			return fallback, nil
		}
		deltaWeight := fullWeight - usedWeight
		deltaTokens := full.count.InputTokens - fallback.count.InputTokens
		target = usedWeight + int(float64(deltaWeight)*float64(inputBudget-fallback.count.InputTokens)/float64(deltaTokens))
		expanded, expandedCuts, _ := selectExcerptsByWeight(chunks, truncated, wrapperWeight, weights, target)
		if sameExcerptBodies(candidate, expanded) || len(expanded) < len(candidate) {
			return fallback, nil
		}
		trial, trialErr := measure(expanded, expandedCuts)
		if trialErr != nil {
			return strictBudgetOutcome{}, trialErr
		}
		if trial.count.InputTokens <= inputBudget {
			return trial, nil
		}
		return fallback, nil
	}
	if budget.Remaining() == 0 {
		return strictBudgetOutcome{}, verificationExhausted()
	}
	if !sameExcerptBodies(candidate, minimal) {
		trial, trialErr := measure(minimal, minimalCuts)
		if trialErr != nil || trial.count.InputTokens <= inputBudget {
			return trial, trialErr
		}
		return strictBudgetOutcome{}, verificationExhausted()
	}

	base, err := measure(nil, nil)
	if err != nil {
		return strictBudgetOutcome{}, err
	}
	if base.count.InputTokens > inputBudget {
		return strictBudgetOutcome{}, baseInputTooLarge(base.count.InputTokens, inputBudget)
	}
	return strictBudgetOutcome{}, verificationExhausted()
}

func minimumEvidence(chunks []domain.ScoredChunk, truncated []bool) (evidence []domain.ScoredChunk, cuts []bool) {
	for i, chunk := range chunks {
		body := strings.TrimLeftFunc(chunk.Chunk.Text, unicode.IsSpace)
		if body != "" {
			_, width := utf8.DecodeRuneInString(body)
			if number := numberPattern.FindStringIndex(body); len(number) == 2 && number[0] == 0 {
				width = number[1]
			}
			cut := truncated[i] || width < len(chunk.Chunk.Text)
			chunk.Chunk.Text = body[:width]
			return []domain.ScoredChunk{chunk}, []bool{cut}
		}
	}
	return nil, nil
}

func baseInputTooLarge(count, limit int) error {
	return fmt.Errorf("%w: base request requires %d tokens, budget is %d", ErrSynthesisInputTooLarge, count, limit)
}

func verificationExhausted() error {
	return fmt.Errorf("%w: %w", ErrSynthesisCountFailed, llm.ErrCountAttemptsExceeded)
}

// cleanExcerptCut shortens text to at most limit bytes. It prefers the end of a
// sentence or line, then white space, and cuts elsewhere only without prior
// excerpts, but not inside a character. The numbers are those of text.
func cleanExcerptCut(text string, numbers numberSpans, limit int, hasPriorExcerpts bool) (string, bool) {
	if end := lastExcerptEnd(text, limit); chunker.EstimateTokens(text[:end]) >= 64 {
		return text[:end], true
	}
	ws := strings.LastIndexFunc(text[:limit], unicode.IsSpace)
	for ws > 0 {
		start := numbers.before(ws)
		if start == ws {
			break
		}
		ws = strings.LastIndexFunc(text[:start], unicode.IsSpace)
	}
	if ws > 0 {
		if trimmed := strings.TrimRightFunc(text[:ws], unicode.IsSpace); chunker.EstimateTokens(trimmed) >= 64 {
			return trimmed, true
		}
	}
	if body := text[:characterStart(text, numbers.before(limit))]; !hasPriorExcerpts && strings.TrimSpace(body) != "" {
		return body, true
	}
	return "", false
}

// characterStart moves a cut that falls inside a character, as a reader sees it, to its
// start. A vowel sign or a tone mark is a code point of its own in many scripts. The
// first character is cut if it alone passes the limit.
func characterStart(text string, cut int) int {
	start := 0
	for characters := graphemes.FromString(text); characters.Next() && characters.End() <= cut; {
		start = characters.End()
	}
	if start == 0 {
		return cut
	}
	return start
}

// lastExcerptEnd returns the offset after the last sentence or line of text
// that ends within limit bytes, or zero. It reads past the limit, because only
// the next characters tell a decimal point from the end of a sentence.
func lastExcerptEnd(text string, limit int) int {
	for pos := limit; pos > 0; {
		r, size := utf8.DecodeLastRuneInString(text[:pos])
		if r == '\n' {
			return pos
		}
		pos -= size
		if end, ok := sentenceEnd(text, pos); ok && end <= limit && !listLabel(text[:pos]) {
			return end
		}
	}
	return 0
}

// listLabel reports whether text ends in the number or letter of a list item,
// whose period starts the item instead of ending a sentence.
func listLabel(text string) bool {
	head := strings.TrimRightFunc(text, unicode.IsDigit)
	number := len(head) < len(text)
	if !number {
		last, size := utf8.DecodeLastRuneInString(text)
		if !unicode.IsLetter(last) {
			return false
		}
		head = text[:len(text)-size]
	}
	lead := strings.TrimRightFunc(head, func(r rune) bool { return horizontalSpace(r) || strings.ContainsRune("*_>#", r) })
	before, _ := utf8.DecodeLastRuneInString(lead)
	if lead == "" || before == '\n' || before == '\r' {
		return true
	}
	return number && len(lead) < len(head) && (before == ':' || before == '：' || textutil.IsSentenceTerminal(before))
}

// numberPattern matches digits joined by single separators, an exponent or
// grouping spaces, such as 2.5, 1 250 000, 12:30, 2026-12-23 and 1.5e-10.
var numberPattern = regexp.MustCompile(`\p{Nd}+(?:(?:[\p{P}\p{S}]|[eE][+\-−]?)\p{Nd}+|\p{Zs}\p{Nd}{3,})*`)

// numberSpans holds the start and end of each number of a text, in order.
type numberSpans [][]int

func findNumbers(text string) numberSpans {
	return numberPattern.FindAllStringIndex(text, -1)
}

// before moves a cut that falls inside a number to the start of the number.
func (s numberSpans) before(cut int) int {
	next := sort.Search(len(s), func(i int) bool { return s[i][1] > cut })
	if next < len(s) && s[next][0] < cut {
		return s[next][0]
	}
	return cut
}

func measureFineWeight(text string) int {
	dense, words, other := 0, 0, 0
	inWord := false
	for _, r := range text {
		isDense := textutil.IsDenseScript(r)
		isWord := !isDense && !unicode.IsSpace(r)
		if isDense {
			dense++
		} else if isWord {
			other++
			if !inWord {
				words++
			}
		}
		inWord = isWord
	}
	return 4*dense + other + words
}

func cutTextToWeight(text string, maxWeight int) string {
	if maxWeight <= 0 {
		return ""
	}
	dense, words, other := 0, 0, 0
	inWord := false
	endByte := 0
	for i, r := range text {
		isDense := textutil.IsDenseScript(r)
		isWord := !isDense && !unicode.IsSpace(r)
		if isDense {
			dense++
		} else if isWord {
			other++
			if !inWord {
				words++
			}
		}
		inWord = isWord
		if 4*dense+other+words > maxWeight {
			break
		}
		endByte = i + utf8.RuneLen(r)
	}
	return text[:endByte]
}

func measureExcerptWeights(boundary string, chunks []domain.ScoredChunk) (wrapperW int, elemW []int, totalExcerptsW int) {
	wrapperSample := fmt.Sprintf("\n<excerpt-%s id=\"%d\">\n\n</excerpt-%s>\n", boundary, len(chunks), boundary)
	wrapperW = max(1, measureFineWeight(wrapperSample))
	elemW = make([]int, len(chunks))
	for i, sc := range chunks {
		w := wrapperW + max(1, measureFineWeight(sc.Chunk.Text))
		elemW[i] = w
		totalExcerptsW += w
	}
	return wrapperW, elemW, totalExcerptsW
}

func selectExcerptsByWeight(chunks []domain.ScoredChunk, truncated []bool, wrapperW int, elemW []int, targetExcerptsW int) (out []domain.ScoredChunk, outTrunc []bool, usedW int) {
	if len(chunks) == 0 || targetExcerptsW <= 0 {
		return nil, nil, 0
	}
	for i, sc := range chunks {
		if usedW+elemW[i] <= targetExcerptsW {
			out = append(out, sc)
			outTrunc = append(outTrunc, truncated[i])
			usedW += elemW[i]
			continue
		}
		remW := targetExcerptsW - usedW
		if remW <= wrapperW {
			break
		}
		availBodyW := remW - wrapperW
		if len(out) > 0 && availBodyW < 64*4 {
			break
		}
		limit := len(cutTextToWeight(sc.Chunk.Text, availBodyW))
		cleanBody, ok := cleanExcerptCut(sc.Chunk.Text, findNumbers(sc.Chunk.Text), limit, len(out) > 0)
		if !ok {
			break
		}
		sc.Chunk.Text = cleanBody
		out = append(out, sc)
		outTrunc = append(outTrunc, true)
		usedW += wrapperW + max(1, measureFineWeight(cleanBody))
		break
	}
	return out, outTrunc, usedW
}

func sameExcerptBodies(a, b []domain.ScoredChunk) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Chunk.Text != b[i].Chunk.Text {
			return false
		}
	}
	return true
}
