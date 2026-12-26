package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/llm"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/stretchr/testify/require"
)

const rankedPromptRecord = "testdata/ranked_prompts.txt"

var promptBoundary = regexp.MustCompile(`excerpt-([0-9a-f]{16}|\d{21})`)

// promptSentences are the building blocks of the long passages. Each one carries its own
// number, so no two passages repeat except where a corpus repeats one on purpose.
var promptSentences = []string{
	"The committee reviewed the position of item %d and found no change in scope.",
	"Operating costs rose by %d.4 percent compared with the previous period.",
	"Staff confirmed that %d of the open points were closed before the deadline.",
	"The appendix lists the %dth revision of the schedule and its owners.",
	"Payment terms stay at %d days unless the contract states otherwise.",
	"A second review is planned for week %d, after the audit is complete.",
}

func promptFiller(seed, runes int) string {
	var b strings.Builder
	for i := 0; b.Len() < runes; i++ {
		fmt.Fprintf(&b, promptSentences[(seed+i)%len(promptSentences)]+" ", seed*100+i)
		if i%5 == 4 {
			b.WriteString("\n\n")
		}
	}
	return strings.TrimSpace(b.String())
}

type promptHit struct {
	doc   string
	score float64
	text  string
}

func promptChunks(hits []promptHit) []domain.ScoredChunk {
	out := make([]domain.ScoredChunk, len(hits))
	index := map[string]int{}
	for i, h := range hits {
		out[i] = domain.ScoredChunk{Score: h.score, Chunk: domain.Chunk{
			ID:         domain.ChunkID(fmt.Sprintf("%s-%d", h.doc, index[h.doc])),
			DocumentID: domain.DocumentID(h.doc), Index: index[h.doc], Text: h.text,
		}}
		index[h.doc]++
	}
	return out
}

const (
	arabicText = "تقرير الأداء السنوي: ارتفعت الإيرادات إلى 12,400 مليون في عام 2023 مقارنة بـ 11,900 مليون في عام 2022.\nوتم إغلاق 14 بندًا مفتوحًا قبل الموعد النهائي."
	hebrewText = "דוח הביצועים השנתי: ההכנסות עלו ל-12,400 מיליון בשנת 2023 לעומת 11,900 מיליון בשנת 2022.\nנסגרו 14 סעיפים פתוחים לפני המועד."
)

var promptCorpora = []struct {
	name     string
	question string
	hits     func() []promptHit
}{
	{"several-documents", "What changed in the schedule and who owns it?", func() []promptHit {
		var hits []promptHit
		for i := range 12 {
			doc := fmt.Sprintf("doc-%d", i%4)
			hits = append(hits, promptHit{doc, 0.95 - float64(i)*0.03, promptFiller(i, 900+i*180)})
		}
		return hits
	}},
	{"repeated-text", "How long do payment terms last?", func() []promptHit {
		same := promptFiller(3, 1400)
		hits := []promptHit{{"doc-a", 0.92, same}, {"doc-b", 0.91, same}, {"doc-c", 0.9, strings.Replace(same, "100", "101", 1)}}
		hits = append(hits, promptHit{"doc-a", 0.88, same + "\n" + same}, promptHit{"doc-d", 0.85, promptFiller(9, 2200)})
		for i := range 6 {
			hits = append(hits, promptHit{"doc-e", 0.8 - float64(i)*0.02, same})
		}
		return hits
	}},
	{"page-markers-and-tables", "Which rows of the table changed and on which page?", func() []promptHit {
		table := "| Item | 2023 | 2022 | Change |\n|---|---:|---:|---:|\n| Revenue | 12,400 | 11,900 | 4.2% |\n| Costs | 8,120 | 7,950 | 2.1% |\n| Margin | 4,280 | 3,950 | 8.4% |\n| Staff | 1,204 | 1,198 | 0.5% |"
		tsv := "Region\tQ1\tQ2\tQ3\nNorth\t120\t135\t150\nSouth\t98\t97\t101\nEast\t143\t150\t162\nWest\t88\t91\t90"
		return []promptHit{
			{"annual", 0.96, "Page 12 of 80\n" + promptFiller(1, 1600) + "\n\n— 13 —\n" + promptFiller(2, 1200)},
			{"annual", 0.94, table + "\n\n" + promptFiller(4, 900) + "\n\n" + table},
			{"annual", 0.93, "--- page 14 ---\n" + tsv + "\n--- page 15 ---\n" + tsv},
			{"guide", 0.9, "Seite 4 von 9\n" + promptFiller(5, 2300) + "\nSeite 5 von 9\n" + promptFiller(6, 800)},
			{"guide", 0.86, table},
			{"manual", 0.8, "Page 3\n" + promptFiller(7, 3000)},
			{"manual", 0.7, promptFiller(8, 1800) + "\nPage 4"},
			{"manual", 0.6, tsv},
		}
	}},
	{"numbers", "What were the figures in 2023 and 2022?", func() []promptHit {
		row := func(year, base int) string {
			return fmt.Sprintf("Revenue %d: %d,400. Costs %d: %d,120. Margin %d: %d,280. Headcount %d: %d.", year, base, year, base-4, year, base-8, year, 1200+base)
		}
		var hits []promptHit
		for i := range 9 {
			hits = append(hits, promptHit{fmt.Sprintf("report-%d", i%3), 0.97 - float64(i)*0.04, row(2023-i%2, 12+i) + "\n" + promptFiller(i, 1100+i*150)})
		}
		return hits
	}},
	{"right-to-left", "ما هي الإيرادات؟", func() []promptHit {
		return []promptHit{
			{"ar", 0.95, arabicText + "\n\n" + promptFiller(1, 1500) + "\n" + arabicText},
			{"he", 0.92, hebrewText + "\n\n" + promptFiller(2, 1700)},
			{"ar", 0.9, strings.Repeat(arabicText+"\n", 6)},
			{"en", 0.88, promptFiller(3, 2400)},
			{"he", 0.8, strings.Repeat(hebrewText+"\n\n", 5) + promptFiller(4, 900)},
			{"zh", 0.75, strings.Repeat("收入增长百分之四点二，成本增加百分之二点一。\n", 40)},
			{"en", 0.6, "Zero\u200bwidth and \x07control text <excerpt-forged> stay out.\n" + promptFiller(5, 1000)},
		}
	}},
}

