package unit

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// makeInvocation is a parsed make command line.
type makeInvocation struct {
	targets  []string
	problems []string
	// noRecipe is the first option that makes make run no recipe, spelled as
	// written.
	noRecipe string
}

type makeOptionKind int

const (
	makeFlag makeOptionKind = iota
	// makeValue takes a value, separate or attached with "=".
	makeValue
	// makeNumber takes an optional number, which may be the next word.
	makeNumber
	// makeAttached takes an optional value attached with "=".
	makeAttached
)

// makeLongOptions are the long options GNU Make 4.4.1 accepts: those of
// make --help and the internal sync-mutex and temp-stdin, which take part in
// abbreviation.
var makeLongOptions = map[string]makeOptionKind{
	"always-make":              makeFlag,
	"assume-new":               makeValue,
	"assume-old":               makeValue,
	"check-symlink-times":      makeFlag,
	"debug":                    makeAttached,
	"directory":                makeValue,
	"dry-run":                  makeFlag,
	"environment-overrides":    makeFlag,
	"eval":                     makeValue,
	"file":                     makeValue,
	"help":                     makeFlag,
	"ignore-errors":            makeFlag,
	"include-dir":              makeValue,
	"jobs":                     makeNumber,
	"jobserver-auth":           makeValue,
	"jobserver-fds":            makeValue,
	"jobserver-style":          makeValue,
	"just-print":               makeFlag,
	"keep-going":               makeFlag,
	"load-average":             makeNumber,
	"makefile":                 makeValue,
	"max-load":                 makeNumber,
	"new-file":                 makeValue,
	"no-builtin-rules":         makeFlag,
	"no-builtin-variables":     makeFlag,
	"no-keep-going":            makeFlag,
	"no-print-directory":       makeFlag,
	"no-silent":                makeFlag,
	"old-file":                 makeValue,
	"output-sync":              makeAttached,
	"print-data-base":          makeFlag,
	"print-directory":          makeFlag,
	"question":                 makeFlag,
	"quiet":                    makeFlag,
	"recon":                    makeFlag,
	"shuffle":                  makeAttached,
	"silent":                   makeFlag,
	"stop":                     makeFlag,
	"sync-mutex":               makeValue,
	"temp-stdin":               makeValue,
	"touch":                    makeFlag,
	"trace":                    makeFlag,
	"version":                  makeFlag,
	"warn-undefined-variables": makeFlag,
	"what-if":                  makeValue,
}

// makeNoRecipeLongOptions are the long options with which make reads or prints
// something instead of running recipes: a dry run, a question, a touch, the
// version and the help. -p and --print-data-base are not among them: they print
// the database and still run the recipes.
var makeNoRecipeLongOptions = []string{"dry-run", "just-print", "recon", "question", "touch", "version", "help"}

// makeNoRecipeShortOptions are the short forms of makeNoRecipeLongOptions:
// -n, -q, -t, -v and -h.
const makeNoRecipeShortOptions = "nqtvh"

// makeShortFlags are the short options of GNU Make 4.4.1 that take no value.
const makeShortFlags = "bdehikmnpqrstvwBLRS"

// makeShortOptions maps the short options that take an argument. The numeric
// ones take the next word only when it is a number; -O takes only an attached
// type.
var makeShortOptions = map[byte]makeOptionKind{
	'C': makeValue, 'f': makeValue, 'I': makeValue, 'o': makeValue, 'W': makeValue, 'E': makeValue,
	'j': makeNumber, 'l': makeNumber,
	'O': makeAttached,
}

// parseMakeArgs reads the arguments that follow make on a command line and
// returns its targets. It follows GNU make: options may appear anywhere before
// "--", short options group, a value-taking option takes the rest of its word
// or else the next word, long options may be abbreviated, and a word with "="
// is a variable assignment. -C must name the repository root and -f the root
// Makefile, because the guard reads no other makefile, and a dry run, a
// question, a touch, the version and the help (-n, -q, -t, -v, -h and their
// long forms) run no recipe; a command line that does any of these or uses an
// option make rejects (an unknown name or letter, or an ambiguous
// abbreviation) is a problem and the line has no targets. -p and
// --print-data-base still run recipes. MAKEFLAGS in the environment or in a
// command-line variable is not read.
func parseMakeArgs(args []string) makeInvocation {
	inv := readMakeArgs(args)
	if inv.noRecipe != "" {
		inv.problems = append(inv.problems, fmt.Sprintf("uses %s, which runs no recipe", inv.noRecipe))
	}
	if len(inv.problems) > 0 {
		inv.targets = nil
	}
	return inv
}

