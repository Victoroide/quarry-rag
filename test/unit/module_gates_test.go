package unit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Victoroide/quarry-rag/internal/testutil"
)

// shellCommand is one tokenized shell command together with its stripped
// leading NAME=value assignments and the list or pipeline operators immediately
// preceding and following it ("", "\n", ";", "&", "&&", "||", "|", or "|&"). An
// assignment-only command has nil words and non-empty assigns. unsure marks a
// command from which on the tokenizer cannot follow the script's structure.
// nested reports that the command's first word starts inside a command
// substitution, process substitution, backquote pair, array or "${" expansion.
type shellCommand struct {
	unsure  bool
	nested  bool
	assigns []string
	words   []string
	prevOp  string
	nextOp  string
	// shape holds the assignments and words in order, with "_" for each byte
	// that is quoted, escaped or part of an expansion's name, so that a quoted
	// "(" or "if" opens no group.
	shape []string
}

// tokenizeShellCommands tokenizes a shell script into commands with their words,
// leading NAME=value assignments, and surrounding operators. It joins
// backslash-newline continuations outside single quotes, honors single and
// double quotes, skips shell comments, splits commands on newline, ";", "|",
// "|&", "&&", "||" and a lone "&" (the background operator, not the "&" of "&>",
// "&>>" or a descriptor duplication such as "2>&1", nor one inside "${...}"),
// reads the "&" of the case terminators ";&" and ";;&" with their ";", and moves
// leading NAME=value environment assignments into assigns (keeping
// assignment-only commands with nil words). Outside quotes
// it counts parentheses, except inside "${" expansions, and backquotes, and marks
// commands unsure once a substitution, array or "${" expansion spans a line, a
// "case" opens inside a substitution, or a parenthesis closes that was never
// opened. It also marks a command nested when its first non-assignment word
// starts inside an open substitution, process substitution, backquote pair,
// array or "${" expansion. Inside double quotes it reads each "$(", "${" and
// backquote expansion to its end with the quoting bash uses inside it and keeps
// it in the word, and it reads $'...' as one quoted string; an expansion that
// never ends, a "case" or comment inside a "$(" within double quotes, or a
// bash 5.3 current-shell "${ ...; }" / "${| ...; }" expansion within double
// quotes marks the rest unsure.
func tokenizeShellCommands(script string) []shellCommand {
	s := strings.ReplaceAll(script, "\r\n", "\n")
	var commands []shellCommand
	var cmd []string
	var cmdNested []bool
	var word, shape strings.Builder
	var cmdShape []string
	// mask covers the bytes of word that the shape does not hold yet.
	mask := func() {
		shape.WriteString(strings.Repeat("_", word.Len()-shape.Len()))
	}
	inWord := false
	inSingle := false
	inDouble := false
	startNested := false
	prevOp := ""
	parens, braces := 0, 0
	backquoted := false
	unsure := false
	// redirectEnd is the word length right after an unquoted ">" or "<", so
	// that an "&" there duplicates a descriptor (2>&1, >&2, <&-).
	redirectEnd := -1

	flushWord := func() {
		if inWord {
			text := word.String()
			if (parens > 0 || backquoted) && text[strings.LastIndexAny(text, "(`")+1:] == "case" {
				unsure = true
			}
			cmd = append(cmd, text)
			cmdNested = append(cmdNested, startNested)
			mask()
			cmdShape = append(cmdShape, shape.String())
			word.Reset()
			shape.Reset()
			inWord = false
			redirectEnd = -1
		}
	}
	flushCmd := func(op string) {
		flushWord()
		if (op == "\n" || op == "") && (parens > 0 || braces > 0 || backquoted) {
			unsure = true
		}
		hadWords := len(cmd) > 0
		if hadWords {
			var assigns []string
			for len(cmd) > 0 && isEnvAssignment(cmd[0]) {
				assigns = append(assigns, cmd[0])
				cmd = cmd[1:]
				cmdNested = cmdNested[1:]
			}
			var words []string
			nested := false
			if len(cmd) > 0 {
				words = cmd
				nested = cmdNested[0]
			}
			commands = append(commands, shellCommand{
				assigns: assigns,
				words:   words,
				prevOp:  prevOp,
				nextOp:  op,
				unsure:  unsure,
				nested:  nested,
				shape:   cmdShape,
			})
			cmd = nil
			cmdShape = nil
			cmdNested = nil
		}
		if hadWords {
			prevOp = op
		} else if op != "\n" || prevOp == "" {
			// A newline immediately after an operator (such as "|\n" or "||\n")
			// continues the same operator; blank lines before the first command
			// or after a non-newline operator record op.
			prevOp = op
		}
	}

	for i := 0; i < len(s); i++ {
		if !inWord && !inSingle && !inDouble {
			startNested = parens > 0 || braces > 0 || backquoted
		}
		c := s[i]
		if inSingle {
			if c == '\'' {
				inSingle = false
			} else {
				word.WriteByte(c)
			}
			continue
		}
		if inDouble {
			if c == '\\' && i+1 < len(s) {
				next := s[i+1]
				if next == '\n' {
					i++
					continue
				}
				if next == '"' || next == '\\' || next == '$' || next == '`' {
					word.WriteByte(next)
					i++
					continue
				}
			}
			if (c == '$' && i+1 < len(s) && (s[i+1] == '(' || s[i+1] == '{')) || c == '`' {
				end, scanUnsure, ok := skipShellExpansion(s, i)
				if !ok {
					end = len(s)
					unsure = true
				} else if scanUnsure {
					unsure = true
				}
				word.WriteString(s[i:end])
				i = end - 1
				continue
			}
			if c == '"' {
				inDouble = false
			} else {
				word.WriteByte(c)
			}
			continue
		}

		switch c {
		case '\\':
			if i+1 < len(s) {
				next := s[i+1]
				if next == '\n' {
					i++
					continue
				}
				word.WriteByte(next)
				inWord = true
				i++
			} else {
				word.WriteByte(c)
				inWord = true
			}
		case '\'':
			inSingle = true
			inWord = true
		case '"':
			inDouble = true
			inWord = true
		case ' ', '\t':
			flushWord()
		case '#':
			if !inWord {
				for i+1 < len(s) && s[i+1] != '\n' {
					i++
				}
			} else {
				word.WriteByte(c)
			}
		case '\n':
			flushCmd("\n")
		case ';':
			flushCmd(";")
			// The "&" of the case terminators ";&" and ";;&" ends the arm.
			if i+1 < len(s) && s[i+1] == '&' {
				i++
			}
		case '|':
			switch {
			case i+1 < len(s) && s[i+1] == '|':
				flushCmd("||")
				i++
			case i+1 < len(s) && s[i+1] == '&':
				flushCmd("|&")
				i++
			default:
				flushCmd("|")
			}
		case '&':
			switch {
			case i+1 < len(s) && s[i+1] == '&':
				flushCmd("&&")
				i++
			case i+1 < len(s) && s[i+1] == '>', inWord && word.Len() == redirectEnd, braces > 0:
				// bash's "&>" and "&>>", a descriptor duplication, or text
				// inside "${...}".
				mask()
				word.WriteByte(c)
				shape.WriteByte(c)
				inWord = true
			default:
				flushCmd("&")
			}
		case '$':
			if i+1 < len(s) && s[i+1] == '\'' {
				inWord = true
				closed := false
				for i += 2; i < len(s); i++ {
					if s[i] == '\\' && i+1 < len(s) {
						word.WriteByte(s[i])
						word.WriteByte(s[i+1])
						i++
						continue
					}
					if s[i] == '\'' {
						closed = true
						break
					}
					word.WriteByte(s[i])
				}
				if !closed {
					unsure = true
				}
				continue
			}
			word.WriteByte(c)
			inWord = true
			// "$$" is the process ID, so a "{" after it opens no expansion.
			if i+1 < len(s) && (s[i+1] == '{' || s[i+1] == '$') {
				if s[i+1] == '{' {
					braces++
				}
				word.WriteByte(s[i+1])
				i++
			}
		default:
			switch {
			case c == '(' && braces == 0:
				parens++
			case c == ')' && braces == 0:
				parens--
				if parens < 0 {
					unsure = true
					parens = 0
				}
			case c == '}' && braces > 0:
				braces--
			case c == '`':
				backquoted = !backquoted
			}
			mask()
			word.WriteByte(c)
			shape.WriteByte(c)
			inWord = true
			if c == '>' || c == '<' {
				redirectEnd = word.Len()
			}
		}
	}
	flushCmd("")
	return commands
}

// skipShellExpansion returns the index just past the expansion that starts at
// s[i] inside double quotes: a command substitution or arithmetic expansion
// ("$("), a parameter expansion ("${") or a backquote substitution. Inside
// "$(" and "${" quoting starts afresh: single and double quotes, ANSI-C
// quotes, backslash escapes and further expansions nest; "$(" counts
// parentheses and reads "#" at the start of a word as a comment, while "${"
// ends at the first unquoted "}" (nested "${" expansions recurse). A backquote
// substitution ends at the next unescaped backquote. unsure reports a case word
// or a comment inside a "$(", or a bash 5.3 current-shell "${ ...; }" /
// "${| ...; }" expansion; ok is false when the expansion never ends.
func skipShellExpansion(s string, i int) (end int, unsure, ok bool) {
	if i >= len(s) {
		return len(s), false, false
	}
	if s[i] == '`' {
		for j := i + 1; j < len(s); j++ {
			if s[j] == '\\' {
				if j+1 >= len(s) {
					return len(s), false, false
				}
				j++
				continue
			}
			if s[j] == '`' {
				return j + 1, false, true
			}
		}
		return len(s), false, false
	}
	if s[i] != '$' || i+1 >= len(s) || (s[i+1] != '(' && s[i+1] != '{') {
		return i, false, false
	}
	cmdSub := s[i+1] == '('
	contentStart := i + 2
	j := contentStart
	if !cmdSub && j < len(s) && (s[j] == ' ' || s[j] == '\t' || s[j] == '\n' || s[j] == '|') {
		// bash 5.3 "${ command; }" and "${| command; }" run in the current shell.
		unsure = true
	}
	depth := 1
	for j < len(s) {
		c := s[j]
		switch c {
		case '\\':
			if j+1 >= len(s) {
				return len(s), unsure, false
			}
			j += 2
		case '\'':
			q := strings.IndexByte(s[j+1:], '\'')
			if q < 0 {
				return len(s), unsure, false
			}
			j += q + 2
		case '"':
			subEnd, subUnsure, subOK := skipDoubleQuote(s, j)
			if subUnsure {
				unsure = true
			}
			if !subOK {
				return len(s), true, false
			}
			j = subEnd
		case '`':
			subEnd, subUnsure, subOK := skipShellExpansion(s, j)
			if subUnsure {
				unsure = true
			}
			if !subOK {
				return len(s), true, false
			}
			j = subEnd
		case '$':
			if j+1 < len(s) {
				switch s[j+1] {
				case '(', '{':
					subEnd, subUnsure, subOK := skipShellExpansion(s, j)
					if subUnsure {
						unsure = true
					}
					if !subOK {
						return len(s), true, false
					}
					j = subEnd
					continue
				case '\'':
					subEnd, subOK := skipANSICQuote(s, j)
					if !subOK {
						return len(s), true, false
					}
					j = subEnd
					continue
				case '$':
					j += 2
					continue
				}
			}
			j++
		case '#':
			if cmdSub && (j == contentStart || isShellBoundary(s[j-1])) {
				unsure = true
				nl := strings.IndexByte(s[j:], '\n')
				if nl < 0 {
					return len(s), true, false
				}
				j += nl + 1
				continue
			}
			j++
		case '(':
			if cmdSub {
				depth++
			}
			j++
		case ')':
			if cmdSub {
				depth--
				if depth == 0 {
					return j + 1, unsure, true
				}
			}
			j++
		case '}':
			if !cmdSub {
				return j + 1, unsure, true
			}
			j++
		default:
			if cmdSub && c == 'c' && (j == contentStart || isShellBoundary(s[j-1])) &&
				strings.HasPrefix(s[j:], "case") &&
				(j+4 == len(s) || isShellBoundary(s[j+4])) {
				unsure = true
				j += 4
				continue
			}
			j++
		}
	}
	return len(s), unsure, false
}

func skipDoubleQuote(s string, start int) (end int, unsure, ok bool) {
	for j := start + 1; j < len(s); j++ {
		c := s[j]
		if c == '\\' && j+1 < len(s) {
			next := s[j+1]
			if next == '\n' || next == '"' || next == '\\' || next == '$' || next == '`' {
				j++
				continue
			}
		}
		if (c == '$' && j+1 < len(s) && (s[j+1] == '(' || s[j+1] == '{')) || c == '`' {
			subEnd, subUnsure, subOK := skipShellExpansion(s, j)
			if subUnsure {
				unsure = true
			}
			if !subOK {
				return len(s), true, false
			}
			j = subEnd - 1
			continue
		}
		if c == '"' {
			return j + 1, unsure, true
		}
	}
	return len(s), unsure, false
}

func skipANSICQuote(s string, start int) (end int, ok bool) {
	for j := start + 2; j < len(s); j++ {
		if s[j] == '\\' {
			if j+1 >= len(s) {
				return len(s), false
			}
			j++
			continue
		}
		if s[j] == '\'' {
			return j + 1, true
		}
	}
	return len(s), false
}

func isShellBoundary(c byte) bool {
	switch c {
	case ' ', '\t', '\n', ';', '&', '|', '(', ')':
		return true
	}
	return false
}

// stepCommand is one shell command of a workflow step and the directory it runs in,
// relative to the repository root. An empty dir means the directory is unknown.
type stepCommand struct {
	dir   string
	words []string
}

// workflowCommands resolves the commands of every step of job together with the
// repository-relative directory each command runs in.
//
// Resolution rules:
//   - For run steps, the starting directory comes from workflow
//     defaults.run.working-directory, overridden by the job's, overridden by the
//     step's working-directory (defaults.run applies to run steps only).
//   - A run step whose effective shell (step shell, else job defaults.run.shell,
//     else workflow defaults.run.shell) is set to anything other than bash or sh
//     (or a bash/sh command template such as "bash -e {0}") resolves every
//     command of that step to unknown ("").
//   - A run step with no shell at any level, in a job whose runs-on is not an
//     Ubuntu or macOS label, runs in an unknown directory.
//   - A run step whose environment may set a shell startup name
//     (shellStartupNames: an env at any level, the job container's options, or
//     an earlier step writing $GITHUB_ENV), or after an earlier step that
//     writes $GITHUB_ENV other than with echo and a literal name, or whose
//     shell template passes options other than those posixShellOptionsKnown
//     allows, resolves every command to unknown.
//   - A plain list-member "cd <path>" with a safe relative path (preceded by
//     start of script, newline, ";", "&", or "&&" directly after another resolved
//     cd, followed by end of script, newline, ";", "&&", or "|| exit"/
//     "|| return", in an and-or list that is not backgrounded with "&") updates
//     the directory for the rest of the script; any other cd placement, pushd,
//     popd, non-first-word cd/pushd/popd, shell keyword/wrapper, function
//     definition, here-document, alias, trap, mapfile/readarray callback, or
//     command starting with "(" or "{" makes the directory unknown for the
//     rest of the script.
//   - A command that starts inside a command substitution, process
//     substitution, backquote pair, array or "${" expansion runs in an
//     unknown directory, and a cd, pushd or popd there makes the directory
//     unknown for the rest of the script; a command substitution, process
//     substitution, backquote pair, array or "${" expansion that spans lines,
//     a "case" inside a substitution, an unmatched ")", or a "case", comment,
//     or unclosed expansion inside a double-quoted substitution makes the
//     directory unknown for the rest of the script.
//   - go -C <dir> (or --C, -C=, --C=) directly after "go" or its subcommand
//     applies to that command only, and its -C words are removed so command
//     matchers see the subcommand directly.
//   - golangci/golangci-lint-action steps become `golangci-lint run <args>` in
//     the directory given by inputs["working-directory"] (defaulting to ".").
//   - make <targets> in the repository root is expanded via
//     expandWorkflowMakeTarget (preserving go -C commands and raw recipe shell
//     constructs), with each recipe command resolved through the same directory
//     helper. A target whose Makefile shell is not known, or that make may run
//     with a recipe from another rule (makeRecipesKnown), runs in an unknown
//     directory, as does any target it follows.
//   - A command in an and-or list backgrounded with "&" runs in an unknown
//     directory, and its make call is not expanded.
//   - A run step that runs make and sets a make control variable, in its
//     script or through an env or an earlier $GITHUB_ENV write, is a problem
//     for each variable, and its make calls run no command.
//   - Any directory containing "${{", shell expansion characters, absolute paths,
//     or ".." escaping the repository becomes unknown ("").
func workflowCommands(workflow, job map[string]any, makefile string) (commands []stepCommand, problems []string) {
	if job == nil {
		return nil, nil
	}
	rawSteps, ok := job["steps"].([]any)
	if !ok {
		return nil, nil
	}

	wfDefaults := defaultsRun(workflow)
	jobDefaults := defaultsRun(job)
	var earlierRuns []string

	for _, item := range rawSteps {
		step, ok := item.(map[string]any)
		if !ok {
			continue
		}

		if uses, _ := step["uses"].(string); strings.HasPrefix(uses, "golangci/golangci-lint-action@") {
			inputs, _ := step["with"].(map[string]any)
			dir := resolveActionWorkingDir(inputs)
			args, _ := inputs["args"].(string)
			args = strings.ReplaceAll(strings.ReplaceAll(args, "\r\n", " "), "\n", " ")
			for _, words := range gatePatterns("golangci-lint run " + args) {
				commands = append(commands, stepCommand{dir: dir, words: words})
			}
			continue
		}

		run, ok := step["run"].(string)
		if !ok || strings.TrimSpace(run) == "" {
			continue
		}

		dir := resolveStepRunWorkingDir(wfDefaults, jobDefaults, step)
		if !resolveStepRunShellSupported(wfDefaults, jobDefaults, step) ||
			(!stepShellSet(wfDefaults, jobDefaults, step) && !jobRunsOnPOSIX(job)) {
			dir = ""
		}
		envNames, known := stepEnvNames(workflow, job, step, earlierRuns)
		if !known || slices.ContainsFunc(envNames, isShellStartupName) {
			dir = ""
		}
		earlierRuns = append(earlierRuns, run)
		runCommands := tokenizeShellCommands(run)
		controlled := stepControlVariables(runCommands, envNames)
		for _, name := range controlled {
			label, _ := step["name"].(string)
			if label == "" {
				label = strings.TrimSpace(run)
			}
			problems = append(problems, fmt.Sprintf("workflow step %q %s", label, controlVariableProblem(name)))
		}
		stepCmds, stepProblems := resolveShellCommands(
			dir,
			runCommands,
			true,
			func(makeDir string, words []string) ([]stepCommand, []string) {
				expanded, makeProblems := expandWorkflowMake(makeDir, words, makefile)
				if len(controlled) > 0 {
					expanded = nil
				}
				return expanded, makeProblems
			},
		)
		commands = append(commands, stepCmds...)
		problems = append(problems, stepProblems...)
	}

	return commands, problems
}

