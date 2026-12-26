package main

import (
	"context"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/stretchr/testify/require"
)

// newNamer cuts with names, and notes what the command embeds.
func newNamer(c corpus, size int, opts options, sent *[]string) *recutter {
	r := newRecutter(c, size, opts, func(_ context.Context, text string) ([]float32, error) {
		*sent = append(*sent, text)
		return []float32{1}, nil
	})
	r.cut = pipeline.NewConfiguredChunkStage(&config.Config{ChunkTokenSize: size, EmbeddingContext: config.EmbeddingContextName})
	r.report.Settings.Context = config.EmbeddingContextName
	if r.meter != nil {
		r.embed = pipeline.NewEmbedStage(r.meter, 1)
	}
	return r
}

// A shell without EMBEDDING_CONTEXT must not take the names out of a store.
func TestNamesChangeOnlyWithTheOption(t *testing.T) {
	c := newCorpus(article("a", 20), article("b", 20), article("c", 20))
	named := c.docs[documentID(2)]
	named.EmbeddedName = "pump-7"
	chunks := named.Chunks

	preview := newRecutter(c, 40, options{MaxDocuments: 1000}, nil)
	preview.report.Settings.Context = config.EmbeddingContextNone
	require.NoError(t, preview.run(t.Context()))
	require.Equal(t, []int{2, 1, 1}, []int{preview.report.Equal, preview.report.Cut, preview.report.NamesChanged})
	require.EqualValues(t, len(chunks), preview.report.EmbeddingCalls)
	require.False(t, preview.report.Complete)
	require.Contains(t, preview.report.NextStep, "add -apply -size 40 -overlap 0 -context none -max-embed-calls")

	r := newRecutter(c, 40, applied(1000), nil)
	r.report.Settings.Context = config.EmbeddingContextNone
	err := r.run(t.Context())
	require.ErrorIs(t, err, errNameChange)
	require.ErrorContains(t, err, documentID(2))
	require.NotContains(t, err.Error(), "pump-7", "a name can hold personal data")
	require.Equal(t, stoppedName, r.report.Stopped)
	require.Equal(t, documentID(1), r.report.NextAfter)
	require.Contains(t, r.report.NextStep, "add -context none and run the command again with -after "+documentID(1))
	require.Zero(t, r.report.EmbeddingCalls)
	require.Zero(t, r.report.NamesChanged)
	require.Empty(t, c.exchanged)
	require.Equal(t, "pump-7", named.EmbeddedName)

	opts := applied(1000)
	opts.Context = config.EmbeddingContextNone
	r = newRecutter(c, 40, opts, nil)
	require.NoError(t, r.run(t.Context()))
	require.Equal(t, 1, r.report.NamesChanged)
	require.EqualValues(t, len(chunks), r.report.EmbeddingCalls)
	require.True(t, r.report.Complete)
	require.Equal(t, []string{documentID(2)}, c.exchanged)
	require.Empty(t, named.EmbeddedName)
}