func readMakeArgs(args []string) makeInvocation {
	var inv makeInvocation
	takeOption := func(name, value string) {
		switch name {
		case "C", "directory":
			if path.Clean(value) != "." {
				inv.problems = append(inv.problems, fmt.Sprintf("uses another directory (%q)", value))
			}
		case "f", "file", "makefile":
			if path.Clean(value) != "Makefile" {
				inv.problems = append(inv.problems, fmt.Sprintf("uses another makefile (%q)", value))
			}
		}
	}
	addTarget := func(word string) {
		if !strings.Contains(word, "=") {
			inv.targets = append(inv.targets, word)
		}
	}
	missing := func(name string) {
		inv.problems = append(inv.problems, fmt.Sprintf("option %q needs a value", name))
	}
	runsNothing := func(option string) {
		if inv.noRecipe == "" {
			inv.noRecipe = option
		}
	}
	unknown := func(option string) {
		inv.problems = append(inv.problems, fmt.Sprintf("option %q is unknown", option))
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			for _, word := range args[i+1:] {
				addTarget(word)
			}
			return inv
		case strings.HasPrefix(arg, "--"):
			name, value, hasValue := strings.Cut(arg[2:], "=")
			full, ambiguous := resolveMakeLongName(name)
			if full == "" {
				if ambiguous {
					inv.problems = append(inv.problems, fmt.Sprintf("option %q is ambiguous", "--"+name))
				} else {
					unknown("--" + name)
				}
				continue
			}
			spelled := name
			name = full
			kind := makeLongOptions[full]
			if slices.Contains(makeNoRecipeLongOptions, name) {
				runsNothing("--" + spelled)
			}
			switch {
			case kind == makeValue && hasValue:
				takeOption(name, value)
			case kind == makeValue && i+1 < len(args):
				i++
				takeOption(name, args[i])
			case kind == makeValue:
				missing("--" + name)
			case kind == makeNumber && !hasValue && i+1 < len(args) && isMakeNumber(args[i+1], name == "jobs"):
				i++
			}
		case len(arg) > 1 && arg[0] == '-':
			i = parseMakeShortOptions(args, i, takeOption, missing, runsNothing, unknown)
		default:
			addTarget(arg)
		}
	}
	return inv
}

// parseMakeShortOptions reads the grouped short options of args[i] and returns
// the index of the last word it consumed. A value option ends the group, so in
// -Cn the n is the directory.
func parseMakeShortOptions(args []string, i int, takeOption func(name, value string), missing func(name string), runsNothing, unknown func(option string)) int {
	arg := args[i]
	for k := 1; k < len(arg); k++ {
		if strings.IndexByte(makeNoRecipeShortOptions, arg[k]) >= 0 {
			runsNothing("-" + string(arg[k]))
			continue
		}
		kind, ok := makeShortOptions[arg[k]]
		if !ok {
			if strings.IndexByte(makeShortFlags, arg[k]) < 0 {
				unknown("-" + arg[k:k+1])
			}
			continue
		}
		name := string(arg[k])
		rest := arg[k+1:]
		switch kind {
		case makeValue:
			switch {
			case rest != "":
				takeOption(name, rest)
			case i+1 < len(args):
				i++
				takeOption(name, args[i])
			default:
				missing("-" + name)
			}
		case makeNumber:
			if rest == "" && i+1 < len(args) && isMakeNumber(args[i+1], name == "j") {
				i++
			}
		}
		return i
	}
	return i
}

// resolveMakeLongName resolves a GNU make long option name or unique prefix.
// Exact matches win over prefix matches; two or more prefix matches return
// ("", true) and no match (including an empty name) returns ("", false).
func resolveMakeLongName(name string) (full string, ambiguous bool) {
	if name == "" {
		return "", false
	}
	if _, ok := makeLongOptions[name]; ok {
		return name, false
	}
	match := ""
	for option := range makeLongOptions {
		if !strings.HasPrefix(option, name) {
			continue
		}
		if match != "" {
			return "", true
		}
		match = option
	}
	return match, false
}

// isMakeNumber reports whether make reads word as the number of -j (digits) or
// of -l (digits with at most one dot).
func isMakeNumber(word string, integer bool) bool {
	digits, dots := 0, 0
	for i := 0; i < len(word); i++ {
		switch {
		case word[i] >= '0' && word[i] <= '9':
			digits++
		case word[i] == '.' && !integer:
			dots++
		default:
			return false
		}
	}
	return digits > 0 && dots <= 1
}

// makeTargetCommands returns the commands make runs for target in makefile: the
// commands of its prerequisites that are targets of the makefile, then those
// of its recipe, with each recursive make call replaced by the commands of the
// targets it names. Problems report an unknown target, a target that runs
// itself and a make call that reads another directory or makefile.
func makeTargetCommands(makefile, target string) (commands [][]string, problems []string) {
	return expandMakeTarget(makefile, target, nil)
}

