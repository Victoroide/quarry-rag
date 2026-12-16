package unit

import (
	"fmt"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// wrapperOptionKind says how a wrapper reads one of its options.
type wrapperOptionKind int

const (
	wrapperFlag wrapperOptionKind = iota
	// wrapperValue takes a value, attached to a short option or after "=" in a
	// long one, or else the next word.
	wrapperValue
	// wrapperAttached takes an optional value attached with "=".
	wrapperAttached
	// wrapperDescribe makes the wrapper describe or print something and run no
	// command.
	wrapperDescribe
)

// wrapperSpec holds the options of one wrapper: the union of the GNU and BSD
// versions. A key of one letter is a short option and a longer key is a long
// option, which may be abbreviated.
type wrapperSpec struct {
	options map[string]wrapperOptionKind
	// numeric makes a word of the form -N a flag, as in the obsolete nice -N.
	numeric bool
	// dash makes a lone "-" a flag, as in env -.
	dash bool
}

// wrapperSpecs are the wrappers unwrapCommand follows, as the installed tools
// print them: GNU coreutils env and nice, GNU and BSD time, and the bash
// builtins command and exec.
var wrapperSpecs = map[string]wrapperSpec{
	"time": {options: map[string]wrapperOptionKind{
		"p": wrapperFlag, "a": wrapperFlag, "l": wrapperFlag, "h": wrapperFlag, "v": wrapperFlag, "q": wrapperFlag,
		"V": wrapperDescribe, "o": wrapperValue, "f": wrapperValue,
		"portability": wrapperFlag, "append": wrapperFlag, "verbose": wrapperFlag, "quiet": wrapperFlag,
		"output": wrapperValue, "format": wrapperValue,
		"help": wrapperDescribe, "version": wrapperDescribe,
	}},
	"env": {dash: true, options: map[string]wrapperOptionKind{
		"i": wrapperFlag, "0": wrapperFlag, "v": wrapperFlag,
		"u": wrapperValue, "C": wrapperValue, "S": wrapperValue, "a": wrapperValue, "P": wrapperValue,
		"ignore-environment": wrapperFlag, "null": wrapperFlag, "debug": wrapperFlag, "list-signal-handling": wrapperFlag,
		"block-signal": wrapperAttached, "default-signal": wrapperAttached, "ignore-signal": wrapperAttached,
		"unset": wrapperValue, "chdir": wrapperValue, "split-string": wrapperValue, "argv0": wrapperValue,
		"help": wrapperDescribe, "version": wrapperDescribe,
	}},
	"nice": {numeric: true, options: map[string]wrapperOptionKind{
		"n": wrapperValue, "adjustment": wrapperValue,
		"help": wrapperDescribe, "version": wrapperDescribe,
	}},
	"command": {options: map[string]wrapperOptionKind{
		"p": wrapperFlag, "v": wrapperDescribe, "V": wrapperDescribe,
	}},
	"exec": {options: map[string]wrapperOptionKind{
		"c": wrapperFlag, "l": wrapperFlag, "a": wrapperValue,
	}},
}

// wrapperOption is an option a wrapper read, named by its short letter or its
// full long name.
type wrapperOption struct {
	name  string
	value string
}

// unwrapCommand returns the command that words run once the shell wrappers
// time, env, nice, command and exec, subshell parentheses and a brace group
// are removed, repeating until none is left. It returns no command for words
// that run nothing (command -v, a wrapper alone, a lone "}"), and a problem
// for a wrapper the guard cannot follow: env -S, or an option without its
// value, which come with no command, and a directory other than the
// repository root (env -C, go -C), which comes with the command that runs
// there. sudo, doas, timeout and xargs are not followed, nor is a cd before the
// command. An assignment that may set a make control variable
// (mayNameMakeControlVariable), also one whose name holds an expansion, is a
// problem that comes with the command, unless there is another one.
func unwrapCommand(words []string) (command []string, problem string) {
	command, assigned, problem := unwrapCommandAssignments(words)
	if problem == "" {
		if i := slices.IndexFunc(assigned, mayNameMakeControlVariable); i >= 0 {
			problem = controlVariableProblem(assigned[i])
		}
	}
	return command, problem
}

// unwrapCommandAssignments is unwrapCommand without the problem for a make
// control variable; assigned holds the names of the assignments it removes.
func unwrapCommandAssignments(words []string) (command, assigned []string, problem string) {
	elsewhere := ""
	afterEnv := false
	for {
		words, assigned = dropAssignments(stripSubshell(words), afterEnv, assigned)
		if len(words) == 0 || (len(words) == 1 && words[0] == "}") {
			return nil, assigned, ""
		}
		if words[0] == "go" {
			command, problem = unwrapGoChdir(words)
			if problem == "" {
				problem = elsewhere
			}
			return command, assigned, problem
		}
		name := wrapperName(words[0])
		spec, ok := wrapperSpecs[name]
		if !ok {
			return slices.Clone(words), assigned, elsewhere
		}
		used, rest, problem := readWrapperOptions(spec, words[1:])
		if problem != "" {
			return nil, assigned, problem
		}
		for _, option := range used {
			switch {
			case spec.options[option.name] == wrapperDescribe:
				return nil, assigned, ""
			case name == "env" && (option.name == "S" || option.name == "split-string"):
				return nil, assigned, "splits a string into the command; quote the command directly"
			case name == "env" && (option.name == "C" || option.name == "chdir"):
				problem, readable := chdirProblem(optionSpelling(option.name), option.value)
				if problem != "" && !readable {
					return nil, assigned, problem
				}
				if elsewhere == "" {
					elsewhere = problem
				}
			}
		}
		words, afterEnv = rest, name == "env"
	}
}

// wrapperName returns the name of the command a word runs, so that a wrapper
// is found by its path as well.
func wrapperName(word string) string {
	if word == "" || strings.HasSuffix(word, "/") {
		return ""
	}
	return path.Base(word)
}

func optionSpelling(name string) string {
	if len(name) == 1 {
		return "-" + name
	}
	return "--" + name
}

// chdirProblem returns the problem of a directory option that does not name the
// repository root. The command still runs, in another directory, when readable
// is true; an empty directory is not readable.
func chdirProblem(option, dir string) (problem string, readable bool) {
	switch {
	case dir == "":
		return fmt.Sprintf("option %q needs a value", option), false
	case path.Clean(dir) != ".":
		return fmt.Sprintf("uses another directory (%q)", dir), true
	}
	return "", true
}

// readWrapperOptions reads the options that follow a wrapper and returns them
// with the words that remain. Short options group, a value option takes the
// rest of its word or else the next word, and "--" ends the options. An option
// the spec does not know is a flag. A value option without a value is a
// problem.
func readWrapperOptions(spec wrapperSpec, args []string) (used []wrapperOption, rest []string, problem string) {
	missing := func(name string) string {
		return fmt.Sprintf("option %q needs a value", optionSpelling(name))
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			return used, args[i+1:], ""
		case arg == "-" && spec.dash:
			continue
		case strings.HasPrefix(arg, "--"):
			name, value, hasValue := strings.Cut(arg[2:], "=")
			if full := resolveWrapperLongName(spec.options, name); full != "" {
				name = full
			}
			switch spec.options[name] {
			case wrapperValue:
				switch {
				case hasValue:
				case i+1 < len(args):
					i++
					value = args[i]
				default:
					return nil, nil, missing(name)
				}
				used = append(used, wrapperOption{name: name, value: value})
			case wrapperAttached:
				used = append(used, wrapperOption{name: name, value: value})
			default:
				used = append(used, wrapperOption{name: name})
			}
		case len(arg) > 1 && arg[0] == '-':
			if spec.numeric && isDigits(arg[1:]) {
				continue
			}
			for k := 1; k < len(arg); k++ {
				name := string(arg[k])
				if spec.options[name] != wrapperValue {
					used = append(used, wrapperOption{name: name})
					continue
				}
				value := arg[k+1:]
				if value == "" {
					if i+1 >= len(args) {
						return nil, nil, missing(name)
					}
					i++
					value = args[i]
				}
				used = append(used, wrapperOption{name: name, value: value})
				break
			}
		default:
			return used, args[i:], ""
		}
	}
	return used, nil, ""
}

