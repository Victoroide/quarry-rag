package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/llm"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/stretchr/testify/require"
)

// The file holds prompts as they were before excerpts named the rows of a table.
func TestPromptsWithoutATableStayTheSame(t *testing.T) {
	stored, err := os.ReadFile("testdata/prompts_without_tables.json")
	require.NoError(t, err)
	var prompts []struct {
		Name, Question, System string
		Excerpts               []string
		Cut                    []bool
		Citations, Guardrail   bool
		Content                []llm.Content
	}
	require.NoError(t, json.Unmarshal(stored, &prompts))
	require.Len(t, prompts, 4)
	for _, p := range prompts {
		t.Run(p.Name, func(t *testing.T) {
			var chunks []domain.ScoredChunk
			for i, text := range p.Excerpts {
				chunks = append(chunks, domain.ScoredChunk{Chunk: domain.Chunk{DocumentID: "document", Index: i, Text: text}})
			}
			builder := synthesisPromptBuilder{question: p.Question, boundary: "0123456789abcdef", includeCitations: p.Citations, guardrail: p.Guardrail}
			request, _, _ := builder.build(chunks, p.Cut)
			require.Equal(t, p.System, request.System)
			require.Equal(t, p.Content, request.Messages[0].Content)
		})
	}
}

func tableExcerpt(document string, index, first, last, total int) domain.ScoredChunk {
	return domain.ScoredChunk{Score: .9, Chunk: domain.Chunk{
		DocumentID: domain.DocumentID(document), Index: index, Text: fmt.Sprintf("Article: A%d | Price: 16.50", first),
		TableRows: &domain.TableRows{First: first, Last: last, Total: total},
	}}
}

func TestPartialTableStatement(t *testing.T) {
	part := func(index, first, last int) domain.ScoredChunk {
		return tableExcerpt("prices", index, first, last, 300)
	}
	last := func(index, first int) domain.ScoredChunk { return part(index, first, 300) }
	text := domain.ScoredChunk{Chunk: domain.Chunk{DocumentID: "lease", Text: "The lease"}}
	title := domain.ScoredChunk{Chunk: domain.Chunk{DocumentID: "prices", Index: 1, Text: "Second sheet"}}
	unknown := part(0, 41, 80)
	unknown.Chunk.TableRows.Total = 0
	lines := part(0, 1, 40)
	lines.Chunk.Text = "Price: 1\nPrice: 2\nPrice: 3\n"
	for _, tc := range []struct {
		name   string
		chunks []domain.ScoredChunk
		cut    []bool
		want   string
	}{
		{"text", []domain.ScoredChunk{text}, []bool{true}, ""},
		{"a table without stored numbers", []domain.ScoredChunk{unknown}, []bool{true}, ""},
		{"one chunk with all rows", []domain.ScoredChunk{last(0, 1), text}, []bool{false, true}, ""},
		{"all rows in any order", []domain.ScoredChunk{last(2, 81), part(0, 1, 40), part(1, 41, 80)}, nil, ""},
		{"a title that is not shown", []domain.ScoredChunk{part(0, 1, 40), last(2, 41)}, nil, ""},
		{"all parts of a divided row", []domain.ScoredChunk{part(0, 1, 40), part(1, 41, 41), last(2, 41)}, nil, ""},
		{"a title next to a single row", []domain.ScoredChunk{part(0, 1, 1), last(2, 2), title}, nil, ""},
		{"the start is missing", []domain.ScoredChunk{last(1, 41)}, nil, "The excerpts show only 260 of the 300 rows of this file."},
		{"the middle is missing", []domain.ScoredChunk{part(0, 1, 40), last(2, 81)}, nil, "The excerpts show only 260 of the 300 rows of this file."},
		{"the end is missing", []domain.ScoredChunk{part(1, 41, 80), part(0, 1, 40)}, nil, "The excerpts show only 80 of the 300 rows of this file."},
		{"a cut excerpt counts its lines", []domain.ScoredChunk{part(3, 81, 90), lines}, []bool{false, true}, "The excerpts show only 13 of the 300 rows of this file."},
		{"a divided row counts once", []domain.ScoredChunk{part(4, 41, 41), part(5, 41, 41)}, nil, "The excerpts show only 1 of the 300 rows of this file."},
		{"a part of a divided row is missing", []domain.ScoredChunk{part(0, 1, 40), part(1, 41, 41), last(3, 42)}, nil, "The excerpts show only a part of the 300 rows of this file."},
		{"beside text and a whole table", []domain.ScoredChunk{text, tableExcerpt("whole", 0, 1, 9, 9), part(0, 1, 40)}, nil, "Excerpt 3 shows only 40 of the 300 rows of its file."},
		{"two tables", []domain.ScoredChunk{part(0, 1, 40), tableExcerpt("stock", 0, 1, 5, 20), part(3, 81, 90), part(5, 101, 110)}, nil,
			"Excerpts 1, 3 and 4 show only 60 of the 300 rows of their file. Excerpt 2 shows only 5 of the 20 rows of its file."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := ""
			if tc.want != "" {
				want = "\n" + tc.want + " " + partialTableInstruction
			}
			require.Equal(t, want, partialTableStatement(tc.chunks, tc.cut))
			// Only the last lines of the prompt know the rows.
			bare := make([]domain.ScoredChunk, 0, len(tc.chunks))
			for _, sc := range tc.chunks {
				sc.Chunk.TableRows = nil
				bare = append(bare, sc)
			}
			system, parts := buildSynthesisPrompt("Q?", tc.chunks, tc.cut, "0123456789abcdef")
			bareSystem, bareParts := buildSynthesisPrompt("Q?", bare, tc.cut, "0123456789abcdef")
			bareParts[2] += want
			require.Equal(t, bareSystem, system)
			require.Equal(t, bareParts, parts)
		})
	}
}