func expandMakeTarget(makefile, target string, running []string) (commands [][]string, problems []string) {
	if slices.Contains(running, target) {
		return nil, []string{fmt.Sprintf("make target %q runs itself", target)}
	}
	prerequisites, recipe, ok := makefileRule(makefile, target)
	if !ok {
		return nil, []string{fmt.Sprintf("unknown make target %q", target)}
	}
	running = append(slices.Clone(running), target)
	expand := func(name string) {
		c, p := expandMakeTarget(makefile, name, running)
		commands = append(commands, c...)
		problems = append(problems, p...)
	}
	for _, prerequisite := range prerequisites {
		if _, _, isTarget := makefileRule(makefile, prerequisite); isTarget {
			expand(prerequisite)
		}
	}
	for _, written := range gatePatterns(recipe) {
		words, problem := unwrapCommand(written)
		if problem != "" {
			// A command that runs in another directory is no command of this
			// module, but a recursive make there cannot be followed.
			if words == nil || isMakeCommand(words) {
				problems = append(problems, fmt.Sprintf("make target %q %s", target, problem))
			}
			continue
		}
		if len(words) == 0 {
			continue
		}
		if !isMakeCommand(words) {
			commands = append(commands, words)
			continue
		}
		inv := parseMakeArgs(words[1:])
		for _, problem := range inv.problems {
			problems = append(problems, fmt.Sprintf("make target %q %s", target, problem))
		}
		for _, name := range inv.targets {
			expand(name)
		}
	}
	return commands, problems
}

// isMakeCommand matches a recursive make call in a recipe.
func isMakeCommand(words []string) bool {
	return len(words) > 0 && (words[0] == "make" || words[0] == "$(MAKE)" || words[0] == "${MAKE}")
}

// makefileRule returns the prerequisites and the recipe of target, with the
// recipe lines of makefileRuleSteps joined by newlines.
func makefileRule(makefile, target string) (prerequisites []string, recipe string, ok bool) {
	prerequisites, steps, ok := makefileRuleSteps(makefile, target)
	return prerequisites, strings.Join(steps, "\n"), ok
}

// makefileRuleSteps returns the prerequisites and the recipe lines of target.
// The lines are the text after ";" on the rule line and the lines that start
// with a tab. Blank lines and comment lines may sit among them, and a line that
// ends with a backslash continues on the next line, whatever it starts with.
func makefileRuleSteps(makefile, target string) (prerequisites, steps []string, ok bool) {
	lines := strings.Split(strings.ReplaceAll(makefile, "\r\n", "\n"), "\n")
	for i, line := range lines {
		rest, ok := strings.CutPrefix(line, target)
		if !ok {
			continue
		}
		rest = strings.TrimLeft(rest, " \t")
		if !strings.HasPrefix(rest, ":") ||
			strings.HasPrefix(rest, ":=") ||
			strings.HasPrefix(rest, "::=") ||
			strings.HasPrefix(rest, ":::=") {
			continue
		}
		rest = strings.TrimPrefix(rest[1:], ":")
		steps = nil
		semicolon, comment := strings.Index(rest, ";"), strings.Index(rest, "#")
		switch {
		case comment >= 0 && (semicolon < 0 || comment < semicolon):
			rest = rest[:comment]
		case semicolon >= 0:
			steps = append(steps, strings.TrimLeft(strings.TrimSpace(rest[semicolon+1:]), "@-+ \t"))
			rest = rest[:semicolon]
		}
		prerequisites = nil
		if !strings.Contains(rest, "=") {
			for _, word := range strings.Fields(rest) {
				if word != "|" {
					prerequisites = append(prerequisites, word)
				}
			}
		}
		continued := len(steps) > 0 && hasOddTrailingBackslashes(steps[len(steps)-1])
		for _, next := range lines[i+1:] {
			trimmed := strings.TrimSpace(next)
			switch {
			case continued:
				steps[len(steps)-1] += "\n" + strings.TrimPrefix(next, "\t")
			case strings.HasPrefix(next, "\t"):
				steps = append(steps, strings.TrimLeft(strings.TrimPrefix(next, "\t"), "@-+ \t"))
			case trimmed == "" || strings.HasPrefix(trimmed, "#"):
				continue
			default:
				return prerequisites, steps, true
			}
			continued = hasOddTrailingBackslashes(steps[len(steps)-1])
		}
		return prerequisites, steps, true
	}
	return nil, nil, false
}