// resolveWrapperLongName returns the long option that name is, or its only
// completion, and an empty name for an unknown or ambiguous one.
func resolveWrapperLongName(options map[string]wrapperOptionKind, name string) string {
	if name == "" {
		return ""
	}
	if _, ok := options[name]; ok && len(name) > 1 {
		return name
	}
	match := ""
	for option := range options {
		if len(option) < 2 || !strings.HasPrefix(option, name) {
			continue
		}
		if match != "" {
			return ""
		}
		match = option
	}
	return match
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// dropAssignments removes the leading assignments of words and appends their
// names to names. The shell reads NAME=value and NAME+=value; env, when
// afterEnv, reads every word with "=".
func dropAssignments(words []string, afterEnv bool, names []string) (rest, assigned []string) {
	for len(words) > 0 {
		name, ok := makeVariableName(words[0])
		if !ok || (!afterEnv && !isShellAssignment(words[0])) {
			break
		}
		names = append(names, name)
		words = words[1:]
	}
	return words, names
}

// isShellAssignment reports whether the shell reads word, before a command, as
// NAME=value or NAME+=value.
func isShellAssignment(word string) bool {
	name, _, ok := strings.Cut(word, "=")
	return ok && isEnvAssignment(strings.TrimSuffix(name, "+")+"=")
}

// stripSubshell removes the leading "(" characters of a command, a leading "{"
// word and the ")" characters that close the command. A ")" is removed only
// when the command has more of them than "(" characters, so that $(MAKE) and
// $(go list ./...) keep theirs. It returns a new slice.
func stripSubshell(words []string) []string {
	words = slices.Clone(words)
	for changed := true; changed && len(words) > 0; {
		changed = false
		if first := strings.TrimLeft(words[0], "("); first != words[0] {
			words[0], changed = first, true
			if first == "" {
				words = words[1:]
			}
			continue
		}
		if words[0] == "{" {
			words, changed = words[1:], true
			continue
		}
		last := words[len(words)-1]
		surplus := strings.Count(strings.Join(words, " "), ")") - strings.Count(strings.Join(words, " "), "(")
		trailing := len(last) - len(strings.TrimRight(last, ")"))
		if cut := min(trailing, surplus); cut > 0 {
			words[len(words)-1], changed = last[:len(last)-cut], true
			if words[len(words)-1] == "" {
				words = words[:len(words)-1]
			}
		}
	}
	return words
}

// unwrapGoChdir removes go -C dir from a go command. The flag is read only as
// the first flag, as the go command reads it. A directory other than the
// repository root is a problem that comes with the command.
func unwrapGoChdir(words []string) (command []string, problem string) {
	command = slices.Clone(words)
	for len(command) > 1 {
		flag, dir, drop := command[1], "", 0
		switch {
		case flag == "-C" || flag == "--C":
			if len(command) < 3 {
				return nil, fmt.Sprintf("option %q needs a value", flag)
			}
			dir, drop = command[2], 3
		case strings.HasPrefix(flag, "-C="):
			dir, drop = flag[len("-C="):], 2
		case strings.HasPrefix(flag, "--C="):
			dir, drop = flag[len("--C="):], 2
		default:
			return command, problem
		}
		found, readable := chdirProblem("-C", dir)
		if found != "" && !readable {
			return nil, found
		}
		if problem == "" {
			problem = found
		}
		command = append([]string{command[0]}, command[drop:]...)
	}
	return command, problem
}

func TestUnwrapCommand(t *testing.T) {
	tests := []struct {
		name        string
		line        string
		want        string
		wantProblem string
	}{
		// time
		{name: "time", line: "time go test ./...", want: "go test ./..."},
		{name: "time with portable output", line: "time -p go test", want: "go test"},
		{name: "time by path with output file", line: "/usr/bin/time -o out go test", want: "go test"},
		{name: "time with attached long output", line: "time --output=out go test", want: "go test"},
		{name: "time with separate long output", line: "time --output out go test", want: "go test"},
		{name: "time with format", line: "time -f '%e' go test", want: "go test"},
		{name: "time with grouped options", line: "time -ao out go test", want: "go test"},
		{name: "time with abbreviated long option", line: "time --form %e go test", want: "go test"},
		{name: "time after end of options", line: "time -- go test", want: "go test"},
		{name: "time alone", line: "time"},
		{name: "time that prints its version", line: "time --version go test"},
		{name: "time output without a file", line: "time -o", wantProblem: `option "-o" needs a value`},
		// env
		{name: "env", line: "env go test", want: "go test"},
		{name: "env with assignments", line: "env -i PATH=/x GOFLAGS=-mod=mod go test", want: "go test"},
		{name: "env with a lone dash", line: "env - go test", want: "go test"},
		{name: "env unset", line: "env -u GOFLAGS go test", want: "go test"},
		{name: "env unset attached", line: "env -uGOFLAGS go test", want: "go test"},
		{name: "env unset long with equals", line: "env --unset=GOFLAGS go test", want: "go test"},
		{name: "env unset long separate", line: "env --unset GOFLAGS go test", want: "go test"},
		{name: "env unset long abbreviated", line: "env --uns=GOFLAGS go test", want: "go test"},
		{name: "env grouped options", line: "env -iu GOFLAGS go test", want: "go test"},
		{name: "env argv0", line: "env -a name go test", want: "go test"},
		{name: "env block signal without value", line: "env --block-signal go test", want: "go test"},
		{name: "env block signal with value", line: "env --block-signal=INT go test", want: "go test"},
		{name: "env flags", line: "env -0 -v --ignore-environment --null --debug go test", want: "go test"},
		{name: "env after end of options", line: "env -- go test", want: "go test"},
		{name: "env assignment after end of options", line: "env -- FOO=1 go test", want: "go test"},
		{name: "env directory is the root", line: "env -C . go vet", want: "go vet"},
		{name: "env long directory is the root", line: "env --chdir=./ go vet", want: "go vet"},
		{name: "env another directory", line: "env -C tools go vet", want: "go vet", wantProblem: `uses another directory ("tools")`},
		{name: "env long another directory", line: "env --chdir=tools go vet", want: "go vet", wantProblem: "uses another directory"},
		{name: "env empty directory", line: "env -C '' go vet", wantProblem: `option "-C" needs a value`},
		{name: "env split string", line: "env -S 'go test ./...'", wantProblem: "splits a string"},
		{name: "env long split string", line: "env --split-string 'go test ./...'", wantProblem: "splits a string"},
		{name: "env unset without a name", line: "env -u", wantProblem: `option "-u" needs a value`},
		{name: "env long unset without a name", line: "env --unset", wantProblem: `option "--unset" needs a value`},
		{name: "env directory without a value", line: "env -C", wantProblem: `option "-C" needs a value`},
		{name: "env alone", line: "env"},
		{name: "env with only assignments", line: "env FOO=1"},
		{name: "env that prints its version", line: "env --version"},
		// nice
		{name: "nice", line: "nice go test", want: "go test"},
		{name: "nice adjustment", line: "nice -n 5 go test", want: "go test"},
		{name: "nice adjustment attached", line: "nice -n5 go test", want: "go test"},
		{name: "nice negative adjustment", line: "nice -n -5 go test", want: "go test"},
		{name: "nice obsolete adjustment", line: "nice -5 go test", want: "go test"},
		{name: "nice long adjustment", line: "nice --adjustment=5 go test", want: "go test"},
		{name: "nice adjustment without a value", line: "nice -n", wantProblem: `option "-n" needs a value`},
		{name: "nice alone", line: "nice"},
		// command
		{name: "command", line: "command go test", want: "go test"},
		{name: "command with default path", line: "command -p go test", want: "go test"},
		{name: "command that describes", line: "command -v go"},
		{name: "command that describes verbosely", line: "command -V go"},
		{name: "command that describes in a group", line: "command -pv go"},
		{name: "command alone", line: "command"},
		{name: "command with make", line: "command make lint", want: "make lint"},
		// exec
		{name: "exec", line: "exec go test", want: "go test"},
		{name: "exec with name", line: "exec -a name go test", want: "go test"},
		{name: "exec with grouped flags", line: "exec -cl go test", want: "go test"},
		{name: "exec alone", line: "exec"},
		{name: "exec name without a value", line: "exec -a", wantProblem: `option "-a" needs a value`},
		// subshells and brace groups
		{name: "subshell", line: "(go test ./...)", want: "go test ./..."},
		{name: "subshell with spaces", line: "( go test ./... )", want: "go test ./..."},
		{name: "nested subshell", line: "((go test ./...))", want: "go test ./..."},
		{name: "subshell with assignment", line: "(FOO=1 go test ./...)", want: "go test ./..."},
		{name: "subshell with wrapper", line: "(time go test ./...)", want: "go test ./..."},
		{name: "subshell closed on a later command", line: "go test ./...)", want: "go test ./..."},
		{name: "subshell closing by itself", line: ")"},
		{name: "subshell opening by itself", line: "("},
		{name: "brace group", line: "{ go test ./...", want: "go test ./..."},
		{name: "brace group close", line: "}"},
		{name: "brace group in subshell", line: "( { go test ./...", want: "go test ./..."},
		{name: "command substitution is kept", line: "go vet $(go list ./...)", want: "go vet $(go list ./...)"},
		{name: "command substitution in a subshell", line: "(go vet $(go list ./...))", want: "go vet $(go list ./...)"},
		{name: "make variable is kept", line: "$(MAKE) vet", want: "$(MAKE) vet"},
		{name: "make variable alone is kept", line: "$(MAKE)", want: "$(MAKE)"},
		// nesting
		{name: "nested wrappers", line: "time env FOO=1 nice -n 5 command go test ./...", want: "go test ./..."},
		{name: "wrapper by path", line: "/usr/bin/env -i /usr/bin/time go test", want: "go test"},
		{name: "wrapper with make", line: "env $(MAKE) vet", want: "$(MAKE) vet"},
		// go -C
		{name: "go chdir", line: "go -C . test ./...", want: "go test ./..."},
		{name: "go chdir long", line: "go --C . vet ./...", want: "go vet ./..."},
		{name: "go chdir attached", line: "go -C=. vet", want: "go vet"},
		{name: "go chdir long attached", line: "go --C=./ vet", want: "go vet"},
		{name: "go chdir another directory", line: "go -C tools test", want: "go test", wantProblem: `uses another directory ("tools")`},
		{name: "go chdir attached another directory", line: "go -C=tools test", want: "go test", wantProblem: "uses another directory"},
		{name: "another directory under a wrapper", line: "time env -C tools nice go -C . test", want: "go test", wantProblem: "uses another directory"},
		{name: "another directory without a command", line: "env -C tools"},
		{name: "go chdir without a value", line: "go -C", wantProblem: `option "-C" needs a value`},
		{name: "go chdir with an empty value", line: "go -C= test", wantProblem: `option "-C" needs a value`},
		{name: "go chdir under a wrapper", line: "time go -C . test", want: "go test"},
		{name: "go without chdir", line: "go test ./...", want: "go test ./..."},
		{name: "go alone", line: "go", want: "go"},
		// not followed
		{name: "sudo is not followed", line: "sudo go test ./...", want: "sudo go test ./..."},
		{name: "timeout is not followed", line: "timeout 10m go test ./...", want: "timeout 10m go test ./..."},
		{name: "docker is not a wrapper", line: "docker build .", want: "docker build ."},
		{name: "gofmt is not a wrapper", line: "gofmt -l .", want: "gofmt -l ."},
		{name: "a word that only ends like a wrapper", line: "myenv go test", want: "myenv go test"},
		{name: "a directory named like a wrapper", line: "env/ go test", want: "env/ go test"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			commands := gatePatterns(tt.line)
			require.Len(t, commands, 1, "%q is not one command", tt.line)
			got, problem := unwrapCommand(commands[0])
			if tt.wantProblem != "" {
				require.Contains(t, problem, tt.wantProblem)
				if tt.want == "" {
					require.Nil(t, got)
				} else {
					require.Equal(t, gatePatterns(tt.want)[0], got)
				}
				return
			}
			require.Empty(t, problem)
			if tt.want == "" {
				require.Nil(t, got)
				return
			}
			require.Equal(t, gatePatterns(tt.want)[0], got)
			again, problem := unwrapCommand(got)
			require.Empty(t, problem)
			require.Equal(t, got, again, "unwrapping is not idempotent")
		})
	}
}

