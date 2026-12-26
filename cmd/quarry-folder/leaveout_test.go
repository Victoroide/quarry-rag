package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
)

func compiled(t *testing.T, texts ...string) []pattern {
	t.Helper()
	patterns, err := compileLeaveOut(texts)
	require.NoError(t, err)
	return patterns
}

func TestCompileLeaveOutKeepsWhatTheFormsMean(t *testing.T) {
	for text, want := range map[string]struct {
		glob     string
		anchored bool
	}{
		"old":              {"old", false},
		"/old":             {"old", true},
		"./old":            {"old", true},
		"a/b":              {"a/b", true},
		"a/**":             {"a/*", true},
		"./a/**":           {"a/*", true},
		"*-draft.docx":     {"*-draft.docx", false},
		"prices/broken.*":  {"prices/broken.*", true},
		"[a-c]?.md":        {"[a-c]?.md", false},
		`star\*.md`:        {`star\*.md`, false},
		"cafe\u0301.md":    {"caf\u00e9.md", false},
		"\u00e9/**":        {"\u00e9/*", true},
		"a b/c  ":          {"a b/c  ", true},
		"~$temp":           {"~$temp", false},
		"2026 (final).pdf": {"2026 (final).pdf", false},
	} {
		t.Run(text, func(t *testing.T) {
			p := compiled(t, text)[0]
			require.Equal(t, text, p.text)
			require.Equal(t, want.glob, p.glob)
			require.Equal(t, want.anchored, p.anchored)
		})
	}
}