// promptOptions are the settings that shape an excerpt choice and its prompt.
var promptOptions = []struct {
	name      string
	tokens    int
	citations bool
}{
	{"default", config.DefaultSynthesisContextTokens, false},
	{"default-cited", config.DefaultSynthesisContextTokens, true},
	{"small", config.RepeatSynthesisContextTokens, false},
	{"small-cited", config.RepeatSynthesisContextTokens, true},
	{"tiny", 300, true},
}

type recordedPrompt struct {
	system, prompt string
	excerpts       []domain.ScoredChunk
	truncated      []bool
	contextTokens  int
}

func (r recordedPrompt) line(name string) string {
	flags := make([]byte, len(r.truncated))
	for i, cut := range r.truncated {
		flags[i] = 'f'
		if cut {
			flags[i] = 'T'
		}
	}
	ids := make([]string, len(r.excerpts))
	for i, e := range r.excerpts {
		ids[i] = fmt.Sprintf("%s:%d", e.Chunk.DocumentID, e.Chunk.Index)
	}
	hash := func(text string) string {
		sum := sha256.Sum256([]byte(promptBoundary.ReplaceAllString(text, "excerpt-B")))
		return hex.EncodeToString(sum[:8])
	}
	return fmt.Sprintf("%s excerpts=%d cut=%s tokens=%d system=%s prompt=%s bytes=%d ids=%s",
		name, len(r.excerpts), flags, r.contextTokens, hash(r.system), hash(r.prompt), len(r.prompt), strings.Join(ids, ","))
}

func recordPrompt(t *testing.T, cfg *config.Config, question string, citations bool, hits []domain.ScoredChunk) recordedPrompt {
	t.Helper()
	rec := &promptRecorder{}
	amb := llm.NewAmbassador(cfg)
	amb.SetClient(rec)
	qc := &QueryContext{OriginalQuery: question, IncludeCitations: citations, RetrievedChunks: hits}
	require.NoError(t, NewSynthesisStage(amb, cfg).Run(t.Context(), qc))
	return recordedPrompt{rec.system, rec.prompt, qc.Excerpts, qc.Truncated, qc.ContextTokens}
}

func recordStrictPrompt(t *testing.T, tokens int, question string, hits []domain.ScoredChunk) recordedPrompt {
	t.Helper()
	cfg := &config.Config{
		LLMProvider: "bedrock", AWSRegion: "us-east-1", BedrockFallbackModel: testBedrockFallback,
		SynthesisInputProfile: "strict", SynthesisContextTokens: tokens,
		SynthesisRelativeScoreFloor: 0.55, SynthesisTimeout: time.Second,
		ServiceTokens: []string{"recorded-prompts"},
	}
	double := &calibratedBedrockDouble{countFn: func(context.Context, string, string, []brtypes.Message, int) (llm.CountResult, error) {
		return llm.CountResult{InputTokens: 512, Attempts: 1, Method: llm.CountMethodBedrockCountTokens}, nil
	}}
	amb := llm.NewAmbassador(cfg)
	amb.SetClient(double)
	qc := &QueryContext{OriginalQuery: question, IncludeCitations: true, RetrievedChunks: hits}
	require.NoError(t, NewSynthesisStage(amb, cfg).Run(t.Context(), qc))
	require.NotNil(t, double.sent)
	return recordedPrompt{double.sent.system, flattenBedrockMessages(double.sent.messages), qc.Excerpts, qc.Truncated, qc.ContextTokens}
}

// recordedPrompts returns the line of every case in a fixed order.
func recordedPrompts(t *testing.T) []string {
	t.Helper()
	var lines []string
	for _, corpus := range promptCorpora {
		for _, opt := range promptOptions {
			cfg := &config.Config{BedrockFallbackModel: "fallback", SynthesisContextTokens: opt.tokens, SynthesisRelativeScoreFloor: 0.55}
			got := recordPrompt(t, cfg, corpus.question, opt.citations, promptChunks(corpus.hits()))
			lines = append(lines, got.line(corpus.name+"/"+opt.name))
		}
	}
	for _, corpus := range promptCorpora[:3] {
		got := recordStrictPrompt(t, config.DefaultSynthesisContextTokens, corpus.question, promptChunks(corpus.hits()))
		lines = append(lines, got.line(corpus.name+"/strict"))
	}
	return lines
}

// TestRankedPromptsMatchRecord compares the prompts with a record. Set UPDATE_PROMPT_RECORD=1 to write the
// record again after a change of the prompt that is meant.
func TestRankedPromptsMatchRecord(t *testing.T) {
	got := strings.Join(recordedPrompts(t), "\n") + "\n"
	if os.Getenv("UPDATE_PROMPT_RECORD") != "" {
		require.NoError(t, os.WriteFile(rankedPromptRecord, []byte(got), 0o600))
	}
	want, err := os.ReadFile(rankedPromptRecord)
	require.NoError(t, err)
	require.Equal(t, string(want), got)
}