var (
	// makeTargetPrefix matches the targets of a target-specific assignment.
	makeTargetPrefix    = regexp.MustCompile(`^[^:=#]+::?[ \t]*`)
	makeShellDefine     = regexp.MustCompile(`^(?:(?:override|export|private)[ \t]+)*define[ \t]+SHELL\b`)
	makeShellAssignment = regexp.MustCompile(`^(?:(?:override|export|private)[ \t]+)*SHELL[ \t]*(!=|\?=|\+=|:{0,3}=)(.*)$`)
)

// makefileOneShell reports whether make runs each whole recipe in one shell.
func makefileOneShell(makefile string) bool {
	for _, line := range strings.Split(strings.ReplaceAll(makefile, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, "\t") {
			continue
		}
		line = strings.TrimLeft(line, " ")
		if strings.HasPrefix(line, "#") {
			continue
		}
		line, _, _ = strings.Cut(line, "#")
		colon := strings.IndexByte(line, ':')
		if colon < 0 {
			continue
		}
		targets := line[:colon]
		if strings.Contains(targets, "=") {
			continue
		}
		rest := line[colon:]
		if strings.HasPrefix(rest, ":=") || strings.HasPrefix(rest, "::=") || strings.HasPrefix(rest, ":::=") {
			continue
		}
		if slices.Contains(strings.Fields(targets), ".ONESHELL") {
			return true
		}
	}
	return false
}

// makefileShellKnown reports whether every SHELL the makefile assigns is sh or
// bash. Tab-started lines outside a rule can also assign SHELL in GNU make, so
// leading tabs are trimmed along with spaces (failing closed if a recipe line
// begins with a SHELL assignment to another shell).
func makefileShellKnown(makefile string) bool {
	for _, line := range strings.Split(strings.ReplaceAll(makefile, "\r\n", "\n"), "\n") {
		line = strings.TrimLeft(line, " \t")
		if makeShellDefine.MatchString(line) {
			return false
		}
		assignment := makeShellAssignment.FindStringSubmatch(line)
		if assignment == nil {
			assignment = makeShellAssignment.FindStringSubmatch(makeTargetPrefix.ReplaceAllString(line, ""))
		}
		if assignment == nil {
			continue
		}
		operator := assignment[1]
		value, _, _ := strings.Cut(assignment[2], "#")
		if operator != "=" && operator != ":=" && operator != "::=" {
			return false
		}
		switch strings.TrimSpace(value) {
		case "/bin/sh", "sh", "/bin/bash", "bash":
		default:
			return false
		}
	}
	return true
}

// makefileRecipe returns the recipe of target.
func makefileRecipe(makefile, target string) (string, bool) {
	_, recipe, ok := makefileRule(makefile, target)
	return recipe, ok
}

func hasOddTrailingBackslashes(s string) bool {
	n := len(s) - len(strings.TrimRight(s, "\\"))
	return n%2 == 1
}