// stepControlVariables returns the make control variables that a run step that
// runs make sets in its commands or gets from envNames, and none for a step
// that runs no make.
func stepControlVariables(cmds []shellCommand, envNames []string) []string {
	settings, runsMake := scriptControlVariables(cmds)
	if !runsMake {
		return nil
	}
	var names []string
	for _, set := range settings {
		names = append(names, set.name)
	}
	for _, name := range envNames {
		if mayNameMakeControlVariable(name) && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

func resolveShellCommands(
	dir string,
	cmds []shellCommand,
	allowCD bool,
	expandMake func(dir string, words []string) ([]stepCommand, []string),
) (commands []stepCommand, problems []string) {
	lastKnownCD := false
	for i, cmd := range cmds {
		if cmd.unsure {
			dir = ""
		}
		afterKnownCD := lastKnownCD
		lastKnownCD = false
		if hasHeredoc(cmd.assigns) {
			dir = ""
		}
		words := cmd.words
		if len(words) == 0 {
			continue
		}
		if cmd.nested {
			// A command inside a substitution or expansion runs in a subshell, or in
			// this shell for bash 5.3's "${ ...; }", so its directory is unknown and a
			// directory change in it leaves the rest of the script unknown.
			switch {
			case words[0] == "cd" || words[0] == "pushd" || words[0] == "popd":
				dir = ""
				continue
			case makesDirUnknown(words):
				dir = ""
			}
			commands = append(commands, stepCommand{dir: "", words: words})
			continue
		}
		if words[0] == "cd" {
			if allowCD && !hasUnknownDirArg(words[1:]) && isPlainCDPlacement(cmds, i, afterKnownCD) {
				dir = resolveCDDir(dir, words[1:])
				lastKnownCD = dir != ""
			} else {
				dir = ""
			}
			continue
		}
		if words[0] == "pushd" || words[0] == "popd" {
			dir = ""
			continue
		}
		if makesDirUnknown(words) {
			dir = ""
			commands = append(commands, stepCommand{dir: "", words: words})
			continue
		}
		if andOrListBackgrounded(cmds, i) {
			// A backgrounded list's exit status is lost, so its commands count
			// for no module and its make calls are not followed.
			commands = append(commands, stepCommand{dir: "", words: words})
			continue
		}
		if expandMake != nil && words[0] == "make" && dir == "." {
			expanded, makeProblems := expandMake(dir, words)
			commands = append(commands, expanded...)
			problems = append(problems, makeProblems...)
			continue
		}
		cmdDir, cmdWords := resolveGoChdir(dir, words)
		commands = append(commands, stepCommand{dir: cmdDir, words: cmdWords})
	}
	return commands, problems
}

// isPlainCDPlacement reports whether the cd at cmds[idx] runs in the script's
// own shell whenever the commands after it run. It must start its and-or list
// or follow "&&" directly after another cd that resolved to a known directory
// (any other command before "&&" may skip it), must not be a pipeline member,
// may be followed only by "&&" or by "|| exit"/"|| return", and its and-or list
// must not be backgrounded with "&", which runs the whole list in a subshell.
func isPlainCDPlacement(cmds []shellCommand, idx int, afterKnownCD bool) bool {
	cmd := cmds[idx]
	switch cmd.prevOp {
	case "", "\n", ";", "&":
	case "&&":
		if !afterKnownCD {
			return false
		}
	default:
		return false
	}
	if andOrListBackgrounded(cmds, idx) {
		return false
	}
	switch cmd.nextOp {
	case "", "\n", ";", "&&":
		return true
	case "||":
		if idx+1 >= len(cmds) {
			return false
		}
		next := cmds[idx+1]
		if next.prevOp != "||" || len(next.words) == 0 {
			return false
		}
		if next.words[0] != "exit" && next.words[0] != "return" {
			return false
		}
		switch next.nextOp {
		case "", "\n", ";", "&&":
			return true
		default:
			return false
		}
	default:
		return false
	}
}

// andOrListBackgrounded reports whether cmds[idx] runs in the background: its
// and-or list ends with "&", or a group that holds it (a brace group, a
// subshell, an if, a loop or a case) is part of an and-or list that does. The
// tokenizer ends a backgrounded list with the operator "&"; a word may still
// hold a ">&" that hasControlAmpersand counts conservatively.
func andOrListBackgrounded(cmds []shellCommand, idx int) bool {
	if listBackgrounded(cmds, idx) {
		return true
	}
	// Walk on to the commands that close a group holding cmds[idx]. A group that
	// opens and closes after cmds[idx] holds nothing of it; one more closer than
	// opener ends a group that does, and the walk goes on for the outer groups.
	depth := 0
	for j := idx + 1; j < len(cmds); j++ {
		depth += groupDelta(cmds[j])
		if depth >= 0 {
			continue
		}
		if listBackgrounded(cmds, j) {
			return true
		}
		depth = 0
	}
	return false
}

// listBackgrounded reports whether the and-or list that starts at cmds[idx]
// ends with "&". A group that opens in the list is followed to the command that
// closes it, whose operator goes on with the list.
func listBackgrounded(cmds []shellCommand, idx int) bool {
	for j := idx; j < len(cmds); j++ {
		if j > idx && groupDelta(cmds[j]) > 0 {
			if j = groupEnd(cmds, j); j < 0 {
				// A group the commands never close cannot be followed.
				return true
			}
		}
		for _, word := range slices.Concat(cmds[j].assigns, cmds[j].words) {
			if hasControlAmpersand(word) {
				return true
			}
		}
		switch cmds[j].nextOp {
		case "&":
			return true
		case "&&", "||", "|", "|&":
		default:
			return false
		}
	}
	return false
}

// groupEnd returns the index of the command that closes the groups that
// cmds[idx] leaves open, or -1.
func groupEnd(cmds []shellCommand, idx int) int {
	depth := groupDelta(cmds[idx])
	for j := idx + 1; j < len(cmds); j++ {
		if depth += groupDelta(cmds[j]); depth <= 0 {
			return j
		}
	}
	return -1
}

// groupOpeners are the keywords that open a group, and groupClosers the
// keywords that close one. A subshell is read from its parentheses.
var (
	groupOpeners = []string{"{", "if", "while", "until", "for", "select", "case"}
	groupClosers = []string{"}", "fi", "done", "esac"}
)

// groupToken matches a parenthesis, a redirection with its target when glued,
// or a plain part of a word.
var groupToken = regexp.MustCompile(`[()]|(?:\d+|&)?[<>]+[&|-]?[^()<>]*|[^()<>]+`)

// groupDelta returns the number of groups that cmd opens minus the number that
// it closes, read from its unquoted text: every parenthesis, and the keywords
// where the shell reads a command name. Redirections are skipped wherever they
// stand, so "}>log" and "true) >log 2>&1" close their group. A ")" that ends a
// case pattern counts as a closer too, which only widens the search for an "&".
func groupDelta(cmd shellCommand) int {
	delta := 0
	command := true
	previous := ""
	skip := false
	for _, word := range cmd.shape {
		for _, token := range groupToken.FindAllString(word, -1) {
			switch {
			case token == "(":
				delta++
			case token == ")":
				// A function header, a subshell or a case pattern ends here, and a
				// keyword may follow.
				delta--
				command = true
			case isRedirectionWord(token):
				skip = redirectionTakesNextWord(token)
				continue
			case skip:
				skip = false
				continue
			case !command:
			case previous == "function", slices.Contains([]string{"!", "then", "do", "else", "elif", "time", "function"}, token):
			case slices.Contains(groupClosers, token):
				delta--
			case slices.Contains(groupOpeners, token):
				delta++
				command = !slices.Contains([]string{"for", "select", "case"}, token)
			default:
				command = false
			}
			skip = false
			previous = token
		}
	}
	return delta
}

// hasControlAmpersand reports whether word contains an "&" that may act as a
// background control operator. Redirections "&>"/"&>>" and ">&N"/"<&N"/">&-"/
// "<&-" (where N is an ASCII digit) are ignored; a bare ">&" or ">&file" still
// counts conservatively.
func hasControlAmpersand(word string) bool {
	for i := range len(word) {
		if word[i] != '&' {
			continue
		}
		if i+1 < len(word) && word[i+1] == '>' {
			continue
		}
		if i > 0 && (word[i-1] == '>' || word[i-1] == '<') &&
			i+1 < len(word) && (word[i+1] == '-' || (word[i+1] >= '0' && word[i+1] <= '9')) {
			continue
		}
		return true
	}
	return false
}

// hasHeredoc reports whether any word starts a here-document ("<<", "<<-",
// "cat<<EOF"). The tokenizer splits a here-document body into commands, so
// nothing after it can be resolved. A run of exactly three "<" is a
// here-string, which carries no body; longer runs fail closed.
func hasHeredoc(words []string) bool {
	for _, word := range words {
		run := 0
		for i := 0; i <= len(word); i++ {
			if i < len(word) && word[i] == '<' {
				run++
				continue
			}
			if run >= 2 && run != 3 {
				return true
			}
			run = 0
		}
	}
	return false
}

// runsCodeArgs reports whether the command takes shell code as an argument that
// later runs in the script's own shell: an alias, a trap action, or a mapfile
// or readarray callback (-C).
func runsCodeArgs(words []string) bool {
	switch words[0] {
	case "alias", "trap":
		return true
	case "mapfile", "readarray":
		for _, word := range words[1:] {
			if strings.HasPrefix(word, "-") && !strings.HasPrefix(word, "--") && strings.Contains(word, "C") {
				return true
			}
		}
	}
	return false
}

func hasUnknownDirArg(args []string) bool {
	for _, word := range args {
		switch word {
		case "cd", "pushd", "popd":
			return true
		}
	}
	return false
}

func makesDirUnknown(words []string) bool {
	if len(words) == 0 {
		return false
	}
	first := words[0]
	if strings.HasPrefix(first, "(") || strings.HasPrefix(first, "{") || isFunctionDef(words) ||
		hasHeredoc(words) || runsCodeArgs(words) {
		return true
	}
	switch first {
	case "if", "then", "elif", "else", "while", "until", "for", "do", "case",
		"!", "command", "builtin", "eval", "source", ".", "exec", "function":
		return true
	}
	return hasUnknownDirArg(words[1:])
}

func isFunctionDef(words []string) bool {
	first := words[0]
	if strings.HasSuffix(first, "()") || strings.HasSuffix(first, "(){") || strings.HasSuffix(first, "()(") {
		return true
	}
	return len(words) >= 2 && (words[1] == "()" || strings.HasPrefix(words[1], "()"))
}

func expandWorkflowMake(dir string, words []string, makefile string) (commands []stepCommand, problems []string) {
	quoted := strings.Join(words, " ")
	inv := parseMakeArgs(words[1:])
	for _, problem := range inv.problems {
		problems = append(problems, fmt.Sprintf("workflow command %q: %s", quoted, problem))
	}
	for _, target := range inv.targets {
		shellCmds, known, targetProblems := expandWorkflowMakeTarget(makefile, target, nil)
		for _, problem := range targetProblems {
			problems = append(problems, fmt.Sprintf("workflow command %q: %s", quoted, problem))
		}
		// expandWorkflowMakeTarget flattens separate recipe lines and
		// prerequisites, so any cd inside a recipe fails closed (allowCD=false)
		// while keeping the same unknown-directory rules as workflowCommands. A
		// target whose recipes make may run differently from how they read
		// runs in an unknown directory.
		targetDir := dir
		if !known {
			targetDir = ""
		}
		expanded, _ := resolveShellCommands(targetDir, shellCmds, false, nil)
		commands = append(commands, expanded...)
	}
	if name, found := makefileControlAssignment(makefile); found {
		return nil, append(problems, fmt.Sprintf("workflow command %q: the Makefile %s", quoted, controlVariableProblem(name)))
	}
	return commands, problems
}

// expandWorkflowMakeTarget returns the raw tokenized shell commands make runs
// for target in makefile (prerequisites that are targets, then recipe commands,
// expanding recursive make calls) without stripping go -C or shell wrappers so
// resolveShellCommands can track nested-module directories and fail closed.
// known is false when make may run a recipe this reader does not see for any
// target it follows, or with a shell it cannot vouch for (makeRecipesKnown).
func expandWorkflowMakeTarget(makefile, target string, running []string) (commands []shellCommand, known bool, problems []string) {
	if slices.Contains(running, target) {
		return nil, true, []string{fmt.Sprintf("make target %q runs itself", target)}
	}
	prerequisites, recipe, ok := makefileRule(makefile, target)
	if !ok {
		return nil, true, []string{fmt.Sprintf("unknown make target %q", target)}
	}
	known = makeRecipesKnown(makefile, target)
	running = append(slices.Clone(running), target)
	expand := func(name string) {
		c, k, p := expandWorkflowMakeTarget(makefile, name, running)
		commands = append(commands, c...)
		known = known && k
		problems = append(problems, p...)
	}
	for _, prerequisite := range prerequisites {
		if _, _, isTarget := makefileRule(makefile, prerequisite); isTarget {
			expand(prerequisite)
		}
	}
	recipeStart := len(commands)
	recipeCommands := tokenizeShellCommands(recipe)
	settings, _ := scriptControlVariables(recipeCommands)
	for _, set := range settings {
		problems = append(problems, fmt.Sprintf("make target %q %s", target, controlVariableProblem(set.name)))
	}
	for _, cmd := range recipeCommands {
		if hasHeredoc(cmd.assigns) || !isMakeCommand(cmd.words) {
			commands = append(commands, cmd)
			continue
		}
		inv := parseMakeArgs(cmd.words[1:])
		for _, problem := range inv.problems {
			problems = append(problems, fmt.Sprintf("make target %q %s", target, problem))
		}
		for _, name := range inv.targets {
			expand(name)
		}
	}
	if len(settings) > 0 {
		commands = commands[:recipeStart]
	}
	return commands, known, problems
}

type runDefaults struct {
	workingDir string
	wdSet      bool
	wdInvalid  bool
	shell      string
	shellSet   bool
	shellBad   bool
}

func defaultsRun(container map[string]any) runDefaults {
	if container == nil {
		return runDefaults{}
	}
	defaults, ok := container["defaults"].(map[string]any)
	if !ok {
		return runDefaults{}
	}
	run, ok := defaults["run"].(map[string]any)
	if !ok {
		return runDefaults{}
	}
	wd, wdSet, wdBad := readStringField(run, "working-directory")
	sh, shSet, shBad := readStringField(run, "shell")
	return runDefaults{
		workingDir: wd,
		wdSet:      wdSet,
		wdInvalid:  wdBad,
		shell:      sh,
		shellSet:   shSet,
		shellBad:   shBad,
	}
}

func readStringField(m map[string]any, key string) (raw string, set, invalid bool) {
	if m == nil {
		return "", false, false
	}
	val, exists := m[key]
	if !exists || val == nil {
		return "", false, false
	}
	s, ok := val.(string)
	if !ok {
		return "", true, true
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false, false
	}
	return s, true, false
}

func resolveActionWorkingDir(inputs map[string]any) string {
	raw, set, invalid := readStringField(inputs, "working-directory")
	if invalid {
		return ""
	}
	if !set {
		return "."
	}
	return resolveRelativeDir(".", raw)
}

func resolveStepRunWorkingDir(wfDefaults, jobDefaults runDefaults, step map[string]any) string {
	raw, invalid := "", false
	if wfDefaults.wdSet {
		raw, invalid = wfDefaults.workingDir, wfDefaults.wdInvalid
	}
	if jobDefaults.wdSet {
		raw, invalid = jobDefaults.workingDir, jobDefaults.wdInvalid
	}
	if stepRaw, stepSet, stepInvalid := readStringField(step, "working-directory"); stepSet {
		raw, invalid = stepRaw, stepInvalid
	}
	if invalid {
		return ""
	}
	if raw == "" {
		return "."
	}
	return resolveRelativeDir(".", raw)
}

func resolveStepRunShellSupported(wfDefaults, jobDefaults runDefaults, step map[string]any) bool {
	raw, invalid := "", false
	if wfDefaults.shellSet {
		raw, invalid = wfDefaults.shell, wfDefaults.shellBad
	}
	if jobDefaults.shellSet {
		raw, invalid = jobDefaults.shell, jobDefaults.shellBad
	}
	if stepRaw, stepSet, stepInvalid := readStringField(step, "shell"); stepSet {
		raw, invalid = stepRaw, stepInvalid
	}
	if invalid {
		return false
	}
	if raw == "" {
		return true
	}
	return isSupportedPosixShell(raw)
}

// stepShellSet reports whether a shell is set for step at any level.
func stepShellSet(wfDefaults, jobDefaults runDefaults, step map[string]any) bool {
	_, set, _ := readStringField(step, "shell")
	return set || wfDefaults.shellSet || jobDefaults.shellSet
}

// jobRunsOnPOSIX reports whether the job's runner uses bash or sh when a step
// sets no shell. Every real job sets runs-on, so a missing one models Linux.
func jobRunsOnPOSIX(job map[string]any) bool {
	raw, set := job["runs-on"]
	if !set {
		return true
	}
	label, ok := raw.(string)
	if !ok || strings.Contains(label, "${{") {
		return false
	}
	label = strings.ToLower(label)
	return strings.HasPrefix(label, "ubuntu-") || strings.HasPrefix(label, "macos-")
}

// isSupportedPosixShell reports whether a shell value is bash or sh, or a
// command template that passes it only known options before the script.
func isSupportedPosixShell(shell string) bool {
	if strings.Contains(shell, "${{") {
		return false
	}
	fields := strings.Fields(shell)
	if len(fields) == 0 {
		return true
	}
	switch fields[0] {
	case "bash", "sh", "/bin/bash", "/bin/sh", "/usr/bin/bash", "/usr/bin/sh":
	default:
		return false
	}
	if len(fields) == 1 {
		return true
	}
	return fields[len(fields)-1] == "{0}" && posixShellOptionsKnown(fields[1:len(fields)-1])
}

// posixShellOptionsKnown reports whether args, the options a sh or bash command
// line passes before its script or command string, leave the shell running only
// that script: each is --noprofile, --norc, or a cluster of the letters e, u,
// x, v and o behind "-" or "+", where each o takes the next argument as
// errexit, nounset, xtrace, verbose or pipefail. Login and interactive shells
// read startup files, and -n or -o noexec runs nothing.
func posixShellOptionsKnown(args []string) bool {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--noprofile" || arg == "--norc" {
			continue
		}
		if len(arg) < 2 || (arg[0] != '-' && arg[0] != '+') {
			return false
		}
		for _, letter := range arg[1:] {
			switch letter {
			case 'e', 'u', 'x', 'v':
			case 'o':
				i++
				if i >= len(args) || !slices.Contains([]string{"errexit", "nounset", "xtrace", "verbose", "pipefail"}, args[i]) {
					return false
				}
			default:
				return false
			}
		}
	}
	return true
}

// isPosixCommandStringOption reports whether arg is a cluster of e, u, x and v
// ending in c, such as -c or -ec, after which sh or bash reads its command
// string.
func isPosixCommandStringOption(arg string) bool {
	letters, dashed := strings.CutPrefix(arg, "-")
	letters, command := strings.CutSuffix(letters, "c")
	return dashed && command && strings.Trim(letters, "euxv") == ""
}

// envAssignment matches the names a script may write to $GITHUB_ENV, as
// NAME=value or NAME<<delimiter.
var envAssignment = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)(?:=|<<)`)

// dottedEnvAssignment matches a make special variable, such as .SHELLFLAGS,
// written the same way; envAssignment reads it without its ".".
var dottedEnvAssignment = regexp.MustCompile(`(?m)(?:^|[\s"'])(\.[A-Za-z_][A-Za-z0-9_]*)(?:=|<<)`)

// shellStartupNames are the environment names that make a POSIX shell run
// other code before a script, run nothing, or move a relative cd: BASH_ENV (a
// file bash runs first), SHELLOPTS and BASHOPTS (options bash sets at start,
// noexec among them), CDPATH (directories cd searches first), and the prefix of
// BASH_FUNC_ names (functions bash imports, which can replace any command).
var shellStartupNames = []string{"BASH_ENV", "SHELLOPTS", "BASHOPTS", "CDPATH", shellStartupFunctionPrefix}

// shellStartupFunctionPrefix starts the name of a function bash imports from
// its environment.
const shellStartupFunctionPrefix = "BASH_FUNC_"

// isShellStartupName reports whether name is in shellStartupNames or starts
// with BASH_FUNC_.
func isShellStartupName(name string) bool {
	return slices.Contains(shellStartupNames, name) || strings.HasPrefix(name, shellStartupFunctionPrefix)
}

// mentionedShellStartupNames returns the shellStartupNames that text contains,
// in list order.
func mentionedShellStartupNames(text string) []string {
	var names []string
	for _, name := range shellStartupNames {
		if strings.Contains(text, name) {
			names = append(names, name)
		}
	}
	return names
}

// optionQuotes are the characters that quote part of a container option.
const optionQuotes = `"'\`

// shortValueOptions are the short options of the container CLI, other than -e,
// that take a value: the rest of a cluster after one of them is its value.
const shortValueOptions = "achlmpuvw"

// shortEnvOption reads a single-dash word of container options as a cluster of
// short options, such as -ie, -eNAME=x or -e=NAME=x. set reports whether the
// cluster sets a variable, and assignment is the text after its e, empty when
// the next word holds it. known is false when a quote comes before an e, which
// the guard does not tell from a value.
func shortEnvOption(word string) (assignment string, set, known bool) {
	for i := 1; i < len(word); i++ {
		rest := word[i+1:]
		switch {
		case word[i] == 'e':
			return strings.TrimPrefix(strings.Trim(rest, optionQuotes), "="), true, true
		case strings.IndexByte(optionQuotes, word[i]) >= 0:
			return "", false, !strings.Contains(rest, "e")
		case word[i] == '=' || strings.IndexByte(shortValueOptions, word[i]) >= 0:
			return "", false, true
		}
	}
	return "", false, true
}

// containerEnvNames returns the names a job container's options set with --env
// or -e, alone or in a cluster of short options such as -ie, and every shell
// startup name they mention. The value of another option is read as an option
// too, which can only add names. known is false for options that are not a
// string, hold an expression, read an env file (--env-file), quote part of an
// option's own name, or write a name with a quote inside or a reference, which
// the guard cannot read.
func containerEnvNames(container map[string]any) (names []string, known bool) {
	raw, set := container["options"]
	if !set || raw == nil {
		return nil, true
	}
	options, ok := raw.(string)
	if !ok || strings.Contains(options, "${{") || strings.Contains(options, "--env-file") {
		return nil, false
	}
	words := strings.Fields(options)
	for i, word := range words {
		flag, assignment, _ := strings.Cut(word, "=")
		bare := strings.TrimLeft(flag, optionQuotes)
		switch {
		case flag == "--env":
		case strings.HasPrefix(bare, "--") || bare != flag && strings.HasPrefix(bare, "-"):
			if strings.ContainsAny(flag, optionQuotes) {
				return nil, false
			}
			continue
		case strings.HasPrefix(flag, "-"):
			var isEnv, readable bool
			assignment, isEnv, readable = shortEnvOption(word)
			if !readable {
				return nil, false
			}
			if !isEnv {
				continue
			}
		default:
			continue
		}
		if assignment == "" && i+1 < len(words) {
			assignment = words[i+1]
		}
		name, _, _ := strings.Cut(strings.Trim(assignment, `"'`), "=")
		if strings.ContainsAny(name, "\"'$`\\") {
			return nil, false
		}
		names = append(names, name)
	}
	return append(names, mentionedShellStartupNames(options)...), true
}