func TestCommandGivesTheNamesOfANewUpload(t *testing.T) {
	c := newCorpus(article("a", 20), "12 13")
	file, table := c.docs[documentID(1)], c.docs[documentID(2)]
	file.FileName, file.FileType = new("Pump KX-200.txt"), new("text")
	require.Nil(t, table.FileName, "a text sent as JSON without a letter has no name")
	name := chunker.DocumentName("Pump KX-200.txt", file.Text, "text")

	var sent []string
	preview := newNamer(c, 40, options{MaxDocuments: 1000}, &sent)
	require.NoError(t, preview.run(t.Context()))
	var tokens int64
	for _, chunk := range file.Chunks {
		tokens += int64(chunker.EstimateTokens(name + "\n" + chunk.Text))
	}
	require.Equal(t, tokens, preview.report.EstimatedTokens, "the name is sent, and paid for, with every chunk")

	stopped := newNamer(c, 40, applied(1000), &sent)
	require.ErrorIs(t, stopped.run(t.Context()), errNameChange)
	require.Empty(t, sent)

	opts := applied(1000)
	opts.Context = config.EmbeddingContextName
	r := newNamer(c, 40, opts, &sent)
	require.NoError(t, r.run(t.Context()))
	require.Equal(t, []int{1, 1, 1}, []int{r.report.Equal, r.report.Cut, r.report.NamesChanged})
	require.Equal(t, name, file.EmbeddedName)
	require.Empty(t, table.EmbeddedName)
	want := chunker.NewChunker(40, 0).Chunk(file.ID, file.Text)
	chunker.NameChunks(want, name)
	require.Len(t, sent, len(want))
	for i, chunk := range want {
		require.Equal(t, chunk.ID, file.Chunks[i].ID)
		require.Equal(t, chunk.Text, file.Chunks[i].Text)
		require.Equal(t, name+"\n"+chunk.Text, sent[i])
	}

	sent = nil
	again := newNamer(c, 40, applied(1000), &sent)
	require.NoError(t, again.run(t.Context()))
	require.Equal(t, 2, again.report.Equal)
	require.Empty(t, sent)

	// The same name keeps its vectors, and needs no option.
	file.Chunks[2].Text = "made by an older rule"
	again = newNamer(c, 40, applied(1000), &sent)
	require.NoError(t, again.run(t.Context()))
	require.Equal(t, []string{name + "\n" + want[2].Text}, sent)
	require.Equal(t, len(want)-1, again.report.Reused)
	require.Zero(t, again.report.NamesChanged)
}

// Without an input profile only the model knows its limit, and the name counts in it.
func TestDocumentThatIsTooLongWithItsNameIsListed(t *testing.T) {
	c := newCorpus(article("a", 20))
	doc := c.docs[documentID(1)]
	doc.FileName, doc.FileType = new("valve-3.txt"), new("text")
	opts := applied(1000)
	opts.Context = config.EmbeddingContextName
	var sent []string
	r := newNamer(c, 40, opts, &sent)
	r.meter.provider = embedderFunc(func(context.Context, string) ([]float32, error) { return nil, domain.ErrEmbeddingModelLimit })
	require.NoError(t, r.run(t.Context()))
	require.Empty(t, c.exchanged)
	require.Equal(t, []failedDocument{{ID: documentID(1), Reason: "a chunk and the name of the document exceed the limit of the embedding model; lower CHUNK_TOKEN_SIZE"}}, r.report.Failed)
}

// The stored vectors hold the stored name, whatever name the command gives them.
func TestTheModelIsComparedWithTheStoredName(t *testing.T) {
	for _, stored := range []string{"pump-7", ""} {
		c := newCorpus(article("a", 20))
		doc := c.docs[documentID(1)]
		doc.EmbeddedName, doc.FileName, doc.FileType = stored, new("valve-3.txt"), new("text")
		first := doc.Chunks[0].Text
		opts := applied(1000)
		opts.Context = config.EmbeddingContextName
		var sent []string
		r := newNamer(c, 40, opts, &sent)
		r.compareModel = true
		require.NoError(t, r.run(t.Context()))
		require.Equal(t, domain.EmbeddingInput(stored, first), sent[0])
		require.Len(t, sent, 1+len(doc.Chunks))
		for i, chunk := range doc.Chunks {
			require.Equal(t, domain.EmbeddingInput(doc.EmbeddedName, chunk.Text), sent[1+i])
		}
		require.True(t, strings.HasPrefix(doc.EmbeddedName, "valve-3\n"))
	}
}

// Every document is wholly old or wholly new, and the next run goes on with the others.
func TestStoppedRunLeavesWholeDocuments(t *testing.T) {
	c := newCorpus(article("a", 20), article("b", 20))
	calls := len(c.docs[documentID(1)].Chunks)
	opts := applied(calls + 1)
	opts.Context = config.EmbeddingContextName
	var sent []string
	r := newNamer(c, 40, opts, &sent)
	require.NoError(t, r.run(t.Context()))
	require.Equal(t, stoppedCalls, r.report.Stopped)
	require.Len(t, sent, calls)
	require.NotEmpty(t, c.docs[documentID(1)].EmbeddedName)
	require.Empty(t, c.docs[documentID(2)].EmbeddedName)

	require.NoError(t, newNamer(c, 40, opts, &sent).run(t.Context()))
	require.Len(t, sent, 2*calls)
	require.NotEmpty(t, c.docs[documentID(2)].EmbeddedName)
}
