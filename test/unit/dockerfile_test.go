package unit

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/stretchr/testify/require"
)

var (
	// dockerHeredocWord matches a word that opens a heredoc; group 1 is "-" for
	// "<<-" and group 2 the delimiter, which is empty when the word has none.
	dockerHeredocWord = regexp.MustCompile(`^\d*<<(-?)\s*([^<]*)$`)
	// dockerPlainExpansion matches "${name}", which BuildKit reads without
	// changing how the rest of the instruction splits into words.
	dockerPlainExpansion = regexp.MustCompile(`\$\{(?:[A-Za-z_][A-Za-z0-9_]*|\d+|[-@*#?$!])\}`)
	// dockerDirective matches a parser directive after its "#"; group 1 is the
	// name and group 2 the value.
	dockerDirective = regexp.MustCompile(`^([a-zA-Z][a-zA-Z0-9]*)\s*=\s*(.+?)\s*$`)
	// dockerNameEnd matches the blanks that end an instruction name; other white
	// space does not.
	dockerNameEnd = regexp.MustCompile(`[\t\v\f\r ]+`)
)

func dockerStages(t *testing.T) map[string]string {
	t.Helper()
	data, err := os.ReadFile("../../Dockerfile")
	require.NoError(t, err)
	stages := splitDockerStages(string(data))
	require.NotEmpty(t, stages)
	return stages
}

// dockerNamedStage is a named stage of a Dockerfile: its name as written after
// AS and its text, from the first line of its FROM instruction to the next named
// stage.
type dockerNamedStage struct {
	name string
	text string
}

// splitDockerStages maps each named stage of a Dockerfile to its text, as
// dockerStageList reads them. A later stage of the same name replaces an
// earlier one.
func splitDockerStages(text string) map[string]string {
	stages := map[string]string{}
	for _, stage := range dockerStageList(text) {
		stages[stage.name] = stage.text
	}
	return stages
}

// dockerStageList returns the named stages of a Dockerfile in file order. A
// stage starts on the first line of a FROM instruction that names it
// (dockerFroms) and runs to the next one, so a FROM that names no stage stays
// in the stage before it.
func dockerStageList(text string) []dockerNamedStage {
	rawLines := strings.SplitAfter(text, "\n")
	var named []dockerFromInstruction
	for _, from := range dockerFroms(dockerLines(text)) {
		if from.stage != "" {
			named = append(named, from)
		}
	}
	var stages []dockerNamedStage
	for index, from := range named {
		end := len(rawLines)
		if index+1 < len(named) {
			end = named[index+1].line
		}
		stages = append(stages, dockerNamedStage{name: from.stage, text: strings.Join(rawLines[from.line:end], "")})
	}
	return stages
}

// dockerParentStage returns the index of the stage that the FROM of
// stages[index] names, as BuildKit looks it up: the latest stage declared before
// it with that name. Any other name, the stage's own and that of a later stage
// included, refers to an image. Names are compared without case; BuildKit
// lowercases declared names and refuses a FROM name in capitals that matches
// none, so the two differ only for a Dockerfile that does not build.
func dockerParentStage(stages []dockerNamedStage, index int, image string) (int, bool) {
	for parent := index - 1; parent >= 0; parent-- {
		if strings.EqualFold(stages[parent].name, image) {
			return parent, true
		}
	}
	return 0, false
}

// dockerFromInstruction is a FROM instruction of a Dockerfile as dockerFromArgs
// reads its arguments. line is the index of the line it starts on, and stage is
// empty when it names no stage.
type dockerFromInstruction struct {
	line  int
	flags []string
	image string
	stage string
	ok    bool
}

// dockerFroms returns the FROM instructions of the lines of a Dockerfile in file
// order, as scanDockerfile reads instructions and dockerSplitInstruction names
// them: FROM in any letter case after any leading white space, with
// continuation lines joined and heredoc bodies skipped.
func dockerFroms(lines []string) []dockerFromInstruction {
	_, instructions, starts, _ := scanDockerfile(lines)
	var froms []dockerFromInstruction
	for i, instruction := range instructions {
		name, args := dockerSplitInstruction(instruction)
		if !strings.EqualFold(name, "FROM") {
			continue
		}
		flags, image, stage, ok := dockerFromArgs(args)
		froms = append(froms, dockerFromInstruction{line: starts[i], flags: flags, image: image, stage: stage, ok: ok})
	}
	return froms
}

// dockerFromArgs reads the arguments of a FROM instruction as BuildKit does: its
// flags (dockerFlags), then words split at blanks (dockerNameEnd). BuildKit
// accepts one word, the image, or three: the image, AS in any letter case and
// the stage name. ok is false for any other form, which fails the build.
func dockerFromArgs(args string) (flags []string, image, stage string, ok bool) {
	flags, rest := dockerFlags(args)
	words := dockerNameEnd.Split(rest, -1)
	switch {
	case len(words) == 1 && words[0] != "":
		return flags, words[0], "", true
	case len(words) == 3 && strings.EqualFold(words[1], "as"):
		return flags, words[0], words[2], true
	}
	return flags, "", "", false
}

// dockerLines splits a Dockerfile into its lines without their line endings or
// a leading byte order mark.
func dockerLines(text string) []string {
	lines := strings.Split(strings.TrimPrefix(text, "\ufeff"), "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], "\r")
	}
	return lines
}

// dockerHeredocLines marks the lines of a Dockerfile that belong to a heredoc.
func dockerHeredocLines(lines []string) []bool {
	inHeredoc, _, _, _ := scanDockerfile(lines)
	return inHeredoc
}