// Every form that has no clear meaning ends the program, and the message names the pattern.
func TestCompileLeaveOutRefuses(t *testing.T) {
	for text, message := range map[string]string{
		"":           "pattern 2 is empty",
		"old/":       `"old/" ends with /`,
		"a/b/":       `"a/b/" ends with /`,
		"/":          `"/" names nothing after the /`,
		"./":         `"./" names nothing after the /`,
		"//old":      `"//old" has an empty part`,
		"a//b":       `"a//b" has an empty part`,
		".":          `"." has a part . or ..`,
		"../old":     `"../old" has a part . or ..`,
		"a/./b":      `"a/./b" has a part . or ..`,
		"**":         `"**" has ** without a folder`,
		"/**":        `"/**" has ** without a folder`,
		"**/old":     `"**/old" has ** where only a/** is known`,
		"a/**/b":     `"a/**/b" has ** where only a/** is known`,
		"a/b**":      `"a/b**" has ** where only a/** is known`,
		"a/***":      `"a/***" has ** where only a/** is known`,
		"[a-":        `"[a-" is not a valid pattern`,
		"a[":         `"a[" is not a valid pattern`,
		"[]":         `"[]" is not a valid pattern`,
		"a/[b":       `"a/[b" is not a valid pattern`,
		`a\b`:        `has a backslash that escapes nothing`,
		`a\`:         `has a backslash that escapes nothing`,
		"bad\xff.md": "is not valid UTF-8",
	} {
		t.Run(text, func(t *testing.T) {
			_, err := compileLeaveOut([]string{"fine", text})
			require.ErrorContains(t, err, "leave_out")
			require.ErrorContains(t, err, message)
		})
	}
}

func TestCompileLeaveOutLimits(t *testing.T) {
	texts := make([]string, maxLeaveOut)
	for i := range texts {
		texts[i] = strings.Repeat("a", i+1)
	}
	patterns, err := compileLeaveOut(texts)
	require.NoError(t, err)
	require.Len(t, patterns, maxLeaveOut)

	_, err = compileLeaveOut(append(texts, "b"))
	require.ErrorContains(t, err, "leave_out has 101 patterns, and at most 100 are allowed")

	_, err = compileLeaveOut([]string{strings.Repeat("a", maxPathBytes+1)})
	require.ErrorContains(t, err, "is longer than a path can be")
	require.Less(t, len(err.Error()), 300, "a long pattern is cut in the message")
	patterns, err = compileLeaveOut(nil)
	require.NoError(t, err)
	require.Nil(t, patterns)
}

func TestSettingsCheckLeaveOutBeforeAnythingElseHappens(t *testing.T) {
	const folder = `"folder":"6194666f-370f-4a71-9373-817daa316df6"`
	for name, tc := range map[string]struct{ text, message string }{
		"not a list":       {`"leave_out":"old"`, "cannot unmarshal string"},
		"not texts":        {`"leave_out":[1]`, "cannot unmarshal number"},
		"empty":            {`"leave_out":["a",""]`, "pattern 2 is empty"},
		"trailing slash":   {`"leave_out":["old/"]`, `"old/" ends with /`},
		"malformed":        {`"leave_out":["[a"]`, `"[a" is not a valid pattern`},
		"too many entries": {`"leave_out":[` + strings.Repeat(`"a",`, 100) + `"a"]`, "at most 100 are allowed"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, dir, settingsName, `{"version":1,`+folder+`,"collection":"a",`+tc.text+`}`)
			_, err := readSettings(openFolder(t, dir))
			require.ErrorContains(t, err, tc.message)
		})
	}
}

func TestSettingsKeepLeaveOut(t *testing.T) {
	dir := t.TempDir()
	root := openFolder(t, dir)
	require.NoError(t, writeSettings(root, settings{Version: 1, Folder: testFolder, Collection: "a", LeaveOut: []string{"prices/broken.xlsx", "old", "*-draft.docx"}}))
	s, err := readSettings(root)
	require.NoError(t, err)
	require.Equal(t, []string{"prices/broken.xlsx", "old", "*-draft.docx"}, s.LeaveOut)
	require.Len(t, s.leaveOut, 3)
}

func TestScanLeavesOutFilesAndFolders(t *testing.T) {
	files := fstest.MapFS{
		"a.md": file(""), "old/b.md": file(""), "old/deep/c.md": file(""), "sub/old/d.md": file(""), "x/old": file(""),
		"x-draft.docx": file(""), "sub/y-draft.docx": file(""), "prices/broken.xlsx": file(""), "prices/fine.xlsx": file(""),
		"sub/prices/broken.xlsx": file(""), "plain.docx": file(""),
	}
	c := scan(files, compiled(t, "prices/broken.xlsx", "old", "*-draft.docx")...)
	require.Equal(t, map[string]string{"a.md": "a.md", "prices/fine.xlsx": "prices/fine.xlsx", "sub/prices/broken.xlsx": "sub/prices/broken.xlsx", "plain.docx": "plain.docx"}, c.names)
	require.Equal(t, map[string]leftOutEntry{
		"old":                {Path: "old", Pattern: "old", Folder: true},
		"sub/old":            {Path: "sub/old", Pattern: "old", Folder: true},
		"x/old":              {Path: "x/old", Pattern: "old"},
		"x-draft.docx":       {Path: "x-draft.docx", Pattern: "*-draft.docx"},
		"sub/y-draft.docx":   {Path: "sub/y-draft.docx", Pattern: "*-draft.docx"},
		"prices/broken.xlsx": {Path: "prices/broken.xlsx", Pattern: "prices/broken.xlsx"},
	}, c.leftOut)
	require.Empty(t, c.unmatched)
	require.Empty(t, c.failures)
	require.Empty(t, c.skipped)
	require.Equal(t, []string{"old", "prices/broken.xlsx", "sub/old", "sub/y-draft.docx", "x-draft.docx", "x/old"}, paths(c.leftOutList()))
}

func paths(entries []leftOutEntry) []string {
	found := []string{}
	for _, entry := range entries {
		found = append(found, entry.Path)
	}
	return found
}

// A pattern without / fits the name at every level, and one with / the path from the top.
func TestLeaveOutFormsFitTheirLevels(t *testing.T) {
	files := fstest.MapFS{
		"old/a.md": file(""), "sub/old/b.md": file(""), "keep.md": file(""),
		"a/c.md": file(""), "a/deep/d.md": file(""), "sub/a/e.md": file(""),
	}
	for pattern, want := range map[string][]string{
		"old":     {"old", "sub/old"},
		"/old":    {"old"},
		"./old":   {"old"},
		"sub/old": {"sub/old"},
		"a/**":    {"a/c.md", "a/deep"},
		"a":       {"a", "sub/a"},
		"/a":      {"a"},
		"*/old":   {"sub/old"},
		"*.md":    {"a/c.md", "a/deep/d.md", "keep.md", "old/a.md", "sub/a/e.md", "sub/old/b.md"},
		"a/*.md":  {"a/c.md"},
		"a/c.md":  {"a/c.md"},
		"c.md":    {"a/c.md"},
		"sub/*/*": {"sub/a/e.md", "sub/old/b.md"},
	} {
		t.Run(pattern, func(t *testing.T) {
			c := scan(files, compiled(t, pattern)...)
			require.Equal(t, want, paths(c.leftOutList()))
		})
	}
}

// A system gives the name of a file in one Unicode form and the settings file can have the other.
func TestLeaveOutFitsBothUnicodeForms(t *testing.T) {
	for name, tc := range map[string]struct{ file, pattern string }{
		"composed file, composed pattern":     {"caf\u00e9.md", "caf\u00e9.md"},
		"composed file, decomposed pattern":   {"caf\u00e9.md", "cafe\u0301.md"},
		"decomposed file, composed pattern":   {"cafe\u0301.md", "caf\u00e9.md"},
		"decomposed file, decomposed pattern": {"cafe\u0301.md", "cafe\u0301.md"},
		"decomposed file, wildcard":           {"cafe\u0301.md", "caf\u00e9*"},
		"composed file, class":                {"caf\u00e9.md", "caf[\u00e9e].md"},
		"decomposed folder, composed path":    {"dossie\u0301r/a.md", "/dossi\u00e9r"},
		"composed folder, decomposed path":    {"dossi\u00e9r/a.md", "dossie\u0301r/*"},
	} {
		t.Run(name, func(t *testing.T) {
			c := scan(fstest.MapFS{tc.file: file(""), "other.md": file("")}, compiled(t, tc.pattern)...)
			require.Equal(t, map[string]string{"other.md": "other.md"}, c.names)
			require.Len(t, c.leftOut, 1)
			require.Empty(t, c.unmatched)
			require.Empty(t, c.failures)
		})
	}
	// The path is in the form that the keys have. Two names of one form are no problem when the pattern leaves out both.
	c := scan(fstest.MapFS{composed: file(""), decomposed: file(""), "a.md": file("")}, compiled(t, decomposed)...)
	require.Equal(t, map[string]string{"a.md": "a.md"}, c.names)
	require.Equal(t, []leftOutEntry{{Path: composed, Pattern: decomposed}}, c.leftOutList())
	require.Empty(t, c.failures)
}

// A folder that is left out is not read, so one that cannot be read or is huge can be left out.
func TestLeaveOutDoesNotEnterAFolder(t *testing.T) {
	files := fstest.MapFS{"a.md": file(""), "sub/b.md": file(""), "sub/c.md": file(""), "other/d.md": file("")}
	c := scan(unreadable{files, "sub"})
	require.Contains(t, c.failures, "sub", "without the pattern the folder is an error")

	c = scan(unreadable{files, "sub"}, compiled(t, "sub")...)
	require.Empty(t, c.failures)
	require.False(t, c.incomplete())
	require.Equal(t, map[string]string{"a.md": "a.md", "other/d.md": "other/d.md"}, c.names)
	require.Equal(t, map[string]leftOutEntry{"sub": {Path: "sub", Pattern: "sub", Folder: true}}, c.leftOut)

	c = scan(unreadable{files, "sub"}, compiled(t, "sub/**")...)
	require.Contains(t, c.failures, "sub", "a/** leaves out what is in the folder, not the folder")
}

func TestLeaveOutNamesPatternsThatFitNothing(t *testing.T) {
	files := fstest.MapFS{"old/a.md": file(""), "b.md": file("")}
	c := scan(files, compiled(t, "old", "old/a.md", "typo", "b.md", "nothing/**", "typo")...)
	// old/a.md is below a folder that is left out, so it is never looked at.
	require.Equal(t, []string{"old/a.md", "typo", "nothing/**"}, c.unmatched)

	c = scan(files, compiled(t, "*.md", "b.md", "old")...)
	require.Empty(t, c.unmatched, "a pattern that another one fits first has fitted too")
	require.Equal(t, "*.md", c.leftOut["b.md"].Pattern, "the first pattern is named")
}

// A pattern fits the names that are skipped anyway, so that it is not named as a typing error.
func TestLeaveOutFitsSkippedNames(t *testing.T) {
	files := fstest.MapFS{".hidden/a.md": file(""), "picture.png": file(""), "~$d.docx": file(""), "a.md": file("")}
	c := scan(files, compiled(t, ".hidden", "*.png", "~$*")...)
	require.Empty(t, c.skipped)
	require.Empty(t, c.unmatched)
	require.Equal(t, []string{".hidden", "picture.png", "~$d.docx"}, paths(c.leftOutList()))
	require.Equal(t, map[string]string{"a.md": "a.md"}, c.names)
}

func leftOutFolder(t *testing.T, patterns ...string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, writeSettings(openFolder(t, dir), settings{Version: 1, Folder: testFolder, Collection: "handbook", DocType: "document", LeaveOut: patterns}))
	return dir
}

// A pattern alone never deletes a document. It lists it, and --delete-up-to allows the deletion.
func TestAPatternAloneNeverDeletesADocument(t *testing.T) {
	dir := leftOutFolder(t, "*-draft.docx", "archive")
	writeFile(t, dir, "kept.md", "kept")
	writeFile(t, dir, "a-draft.docx", "draft")
	writeFile(t, dir, "archive/old.md", "old")
	writeFile(t, dir, "archive/deep/older.md", "older")
	var s service
	s.store(testFolder, "kept.md", "kept")
	draft := s.store(testFolder, "a-draft.docx", "draft")
	old := s.store(testFolder, "archive/old.md", "old")
	older := s.store(testFolder, "archive/deep/older.md", "older")
	before := snapshot(t, dir)

	for _, command := range []string{"plan", "apply"} {
		s.requests = nil
		got := s.run(t, command, dir)
		require.Equal(t, exitDifferent, got.code, got.stdout+got.stderr)
		require.Equal(t, "keep     a-draft.docx (left out by \"*-draft.docx\"; needs --delete-up-to 3; "+draft+")\n"+
			"keep     archive/deep/older.md (left out by \"archive\"; needs --delete-up-to 3; "+older+")\n"+
			"keep     archive/old.md (left out by \"archive\"; needs --delete-up-to 3; "+old+")\n"+
			"left out a-draft.docx (file; pattern \"*-draft.docx\")\n"+
			"left out archive (folder; pattern \"archive\")\n"+
			"1 unchanged, 3 keep, 1 skipped, 2 left out. Collection handbook: 0 documents of others.\n", got.stdout)
		require.Empty(t, s.writes())
		require.Len(t, s.documents, 4)

		// A number that is too small deletes none of them.
		s.requests = nil
		got = s.run(t, command, "--delete-up-to", "2", dir)
		require.Equal(t, exitDifferent, got.code)
		require.Contains(t, got.stdout, "needs --delete-up-to 3")
		require.Empty(t, s.writes())
	}

	// plan names what the deletions would be, and changes nothing.
	got := s.run(t, "plan", "--delete-up-to", "3", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stdout, "delete   a-draft.docx (left out by \"*-draft.docx\"; "+draft+")\n")
	require.Contains(t, got.stdout, "delete   archive/deep/older.md (left out by \"archive\"; "+older+")\n")
	require.Len(t, s.documents, 4)

	s.requests = nil
	got = s.run(t, "apply", "--delete-up-to", "3", dir)
	require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
	require.Equal(t, []string{"kept.md=kept"}, s.paths())
	require.Contains(t, got.stdout, "3 delete, 1 skipped, 2 left out.")
	require.Equal(t, before, snapshot(t, dir), "no file changes")

	s.requests = nil
	require.Equal(t, result{exitInStep, "left out a-draft.docx (file; pattern \"*-draft.docx\")\nleft out archive (folder; pattern \"archive\")\n1 unchanged, 1 skipped, 2 left out. Collection handbook: 0 documents of others.\n", ""}, s.run(t, "apply", dir))
	require.Empty(t, s.writes())
}

// The reasons why nothing is deleted hold for left-out files too, and name the pattern.
func TestLeftOutDocumentsStayLikeRemovedOnes(t *testing.T) {
	documents := []document{stored("old/a.md", "a"), stored("gone.md", "b")}
	leftOut := map[string]leftOutEntry{"old": {Path: "old", Pattern: "o*", Folder: true}}
	for name, tc := range map[string]struct {
		folder     contents
		deleteUpTo int
		want       []string
	}{
		"unread part": {
			contents{leftOut: leftOut, failures: map[string]failure{"x": {message: "no answer", unread: true}}}, 9,
			[]string{`keep gone.md not found, but a part of the folder could not be read`, `keep old/a.md left out by "o*", but a part of the folder could not be read`, `error x no answer`},
		},
		"too many": {
			contents{leftOut: leftOut}, 1,
			[]string{`keep gone.md removed; needs --delete-up-to 2`, `keep old/a.md left out by "o*"; needs --delete-up-to 2`},
		},
		"allowed": {
			contents{leftOut: leftOut}, 2,
			[]string{`delete gone.md removed`, `delete old/a.md left out by "o*"`},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var got []string
			for _, a := range (comparison{folder: tc.folder, documents: documents, docType: "document", deleteUpTo: tc.deleteUpTo}).decide() {
				got = append(got, strings.TrimSpace(string(a.Kind)+" "+a.Path+" "+a.Reason+a.Error))
			}
			require.ElementsMatch(t, tc.want, got)
		})
	}
}

// A refused file is an error in every run until it is left out. Nothing is stored for it, so the next run ends with 0.
func TestALeftOutRefusedFileEndsTheErrorsOfTheRuns(t *testing.T) {
	dir := leftOutFolder(t)
	writeFile(t, dir, "a.md", "a")
	writeFile(t, dir, "prices/broken.xlsx", "no result for a formula")
	var s service
	s.before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost || r.ParseMultipartForm(1<<20) != nil || r.MultipartForm.File["file"][0].Filename != "broken.xlsx" {
			return false
		}
		return refuse(http.MethodPost, "/", http.StatusUnprocessableEntity, `{"error":"extraction","message":"a formula has no result","code":"formula_without_result"}`)(w, r)
	}
	for range 2 {
		got := s.run(t, "apply", dir)
		require.Equal(t, exitDifferent, got.code, got.stdout+got.stderr)
		require.Contains(t, got.stdout, "error    prices/broken.xlsx")
	}

	require.NoError(t, openFolder(t, dir).Remove(settingsName))
	require.NoError(t, writeSettings(openFolder(t, dir), settings{Version: 1, Folder: testFolder, Collection: "handbook", DocType: "document", LeaveOut: []string{"prices/broken.xlsx"}}))
	s.requests = nil
	got := s.run(t, "apply", dir)
	require.Equal(t, result{exitInStep, "left out prices/broken.xlsx (file; pattern \"prices/broken.xlsx\")\n1 unchanged, 1 skipped, 1 left out. Collection handbook: 0 documents of others.\n", ""}, got)
	require.NotContains(t, strings.Join(s.requests, "\n"), "POST", "the file is not sent")
}

// A pattern that fits nothing is named, and the status stays as it is.
func TestAPatternThatFitsNothingIsNamedAndChangesNoStatus(t *testing.T) {
	dir := leftOutFolder(t, "old", "*-drfat.docx")
	writeFile(t, dir, "a.md", "a")
	writeFile(t, dir, "old/b.md", "b")
	var s service
	s.store(testFolder, "a.md", "a")
	want := "left out old (folder; pattern \"old\")\n" +
		"1 unchanged, 1 skipped, 1 left out. Collection handbook: 0 documents of others.\n" +
		"Patterns in leave_out that fit nothing, which can be a typing error: \"*-drfat.docx\".\n"
	for _, command := range []string{"plan", "apply"} {
		require.Equal(t, result{exitInStep, want, ""}, s.run(t, command, dir))
	}

	got := s.run(t, "plan", "--json", dir)
	require.Equal(t, exitInStep, got.code)
	var answer report
	require.NoError(t, json.Unmarshal([]byte(got.stdout), &answer))
	require.Equal(t, []leftOutEntry{{Path: "old", Pattern: "old", Folder: true}}, answer.LeftOut)
	require.Equal(t, []string{"*-drfat.docx"}, answer.UnmatchedPatterns)
	require.Equal(t, 1, answer.Counts["left_out"])
	require.Equal(t, 1, answer.Counts["unchanged"])
	require.Contains(t, got.stdout, `"left_out": [`)
	require.Contains(t, got.stdout, `"folder": true`)
}

// Without patterns the output is what it was before: no new line, no new field except the count.
func TestOutputWithoutPatternsHasNoNewParts(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "a")
	var s service
	s.store(testFolder, "a.md", "a")
	require.Equal(t, result{exitInStep, "1 unchanged, 1 skipped. Collection handbook: 0 documents of others.\n", ""}, s.run(t, "plan", dir))
	got := s.run(t, "plan", "--json", dir)
	require.NotContains(t, got.stdout, "left_out\": [")
	require.NotContains(t, got.stdout, "unmatched_patterns")
	require.Contains(t, got.stdout, `"left_out": 0`)
}

// A settings file that cannot be used ends the command with 2 before a request.
func TestAMalformedPatternEndsTheCommandBeforeAnyRequest(t *testing.T) {
	for _, command := range []string{"plan", "apply"} {
		for _, text := range []string{"old/", "", "[a", "**/x"} {
			t.Run(command+" "+text, func(t *testing.T) {
				dir := t.TempDir()
				require.NoError(t, writeSettings(openFolder(t, dir), settings{Version: 1, Folder: testFolder, Collection: "handbook", LeaveOut: []string{"fine", text}}))
				writeFile(t, dir, "a.md", "a")
				var s service
				s.store(testFolder, "gone.md", "gone")
				got := s.run(t, command, "--delete-up-to", "10", dir)
				require.Equal(t, exitFailed, got.code)
				require.Empty(t, got.stdout)
				require.Contains(t, got.stderr, "leave_out")
				require.Empty(t, s.requests)
				require.Len(t, s.documents, 1)
			})
		}
	}
}

// A document under a folder that is left out is deleted only when the folder is still there, as for a removed file.
func TestLeftOutDeletionNeedsTheSettingsFile(t *testing.T) {
	dir := leftOutFolder(t, "old")
	writeFile(t, dir, "old/a.md", "a")
	root := openFolder(t, dir)
	c := scan(root.FS(), compiled(t, "old")...)
	require.Empty(t, c.changedSince(root, "old/a.md"))
	require.NoError(t, root.Remove(settingsName))
	require.Equal(t, "the folder could not be read before the deletion", c.changedSince(root, "old/a.md"))
}

// A folder that the program cannot open is an error, unless a pattern leaves it out.
func TestLeaveOutSkipsAFolderThatCannotBeOpened(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("the folder stays readable")
	}
	dir := t.TempDir()
	writeFile(t, dir, "a.md", "a")
	writeFile(t, dir, "locked/b.md", "b")
	locked := filepath.Join(dir, "locked")
	before, err := os.Stat(locked)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(locked, 0))
	t.Cleanup(func() { require.NoError(t, os.Chmod(locked, before.Mode())) })
	root := openFolder(t, dir)

	c, err := readFolder(t.Context(), root, defaultMaxFileBytes, contents{})
	require.NoError(t, err)
	require.Contains(t, c.failures, "locked")
	require.True(t, c.incomplete())

	c, err = readFolder(t.Context(), root, defaultMaxFileBytes, contents{}, compiled(t, "locked")...)
	require.NoError(t, err)
	require.Empty(t, c.failures)
	require.False(t, c.incomplete())
	require.Len(t, c.leftOut, 1, "only the folder is left out")
	require.Equal(t, map[string]string{"a.md": "a.md"}, c.names)
	require.Contains(t, c.leftOut, "locked")
}

// A document that the service refused or still processes is a document like any other when its file is left out.
func TestDocumentsInEveryStatusFollowALeftOutFile(t *testing.T) {
	dir := leftOutFolder(t, "*.xlsx")
	writeFile(t, dir, "broken.xlsx", "formula")
	writeFile(t, dir, "slow.xlsx", "slow")
	var s service
	failed := s.store(testFolder, "broken.xlsx", "formula")
	s.documents[s.find(failed)]["status"] = statusFailed
	slow := s.store(testFolder, "slow.xlsx", "slow")
	s.documents[s.find(slow)]["status"] = "processing"

	got := s.run(t, "apply", dir)
	require.Equal(t, exitDifferent, got.code, got.stdout+got.stderr)
	require.Contains(t, got.stdout, "keep     broken.xlsx (left out by \"*.xlsx\"; needs --delete-up-to 2; "+failed+")\n")
	require.Contains(t, got.stdout, "keep     slow.xlsx (left out by \"*.xlsx\"; needs --delete-up-to 2; "+slow+")\n")
	require.Empty(t, s.writes())

	got = s.run(t, "apply", "--delete-up-to", "2", dir)
	require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
	require.Empty(t, s.documents)
}
