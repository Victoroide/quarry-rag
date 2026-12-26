package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/google/uuid"
)

// report is the result of one command.
type report struct {
	Folder     uuid.UUID `json:"folder"`
	Collection string    `json:"collection"`
	// Counts has every kind of action, also with 0, and the entries that need none.
	Counts           map[string]int `json:"counts"`
	ForeignDocuments int            `json:"foreign_documents"`
	Actions          []action       `json:"actions"`
	// NotUTF8 is the number of text files that are not valid UTF-8, and TextEncoding the
	// encoding in which the settings file has them read.
	NotUTF8      int    `json:"not_utf8"`
	TextEncoding string `json:"text_encoding,omitempty"`
	// LeftOut lists the files and folders that a pattern of leave_out names. It is the
	// same in plan and apply, and has no actions: only the documents of such files do.
	LeftOut []leftOutEntry `json:"left_out,omitempty"`
	// UnmatchedPatterns are the patterns that fitted nothing, which can be a typing error.
	UnmatchedPatterns []string `json:"unmatched_patterns,omitempty"`
	// Error is the reason why the run ended early.
	Error string `json:"error,omitempty"`
}

func newReport(s settings, folder contents, foreign int, actions []action) report {
	r := report{Folder: s.Folder, Collection: s.Collection, Counts: map[string]int{}, ForeignDocuments: foreign, Actions: actions, NotUTF8: len(folder.encoded), TextEncoding: s.TextEncoding}
	for _, kind := range actionKinds {
		r.Counts[string(kind)] = 0
	}
	r.Counts["skipped"] = len(folder.skipped)
	r.Counts["left_out"] = len(folder.leftOut)
	r.LeftOut, r.UnmatchedPatterns = folder.leftOutList(), folder.unmatched
	if len(r.LeftOut) == 0 {
		r.LeftOut = nil
	}
	changed := map[string]bool{}
	for _, a := range actions {
		r.Counts[string(a.Kind)]++
		// The two other kinds are about a document, not about the file at its path.
		changed[a.Path] = changed[a.Path] || a.Kind != actionDelete && a.Kind != actionKeep
	}
	r.Counts["unchanged"] = 0
	for path := range folder.digests {
		if !changed[path] {
			r.Counts["unchanged"]++
		}
	}
	return r
}

func (r report) write(w io.Writer, asJSON bool) error {
	if asJSON {
		return r.writeJSON(w)
	}
	return r.writeText(w)
}

func (r report) writeJSON(w io.Writer) error {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	return encoder.Encode(r)
}

// hiddenText says what became of the hidden parts of a workbook.
func hiddenText(hidden *client.HiddenParts) string {
	if hidden == nil {
		return ""
	}
	var parts []string
	if hidden.Sheets > 0 {
		parts = append(parts, fmt.Sprintf("hidden sheets left out: %d", hidden.Sheets))
	}
	if hidden.Rows > 0 {
		parts = append(parts, fmt.Sprintf("hidden rows read: %d", hidden.Rows))
	}
	if hidden.Columns > 0 {
		parts = append(parts, fmt.Sprintf("hidden columns read: %d", hidden.Columns))
	}
	return strings.Join(parts, ", ")
}

// maxNamedFiles is the number of attached files in a line. A stranger chooses how many there are.
const maxNamedFiles = 20

// attachedText names the files of a message, which are documents only if somebody uploads them.
func attachedText(files []client.Attachment) string {
	if len(files) == 0 {
		return ""
	}
	names := make([]string, 0, maxNamedFiles+1)
	for _, file := range files[:min(len(files), maxNamedFiles)] {
		names = append(names, cmp.Or(file.Name, file.Type))
	}
	if more := len(files) - maxNamedFiles; more > 0 {
		names = append(names, fmt.Sprintf("and %d more", more))
	}
	return "attached files not read: " + strings.Join(names, ", ")
}

func (r report) writeText(w io.Writer) error {
	var text strings.Builder
	for _, a := range r.Actions {
		fmt.Fprintf(&text, "%-8s %s", a.Kind, printable(a.Path))
		var details []string
		if a.From != "" {
			details = append(details, "from "+printable(a.From))
		}
		for _, detail := range []string{a.Reason, a.Error, hiddenText(a.Hidden), attachedText(a.Attachments), a.DocumentID} {
			if detail != "" {
				details = append(details, printable(detail))
			}
		}
		if len(details) > 0 {
			fmt.Fprintf(&text, " (%s)", strings.Join(details, "; "))
		}
		text.WriteByte('\n')
	}
	for _, entry := range r.LeftOut {
		kind := "file"
		if entry.Folder {
			kind = "folder"
		}
		fmt.Fprintf(&text, "%-8s %s (%s; pattern %s)\n", "left out", printable(entry.Path), kind, strconv.Quote(entry.Pattern))
	}
	counts := []string{fmt.Sprintf("%d unchanged", r.Counts["unchanged"])}
	for _, kind := range actionKinds {
		if n := r.Counts[string(kind)]; n > 0 {
			counts = append(counts, fmt.Sprintf("%d %s", n, kind))
		}
	}
	leftOut := ""
	if n := r.Counts["left_out"]; n > 0 {
		leftOut = fmt.Sprintf(", %d left out", n)
	}
	fmt.Fprintf(&text, "%s, %d skipped%s. Collection %s: %d documents of others.\n", strings.Join(counts, ", "), r.Counts["skipped"], leftOut, printable(r.Collection), r.ForeignDocuments)
	if len(r.UnmatchedPatterns) > 0 {
		quoted := make([]string, len(r.UnmatchedPatterns))
		for i, p := range r.UnmatchedPatterns {
			quoted[i] = strconv.Quote(p)
		}
		fmt.Fprintf(&text, "Patterns in leave_out that fit nothing, which can be a typing error: %s.\n", strings.Join(quoted, ", "))
	}
	switch {
	case r.NotUTF8 > 0 && r.TextEncoding != "":
		fmt.Fprintf(&text, "Text files that are not UTF-8 and are read as %s: %d.\n", r.TextEncoding, r.NotUTF8)
	case r.NotUTF8 > 0:
		fmt.Fprintf(&text, "Text files that are not UTF-8: %d. The service refuses them unless text_encoding in %s names their encoding.\n", r.NotUTF8, settingsName)
	}
	_, err := io.WriteString(w, text.String())
	return err
}

// printable quotes a text that could change the terminal or break the line.
func printable(text string) string {
	if strings.ContainsFunc(text, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return strconv.Quote(text)
	}
	return text
}

// printableLines is printable for a text of several lines.
func printableLines(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = printable(line)
	}
	return strings.Join(lines, "\n")
}