func TestUnwrapCommandReportsMakeControlVariables(t *testing.T) {
	for _, tt := range []struct {
		line         string
		want         string
		wantVariable string
	}{
		{line: "MAKEFLAGS=-n make vet", want: "make vet", wantVariable: "MAKEFLAGS"},
		{line: "MAKEFLAGS+=-n make vet", want: "make vet", wantVariable: "MAKEFLAGS"},
		{line: "GNUMAKEFLAGS=-n MAKEFLAGS+=-n make vet", want: "make vet", wantVariable: "GNUMAKEFLAGS"},
		{line: "env MAKEFLAGS=-n make vet", want: "make vet", wantVariable: "MAKEFLAGS"},
		{line: "env MAKEFLAGS=-j99999 make vet", want: "make vet", wantVariable: "MAKEFLAGS"},
		{line: "env -i MAKEFLAGS=-n make vet", want: "make vet", wantVariable: "MAKEFLAGS"},
		{line: "env -- MAKEFILES=x.mk make vet", want: "make vet", wantVariable: "MAKEFILES"},
		{line: "env FOO=1 a.b=2 MAKE=true make vet", want: "make vet", wantVariable: "MAKE"},
		{line: "env .SHELLFLAGS=-nc make vet", want: "make vet", wantVariable: ".SHELLFLAGS"},
		{line: "time env SHELL=/bin/true make vet", want: "make vet", wantVariable: "SHELL"},
		{line: "(MAKEFLAGS=-n make vet)", want: "make vet", wantVariable: "MAKEFLAGS"},
		{line: "env $V=-n make vet", want: "make vet", wantVariable: "$V"},
		{line: "env ${V}=-n make vet", want: "make vet", wantVariable: "${V}"},
		{line: "FOO=bar make vet", want: "make vet", wantVariable: ""},
		{line: "FOO+=x make vet", want: "make vet", wantVariable: ""},
		{line: "env a.b=1 make vet", want: "make vet", wantVariable: ""},
		{line: "env -u MAKEFLAGS make vet", want: "make vet", wantVariable: ""},
		{line: "make vet MAKEFLAGS=-n", want: "make vet MAKEFLAGS=-n", wantVariable: ""},
	} {
		t.Run(tt.line, func(t *testing.T) {
			// The words keep the leading assignments that the tokenizer moves out.
			got, problem := unwrapCommand(strings.Fields(tt.line))
			require.Equal(t, strings.Fields(tt.want), got)
			if tt.wantVariable == "" {
				require.Empty(t, problem)
				return
			}
			require.Equal(t, "sets "+tt.wantVariable+", which the guard does not read", problem)
		})
	}
}