// scanDockerfile reads the lines of a Dockerfile as BuildKit does. It returns
// the instructions, each joined with its continuation lines, with the index of
// the line each starts on, and marks the lines that belong to a heredoc. An
// instruction starts on its first line that is neither blank nor a comment.
//
// Comment lines and blank lines are skipped, also inside a continuation. A line
// continues when it ends in one backslash, which blanks may follow; after two
// it does not.
//
// A RUN, COPY or ADD instruction, alone or after ONBUILD and in any letter
// case, opens a heredoc with each word made of optional digits, "<<", an
// optional "-", optional blanks and a delimiter without "<", unless the
// instruction ends inside a quote. The body and the delimiter line are marked,
// up to the first line equal to the delimiter, after its leading tabs for "<<-".
// A body without its delimiter runs to the end.
//
// Where BuildKit may split the words otherwise, lines are marked without being
// read: all after a RUN, COPY or ADD instruction that holds "<<" and an
// expansion other than "${name}", and all of a file that changes the escape
// character. read is the number of leading lines read as instructions: all of
// them, unless the scanner stopped, and then none for a changed escape
// character, or up to and including the instruction that held the expansion.
func scanDockerfile(lines []string) (inHeredoc []bool, instructions []string, starts []int, read int) {
	inHeredoc = make([]bool, len(lines))
	if !dockerDefaultEscape(lines) {
		markAll(inHeredoc)
		return inHeredoc, nil, nil, 0
	}
	var instruction strings.Builder
	start := -1
	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if start < 0 {
			start = i
		}
		if head, ok := strings.CutSuffix(strings.TrimRight(lines[i], " \t"), `\`); ok && !strings.HasSuffix(head, `\`) {
			instruction.WriteString(head)
			continue
		}
		instruction.WriteString(lines[i])
		text := instruction.String()
		instruction.Reset()
		instructions = append(instructions, text)
		starts = append(starts, start)
		start = -1

		if !slices.Contains([]string{"RUN", "COPY", "ADD"}, dockerHeredocInstruction(text)) {
			continue
		}
		words, closed := dockerWords(text, true)
		if strings.Contains(text, "<<") && strings.Count(text, "${") != len(dockerPlainExpansion.FindAllString(text, -1)) {
			markAll(inHeredoc[i+1:])
			return inHeredoc, instructions, starts, i + 1
		}
		if !closed {
			continue
		}
		for _, word := range words {
			heredoc := dockerHeredocWord.FindStringSubmatch(word)
			if heredoc == nil {
				continue
			}
			delimiter := dockerLexWord(heredoc[2])
			if delimiter == "" {
				continue
			}
			for i+1 < len(lines) {
				i++
				inHeredoc[i] = true
				line := lines[i]
				if heredoc[1] == "-" {
					line = strings.TrimLeft(line, "\t")
				}
				if line == delimiter {
					break
				}
			}
		}
	}
	// The file may end inside a continuation.
	if instruction.Len() > 0 {
		instructions = append(instructions, instruction.String())
		starts = append(starts, start)
	}
	return inHeredoc, instructions, starts, len(lines)
}

// dockerSplitInstruction splits an instruction into its name and arguments as
// BuildKit does: it trims the text and cuts it once at the first run of blanks
// (dockerNameEnd). Other white space, such as a no-break space, stays in the
// name or at the start of the arguments, where BuildKit's flag reader sees it.
func dockerSplitInstruction(text string) (name, args string) {
	parts := dockerNameEnd.Split(strings.TrimSpace(text), 2)
	if len(parts) == 2 {
		return parts[0], parts[1]
	}
	return parts[0], ""
}

// dockerHeredocInstruction returns the name, in upper case, of the instruction
// whose heredocs BuildKit reads: that of text, or after ONBUILD the one it
// wraps.
func dockerHeredocInstruction(text string) string {
	name, args := dockerSplitInstruction(text)
	if args != "" && strings.EqualFold(name, "ONBUILD") {
		name, _ = dockerSplitInstruction(args)
	}
	return strings.ToUpper(name)
}

func markAll(marks []bool) {
	for i := range marks {
		marks[i] = true
	}
}

// dockerDefaultEscape reports whether the parser directives at the top of a
// Dockerfile leave the backslash as the escape character.
func dockerDefaultEscape(lines []string) bool {
	for _, line := range lines {
		comment, ok := strings.CutPrefix(strings.TrimSpace(line), "#")
		if !ok {
			return true
		}
		directive := dockerDirective.FindStringSubmatch(strings.TrimSpace(comment))
		if directive == nil {
			return true
		}
		switch strings.ToLower(directive[1]) {
		case "escape":
			return directive[2] == `\`
		case "syntax", "check":
		default:
			return true
		}
	}
	return true
}

// dockerLexWord reads raw as BuildKit's shell lexer reads one word that holds
// no expansion: a byte order mark at its start is dropped, quotes are removed,
// outside them a backslash keeps the next character and a final one is dropped,
// single quotes keep everything, and inside double quotes a backslash is
// removed only before `"`, "$" or another backslash. BuildKit reads a heredoc
// delimiter, a WORKDIR path and each COPY or ADD source and destination this
// way; the lexer skips a byte order mark at the start of each input it reads.
func dockerLexWord(raw string) string {
	raw = strings.TrimPrefix(raw, "\ufeff")
	var name strings.Builder
	var quote rune
	runes := []rune(raw)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case quote != 0 && r == quote:
			quote = 0
		case quote == '\'':
			name.WriteRune(r)
		case r == '\\' && quote == 0:
			if i+1 < len(runes) {
				i++
				name.WriteRune(runes[i])
			}
		case r == '\\' && i+1 < len(runes) && strings.ContainsRune(`"$\`, runes[i+1]):
			i++
			name.WriteRune(runes[i])
		case quote == 0 && (r == '\'' || r == '"'):
			quote = r
		default:
			name.WriteRune(r)
		}
	}
	return name.String()
}

// dockerOnbuildTriggers returns the instructions that the ONBUILD instructions
// of stage wrap, in order, read as BuildKit reads a trigger: as a Dockerfile of
// its own. stage ends at its next FROM; a FROM, ONBUILD or MAINTAINER trigger,
// which BuildKit rejects, is left out.
func dockerOnbuildTriggers(stage string) []dockerInstruction {
	var triggers []dockerInstruction
	for i, instr := range dockerfileInstructions(stage) {
		if i > 0 && instr.keyword == "FROM" {
			break
		}
		if instr.keyword != "ONBUILD" {
			continue
		}
		for _, trigger := range dockerfileInstructions(instr.args) {
			if !slices.Contains([]string{"FROM", "ONBUILD", "MAINTAINER"}, trigger.keyword) {
				triggers = append(triggers, trigger)
			}
		}
	}
	return triggers
}

// dockerWords splits an instruction into words as BuildKit does: white space
// outside quotes separates words, quotes stay in the word, and a backslash
// outside single quotes keeps the next character in it. With heredocs, the
// blanks after an unquoted "<<" also stay in its word, as when BuildKit looks
// for heredocs. closed is false when the instruction ends inside a quote.
func dockerWords(instruction string, heredocs bool) (words []string, closed bool) {
	var word strings.Builder
	var quote rune
	escaped := false
	runes := []rune(instruction)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case escaped:
			escaped = false
		case r == '\\' && quote != '\'':
			escaped = true
		case quote != 0:
			if r == quote {
				quote = 0
			}
		case r == '\'' || r == '"':
			quote = r
		case heredocs && r == '<' && i+1 < len(runes) && runes[i+1] == '<':
			word.WriteString("<<")
			for i++; i+1 < len(runes) && strings.ContainsRune(" \t\r", runes[i+1]); i++ {
				word.WriteRune(runes[i+1])
			}
			continue
		case unicode.IsSpace(r):
			if word.Len() > 0 {
				words = append(words, word.String())
				word.Reset()
			}
			continue
		}
		word.WriteRune(r)
	}
	if word.Len() > 0 {
		words = append(words, word.String())
	}
	return words, quote == 0
}

// dockerFlags splits the leading flags of an instruction's arguments from the
// rest as BuildKit does, one byte at a time. A byte ends a word when
// unicode.IsSpace accepts it as a rune, so the bytes 0x85 and 0xA0 inside a
// UTF-8 character also do. A word is a flag when it starts with "--"; quotes
// inside it group white space and are removed, a backslash keeps the next byte
// and is removed, a final backslash is dropped, and a word that is only "--"
// ends the flags without being one. Bytes are written as runes, as BuildKit
// writes them. rest is trimmed of white space, and empty when the flags run to
// the end.
func dockerFlags(args string) (flags []string, rest string) {
	const (
		inSpaces = iota
		inWord
		inQuote
	)
	phase := inSpaces
	var word strings.Builder
	var quote byte
	blankOK := false
	for pos := 0; pos <= len(args); pos++ {
		var b byte
		if pos < len(args) {
			b = args[pos]
		}
		if phase == inSpaces {
			if pos == len(args) {
				break
			}
			if unicode.IsSpace(rune(b)) {
				continue
			}
			if !strings.HasPrefix(args[pos:], "--") {
				return flags, strings.TrimSpace(args[pos:])
			}
			phase = inWord
		}
		switch {
		case pos == len(args):
			if w := word.String(); w != "--" && (blankOK || w != "") {
				flags = append(flags, w)
			}
		case phase == inWord && unicode.IsSpace(rune(b)):
			w := word.String()
			if w == "--" {
				return flags, strings.TrimSpace(args[pos:])
			}
			if blankOK || w != "" {
				flags = append(flags, w)
			}
			word.Reset()
			blankOK = false
			phase = inSpaces
		case phase == inWord && (b == '\'' || b == '"'):
			quote, blankOK, phase = b, true, inQuote
		case phase == inQuote && b == quote:
			phase = inWord
		case b == '\\':
			if pos+1 < len(args) {
				pos++
				word.WriteRune(rune(args[pos]))
			} else {
				phase = inWord
			}
		default:
			word.WriteRune(rune(b))
		}
	}
	return flags, ""
}

// dockerMountsSetShellStartup reports whether a RUN instruction's flags, as
// dockerFlags returns them, may set a shell startup name for that RUN: BuildKit
// reads each --mount value as CSV after expanding build arguments, so a value
// that holds "$", a quote or a backslash may set any name, and a field
// env=NAME (key in any case) sets NAME.
func dockerMountsSetShellStartup(flags []string) bool {
	for _, flag := range flags {
		value, ok := strings.CutPrefix(flag, "--mount=")
		if !ok {
			continue
		}
		if strings.ContainsAny(value, "$\"'\\") {
			return true
		}
		for _, field := range strings.Split(value, ",") {
			key, name, _ := strings.Cut(field, "=")
			if strings.EqualFold(key, "env") && isShellStartupName(name) {
				return true
			}
		}
	}
	return false
}

func TestDockerFlags(t *testing.T) {
	const mount = "--mount=type=cache,target="
	tests := []struct {
		name  string
		args  string
		flags []string
		rest  string
	}{
		{name: "a vertical tab ends a flag", args: mount + "/root/.cache\vecho go vet ./...", flags: []string{mount + "/root/.cache"}, rest: "echo go vet ./..."},
		{name: "a form feed ends a flag", args: mount + "/root/.cache\fecho go vet ./...", flags: []string{mount + "/root/.cache"}, rest: "echo go vet ./..."},
		{name: "a byte of a non-ASCII letter ends a flag", args: mount + "/x\u00e0echo go vet ./...", flags: []string{mount + "/x\u00c3"}, rest: "echo go vet ./..."},
		{name: "a no-break space ends a flag", args: mount + "/x\u00a0echo go vet ./...", flags: []string{mount + "/x\u00c2"}, rest: "echo go vet ./..."},
		{name: "quotes group a flag value", args: `--mount="type=bind,target=/a b" go vet ./...`, flags: []string{"--mount=type=bind,target=/a b"}, rest: "go vet ./..."},
		{name: "an escaped blank stays in a flag", args: mount + `/a\ echo go vet ./...`, flags: []string{mount + "/a echo"}, rest: "go vet ./..."},
		{name: "quotes glued inside a flag", args: mount + `/a"b c"d go vet ./...`, flags: []string{mount + "/ab cd"}, rest: "go vet ./..."},
		{name: "a lone double dash ends the flags", args: "-- go vet ./...", rest: "go vet ./..."},
		{name: "an empty quoted pair after the dashes ends the flags", args: `--"" go vet ./...`, rest: "go vet ./..."},
		{name: "an unclosed quote runs to the end", args: `--x="a b go vet ./...`, flags: []string{"--x=a b go vet ./..."}},
		{name: "flags only", args: "--network=none", flags: []string{"--network=none"}},
		{name: "a quoted flag word is no flag", args: `"--from=x" . /app`, rest: `"--from=x" . /app`},
		{name: "two flags split by a vertical tab", args: "--link\v--from=x . /app", flags: []string{"--link", "--from=x"}, rest: ". /app"},
		{name: "an escaped letter in a flag name", args: `--fr\om=x . /app`, flags: []string{"--from=x"}, rest: ". /app"},
		{name: "no flags", args: "go vet ./...", rest: "go vet ./..."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			flags, rest := dockerFlags(tt.args)
			require.Equal(t, tt.flags, flags)
			require.Equal(t, tt.rest, rest)
		})
	}
}

// FuzzDockerFlags checks what holds for any arguments: a flag starts with "--"
// and is not only "--", and the rest is trimmed text of the arguments.
func FuzzDockerFlags(f *testing.F) {
	for _, seed := range []string{
		"", "-", "--", "-- x", `--x="a b`, `--x=\`, `--x="\`, "--mount=target=/x\u00e0echo hi", "--a\v--b c",
		`--from="x" . /app`, "go vet ./...",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, args string) {
		flags, rest := dockerFlags(args)
		for _, flag := range flags {
			require.True(t, strings.HasPrefix(flag, "--") && flag != "--", "flag %q of %q", flag, args)
		}
		require.Equal(t, strings.TrimSpace(rest), rest)
		require.Contains(t, args, rest)
	})
}