// stepEnvNames returns the names of the environment variables a run step may
// get from its workflow, job, job container and step env, from the job
// container's options (containerEnvNames), and from earlier run steps of the
// job that write $GITHUB_ENV (every NAME= and NAME<< in such a script, and every
// shell startup name it mentions, and the names githubEnvWrites reads). known is
// false when one of those env fields is not a map or the container options
// cannot be read, or when such a script writes $GITHUB_ENV in a way
// githubEnvWrites cannot read.
func stepEnvNames(workflow, job, step map[string]any, earlierRuns []string) (names []string, known bool) {
	container, _ := job["container"].(map[string]any)
	known = true
	for _, level := range []map[string]any{workflow, job, container, step} {
		raw, set := level["env"]
		if !set || raw == nil {
			continue
		}
		env, ok := raw.(map[string]any)
		if !ok {
			known = false
			continue
		}
		names = append(names, slices.Sorted(maps.Keys(env))...)
	}
	optionNames, optionsKnown := containerEnvNames(container)
	names = append(names, optionNames...)
	known = known && optionsKnown
	for _, script := range earlierRuns {
		if !strings.Contains(script, "GITHUB_ENV") {
			continue
		}
		for _, pattern := range []*regexp.Regexp{envAssignment, dottedEnvAssignment} {
			for _, match := range pattern.FindAllStringSubmatch(script, -1) {
				names = append(names, match[1])
			}
		}
		names = append(names, mentionedShellStartupNames(script)...)
		written, readable := githubEnvWrites(script)
		names = append(names, written...)
		known = known && readable
	}
	return names, known
}

// githubEnvName matches a name written literally, also a make special variable
// such as .SHELLFLAGS.
var githubEnvName = regexp.MustCompile(`^\.?[A-Za-z_][A-Za-z0-9_]*$`)

// githubEnvWrites returns the names that script writes to $GITHUB_ENV, as the
// tokenizer reads it. readable is false when a command that mentions
// GITHUB_ENV is not an echo whose only mention is the file it appends to or
// writes (">>" or ">"), or when a line it writes holds a backslash or does not
// start with a literal name before "=" or "<<" (echo -n, which leaves its line
// open, is such a line). A write that is not
// readable may set any name, so the names of the later steps are unknown.
func githubEnvWrites(script string) (names []string, readable bool) {
	for _, cmd := range tokenizeShellCommands(script) {
		mentions := slices.ContainsFunc(slices.Concat(cmd.assigns, cmd.words), func(word string) bool {
			return strings.Contains(word, "GITHUB_ENV")
		})
		if !mentions {
			continue
		}
		if len(cmd.assigns) > 0 || len(cmd.words) == 0 || cmd.words[0] != "echo" {
			return names, false
		}
		var operands []string
		target := false
		for _, word := range cmd.words[1:] {
			switch {
			case target:
				target = false
			case word == ">>" || word == ">":
				target = true
			case strings.HasPrefix(word, ">"):
			case strings.Contains(word, "GITHUB_ENV"):
				return names, false
			default:
				operands = append(operands, word)
			}
		}
		// -n leaves the last line open, so that the next write continues it; it
		// is read as text, which is no name.
		for len(operands) > 0 && slices.Contains([]string{"-e", "-E"}, operands[0]) {
			operands = operands[1:]
		}
		text := strings.Join(operands, " ")
		if strings.Contains(text, "\\") {
			return names, false
		}
		for _, line := range strings.Split(text, "\n") {
			name, ok := githubEnvLineName(line)
			if !ok {
				return names, false
			}
			names = append(names, name)
		}
	}
	return names, true
}

// githubEnvLineName returns the name that a line written to $GITHUB_ENV sets:
// the literal name before its first "=" or "<<". ok is false for a line with
// neither, which a write that leaves its line open may complete.
func githubEnvLineName(line string) (name string, ok bool) {
	end := strings.Index(line, "=")
	if heredoc := strings.Index(line, "<<"); heredoc >= 0 && (end < 0 || heredoc < end) {
		end = heredoc
	}
	if end < 0 {
		return "", false
	}
	name = line[:end]
	return name, githubEnvName.MatchString(name)
}

func resolveCDDir(dir string, args []string) string {
	if len(args) != 1 || strings.HasPrefix(args[0], "-") || strings.ContainsAny(args[0], "&><(){}") {
		return ""
	}
	return resolveRelativeDir(dir, args[0])
}

func resolveRelativeDir(base, target string) string {
	if base == "" || target == "" {
		return ""
	}
	// Reject absolute paths, Windows drive-letter paths (any second-character
	// ":" such as "C:" fails closed), expressions, and shell expansions.
	if strings.HasPrefix(target, "/") ||
		strings.HasPrefix(target, "\\") ||
		(len(target) >= 2 && target[1] == ':') ||
		strings.Contains(target, "${{") ||
		strings.ContainsAny(target, "$~`") {
		return ""
	}
	joined := path.Clean(path.Join(base, strings.ReplaceAll(target, "\\", "/")))
	if joined == ".." || strings.HasPrefix(joined, "../") {
		return ""
	}
	return joined
}

// resolveGoChdir resolves a go -C flag in either position Go accepts (right
// after "go" or right after the subcommand), applying it only to this command
// and removing the -C words so gate matchers see the subcommand directly.
func resolveGoChdir(dir string, words []string) (resolvedDir string, resolvedWords []string) {
	if len(words) < 2 || words[0] != "go" {
		return dir, words
	}
	if chdir, rest, ok := cutGoChdirFlag(words[1:]); ok {
		out := make([]string, 0, len(rest)+1)
		out = append(out, "go")
		out = append(out, rest...)
		return resolveRelativeDir(dir, chdir), out
	}
	if !strings.HasPrefix(words[1], "-") && len(words) >= 3 {
		if chdir, rest, ok := cutGoChdirFlag(words[2:]); ok {
			out := make([]string, 0, len(rest)+2)
			out = append(out, "go", words[1])
			out = append(out, rest...)
			return resolveRelativeDir(dir, chdir), out
		}
	}
	return dir, words
}

func cutGoChdirFlag(args []string) (dir string, rest []string, ok bool) {
	if len(args) == 0 {
		return "", nil, false
	}
	first := args[0]
	switch {
	case first == "-C" || first == "--C":
		if len(args) < 2 {
			return "", nil, true
		}
		return args[1], args[2:], true
	case strings.HasPrefix(first, "-C="):
		return strings.TrimPrefix(first, "-C="), args[1:], true
	case strings.HasPrefix(first, "--C="):
		return strings.TrimPrefix(first, "--C="), args[1:], true
	default:
		return "", nil, false
	}
}

func commandsInDir(commands []stepCommand, dir string) [][]string {
	if dir == "" {
		return nil
	}
	clean := path.Clean(dir)
	var matched [][]string
	for _, cmd := range commands {
		if cmd.dir == clean {
			matched = append(matched, cmd.words)
		}
	}
	return matched
}

// lastGoCommandDir returns the resolved directory of the last go command.
func lastGoCommandDir(t *testing.T, commands []stepCommand) string {
	t.Helper()
	for i := len(commands) - 1; i >= 0; i-- {
		if commands[i].words[0] == "go" {
			return commands[i].dir
		}
	}
	require.Fail(t, "no go command resolved")
	return ""
}

// bashForResolverCheck returns the bash on PATH and its major version, or ""
// where the resolver cannot be checked against bash (Windows, or no bash).
func bashForResolverCheck(t *testing.T) (bash string, major int) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Log("not checking resolved directories against bash on Windows")
		return "", 0
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Log("not checking resolved directories against bash: bash is not on PATH")
		return "", 0
	}
	out, err := exec.CommandContext(t.Context(), bash, "-c", `echo "${BASH_VERSINFO[0]}"`).Output()
	require.NoError(t, err)
	major, err = strconv.Atoi(strings.TrimSpace(string(out)))
	require.NoError(t, err)
	return bash, major
}

// bashLastGoDir runs script as step.sh with bash -e, as a workflow run step
// does, from a scratch repository root holding tools/diagrams and an env.sh
// that changes into it, and returns the root-relative directory of the last go
// invocation. BASH_ENV defines go as a function that records the directory of
// each invocation, including in subshells and child bash processes.
func bashLastGoDir(t *testing.T, bash, script string) string {
	t.Helper()
	work := t.TempDir()
	scratch, err := os.OpenRoot(work)
	require.NoError(t, err)
	t.Cleanup(func() { _ = scratch.Close() })
	require.NoError(t, scratch.MkdirAll("repo/tools/diagrams", 0o750))
	require.NoError(t, scratch.WriteFile("repo/env.sh", []byte("cd tools/diagrams\n"), 0o600))
	require.NoError(t, scratch.WriteFile("repo/step.sh", []byte(script+"\n"), 0o600))
	require.NoError(t, scratch.WriteFile("go-dirs.sh", []byte("go() { pwd -P >> \"$GO_DIR_LOG\"; }\n"), 0o600))

	root := filepath.Join(work, "repo")
	cmd := exec.CommandContext(t.Context(), bash, "-e", "step.sh")
	cmd.Dir = root
	cmd.Env = append(os.Environ(),
		"BASH_ENV="+filepath.Join(work, "go-dirs.sh"),
		"GO_DIR_LOG="+filepath.Join(work, "dirs.log"),
		"CDPATH=",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "bash output:\n%s", out)

	data, err := scratch.ReadFile("dirs.log")
	require.NoError(t, err, "go did not run; bash output:\n%s", out)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	realRoot, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)
	rel, err := filepath.Rel(realRoot, lines[len(lines)-1])
	require.NoError(t, err)
	return filepath.ToSlash(rel)
}

// hiddenModulePackages returns the ./-prefixed packages of the module rooted at
// dir (relative to the repository root) that the module's ./... skips.
func hiddenModulePackages(t *testing.T, dir string) []string {
	t.Helper()
	moduleRoot, err := filepath.Abs(filepath.Join("..", "..", filepath.FromSlash(dir)))
	require.NoError(t, err)
	hidden, err := hiddenPackagesInDir(t.Context(), moduleRoot)
	require.NoError(t, err)
	return hidden
}

func hiddenPackagesInDir(ctx context.Context, dir string) ([]string, error) {
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}

	goMod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return nil, err
	}
	if testutil.HasGoModIgnoreDirective(goMod) {
		return nil, errors.New("go.mod contains an ignore directive; update this walk to model ignored directories")
	}

	walked, err := walkModulePackages(root)
	if err != nil {
		return nil, err
	}

	listed, err := listModulePackages(ctx, root)
	if err != nil {
		return nil, err
	}

	return diffHiddenPackages(walked, listed)
}

func walkModulePackages(root string) (map[string]struct{}, error) {
	files, err := testutil.ModuleGoFiles(root, func(string) bool { return true })
	if err != nil {
		return nil, err
	}
	walked := make(map[string]struct{}, len(files))
	for dir := range files {
		rel, relErr := relativePackagePattern(root, dir)
		if relErr != nil {
			return nil, relErr
		}
		walked[rel] = struct{}{}
	}
	return walked, nil
}

func listModulePackages(ctx context.Context, root string) (map[string]struct{}, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "go", "list", "-e", "-f", "{{.Dir}}", "./...")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOFLAGS=", "GOWORK=off")
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("go list failed in %s: %w: %s", root, err, stderr.String())
	}

	listed := make(map[string]struct{})
	for line := range strings.SplitSeq(strings.TrimSpace(stdout.String()), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		resolved, err := filepath.EvalSymlinks(line)
		if err != nil {
			return nil, err
		}
		pattern, err := relativePackagePattern(root, resolved)
		if err != nil {
			return nil, err
		}
		listed[pattern] = struct{}{}
	}
	return listed, nil
}

// nestedModuleGateProblems returns the problems of one nested module's gates.
func nestedModuleGateProblems(module string, hidden []string, ciCommands, codeqlBuild []stepCommand) []string {
	required := append([]string{"./..."}, hidden...)
	ciInModule := commandsInDir(ciCommands, module)
	codeqlInModule := commandsInDir(codeqlBuild, module)

	gates := []struct {
		name       string
		commands   [][]string
		match      func([]string) bool
		defaultAll bool
	}{
		{name: "vet", commands: ciInModule, match: isGoVetCommand},
		{name: "lint", commands: ciInModule, match: isGolangciLintRunCommand, defaultAll: true},
		{name: "test", commands: ciInModule, match: isGoTestCommand},
		{name: "vulnerability scan", commands: ciInModule, match: isGovulncheckCommand},
		{name: "CodeQL build", commands: codeqlInModule, match: isGoBuildCommand},
	}

	var problems []string
	for _, gate := range gates {
		patterns, matched := extractCommandPatterns(gate.commands, gate.match, gate.defaultAll)
		if matched == 0 {
			problems = append(problems, fmt.Sprintf("no %s command runs in %s", gate.name, module))
			continue
		}
		var missing []string
		for _, want := range required {
			if !slices.Contains(patterns, want) {
				missing = append(missing, want)
			}
		}
		if len(missing) > 0 {
			problems = append(problems, fmt.Sprintf("%s commands in %s are missing package patterns %v (found %v)", gate.name, module, missing, patterns))
		}
	}
	return problems
}

func TestNestedModuleGatesNameHiddenPackages(t *testing.T) {
	root, err := os.OpenRoot(filepath.Join("..", ".."))
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()
	dirs, err := nestedModuleDirs(root.FS())
	require.NoError(t, err)
	require.Contains(t, dirs, nestedModuleExample, "the walk must see the diagrams module")

	makefileBytes, err := os.ReadFile("../../Makefile")
	require.NoError(t, err)
	makefile := string(makefileBytes)

	ciWorkflow := readWorkflowFile(t, "ci.yml")
	jobs, ok := ciWorkflow["jobs"].(map[string]any)
	require.True(t, ok, "expected jobs in ci.yml")
	jobNames := make([]string, 0, len(jobs))
	for name := range jobs {
		jobNames = append(jobNames, name)
	}
	slices.Sort(jobNames)

	var ciCommands []stepCommand
	for _, name := range jobNames {
		job, ok := jobs[name].(map[string]any)
		require.True(t, ok, "expected job %s in ci.yml", name)
		cmds, problems := workflowCommands(ciWorkflow, job, makefile)
		require.Empty(t, problems, "ci.yml job %s", name)
		ciCommands = append(ciCommands, cmds...)
	}

	codeqlWorkflow := readWorkflowFile(t, "codeql.yml")
	codeqlBuild, codeqlProblems := workflowCommands(codeqlWorkflow, workflowJob(t, codeqlWorkflow, "analyze"), makefile)
	require.Empty(t, codeqlProblems, "codeql.yml job analyze")

	for _, module := range dirs {
		t.Run(module, func(t *testing.T) {
			hidden := hiddenModulePackages(t, module)
			problems := nestedModuleGateProblems(module, hidden, ciCommands, codeqlBuild)
			require.Empty(t, problems)
		})
	}
}

func TestNestedModuleGateProblems(t *testing.T) {
	const module = nestedModuleExample

	cmd := func(dir, script string) stepCommand {
		words := gatePatterns(script)
		require.Len(t, words, 1)
		return stepCommand{dir: dir, words: words[0]}
	}

	fullCI := func(extra string) []stepCommand {
		suffix := ""
		if extra != "" {
			suffix = " " + extra
		}
		return []stepCommand{
			cmd(module, "go vet ./..."+suffix),
			cmd(module, "golangci-lint run --config=../../.golangci.yml ./..."+suffix),
			cmd(module, "go test ./..."+suffix),
			cmd(module, "govulncheck -show verbose ./..."+suffix),
		}
	}

	fullCodeQL := func(extra string) []stepCommand {
		suffix := ""
		if extra != "" {
			suffix = " " + extra
		}
		return []stepCommand{
			cmd(module, "go build ./..."+suffix),
		}
	}

	tests := []struct {
		name        string
		hidden      []string
		ciCommands  []stepCommand
		codeqlBuild []stepCommand
		want        []string
	}{
		{
			name:        "no hidden package and all gates name ./...",
			hidden:      nil,
			ciCommands:  fullCI(""),
			codeqlBuild: fullCodeQL(""),
		},
		{
			name:        "hidden package named in every gate",
			hidden:      []string{"./_layout"},
			ciCommands:  fullCI("./_layout"),
			codeqlBuild: fullCodeQL("./_layout"),
		},
		{
			name:   "hidden package missing from vet",
			hidden: []string{"./_layout"},
			ciCommands: []stepCommand{
				cmd(module, "go vet ./..."),
				cmd(module, "golangci-lint run ./..."+" ./_layout"),
				cmd(module, "go test ./... ./_layout"),
				cmd(module, "govulncheck ./... ./_layout"),
			},
			codeqlBuild: fullCodeQL("./_layout"),
			want:        []string{"vet commands in tools/diagrams are missing package patterns [./_layout]"},
		},
		{
			name:   "hidden package missing from lint",
			hidden: []string{"./_layout"},
			ciCommands: []stepCommand{
				cmd(module, "go vet ./... ./_layout"),
				cmd(module, "golangci-lint run ./..."),
				cmd(module, "go test ./... ./_layout"),
				cmd(module, "govulncheck ./... ./_layout"),
			},
			codeqlBuild: fullCodeQL("./_layout"),
			want:        []string{"lint commands in tools/diagrams are missing package patterns [./_layout]"},
		},
		{
			name:   "hidden package missing from test",
			hidden: []string{"./_layout"},
			ciCommands: []stepCommand{
				cmd(module, "go vet ./... ./_layout"),
				cmd(module, "golangci-lint run ./... ./_layout"),
				cmd(module, "go test ./..."),
				cmd(module, "govulncheck ./... ./_layout"),
			},
			codeqlBuild: fullCodeQL("./_layout"),
			want:        []string{"test commands in tools/diagrams are missing package patterns [./_layout]"},
		},
		{
			name:   "hidden package missing from vulnerability scan",
			hidden: []string{"./_layout"},
			ciCommands: []stepCommand{
				cmd(module, "go vet ./... ./_layout"),
				cmd(module, "golangci-lint run ./... ./_layout"),
				cmd(module, "go test ./... ./_layout"),
				cmd(module, "govulncheck ./..."),
			},
			codeqlBuild: fullCodeQL("./_layout"),
			want:        []string{"vulnerability scan commands in tools/diagrams are missing package patterns [./_layout]"},
		},
		{
			name:        "hidden package missing from CodeQL build",
			hidden:      []string{"./_layout"},
			ciCommands:  fullCI("./_layout"),
			codeqlBuild: fullCodeQL(""),
			want:        []string{"CodeQL build commands in tools/diagrams are missing package patterns [./_layout]"},
		},
		{
			name:   "lint with no patterns defaults to ./... only and misses hidden package",
			hidden: []string{"./_layout"},
			ciCommands: []stepCommand{
				cmd(module, "go vet ./... ./_layout"),
				cmd(module, "golangci-lint run --config=../../.golangci.yml"),
				cmd(module, "go test ./... ./_layout"),
				cmd(module, "govulncheck ./... ./_layout"),
			},
			codeqlBuild: fullCodeQL("./_layout"),
			want:        []string{"lint commands in tools/diagrams are missing package patterns [./_layout]"},
		},
		{
			name:   "no test command for the module",
			hidden: nil,
			ciCommands: []stepCommand{
				cmd(module, "go vet ./..."),
				cmd(module, "golangci-lint run --config=../../.golangci.yml"),
				cmd(module, "govulncheck ./..."),
			},
			codeqlBuild: fullCodeQL(""),
			want:        []string{"no test command runs in tools/diagrams"},
		},
		{
			name:   "gate command resolved to another module does not count",
			hidden: nil,
			ciCommands: []stepCommand{
				cmd("tools/other", "go vet ./..."),
				cmd(module, "golangci-lint run --config=../../.golangci.yml"),
				cmd(module, "go test ./..."),
				cmd(module, "govulncheck ./..."),
			},
			codeqlBuild: fullCodeQL(""),
			want:        []string{"no vet command runs in tools/diagrams"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			problems := nestedModuleGateProblems(module, tt.hidden, tt.ciCommands, tt.codeqlBuild)
			if len(tt.want) == 0 {
				require.Empty(t, problems)
				return
			}
			require.Len(t, problems, len(tt.want), "problems: %v", problems)
			for i, want := range tt.want {
				require.Contains(t, problems[i], want)
			}
		})
	}

	t.Run("gate behind an unknown cd does not count", func(t *testing.T) {
		job := map[string]any{
			"steps": []any{
				map[string]any{"run": "go -C tools/diagrams vet ./..."},
				map[string]any{
					"uses": "golangci/golangci-lint-action@v9",
					"with": map[string]any{"working-directory": "tools/diagrams"},
				},
				map[string]any{"run": "go -C tools/diagrams test ./..."},
				map[string]any{"run": `cd "$DIR" && govulncheck ./...`},
			},
		}
		ciCmds, wfProblems := workflowCommands(nil, job, "")
		require.Empty(t, wfProblems)
		problems := nestedModuleGateProblems(module, nil, ciCmds, fullCodeQL(""))
		require.Equal(t, []string{"no vulnerability scan command runs in tools/diagrams"}, problems)
	})
}

