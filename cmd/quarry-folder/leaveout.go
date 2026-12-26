package main

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

const (
	// maxLeaveOut is the number of patterns that the settings file may have.
	maxLeaveOut = 100
	// globCharacters are the characters of a pattern that stand for other characters or escape one.
	globCharacters = `*?[\`
	// maxShownPattern is the length of a pattern in a message.
	maxShownPattern = 60
)

// pattern is one entry of leave_out, ready to be matched against the keys of a scan.
type pattern struct {
	// text is the entry as written. Messages and the output show it.
	text string
	// glob is what path.Match gets: the text in the Unicode form NFC, without the
	// leading ./ or /, and with ** as the last part turned into *.
	glob string
	// anchored means that the glob fits the path from the top, not the name at every level.
	anchored bool
	// literal means that the glob has no character that stands for others.
	literal bool
	// prefix and suffix are what every name that fits starts and ends with.
	prefix, suffix string
}

// compileLeaveOut checks the entries of leave_out and prepares them. It refuses
// what it cannot give a clear meaning, so that no entry is ignored in silence.
func compileLeaveOut(texts []string) ([]pattern, error) {
	if len(texts) > maxLeaveOut {
		return nil, fmt.Errorf("leave_out has %d patterns, and at most %d are allowed", len(texts), maxLeaveOut)
	}
	var patterns []pattern
	for i, text := range texts {
		if text == "" {
			return nil, fmt.Errorf("leave_out: pattern %d is empty", i+1)
		}
		p, err := compilePattern(text)
		if err != nil {
			return nil, err
		}
		patterns = append(patterns, p)
	}
	return patterns, nil
}

func compilePattern(text string) (pattern, error) {
	fail := func(format string, args ...any) (pattern, error) {
		return pattern{}, fmt.Errorf("leave_out %s %s", shown(text), fmt.Sprintf(format, args...))
	}
	if len(text) > maxPathBytes {
		return fail("is longer than a path can be, %d bytes", maxPathBytes)
	}
	if !utf8.ValidString(text) {
		return fail("is not valid UTF-8")
	}
	glob, anchored := norm.NFC.String(text), false
	if rest, found := strings.CutPrefix(glob, "./"); found {
		glob, anchored = rest, true
	} else if rest, found := strings.CutPrefix(glob, "/"); found {
		glob, anchored = rest, true
	}
	switch {
	case glob == "":
		return fail("names nothing after the /")
	case strings.HasSuffix(glob, "/"):
		return fail("ends with /; write the name alone for a file or folder at every level, or begin with / for the top level only")
	}
	parts := strings.Split(glob, "/")
	for i, part := range parts {
		switch {
		case part == "":
			return fail("has an empty part between two /")
		case part == "." || part == "..":
			return fail("has a part . or ..; write the path from the top of the folder")
		case part == "**" && len(parts) == 1:
			return fail("has ** without a folder before it, as in a/**; write * for every name")
		case part == "**" && i == len(parts)-1:
			// A folder that fits is not entered, so the names directly below it are enough.
			parts[i] = "*"
		case strings.Contains(part, "**"):
			return fail("has ** where only a/** is known; a pattern without / already fits at every level")
		}
	}
	glob = strings.Join(parts, "/")
	if err := checkEscapes(glob); err != nil {
		return fail("%v", err)
	}
	if _, err := path.Match(glob, ""); err != nil {
		return fail("is not a valid pattern: %v", err)
	}
	p := pattern{text: text, glob: glob, anchored: anchored || len(parts) > 1}
	if first := strings.IndexAny(glob, globCharacters); first < 0 {
		p.literal = true
	} else {
		p.prefix = glob[:first]
		p.suffix = glob[strings.LastIndexAny(glob, globCharacters+"]")+1:]
	}
	return p, nil
}

// checkEscapes refuses a backslash that does not escape a character of the pattern. On
// some systems it separates folders, and here it would silently be part of a name.
func checkEscapes(glob string) error {
	for i := 0; i < len(glob); i++ {
		if glob[i] != '\\' {
			continue
		}
		if i+1 == len(glob) || !strings.ContainsRune(`*?[]\`, rune(glob[i+1])) {
			return errors.New(`has a backslash that escapes nothing; \ may only come before one of * ? [ ] \, and folders are separated by /`)
		}
		i++
	}
	return nil
}

// shown quotes a pattern for a message and cuts a long one.
func shown(text string) string {
	if utf8.RuneCountInString(text) > maxShownPattern {
		return strconv.Quote(string([]rune(text)[:maxShownPattern])) + "..."
	}
	return strconv.Quote(text)
}

// fits reports whether the entry with this key, in the Unicode form NFC, is left out by the pattern.
func (p pattern) fits(key, base string) bool {
	subject := base
	if p.anchored {
		subject = key
	}
	if p.literal {
		return subject == p.glob
	}
	if len(subject) < len(p.prefix)+len(p.suffix) || !strings.HasPrefix(subject, p.prefix) || !strings.HasSuffix(subject, p.suffix) {
		return false
	}
	// The glob was checked when the pattern was compiled.
	ok, _ := path.Match(p.glob, subject)
	return ok
}

// leftOutEntry is a file or folder that a pattern leaves out.
type leftOutEntry struct {
	Path    string `json:"path"`
	Pattern string `json:"pattern"`
	// Folder is set for a folder, which was not entered.
	Folder bool `json:"folder,omitempty"`
}

// leaveOutHits remembers which patterns fitted an entry of a scan.
type leaveOutHits []bool

// first returns the first pattern that fits the entry, and notes every pattern that does.
func (h leaveOutHits) first(patterns []pattern, key string) (found string, ok bool) {
	base := path.Base(key)
	for i, p := range patterns {
		// A pattern that fitted before need not be tried again once another one named the entry.
		if ok && h[i] || !p.fits(key, base) {
			continue
		}
		h[i] = true
		if !ok {
			found, ok = p.text, true
		}
	}
	return found, ok
}

// unmatched returns the patterns that fitted nothing, in the order of the settings file.
func (h leaveOutHits) unmatched(patterns []pattern) []string {
	var texts []string
	for i, p := range patterns {
		if !h[i] && !slices.Contains(texts, p.text) {
			texts = append(texts, p.text)
		}
	}
	return texts
}

// leftOutAt reports whether the path or a folder above it was left out.
func (c contents) leftOutAt(name string) bool {
	return c.leftOutBy(name) != ""
}

// leftOutBy returns the pattern that left out the path or a folder above it.
func (c contents) leftOutBy(name string) string {
	for name != "" && name != "." {
		if entry, left := c.leftOut[name]; left {
			return entry.Pattern
		}
		name = name[:max(strings.LastIndexByte(name, '/'), 0)]
	}
	return ""
}

// leftOutList returns what was left out, ordered by path.
func (c contents) leftOutList() []leftOutEntry {
	entries := make([]leftOutEntry, 0, len(c.leftOut))
	for _, entry := range c.leftOut {
		entries = append(entries, entry)
	}
	slices.SortFunc(entries, func(a, b leftOutEntry) int { return strings.Compare(a.Path, b.Path) })
	return entries
}