func FuzzDockerSplitInstruction(f *testing.F) {
	for _, seed := range []string{
		"", "RUN", "RUN go vet", "  run\t\tgo vet  ", "RUN\u00a0go vet", "RUN \u00a0--mount=x go", "\u00a0RUN x", "RUN\vgo",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, text string) {
		name, args := dockerSplitInstruction(text)
		require.False(t, dockerNameEnd.MatchString(name), "name %q of %q", name, text)
		require.Equal(t, name == "", strings.TrimSpace(text) == "", "name %q of %q", name, text)
		require.True(t, strings.HasPrefix(strings.TrimSpace(text), name), "name %q of %q", name, text)
		if args != "" {
			// Splitting the text again gives the same parts.
			again, againArgs := dockerSplitInstruction(name + " " + args)
			require.Equal(t, name, again)
			require.Equal(t, args, againArgs)
		}
	})
}

func FuzzDockerMountsSetShellStartup(f *testing.F) {
	for _, seed := range []string{
		"", "--mount=type=secret,id=b,env=BASH_ENV", "--mount=type=cache,target=/c", "--mount=env=$N", "--network=none", "--mount=ENV=CDPATH,x",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, flag string) {
		got := dockerMountsSetShellStartup([]string{flag})
		if value, ok := strings.CutPrefix(flag, "--mount="); !ok || !strings.ContainsAny(value, "$\"'\\") && len(mentionedShellStartupNames(value)) == 0 {
			require.False(t, got, "flag %q", flag)
		}
		if strings.HasPrefix(flag, "--mount=") && strings.ContainsAny(flag, "$\"'\\") {
			require.True(t, got, "flag %q", flag)
		}
	})
}