func TestHiddenModulePackages(t *testing.T) {
	writeFiles := func(t *testing.T, root string, files map[string]string) {
		t.Helper()
		for rel, content := range files {
			full := filepath.Join(root, filepath.FromSlash(rel))
			require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o750))
			require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
		}
	}

	const baseMod = "module example.com/nested\n\ngo 1.24\n"

	t.Run("discovers top-level and deep hidden packages and excludes nested modules testdata and ignored files", func(t *testing.T) {
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{
			"go.mod":                baseMod,
			"main.go":               "package main\n",
			"_layout/a.go":          "package layout\n",
			".fonts/b.go":           "package fonts\n",
			"x/_y/c.go":             "package y\n",
			"_submod/go.mod":        "module example.com/nested/submod\n\ngo 1.24\n",
			"_submod/s.go":          "package submod\n",
			"testdata/d.go":         "package testdata\n",
			"_ignored/e.go":         "//go:build ignore\n\npackage ignored\n",
			".hidden_ignored/f.go":  "//go:build ignore\n\npackage hiddenignored\n",
			"visible/v.go":          "package visible\n",
			"visible/testdata/t.go": "package testdata\n",
		})

		got, err := hiddenPackagesInDir(t.Context(), dir)
		require.NoError(t, err)
		require.Equal(t, []string{"./.fonts", "./_layout", "./x/_y"}, got)
	})

	t.Run("go.mod ignore directive fails with update message", func(t *testing.T) {
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{
			"go.mod":  baseMod + "\nignore ./_ignored\n",
			"main.go": "package main\n",
		})

		_, err := hiddenPackagesInDir(t.Context(), dir)
		require.Error(t, err)
		require.Contains(t, err.Error(), "update this walk")
	})

	t.Run("no network listing succeeds with GOPROXY=off", func(t *testing.T) {
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{
			"go.mod":       baseMod + "\nrequire example.com/absent v0.1.0\n",
			"main.go":      "package main\n\nimport _ \"example.com/absent\"\n",
			"_layout/a.go": "package layout\n",
		})

		t.Run("fixture with empty module cache", func(t *testing.T) {
			t.Setenv("GOPROXY", "off")
			t.Setenv("GOTOOLCHAIN", "local")
			t.Setenv("GOMODCACHE", t.TempDir())
			got, err := hiddenPackagesInDir(t.Context(), dir)
			require.NoError(t, err)
			require.Equal(t, []string{"./_layout"}, got)
		})

		t.Run("real diagrams module", func(t *testing.T) {
			moduleRoot, err := filepath.Abs(filepath.Join("..", "..", filepath.FromSlash(nestedModuleExample)))
			require.NoError(t, err)
			baseline, err := hiddenPackagesInDir(t.Context(), moduleRoot)
			require.NoError(t, err)

			t.Setenv("GOPROXY", "off")
			got, err := hiddenPackagesInDir(t.Context(), moduleRoot)
			require.NoError(t, err)
			require.Equal(t, baseline, got)
		})
	})
}

func TestPosixShellOptionsKnown(t *testing.T) {
	for _, options := range []string{
		"", "-e", "+e", "-euxv", "-o pipefail", "-eo pipefail", "+o errexit",
		"-o errexit -o nounset -o xtrace -o verbose", "-oo errexit nounset",
		"--noprofile --norc -eo pipefail",
	} {
		require.True(t, posixShellOptionsKnown(strings.Fields(options)), "%q", options)
	}
	for _, options := range []string{
		"-l", "--login", "-i", "--rcfile x", "-n", "-c", "-ec", "-o", "-eo", "-o noexec",
		"-x -l", "--norc --login", "--posix", "-", "--", "script.sh", "pipefail",
	} {
		require.False(t, posixShellOptionsKnown(strings.Fields(options)), "%q", options)
	}
	for _, arg := range []string{"-c", "-ec", "-euxvc"} {
		require.True(t, isPosixCommandStringOption(arg), "%q", arg)
	}
	for _, arg := range []string{"c", "+c", "-", "-e", "-lc", "-nc", "-oc", "--c", "-cx"} {
		require.False(t, isPosixCommandStringOption(arg), "%q", arg)
	}
}

func TestContainerEnvNames(t *testing.T) {
	for _, tt := range []struct {
		name      string
		container map[string]any
		want      []string
		known     bool
	}{
		{name: "no container", known: true},
		{name: "no options", container: map[string]any{"image": "golang"}, known: true},
		{name: "options of every form", container: map[string]any{"options": "--env A=1 -e B=2 --env=C=3 -eD=4"}, want: []string{"A", "B", "C", "D"}, known: true},
		{name: "a quoted name", container: map[string]any{"options": `--env "E=5" -e 'F=6'`}, want: []string{"E", "F"}, known: true},
		{name: "a name without a value", container: map[string]any{"options": "--env G"}, want: []string{"G"}, known: true},
		{name: "other options", container: map[string]any{"options": "--cpus 2 --entrypoint x --env H=1"}, want: []string{"H"}, known: true},
		{name: "a startup name in combined short options", container: map[string]any{"options": "-ie BASH_ENV=x"}, want: []string{"BASH_ENV", "BASH_ENV"}, known: true},
		{name: "-e with an equals sign", container: map[string]any{"options": "-e=A=1 -e B=2"}, want: []string{"A", "B"}, known: true},
		{name: "-e with an equals sign and a quoted value", container: map[string]any{"options": `-e="A=1" -e"=B=2"`}, want: []string{"A", "B"}, known: true},
		{name: "a cluster that ends in e", container: map[string]any{"options": "-ie A=1 -tie B=2"}, want: []string{"A", "B"}, known: true},
		{name: "a cluster that holds the assignment", container: map[string]any{"options": "-ieA=1 -tie=B=2"}, want: []string{"A", "B"}, known: true},
		{name: "a cluster without e", container: map[string]any{"options": "-it -e A=1"}, want: []string{"A"}, known: true},
		{name: "an e in the value of a short option", container: map[string]any{"options": "-we A=1 -v/home:/e -u=me -i=false -i=yes"}, known: true},
		{name: "a short option with a value before -e", container: map[string]any{"options": "-w /e -e A=1"}, want: []string{"A"}, known: true},
		{name: "a quoted word that is no option", container: map[string]any{"options": `--health-cmd "pg_isready -q" -e A=1`}, want: []string{"A"}, known: true},
		{name: "a quoted option", container: map[string]any{"options": `"-e" A=1`}},
		{name: "a quoted long option", container: map[string]any{"options": `--en"v" A=1`}},
		{name: "a cluster with a quote inside", container: map[string]any{"options": `-i"e" A=1`}},
		{name: "a name with a quote inside", container: map[string]any{"options": "--env BASH'_ENV'=x"}},
		{name: "a name with a reference", container: map[string]any{"options": "--env $N=x"}},
		{name: "an env file", container: map[string]any{"options": "--env-file x"}},
		{name: "an env file with a value", container: map[string]any{"options": "--env-file=x"}},
		{name: "an expression", container: map[string]any{"options": "${{ vars.O }}"}},
		{name: "not a string", container: map[string]any{"options": []any{"-e", "A=1"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			names, known := containerEnvNames(tt.container)
			require.Equal(t, tt.known, known)
			if known {
				require.Equal(t, tt.want, names)
			}
		})
	}
}

func FuzzContainerEnvNames(f *testing.F) {
	for _, seed := range []string{
		"", "--env A=1 -e B=2", "--env=BASH_ENV=x", "-eCDPATH=/", "-ie SHELLOPTS=x", "-e=A=1", "-tie A=1", "-we A=1", `-i"e" A=1`, `--env "A=1"`, "--env-file x", "${{ x }}", "--env", "-e",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, options string) {
		names, known := containerEnvNames(map[string]any{"options": options})
		if strings.Contains(options, "--env-file") || strings.Contains(options, "${{") {
			require.False(t, known, "options %q", options)
		}
		if !known {
			return
		}
		for _, name := range mentionedShellStartupNames(options) {
			require.Contains(t, names, name, "options %q", options)
		}
		for _, name := range names {
			require.False(t, strings.ContainsAny(name, "\"'$`\\"), "name %q of %q", name, options)
		}
	})
}