func TestParseMakeArgs(t *testing.T) {
	tests := []struct {
		name        string
		line        string
		wantTargets []string
		wantProblem string
	}{
		{name: "directory option", line: "make -C . vet", wantTargets: []string{"vet"}},
		{name: "directory attached", line: "make -C./ vet", wantTargets: []string{"vet"}},
		{name: "directory long with equals", line: "make --directory=. vet", wantTargets: []string{"vet"}},
		{name: "directory long separate", line: "make --directory . vet", wantTargets: []string{"vet"}},
		{name: "directory long abbreviation", line: "make --dir=. vet", wantTargets: []string{"vet"}},
		{name: "directory that resolves to the root", line: "make -C tools/.. vet", wantTargets: []string{"vet"}},
		{name: "another directory", line: "make -C tools vet", wantProblem: "another directory"},
		{name: "another directory attached", line: "make -Ctools vet", wantProblem: "another directory"},
		{name: "another directory after the target", line: "make vet --directory=tools", wantProblem: "another directory"},
		{name: "one of two directories is another", line: "make -C . -C tools vet", wantProblem: "another directory"},
		{name: "makefile option", line: "make -f Makefile lint", wantTargets: []string{"lint"}},
		{name: "makefile long", line: "make --file=./Makefile lint", wantTargets: []string{"lint"}},
		{name: "makefile long alias", line: "make --makefile Makefile lint", wantTargets: []string{"lint"}},
		{name: "another makefile", line: "make -f other.mk lint", wantProblem: "another makefile"},
		{name: "makefile from standard input", line: "make -f - lint", wantProblem: "another makefile"},
		{name: "second makefile", line: "make -f Makefile -f other.mk lint", wantProblem: "another makefile"},
		{name: "include old new and what-if files", line: "make -I dir -o file -W file test", wantTargets: []string{"test"}},
		{name: "long forms of file options", line: "make --include-dir dir --old-file=a --assume-old b --what-if c --new-file d --assume-new=e test", wantTargets: []string{"test"}},
		{name: "grouped flags then directory", line: "make -sC . test", wantTargets: []string{"test"}},
		{name: "grouped flags with attached directory", line: "make -skC. test", wantTargets: []string{"test"}},
		{name: "grouped flags with another directory", line: "make -sCtools test", wantProblem: "another directory"},
		{name: "jobs separate", line: "make -j 4 lint", wantTargets: []string{"lint"}},
		{name: "jobs attached", line: "make -j4 lint", wantTargets: []string{"lint"}},
		{name: "jobs long", line: "make --jobs=4 lint", wantTargets: []string{"lint"}},
		{name: "jobs long separate", line: "make --jobs 4 lint", wantTargets: []string{"lint"}},
		{name: "jobs without number", line: "make -j lint", wantTargets: []string{"lint"}},
		{name: "jobs grouped", line: "make -sj 4 lint", wantTargets: []string{"lint"}},
		{name: "jobs followed by a non-number target", line: "make -j 4x lint", wantTargets: []string{"4x", "lint"}},
		{name: "load average", line: "make -l 2.5 lint", wantTargets: []string{"lint"}},
		{name: "load average without number", line: "make -l lint", wantTargets: []string{"lint"}},
		{name: "load average long", line: "make --max-load 2 lint", wantTargets: []string{"lint"}},
		{name: "load average with two dots", line: "make -l 2.5.1 lint", wantTargets: []string{"2.5.1", "lint"}},
		{name: "eval", line: "make -E 'x:=1' vet", wantTargets: []string{"vet"}},
		{name: "eval long", line: "make --eval=x vet", wantTargets: []string{"vet"}},
		{name: "jobserver style", line: "make --jobserver-style=fifo vet", wantTargets: []string{"vet"}},
		{name: "output sync is attached only", line: "make -O vet", wantTargets: []string{"vet"}},
		{name: "output sync with type", line: "make -Otarget vet", wantTargets: []string{"vet"}},
		{name: "output sync long", line: "make --output-sync vet", wantTargets: []string{"vet"}},
		{name: "flags without values", line: "make -s -k --no-print-directory --debug=b vet", wantTargets: []string{"vet"}},
		{name: "assignments", line: "make FOO=1 A:=b vet", wantTargets: []string{"vet"}},
		{name: "assignment with spaces", line: "make 'FOO=a b' vet", wantTargets: []string{"vet"}},
		{name: "options after targets", line: "make vet -j 4 lint", wantTargets: []string{"vet", "lint"}},
		{name: "end of options", line: "make -- vet", wantTargets: []string{"vet"}},
		{name: "dash words after end of options", line: "make -- -x vet FOO=1", wantTargets: []string{"-x", "vet"}},
		{name: "lone dash is a target", line: "make -", wantTargets: []string{"-"}},
		{name: "ambiguous long option", line: "make --j vet", wantProblem: `option "--j" is ambiguous`},
		{name: "question or quiet", line: "make --q vet", wantProblem: `option "--q" is ambiguous`},
		{name: "touch, trace or temp-stdin", line: "make --t vet", wantProblem: `option "--t" is ambiguous`},
		{name: "no-* or new-file", line: "make --n vet", wantProblem: `option "--n" is ambiguous`},
		{name: "jobs or jobserver", line: "make --job 4 vet", wantProblem: `option "--job" is ambiguous`},
		{name: "ambiguous with a value", line: "make --q=1 vet", wantProblem: `option "--q" is ambiguous`},
		{name: "several ambiguous options", line: "make --q --t vet", wantProblem: "option \"--q\" is ambiguous\noption \"--t\" is ambiguous"},
		{name: "unique prefix of an internal option", line: "make --sy=x vet", wantTargets: []string{"vet"}},
		{name: "unique prefix of temp-stdin takes value", line: "make --te vet"},
		{name: "exact name that prefixes others", line: "make --jobs 4 vet", wantTargets: []string{"vet"}},
		{name: "unique abbreviation of quiet", line: "make --qui vet", wantTargets: []string{"vet"}},
		{name: "unique abbreviation of no-print-directory", line: "make --no-p vet", wantTargets: []string{"vet"}},
		{name: "unique abbreviation of file with value", line: "make --fi=Makefile vet", wantTargets: []string{"vet"}},
		{name: "unknown long option", line: "make --nonsense vet", wantProblem: `option "--nonsense" is unknown`},
		{name: "unknown with a value", line: "make --nonsense=1 vet", wantProblem: `option "--nonsense" is unknown`},
		{name: "empty long name", line: "make --=x vet", wantProblem: `option "--" is unknown`},
		{name: "three dashes", line: "make ---x vet", wantProblem: `option "---x" is unknown`},
		{name: "unknown short letter", line: "make -X vet", wantProblem: `option "-X" is unknown`},
		{name: "unknown letter in a group", line: "make -kX vet", wantProblem: `option "-X" is unknown`},
		{name: "unknown letter before a flag in a group", line: "make -Xk vet", wantProblem: `option "-X" is unknown`},
		{name: "several bad options", line: "make --q -X vet", wantProblem: "option \"--q\" is ambiguous\noption \"-X\" is unknown"},
		{name: "unknown short option after end of options is a target", line: "make -- -X vet", wantTargets: []string{"-X", "vet"}},
		{name: "unknown long option after end of options is a target", line: "make -- --nonsense vet", wantTargets: []string{"--nonsense", "vet"}},
		{name: "several targets", line: "make vet lint test", wantTargets: []string{"vet", "lint", "test"}},
		{name: "no target", line: "make"},
		{name: "dry run", line: "make -n vet", wantProblem: "uses -n, which runs no recipe"},
		{name: "dry run long", line: "make --dry-run vet", wantProblem: "uses --dry-run, which runs no recipe"},
		{name: "dry run alias just print", line: "make --just-print vet", wantProblem: "uses --just-print, which runs no recipe"},
		{name: "dry run alias recon", line: "make --recon vet", wantProblem: "uses --recon, which runs no recipe"},
		{name: "dry run abbreviation", line: "make --dry vet", wantProblem: "uses --dry, which runs no recipe"},
		{name: "question", line: "make -q vet", wantProblem: "uses -q, which runs no recipe"},
		{name: "question long", line: "make --question vet", wantProblem: "uses --question, which runs no recipe"},
		{name: "touch", line: "make -t vet", wantProblem: "uses -t, which runs no recipe"},
		{name: "touch long", line: "make --touch vet", wantProblem: "uses --touch, which runs no recipe"},
		{name: "version", line: "make -v vet", wantProblem: "uses -v, which runs no recipe"},
		{name: "version long", line: "make --version vet", wantProblem: "uses --version, which runs no recipe"},
		{name: "help", line: "make -h vet", wantProblem: "uses -h, which runs no recipe"},
		{name: "help long", line: "make --help vet", wantProblem: "uses --help, which runs no recipe"},
		{name: "dry run grouped after a flag", line: "make -kn vet", wantProblem: "uses -n, which runs no recipe"},
		{name: "dry run grouped before a flag", line: "make -nk vet", wantProblem: "uses -n, which runs no recipe"},
		{name: "dry run after the target", line: "make vet -n", wantProblem: "uses -n, which runs no recipe"},
		{name: "dry run with directory", line: "make -n -C . vet", wantProblem: "which runs no recipe"},
		{name: "dry run before directory in a group", line: "make -nC . vet", wantProblem: "which runs no recipe"},
		{name: "first no-recipe option is named", line: "make -t -n vet", wantProblem: "uses -t, which runs no recipe"},
		{name: "directory takes the rest of the group", line: "make -Cn vet", wantProblem: "another directory"},
		{name: "dry run after end of options is a target", line: "make -- -n vet", wantTargets: []string{"-n", "vet"}},
		{name: "print data base still runs recipes", line: "make -p vet", wantTargets: []string{"vet"}},
		{name: "print data base long still runs recipes", line: "make --print-data-base vet", wantTargets: []string{"vet"}},
		{name: "silent still runs recipes", line: "make -s vet", wantTargets: []string{"vet"}},
		{name: "directory without value", line: "make -C", wantProblem: "needs a value"},
		{name: "long option without value", line: "make --file", wantProblem: "needs a value"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			commands := gatePatterns(tt.line)
			require.Len(t, commands, 1)
			got := parseMakeArgs(commands[0][1:])
			require.Equal(t, tt.wantTargets, got.targets)
			if strings.Contains(tt.wantProblem, "runs no recipe") {
				require.Empty(t, got.targets, "a call that runs no recipe credits no target")
			}
			if tt.wantProblem == "" {
				require.Empty(t, got.problems)
				return
			}
			require.Contains(t, strings.Join(got.problems, "\n"), tt.wantProblem)
		})
	}
}