func TestDockerHeredocLines(t *testing.T) {
	tests := []struct {
		name       string
		dockerfile string
		want       []int
	}{
		{name: "no heredoc", dockerfile: "FROM golang\nRUN go vet ./...\n"},
		{name: "a run heredoc", dockerfile: "RUN <<EOF\necho hi\nEOF\nRUN true", want: []int{2, 3}},
		{name: "a marker after a command", dockerfile: "RUN echo <<EOF\nWORKDIR /\nEOF", want: []int{2, 3}},
		{name: "an add heredoc in any case", dockerfile: "Add <<EOF /x\na\nEOF", want: []int{2, 3}},
		{name: "a lowercase copy heredoc", dockerfile: "copy <<EOF /x\na\nEOF", want: []int{2, 3}},
		{name: "a tab-stripped body and delimiter", dockerfile: "RUN <<-EOF\n\ta\n\t\tEOF\nRUN true", want: []int{2, 3}},
		{name: "a delimiter after tabs does not end a plain heredoc", dockerfile: "RUN <<EOF\n\tEOF\nEOF", want: []int{2, 3}},
		{name: "a delimiter after spaces does not end a tab-stripped heredoc", dockerfile: "RUN <<-EOF\n  EOF\nEOF", want: []int{2, 3}},
		{name: "a quoted delimiter with a blank", dockerfile: "RUN <<\"E F\"\nE\nE F\nRUN true", want: []int{2, 3}},
		{name: "windows line endings", dockerfile: "RUN <<EOF\r\nWORKDIR /app\r\nEOF\r\nRUN true\r\n", want: []int{2, 3}},
		{name: "two heredocs", dockerfile: "RUN <<A cat && <<B cat\na\nA\nb\nB\nRUN true", want: []int{2, 3, 4, 5}},
		{name: "heredocs on successive instructions", dockerfile: "RUN <<A\na\nA\nRUN <<B\nb\nB", want: []int{2, 3, 5, 6}},
		{name: "a comment inside a continuation", dockerfile: "RUN cat \\\n# note\n  <<EOF\na\nEOF", want: []int{4, 5}},
		{name: "a continuation joins without a blank", dockerfile: "RUN cat\\\n<<EOF\nWORKDIR /"},
		{name: "a continuation joins a split marker", dockerfile: "RUN cat <\\\n<EOF\na\nEOF", want: []int{3, 4}},
		{name: "an escaped blank before a marker", dockerfile: "RUN echo a\\ <<EOF\nWORKDIR /"},
		{name: "a double-quoted marker with an escaped quote", dockerfile: "RUN echo \"a\\\" <<EOF\"\nWORKDIR /"},
		{name: "a quote closed before the marker", dockerfile: "RUN echo 'a\\' <<EOF\nWORKDIR /\nEOF", want: []int{2, 3}},
		{name: "a marker glued to a word is not a heredoc", dockerfile: "RUN cat<<EOF\nWORKDIR /"},
		{name: "a quoted marker is not a heredoc", dockerfile: "RUN echo '<<EOF'\nWORKDIR /"},
		{name: "a here-string is not a heredoc", dockerfile: "RUN cat <<<EOF\nWORKDIR /"},
		{name: "an empty delimiter is not a heredoc", dockerfile: "RUN cat <<''\nWORKDIR /"},
		{name: "another instruction has no heredoc", dockerfile: "ENTRYPOINT <<EOF\nWORKDIR /"},
		{name: "a comment line with a marker", dockerfile: "# RUN <<EOF\nWORKDIR /"},
		{name: "a blank before the delimiter", dockerfile: "RUN cat << EOF\na\nEOF\nRUN true", want: []int{2, 3}},
		{name: "several blanks before the delimiter", dockerfile: "RUN cat <<  \t EOF\na\nEOF", want: []int{2, 3}},
		{name: "a blank before a quoted delimiter", dockerfile: "RUN cat << \"E F\"\na\nE F", want: []int{2, 3}},
		{name: "a blank after a file descriptor marker", dockerfile: "RUN 3<< EOF cat <&3\na\nEOF", want: []int{2, 3}},
		{name: "a blank before a delimiter that starts with a dash", dockerfile: "RUN cat << -EOF\nEOF\n-EOF\nRUN true", want: []int{2, 3}},
		{name: "a delimiter on the next continuation line", dockerfile: "RUN cat << \\\n  EOF\na\nEOF", want: []int{3, 4}},
		{name: "a marker after a here-string", dockerfile: "RUN cat <<< <<EOF\na\nEOF", want: []int{2, 3}},
		{name: "a marker after an escaped angle bracket", dockerfile: "RUN echo \\<< <<EOF\na\nEOF", want: []int{2, 3}},
		{name: "a blank after the tab-stripping dash", dockerfile: "RUN true <<- EOF\nWORKDIR /"},
		{name: "a marker with blanks and no delimiter", dockerfile: "RUN cat <<  \nWORKDIR /"},
		{name: "a marker glued to a word before a blank", dockerfile: "RUN cat<< EOF\nWORKDIR /"},
		{name: "a quoted marker before a blank", dockerfile: "RUN echo '<<' EOF\nWORKDIR /"},
		{name: "a here-string with a blank", dockerfile: "RUN cat <<< EOF\nWORKDIR /"},
		{name: "a marker followed by another marker", dockerfile: "RUN cat << <<EOF\nWORKDIR /"},
		{name: "an unterminated heredoc runs to the end", dockerfile: "RUN <<EOF\nWORKDIR /app\nRUN true", want: []int{2, 3}},
		{name: "an onbuild run heredoc", dockerfile: "ONBUILD RUN <<EOF\na\nEOF", want: []int{2, 3}},
		{name: "a lowercase onbuild copy heredoc", dockerfile: "onbuild copy <<EOF /x\na\nEOF", want: []int{2, 3}},
		{name: "an onbuild json run", dockerfile: "ONBUILD RUN [\"cat\", \"<<EOF\"]\nWORKDIR /"},
		{name: "a blank line inside a continuation", dockerfile: "RUN cat \\\n\n  <<EOF\na\nEOF", want: []int{4, 5}},
		{name: "two trailing backslashes end the instruction", dockerfile: "RUN echo a\\\\\nWORKDIR <<EOF\nx\nEOF"},
		{name: "a backslash in a single-quoted delimiter", dockerfile: "RUN cat <<'E\\F'\na\nE\\F\nEF", want: []int{2, 3}},
		{name: "a backslash in a double-quoted delimiter", dockerfile: "RUN cat <<\"E\\F\"\na\nE\\F\nEF", want: []int{2, 3}},
		{name: "a doubled backslash leaves one", dockerfile: "RUN cat <<E\\\\F\na\nE\\F\nEF", want: []int{2, 3}},
		{name: "an escaped quote in a double-quoted delimiter", dockerfile: "RUN <<\"E\\\"F\"\na\nE\"F", want: []int{2, 3}},
		{name: "an escaped quote as the delimiter", dockerfile: "RUN cat <<\\'\na\n'", want: []int{2, 3}},
		{name: "an unclosed quote opens no heredoc", dockerfile: "RUN cat <<EOF # it's\nWORKDIR /"},
		{name: "a plain braced expansion keeps the heredoc", dockerfile: "RUN cat <<EOF ${X}\na\nEOF\nRUN true", want: []int{2, 3}},
		{name: "an expansion with a modifier marks the rest", dockerfile: "RUN cat <<EOF ${X:-a}\na\nEOF\nRUN true", want: []int{2, 3, 4}},
		{name: "a marker quoted inside an expansion marks the rest", dockerfile: "RUN cat ${X:-'a <<true b'}\nWORKDIR /app\ntrue", want: []int{2, 3}},
		{name: "a marker escaped inside an expansion marks the rest", dockerfile: "RUN cat ${X:-\\ <<true}\nWORKDIR /app\ntrue}", want: []int{2, 3}},
		{name: "repeated carriage returns end a line", dockerfile: "RUN <<EOF\r\r\nWORKDIR /\r\r\nEOF\r\r\nRUN true", want: []int{2, 3}},
		{name: "a backtick escape character marks every line", dockerfile: "# escape=`\nRUN true", want: []int{1, 2}},
		{name: "an escape directive after other directives", dockerfile: "# syntax=docker/dockerfile:1\n# ESCAPE = `\nRUN true", want: []int{1, 2, 3}},
		{name: "a byte order mark before the escape directive", dockerfile: "\ufeff# escape=`\nRUN true", want: []int{1, 2}},
		{name: "a no-break space does not end the instruction name", dockerfile: "RUN\u00a0<<EOF\nWORKDIR /"},
		{name: "a no-break space before the wrapped instruction", dockerfile: "ONBUILD \u00a0RUN <<EOF\na\nEOF", want: []int{2, 3}},
		{name: "a backslash escape directive", dockerfile: "# escape=\\\nRUN <<EOF\na\nEOF", want: []int{3, 4}},
		{name: "an escape comment after another comment is not a directive", dockerfile: "# note\n# escape=`\nRUN true"},
		{name: "an escape comment after an instruction is not a directive", dockerfile: "FROM golang\n# escape=`\nRUN true"},
		{name: "a byte order mark alone is no delimiter", dockerfile: "RUN cat <<\ufeff\nWORKDIR /\n\ufeff"},
		{name: "a byte order mark before the delimiter is dropped", dockerfile: "RUN cat <<\ufeffEOF\na\nEOF\nWORKDIR /\n\ufeffEOF", want: []int{2, 3}},
		{name: "a byte order mark after the dash", dockerfile: "RUN cat <<-\ufeff''\nWORKDIR /"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []int
			for i, marked := range dockerHeredocLines(dockerLines(tt.dockerfile)) {
				if marked {
					got = append(got, i+1)
				}
			}
			if strings.HasSuffix(tt.dockerfile, "\n") {
				require.NotContains(t, got, strings.Count(tt.dockerfile, "\n")+1)
			}
			require.Equal(t, tt.want, got)
		})
	}
}