func TestWorkflowCommandsResolveDirectories(t *testing.T) {
	t.Run("step and default working directories", func(t *testing.T) {
		tests := []struct {
			name     string
			workflow map[string]any
			job      map[string]any
			makefile string
			want     []stepCommand
		}{
			{
				name: "root step without working-directory and dot working-directory",
				job: map[string]any{
					"steps": []any{
						map[string]any{"uses": "actions/checkout@v1"},
						map[string]any{"run": "go build ./... ./.github/scripts/testreport"},
						map[string]any{"working-directory": "./.", "run": "go vet ./..."},
						map[string]any{"run": "  "},
					},
				},
				want: []stepCommand{
					{dir: ".", words: []string{"go", "build", "./...", "./.github/scripts/testreport"}},
					{dir: ".", words: []string{"go", "vet", "./..."}},
				},
			},
			{
				name: "step working-directory",
				job: map[string]any{
					"steps": []any{
						map[string]any{"working-directory": "tools/diagrams", "run": "go build ./..."},
					},
				},
				want: []stepCommand{
					{dir: "tools/diagrams", words: []string{"go", "build", "./..."}},
				},
			},
			{
				name: "job defaults.run.working-directory applies when step omits one",
				job: map[string]any{
					"defaults": map[string]any{
						"run": map[string]any{"working-directory": "tools/diagrams"},
					},
					"steps": []any{
						map[string]any{"run": "go vet ./..."},
					},
				},
				want: []stepCommand{
					{dir: "tools/diagrams", words: []string{"go", "vet", "./..."}},
				},
			},
			{
				name: "workflow default overridden by job default overridden by step",
				workflow: map[string]any{
					"defaults": map[string]any{
						"run": map[string]any{"working-directory": "a"},
					},
				},
				job: map[string]any{
					"defaults": map[string]any{
						"run": map[string]any{"working-directory": "b"},
					},
					"steps": []any{
						map[string]any{"working-directory": "c", "run": "go vet ./..."},
						map[string]any{"run": "go test ./..."},
					},
				},
				want: []stepCommand{
					{dir: "c", words: []string{"go", "vet", "./..."}},
					{dir: "b", words: []string{"go", "test", "./..."}},
				},
			},
			{
				name: "workflow default with expression is unknown",
				workflow: map[string]any{
					"defaults": map[string]any{
						"run": map[string]any{"working-directory": "${{ matrix.dir }}"},
					},
				},
				job: map[string]any{
					"steps": []any{
						map[string]any{"run": "go vet ./..."},
					},
				},
				want: []stepCommand{
					{dir: "", words: []string{"go", "vet", "./..."}},
				},
			},
			{
				name: "cd relative path",
				job: map[string]any{
					"steps": []any{
						map[string]any{"run": "cd tools/diagrams && govulncheck ./..."},
					},
				},
				want: []stepCommand{
					{dir: "tools/diagrams", words: []string{"govulncheck", "./..."}},
				},
			},
			{
				name: "chained cd commands",
				job: map[string]any{
					"steps": []any{
						map[string]any{"run": "cd tools && cd diagrams; go vet ./..."},
					},
				},
				want: []stepCommand{
					{dir: "tools/diagrams", words: []string{"go", "vet", "./..."}},
				},
			},
			{
				name: "cd back to repository root",
				job: map[string]any{
					"steps": []any{
						map[string]any{"run": "cd tools/diagrams && cd ../.. && go vet ./..."},
					},
				},
				want: []stepCommand{
					{dir: ".", words: []string{"go", "vet", "./..."}},
				},
			},
			{
				name: "cd with || exit and || return keeps resolved directory",
				job: map[string]any{
					"steps": []any{
						map[string]any{"run": "cd tools/diagrams || exit 1; go vet ./..."},
						map[string]any{"run": "cd tools/diagrams || return 1; go test ./..."},
						map[string]any{"run": "cd tools/diagrams ||\n  exit 1\ngovulncheck ./..."},
					},
				},
				want: []stepCommand{
					{dir: "tools/diagrams", words: []string{"exit", "1"}},
					{dir: "tools/diagrams", words: []string{"go", "vet", "./..."}},
					{dir: "tools/diagrams", words: []string{"return", "1"}},
					{dir: "tools/diagrams", words: []string{"go", "test", "./..."}},
					{dir: "tools/diagrams", words: []string{"exit", "1"}},
					{dir: "tools/diagrams", words: []string{"govulncheck", "./..."}},
				},
			},
			{
				name: "bash and sh shells and templates resolve normally and override defaults.run.shell",
				workflow: map[string]any{
					"defaults": map[string]any{
						"run": map[string]any{"shell": "pwsh"},
					},
				},
				job: map[string]any{
					"defaults": map[string]any{
						"run": map[string]any{"shell": "python"},
					},
					"steps": []any{
						map[string]any{"shell": "bash", "run": "cd tools/diagrams && go vet ./..."},
						map[string]any{"shell": "sh", "run": "go -C tools/diagrams test ./..."},
						map[string]any{"shell": "bash -e {0}", "working-directory": "tools/diagrams", "run": "govulncheck ./..."},
						map[string]any{"shell": "bash --noprofile --norc -eo pipefail {0}", "run": "go build ./..."},
						map[string]any{"shell": "/bin/sh -e {0}", "run": "go vet ./..."},
						map[string]any{"shell": "bash -euxo pipefail {0}", "run": "go test ./..."},
						map[string]any{
							"uses": "golangci/golangci-lint-action@v9",
							"with": map[string]any{"working-directory": "tools/diagrams"},
						},
					},
				},
				want: []stepCommand{
					{dir: "tools/diagrams", words: []string{"go", "vet", "./..."}},
					{dir: "tools/diagrams", words: []string{"go", "test", "./..."}},
					{dir: "tools/diagrams", words: []string{"govulncheck", "./..."}},
					{dir: ".", words: []string{"go", "build", "./..."}},
					{dir: ".", words: []string{"go", "vet", "./..."}},
					{dir: ".", words: []string{"go", "test", "./..."}},
					{dir: "tools/diagrams", words: []string{"golangci-lint", "run"}},
				},
			},
			{
				name: "cd escaping repository is unknown",
				job: map[string]any{
					"steps": []any{
						map[string]any{"run": "cd ../x && go vet ./..."},
					},
				},
				want: []stepCommand{
					{dir: "", words: []string{"go", "vet", "./..."}},
				},
			},
			{
				name: "go -C forms in both accepted positions apply only to that command",
				job: map[string]any{
					"steps": []any{
						map[string]any{
							"run": strings.Join([]string{
								"go -C tools/diagrams vet ./...",
								"go --C tools/diagrams vet ./...",
								"go -C=tools/diagrams vet ./...",
								"go --C=tools/diagrams vet ./...",
								"go vet -C tools/diagrams ./...",
								"go vet --C=tools/diagrams ./...",
								"go vet ./...",
							}, "\n"),
						},
					},
				},
				want: []stepCommand{
					{dir: "tools/diagrams", words: []string{"go", "vet", "./..."}},
					{dir: "tools/diagrams", words: []string{"go", "vet", "./..."}},
					{dir: "tools/diagrams", words: []string{"go", "vet", "./..."}},
					{dir: "tools/diagrams", words: []string{"go", "vet", "./..."}},
					{dir: "tools/diagrams", words: []string{"go", "vet", "./..."}},
					{dir: "tools/diagrams", words: []string{"go", "vet", "./..."}},
					{dir: ".", words: []string{"go", "vet", "./..."}},
				},
			},
			{
				name: "golangci-lint-action resolves its working-directory input and ignores defaults.run",
				job: map[string]any{
					"defaults": map[string]any{
						"run": map[string]any{"working-directory": "ignored/by/uses"},
					},
					"steps": []any{
						map[string]any{
							"uses": "golangci/golangci-lint-action@v9",
							"with": map[string]any{
								"working-directory": "tools/diagrams",
								"args":              "--config=../../.golangci.yml ./... ./_x",
							},
						},
					},
				},
				want: []stepCommand{
					{
						dir:   "tools/diagrams",
						words: []string{"golangci-lint", "run", "--config=../../.golangci.yml", "./...", "./_x"},
					},
				},
			},
			{
				name: "make diagrams-check expands recipe commands with go -C",
				job: map[string]any{
					"steps": []any{
						map[string]any{"run": "make diagrams-check"},
					},
				},
				makefile: "diagrams-check:\n\tgo -C tools/diagrams test ./...\n\tgo -C tools/diagrams run . -check\n",
				want: []stepCommand{
					{dir: "tools/diagrams", words: []string{"go", "test", "./..."}},
					{dir: "tools/diagrams", words: []string{"go", "run", ".", "-check"}},
				},
			},
			{
				name: "make target expands prerequisites and recursive make with go -C",
				job: map[string]any{
					"steps": []any{
						map[string]any{"run": "make ci"},
					},
				},
				makefile: "ci: vet\n\t$(MAKE) diagrams-check\nvet:\n\tgo vet ./...\ndiagrams-check:\n\tgo -C tools/diagrams test ./...\n",
				want: []stepCommand{
					{dir: ".", words: []string{"go", "vet", "./..."}},
					{dir: "tools/diagrams", words: []string{"go", "test", "./..."}},
				},
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got, problems := workflowCommands(tt.workflow, tt.job, tt.makefile)
				require.Empty(t, problems)
				require.Equal(t, tt.want, got)
			})
		}
	})

	t.Run("a make call that reads makefile text from an option is a problem", func(t *testing.T) {
		tests := []struct {
			script string
			option string
		}{
			{script: "make --eval=MAKEFLAGS=-n vet", option: "--eval"},
			{script: "make -E MAKEFLAGS=-n vet", option: "-E"},
		}
		for _, tt := range tests {
			t.Run(tt.option, func(t *testing.T) {
				job := map[string]any{
					"steps": []any{
						map[string]any{"run": tt.script},
					},
				}
				got, problems := workflowCommands(nil, job, "")
				require.Equal(t, []string{
					fmt.Sprintf(`workflow command %q: option %q reads makefile text the guard does not read`, tt.script, tt.option),
				}, problems)
				require.Empty(t, got)
			})
		}
	})

	t.Run("unknown directory changes fail closed for the rest of the script", func(t *testing.T) {
		scripts := []struct {
			name   string
			script string
		}{
			{name: "cd variable", script: `cd "$DIR" && go vet ./...`},
			{name: "cd tilde", script: "cd ~/x && go vet ./..."},
			{name: "cd absolute", script: "cd /abs && go vet ./..."},
			{name: "cd previous", script: "cd - && go vet ./..."},
			{name: "cd bare", script: "cd && go vet ./..."},
			{name: "cd with flag", script: "cd -P tools/diagrams && go vet ./..."},
			{name: "cd backquote", script: "cd `pwd` && go vet ./..."},
			{name: "cd backgrounded", script: "cd tools/diagrams&\ngo vet ./..."},
			{name: "pushd", script: "pushd tools/diagrams && go vet ./..."},
			{name: "popd", script: "popd && go vet ./..."},
			{name: "subshell", script: "(cd tools/diagrams && go vet ./...)"},
			{name: "brace group", script: "{ cd tools/diagrams; go vet ./...; }"},
			{name: "relative cd after unknown stays unknown", script: `cd "$DIR" && cd tools/diagrams && go vet ./...`},
			{name: "if conditional cd", script: "if true; then cd tools/diagrams; fi; go vet ./..."},
			{name: "command wrapper cd", script: "command cd tools/diagrams && go vet ./..."},
			{name: "builtin wrapper cd", script: "builtin cd tools/diagrams && go vet ./..."},
			{name: "for loop cd", script: "for d in tools/diagrams; do cd $d; done; go vet ./..."},
			{name: "while loop cd", script: "while false; do cd tools/diagrams; done; go vet ./..."},
			{name: "until loop cd", script: "until true; do cd tools/diagrams; done; go vet ./..."},
			{name: "case cd", script: "case x in x) cd tools/diagrams;; esac; go vet ./..."},
			{name: "negated cd", script: "! cd tools/diagrams; go vet ./..."},
			{name: "eval cd", script: "eval cd tools/diagrams; go vet ./..."},
			{name: "source script", script: "source ./env.sh && go vet ./..."},
			{name: "dot script", script: ". ./env.sh && go vet ./..."},
			{name: "exec wrapper", script: "exec sh -c 'cd tools/diagrams'; go vet ./..."},
			{name: "function keyword", script: "function f { cd tools/diagrams; }; f; go vet ./..."},
			{name: "function definition", script: "f() { cd tools/diagrams; }; f; go vet ./..."},
			{name: "function definition spaced parens", script: "f () { cd tools/diagrams; }; f; go vet ./..."},
			{name: "function definition compact brace", script: "f(){ cd tools/diagrams; }; f; go vet ./..."},
			{name: "cd outside first position", script: "time cd tools/diagrams; go vet ./..."},
			{name: "pushd outside first position", script: "time pushd tools/diagrams; go vet ./..."},
			{name: "popd outside first position", script: "time popd; go vet ./..."},
			{name: "cd piped to true", script: "cd tools/diagrams | true; go vet ./..."},
			{name: "cd piped stderr to true", script: "cd tools/diagrams |& true; go vet ./..."},
			{name: "cd or-list to another cd", script: "cd tools/diagrams || cd x; go vet ./..."},
			{name: "cd or-list to piped exit", script: "cd tools/diagrams || exit 1 | cat; go vet ./..."},
			{name: "cd or-list to env assignment before exit", script: "cd tools/diagrams || FOO=1; exit 1; go vet ./..."},
			{name: "cd in a current-shell substitution", script: "X=${ cd tools/diagrams; }; go vet ./..."},
			{name: "cd in a double-quoted current-shell substitution", script: "X=\"${ cd tools/diagrams; }\"; go vet ./..."},
		}
		for _, tt := range scripts {
			t.Run(tt.name, func(t *testing.T) {
				job := map[string]any{
					"steps": []any{
						map[string]any{"run": tt.script},
					},
				}
				got, problems := workflowCommands(nil, job, "")
				require.Empty(t, problems)
				require.Empty(t, commandsInDir(got, "."))
				require.Empty(t, commandsInDir(got, "tools/diagrams"))
				for _, cmd := range got {
					require.Empty(t, cmd.dir, "expected unknown directory for %v", cmd.words)
				}
			})
		}

		t.Run("cd preceded by pipeline or or-list fails closed for following commands", func(t *testing.T) {
			cases := []struct {
				name   string
				script string
			}{
				{name: "pipe into cd", script: "true | cd tools/diagrams; go vet ./..."},
				{name: "pipe stderr into cd", script: "true |& cd tools/diagrams; go vet ./..."},
				{name: "multiline pipe into cd", script: "true |\n  cd tools/diagrams; go vet ./..."},
				{name: "or-list into cd", script: "false || cd tools/diagrams; go vet ./..."},
			}
			for _, tt := range cases {
				t.Run(tt.name, func(t *testing.T) {
					job := map[string]any{
						"steps": []any{
							map[string]any{"run": tt.script},
						},
					}
					got, problems := workflowCommands(nil, job, "")
					require.Empty(t, problems)
					_, matchedRoot := extractCommandPatterns(commandsInDir(got, "."), isGoVetCommand, false)
					require.Zero(t, matchedRoot, "go vet after non-plain cd must not count for root")
					_, matchedNested := extractCommandPatterns(commandsInDir(got, "tools/diagrams"), isGoVetCommand, false)
					require.Zero(t, matchedNested, "go vet after non-plain cd must not count for nested module")
					var sawVet bool
					for _, cmd := range got {
						if isGoVetCommand(cmd.words) {
							sawVet = true
							require.Empty(t, cmd.dir)
						}
					}
					require.True(t, sawVet)
				})
			}
		})

		t.Run("every construct that can hold a cd resolves the last go command as bash runs it or unknown", func(t *testing.T) {
			// want is the resolved directory of the script's last go command ("" is
			// unknown); bash is the directory bash -e actually runs it in, checked
			// below where bash is available. minBash is the bash major version the
			// script needs.
			cases := []struct {
				name    string
				script  string
				want    string
				bash    string
				minBash int
			}{
				{name: "plain cd line", script: "cd tools/diagrams\ngo vet ./...", want: "tools/diagrams", bash: "tools/diagrams"},
				{name: "cd and-list with stderr redirect", script: "cd tools/diagrams && go vet ./... 2>&1", want: "tools/diagrams", bash: "tools/diagrams"},
				{name: "cd and-list closing stderr fd", script: "cd tools/diagrams && go vet ./... 2>&-", want: "tools/diagrams", bash: "tools/diagrams"},
				{name: "cd and-list with input fd dup", script: "cd tools/diagrams && go vet ./... <&0", want: "tools/diagrams", bash: "tools/diagrams"},
				{name: "cd and-list redirecting both streams", script: "cd tools/diagrams && go vet ./... &>/dev/null", want: "tools/diagrams", bash: "tools/diagrams"},
				{name: "cd and-list appending both streams", script: "cd tools/diagrams && go vet ./... &>>/dev/null", want: "tools/diagrams", bash: "tools/diagrams", minBash: 4},
				{name: "cd and-list with leading assignment", script: "cd tools/diagrams && FOO=1 go vet ./...", want: "tools/diagrams", bash: "tools/diagrams"},
				{name: "plain assignment between cd lines", script: "cd tools\nX=1\ncd diagrams\ngo vet ./...", want: "tools/diagrams", bash: "tools/diagrams"},
				{name: "cd chain", script: "cd tools && cd diagrams && go vet ./...", want: "tools/diagrams", bash: "tools/diagrams"},
				{name: "cd or exit", script: "cd tools/diagrams || exit 1\ngo vet ./...", want: "tools/diagrams", bash: "tools/diagrams"},
				{name: "here-string before cd", script: "read -r -a x <<< \"$Y\"; cd tools/diagrams; go vet ./...", want: "tools/diagrams", bash: "tools/diagrams"},
				{name: "background job before cd", script: "sleep 0 &\ncd tools/diagrams\ngo vet ./...", want: "tools/diagrams", bash: "tools/diagrams"},
				{name: "cd after a background job on the same line", script: "sleep 0 & cd tools/diagrams; go vet ./...", want: "tools/diagrams", bash: "tools/diagrams"},
				{name: "background go after plain cd", script: "cd tools/diagrams; go vet ./... &\nwait", want: "", bash: "tools/diagrams"},
				{name: "background go after a descriptor duplication", script: "cd tools/diagrams; go vet ./... 2>&1 &\nwait", want: "", bash: "tools/diagrams"},
				{name: "cd in a fall-through case arm", script: "case x in y) true;& x) cd tools/diagrams;; esac; go vet ./...", want: "", bash: "tools/diagrams", minBash: 4},
				{name: "command substitution", script: "x=$(cd tools/diagrams && pwd); go vet ./...", want: ".", bash: "."},
				{name: "quoted command substitution", script: "echo \"$(cd tools/diagrams && pwd)\"; go vet ./...", want: ".", bash: "."},
				{name: "backquote substitution", script: "echo `cd tools/diagrams`; go vet ./...", want: ".", bash: "."},
				{name: "process substitution", script: "cat <(cd tools/diagrams && pwd); go vet ./...", want: ".", bash: "."},
				{name: "child shell", script: "bash -c 'cd tools/diagrams'; go vet ./...", want: ".", bash: "."},
				{name: "and-or list ending in background", script: "cd tools/diagrams && go vet ./... &\nwait\ngo vet ./...", want: "", bash: "."},
				{name: "and-or list ending in background on a continued line", script: "cd tools/diagrams &&\n  go vet ./... &\nwait\ngo vet ./...", want: "", bash: "."},
				{name: "background in the middle of a line", script: "cd tools/diagrams && go vet ./... & go test ./...\nwait\ngo vet ./...", want: "", bash: "."},
				{name: "background operator glued to next word", script: "cd tools/diagrams && go vet ./... &wait\nwait\ngo vet ./...", want: "", bash: "."},
				{name: "background operator glued on both sides", script: "cd tools/diagrams && go vet ./...&true\nwait\ngo vet ./...", want: "", bash: "."},
				{name: "backgrounded assignment-only member", script: "cd tools/diagrams && FOO=1&\nwait\ngo vet ./...", want: "", bash: "."},
				{name: "backgrounded multiple assignments", script: "cd tools/diagrams && FOO=1 BAR=2&\nwait\ngo vet ./...", want: "", bash: "."},
				{name: "backgrounded assignment glued to next word", script: "cd tools/diagrams && FOO=1&true\nwait\ngo vet ./...", want: "", bash: "."},
				{name: "backgrounded leading assignment before command", script: "cd tools/diagrams && FOO=1& go vet ./...\nwait\ngo vet ./...", want: "", bash: "."},
				{name: "fd redirect followed by background operator", script: "cd tools/diagrams && go vet ./... 2>&1&\nwait\ngo vet ./...", want: "", bash: "."},
				{name: "cd or exit in background", script: "cd tools/diagrams || exit 1 &\ngo vet ./...", want: "", bash: "."},
				{name: "cd chain in background", script: "cd tools && cd diagrams &\nwait\ngo vet ./...", want: "", bash: "."},
				{name: "background brace group", script: "{ cd tools/diagrams; } &\nwait\ngo vet ./...", want: "", bash: "."},
				{name: "both-stream redirect fails closed", script: "cd tools/diagrams && go vet ./... >& /dev/null", want: "", bash: "tools/diagrams"},
				{name: "both-stream redirect with file fails closed", script: "cd tools/diagrams && go vet ./... >&/dev/null", want: "", bash: "tools/diagrams"},
				{name: "heredoc body", script: "cat <<EOF\ncd tools/diagrams\nEOF\ngo vet ./...", want: "", bash: "."},
				{name: "tab-stripped heredoc body", script: "cat <<-EOF\n\tcd tools/diagrams\n\tEOF\ngo vet ./...", want: "", bash: "."},
				{name: "quoted heredoc body", script: "cat <<'EOF'\ncd tools/diagrams\nEOF\ngo vet ./...", want: "", bash: "."},
				{name: "unspaced heredoc body", script: "cat<<EOF\ncd tools/diagrams\nEOF\ngo vet ./...", want: "", bash: "."},
				{name: "heredoc attached to assignment-only command", script: "FOO=x<<EOF\ncd tools/diagrams\nEOF\ngo vet ./...", want: "", bash: "."},
				{name: "heredoc attached to leading assignment", script: "FOO=x<<EOF cat\ncd tools/diagrams\nEOF\ngo vet ./...", want: "", bash: "."},
				{name: "heredoc after a resolved cd", script: "cd tools && cat <<EOF\ncd diagrams\nEOF\ngo vet ./...", want: "", bash: "tools"},
				{name: "heredoc run by a child shell", script: "bash <<EOF\ncd tools/diagrams\nEOF\ngo vet ./...", want: "", bash: "."},
				{name: "heredoc sourced into this shell", script: "source /dev/stdin <<EOF\ncd tools/diagrams\nEOF\ngo vet ./...", want: "", bash: "tools/diagrams"},
				{name: "failed test guards cd", script: "test -d nope && cd tools/diagrams; go vet ./...", want: "", bash: "."},
				{name: "assignment with command substitution guards cd", script: "cd tools\nX=$(false) && cd diagrams\ngo vet ./...", want: "", bash: "tools"},
				{name: "passed test guards cd", script: "test -d tools && cd tools/diagrams; go vet ./...", want: "", bash: "tools/diagrams"},
				{name: "true guards cd", script: "true && cd tools/diagrams; go vet ./...", want: "", bash: "tools/diagrams"},
				{name: "or-list into cd", script: "false || cd tools/diagrams; go vet ./...", want: "", bash: "tools/diagrams"},
				{name: "subshell", script: "(cd tools/diagrams && go vet ./...); go vet ./...", want: "", bash: "."},
				{name: "spaced subshell", script: "( cd tools/diagrams ); go vet ./...", want: "", bash: "."},
				{name: "brace group", script: "{ cd tools/diagrams; }; go vet ./...", want: "", bash: "tools/diagrams"},
				{name: "function", script: "f() { cd tools/diagrams; }; f; go vet ./...", want: "", bash: "tools/diagrams"},
				{name: "function keyword", script: "function f { cd tools/diagrams; }; f; go vet ./...", want: "", bash: "tools/diagrams"},
				{name: "function with subshell body", script: "f() ( cd tools/diagrams ); f; go vet ./...", want: "", bash: "."},
				{name: "function shadowing cd", script: "cd() { :; }; cd tools/diagrams; go vet ./...", want: "", bash: "."},
				{name: "case arm", script: "case x in x) cd tools/diagrams;; esac; go vet ./...", want: "", bash: "tools/diagrams"},
				{name: "if branch taken", script: "if true; then cd tools/diagrams; fi; go vet ./...", want: "", bash: "tools/diagrams"},
				{name: "if branch skipped", script: "if false; then cd tools/diagrams; fi; go vet ./...", want: "", bash: "."},
				{name: "multiline if", script: "if true; then\n  cd tools/diagrams\nfi\ngo vet ./...", want: "", bash: "tools/diagrams"},
				{name: "for loop", script: "for d in tools/diagrams; do cd $d; done; go vet ./...", want: "", bash: "tools/diagrams"},
				{name: "while loop", script: "while false; do cd tools/diagrams; done; go vet ./...", want: "", bash: "."},
				{name: "until loop", script: "until true; do cd tools/diagrams; done; go vet ./...", want: "", bash: "."},
				{name: "select loop", script: "select x in a; do cd tools/diagrams; break; done <<< 1\ngo vet ./...", want: "", bash: "tools/diagrams"},
				{name: "cd piped", script: "cd tools/diagrams | true; go vet ./...", want: "", bash: "."},
				{name: "pipe into cd", script: "true | cd tools/diagrams; go vet ./...", want: "", bash: "."},
				{name: "multiline pipe into cd", script: "true |\n  cd tools/diagrams\ngo vet ./...", want: "", bash: "."},
				{name: "cd piped with stderr", script: "cd tools/diagrams |& true; go vet ./...", want: "", bash: ".", minBash: 4},
				{name: "lastpipe runs the last member here", script: "shopt -s lastpipe\ntrue | cd tools/diagrams\ngo vet ./...", want: "", bash: "tools/diagrams", minBash: 5},
				{name: "coproc", script: "coproc cd tools/diagrams\ngo vet ./...", want: "", bash: ".", minBash: 4},
				{name: "time", script: "time cd tools/diagrams; go vet ./...", want: "", bash: "tools/diagrams"},
				{name: "negation", script: "! cd tools/diagrams; go vet ./...", want: "", bash: "tools/diagrams"},
				{name: "command wrapper", script: "command cd tools/diagrams; go vet ./...", want: "", bash: "tools/diagrams"},
				{name: "builtin wrapper", script: "builtin cd tools/diagrams; go vet ./...", want: "", bash: "tools/diagrams"},
				{name: "eval", script: "eval cd tools/diagrams; go vet ./...", want: "", bash: "tools/diagrams"},
				{name: "quoted eval", script: "eval \"cd tools/diagrams\"; go vet ./...", want: "", bash: "tools/diagrams"},
				{name: "source", script: "source ./env.sh; go vet ./...", want: "", bash: "tools/diagrams"},
				{name: "dot", script: ". ./env.sh; go vet ./...", want: "", bash: "tools/diagrams"},
				{name: "alias", script: "shopt -s expand_aliases\nalias c='cd tools/diagrams'\nc\ngo vet ./...", want: "", bash: "tools/diagrams"},
				{name: "debug trap", script: "trap 'cd tools/diagrams' DEBUG\ngo vet ./...", want: "", bash: "tools/diagrams"},
				// bash appends the index and the line to a callback; -t keeps the
				// line's newline from ending the callback's trailing comment.
				{name: "mapfile callback", script: "mapfile -t -c 1 -C 'cd tools/diagrams #' lines <<< x\ngo vet ./...", want: "", bash: "tools/diagrams", minBash: 4},
				{name: "readarray clustered callback", script: "readarray -tC 'cd tools/diagrams #' -c 1 lines <<< x\ngo vet ./...", want: "", bash: "tools/diagrams", minBash: 4},
				{name: "multi-line command substitution in an assignment", script: "X=$(\ncd tools/diagrams\n)\ngo vet ./...", want: "", bash: "."},
				{name: "multi-line command substitution as an argument", script: "echo $(\ncd tools/diagrams\n)\ngo vet ./...", want: "", bash: "."},
				{name: "multi-line backquote substitution in an assignment", script: "X=`\ncd tools/diagrams\n`\ngo vet ./...", want: "", bash: "."},
				{name: "multi-line backquote substitution as an argument", script: "echo `\ncd tools/diagrams\n`\ngo vet ./...", want: "", bash: "."},
				{name: "multi-line process substitution", script: "cat <(\ncd tools/diagrams\n)\ngo vet ./...", want: "", bash: "."},
				{name: "substitution continued after a list operator", script: "X=$(true;\ncd tools/diagrams\n)\ngo vet ./...", want: "", bash: "."},
				{name: "comment hides a closing parenthesis", script: "X=$(echo a # )\ncd tools/diagrams\n)\ngo vet ./...", want: "", bash: "."},
				{name: "case pattern inside a substitution", script: "X=$(case y in y) true;; esac\ncd tools/diagrams\n)\ngo vet ./...", want: "", bash: ".", minBash: 4},
				{name: "case pattern inside a one-line substitution", script: "X=$(case y in y) cd tools/diagrams;; esac); go vet ./...", want: "", bash: ".", minBash: 4},
				{name: "parameter expansion with a parenthesis inside a substitution", script: "x=a\nX=$(echo ${x%)}\ncd tools/diagrams\n)\ngo vet ./...", want: "", bash: ".", minBash: 4},
				{name: "substitution inside a parameter expansion", script: "X=${x:-$(\ncd tools/diagrams\n)}\ngo vet ./...", want: "", bash: "."},
				{name: "multi-line parameter expansion without a substitution", script: "X=${x:-\ncd tools/diagrams\n}\ngo vet ./...", want: "", bash: "."},
				{name: "one-line parameter expansion before cd", script: "X=${x:-y}\ncd tools/diagrams\ngo vet ./...", want: "tools/diagrams", bash: "tools/diagrams"},
				{name: "arithmetic expansion before cd", script: "X=$((1+2))\ncd tools/diagrams\ngo vet ./...", want: "tools/diagrams", bash: "tools/diagrams"},
				{name: "one-line array before cd", script: "A=(a b)\ncd tools/diagrams\ngo vet ./...", want: "tools/diagrams", bash: "tools/diagrams"},
				{name: "assignment with a substitution before cd", script: "X=$(pwd) cd tools/diagrams; go vet ./...", want: "tools/diagrams", bash: "tools/diagrams"},
				{name: "multi-line array before cd fails closed", script: "A=(\na\n)\ncd tools/diagrams\ngo vet ./...", want: "", bash: "tools/diagrams"},
				{name: "cd between commands of a one-line substitution", script: "X=$(true; cd tools/diagrams; true); go vet ./...", want: "", bash: "."},
				{name: "cd between commands of a one-line backquote substitution", script: "X=`true; cd tools/diagrams; true`; go vet ./...", want: "", bash: "."},
				{name: "spaced cd in a one-line substitution", script: "X=$( cd tools/diagrams && true ); go vet ./...", want: "", bash: "."},
				{name: "cd in a substitution inside a parameter expansion", script: "X=${x:-$(true; cd tools/diagrams; true)}; go vet ./...", want: "", bash: "."},
				{name: "cd in a one-line process substitution", script: "cat <(true; cd tools/diagrams; true) >/dev/null; go vet ./...", want: "", bash: "."},
				{name: "list text inside a parameter expansion", script: "X=${x:-; cd tools/diagrams; }; go vet ./...", want: "", bash: "."},
				{name: "pushd in a one-line substitution", script: "X=$(true; pushd tools/diagrams >/dev/null; true); go vet ./...", want: "", bash: "."},
				{name: "go after a glued cd in a substitution", script: "X=$(cd tools/diagrams; go vet ./... ); true", want: "", bash: "tools/diagrams"},
				{name: "go after a cd in a substitution", script: "X=$(true; cd tools/diagrams; go vet ./... )", want: "", bash: "tools/diagrams"},
				{name: "go after a glued cd in backquotes", script: "X=`cd tools/diagrams; go vet ./...`", want: "", bash: "tools/diagrams"},
				{name: "assigned cd inside a one-line substitution", script: "X=$(FOO=1 cd tools/diagrams && pwd); go vet ./...", want: "", bash: "."},
				{name: "arithmetic expansion closes before a cd (guard)", script: "X=$(( 1 )); cd tools/diagrams; go vet ./...", want: "tools/diagrams", bash: "tools/diagrams"},
				{name: "spaced array words are not a cd (guard)", script: "dirs=( cd tools/diagrams ); go vet ./...", want: "", bash: "."},
				{name: "quotes nested in a double-quoted substitution", script: "X=\"$(echo \"; cd tools/diagrams; \")\"; go vet ./...", want: ".", bash: "."},
				{name: "quotes nested in a double-quoted substitution across lines", script: "X=\"$(\necho \"\ncd tools/diagrams\n\")\"\ngo vet ./...", want: ".", bash: "."},
				{name: "quotes inside a backquote substitution in double quotes", script: "X=\"`echo \"; cd tools/diagrams; \"`\"; go vet ./...", want: ".", bash: "."},
				{name: "escaped quotes inside a backquote substitution in double quotes", script: "X=\"`echo \\\"; cd tools/diagrams; \\\"`\"; go vet ./...", want: ".", bash: "."},
				{name: "quotes nested in a double-quoted parameter expansion", script: "X=\"${x:-\"; cd tools/diagrams; \"}\"; go vet ./...", want: ".", bash: "."},
				{name: "substitution in a double-quoted parameter expansion", script: "X=\"${x:-$(echo \"; cd tools/diagrams; \")}\"; go vet ./...", want: ".", bash: "."},
				{name: "quoted parenthesis in a double-quoted substitution", script: "X=\"$(echo \")\")\"; go vet ./...", want: ".", bash: "."},
				{name: "braces counted in a double-quoted parameter expansion", script: "X=\"${x:-{a}}\"; cd tools/diagrams; go vet ./...", want: "tools/diagrams", bash: "tools/diagrams"},
				{name: "plain brace in a double-quoted parameter expansion does not hide cd", script: "X=\"${x:-{a}\"; cd tools/diagrams; echo \"}\"; go vet ./...", want: "tools/diagrams", bash: "tools/diagrams"},
				{name: "nested parameter expansion in double quotes", script: "X=\"${x:-${y:-\"; cd tools/diagrams; \"}}\"; go vet ./...", want: ".", bash: "."},
				{name: "double-quoted brace in a double-quoted parameter expansion", script: "X=\"${x:-\"}\"}\"; cd tools/diagrams; go vet ./...", want: "tools/diagrams", bash: "tools/diagrams"},
				{name: "single-quoted brace in a double-quoted parameter expansion", script: "X=\"${x:-'a}b'}\"; cd tools/diagrams; go vet ./...", want: "tools/diagrams", bash: "tools/diagrams"},
				{name: "comment in a double-quoted substitution", script: "X=\"$(echo x # \")\n)\"; go vet ./...", want: "", bash: ".", minBash: 4},
				{name: "case in a double-quoted substitution", script: "X=\"$(case a in a) echo \"; cd tools/diagrams; \";; esac)\"; go vet ./...", want: "", bash: ".", minBash: 4},
				{name: "ANSI-C string with an escaped quote", script: "X=$'a\\'b'; go vet ./...", want: ".", bash: "."},
				{name: "ANSI-C string ending in an escaped backslash", script: "X=$'a\\\\'; cd tools/diagrams; go vet ./...", want: "tools/diagrams", bash: "tools/diagrams"},
				{name: "double-quoted substitution with a glued cd (guard)", script: "X=\"$(cd tools/diagrams && pwd)\"; go vet ./...", want: ".", bash: "."},
				{name: "twice nested quotes (guard)", script: "X=\"$(echo \"$(echo \"; cd tools/diagrams; \")\")\"; go vet ./...", want: ".", bash: "."},
			}

			bash, bashMajor := bashForResolverCheck(t)
			for _, tt := range cases {
				t.Run(tt.name, func(t *testing.T) {
					require.True(t, tt.want == "" || tt.want == tt.bash,
						"a resolved directory must be the one bash uses")
					job := map[string]any{
						"steps": []any{
							map[string]any{"run": tt.script},
						},
					}
					got, problems := workflowCommands(nil, job, "")
					require.Empty(t, problems)
					require.Equal(t, tt.want, lastGoCommandDir(t, got))

					if bash == "" || bashMajor < max(tt.minBash, 3) {
						return
					}
					require.Equal(t, tt.bash, bashLastGoDir(t, bash, tt.script))
				})
			}
		})

		t.Run("non-bash or non-sh shell resolves every command to unknown", func(t *testing.T) {
			cases := []struct {
				name     string
				workflow map[string]any
				job      map[string]any
			}{
				{
					name: "step shell pwsh",
					job: map[string]any{
						"steps": []any{
							map[string]any{
								"shell": "pwsh",
								"run":   "Set-Location tools/diagrams; go vet ./...",
							},
						},
					},
				},
				{
					name: "step shell powershell with working-directory and go -C",
					job: map[string]any{
						"steps": []any{
							map[string]any{
								"shell":             "powershell",
								"working-directory": "tools/diagrams",
								"run":               "sl tools/diagrams; go -C tools/diagrams vet ./...",
							},
						},
					},
				},
				{
					name: "step shell cmd",
					job: map[string]any{
						"steps": []any{
							map[string]any{
								"shell": "cmd",
								"run":   "chdir tools/diagrams && go vet ./...",
							},
						},
					},
				},
				{
					name: "step shell python",
					job: map[string]any{
						"steps": []any{
							map[string]any{
								"shell": "python",
								"run":   "import os; os.chdir('tools/diagrams')",
							},
						},
					},
				},
				{
					name: "step shell expression",
					job: map[string]any{
						"steps": []any{
							map[string]any{
								"shell": "${{ matrix.shell }}",
								"run":   "go vet ./...",
							},
						},
					},
				},
				{
					name: "step shell bash -c template",
					job: map[string]any{
						"steps": []any{
							map[string]any{
								"shell": "bash -c 'python {0}'",
								"run":   "go vet ./...",
							},
						},
					},
				},
				{
					name: "step shell non-string",
					job: map[string]any{
						"steps": []any{
							map[string]any{
								"shell": 123,
								"run":   "go vet ./...",
							},
						},
					},
				},
				{
					name: "workflow defaults.run.shell pwsh",
					workflow: map[string]any{
						"defaults": map[string]any{
							"run": map[string]any{"shell": "pwsh"},
						},
					},
					job: map[string]any{
						"steps": []any{
							map[string]any{"run": "Set-Location tools/diagrams; go vet ./..."},
						},
					},
				},
				{
					name: "job defaults.run.shell python overrides workflow bash",
					workflow: map[string]any{
						"defaults": map[string]any{
							"run": map[string]any{"shell": "bash"},
						},
					},
					job: map[string]any{
						"defaults": map[string]any{
							"run": map[string]any{"shell": "python"},
						},
						"steps": []any{
							map[string]any{"run": "go vet ./..."},
						},
					},
				},
			}
			for _, shell := range []string{
				"bash -l {0}",
				"bash --login {0}",
				"bash -i {0}",
				"bash --rcfile x {0}",
				"bash -n {0}",
				"bash -o noexec {0}",
				"bash -o pipefail",
				"bash {0} -x",
			} {
				cases = append(cases, struct {
					name     string
					workflow map[string]any
					job      map[string]any
				}{
					name: "step shell " + shell,
					job:  map[string]any{"steps": []any{map[string]any{"shell": shell, "run": "go vet ./..."}}},
				})
			}
			for _, tt := range cases {
				t.Run(tt.name, func(t *testing.T) {
					got, problems := workflowCommands(tt.workflow, tt.job, "")
					require.Empty(t, problems)
					require.NotEmpty(t, got)
					require.Empty(t, commandsInDir(got, "."))
					require.Empty(t, commandsInDir(got, "tools/diagrams"))
					for _, cmd := range got {
						require.Empty(t, cmd.dir, "expected unknown directory for %v", cmd.words)
					}
				})
			}
		})

		t.Run("a step whose environment may set a shell startup name is unknown", func(t *testing.T) {
			benv := map[string]any{"BASH_ENV": "./benv"}
			vet := map[string]any{"run": "go vet ./..."}
			writeEnv := func(line string) map[string]any {
				return map[string]any{"run": line}
			}
			vetUnknown := stepCommand{words: []string{"go", "vet", "./..."}}
			vetRoot := stepCommand{dir: ".", words: []string{"go", "vet", "./..."}}
			ctr := func(options any) map[string]any {
				return map[string]any{
					"container": map[string]any{"image": "golang", "options": options},
					"steps":     []any{vet},
				}
			}
			tests := []struct {
				name     string
				workflow map[string]any
				job      map[string]any
				want     []stepCommand
			}{
				{
					name:     "workflow env",
					workflow: map[string]any{"env": benv},
					job:      map[string]any{"steps": []any{vet}},
					want:     []stepCommand{vetUnknown},
				},
				{
					name: "job env",
					job:  map[string]any{"env": benv, "steps": []any{vet}},
					want: []stepCommand{vetUnknown},
				},
				{
					name: "job container env",
					job:  map[string]any{"container": map[string]any{"image": "golang", "env": benv}, "steps": []any{vet}},
					want: []stepCommand{vetUnknown},
				},
				{
					name: "step env applies to that step only",
					job: map[string]any{"steps": []any{
						map[string]any{"env": benv, "run": "go vet ./..."},
						vet,
					}},
					want: []stepCommand{vetUnknown, vetRoot},
				},
				{
					name: "an env expression",
					job: map[string]any{"steps": []any{
						map[string]any{"env": "${{ fromJSON(vars.E) }}", "run": "go vet ./..."},
					}},
					want: []stepCommand{vetUnknown},
				},
				{
					name: "an earlier step writes GITHUB_ENV",
					job: map[string]any{"steps": []any{
						writeEnv(`echo "BASH_ENV=./benv" >> "$GITHUB_ENV"`),
						vet,
					}},
					want: []stepCommand{
						{dir: ".", words: []string{"echo", "BASH_ENV=./benv", ">>", "$GITHUB_ENV"}},
						vetUnknown,
					},
				},
				{
					name: "an earlier step writes a multiline value to GITHUB_ENV",
					job: map[string]any{"steps": []any{
						writeEnv(`printf 'BASH_ENV<<EOF\n./benv\nEOF\n' >> "${GITHUB_ENV}"`),
						vet,
					}},
					want: []stepCommand{
						// The quoted "<<" reads as a here-document in its own step.
						{words: []string{"printf", `BASH_ENV<<EOF\n./benv\nEOF\n`, ">>", "${GITHUB_ENV}"}},
						vetUnknown,
					},
				},
				{
					name: "an earlier step writes another name to GITHUB_ENV",
					job: map[string]any{"steps": []any{
						writeEnv(`echo "GOCACHE=$RUNNER_TEMP/go-build-race" >> "$GITHUB_ENV"`),
						vet,
					}},
					want: []stepCommand{
						{dir: ".", words: []string{"echo", "GOCACHE=$RUNNER_TEMP/go-build-race", ">>", "$GITHUB_ENV"}},
						vetRoot,
					},
				},
				{
					name: "step SHELLOPTS",
					job:  map[string]any{"steps": []any{map[string]any{"env": map[string]any{"SHELLOPTS": "noexec"}, "run": "go vet ./..."}}},
					want: []stepCommand{vetUnknown},
				},
				{
					name: "step BASHOPTS",
					job:  map[string]any{"steps": []any{map[string]any{"env": map[string]any{"BASHOPTS": "x"}, "run": "go vet ./..."}}},
					want: []stepCommand{vetUnknown},
				},
				{
					name: "step exported function",
					job:  map[string]any{"steps": []any{map[string]any{"env": map[string]any{"BASH_FUNC_go%%": "() { cd /; }"}, "run": "go vet ./..."}}},
					want: []stepCommand{vetUnknown},
				},
				{
					name: "step CDPATH moves a relative cd",
					job:  map[string]any{"steps": []any{map[string]any{"env": map[string]any{"CDPATH": "/tmp"}, "run": "cd tools/diagrams && go vet ./..."}}},
					want: []stepCommand{{words: []string{"go", "vet", "./..."}}},
				},
				{name: "container option --env", job: ctr("--env BASH_ENV=/benv"), want: []stepCommand{vetUnknown}},
				{name: "container option -e", job: ctr("-e BASH_ENV=/benv"), want: []stepCommand{vetUnknown}},
				{name: "container option --env=", job: ctr("--env=SHELLOPTS=noexec"), want: []stepCommand{vetUnknown}},
				{name: "container option -e glued", job: ctr("-eBASH_ENV=/benv"), want: []stepCommand{vetUnknown}},
				{name: "container option with a quoted value", job: ctr("--env \"BASH_ENV=/benv\""), want: []stepCommand{vetUnknown}},
				{name: "container option with a partly quoted name", job: ctr("--env BASH'_ENV'=/benv"), want: []stepCommand{vetUnknown}},
				{name: "container short options combined", job: ctr("-ie BASH_ENV=/benv"), want: []stepCommand{vetUnknown}},
				{name: "container env file", job: ctr("--env-file ci.env"), want: []stepCommand{vetUnknown}},
				{name: "container env file glued", job: ctr("--env-file=ci.env"), want: []stepCommand{vetUnknown}},
				{name: "container options expression", job: ctr("${{ vars.OPTS }}"), want: []stepCommand{vetUnknown}},
				{name: "container options not a string", job: ctr([]any{"-e", "A=1"}), want: []stepCommand{vetUnknown}},
				{
					name: "an earlier step prints BASH_ENV to GITHUB_ENV",
					job: map[string]any{"steps": []any{
						writeEnv(`printf '%s=%s\n' BASH_ENV ./benv >> "$GITHUB_ENV"`),
						vet,
					}},
					want: []stepCommand{
						{dir: ".", words: []string{"printf", `%s=%s\n`, "BASH_ENV", "./benv", ">>", "$GITHUB_ENV"}},
						vetUnknown,
					},
				},
				{
					name: "an earlier step writes a function to GITHUB_ENV",
					job: map[string]any{"steps": []any{
						writeEnv(`echo 'BASH_FUNC_go%%=() { cd /; }' >> "$GITHUB_ENV"`),
						vet,
					}},
					want: []stepCommand{
						{dir: ".", words: []string{"echo", "BASH_FUNC_go%%=() { cd /; }", ">>", "$GITHUB_ENV"}},
						vetUnknown,
					},
				},
				{name: "guard: other container options keep the root", job: ctr("--cpus 2 --env GOFLAGS=-mod=mod"), want: []stepCommand{vetRoot}},
				{name: "guard: no container options keep the root", job: ctr(nil), want: []stepCommand{vetRoot}},
				{
					name: "guard: a startup name without GITHUB_ENV is no write",
					job: map[string]any{"steps": []any{
						writeEnv("echo SHELLOPTS"),
						vet,
					}},
					want: []stepCommand{{dir: ".", words: []string{"echo", "SHELLOPTS"}}, vetRoot},
				},
				{
					name:     "an env with other names",
					workflow: map[string]any{"env": map[string]any{"GOFLAGS": "-mod=readonly"}},
					job:      map[string]any{"env": map[string]any{"CGO_ENABLED": "1"}, "steps": []any{vet}},
					want:     []stepCommand{vetRoot},
				},
			}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					got, problems := workflowCommands(tt.workflow, tt.job, "")
					require.Empty(t, problems)
					require.Equal(t, tt.want, got)
				})
			}
		})

		t.Run("expandWorkflowMake fails closed on shell keywords and wrappers in recipes", func(t *testing.T) {
			cases := []struct {
				name     string
				makefile string
			}{
				{
					name:     "if conditional cd in recipe",
					makefile: "check:\n\tif true; then cd tools/diagrams; fi; go vet ./...\n",
				},
				{
					name:     "command wrapper cd in recipe",
					makefile: "check:\n\tcommand cd tools/diagrams && go vet ./...\n",
				},
				{
					name:     "subshell in recipe",
					makefile: "check:\n\t(cd tools/diagrams; go vet ./...)\n\tgo vet ./...\n",
				},
				{
					name:     "assignment heredoc in recipe",
					makefile: "check:\n\tFOO=x<<EOF\n\tcd tools/diagrams\n\tEOF\n\tgo vet ./...\n",
				},
			}
			for _, tt := range cases {
				t.Run(tt.name, func(t *testing.T) {
					job := map[string]any{
						"steps": []any{
							map[string]any{"run": "make check"},
						},
					}
					got, problems := workflowCommands(nil, job, tt.makefile)
					require.Empty(t, problems)
					require.Empty(t, commandsInDir(got, "."))
					require.Empty(t, commandsInDir(got, "tools/diagrams"))
					var sawVet bool
					for _, cmd := range got {
						require.Empty(t, cmd.dir, "expected unknown directory for %v", cmd.words)
						if isGoVetCommand(cmd.words) {
							sawVet = true
						}
					}
					require.True(t, sawVet)
				})
			}
		})

		t.Run("a make expansion follows the makefile gate rules", func(t *testing.T) {
			unknown := func(words ...string) stepCommand { return stepCommand{words: words} }
			root := func(words ...string) stepCommand { return stepCommand{dir: ".", words: words} }
			vet := []string{"go", "vet", "./..."}
			tests := []struct {
				name     string
				run      string
				makefile string
				want     []stepCommand
			}{
				{
					name:     "a shell other than sh or bash",
					run:      "make vet",
					makefile: "SHELL := /bin/zsh\nvet:\n\tgo vet ./...\n",
					want:     []stepCommand{unknown(vet...)},
				},
				{
					name:     "a bash startup file",
					run:      "make vet",
					makefile: "SHELL := /bin/bash\nexport BASH_ENV := benv\nvet:\n\tgo vet ./...\n",
					want:     []stepCommand{unknown(vet...)},
				},
				{
					name:     "shell flags that run nothing",
					run:      "make vet",
					makefile: ".SHELLFLAGS := -nc\nvet:\n\tgo vet ./...\n",
					want:     []stepCommand{unknown(vet...)},
				},
				{
					name:     "a later rule replaces the recipe",
					run:      "make vet",
					makefile: "vet:\n\tgo vet ./...\nvet:\n\tcd tools/diagrams && go vet ./...\n",
					want:     []stepCommand{unknown(vet...)},
				},
				{
					name:     "an included makefile",
					run:      "make vet",
					makefile: "include extra.mk\nvet:\n\tgo vet ./...\n",
					want:     []stepCommand{unknown(vet...)},
				},
				{
					name:     "a prerequisite with a later recipe",
					run:      "make vet",
					makefile: "vet: lintx\n\tgo vet ./...\nlintx:\n\techo a\nlintx:\n\tgo vet ./...\n",
					want:     []stepCommand{unknown("echo", "a"), unknown(vet...)},
				},
				{
					name:     "a recursive make into a target with a later recipe",
					run:      "make vet",
					makefile: "vet:\n\t$(MAKE) inner\ninner:\n\tgo vet ./...\ninner:\n\tcd tools/diagrams && go vet ./...\n",
					want:     []stepCommand{unknown(vet...)},
				},
				{
					name:     "each named target keeps its own rule",
					run:      "make fmt vet",
					makefile: "fmt:\n\tgofmt -l .\nfmt:\n\techo x\nvet:\n\tgo vet ./...\n",
					want:     []stepCommand{unknown("gofmt", "-l", "."), root(vet...)},
				},
				{
					name:     "guard: a bash shell keeps the root",
					run:      "make vet",
					makefile: "SHELL := /bin/bash\nvet:\n\tgo vet ./...\n",
					want:     []stepCommand{root(vet...)},
				},
				{
					name:     "guard: an inline recipe and a conditional keep the root",
					run:      "make vet",
					makefile: "other: ; $(GO) x=1\nifneq ($(FUZZTIME),a=b)\nendif\nvet:\n\tgo vet ./...\n",
					want:     []stepCommand{root(vet...)},
				},
				{
					name:     "guard: a recipe line that starts with a reference keeps the root",
					run:      "make vet",
					makefile: "vet:\n\t$(GO) test -count=1 ./x\n\tgo vet ./...\n",
					want:     []stepCommand{root("$(GO)", "test", "-count=1", "./x"), root(vet...)},
				},
			}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					job := map[string]any{"steps": []any{map[string]any{"run": tt.run}}}
					got, problems := workflowCommands(nil, job, tt.makefile)
					require.Empty(t, problems)
					require.Equal(t, tt.want, got)
				})
			}
		})
	})

	t.Run("a run step without a shell on a runner whose default shell is not bash is unknown", func(t *testing.T) {
		bashDefaults := map[string]any{"run": map[string]any{"shell": "bash"}}
		tests := []struct {
			name      string
			runsOn    any
			shell     string
			jobShell  bool
			flowShell bool
			want      string
		}{
			{name: "windows", runsOn: "windows-latest"},
			{name: "windows with a step shell", runsOn: "windows-latest", shell: "bash", want: "tools/diagrams"},
			{name: "windows with a job default shell", runsOn: "windows-latest", jobShell: true, want: "tools/diagrams"},
			{name: "windows with a workflow default shell", runsOn: "windows-latest", flowShell: true, want: "tools/diagrams"},
			{name: "expression", runsOn: "${{ matrix.os }}"},
			{name: "expression after a posix prefix", runsOn: "ubuntu-${{ matrix.version }}"},
			{name: "label list", runsOn: []any{"self-hosted", "linux"}},
			{name: "runner group", runsOn: map[string]any{"group": "x"}},
			{name: "self-hosted label", runsOn: "self-hosted"},
			{name: "ubuntu", runsOn: "ubuntu-latest", want: "tools/diagrams"},
			{name: "macos", runsOn: "macos-14", want: "tools/diagrams"},
			{name: "upper case label", runsOn: "Ubuntu-Latest", want: "tools/diagrams"},
			{name: "no runs-on", want: "tools/diagrams"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				step := map[string]any{"run": "cd tools/diagrams\ngo vet ./..."}
				if tt.shell != "" {
					step["shell"] = tt.shell
				}
				job := map[string]any{"steps": []any{step}}
				if tt.runsOn != nil {
					job["runs-on"] = tt.runsOn
				}
				if tt.jobShell {
					job["defaults"] = bashDefaults
				}
				var workflow map[string]any
				if tt.flowShell {
					workflow = map[string]any{"defaults": bashDefaults}
				}
				got, problems := workflowCommands(workflow, job, "")
				require.Empty(t, problems)
				require.Equal(t, tt.want, lastGoCommandDir(t, got))
			})
		}

		for _, name := range []string{"ci.yml", "codeql.yml"} {
			jobs, ok := readWorkflowFile(t, name)["jobs"].(map[string]any)
			require.True(t, ok, "%s has no jobs", name)
			for id, raw := range jobs {
				job, ok := raw.(map[string]any)
				require.True(t, ok, "%s job %s is not a map", name, id)
				if _, hasSteps := job["steps"]; hasSteps {
					require.Contains(t, job, "runs-on", "%s job %s must name its runner", name, id)
				}
			}
		}
	})

	t.Run("tokenizeShellCommands preserves surrounding operators", func(t *testing.T) {
		script := "a && b | c |& d ||\n  e; FOO=1\nf"
		got := withoutShapes(tokenizeShellCommands(script))
		want := []shellCommand{
			{words: []string{"a"}, prevOp: "", nextOp: "&&"},
			{words: []string{"b"}, prevOp: "&&", nextOp: "|"},
			{words: []string{"c"}, prevOp: "|", nextOp: "|&"},
			{words: []string{"d"}, prevOp: "|&", nextOp: "||"},
			{words: []string{"e"}, prevOp: "||", nextOp: ";"},
			{assigns: []string{"FOO=1"}, prevOp: ";", nextOp: "\n"},
			{words: []string{"f"}, prevOp: "\n", nextOp: ""},
		}
		require.Equal(t, want, got)
		require.Equal(t, [][]string{{"a"}, {"b"}, {"c"}, {"d"}, {"e"}, {"f"}}, gatePatterns(script))
		require.Nil(t, gatePatterns("FOO=1"))
	})

	t.Run("tokenizeShellCommands ends a command at a lone &", func(t *testing.T) {
		require.Equal(t, []shellCommand{
			{words: []string{"a"}, prevOp: "", nextOp: "&"},
			{words: []string{"b"}, prevOp: "&", nextOp: ""},
		}, withoutShapes(tokenizeShellCommands("a & b")))
		require.Equal(t, []shellCommand{
			{words: []string{"a"}, prevOp: "", nextOp: "&"},
			{words: []string{"b"}, prevOp: "&", nextOp: ""},
		}, withoutShapes(tokenizeShellCommands("a&b")))
		// A descriptor duplication, bash's "&>" and "&>>", and text inside "${...}"
		// hold an "&" that starts no background job.
		require.Equal(t, []shellCommand{
			{words: []string{"a", "2>&1", ">&2", "<&-", "&>f", "&>>g"}},
		}, withoutShapes(tokenizeShellCommands("a 2>&1 >&2 <&- &>f &>>g")))
		require.Equal(t, []shellCommand{
			{words: []string{"a", "${x//y/&}", "b"}},
		}, withoutShapes(tokenizeShellCommands("a ${x//y/&} b")))
		// A redirection in an earlier word does not make a later "&" one.
		require.Equal(t, []shellCommand{
			{words: []string{":>", "xy"}, prevOp: "", nextOp: "&"},
			{words: []string{"b"}, prevOp: "&", nextOp: ""},
		}, withoutShapes(tokenizeShellCommands(":> xy& b")))
		// The "&" of ";&" and ";;&" belongs to the case terminator.
		for _, cmd := range tokenizeShellCommands("case x in y) a;& z) b;;& w) c;; esac") {
			require.NotEqual(t, "&", cmd.prevOp, "%v", cmd)
			require.NotEqual(t, "&", cmd.nextOp, "%v", cmd)
		}
		arms := tokenizeShellCommands("case x in y) a;& z) b;;& w) c;; esac")
		require.Equal(t, []string{"z)", "b"}, arms[1].words)
		require.Equal(t, ";", arms[1].prevOp)
		require.Equal(t, []string{"w)", "c"}, arms[2].words)
		require.Equal(t, ";", arms[2].prevOp)
	})

	t.Run("tokenizeShellCommands marks commands after a substitution that spans a line", func(t *testing.T) {
		unsure := func(script string) []bool {
			var got []bool
			for _, cmd := range tokenizeShellCommands(script) {
				got = append(got, cmd.unsure)
			}
			return got
		}
		require.Equal(t, []bool{true, true, true, true}, unsure("X=$(\ncd tools/diagrams\n)\ngo vet ./..."))
		require.Equal(t, []bool{false, false, false}, unsure("x=$(cd tools/diagrams && pwd); go vet ./..."))
		require.Equal(t, []bool{false, false}, unsure("A=(a b)\ncd x"))
	})

	t.Run("tokenizeShellCommands marks commands that start inside a substitution", func(t *testing.T) {
		nested := func(script string) []bool {
			var got []bool
			for _, cmd := range tokenizeShellCommands(script) {
				got = append(got, cmd.nested)
			}
			return got
		}
		require.Equal(t, []bool{false, true, true, false}, nested("X=$(true; cd a; true); b"))
		require.Equal(t, []bool{false, true, false}, nested("X=`true; cd a`; b"))
		require.Equal(t, []bool{false, true, false}, nested("X=${x:-$(true; cd a)}; b"))
		require.Equal(t, []bool{false, true, false}, nested("cat <(true; cd a); b"))
		// X=$(cd is stripped as a leading assignment, leaving "a" (which starts
		// inside the substitution) as the first word; without a leading
		// assignment, the first word stays outside.
		require.Equal(t, []bool{true, true, false}, nested("X=$(cd a && pwd); b"))
		require.Equal(t, []bool{false, true, false}, nested("echo $(cd a && pwd); b"))
	})

	t.Run("a quote the tokenizer used to misread does not hide a cd or invent a go command", func(t *testing.T) {
		job := map[string]any{
			"steps": []any{
				map[string]any{"run": `X=$'\''; cd tools/diagrams; Y='; go vet ./...; Z='`},
			},
		}
		got, problems := workflowCommands(nil, job, "")
		require.Empty(t, problems)
		for _, cmd := range got {
			require.NotEqual(t, "go", cmd.words[0], "misread ANSI-C quote invented a go command: %v", cmd)
		}

		for _, unclosed := range []string{
			"X=\"$(echo \"; go vet ./...",
			"X=\"`echo \"; go vet ./...",
			"X=\"${x:-\"; go vet ./...",
			"X=$'a; go vet ./...",
		} {
			cmds := tokenizeShellCommands(unclosed)
			require.NotEmpty(t, cmds, "input %q", unclosed)
			for _, cmd := range cmds {
				require.True(t, cmd.unsure, "unclosed input %q must be unsure: %+v", unclosed, cmd)
				if len(cmd.words) > 0 {
					require.NotEqual(t, "go", cmd.words[0], "unclosed input %q invented a go command: %+v", unclosed, cmd)
				}
			}
		}
	})

	t.Run("root gate filtering keeps nested builds out of root", func(t *testing.T) {
		rootStep := map[string]any{"run": "go build ./... ./.github/scripts/testreport"}
		nestedStep := map[string]any{"working-directory": "tools/diagrams", "run": "go build ./..."}
		dotStep := map[string]any{"working-directory": "./.", "run": "go vet ./..."}
		emptyStep := map[string]any{"run": "  "}
		usesStep := map[string]any{"uses": "actions/checkout@v1"}

		cmds, problems := workflowCommands(nil, map[string]any{
			"steps": []any{usesStep, rootStep, nestedStep, dotStep, emptyStep},
		}, "")
		require.Empty(t, problems)
		rootCmds := commandsInDir(cmds, ".")
		patterns, matched := extractCommandPatterns(rootCmds, isGoBuildCommand, false)
		require.Equal(t, 1, matched)
		require.Equal(t, []string{"./...", reporterGatePattern}, patterns)

		missingRoot := map[string]any{"run": "go build ./cmd/..."}
		cmds, problems = workflowCommands(nil, map[string]any{
			"steps": []any{missingRoot, nestedStep},
		}, "")
		require.Empty(t, problems)
		patterns, matched = extractCommandPatterns(commandsInDir(cmds, "."), isGoBuildCommand, false)
		require.Equal(t, 1, matched)
		require.NotContains(t, patterns, "./...", "the nested module's ./... must not count for the root")

		cmds, problems = workflowCommands(nil, map[string]any{
			"steps": []any{map[string]any{"run": "go -C tools/diagrams build ./..."}},
		}, "")
		require.Empty(t, problems)
		_, matched = extractCommandPatterns(commandsInDir(cmds, "."), isGoBuildCommand, false)
		require.Zero(t, matched, "go -C into a nested module is not a root build gate")
		nestedPatterns, nestedMatched := extractCommandPatterns(commandsInDir(cmds, "tools/diagrams"), isGoBuildCommand, false)
		require.Equal(t, 1, nestedMatched)
		require.Equal(t, []string{"./..."}, nestedPatterns)
	})

	t.Run("golangci-lint-action patterns in nested module", func(t *testing.T) {
		job := map[string]any{
			"steps": []any{
				map[string]any{
					"uses": "golangci/golangci-lint-action@ba0d7d2ec06a0ea1cb5fa41b2e4a3ab91d21278a",
					"with": map[string]any{
						"working-directory": "tools/diagrams",
						"args":              "--config=../../.golangci.yml ./... ./_x",
					},
				},
			},
		}
		cmds, problems := workflowCommands(nil, job, "")
		require.Empty(t, problems)
		patterns, matched := extractCommandPatterns(commandsInDir(cmds, "tools/diagrams"), isGolangciLintRunCommand, true)
		require.Equal(t, 1, matched)
		require.Equal(t, []string{"./...", "./_x"}, patterns)
	})

	t.Run("missing make target surfaces a problem", func(t *testing.T) {
		job := map[string]any{
			"steps": []any{
				map[string]any{"run": "make missing-target"},
			},
		}
		_, problems := workflowCommands(nil, job, "vet:\n\tgo vet ./...\n")
		require.NotEmpty(t, problems)
		require.Contains(t, strings.Join(problems, "\n"), `unknown make target "missing-target"`)
	})

	t.Run("dry-run make and recursive make cycle surface problems", func(t *testing.T) {
		dryRunJob := map[string]any{
			"steps": []any{
				map[string]any{"run": "make -n diagrams-check"},
			},
		}
		cmds, problems := workflowCommands(nil, dryRunJob, "diagrams-check:\n\tgo -C tools/diagrams test ./...\n")
		require.Empty(t, cmds)
		require.Contains(t, strings.Join(problems, "\n"), "runs no recipe")

		cycleJob := map[string]any{
			"steps": []any{
				map[string]any{"run": "make a"},
			},
		}
		_, cycleProblems := workflowCommands(nil, cycleJob, "a:\n\t$(MAKE) b\nb:\n\t$(MAKE) a\n")
		require.Contains(t, strings.Join(cycleProblems, "\n"), `make target "a" runs itself`)
	})

	t.Run("a step that sets a make control variable is a problem", func(t *testing.T) {
		const makefile = "vet:\n\tgo vet ./...\n"
		run := func(script string) map[string]any { return map[string]any{"run": script} }
		steps := func(steps ...any) map[string]any {
			return map[string]any{"runs-on": "ubuntu-latest", "steps": steps}
		}
		env := func(name string) map[string]any { return map[string]any{name: "-n"} }
		refused := []struct {
			name     string
			workflow map[string]any
			job      map[string]any
			makefile string
			variable string
		}{
			{name: "leading assignment", job: steps(run("MAKEFLAGS=-n make vet")), variable: "MAKEFLAGS"},
			{name: "env wrapper", job: steps(run("env MAKEFLAGS=-n make vet")), variable: "MAKEFLAGS"},
			{name: "export earlier in the script", job: steps(run("export MAKEFLAGS=-n\nmake vet")), variable: "MAKEFLAGS"},
			{name: "command-line variable", job: steps(run("make vet MAKEFLAGS=-n")), variable: "MAKEFLAGS"},
			{name: "computed command-line name", job: steps(run("make $V=-n vet")), variable: "$V"},
			{name: "computed env wrapper name", job: steps(run("env $V=-n make vet")), variable: "$V"},
			{name: "computed step env name", job: steps(map[string]any{"run": "make vet", "env": env("${{ matrix.name }}")}), variable: "${{ matrix.name }}"},
			{name: "step env", job: steps(map[string]any{"run": "make vet", "env": env("MAKEFLAGS")}), variable: "MAKEFLAGS"},
			{name: "a job container option", job: map[string]any{"runs-on": "ubuntu-latest", "container": map[string]any{"image": "golang", "options": "--env MAKEFLAGS=-n"}, "steps": []any{run("make vet")}}, variable: "MAKEFLAGS"},
			{name: "a job container option with an equals sign", job: map[string]any{"runs-on": "ubuntu-latest", "container": map[string]any{"image": "golang", "options": "-e=MAKEFLAGS=-n"}, "steps": []any{run("make vet")}}, variable: "MAKEFLAGS"},
			{name: "a job container option in a cluster", job: map[string]any{"runs-on": "ubuntu-latest", "container": map[string]any{"image": "golang", "options": "-ie MAKEFLAGS=-n"}, "steps": []any{run("make vet")}}, variable: "MAKEFLAGS"},
			{name: "a job container option in a longer cluster", job: map[string]any{"runs-on": "ubuntu-latest", "container": map[string]any{"image": "golang", "options": "-tie GNUMAKEFLAGS=-n"}, "steps": []any{run("make vet")}}, variable: "GNUMAKEFLAGS"},
			{name: "job env", job: map[string]any{"runs-on": "ubuntu-latest", "env": env("GNUMAKEFLAGS"), "steps": []any{run("make vet")}}, variable: "GNUMAKEFLAGS"},
			{name: "workflow env", workflow: map[string]any{"env": env("MAKEFILES")}, job: steps(run("make vet")), variable: "MAKEFILES"},
			{name: "container env", job: map[string]any{"runs-on": "ubuntu-latest", "container": map[string]any{"env": env("MAKE")}, "steps": []any{run("make vet")}}, variable: "MAKE"},
			{name: "shell flags env", job: steps(map[string]any{"run": "make vet", "env": env(".SHELLFLAGS")}), variable: ".SHELLFLAGS"},
			{name: "GITHUB_ENV from an earlier step", job: steps(run(`echo "MAKEFLAGS=-n" >> "$GITHUB_ENV"`), run("make vet")), variable: "MAKEFLAGS"},
			{name: "GITHUB_ENV with a dotted name", job: steps(run(`echo ".SHELLFLAGS=-nc" >> "$GITHUB_ENV"`), run("make vet")), variable: ".SHELLFLAGS"},
			{name: "after a background job", job: steps(run("true & export MAKEFLAGS=-n; make vet")), variable: "MAKEFLAGS"},
			{name: "in an arm after ;&", job: steps(run("case x in y) true;& x) export MAKEFLAGS=-n;; esac; make vet")), variable: "MAKEFLAGS"},
			{name: "in an arm after ;;&", job: steps(run("case x in x) true;;& x) export MAKEFLAGS=-n;; esac; make vet")), variable: "MAKEFLAGS"},
			{name: "after &> as dash reads it", job: steps(run("true &>/dev/null export MAKEFLAGS=-n; make vet")), variable: "MAKEFLAGS"},
			{name: "after a redirection", job: steps(run(">/dev/null export MAKEFLAGS=-n; make vet")), variable: "MAKEFLAGS"},
			{name: "printf -v", job: steps(run("printf -v MAKEFLAGS -- -n; make vet")), variable: "MAKEFLAGS"},
			{name: "read", job: steps(run("read MAKEFLAGS <<< -n; make vet")), variable: "MAKEFLAGS"},
			{name: "a loop variable", job: steps(run("for MAKEFLAGS in -n; do :; done; make vet")), variable: "MAKEFLAGS"},
			{name: "an assigning expansion", job: steps(run(": ${MAKEFLAGS:=-n}; make vet")), variable: "MAKEFLAGS"},
			{name: "eval", job: steps(run("eval 'export MAKEFLAGS=-n'; make vet")), variable: `a variable through "eval"`},
			{name: "getopts after the end of the options", job: steps(run("getopts -- n MAKEFLAGS -n; make vet")), variable: "MAKEFLAGS"},
			{name: "an indirect assigning expansion", job: steps(run("r=MAKEFLAGS; : ${!r:=-n}; make vet")), variable: `a variable through "${!...}"`},
			{name: "an indirect assignment in a prefix", job: steps(run("r=GNUMAKEFLAGS; FOO=${!r:=-n} make vet")), variable: `a variable through "${!...}"`},
			{name: "a name glued to a redirection", job: steps(run("set -a; read GNUMAKEFLAGS<flags; make vet")), variable: "GNUMAKEFLAGS"},
			{name: "a printf name glued to a redirection", job: steps(run("printf -vBASH_ENV>/dev/null -- ./benv; make vet")), variable: "BASH_ENV"},
			{name: "a joined GITHUB_ENV name from an earlier step", job: steps(run(`echo "MAKE""FLAGS=-n" >> "$GITHUB_ENV"`), run("make vet")), variable: "MAKEFLAGS"},
			{name: "recipe", job: steps(run("make ci")), makefile: "ci:\n\tMAKEFLAGS=-n $(MAKE) vet\nvet:\n\tgo vet ./...\n", variable: "MAKEFLAGS"},
			{name: "Makefile", job: steps(run("make vet")), makefile: "MAKEFLAGS += -n\n" + makefile, variable: "MAKEFLAGS"},
		}
		for _, tt := range refused {
			t.Run(tt.name, func(t *testing.T) {
				mk := tt.makefile
				if mk == "" {
					mk = makefile
				}
				commands, problems := workflowCommands(tt.workflow, tt.job, mk)
				require.Len(t, problems, 1)
				require.Contains(t, problems[0], "sets "+tt.variable+", which the guard does not read")
				_, matched := extractCommandPatterns(commandsInDir(commands, "."), isGoVetCommand, false)
				require.Zero(t, matched)
			})
		}

		for name, job := range map[string]map[string]any{
			"a plain command-line variable":            steps(run("make vet FUZZTIME=5s")),
			"a make variable without a make call":      steps(map[string]any{"run": "go vet ./...", "env": env("MAKEFLAGS")}),
			"a job container option cluster without e": {"runs-on": "ubuntu-latest", "container": map[string]any{"image": "golang", "options": "-it --cpus 2"}, "steps": []any{run("make vet")}},
			"a plain environment":                      steps(map[string]any{"run": "make vet", "env": env("FUZZTIME")}),
		} {
			t.Run(name, func(t *testing.T) {
				commands, problems := workflowCommands(nil, job, makefile)
				require.Empty(t, problems)
				_, matched := extractCommandPatterns(commandsInDir(commands, "."), isGoVetCommand, false)
				require.Equal(t, 1, matched)
			})
		}

		t.Run("the step is named", func(t *testing.T) {
			job := steps(map[string]any{"name": "Vet", "run": "MAKEFLAGS=-n make vet"})
			_, problems := workflowCommands(nil, job, makefile)
			require.Equal(t, []string{`workflow step "Vet" sets MAKEFLAGS, which the guard does not read`}, problems)
		})
	})

	t.Run("an earlier $GITHUB_ENV write the reader cannot read makes the step unknown", func(t *testing.T) {
		const makefile = "vet:\n\tgo vet ./...\n"
		// later returns the commands of script, the second step of a job whose
		// first step runs earlier.
		later := func(earlier, script string) []stepCommand {
			steps := func(runs ...string) map[string]any {
				var list []any
				for _, run := range runs {
					list = append(list, map[string]any{"run": run})
				}
				return map[string]any{"runs-on": "ubuntu-latest", "steps": list}
			}
			first, problems := workflowCommands(nil, steps(earlier), makefile)
			require.Empty(t, problems)
			commands, problems := workflowCommands(nil, steps(earlier, script), makefile)
			require.Empty(t, problems)
			return commands[len(first):]
		}
		for _, earlier := range []string{
			`printf '%s=-n\n' MAKEFLAGS >> "$GITHUB_ENV"`,
			`echo "$N=-n" >> "$GITHUB_ENV"`,
			`echo "${N}=-n" >> "$GITHUB_ENV"`,
			`echo -e 'A=1\nMAKEFLAGS=-n' >> "$GITHUB_ENV"`,
			`echo 'A=1\nMAKEFLAGS=-n' >> "$GITHUB_ENV"`,
			`f=$GITHUB_ENV; echo X=1 >> "$f"`,
			`{ echo A=1; } >> "$GITHUB_ENV"`,
			`echo A=1 | tee -a "$GITHUB_ENV"`,
			`>>"$GITHUB_ENV" echo X=1`,
			`echo "${{ matrix.n }}=1" >> "$GITHUB_ENV"`,
			`echo -n MAK >> "$GITHUB_ENV"; echo EFLAGS=-n >> "$GITHUB_ENV"`,
			`echo -n BAS >> "$GITHUB_ENV"; echo H_ENV=./benv >> "$GITHUB_ENV"`,
			`echo MAK >> "$GITHUB_ENV"`,
			`echo -n X=1 >> "$GITHUB_ENV"`,
		} {
			t.Run(earlier, func(t *testing.T) {
				commands := later(earlier, "make vet")
				require.Equal(t, []stepCommand{{dir: "", words: []string{"make", "vet"}}}, commands)
			})
		}
		t.Run("a name split over two steps is unknown for the third", func(t *testing.T) {
			for name, writes := range map[string][2]string{
				"MAKEFLAGS":                  {`echo -n MAK >> "$GITHUB_ENV"`, `echo EFLAGS=-n >> "$GITHUB_ENV"`},
				"BASH_ENV":                   {`echo -n BAS >> "$GITHUB_ENV"`, `echo H_ENV=./benv >> "$GITHUB_ENV"`},
				"a line without a separator": {`echo MAK >> "$GITHUB_ENV"`, `echo EFLAGS=-n >> "$GITHUB_ENV"`},
			} {
				job := map[string]any{"runs-on": "ubuntu-latest", "steps": []any{
					map[string]any{"run": writes[0]},
					map[string]any{"run": writes[1]},
					map[string]any{"run": "go vet ./..."},
				}}
				commands, problems := workflowCommands(nil, job, makefile)
				require.Empty(t, problems, name)
				require.Equal(t, stepCommand{dir: "", words: []string{"go", "vet", "./..."}}, commands[len(commands)-1], name)
			}
		})
		t.Run("a computed name can be BASH_ENV", func(t *testing.T) {
			commands := later(`echo "$N=./benv" >> "$GITHUB_ENV"`, "go vet ./...")
			require.Equal(t, []stepCommand{{dir: "", words: []string{"go", "vet", "./..."}}}, commands)
		})
		for name, earlier := range map[string]string{
			"the real GOCACHE write": `echo "GOCACHE=$RUNNER_TEMP/go-build-race" >> "$GITHUB_ENV"`,
			"a heredoc name":         `echo 'A<<EOF' >> "$GITHUB_ENV"`,
			"a comment":              "# write to $GITHUB_ENV later\ntrue",
		} {
			t.Run("guard: "+name, func(t *testing.T) {
				commands := later(earlier, "make vet")
				require.Equal(t, []stepCommand{{dir: ".", words: []string{"go", "vet", "./..."}}}, commands)
			})
		}
	})

	t.Run("a backgrounded command counts for no module", func(t *testing.T) {
		const makefile = "vet:\n\tgo vet ./...\n"
		resolve := func(script string) ([]stepCommand, []string) {
			return workflowCommands(nil, map[string]any{"steps": []any{map[string]any{"run": script, "working-directory": "."}}}, makefile)
		}
		commands, problems := resolve("make vet &\nwait")
		require.Empty(t, problems)
		require.Equal(t, []stepCommand{
			{dir: "", words: []string{"make", "vet"}},
			{dir: ".", words: []string{"wait"}},
		}, commands)
		_, matched := extractCommandPatterns(commandsInDir(commands, "."), isGoVetCommand, false)
		require.Zero(t, matched, "a backgrounded make call is expanded")

		commands, problems = resolve("go vet ./... &\nwait")
		require.Empty(t, problems)
		require.Equal(t, []string{"go", "vet", "./..."}, commands[0].words)
		require.Equal(t, "", commands[0].dir)

		commands, problems = resolve("sleep 1 & go vet ./...")
		require.Empty(t, problems)
		require.Equal(t, []stepCommand{
			{dir: "", words: []string{"sleep", "1"}},
			{dir: ".", words: []string{"go", "vet", "./..."}},
		}, commands)

		commands, problems = resolve("go vet ./... 2>&1")
		require.Empty(t, problems)
		require.Equal(t, []stepCommand{{dir: ".", words: []string{"go", "vet", "./...", "2>&1"}}}, commands)

		for _, script := range []string{
			"{ make vet; } &",
			"{ make vet; } & wait",
			"(make vet; true) &",
			"{ { make vet; }; } &",
			"{ make vet; } && true &",
			"make vet && { true; } &",
			"{ go vet ./...; } &",
			"{ go vet ./...; } && true &",
			"(go vet ./...; true) &",
			"(true; go vet ./...; true) &",
			"{ cd tools/diagrams; go vet ./...; } &",
			"(make vet; true) >log 2>&1 &",
			"(make vet; x=1) &",
			"{ make vet; }>log &",
			"{ make vet; echo \"(\"; } &",
		} {
			commands, problems = resolve(script)
			require.Empty(t, problems, script)
			_, matched = extractCommandPatterns(commandsInDir(commands, "."), isGoVetCommand, false)
			require.Zero(t, matched, script)
		}
		commands, problems = resolve("make vet && (true; true) >log; true")
		require.Empty(t, problems)
		_, matched = extractCommandPatterns(commandsInDir(commands, "."), isGoVetCommand, false)
		require.Equal(t, 1, matched, "a redirected subshell after make vet in the foreground does not hide it")

		commands, problems = resolve("true & make vet")
		require.Empty(t, problems)
		require.Equal(t, []stepCommand{
			{dir: "", words: []string{"true"}},
			{dir: ".", words: []string{"go", "vet", "./..."}},
		}, commands)
	})

	t.Run("step overrides unknown workflow default and malformed go -C fails closed", func(t *testing.T) {
		workflow := map[string]any{
			"defaults": map[string]any{
				"run": map[string]any{"working-directory": "${{ matrix.dir }}"},
			},
		}
		job := map[string]any{
			"steps": []any{
				map[string]any{
					"working-directory": "tools/diagrams",
					"run":               "go vet ./...\ngo -C\ngo vet -C ../other ./...\ngo vet -C ../../../outside ./...",
				},
			},
		}
		cmds, problems := workflowCommands(workflow, job, "")
		require.Empty(t, problems)
		require.Equal(t, []stepCommand{
			{dir: "tools/diagrams", words: []string{"go", "vet", "./..."}},
			{dir: "", words: []string{"go"}},
			{dir: "tools/other", words: []string{"go", "vet", "./..."}},
			{dir: "", words: []string{"go", "vet", "./..."}},
		}, cmds)
	})
}

