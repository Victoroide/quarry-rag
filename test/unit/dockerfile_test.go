package unit

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/stretchr/testify/require"
)

var (
	dockerStage = regexp.MustCompile(`(?m)^FROM\s+(--platform=\S+\s+)?\S+\s+AS\s+(\S+)`)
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

// splitDockerStages maps each named stage of a Dockerfile to its text, from its
// FROM line to the next named stage. A FROM line inside a heredoc body does not
// start a stage.
func splitDockerStages(text string) map[string]string {
	var lineStarts []int
	offset := 0
	for _, line := range strings.SplitAfter(text, "\n") {
		lineStarts = append(lineStarts, offset)
		offset += len(line)
	}
	inHeredoc := dockerHeredocLines(dockerLines(text))
	matches := slices.DeleteFunc(dockerStage.FindAllStringSubmatchIndex(text, -1), func(match []int) bool {
		line, found := slices.BinarySearch(lineStarts, match[0])
		return found && inHeredoc[line]
	})
	stages := map[string]string{}
	for index, match := range matches {
		end := len(text)
		if index+1 < len(matches) {
			end = matches[index+1][0]
		}
		stages[text[match[4]:match[5]]] = text[match[0]:end]
	}
	return stages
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
	inHeredoc, _ := scanDockerfile(lines)
	return inHeredoc
}

// scanDockerfile reads the lines of a Dockerfile as BuildKit does. It returns
// the instructions, each joined with its continuation lines, and marks the
// lines that belong to a heredoc.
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
// character.
func scanDockerfile(lines []string) (inHeredoc []bool, instructions []string) {
	inHeredoc = make([]bool, len(lines))
	if !dockerDefaultEscape(lines) {
		markAll(inHeredoc)
		return inHeredoc, nil
	}
	var instruction strings.Builder
	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if head, ok := strings.CutSuffix(strings.TrimRight(lines[i], " \t"), `\`); ok && !strings.HasSuffix(head, `\`) {
			instruction.WriteString(head)
			continue
		}
		instruction.WriteString(lines[i])
		text := instruction.String()
		instruction.Reset()
		instructions = append(instructions, text)

		if !slices.Contains([]string{"RUN", "COPY", "ADD"}, dockerHeredocInstruction(text)) {
			continue
		}
		words, closed := dockerWords(text, true)
		if strings.Contains(text, "<<") && strings.Count(text, "${") != len(dockerPlainExpansion.FindAllString(text, -1)) {
			markAll(inHeredoc[i+1:])
			return inHeredoc, instructions
		}
		if !closed {
			continue
		}
		for _, word := range words {
			heredoc := dockerHeredocWord.FindStringSubmatch(word)
			if heredoc == nil {
				continue
			}
			delimiter := dockerHeredocName(heredoc[2])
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
	}
	return inHeredoc, instructions
}

// dockerHeredocInstruction returns the name, in upper case, of the instruction
// whose heredocs BuildKit reads: that of text, or after ONBUILD the one it
// wraps.
func dockerHeredocInstruction(text string) string {
	parts := dockerNameEnd.Split(strings.TrimSpace(text), 2)
	if len(parts) == 2 && strings.EqualFold(parts[0], "ONBUILD") {
		parts = dockerNameEnd.Split(strings.TrimSpace(parts[1]), 2)
	}
	return strings.ToUpper(parts[0])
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

// dockerHeredocName reads the delimiter that follows "<<" as BuildKit does:
// quotes are removed; outside them a backslash keeps the next character and a
// final one is dropped; single quotes keep everything; inside double quotes a
// backslash is removed only before `"`, "$" or another backslash. A byte order
// mark at the start of the delimiter is dropped, because BuildKit lexes the
// delimiter as an input of its own and its lexer skips a byte order mark at the
// start of an input.
func dockerHeredocName(raw string) string {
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

func TestDockerfileCompilesOnBuildHostForTarget(t *testing.T) {
	stages := dockerStages(t)
	buildBase := stages["build-base"]
	require.Contains(t, buildBase, "FROM --platform=$BUILDPLATFORM ")
	require.Contains(t, buildBase, "COPY go.mod go.sum ./\nRUN go mod download\n")

	builder := stages["builder"]
	require.True(t, strings.HasPrefix(builder, "FROM build-base AS builder\n"))
	require.Contains(t, builder, "ARG TARGETOS\n")
	require.Contains(t, builder, "ARG TARGETARCH\n")
	compiled := 0
	for _, line := range strings.Split(builder, "\n") {
		if !strings.HasPrefix(line, "RUN ") {
			continue
		}
		compiled++
		require.Contains(t, line, "CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH ", line)
	}
	require.Equal(t, 2, compiled, "the binary and the license walk are the builder's only commands")
	require.Contains(t, builder, "go build -o /bin/server ./cmd/server")
	require.Contains(t, builder, "third-party-licenses.sh ./cmd/server /licenses")

	runtime := stages["runtime"]
	require.NotContains(t, strings.SplitN(runtime, "\n", 2)[0], "--platform", "the final filesystem is built for the target")
	require.Contains(t, runtime, "apk add --no-cache ca-certificates tzdata")
	require.Contains(t, runtime, "USER 10001:10001")
	require.Contains(t, runtime, `ENTRYPOINT ["/app/server"]`)
	require.Contains(t, runtime, "COPY --from=builder /licenses /usr/share/licenses/quarry-rag")
}

func TestDockerfileManualChecksUseRequestedPlatform(t *testing.T) {
	stages := dockerStages(t)
	base, _, _ := strings.Cut(stages["base"], "\n")
	require.NotEmpty(t, base)
	require.NotContains(t, base, "--platform", "manual checks inherit the requested platform")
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

var (
	dockerFrom     = regexp.MustCompile(`(?m)^FROM\s+(?:--platform=\S+\s+)?(\S+)(?:\s+AS\s+(\S+))?\s*$`)
	dockerFromLine = regexp.MustCompile(`(?m)^FROM\b`)
	dockerPinned   = regexp.MustCompile(`^[a-z0-9][a-z0-9./_-]*:[A-Za-z0-9._-]+@sha256:[0-9a-f]{64}$`)
	dockerGoImages = regexp.MustCompile(`(?m)^FROM\s+(?:--platform=\S+\s+)?(golang:\S+)\s+AS\s+(\S+)`)
)

func TestDockerfileEveryBaseIsPinnedWhereUsed(t *testing.T) {
	data, err := os.ReadFile("../../Dockerfile")
	require.NoError(t, err)
	text := string(data)
	require.NotRegexp(t, `(?m)^ARG\s+\w*IMAGE`, text, "a build argument hides the image from static analysis")

	earlier := map[string]bool{}
	froms := dockerFrom.FindAllStringSubmatch(text, -1)
	require.NotEmpty(t, froms)
	require.Len(t, dockerFromLine.FindAllString(text, -1), len(froms),
		"every FROM line must be a plain image reference with an optional stage name")
	for _, from := range froms {
		ref, stage := from[1], from[2]
		require.False(t, strings.Contains(ref, "$"), "image %q is resolved at build time", ref)
		if !earlier[ref] {
			require.Regexp(t, dockerPinned, ref, "image must be a literal tag@sha256 reference or an earlier stage")
		}
		if stage != "" {
			earlier[stage] = true
		}
	}
}

func TestDockerfileGoStagesShareOnePinnedImage(t *testing.T) {
	data, err := os.ReadFile("../../Dockerfile")
	require.NoError(t, err)
	goImages := dockerGoImages.FindAllStringSubmatch(string(data), -1)
	require.Len(t, goImages, 2, "base and build-base declare the Go image")
	require.Equal(t, "base", goImages[0][2])
	require.Equal(t, "build-base", goImages[1][2])
	require.Equal(t, goImages[0][1], goImages[1][1], "both Go stages use the same image")
	require.Regexp(t, dockerPinned, goImages[0][1])
}

func TestDependabotUpdatesDockerfileImages(t *testing.T) {
	data, err := os.ReadFile("../../.github/dependabot.yml")
	require.NoError(t, err)
	require.Regexp(t, `(?m)^  - package-ecosystem: docker\n    directory: /\n`, string(data))
}