func TestScanDockerfileReportsHowFarItRead(t *testing.T) {
	tests := []struct {
		name       string
		dockerfile string
		want       int
	}{
		{name: "an empty file", dockerfile: "", want: 1},
		{name: "plain instructions", dockerfile: "FROM golang\nRUN true\n", want: 3},
		{name: "a heredoc with a plain expansion", dockerfile: "RUN cat <<EOF ${X}\na\nEOF\nRUN true", want: 4},
		{name: "an expansion with a modifier stops after its instruction", dockerfile: "FROM golang\nRUN cat <<EOF ${X:-a}\na\nEOF\nRUN true", want: 2},
		{name: "an expansion with a modifier on the last line", dockerfile: "RUN cat <<EOF ${X:-a}", want: 1},
		{name: "a continued instruction with a modifier stops after its last line", dockerfile: "RUN cat \\\n  <<EOF ${X:-a}\na\nEOF", want: 2},
		{name: "a backtick escape character reads nothing", dockerfile: "# escape=`\nFROM golang\n", want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, _, read := scanDockerfile(dockerLines(tt.dockerfile))
			require.Equal(t, tt.want, read)
		})
	}
}

func TestDockerSplitInstruction(t *testing.T) {
	for _, tt := range []struct {
		name     string
		text     string
		wantName string
		wantArgs string
	}{
		{name: "a space ends the name", text: "RUN go vet ./...", wantName: "RUN", wantArgs: "go vet ./..."},
		{name: "the text is trimmed and blanks are skipped", text: "  run\t\tgo vet  ", wantName: "run", wantArgs: "go vet"},
		{name: "a vertical tab ends the name", text: "RUN\vgo vet", wantName: "RUN", wantArgs: "go vet"},
		{name: "a no-break space stays in the name", text: "RUN\u00a0go vet ./...", wantName: "RUN\u00a0go", wantArgs: "vet ./..."},
		{name: "a no-break space starts the arguments", text: "RUN \u00a0--mount=x go vet", wantName: "RUN", wantArgs: "\u00a0--mount=x go vet"},
		{name: "a next-line character starts the arguments", text: "RUN \u0085--a\vgo vet", wantName: "RUN", wantArgs: "\u0085--a\vgo vet"},
		{name: "a no-break space before the name is trimmed", text: "\u00a0RUN go vet", wantName: "RUN", wantArgs: "go vet"},
		{name: "a name alone", text: "RUN", wantName: "RUN"},
		{name: "empty", text: ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			name, args := dockerSplitInstruction(tt.text)
			require.Equal(t, tt.wantName, name)
			require.Equal(t, tt.wantArgs, args)
		})
	}
}

func TestDockerMountsSetShellStartup(t *testing.T) {
	for _, tt := range []struct {
		name  string
		flags []string
		want  bool
	}{
		{name: "a secret env", flags: []string{"--mount=type=secret,id=b,env=BASH_ENV"}, want: true},
		{name: "an env key in capitals", flags: []string{"--mount=type=secret,id=b,ENV=SHELLOPTS"}, want: true},
		{name: "an exported function name", flags: []string{"--mount=type=secret,id=b,env=BASH_FUNC_go%%"}, want: true},
		{name: "a CSV-quoted field", flags: []string{`--mount=type=secret,id=b,"env=BASH_ENV"`}, want: true},
		{name: "a build argument", flags: []string{"--mount=type=secret,id=b,env=$N"}, want: true},
		{name: "a backslash", flags: []string{`--mount=type=secret,id=b,env=BASH\_ENV`}, want: true},
		{name: "a later mount", flags: []string{"--mount=type=cache,target=/c", "--mount=type=secret,id=b,env=CDPATH"}, want: true},
		{name: "another env name", flags: []string{"--mount=type=secret,id=b,env=TOKEN"}},
		{name: "an empty env value", flags: []string{"--mount=type=secret,id=b,env="}},
		{name: "a cache mount", flags: []string{"--mount=type=cache,target=/root/.cache/go-build"}},
		{name: "another flag", flags: []string{"--network=none"}},
		{name: "no flags"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, dockerMountsSetShellStartup(tt.flags))
		})
	}
}