func TestMakeOptionTables(t *testing.T) {
	seen := make(map[byte]bool, len(makeShortFlags))
	for i := 0; i < len(makeShortFlags); i++ {
		b := makeShortFlags[i]
		require.False(t, seen[b], "duplicate short flag -%c in makeShortFlags", b)
		seen[b] = true
		_, ok := makeShortOptions[b]
		require.False(t, ok, "short flag -%c is also in makeShortOptions", b)
	}
	for i := 0; i < len(makeNoRecipeShortOptions); i++ {
		b := makeNoRecipeShortOptions[i]
		require.GreaterOrEqual(t, strings.IndexByte(makeShortFlags, b), 0, "no-recipe short option -%c is missing from makeShortFlags", b)
	}
	for _, name := range makeNoRecipeLongOptions {
		_, ok := makeLongOptions[name]
		require.True(t, ok, "no-recipe long option %q is missing from makeLongOptions", name)
	}
}

func FuzzParseMakeArgs(f *testing.F) {
	for _, seed := range []string{
		"make",
		"make -C . vet",
		"make -sCtools -j 4 lint FOO=1 -- -x",
		"make --directory",
		"make --j --file=Makefile -O -l 2.5.1",
		"make -E",
		"make -- -- =",
		"make -n vet",
		"make -kn vet",
		"make --dry vet",
		"make -p vet",
		"make --q vet",
		"make --nonsense=1 vet",
		"make -kX vet",
		"make --=x",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, line string) {
		for _, words := range gatePatterns(line) {
			if len(words) == 0 {
				continue
			}
			args := words[1:]
			got := parseMakeArgs(args)
			again := parseMakeArgs(args)
			require.Equal(t, got, again, "parser is not deterministic")
			if len(got.problems) > 0 {
				require.Empty(t, got.targets, "a call with problems credits no target")
			}
			for _, target := range got.targets {
				require.NotContains(t, target, "=", "assignment parsed as a target")
				require.Contains(t, args, target, "target is not an argument")
			}
		}
	})
}

