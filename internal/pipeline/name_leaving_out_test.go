package pipeline

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The titles come in pairs that differ by a year, a quarter or a version, so an
// exclusion of one must leave the other.
func TestQuestionsThatLeaveADocumentOut(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "name_exclusions.txt"))
	require.NoError(t, err)
	previews := make(map[string]string)
	var titles []string
	var cases [][]string
	for line := range strings.Lines(string(data)) {
		fields := strings.SplitN(strings.TrimSpace(line), "|", 3)
		if len(fields) < 3 || strings.HasPrefix(line, "#") {
			continue
		}
		cases = append(cases, fields)
		if previews[fields[1]] == "" {
			previews[fields[1]] = fields[1]
			titles = append(titles, fields[1])
		}
	}
	require.Greater(t, len(cases), 500)
	for _, c := range cases {
		names := matchLocalNames(c[2], previews, titles)
		if c[0] == "+" {
			require.NotContains(t, names.excluded, c[1], c[2])
			continue
		}
		require.Contains(t, names.excluded, c[1], c[2])
		words := strings.Fields(c[1])
		for title := range names.excluded {
			require.True(t, title == c[1] || !strings.HasPrefix(title, words[0]+" "+words[1]), "%s: %s", c[2], title)
		}
		require.True(t, newNameQuery(c[2]).mayExclude(), c[2])
	}
}

func TestRequestVerbForms(t *testing.T) {
	for word, want := range map[string]requestVerb{
		"ignoring":     {sourceVerb: sourceVerb{use: leavesOut}, form: formGerund},
		"skipping":     {sourceVerb: sourceVerb{use: leavesOut}, form: formGerund},
		"using":        {sourceVerb: sourceVerb{use: usesSource}, form: formGerund},
		"ignora":       {sourceVerb: sourceVerb{use: leavesOut}, form: formBase, spanish: true, indicative: true},
		"ignore":       {sourceVerb: sourceVerb{use: leavesOut}, form: formBase},
		"omitan":       {sourceVerb: sourceVerb{use: leavesOut}, form: formBase, spanish: true},
		"excluyendo":   {sourceVerb: sourceVerb{use: leavesOut}, form: formGerund, spanish: true},
		"uses":         {sourceVerb: sourceVerb{use: usesSource}, form: formSubjunctive, spanish: true},
		"descartalo":   {sourceVerb: sourceVerb{use: leavesOut}, form: formBase, spanish: true, object: true},
		"olvidate":     {sourceVerb: sourceVerb{use: leavesOut, link: true}, form: formBase, spanish: true},
		"saltarse":     {sourceVerb: sourceVerb{use: leavesOut}, form: formInfinitive, spanish: true},
		"prescindamos": {sourceVerb: sourceVerb{use: leavesOut, link: true}, form: formBase, spanish: true},
	} {
		require.Equal(t, want, parseRequestVerb(word), word)
	}
	// Nouns, participles and statements are no requests.
	for _, word := range []string{"ignored", "usual", "leader", "ignoro", "omitido", "salto", "olvido", "citas", "excluido", "string", "red", "la", "le", "ing"} {
		require.Zero(t, parseRequestVerb(word), word)
	}
	for word, known := range map[string]bool{"ignroe": true, "ignroa": true, "exlude": true, "ignored": false, "ignores": false, "forgot": false, "emite": false, "house": false} {
		require.Equal(t, known, misspelledVerb(word).use == leavesOut, word)
	}
}

func TestVersionsAndDecimalsAreOneWord(t *testing.T) {
	for text, want := range map[string][]string{
		"Release Notes v3.2":  {"release", "notes", "3.2"},
		"release 3.2.1. Next": {"release", "3.2.1", "next"},
		"Vienna v2 and V8":    {"vienna", "2", "and", "8"},
		"at 9.am, 5 .5":       {"at", "9", "am", "5", "5"},
	} {
		require.Equal(t, want, entityWords(text), text)
	}
	require.Equal(t, []string{"release notes v3.2"}, extractNamedEntityPhrases("Release Notes v3.2. Changes."))
	match := matchDocumentName("What changed in Release Notes v3.1?", map[string]string{"a": "Release Notes v3.2", "b": "Release Notes v3.1"}, []string{"a", "b"})
	require.Equal(t, "b", match.DocumentID)
}