func TestDockerLexWord(t *testing.T) {
	tests := []struct {
		raw  string
		want string
	}{
		{raw: `"/tmp/x"`, want: "/tmp/x"},
		{raw: `'/tmp/x'`, want: "/tmp/x"},
		{raw: `\/tmp/x`, want: "/tmp/x"},
		{raw: "\ufeff/tmp", want: "/tmp"},
		{raw: "\ufeff\ufeff/tmp", want: "\ufeff/tmp"},
		{raw: "\"\ufeff/tmp\"", want: "\ufeff/tmp"},
		{raw: "/a b", want: "/a b"},
		{raw: `"/a b"`, want: "/a b"},
		{raw: `/a\\b`, want: `/a\b`},
		{raw: "~/x", want: "~/x"},
		{raw: `/a"b"c`, want: "/abc"},
		{raw: `/a'b'c`, want: "/abc"},
		{raw: `a\ b`, want: "a b"},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			require.Equal(t, tt.want, dockerLexWord(tt.raw))
		})
	}
}

func TestDockerOnbuildTriggers(t *testing.T) {
	tests := []struct {
		name  string
		stage string
		want  []dockerInstruction
	}{
		{name: "no onbuild", stage: "FROM golang AS base\nWORKDIR /app\n"},
		{
			name:  "two triggers in order",
			stage: "FROM golang AS base\nONBUILD WORKDIR /a\nRUN true\nONBUILD ENV A=1\n",
			want:  []dockerInstruction{{keyword: "WORKDIR", args: "/a"}, {keyword: "ENV", args: "A=1"}},
		},
		{name: "a lowercase trigger", stage: "FROM golang AS base\nonbuild workdir /x\n", want: []dockerInstruction{{keyword: "WORKDIR", args: "/x"}}},
		{name: "a continued trigger", stage: "FROM golang AS base\nONBUILD WORKDIR \\\n  /cont\n", want: []dockerInstruction{{keyword: "WORKDIR", args: "/cont"}}},
		{name: "a later unnamed stage is not this stage", stage: "FROM golang AS base\nFROM golang\nONBUILD WORKDIR /x\n"},
		{name: "rejected triggers are left out", stage: "FROM golang AS base\nONBUILD FROM x\nONBUILD ONBUILD RUN a\nONBUILD MAINTAINER m\n"},
		{name: "a heredoc trigger keeps its command", stage: "FROM golang AS base\nONBUILD RUN <<EOF\nWORKDIR /x\nEOF\n", want: []dockerInstruction{{keyword: "RUN", args: "<<EOF"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, dockerOnbuildTriggers(tt.stage))
		})
	}
}

func TestDockerStageList(t *testing.T) {
	tests := []struct {
		name       string
		dockerfile string
		want       []dockerNamedStage
	}{
		{name: "no named stage", dockerfile: "FROM golang\nRUN true\n"},
		{
			name:       "stages in file order",
			dockerfile: "FROM golang AS b\nRUN true\nFROM b AS a\n",
			want:       []dockerNamedStage{{name: "b", text: "FROM golang AS b\nRUN true\n"}, {name: "a", text: "FROM b AS a\n"}},
		},
		{
			name:       "a repeated name keeps both stages",
			dockerfile: "FROM golang AS x\nFROM x AS test\nFROM alpine AS x\n",
			want: []dockerNamedStage{
				{name: "x", text: "FROM golang AS x\n"},
				{name: "test", text: "FROM x AS test\n"},
				{name: "x", text: "FROM alpine AS x\n"},
			},
		},
		{
			name:       "an unnamed stage stays with the stage before it",
			dockerfile: "FROM golang AS base\nFROM golang\nRUN true\nFROM base AS test\n",
			want:       []dockerNamedStage{{name: "base", text: "FROM golang AS base\nFROM golang\nRUN true\n"}, {name: "test", text: "FROM base AS test\n"}},
		},
		{
			name:       "headers in any letter case and indentation",
			dockerfile: "from golang as b\n\tFrom b As a\n",
			want:       []dockerNamedStage{{name: "b", text: "from golang as b\n"}, {name: "a", text: "\tFrom b As a\n"}},
		},
		{
			name:       "a continued header starts on its first line",
			dockerfile: "RUN true\nFROM golang \\\n  AS b\nRUN true\n",
			want:       []dockerNamedStage{{name: "b", text: "FROM golang \\\n  AS b\nRUN true\n"}},
		},
		{
			name:       "a header inside a continuation is no stage",
			dockerfile: "FROM golang AS b\nRUN echo \\\nFROM golang AS c\n",
			want:       []dockerNamedStage{{name: "b", text: "FROM golang AS b\nRUN echo \\\nFROM golang AS c\n"}},
		},
		{
			name:       "a header with a byte order mark and windows line endings",
			dockerfile: "\ufeffFROM golang AS b\r\nRUN true\r\nFROM b AS a\r\n",
			want:       []dockerNamedStage{{name: "b", text: "\ufeffFROM golang AS b\r\nRUN true\r\n"}, {name: "a", text: "FROM b AS a\r\n"}},
		},
		{
			name:       "a header that BuildKit refuses stays in the stage before it",
			dockerfile: "FROM golang AS b\nFROM golang AS\nRUN true\n",
			want:       []dockerNamedStage{{name: "b", text: "FROM golang AS b\nFROM golang AS\nRUN true\n"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, dockerStageList(tt.dockerfile))
		})
	}
}

func TestDockerParentStage(t *testing.T) {
	tests := []struct {
		name   string
		stages []string
		index  int
		image  string
		want   int
		wantOK bool
	}{
		{name: "an earlier stage", stages: []string{"base", "test"}, index: 1, image: "base", want: 0, wantOK: true},
		{name: "an image", stages: []string{"base", "test"}, index: 1, image: "golang"},
		{name: "the stage itself is an image", stages: []string{"test"}, image: "test"},
		{name: "a later stage is an image", stages: []string{"test", "golang"}, image: "golang"},
		{name: "the latest earlier stage of a repeated name", stages: []string{"x", "x", "test"}, index: 2, image: "x", want: 1, wantOK: true},
		{name: "a declared name in capitals", stages: []string{"Base", "test"}, index: 1, image: "base", want: 0, wantOK: true},
		{name: "a from name in capitals", stages: []string{"base", "test"}, index: 1, image: "Base", want: 0, wantOK: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stages []dockerNamedStage
			for _, name := range tt.stages {
				stages = append(stages, dockerNamedStage{name: name})
			}

			parent, ok := dockerParentStage(stages, tt.index, tt.image)

			require.Equal(t, tt.wantOK, ok)
			require.Equal(t, tt.want, parent)
		})
	}
}

func TestDockerFromArgs(t *testing.T) {
	tests := []struct {
		name   string
		args   string
		flags  []string
		image  string
		stage  string
		wantOK bool
	}{
		{name: "an image", args: "golang", image: "golang", wantOK: true},
		{name: "a named stage", args: "golang AS test", image: "golang", stage: "test", wantOK: true},
		{name: "as in any letter case", args: "golang aS test", image: "golang", stage: "test", wantOK: true},
		{name: "a platform flag", args: "--platform=$BUILDPLATFORM golang AS b", flags: []string{"--platform=$BUILDPLATFORM"}, image: "golang", stage: "b", wantOK: true},
		{name: "an escaped flag name", args: `--plat\form=x golang`, flags: []string{"--platform=x"}, image: "golang", wantOK: true},
		{name: "vertical tabs separate words", args: "golang\vAS\vtest", image: "golang", stage: "test", wantOK: true},
		{name: "a no-break space does not separate words", args: "golang\u00a0AS test"},
		{name: "no image", args: ""},
		{name: "two words", args: "golang AS"},
		{name: "four words", args: "golang AS test x"},
		{name: "a middle word other than as", args: "golang IS test"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			flags, image, stage, ok := dockerFromArgs(tt.args)

			require.Equal(t, tt.flags, flags)
			require.Equal(t, tt.image, image)
			require.Equal(t, tt.stage, stage)
			require.Equal(t, tt.wantOK, ok)
		})
	}
}