func TestMakeTargetCommands(t *testing.T) {
	words := func(command string) []string { return gatePatterns(command)[0] }
	tests := []struct {
		name         string
		makefile     string
		target       string
		wantCommands [][]string
		wantProblem  string
	}{
		{
			name:         "recipe commands",
			makefile:     "vet:\n\tgo vet ./...\n\t@echo done\n",
			target:       "vet",
			wantCommands: [][]string{words("go vet ./..."), words("echo done")},
		},
		{
			name:         "recursive make with option and brace form",
			makefile:     "ci:\n\t$(MAKE) -C . vet\n\t${MAKE} lint\n\tmake test\nvet:\n\tgo vet ./...\nlint:\n\tgolangci-lint run\ntest:\n\tgo test ./...\n",
			target:       "ci",
			wantCommands: [][]string{words("go vet ./..."), words("golangci-lint run"), words("go test ./...")},
		},
		{
			name:         "prerequisites run before the recipe",
			makefile:     "ci: vet lint\n\techo done\nvet:\n\tgo vet ./...\nlint:\n\tgolangci-lint run\n",
			target:       "ci",
			wantCommands: [][]string{words("go vet ./..."), words("golangci-lint run"), words("echo done")},
		},
		{
			name:         "prerequisite comment order-only marker and files",
			makefile:     "ci: vet main.go | lint # note\nvet:\n\tgo vet ./...\nlint:\n\tgolangci-lint run\n",
			target:       "ci",
			wantCommands: [][]string{words("go vet ./..."), words("golangci-lint run")},
		},
		{
			name:         "double colon and inline recipe",
			makefile:     "ci:: vet ; echo inline\n\techo recipe\nvet:\n\tgo vet ./...\n",
			target:       "ci",
			wantCommands: [][]string{words("go vet ./..."), words("echo inline"), words("echo recipe")},
		},
		{
			name:         "target specific variable is not a prerequisite",
			makefile:     "ci: FOO=vet\n\techo done\nvet:\n\tgo vet ./...\n",
			target:       "ci",
			wantCommands: [][]string{words("echo done")},
		},
		{
			name:         "diamond is not a cycle",
			makefile:     "a: b c\nb: d\nc: d\nd:\n\tgo vet ./...\n",
			target:       "a",
			wantCommands: [][]string{words("go vet ./..."), words("go vet ./...")},
		},
		{
			name:         "blank and comment lines between recipe lines",
			makefile:     "ci:\n\t$(MAKE) vet\n\n# note\n\t$(MAKE) lint\nvet:\n\tgo vet ./...\nlint:\n\tgolangci-lint run\n",
			target:       "ci",
			wantCommands: [][]string{words("go vet ./..."), words("golangci-lint run")},
		},
		{
			name:         "continuation line without a tab",
			makefile:     "test:\n\tgo test -race \\\n./... ./.github/scripts/testreport\n",
			target:       "test",
			wantCommands: [][]string{words("go test -race ./... ./.github/scripts/testreport")},
		},
		{
			name:         "recipe stops at the next rule",
			makefile:     "vet:\n\tgo vet ./...\n\nlint:\n\tgolangci-lint run\n",
			target:       "vet",
			wantCommands: [][]string{words("go vet ./...")},
		},
		{
			name:        "cycle",
			makefile:    "a:\n\t$(MAKE) b\nb:\n\t$(MAKE) a\n",
			target:      "a",
			wantProblem: `make target "a" runs itself`,
		},
		{
			name:        "cycle through prerequisites",
			makefile:    "a: b\nb: a\n",
			target:      "a",
			wantProblem: "runs itself",
		},
		{
			name:        "unknown target",
			makefile:    "a:\n\t$(MAKE) missing\n",
			target:      "a",
			wantProblem: `unknown make target "missing"`,
		},
		{
			name:        "unknown quoted target",
			makefile:    "a:\n\techo\n",
			target:      "missing",
			wantProblem: `unknown make target "missing"`,
		},
		{
			name:        "recipe uses another directory",
			makefile:    "a:\n\t$(MAKE) -C tools vet\nvet:\n\tgo vet ./...\n",
			target:      "a",
			wantProblem: "another directory",
		},
		{
			name:         "variable assignment is not a target",
			makefile:     "a:\n\t$(MAKE) FOO=1 vet\nvet:\n\tgo vet ./...\n",
			target:       "a",
			wantCommands: [][]string{words("go vet ./...")},
		},
		{
			name:         "space before the colon",
			makefile:     "vet : lint\n\tgo vet ./...\nlint:\n\tgolangci-lint run\n",
			target:       "vet",
			wantCommands: [][]string{words("golangci-lint run"), words("go vet ./...")},
		},
		{
			name:        "longer target name is not a match",
			makefile:    "vet-all:\n\tgo vet ./...\n",
			target:      "vet",
			wantProblem: `unknown make target "vet"`,
		},
		{
			name:        "grouped assignment of the same name is not a rule",
			makefile:    "vet::=1\n",
			target:      "vet",
			wantProblem: `unknown make target "vet"`,
		},
		{
			name:         "simple variable of the same name is not a rule",
			makefile:     "vet:=1\nvet:\n\tgo vet ./...\n",
			target:       "vet",
			wantCommands: [][]string{words("go vet ./...")},
		},
		{
			name:         "recipe wraps recursive make",
			makefile:     "a:\n\tenv $(MAKE) vet\nvet:\n\tgo vet ./...\n",
			target:       "a",
			wantCommands: [][]string{words("go vet ./...")},
		},
		{
			name:         "recipe commands recursive make",
			makefile:     "a:\n\tcommand make lint\nlint:\n\tgolangci-lint run\n",
			target:       "a",
			wantCommands: [][]string{words("golangci-lint run")},
		},
		{
			name:         "recipe wraps a command",
			makefile:     "test:\n\ttime go test -race ./...\n",
			target:       "test",
			wantCommands: [][]string{words("go test -race ./...")},
		},
		{
			name:         "recipe runs a command in a subshell",
			makefile:     "vet:\n\t(go -C . vet ./...)\n",
			target:       "vet",
			wantCommands: [][]string{words("go vet ./...")},
		},
		{
			name:         "recipe wrapper that runs nothing",
			makefile:     "a:\n\tcommand -v go\n\tgo vet ./...\n",
			target:       "a",
			wantCommands: [][]string{words("go vet ./...")},
		},
		{
			name:        "recipe wrapper changes directory",
			makefile:    "a:\n\tenv -C tools $(MAKE) vet\nvet:\n\tgo vet ./...\n",
			target:      "a",
			wantProblem: `make target "a" uses another directory ("tools")`,
		},
		{
			name:        "recipe make call that runs no recipe",
			makefile:    "a:\n\t$(MAKE) -n vet\nvet:\n\tgo vet ./...\n",
			target:      "a",
			wantProblem: `make target "a" uses -n, which runs no recipe`,
		},
		{
			name:        "recipe make call that runs no recipe behind a wrapper",
			makefile:    "a:\n\tenv $(MAKE) --question vet\nvet:\n\tgo vet ./...\n",
			target:      "a",
			wantProblem: `make target "a" uses --question, which runs no recipe`,
		},
		{
			name:         "recipe make call that prints the database",
			makefile:     "a:\n\t$(MAKE) -p vet\nvet:\n\tgo vet ./...\n",
			target:       "a",
			wantCommands: [][]string{words("go vet ./...")},
		},
		{
			name:         "recipe go command in another directory is no command of this module",
			makefile:     "a:\n\tgo -C tools test ./...\n\tenv -C tools go vet ./...\n\tgo vet ./...\n",
			target:       "a",
			wantCommands: [][]string{words("go vet ./...")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			commands, problems := makeTargetCommands(tt.makefile, tt.target)
			if tt.wantProblem != "" {
				require.Contains(t, strings.Join(problems, "\n"), tt.wantProblem)
				return
			}
			require.Empty(t, problems)
			require.Equal(t, tt.wantCommands, commands)
		})
	}
}