// The numbers of a workbook go on from one sheet to the next.
func TestPromptOfAWorkbookWithTwoSheets(t *testing.T) {
	sheet := func(name string, rows int) domain.SheetTable {
		table := domain.SheetTable{Name: name, Rows: [][]string{{"Article", "Price"}}}
		for i := range rows {
			table.Rows = append(table.Rows, []string{fmt.Sprintf("%s-%d", name, i+1), "16.50"})
		}
		return table
	}
	stored := domain.FormatSheets([]domain.SheetTable{sheet("Valves", 3), sheet("Pumps", 2)})
	chunks, err := chunker.NewChunker(512, 0).ChunkSheets(t.Context(), "book", stored, nil)
	require.NoError(t, err)
	excerpts := make([]domain.ScoredChunk, 0, len(chunks))
	for _, chunk := range chunks {
		if chunk.TableRows != nil {
			chunk.TableRows.Total = 5 // as read with the document
		}
		excerpts = append(excerpts, domain.ScoredChunk{Chunk: chunk})
	}
	require.Len(t, excerpts, 4, "a title and the rows of each sheet")
	require.Empty(t, partialTableStatement(excerpts, nil))
	require.Empty(t, partialTableStatement([]domain.ScoredChunk{excerpts[1], excerpts[3]}, nil), "only titles are missing")
	require.Contains(t, partialTableStatement(excerpts[2:], nil), "The excerpts show only 2 of the 5 rows of this file.")
}

func TestStrictLocalBudgetCountsTheStatement(t *testing.T) {
	server := httptest.NewServer(nil)
	t.Cleanup(server.Close)
	const model = "gpt-4-0613"
	cfg := &config.Config{
		LLMProvider: "openai", OpenAIBaseURL: server.URL, OpenAIChatModel: model, SynthesisInputProfile: "strict",
		SynthesisOpenAIDeployment: "chatml-v1|" + model + "|" + server.URL,
	}
	ambassador := llm.NewAmbassador(cfg)
	client, err := llm.NewOpenAIClient(cfg)
	require.NoError(t, err)
	ambassador.SetGenerator(client)
	builder := synthesisPromptBuilder{question: "What is the total?", boundary: "000123456789012345678", modelID: model, maxTokens: 1024}
	table := tableExcerpt("prices", 0, 1, 200, 200)
	table.Chunk.Text = strings.TrimSuffix(strings.Repeat("Article: A17 | Price: 16.50\n", 200), "\n")
	chunks := []domain.ScoredChunk{table}

	whole, err := builder.measure(t.Context(), ambassador, cfg, nil, chunks, []bool{false})
	require.NoError(t, err)
	require.NotContains(t, whole.prompt, partialTableInstruction)

	// One token less than the whole table needs, so it is shown in part.
	limit := whole.count.InputTokens - 1
	out, err := budgetLocalStrictInput(t.Context(), ambassador, cfg, builder, limit, chunks, []bool{false})
	require.NoError(t, err)
	require.Equal(t, []bool{true}, out.truncated)
	rows := strings.Count(out.chunks[0].Chunk.Text, "\n") + 1
	if strings.HasSuffix(out.chunks[0].Chunk.Text, "\n") {
		rows--
	}
	require.True(t, strings.HasSuffix(out.prompt, fmt.Sprintf("\nThe excerpts show only %d of the 200 rows of this file. %s", rows, partialTableInstruction)))
	sent, _, err := llm.CountOpenAIChatTokens(model, out.request)
	require.NoError(t, err)
	require.Equal(t, sent, out.count.InputTokens)
	require.LessOrEqual(t, sent, limit)
}