func TestDockerFroms(t *testing.T) {
	tests := []struct {
		name       string
		dockerfile string
		want       []dockerFromInstruction
	}{
		{
			name:       "lines, flags and letter case",
			dockerfile: "ARG V\n\nFROM --platform=$BUILDPLATFORM golang:1 AS base\n# note\nfrom base\n",
			want: []dockerFromInstruction{
				{line: 2, flags: []string{"--platform=$BUILDPLATFORM"}, image: "golang:1", stage: "base", ok: true},
				{line: 4, image: "base", ok: true},
			},
		},
		{name: "a continued from starts on its first line", dockerfile: "RUN true\nFROM \\\n# note\n  golang AS base\n", want: []dockerFromInstruction{{line: 1, image: "golang", stage: "base", ok: true}}},
		{name: "a continuation that starts with a lone backslash", dockerfile: "RUN true\n\\\nFROM golang\n", want: []dockerFromInstruction{{line: 1, image: "golang", ok: true}}},
		{name: "a from keyword split by a continuation", dockerfile: "FR\\\nOM golang\n", want: []dockerFromInstruction{{line: 0, image: "golang", ok: true}}},
		{name: "an indented from", dockerfile: "\u00a0\tFROM golang\n", want: []dockerFromInstruction{{line: 0, image: "golang", ok: true}}},
		{name: "a from at the end of a file inside a continuation", dockerfile: "RUN true\nFROM golang \\\n", want: []dockerFromInstruction{{line: 1, image: "golang", ok: true}}},
		{name: "a heredoc body line is no from", dockerfile: "RUN <<EOF\nFROM golang AS x\nEOF\nFROM golang\n", want: []dockerFromInstruction{{line: 3, image: "golang", ok: true}}},
		{name: "a from line inside a continuation is no from", dockerfile: "RUN echo \\\nFROM golang AS x\n"},
		{name: "another escape character reads no instruction", dockerfile: "# escape=`\nFROM golang\n"},
		{name: "a from that BuildKit refuses", dockerfile: "FROM golang AS\n", want: []dockerFromInstruction{{line: 0}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, dockerFroms(dockerLines(tt.dockerfile)))
		})
	}
}

func TestSplitDockerStagesSkipsHeredocBodies(t *testing.T) {
	for name, newline := range map[string]string{"unix": "\n", "windows": "\r\n"} {
		t.Run(name, func(t *testing.T) {
			text := strings.Join([]string{
				"FROM golang AS base",
				"RUN <<EOF",
				"FROM golang AS test",
				"EOF",
				"",
			}, newline)

			stages := splitDockerStages(text)

			require.Equal(t, map[string]string{"base": text}, stages)
		})
	}
}

func TestDockerBaseProblem(t *testing.T) {
	pinned := "alpine:3.25.0@sha256:" + strings.Repeat("0", 64)
	tests := []struct {
		name       string
		dockerfile string
		want       string
	}{
		{name: "pinned images and earlier stages", dockerfile: "FROM " + pinned + " AS base\nFROM base AS test\nFROM --platform=$BUILDPLATFORM " + pinned + " AS build\n"},
		{name: "a lower-case pinned header", dockerfile: "from " + pinned + " as base\nFROM base AS test\n"},
		{name: "a continued header", dockerfile: "FROM \\\n  " + pinned + " AS base\n"},
		{name: "an escaped platform flag", dockerfile: "FROM --plat\\form=$BUILDPLATFORM " + pinned + "\n"},
		{name: "an unpinned image", dockerfile: "FROM alpine\n", want: `line 1: image "alpine" must be a literal tag@sha256 reference or an earlier stage`},
		{name: "a lower-case unpinned stage", dockerfile: "FROM " + pinned + " AS base\nfrom alpine as extra\n", want: `line 2: image "alpine" must be a literal tag@sha256 reference or an earlier stage`},
		{name: "an indented unpinned stage", dockerfile: "FROM " + pinned + " AS base\n\tFROM alpine AS extra\n", want: `line 2: image "alpine" must be a literal tag@sha256 reference or an earlier stage`},
		{name: "a from keyword split by a continuation", dockerfile: "FROM " + pinned + " AS base\nFR\\\nOM base AS extra\n", want: "FROM lines [1] differ from the lines FROM instructions start on, [1 2]"},
		{name: "a from line inside a continuation", dockerfile: "FROM " + pinned + " AS base\nRUN echo \\\nFROM base AS test\n", want: "FROM lines [1 3] differ from the lines FROM instructions start on, [1]"},
		{name: "a from line in a heredoc body", dockerfile: "FROM " + pinned + " AS base\nRUN <<EOF\nFROM base\nEOF\n", want: "FROM lines [1 3] differ from the lines FROM instructions start on, [1]"},
		{name: "a from after text that is not read", dockerfile: "FROM " + pinned + " AS base\nRUN cat <<\"X\" ${#Y}\nFROM base AS extra\n", want: "line 3: the lines from here on are not read as instructions"},
		{name: "a continued from keyword after text that is not read", dockerfile: "FROM " + pinned + " AS base\nRUN cat <<\"X\" ${Y:-a}\nhi\nX\nFROM\\\n alpine AS extra\n", want: "line 3: the lines from here on are not read as instructions"},
		{name: "a split from keyword after text that is not read", dockerfile: "FROM " + pinned + " AS base\nRUN cat <<\"X\" ${Y:-a}\nhi\nX\nFR\\\nOM alpine AS extra\n", want: "line 3: the lines from here on are not read as instructions"},
		{name: "a command after text that is not read", dockerfile: "FROM " + pinned + " AS builder\nRUN cat <<X ${Y:-a}\nhi\nX\nRUN go build ./...\n", want: "line 3: the lines from here on are not read as instructions"},
		{name: "another escape character", dockerfile: "# escape=`\nFROM " + pinned + "\n", want: "line 1: the lines from here on are not read as instructions"},
		{name: "no from instruction", dockerfile: "RUN true\n", want: "no FROM instruction"},
		{name: "a build argument in the image", dockerfile: "ARG B=" + pinned + "\nFROM ${B}\n", want: `line 2: image "${B}" is resolved at build time`},
		{name: "a flag other than platform", dockerfile: "FROM --chown=1 " + pinned + "\n", want: "line 1: FROM must be a plain image reference with an optional stage name"},
		{name: "two flags", dockerfile: "FROM --platform=x --platform=y " + pinned + "\n", want: "line 1: FROM must be a plain image reference with an optional stage name"},
		{name: "a from that BuildKit refuses", dockerfile: "FROM " + pinned + " AS\n", want: "line 1: FROM must be a plain image reference with an optional stage name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, dockerBaseProblem(tt.dockerfile))
		})
	}
}