// withoutShapes returns cmds without the shape that only groupDelta reads.
func withoutShapes(cmds []shellCommand) []shellCommand {
	for i := range cmds {
		cmds[i].shape = nil
	}
	return cmds
}

func TestAndOrListBackgrounded(t *testing.T) {
	for _, tt := range []struct {
		name   string
		script string
		want   bool
	}{
		{name: "a simple list", script: "mark &", want: true},
		{name: "a list ahead of a background job", script: "mark; true &"},
		{name: "a background job ahead of the list", script: "true & mark"},
		{name: "an and-or list", script: "true && mark || true &", want: true},
		{name: "a pipeline", script: "mark | cat &", want: true},
		{name: "a descriptor duplication", script: "mark 2>&1; true"},
		{name: "a brace group", script: "{ mark; } &", want: true},
		{name: "a brace group on lines", script: "{\nmark\n} &", want: true},
		{name: "a brace group that is waited for", script: "{ mark; } & wait", want: true},
		{name: "a brace group that runs here", script: "{ mark; }; true &"},
		{name: "a brace group before a background job", script: "{ mark; } && true"},
		{name: "a subshell", script: "(mark; true) &", want: true},
		{name: "a subshell that ends the command", script: "(true; mark) &", want: true},
		{name: "a subshell that runs here", script: "(mark; true); true &"},
		{name: "a one-command subshell", script: "(mark) &", want: true},
		{name: "a subshell with a redirection", script: "(mark; true) >log 2>&1 &", want: true},
		{name: "a subshell with a spaced redirection", script: "(mark; true) > log &", want: true},
		{name: "a subshell with a glued redirection", script: "(mark; true)>log &", want: true},
		{name: "a subshell with both streams redirected", script: "(mark; true) &>log &", want: true},
		{name: "a subshell on lines with a redirection", script: "(\nmark\n) >log 2>&1 &", want: true},
		{name: "a subshell that ends in an assignment", script: "(mark; x=1) &", want: true},
		{name: "a brace group with a glued redirection", script: "{ mark; }>log &", want: true},
		{name: "a loop with a glued redirection", script: "while read l; do mark; done<f &", want: true},
		{name: "a redirected subshell in a group", script: "{ mark; (true; true) >log; } &", want: true},
		{name: "a quoted parenthesis in a group", script: "{ mark; echo \"(\"; } &", want: true},
		{name: "a subshell that ends a brace group", script: "{ (mark; true) } &", want: true},
		{name: "a redirected subshell that runs here", script: "(mark; true) >log 2>&1; true &"},
		{name: "a redirected subshell after an operator that runs here", script: "mark && (true; true) >log; true"},
		{name: "a nested brace group", script: "{ { mark; }; } &", want: true},
		{name: "a subshell in a brace group", script: "{ (mark; true); } &", want: true},
		{name: "an inner group that runs here", script: "{ { mark; }; true; }; true &"},
		{name: "a group in an and-or list", script: "{ mark; } && true &", want: true},
		{name: "a group in a pipeline", script: "{ mark; } | cat &", want: true},
		{name: "a group after an and-or operator", script: "mark && { true; } &", want: true},
		{name: "a group after a pipe", script: "mark | { cat; } &", want: true},
		{name: "a group after an operator that runs here", script: "mark && { true; }; true &"},
		{name: "a nested group after an operator", script: "mark || { { true; }; } &", want: true},
		{name: "an if", script: "if true; then mark; fi &", want: true},
		{name: "an if condition", script: "if mark; then true; fi &", want: true},
		{name: "an else branch", script: "if false; then true; else mark; fi &", want: true},
		{name: "an if that runs here", script: "if true; then mark; fi; true &"},
		{name: "a for loop", script: "for i in 1; do mark; done &", want: true},
		{name: "a while loop", script: "while false; do mark; done &", want: true},
		{name: "an until loop", script: "until true; do mark; done &", want: true},
		{name: "a select loop", script: "select i in 1; do mark; done &", want: true},
		{name: "a loop that runs here", script: "for i in 1; do mark; done; true &"},
		{name: "a case", script: "case x in x) mark;; esac &", want: true},
		{name: "a case on lines", script: "case x in\nx)\nmark\n;;\nesac &", want: true},
		{name: "a case that runs here", script: "case x in x) mark;; esac; true &"},
		{name: "a group that holds an if", script: "{ mark; if true; then true; fi; } &", want: true},
		{name: "a group that holds a loop", script: "{ mark; for i in 1; do true; done; } &", want: true},
		{name: "a group that holds a case", script: "{ mark; case x in x) true;; esac; } &", want: true},
		{name: "a group that holds a case on lines", script: "{ mark; case x in\nx)\ntrue;;\nesac; } &", want: true},
		{name: "a group that holds a background job", script: "{ mark; true & }"},
		{name: "a negated group", script: "! { mark; } &", want: true},
		{name: "a function body", script: "f() { mark; } &", want: true},
		{name: "a group inside a substitution", script: "echo $(true; mark) &", want: true},
		{name: "a command after the group", script: "{ true; }; mark &", want: true},
		{name: "a group that is not backgrounded and an inner one that is", script: "{ mark; { true; } & }"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cmds := tokenizeShellCommands(tt.script)
			idx := slices.IndexFunc(cmds, func(cmd shellCommand) bool {
				return slices.ContainsFunc(cmd.words, func(word string) bool { return strings.Trim(word, "()") == "mark" })
			})
			require.GreaterOrEqual(t, idx, 0)
			require.Equal(t, tt.want, andOrListBackgrounded(cmds, idx))
		})
	}
}