func TestUnwrapCommandDoesNotChangeItsInput(t *testing.T) {
	words := []string{"(", "time", "env", "-C", ".", "go", "-C", ".", "test", "./...", ")"}
	before := append([]string(nil), words...)
	got, problem := unwrapCommand(words)
	require.Empty(t, problem)
	require.Equal(t, []string{"go", "test", "./..."}, got)
	require.Equal(t, before, words)
}

func FuzzUnwrapCommand(f *testing.F) {
	for _, seed := range []string{
		"time go test ./...",
		"time -p go test",
		"/usr/bin/time -o out go test",
		"time --output=out go test",
		"time -f '%e' go test",
		"env go test",
		"env -i PATH=/x GOFLAGS=-mod=mod go test",
		"env - go test",
		"env -u GOFLAGS go test",
		"env -uGOFLAGS go test",
		"env --unset=GOFLAGS go test",
		"env --unset GOFLAGS go test",
		"env -iu GOFLAGS go test",
		"env -a name go test",
		"env --block-signal go test",
		"env --block-signal=INT go test",
		"env -- go test",
		"env -C . go vet",
		"env -C tools go vet",
		"env --chdir=tools go vet",
		"env -S 'go test ./...'",
		"env -u",
		"nice go test",
		"nice -n 5 go test",
		"nice -n5 go test",
		"nice -5 go test",
		"nice --adjustment=5 go test",
		"command go test",
		"command -p go test",
		"command -v go",
		"command -V go",
		"exec go test",
		"exec -a name go test",
		"exec -cl go test",
		"exec",
		"(go test ./...)",
		"( go test ./... )",
		"((go test ./...))",
		"{ go test ./...",
		"}",
		"(",
		"time env FOO=1 nice -n 5 command go test ./...",
		"go -C . test ./...",
		"go --C . vet ./...",
		"go -C=. vet",
		"go --C=./ vet",
		"go -C tools test",
		"go -C",
		"go -C . -C . test",
		"go vet $(go list ./...))",
		"sudo go test ./...",
		"timeout 10m go test ./...",
		"env MAKEFLAGS=-n make vet",
		"(MAKEFLAGS=-n make vet)",
		"env .SHELLFLAGS=-nc a.b=1 make vet",
		"MAKEFLAGS+=-n make vet",
		"env $V=-n make vet",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, script string) {
		for _, words := range gatePatterns(script) {
			before := append([]string(nil), words...)
			command, problem := unwrapCommand(words)
			require.Equal(t, before, words, "the input changed")
			again, againProblem := unwrapCommand(words)
			require.Equal(t, command, again, "unwrapping is not deterministic")
			require.Equal(t, problem, againProblem, "unwrapping is not deterministic")
			if problem != "" {
				continue
			}
			if command == nil {
				continue
			}
			require.NotEmpty(t, command)
			next, nextProblem := unwrapCommand(command)
			require.Empty(t, nextProblem)
			require.Equal(t, command, next, "unwrapping is not idempotent")
			require.True(t, isSubshellSubsequence(command, words), "%q is not made of the words of %q", command, words)
		}
	})
}

// isSubshellSubsequence reports whether each word of command is a word of
// words, in order, apart from leading "(" and trailing ")" characters.
func isSubshellSubsequence(command, words []string) bool {
	next := 0
	for _, word := range command {
		found := false
		for ; next < len(words) && !found; next++ {
			found = matchesWithoutParentheses(word, words[next])
		}
		if !found {
			return false
		}
	}
	return true
}

func matchesWithoutParentheses(word, original string) bool {
	leading := len(original) - len(strings.TrimLeft(original, "("))
	trailing := len(original) - len(strings.TrimRight(original, ")"))
	for i := 0; i <= leading; i++ {
		for j := 0; j <= trailing; j++ {
			if i+j <= len(original) && original[i:len(original)-j] == word {
				return true
			}
		}
	}
	return false
}