func TestStrictRemoteBudgetCountsTheStatement(t *testing.T) {
	const profileWindow, bytePrice = 200_000 - answerSynthesisMaxOutput, 45
	cfg := &config.Config{
		LLMProvider: "bedrock", AWSRegion: "us-east-1", BedrockFallbackModel: testBedrockFallback,
		SynthesisInputProfile: "strict", SynthesisContextTokens: 4000, SynthesisTimeout: time.Second,
	}
	double := &calibratedBedrockDouble{countFn: func(_ context.Context, _, system string, messages []brtypes.Message, _ int) (llm.CountResult, error) {
		// So many tokens for each byte that the three chunks do not fit.
		tokens := bytePrice * (len(system) + len(flattenBedrockMessages(messages)))
		return llm.CountResult{InputTokens: tokens, Attempts: 1, Method: llm.CountMethodBedrockCountTokens}, nil
	}}
	ambassador := llm.NewAmbassador(cfg)
	ambassador.SetClient(double)
	qc := &QueryContext{OriginalQuery: "What is the total?"}
	for i := range 3 {
		sc := tableExcerpt("prices", i, 40*i+1, 40*i+40, 120)
		sc.Chunk.Text = strings.TrimSuffix(strings.Repeat("Article: A17 | Price: 16.50\n", 40), "\n")
		qc.RetrievedChunks = append(qc.RetrievedChunks, sc)
	}
	require.NoError(t, NewSynthesisStage(ambassador, cfg).Run(t.Context(), qc))
	require.LessOrEqual(t, qc.ModelInputTokens, profileWindow)
	user := flattenBedrockMessages(double.sent.messages)
	require.True(t, strings.HasSuffix(user, " of the 120 rows of this file. "+partialTableInstruction))
	require.Equal(t, bytePrice*(len(double.sent.system)+len(user)), qc.ModelInputTokens)
}

// longTableQuery is longQuery with chunks of a table.
func longTableQuery() *QueryContext {
	qc := longQuery()
	for i := range qc.RetrievedChunks {
		qc.RetrievedChunks[i].Chunk.TableRows = &domain.TableRows{First: 10*i + 1, Last: 10*i + 10, Total: 300}
	}
	return qc
}

func TestTheSecondTryAndStreamsNameTheRows(t *testing.T) {
	check := func(request llm.Request, statement string) {
		t.Helper()
		require.True(t, strings.HasSuffix(request.Messages[0].Content[0].Text, "\n"+statement+" "+partialTableInstruction))
	}
	model := &roomModel{window: tightWindow, needs: 500}
	require.NoError(t, roomStage(model, nil).Run(t.Context(), longTableQuery()))
	require.Len(t, model.calls, 2)
	require.Equal(t, 8, excerptsIn(model.calls[0]))
	check(model.calls[0], "The excerpts show only 80 of the 300 rows of this file.")
	require.Equal(t, 4, excerptsIn(model.calls[1]))
	check(model.calls[1], "The excerpts show only 40 of the 300 rows of this file.")

	streamed := &roomModel{window: 100_000, needs: 500}
	qc := longTableQuery()
	var events []string
	streamEvents(qc, &events)
	require.NoError(t, roomStage(streamed, nil).Run(t.Context(), qc))
	require.Len(t, streamed.calls, 1)
	check(streamed.calls[0], "The excerpts show only 80 of the 300 rows of this file.")
}