// dockerStageFlags returns the flags of the FROM instruction that starts the
// text of a stage, as dockerFromArgs reads them.
func dockerStageFlags(t *testing.T, stage string) []string {
	t.Helper()
	instructions := dockerfileInstructions(stage)
	require.NotEmpty(t, instructions)
	require.Equal(t, "FROM", instructions[0].keyword)
	flags, _, _, ok := dockerFromArgs(instructions[0].args)
	require.True(t, ok)
	return flags
}

func TestDockerStageFlags(t *testing.T) {
	tests := []struct {
		name  string
		stage string
		want  []string
	}{
		{name: "no flag", stage: "FROM golang AS base\nRUN true\n"},
		{name: "a platform flag", stage: "FROM --platform=$BUILDPLATFORM golang AS base\n", want: []string{"--platform=$BUILDPLATFORM"}},
		{name: "a flag on a continuation line", stage: "FROM \\\n  --platform=$BUILDPLATFORM golang AS base\n", want: []string{"--platform=$BUILDPLATFORM"}},
		{name: "an escaped flag name", stage: "from --plat\\form=$BUILDPLATFORM golang as base\n", want: []string{"--platform=$BUILDPLATFORM"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, dockerStageFlags(t, tt.stage))
		})
	}
}

func TestDockerfileCompilesOnBuildHostForTarget(t *testing.T) {
	stages := dockerStages(t)
	buildBase := stages["build-base"]
	require.Equal(t, []string{"--platform=$BUILDPLATFORM"}, dockerStageFlags(t, buildBase))
	require.Contains(t, buildBase, "COPY go.mod go.sum ./\nRUN go mod download\n")

	builder := stages["builder"]
	require.True(t, strings.HasPrefix(builder, "FROM build-base AS builder\n"))
	require.Contains(t, builder, "ARG TARGETOS\n")
	require.Contains(t, builder, "ARG TARGETARCH\n")
	compiled := 0
	for _, script := range dockerfileRunScripts(builder) {
		compiled++
		require.Contains(t, script, "CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH ", script)
	}
	require.Equal(t, 2, compiled, "the binary and the license walk are the builder's only commands")
	require.Contains(t, builder, "go build -o /bin/server ./cmd/server")
	require.Contains(t, builder, "third-party-licenses.sh ./cmd/server /licenses")

	runtime := stages["runtime"]
	require.Empty(t, dockerStageFlags(t, runtime), "the final filesystem is built for the target")
	require.Contains(t, runtime, "apk add --no-cache ca-certificates tzdata")
	require.Contains(t, runtime, "USER 10001:10001")
	require.Contains(t, runtime, `ENTRYPOINT ["/app/server"]`)
	require.Contains(t, runtime, "COPY --from=builder /licenses /usr/share/licenses/quarry-rag")
}

func TestDockerfileManualChecksUseRequestedPlatform(t *testing.T) {
	stages := dockerStages(t)
	require.NotEmpty(t, stages["base"])
	require.Empty(t, dockerStageFlags(t, stages["base"]), "manual checks inherit the requested platform")
	for _, name := range []string{"test", "lint"} {
		from, _, _ := strings.Cut(stages[name], "\n")
		require.Equal(t, "FROM base AS "+name, from)
	}
}

func TestDockerfileChecksImageAgainstPinnedBuildInputs(t *testing.T) {
	stage := dockerStages(t)["verify-runtime"]
	require.True(t, strings.HasPrefix(stage, "FROM build-base AS verify-runtime\n"))
	require.Contains(t, stage, "COPY . .\n")
	require.Contains(t, stage, "--mount=type=bind,from=runtime-output,target=/image")
	require.Contains(t, stage, ".github/scripts/image-check.sh /image/runtime-image.tar")
}

var dockerPinned = regexp.MustCompile(`^[a-z0-9][a-z0-9./_-]*:[A-Za-z0-9._-]+@sha256:[0-9a-f]{64}$`)

// dockerBaseProblem returns why the FROM instructions of a Dockerfile do not
// each name a literal tag@sha256 image (dockerPinned) or an earlier stage, or ""
// when they do. Every line that starts with FROM must start one of the FROM
// instructions that dockerFroms reads, so that none hides in a heredoc body or a
// continuation. A Dockerfile with text that scanDockerfile does not read is
// refused, because none of its instructions can be checked. Each FROM takes one
// image without "$", an optional stage name and at most the --platform flag.
func dockerBaseProblem(text string) string {
	lines := dockerLines(text)
	if _, _, _, read := scanDockerfile(lines); read < len(lines) {
		return fmt.Sprintf("line %d: the lines from here on are not read as instructions", read+1)
	}
	froms := dockerFroms(lines)
	if len(froms) == 0 {
		return "no FROM instruction"
	}
	var fromLines, starts []int
	for i, line := range lines {
		if name, _ := dockerSplitInstruction(line); strings.EqualFold(name, "FROM") {
			fromLines = append(fromLines, i+1)
		}
	}
	for _, from := range froms {
		starts = append(starts, from.line+1)
	}
	if !slices.Equal(fromLines, starts) {
		return fmt.Sprintf("FROM lines %v differ from the lines FROM instructions start on, %v", fromLines, starts)
	}
	earlier := map[string]bool{}
	for _, from := range froms {
		switch {
		case !from.ok || len(from.flags) > 1 || len(from.flags) == 1 && !strings.HasPrefix(from.flags[0], "--platform="):
			return fmt.Sprintf("line %d: FROM must be a plain image reference with an optional stage name", from.line+1)
		case strings.Contains(from.image, "$"):
			return fmt.Sprintf("line %d: image %q is resolved at build time", from.line+1, from.image)
		case !earlier[from.image] && !dockerPinned.MatchString(from.image):
			return fmt.Sprintf("line %d: image %q must be a literal tag@sha256 reference or an earlier stage", from.line+1, from.image)
		}
		if from.stage != "" {
			earlier[from.stage] = true
		}
	}
	return ""
}

func TestDockerfileEveryBaseIsPinnedWhereUsed(t *testing.T) {
	data, err := os.ReadFile("../../Dockerfile")
	require.NoError(t, err)
	text := string(data)
	require.NotRegexp(t, `(?m)^ARG\s+\w*IMAGE`, text, "a build argument hides the image from static analysis")
	require.Empty(t, dockerBaseProblem(text))
}

func TestDockerfileGoStagesShareOnePinnedImage(t *testing.T) {
	data, err := os.ReadFile("../../Dockerfile")
	require.NoError(t, err)
	var stages, images []string
	for _, from := range dockerFroms(dockerLines(string(data))) {
		if strings.HasPrefix(from.image, "golang:") {
			stages = append(stages, from.stage)
			images = append(images, from.image)
		}
	}
	require.Equal(t, []string{"base", "build-base"}, stages, "base and build-base declare the Go image")
	require.Equal(t, images[0], images[1], "both Go stages use the same image")
	require.Regexp(t, dockerPinned, images[0])
}

func TestDependabotUpdatesDockerfileImages(t *testing.T) {
	data, err := os.ReadFile("../../.github/dependabot.yml")
	require.NoError(t, err)
	require.Regexp(t, `(?m)^  - package-ecosystem: docker\n    directory: /\n`, string(data))
}
