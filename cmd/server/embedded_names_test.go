package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/stretchr/testify/require"
)

// nameTable answers which names the vectors of documents hold.
type nameTable struct {
	names map[domain.DocumentID]string
	err   error
	asked int
}

func (n *nameTable) EmbeddedNames(context.Context, []domain.DocumentID) (map[domain.DocumentID]string, error) {
	n.asked++
	return n.names, n.err
}

// namedVectors holds the vectors of a model for texts with the name of their document in front.
func namedVectors(model, name string) *memoryVectors {
	s := storedBy(eight(model)...)
	for id, chunk := range s.chunks {
		chunk.Embedding = modelVector(model, domain.EmbeddingInput(name, chunk.Text), 0)
		s.chunks[id] = chunk
	}
	return s
}

func TestEmbeddingCheckComparesWithTheStoredNames(t *testing.T) {
	const name = "pump-7\nManual"
	names := &nameTable{names: map[domain.DocumentID]string{"document": name}}
	start := func(store storedVectors, names embeddedNames, model string) ([]logLine, error) {
		lines := captureLog(t)
		check := testCheck(store, &fakeModel{model: model})
		check.names = names
		err := check.start(t.Context())
		require.False(t, check.pending)
		return lines(), err
	}
	got, err := start(namedVectors("old", name), names, "old")
	require.NoError(t, err)
	require.Equal(t, []string{"INFO"}, levels(got))
	_, err = start(namedVectors("old", name), names, "new")
	require.ErrorContains(t, err, "5 of 5 sampled chunks differ", "another model is still refused")
	_, err = start(namedVectors("old", name), &nameTable{}, "old")
	require.Error(t, err, "the vectors differ from those of the text alone")
	got, err = start(storedBy(eight("old")...), &nameTable{}, "old")
	require.NoError(t, err)
	require.Equal(t, []string{"INFO"}, levels(got))
}

// After an update, a login with rights on single columns has none on the new column. A wrong model stays refused.
func TestCheckWithoutTheRightOnTheNames(t *testing.T) {
	const grant = "GRANT SELECT (embedded_name) ON documents"
	for _, tc := range []struct {
		title, level string
		stored       []string
		noise        float64
		refused      bool
	}{
		{"the same model", "INFO", eight("old"), 0, false},
		{"another version or names", "WARN", eight("old"), 0.8, false},
		{"some differ", "WARN", []string{"new", "new", "old", "new", "new"}, 0, false},
		{"all differ", "", eight("new"), 0, true},
	} {
		t.Run(tc.title, func(t *testing.T) {
			lines := captureLog(t)
			check := testCheck(storedBy(tc.stored...), &fakeModel{model: "old", noise: tc.noise})
			check.names = &nameTable{err: fmt.Errorf("postgres: read embedded names: %w", pgstore.ErrEmbeddedNameDenied)}
			err := check.start(t.Context())
			require.False(t, check.pending)
			got := lines()
			if tc.refused {
				require.ErrorContains(t, err, "the configured embedding model did not write the stored vectors: 5 of 5 sampled chunks differ")
				require.ErrorContains(t, err, grant)
				require.Empty(t, got, "the caller reports the refusal")
				return
			}
			require.NoError(t, err)
			require.Equal(t, []string{tc.level}, levels(got))
			require.Equal(t, tc.level == "WARN", strings.Contains(got[0].Msg, grant), got[0].Msg)
		})
	}
}

func TestEmbeddingCheckRepeatsAfterAnotherErrorOfTheNames(t *testing.T) {
	names := &nameTable{err: errors.New("the connection is gone")}
	model := &fakeModel{model: "old"}
	check := testCheck(storedBy(eight("old")...), model)
	check.names = names
	require.NoError(t, check.start(t.Context()))
	require.True(t, check.pending)
	require.Zero(t, model.calls.Load())
	names.err = nil
	result, err := check.attempt(t.Context())
	require.NoError(t, err)
	require.Equal(t, 5, result.checked)
}