func TestGithubEnvWrites(t *testing.T) {
	for _, tt := range []struct {
		name         string
		script       string
		wantNames    []string
		wantReadable bool
	}{
		{name: "a quoted value", script: `echo "GOCACHE=$X" >> "$GITHUB_ENV"`, wantNames: []string{"GOCACHE"}, wantReadable: true},
		{name: "a no-newline option", script: `echo -n X=1 >> $GITHUB_ENV`},
		{name: "a no-newline option with a fragment", script: `echo -n MAK >> "$GITHUB_ENV"; echo EFLAGS=-n >> "$GITHUB_ENV"`},
		{name: "a no-newline option with a bash startup fragment", script: `echo -n BAS >> "$GITHUB_ENV"; echo H_ENV=./benv >> "$GITHUB_ENV"`},
		{name: "a line without a separator", script: `echo MAK >> "$GITHUB_ENV"`},
		{name: "a line without a separator before its completion", script: `echo MAK >> "$GITHUB_ENV"; echo EFLAGS=-n >> "$GITHUB_ENV"`},
		{name: "a name that is not literal before a separator", script: `echo 'MAK EFLAGS=-n' >> "$GITHUB_ENV"`},
		{name: "a second line without a separator", script: "echo \"A=1\nMAK\" >> \"$GITHUB_ENV\""},
		{name: "a separator after the name and a space", script: `echo 'A =1' >> "$GITHUB_ENV"`},
		{name: "an empty name", script: `echo '=1' >> "$GITHUB_ENV"`},
		{name: "an interpreting option", script: `echo -e X=1 >> "$GITHUB_ENV"`, wantNames: []string{"X"}, wantReadable: true},
		{name: "a heredoc before an equals sign", script: `echo 'A<<B=C' >> "$GITHUB_ENV"`, wantNames: []string{"A"}, wantReadable: true},
		{name: "a braced path and a heredoc name", script: `echo 'B<<EOF' >> "${GITHUB_ENV}"`, wantNames: []string{"B"}, wantReadable: true},
		{name: "an overwrite", script: `echo X=1 > "$GITHUB_ENV"`, wantNames: []string{"X"}, wantReadable: true},
		{name: "a name joined from quotes", script: `echo "MAKE""FLAGS=-n" >> "$GITHUB_ENV"`, wantNames: []string{"MAKEFLAGS"}, wantReadable: true},
		{name: "a dotted name", script: `echo ".SHELLFLAGS=-nc" >> "$GITHUB_ENV"`, wantNames: []string{".SHELLFLAGS"}, wantReadable: true},
		{name: "two writes", script: "echo A=1 >> \"$GITHUB_ENV\"\necho B=2 >> \"$GITHUB_ENV\"", wantNames: []string{"A", "B"}, wantReadable: true},
		{name: "a script that does not write the file", script: "echo A=1\n# $GITHUB_ENV", wantReadable: true},
		{name: "printf", script: `printf 'X=1\n' >> "$GITHUB_ENV"`},
		{name: "a computed name", script: `echo "$N=1" >> "$GITHUB_ENV"`},
		{name: "a backslash newline", script: `echo 'A=1\nB=2' >> "$GITHUB_ENV"`},
		{name: "a copy of the path", script: `f=$GITHUB_ENV`},
		{name: "a redirection before the command", script: `>>"$GITHUB_ENV" echo X=1`},
		{name: "an expression name", script: `echo "${{ matrix.n }}=1" >> "$GITHUB_ENV"`},
		{name: "a second line without a name", script: "echo \"A=1\n-x\" >> \"$GITHUB_ENV\""},
		{name: "a path among the operands", script: `echo "$GITHUB_ENV" X=1 >> "$GITHUB_ENV"`},
		{name: "a file that is not the target", script: `echo X=1 >> out "$GITHUB_ENV"`},
		{name: "tee", script: `echo A=1 | tee -a "$GITHUB_ENV"`},
		{name: "a brace group", script: `{ echo A=1; } >> "$GITHUB_ENV"`},
		{name: "a leading assignment", script: `X=1 echo A=1 >> "$GITHUB_ENV"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			names, readable := githubEnvWrites(tt.script)
			require.Equal(t, tt.wantReadable, readable)
			if readable {
				require.Equal(t, tt.wantNames, names)
			}
		})
	}
}

func FuzzGithubEnvWrites(f *testing.F) {
	for _, seed := range []string{
		`echo "GOCACHE=$X" >> "$GITHUB_ENV"`,
		`echo -n X=1 >> $GITHUB_ENV`,
		`echo 'B<<EOF' >> "${GITHUB_ENV}"`,
		`echo "MAKE""FLAGS=-n" >> "$GITHUB_ENV"`,
		`echo 'A=1\nB=2' >> "$GITHUB_ENV"`,
		"echo \"A=1\nB=2\" >> \"$GITHUB_ENV\"",
		`printf 'X=1\n' >> "$GITHUB_ENV"`,
		`f=$GITHUB_ENV; echo X=1 >> "$f"`,
		`echo A=1 | tee -a "$GITHUB_ENV"`,
		`>>"$GITHUB_ENV" echo X=1`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, script string) {
		names, readable := githubEnvWrites(script)
		again, readableAgain := githubEnvWrites(script)
		require.Equal(t, names, again)
		require.Equal(t, readable, readableAgain)
		if !readable {
			return
		}
		for _, name := range names {
			require.Regexp(t, githubEnvName, name)
		}
		if !strings.Contains(script, "GITHUB_ENV") {
			require.Empty(t, names)
		}
	})
}

func FuzzWorkflowCommands(f *testing.F) {
	for _, seed := range []struct {
		wd     string
		script string
	}{
		{"", "go vet ./..."},
		{"tools/diagrams", "go build ./..."},
		{"${{ matrix.dir }}", "cd tools && go vet ./..."},
		{".", "cd tools/diagrams && govulncheck ./..."},
		{".", "(cd tools/diagrams && go vet ./...)"},
		{".", "go -C tools/diagrams vet ./..."},
		{".", "go vet -C=tools/diagrams ./..."},
		{".", "cd ../x && go -C tools/diagrams test ./..."},
		{".", "if true; then cd tools/diagrams; fi; go vet ./..."},
		{".", "cd tools/diagrams | true; go vet ./..."},
		{".", "cd tools/diagrams || exit 1; go vet ./..."},
		{".", "f() { cd tools/diagrams; }; f; go vet ./..."},
		{".", "cd tools/diagrams && go vet ./... &\nwait\ngo vet ./..."},
		{".", "cd tools/diagrams && go vet ./... &wait\nwait\ngo vet ./..."},
		{".", "cd tools/diagrams && FOO=1&\nwait\ngo vet ./..."},
		{".", "true & cd tools/diagrams && go vet ./..."},
		{".", "case x in y) true;& x) cd tools/diagrams;; esac; go vet ./..."},
		{".", "cd tools/diagrams; go vet ./... 2>&1 &\nwait"},
		{".", "echo ${x//a/&}; cd tools/diagrams; go vet ./..."},
		{".", "cat <<EOF\ncd tools/diagrams\nEOF\ngo vet ./..."},
		{".", "FOO=x<<EOF\ncd tools/diagrams\nEOF\ngo vet ./..."},
		{".", "X=$(\ncd tools/diagrams\n)\ngo vet ./..."},
		{".", "X=$(true; cd tools/diagrams; true); go vet ./..."},
		{".", "X=`true; cd tools/diagrams; true`; go vet ./..."},
		{".", "X=$( cd tools/diagrams && true ); go vet ./..."},
		{".", "X=${x:-$(true; cd tools/diagrams; true)}; go vet ./..."},
		{".", "cat <(true; cd tools/diagrams; true) >/dev/null; go vet ./..."},
		{".", "X=${x:-; cd tools/diagrams; }; go vet ./..."},
		{".", "X=${ cd tools/diagrams; }; go vet ./..."},
		{".", "X=$(cd tools/diagrams; go vet ./... ); true"},
		{".", "X=`cd tools/diagrams; go vet ./...`"},
		{".", "X=$(FOO=1 cd tools/diagrams && pwd); go vet ./..."},
		{".", "X=$(( 1 )); cd tools/diagrams; go vet ./..."},
		{".", "dirs=( cd tools/diagrams ); go vet ./..."},
		{".", "X=\"$(echo \"; cd tools/diagrams; \")\"; go vet ./..."},
		{".", "X=\"$(\necho \"\ncd tools/diagrams\n\")\"\ngo vet ./..."},
		{".", "X=\"`echo \"; cd tools/diagrams; \"`\"; go vet ./..."},
		{".", "X=\"`echo \\\"; cd tools/diagrams; \\\"`\"; go vet ./..."},
		{".", "X=\"${x:-\"; cd tools/diagrams; \"}\"; go vet ./..."},
		{".", "X=\"${x:-$(echo \"; cd tools/diagrams; \")}\"; go vet ./..."},
		{".", "X=\"$(echo \")\")\"; go vet ./..."},
		{".", "X=\"${x:-{a}}\"; cd tools/diagrams; go vet ./..."},
		{".", "X=\"${x:-{a}\"; cd tools/diagrams; echo \"}\"; go vet ./..."},
		{".", "X=\"${x:-${y:-\"; cd tools/diagrams; \"}}\"; go vet ./..."},
		{".", "X=\"${x:-\"}\"}\"; cd tools/diagrams; go vet ./..."},
		{".", "X=\"${x:-'a}b'}\"; cd tools/diagrams; go vet ./..."},
		{".", "X=\"$(echo x # \")\n)\"; go vet ./..."},
		{".", "X=\"$(case a in a) echo \"; cd tools/diagrams; \";; esac)\"; go vet ./..."},
		{".", "X=$'a\\'b'; go vet ./..."},
		{".", "X=$'a\\\\'; cd tools/diagrams; go vet ./..."},
		{".", `X=$'\''; cd tools/diagrams; Y='; go vet ./...; Z='`},
		{".", "X=\"$(cd tools/diagrams && pwd)\"; go vet ./..."},
		{".", "X=\"$(echo \"$(echo \"; cd tools/diagrams; \")\")\"; go vet ./..."},
		{".", "X=\"${ cd tools/diagrams; }\"; go vet ./..."},
		{".", "X=\"$(echo \"; go vet ./..."},
	} {
		f.Add(seed.wd, seed.script)
	}
	f.Fuzz(func(t *testing.T, wd, script string) {
		job := map[string]any{
			"steps": []any{
				map[string]any{"working-directory": wd, "run": script},
			},
		}
		got, problems := workflowCommands(nil, job, "")
		again, problemsAgain := workflowCommands(nil, job, "")
		require.Equal(t, got, again, "resolver is not deterministic")
		require.Equal(t, problems, problemsAgain, "resolver problems are not deterministic")
		require.Empty(t, commandsInDir(got, ""))
		for _, cmd := range got {
			require.NotEmpty(t, cmd.words)
			if cmd.dir == "" {
				continue
			}
			require.Equal(t, path.Clean(cmd.dir), cmd.dir)
			require.False(t, strings.HasPrefix(cmd.dir, "/"))
			require.NotEqual(t, "..", cmd.dir)
			require.False(t, strings.HasPrefix(cmd.dir, "../"))
		}
	})
}