func TestEmbeddingCheckAsksForNamesOnlyWhereTheyCanBe(t *testing.T) {
	for _, tc := range []struct {
		store, authz string
		asked        int
	}{{"postgres", config.AuthzModeService, 1}, {"postgres", config.AuthzModeGrants, 0}, {"pinecone", config.AuthzModeService, 0}} {
		names := &nameTable{}
		cfg := &config.Config{EmbeddingModelCheck: true, VectorStore: tc.store, AuthzMode: tc.authz}
		require.NoError(t, newEmbeddingCheck(cfg, storedBy(eight("old")...), names, &fakeModel{model: "old"}).start(t.Context()))
		require.Equal(t, tc.asked, names.asked, "%s, %s", tc.store, tc.authz)
	}
}

type nameLogin struct {
	err   error
	asked int
}

func (l *nameLogin) CheckNameWriter(context.Context) error {
	l.asked++
	return l.err
}

func TestStartNeedsTheRightToStoreNamesOnlyWithNames(t *testing.T) {
	login := &nameLogin{err: pgstore.ErrNamesNotWritable}
	require.NoError(t, checkNameWriter(t.Context(), &config.Config{EmbeddingContext: config.EmbeddingContextNone}, login))
	require.Zero(t, login.asked, "an update without a change of settings needs no new right")
	named := &config.Config{EmbeddingContext: config.EmbeddingContextName}
	err := checkNameWriter(t.Context(), named, login)
	require.ErrorContains(t, err, "GRANT SELECT (embedded_name), UPDATE (embedded_name) ON documents")
	login.err = nil
	require.NoError(t, checkNameWriter(t.Context(), named, login))
	require.Equal(t, 2, login.asked)
}

func TestSetupCheckRefusesALoginThatCannotStoreNames(t *testing.T) {
	for _, tc := range []struct {
		context        string
		applied, known int
		err            error
		status         int
		want           string
	}{
		{"none", 59, 59, pgstore.ErrNamesNotWritable, 0, "ok       database   schema 059"},
		{"name", 59, 59, nil, 0, "ok       database   schema 059"},
		{"name", 59, 59, fmt.Errorf("postgres: %w", pgstore.ErrNamesNotWritable), 1, "FAILED   database   " + pgstore.ErrNamesNotWritable.Error()},
		{"name", 58, 59, errors.New("no such column"), 0, "warning  database   schema 058 of 059; the server applies the rest at its next start"},
	} {
		s := newStandIn(t)
		checkSettings(t, s, map[string]string{"KEYWORD_SEARCH": "on", "EMBEDDING_CONTEXT": tc.context})
		db := healthyDatabase()
		db.applied, db.known, db.login.err = tc.applied, tc.known, tc.err
		status, lines := report(t, testDeps(db))
		require.Equal(t, tc.status, status, strings.Join(lines, "\n"))
		require.Equal(t, tc.want, find(t, lines, "database"))
	}
}

// sheetTable also knows the chunks of workbooks.
type sheetTable struct {
	nameTable
	lines map[string]string
}

func (s *sheetTable) SheetLineChunks(context.Context, []string) (map[string]string, error) {
	return s.lines, s.err
}

// The vector of rows also holds the line of their sheet, so the check takes the chunk of the line instead.
func TestEmbeddingCheckTakesTheSheetInPlaceOfItsRows(t *testing.T) {
	store := storedBy(eight("old")...)
	keys, _, err := store.ListIDs(t.Context(), "", embeddingSampleKeys)
	require.NoError(t, err)
	lines := map[string]string{}
	for _, key := range keys[1:] {
		lines[key] = keys[0]
		chunk := store.chunks[key]
		chunk.Embedding = modelVector("mixed", chunk.Text, 0)
		store.chunks[key] = chunk
	}
	for _, tc := range []struct {
		model  string
		answer sheetTable
		want   string
	}{
		{"old", sheetTable{lines: lines}, ""},
		{"new", sheetTable{lines: lines}, "1 of 1 sampled chunks differ"},
	} {
		captureLog(t)
		check := testCheck(store, &fakeModel{model: tc.model})
		check.names = &tc.answer
		err := check.start(t.Context())
		if tc.want == "" {
			require.NoError(t, err)
			require.Equal(t, []string{keys[0]}, check.sampled)
			continue
		}
		require.ErrorContains(t, err, tc.want)
	}
}
