package unit

import (
	"fmt"
	"math"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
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

// makeFileMarkOptions are the long options that mark a file as old or new.
// GNU Make 4.4.1 then runs no recipe for a file marked old or for its
// prerequisites, and none for a file marked new that has no prerequisites, so
// a call that uses one may skip a gate. -o and -W are their short forms.
var makeFileMarkOptions = []string{"old-file", "assume-old", "what-if", "new-file", "assume-new"}

// makeShortFlags are the short options of GNU Make 4.4.1 that take no value.
const makeShortFlags = "bdehikmnpqrstvwBLRS"

// makeShortOptions maps the short options that take an argument. The numeric
// ones take the next word according to makeTakesNumberWord; -O takes only an
// attached type.
var makeShortOptions = map[byte]makeOptionKind{
	'C': makeValue, 'f': makeValue, 'I': makeValue, 'o': makeValue, 'W': makeValue, 'E': makeValue,
	'j': makeNumber, 'l': makeNumber,
	'O': makeAttached,
}

// makeShortLongNames maps each value-taking short option to its long name so
// option value rules are defined once per long name.
var makeShortLongNames = map[byte]string{
	'C': "directory",
	'f': "file",
	'I': "include-dir",
	'o': "old-file",
	'W': "what-if",
	'E': "eval",
	'j': "jobs",
	'l': "load-average",
	'O': "output-sync",
}

// parseMakeArgs reads the arguments that follow make on a command line and
// returns its targets. It follows GNU Make 4.4.1: options may appear anywhere
// before "--", short options group, a value-taking option takes the rest of
// its word or else the next word, long options may be abbreviated, and a word
// with "=" is a variable assignment. -C must name the repository root and -f
// the root Makefile, because the guard reads no other makefile; a call that
// reads makefile text from an option (--eval, -E or the internal --temp-stdin)
// is refused, because the guard reads no makefile but the root Makefile; a dry
// run, a question, a touch, the version and the help (-n, -q, -t, -v, -h and
// their long forms) run no recipe; a call that marks a file old or new (-o, -W
// and their long forms) may skip recipes, so it is refused whatever file it
// names; a job count above makeMaxJobs may never start, so it is refused although
// make may accept it; a command line that does any of these or uses an option
// or a value make rejects (an unknown name or letter, an ambiguous
// abbreviation, a value given to an option that takes none, an empty value, a
// job count that is not a positive whole number, or an unknown output-sync
// type, debug level or shuffle mode) is a problem and the line has no targets.
// -p and --print-data-base still run recipes. A command-line variable that may
// be a make control variable (mayNameMakeControlVariable), also one whose name
// holds an expansion, is a problem; other variables are ignored.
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
		long := name
		if len(name) == 1 {
			long = makeShortLongNames[name[0]]
		}
		if long == "eval" || long == "temp-stdin" {
			inv.problems = append(inv.problems, fmt.Sprintf("option %q reads makefile text the guard does not read", spelledMakeOption(name)))
			return
		}
		if slices.Contains(makeFileMarkOptions, long) {
			inv.problems = append(inv.problems, fmt.Sprintf("option %q marks %q old or new, so make may skip recipes", spelledMakeOption(name), value))
			return
		}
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
		name, assigns := makeVariableName(word)
		switch {
		case !assigns:
			inv.targets = append(inv.targets, word)
		case mayNameMakeControlVariable(name):
			inv.problems = append(inv.problems, controlVariableProblem(name))
		}
	}
	problem := func(msg string) {
		inv.problems = append(inv.problems, msg)
	}
	missing := func(name string) {
		problem(fmt.Sprintf("option %q needs a value", name))
	}
	runsNothing := func(option string) {
		if inv.noRecipe == "" {
			inv.noRecipe = option
		}
	}
	unknown := func(option string) {
		problem(fmt.Sprintf("option %q is unknown", option))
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
					problem(fmt.Sprintf("option %q is ambiguous", "--"+name))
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
			checkValue := func(val string) bool {
				if p := makeValueProblem("--"+name, name, val); p != "" {
					problem(p)
					return false
				}
				return true
			}
			switch {
			case kind == makeFlag && hasValue:
				problem(fmt.Sprintf("option %q takes no value", "--"+name))
			case kind == makeValue && hasValue:
				if checkValue(value) {
					takeOption(name, value)
				}
			case kind == makeValue && i+1 < len(args):
				i++
				if checkValue(args[i]) {
					takeOption(name, args[i])
				}
			case kind == makeValue:
				missing("--" + name)
			case kind == makeNumber && hasValue:
				checkValue(value)
			case kind == makeNumber && i+1 < len(args) && makeTakesNumberWord(args[i+1], name):
				i++
				checkValue(args[i])
			case kind == makeAttached && hasValue:
				checkValue(value)
			}
		case len(arg) > 1 && arg[0] == '-':
			i = parseMakeShortOptions(args, i, takeOption, problem, runsNothing, unknown)
		default:
			addTarget(arg)
		}
	}
	return inv
}

// makeVariableName returns the name a word assigns: the text before its first
// "=" without the characters of the operator. ok is false for a word without
// "=".
func makeVariableName(word string) (name string, ok bool) {
	name, _, ok = strings.Cut(word, "=")
	if !ok {
		return "", false
	}
	return strings.TrimSpace(strings.TrimRight(strings.TrimSpace(name), ":+?!")), true
}

// isMakeControlVariable reports whether name is a variable GNU make reads to
// choose its options, makefiles, shell or recursive make command: MAKEFLAGS,
// GNUMAKEFLAGS, MFLAGS, MAKEFILES, MAKE, MAKEOVERRIDES and every other name
// starting with MAKE, SHELL, the shell startup names (shellStartupNames), and
// the special variables starting with ".", such as .SHELLFLAGS and
// .RECIPEPREFIX.
func isMakeControlVariable(name string) bool {
	return strings.HasPrefix(name, ".") || strings.HasPrefix(name, "MAKE") ||
		name == "MFLAGS" || name == "GNUMAKEFLAGS" || name == "SHELL" || isShellStartupName(name)
}

// mayNameMakeControlVariable reports whether an assigned name is a make control
// variable or may become one: it holds an expansion, or the ")" or "}" that
// ends one the words split.
func mayNameMakeControlVariable(name string) bool {
	return isMakeControlVariable(name) || strings.ContainsAny(name, "$`)}")
}

// backgroundProblem is the problem of a make call or gate command that a lone
// "&" runs in the background, so that its exit status is lost.
const backgroundProblem = "runs in the background, so its exit status is lost"

func controlVariableProblem(name string) string {
	return fmt.Sprintf("sets %s, which the guard does not read", name)
}

// shellPrefixWords are the keywords, and the builtin builtin, that may stand
// before a command of the same script.
var shellPrefixWords = []string{"!", "{", "if", "then", "elif", "else", "while", "until", "do", "in", "builtin"}

// shellDeclarations are the builtins whose arguments set variables.
var shellDeclarations = []string{"export", "declare", "typeset", "readonly", "local"}

// trimShellPrefix returns words without the prefix words, function headers,
// "name()", "name ()" or "function name", case patterns, and redirections
// before the command.
// The shell reads "(" and ")" as operators, so a header or a pattern may be
// glued to the word that follows it.
func trimShellPrefix(words []string) []string {
	for words = stripSubshell(words); len(words) > 0; words = stripSubshell(words) {
		open := strings.IndexByte(words[0], '(')
		header := strings.Index(words[0], "()")
		pattern := casePatternEnd(words[0])
		switch {
		case isRedirectionWord(words[0]):
			// A redirection may stand before the command name; an operator
			// written alone takes the next word as its target.
			if redirectionTakesNextWord(words[0]) && len(words) > 1 {
				words = words[1:]
			}
			words = words[1:]
		case slices.Contains(shellPrefixWords, words[0]):
			words = words[1:]
		case open > 0 && slices.Contains(shellPrefixWords, words[0][:open]):
			words = cutFirstWord(words, open)
		case header >= 0:
			words = cutFirstWord(words, header+len("()"))
		case words[0] == "function" && len(words) > 1:
			words = words[2:]
		case words[0] == "case":
			// The first arm's pattern ends after "in"; the subject may hold
			// a ")" of its own.
			in := slices.Index(words, "in")
			if in < 0 {
				return nil
			}
			end := slices.IndexFunc(words[in+1:], func(word string) bool { return casePatternEnd(word) >= 0 })
			if end < 0 {
				return nil
			}
			words = words[in+1+end:]
		case pattern >= 0:
			words = cutFirstWord(words, pattern)
		case len(words) > 1 && strings.HasPrefix(words[1], "()"):
			words = cutFirstWord(words[1:], len("()"))
		case len(words) > 1 && strings.HasPrefix(words[1], ")"):
			words = cutFirstWord(words[1:], len(")"))
		case len(words) > 2 && words[1] == "(" && strings.HasPrefix(words[2], ")"):
			words = cutFirstWord(words[2:], len(")"))
		default:
			return words
		}
	}
	return words
}

// isRedirectionWord reports whether word starts with a redirection operator:
// optional digits and then ">" or "<", or bash's "&>".
func isRedirectionWord(word string) bool {
	rest := strings.TrimLeft(word, "0123456789")
	return strings.HasPrefix(rest, ">") || strings.HasPrefix(rest, "<") || strings.HasPrefix(word, "&>")
}

// redirectionOperators are the redirection operators, longest first where one
// starts another.
var redirectionOperators = []string{"&>>", "&>", "<<<", "<<-", "<<", "<>", ">>", ">&", ">|", "<&", ">", "<"}

// redirectionTakesNextWord reports whether the redirection word is an operator
// that its target does not follow in the same word: ">" or "2>>", but not ">f",
// "2>&1" or "<&-".
func redirectionTakesNextWord(word string) bool {
	rest := strings.TrimLeft(word, "0123456789")
	for _, operator := range redirectionOperators {
		if after, ok := strings.CutPrefix(rest, operator); ok {
			return after == ""
		}
	}
	return false
}

// cutFirstWord returns words without the first n bytes of the first word, and
// without that word when nothing is left of it.
func cutFirstWord(words []string, n int) []string {
	if n < len(words[0]) {
		return append([]string{words[0][n:]}, words[1:]...)
	}
	return words[1:]
}

// casePatternEnd returns the index after the ")" that ends a case pattern in
// word, or -1. That ")" closes no "(" of the word, the optional one before a
// pattern aside, so that $(MAKE) ends none.
func casePatternEnd(word string) int {
	depth := 0
	for i := len(word) - len(strings.TrimPrefix(word, "(")); i < len(word); i++ {
		switch word[i] {
		case '(':
			depth++
		case ')':
			if depth == 0 {
				return i + 1
			}
			depth--
		}
	}
	return -1
}

// commandControlVariables returns the variables that cmd sets and that may be
// make control variables (mayNameMakeControlVariable), through a leading
// assignment, an env wrapper, a declaration builtin, read, printf -v, getopts,
// for, select or a ${NAME:=value} expansion, and reports whether cmd runs make.
// Code the guard does not read before make (eval, source, ., alias, a mapfile
// callback, a nameref or a trap that may run before the shell exits) is
// reported as "a variable through" that command. dash reads "&>" as "&" and a
// redirection, so the words from an "&>" word on are read as a command too.
func commandControlVariables(cmd shellCommand) (names []string, runsMake bool) {
	var assigned []string
	for _, word := range cmd.assigns {
		name, _ := makeVariableName(word)
		assigned = append(assigned, name)
	}
	command, wrapped, _ := unwrapCommandAssignments(trimShellPrefix(cmd.words))
	assigned = append(assigned, wrapped...)
	for _, word := range slices.Concat(cmd.assigns, cmd.words) {
		for _, match := range assignedExpansion.FindAllStringSubmatch(word, -1) {
			assigned = append(assigned, match[1])
		}
	}
	assigned = append(assigned, namedSettings(command)...)
	for _, word := range slices.Concat(cmd.assigns, cmd.words) {
		if indirectAssignedExpansion.MatchString(word) {
			// The name it assigns is the value of a variable, which the guard
			// does not read.
			names = append(names, fmt.Sprintf("a variable through %q", "${!...}"))
			break
		}
	}
	if len(command) > 0 && slices.Contains(shellDeclarations, command[0]) {
		for _, word := range command[1:] {
			name, ok := makeVariableName(word)
			if !ok {
				name = word
			}
			// An option or a redirection is no variable name; an expansion
			// may be one.
			if isEnvAssignment(name+"=") || strings.ContainsAny(name, "$`") {
				assigned = append(assigned, name)
			}
		}
	}
	for _, name := range assigned {
		if mayNameMakeControlVariable(name) {
			names = append(names, name)
		}
	}
	if through := indirectSetting(command); through != "" {
		names = append(names, fmt.Sprintf("a variable through %q", through))
	}
	// dash reads "&>" as a background "&" and a redirection, so the words from
	// there on are a command of their own.
	if k := slices.IndexFunc(cmd.words[min(1, len(cmd.words)):], func(word string) bool {
		return strings.HasPrefix(word, "&>")
	}); k >= 0 {
		more, runs := commandControlVariables(shellCommand{words: cmd.words[k+1:]})
		names = append(names, more...)
		runsMake = runsMake || runs
	}
	return names, runsMake || isMakeCommand(command)
}

// assignedExpansion matches the ${NAME=value} and ${NAME:=value} expansions,
// which assign value to NAME.
var assignedExpansion = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*):?=`)

// indirectAssignedExpansion matches the ${!NAME=value} and ${!NAME:=value}
// expansions, which assign value to the variable that NAME names; NAME may be a
// positional parameter or have a subscript. ${!NAME}, ${!NAME:-value} and
// ${!NAME[@]} assign nothing.
var indirectAssignedExpansion = regexp.MustCompile(`\$\{![A-Za-z0-9_]+(\[[^\]]*\])?:?=`)

// indirectSetting returns the command through which command runs shell code
// that the guard does not read, with its option where one decides it (a
// nameref, a mapfile callback), or "". A trap counts only when it may run
// before the shell exits.
func indirectSetting(command []string) string {
	if len(command) == 0 {
		return ""
	}
	switch command[0] {
	case "eval", "source", ".":
		return command[0]
	case "trap":
		if trapRunsBeforeExit(command[1:]) {
			return "trap"
		}
		return ""
	case "declare", "typeset", "local":
		for _, word := range command[1:] {
			if word == "--" || !strings.HasPrefix(word, "-") {
				break
			}
			if strings.Contains(word, "n") {
				return command[0] + " -n"
			}
		}
		return ""
	case "mapfile", "readarray":
		if runsCodeArgs(command) {
			return command[0] + " -C"
		}
		return ""
	}
	if runsCodeArgs(command) {
		return command[0]
	}
	return ""
}

// trapRunsBeforeExit reports whether the arguments of trap set an action that
// may run before the shell exits: an action other than "" or "-" for a
// condition other than EXIT or 0, such as a signal, DEBUG or ERR.
func trapRunsBeforeExit(args []string) bool {
	for len(args) > 0 && strings.HasPrefix(args[0], "-") && args[0] != "-" {
		option := args[0]
		args = args[1:]
		if option == "--" {
			break
		}
	}
	if len(args) < 2 || args[0] == "" || args[0] == "-" {
		return false
	}
	return slices.ContainsFunc(args[1:], func(condition string) bool {
		upper := strings.ToUpper(condition)
		return upper != "EXIT" && upper != "SIGEXIT" && upper != "0"
	})
}

// readValueOptions are the letters of the read options that take a value.
const readValueOptions = "adinNptu"

// namedSettings returns the names that read, printf -v, getopts, for and select
// set. The values of the read options a, d, i, n, N, p, t and u and every
// redirection with its target are no names; read -a stores an array, which no
// shell exports, so its array name is skipped too. A name ends at a redirection
// glued to it, as in "read NAME<file".
func namedSettings(command []string) []string {
	if len(command) < 2 {
		return nil
	}
	var names []string
	switch command[0] {
	case "for", "select":
		if !strings.HasPrefix(command[1], "(") {
			names = append(names, command[1])
		}
	case "getopts":
		operands := command[1:]
		if operands[0] == "--" {
			operands = operands[1:]
		}
		if len(operands) > 1 {
			names = append(names, operands[1])
		}
	case "printf":
		for i := 1; i < len(command); i++ {
			word := command[i]
			if word == "--" || !strings.HasPrefix(word, "-") {
				break
			}
			if name, ok := strings.CutPrefix(word, "-v"); ok {
				if name == "" && i+1 < len(command) {
					name = command[i+1]
				}
				names = append(names, name)
				break
			}
		}
	case "read":
		options := true
		for i := 1; i < len(command); i++ {
			word := command[i]
			switch {
			case isRedirectionWord(word):
				if redirectionTakesNextWord(word) {
					i++
				}
			case options && word == "--":
				options = false
			case options && len(word) > 1 && word[0] == '-':
				if k := strings.IndexAny(word[1:], readValueOptions); k >= 0 && k+2 == len(word) {
					// The value is the next word.
					i++
				}
			default:
				options = false
				names = append(names, word)
			}
		}
	}
	// A redirection glued to a name ends it.
	for i, name := range names {
		if end := strings.IndexAny(name, "<>&"); end >= 0 {
			names[i] = name[:end]
		}
	}
	return names
}

// controlSetting is a make control variable and the first command of a script
// that sets it.
type controlSetting struct {
	name, command string
}

// scriptControlVariables returns each make control variable that a command of
// a script sets, and reports whether one of the commands runs make.
func scriptControlVariables(cmds []shellCommand) (settings []controlSetting, runsMake bool) {
	for _, cmd := range cmds {
		names, runs := commandControlVariables(cmd)
		runsMake = runsMake || runs
		for _, name := range names {
			if slices.ContainsFunc(settings, func(set controlSetting) bool { return set.name == name }) {
				continue
			}
			command := strings.Join(append(slices.Clone(cmd.assigns), cmd.words...), " ")
			settings = append(settings, controlSetting{name: name, command: command})
		}
	}
	return settings, runsMake
}

// spelledMakeOption returns the option named name, one letter or a long name,
// as it appears on a command line.
func spelledMakeOption(name string) string {
	if len(name) == 1 {
		return "-" + name
	}
	return "--" + name
}

// parseMakeShortOptions reads the grouped short options of args[i] and returns
// the index of the last word it consumed. A value option ends the group, so in
// -Cn the n is the directory.
func parseMakeShortOptions(args []string, i int, takeOption func(name, value string), problem, runsNothing, unknown func(string)) int {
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
		longName := makeShortLongNames[arg[k]]
		spelled := "-" + name
		rest := arg[k+1:]
		checkValue := func(val string) bool {
			if p := makeValueProblem(spelled, longName, val); p != "" {
				problem(p)
				return false
			}
			return true
		}
		switch kind {
		case makeValue:
			switch {
			case rest != "":
				if checkValue(rest) {
					takeOption(name, rest)
				}
			case i+1 < len(args):
				i++
				if checkValue(args[i]) {
					takeOption(name, args[i])
				}
			default:
				problem(fmt.Sprintf("option %q needs a value", spelled))
			}
		case makeNumber:
			switch {
			case rest != "":
				checkValue(rest)
			case i+1 < len(args) && makeTakesNumberWord(args[i+1], longName):
				i++
				checkValue(args[i])
			}
		case makeAttached:
			if rest != "" {
				checkValue(rest)
			}
		}
		return i
	}
	return i
}

// makeValueProblem returns the problem GNU Make 4.4.1 reports for value
// given to the option with the long name, spelled as written, or "".
func makeValueProblem(spelled, name, value string) string {
	switch name {
	case "jobs":
		if !isMakeJobs(value) {
			return fmt.Sprintf("option %q needs a positive whole number", spelled)
		}
		if makeJobsAbove(value, makeMaxJobs) {
			return fmt.Sprintf("option %q asks for more than %d jobs", spelled, makeMaxJobs)
		}
		return ""
	case "load-average", "max-load":
		return ""
	case "output-sync":
		if value == "" {
			return fmt.Sprintf("option %q needs a non-empty value", spelled)
		}
		switch value {
		case "none", "line", "target", "recurse":
			return ""
		default:
			return fmt.Sprintf("option %q has an unknown type %q", spelled, value)
		}
	case "debug":
		if value == "" {
			return fmt.Sprintf("option %q needs a non-empty value", spelled)
		}
		if rejected := makeDebugProblem(value); rejected != "" {
			return fmt.Sprintf("option %q has an unknown level %q", spelled, rejected)
		}
		return ""
	case "shuffle":
		if value == "" {
			return fmt.Sprintf("option %q needs a non-empty value", spelled)
		}
		if !isMakeShuffle(value) {
			return fmt.Sprintf("option %q has an unknown mode %q", spelled, value)
		}
		return ""
	default:
		if value == "" {
			return fmt.Sprintf("option %q needs a non-empty value", spelled)
		}
		return ""
	}
}

// makeMaxJobs is the largest job count the guard credits. GNU Make 4.4.1
// writes a job server token for each extra job into a pipe before it runs a
// recipe and blocks when the pipe is full, so counts above the pipe capacity
// plus one never start (65,537 with a 64 KiB pipe, 8,193 when the kernel
// shrinks new pipes for a user with many open). Counts past 32 bits wrap.
// The bound stays below those limits and above any count a gate needs.
const makeMaxJobs = 1024

// makeJobsAbove reports whether an accepted job count (see isMakeJobs) is
// larger than limit. It compares digits, so counts of any length are safe.
func makeJobsAbove(value string, limit int) bool {
	digits := strings.TrimLeft(strings.TrimPrefix(value, "+"), "0")
	if len(digits) > len(strconv.Itoa(limit)) {
		return true
	}
	if digits == "" {
		return false
	}
	count, err := strconv.Atoi(digits)
	return err != nil || count > limit
}

// isMakeJobs reports whether value is an accepted GNU Make 4.4.1 job count:
// an optional leading "+" followed by one or more ASCII digits with at least
// one non-zero digit. Negative values are rejected because make either hangs
// or wraps them to an unsigned integer. Accepted counts above makeMaxJobs are
// refused by makeValueProblem.
func isMakeJobs(value string) bool {
	s := strings.TrimPrefix(value, "+")
	if s == "" {
		return false
	}
	nonZero := false
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
		if s[i] != '0' {
			nonZero = true
		}
	}
	return nonZero
}

// makeDebugProblem checks a non-empty --debug value against GNU Make 4.4.1's
// comma- or space-separated level list and returns the suffix starting at the
// first rejected item, or "".
func makeDebugProblem(value string) string {
	for rest := value; rest != ""; {
		first := rest[0]
		if first >= 'A' && first <= 'Z' {
			first += 'a' - 'A'
		}
		if strings.IndexByte("abijmnpvw", first) < 0 {
			return rest
		}
		sep := strings.IndexAny(rest, ", ")
		if sep < 0 {
			return ""
		}
		rest = rest[sep+1:]
	}
	return ""
}

// isMakeShuffle reports whether value is an accepted GNU Make 4.4.1 --shuffle
// mode: random, reverse, none, identity (any case) or a signed whole number.
func isMakeShuffle(value string) bool {
	switch strings.ToLower(value) {
	case "random", "reverse", "none", "identity":
		return true
	}
	s := value
	if s != "" && (s[0] == '+' || s[0] == '-') {
		s = s[1:]
	}
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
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

// makeTakesNumberWord reports whether GNU Make 4.4.1 consumes word as the
// separate argument of the numeric option named name. Measured against GNU
// Make 4.4.1: "jobs" takes the next word when every byte is an ASCII digit
// (including an empty word, which make then rejects as non-positive);
// "load-average" and "max-load" take the next word when it starts with an
// ASCII digit or ".".
func makeTakesNumberWord(word, name string) bool {
	if name == "jobs" {
		for i := 0; i < len(word); i++ {
			if word[i] < '0' || word[i] > '9' {
				return false
			}
		}
		return true
	}
	return word != "" && (word[0] == '.' || (word[0] >= '0' && word[0] <= '9'))
}

// makeTargetCommands returns the commands make runs for target in makefile: the
// commands of its prerequisites that are targets of the makefile, then those
// of its recipe, with each recursive make call replaced by the commands of the
// targets it names. Problems report an unknown target, a target that runs
// itself, a make call that reads another directory or makefile, a recursive
// make call that runs in the background, whose exit status is lost, and a make
// control variable set by a recipe or by the makefile. A recipe that sets one
// has no commands, and neither has any target of a makefile that sets one. A
// recipe command that runs in the background is left out of the commands. A
// makefile whose shell makefileShellKnown cannot vouch for is a problem, led by
// the shell, and none of its commands is returned; a control variable that also
// makes the shell unknown is reported once, as the control variable.
func makeTargetCommands(makefile, target string) (commands [][]string, problems []string) {
	commands, problems = expandMakeTarget(makefile, target, nil)
	if name, found := makefileControlAssignment(makefile); found {
		return nil, append(problems, "the Makefile "+controlVariableProblem(name))
	}
	if !makefileShellKnown(makefile) {
		return nil, append([]string{"the Makefile's shell may run other code first or nothing at all"}, problems...)
	}
	return commands, problems
}

func expandMakeTarget(makefile, target string, running []string) (commands [][]string, problems []string) {
	if slices.Contains(running, target) {
		return nil, []string{fmt.Sprintf("make target %q runs itself", target)}
	}
	prerequisites, recipe, ok := makefileRule(makefile, target)
	if !ok {
		return nil, []string{fmt.Sprintf("unknown make target %q", target)}
	}
	if makefileRuleAmbiguous(makefile, target) {
		return nil, []string{fmt.Sprintf("make target %q may run a recipe from another rule", target)}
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
	recipeStart := len(commands)
	recipeCommands := tokenizeShellCommands(recipe)
	settings, _ := scriptControlVariables(recipeCommands)
	for _, set := range settings {
		problems = append(problems, fmt.Sprintf("make target %q %s", target, controlVariableProblem(set.name)))
	}
	for i, cmd := range recipeCommands {
		written := cmd.words
		if len(written) == 0 {
			continue
		}
		words, _, problem := unwrapCommandAssignments(written)
		if andOrListBackgrounded(recipeCommands, i) {
			if isMakeCommand(words) {
				problems = append(problems, fmt.Sprintf("make target %q runs %q, which %s", target, strings.Join(written, " "), backgroundProblem))
			}
			continue
		}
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
	if len(settings) > 0 {
		commands = commands[:recipeStart]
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

// makefileLine is one logical makefile line. GNU make joins a line that ends
// in an odd run of backslashes with the next one, replacing the backslash, the
// newline and the next line's leading blanks with one space; first and last are
// the physical lines it spans.
type makefileLine struct {
	text        string
	first, last int
}

func makefilePhysicalLines(makefile string) []string {
	return strings.Split(strings.ReplaceAll(makefile, "\r\n", "\n"), "\n")
}

// makefileLines returns the logical lines of makefile, with "\r\n" read as a
// newline.
func makefileLines(makefile string) []makefileLine {
	physical := makefilePhysicalLines(makefile)
	var lines []makefileLine
	for i := 0; i < len(physical); i++ {
		line := makefileLine{text: physical[i], first: i}
		for hasOddTrailingBackslashes(line.text) && i+1 < len(physical) {
			i++
			head := strings.TrimRight(strings.TrimSuffix(line.text, `\`), " \t")
			line.text = head + " " + strings.TrimLeft(physical[i], " \t")
		}
		line.last = i
		lines = append(lines, line)
	}
	return lines
}

// isMakeComment reports whether line is a comment to make. A tab-started "#"
// line can be part of a recipe, where make still expands it.
func isMakeComment(line string) bool {
	return !strings.HasPrefix(line, "\t") && strings.HasPrefix(strings.TrimLeft(line, " "), "#")
}

// makefileEvaluates reports whether line calls eval, which can add any line to
// the makefile.
func makefileEvaluates(line string) bool {
	return !isMakeComment(line) && (strings.Contains(line, "$(eval") || strings.Contains(line, "${eval"))
}

// makefileHidesLines reports whether makefile adds lines that the scans never
// see, through an include directive or an eval call.
func makefileHidesLines(makefile string) bool {
	for _, line := range makefileLines(makefile) {
		if makefileInclude.MatchString(line.text) || makefileEvaluates(line.text) {
			return true
		}
	}
	return false
}

// maskMakeReferences replaces what is inside each variable reference of line
// with "_", keeping the length, so that a ":", "=", ";" or "#" of a reference
// does not read as one of the line.
func maskMakeReferences(line string) string {
	masked := []byte(line)
	var closers []byte
	closer := func(opener byte) byte {
		if opener == '(' {
			return ')'
		}
		return '}'
	}
	for i := 0; i < len(line); i++ {
		c := line[i]
		var next byte
		if i+1 < len(line) {
			next = line[i+1]
		}
		switch {
		case c == '$' && (next == '$' || next == '(' || next == '{'):
			if len(closers) > 0 {
				masked[i], masked[i+1] = '_', '_'
			}
			if next != '$' {
				closers = append(closers, closer(next))
			}
			i++
		case len(closers) == 0:
		case c == closers[len(closers)-1]:
			closers = closers[:len(closers)-1]
			if len(closers) > 0 {
				masked[i] = '_'
			}
		default:
			if c == '(' || c == '{' {
				closers = append(closers, closer(c))
			}
			masked[i] = '_'
		}
	}
	return string(masked)
}

// makefileRuleColon returns the index of the colon that ends the target list of
// a line masked by maskMakeReferences. ok is false when there is none, when it
// starts an assignment, or when an assignment comes before it.
func makefileRuleColon(masked string) (colon int, ok bool) {
	head, _, _ := strings.Cut(masked, "#")
	colon = strings.IndexByte(head, ':')
	if colon < 0 || strings.Contains(head[:colon], "=") {
		return 0, false
	}
	rest := head[colon:]
	if strings.HasPrefix(rest, ":=") || strings.HasPrefix(rest, "::=") || strings.HasPrefix(rest, ":::=") {
		return 0, false
	}
	return colon, true
}

// makefileRuleLine is a rule line: the words of its target list, its
// prerequisites and its recipe lines.
type makefileRuleLine struct {
	targets       []string
	prerequisites []string
	steps         []string
}

// makefileRuleParts reads text as a rule line: colon is the index of its
// target colon, start and end bound its prerequisites, and recipe is the index
// of a ";" that starts a recipe, or -1. ok is false for a tab-started line, a
// line with no target colon, and a target-specific assignment.
func makefileRuleParts(text string) (colon, start, end, recipe int, ok bool) {
	if strings.HasPrefix(text, "\t") {
		return 0, 0, 0, 0, false
	}
	masked := maskMakeReferences(text)
	colon, ok = makefileRuleColon(masked)
	if !ok {
		return 0, 0, 0, 0, false
	}
	start = colon + 1
	if start < len(masked) && masked[start] == ':' {
		start++
	}
	end, recipe = len(masked), -1
	semicolon, comment := strings.Index(masked[start:], ";"), strings.Index(masked[start:], "#")
	switch {
	case comment >= 0 && (semicolon < 0 || comment < semicolon):
		end = start + comment
	case semicolon >= 0:
		end = start + semicolon
		recipe = end
	}
	if strings.Contains(masked[start:end], "=") {
		return 0, 0, 0, 0, false
	}
	return colon, start, end, recipe, true
}

// makeDirectives are the words that start a directive line, which ends a rule
// even when it holds a colon.
var makeDirectives = []string{"ifeq", "ifneq", "ifdef", "ifndef", "else", "endif",
	"define", "endef", "export", "unexport", "override", "private", "undefine",
	"vpath", "include", "-include", "sinclude", "load", "-load"}

// makefileTextLines returns the logical lines that make reads as makefile
// text, leaving out blank lines, comment lines and recipe lines. A tab-started
// line is a recipe line when the last other line was a rule line; a directive
// or any other line ends the rule. Make keeps a rule open across conditionals,
// define and override lines; this reader does not, which only reads more lines
// as text.
func makefileTextLines(makefile string) []makefileLine {
	var lines []makefileLine
	inRule := false
	for _, line := range makefileLines(makefile) {
		tab := strings.HasPrefix(line.text, "\t")
		switch {
		case tab && inRule, strings.TrimSpace(line.text) == "", isMakeComment(line.text):
			continue
		case !tab:
			_, _, _, _, rule := makefileRuleParts(line.text)
			inRule = rule && !slices.Contains(makeDirectives, strings.Fields(line.text)[0])
		}
		lines = append(lines, line)
	}
	return lines
}

// makefileRuleLines returns the rule lines of makefile. A line that assigns a
// variable for its targets only is not one.
func makefileRuleLines(makefile string) []makefileRuleLine {
	physical := makefilePhysicalLines(makefile)
	var rules []makefileRuleLine
	for _, line := range makefileLines(makefile) {
		colon, start, end, recipe, ok := makefileRuleParts(line.text)
		if !ok {
			continue
		}
		rule := makefileRuleLine{targets: strings.Fields(line.text[:colon])}
		for _, word := range strings.Fields(line.text[start:end]) {
			if word != "|" {
				rule.prerequisites = append(rule.prerequisites, word)
			}
		}
		next := line.last + 1
		if recipe >= 0 {
			// The recipe starts on the physical line that holds this ";".
			skip := strings.Count(line.text[:recipe], ";")
			for i := line.first; i <= line.last; i++ {
				parts := strings.SplitN(physical[i], ";", skip+2)
				if len(parts) == skip+2 {
					rule.steps = append(rule.steps, strings.TrimLeft(strings.TrimSpace(parts[skip+1]), "@-+ \t"))
					next = i + 1
					break
				}
				skip -= len(parts) - 1
			}
		}
		rule.steps = appendMakeRecipe(rule.steps, physical[next:])
		rules = append(rules, rule)
	}
	return rules
}

// appendMakeRecipe appends to steps the recipe lines at the start of lines.
// Blank lines and comment lines may sit among them, a comment that ends with a
// backslash takes the next line with it, and a recipe line that ends with a
// backslash continues on the next line, whatever it starts with.
func appendMakeRecipe(steps, lines []string) []string {
	continued := len(steps) > 0 && hasOddTrailingBackslashes(steps[len(steps)-1])
	comment := false
	for _, next := range lines {
		trimmed := strings.TrimSpace(next)
		switch {
		case comment:
			comment = hasOddTrailingBackslashes(next)
			continue
		case continued:
			steps[len(steps)-1] += "\n" + strings.TrimPrefix(next, "\t")
		case strings.HasPrefix(next, "\t"):
			steps = append(steps, strings.TrimLeft(strings.TrimPrefix(next, "\t"), "@-+ \t"))
		case trimmed == "" || strings.HasPrefix(trimmed, "#"):
			comment = trimmed != "" && hasOddTrailingBackslashes(next)
			continue
		default:
			return steps
		}
		continued = hasOddTrailingBackslashes(steps[len(steps)-1])
	}
	return steps
}

// makefileRuleSteps returns the prerequisites and the recipe lines of target.
// The prerequisites are those of every rule line that names it, in order, and
// the recipe is that of the first one that has a recipe: the text after ";" on
// the rule line and the lines that start with a tab.
func makefileRuleSteps(makefile, target string) (prerequisites, steps []string, ok bool) {
	for _, rule := range makefileRuleLines(makefile) {
		if !slices.Contains(rule.targets, target) {
			continue
		}
		ok = true
		for _, prerequisite := range rule.prerequisites {
			if !slices.Contains(prerequisites, prerequisite) {
				prerequisites = append(prerequisites, prerequisite)
			}
		}
		if steps == nil {
			steps = rule.steps
		}
	}
	return prerequisites, steps, ok
}

// makefileRuleAmbiguous reports whether make may run another recipe for target
// than the one makefileRuleSteps returns: a later rule line with a recipe also
// names target, a rule line with a recipe has a variable reference in its
// target list, or the makefile includes other makefiles or calls eval. GNU make
// runs the last recipe given for a target.
func makefileRuleAmbiguous(makefile, target string) bool {
	if makefileHidesLines(makefile) {
		return true
	}
	recipes := 0
	for _, rule := range makefileRuleLines(makefile) {
		if rule.steps == nil {
			continue
		}
		if slices.ContainsFunc(rule.targets, func(word string) bool { return strings.Contains(word, "$") }) {
			return true
		}
		if slices.Contains(rule.targets, target) {
			recipes++
		}
	}
	return recipes > 1
}

var (
	// makeTargetPrefix matches the targets of a target-specific assignment.
	makeTargetPrefix = regexp.MustCompile(`^[^:=#]+::?[ \t]*`)
	// makeDefine matches a define directive; group 1 is the variable name with
	// any assignment operator.
	makeDefine = regexp.MustCompile(`^(?:(?:override|export|private|unexport)[ \t]+)*define[ \t]+([^#]+)`)
	// makeAssignment matches a variable assignment, with optional override,
	// export, private or unexport words; group 1 is the variable name, group 2
	// the operator and group 3 the value.
	makeAssignment  = regexp.MustCompile(`^(?:(?:override|export|private|unexport)[ \t]+)*([^:#=\s][^:#=]*?)[ \t]*(!=|\?=|\+=|:{0,3}=)(.*)$`)
	makefileInclude = regexp.MustCompile(`^[ \t]*(?:-include|sinclude|include)[ \t]`)
)

// makefileOneShell reports whether make runs each whole recipe in one shell. A
// target list that holds a variable reference, or an eval call, counts as
// declaring it.
func makefileOneShell(makefile string) bool {
	for _, line := range makefileLines(makefile) {
		if makefileEvaluates(line.text) {
			return true
		}
		if strings.HasPrefix(line.text, "\t") || isMakeComment(line.text) {
			continue
		}
		text := strings.TrimLeft(line.text, " ")
		colon, ok := makefileRuleColon(maskMakeReferences(text))
		if !ok {
			continue
		}
		targets := text[:colon]
		if strings.Contains(targets, "$") || slices.Contains(strings.Fields(targets), ".ONESHELL") {
			return true
		}
	}
	return false
}

// makeLineAssignment returns the variable assignment on line, also a
// target-specific one. It matches the line with its references masked, so that
// the ":" or "=" of a reference does not end a name; a computed name keeps its
// "$", and the operator and the value are those of line.
func makeLineAssignment(line string) (name, operator, value string, ok bool) {
	masked := maskMakeReferences(line)
	match := makeAssignment.FindStringSubmatchIndex(masked)
	if match == nil {
		prefix := makeTargetPrefix.FindStringIndex(masked)
		if prefix == nil {
			return "", "", "", false
		}
		line, masked = line[prefix[1]:], masked[prefix[1]:]
		if match = makeAssignment.FindStringSubmatchIndex(masked); match == nil {
			return "", "", "", false
		}
	}
	return line[match[2]:match[3]], line[match[4]:match[5]], line[match[6]:match[7]], true
}

// makeConditionals are the directives whose arguments are compared, not
// assigned.
var makeConditionals = []string{"ifeq", "ifneq", "ifdef", "ifndef", "else", "endif"}

// makeLineIsRuleOrConditional reports whether line is a rule line or a
// conditional directive, whose "=" and "$" are no assignment: a rule line
// holds a recipe or prerequisites, and a conditional compares its arguments.
func makeLineIsRuleOrConditional(line string) bool {
	head, _, _ := strings.Cut(line, "#")
	words := strings.Fields(head)
	if len(words) > 0 && slices.Contains(makeConditionals, words[0]) {
		return true
	}
	_, _, _, _, rule := makefileRuleParts(line)
	return rule
}

// makefileAssignedNames returns the names that a makefile line assigns, for
// every target or for some, defines, exports or unexports.
func makefileAssignedNames(line string) []string {
	if define := makeDefine.FindStringSubmatch(line); define != nil {
		return []string{strings.TrimSpace(strings.TrimRight(strings.TrimSpace(define[1]), "=:?+!"))}
	}
	head, _, _ := strings.Cut(line, "#")
	words := strings.Fields(head)
	if len(words) == 0 || makeLineIsRuleOrConditional(line) {
		return nil
	}
	if name, _, _, ok := makeLineAssignment(line); ok {
		return []string{name}
	}
	for len(words) > 0 && (words[0] == "override" || words[0] == "private") {
		words = words[1:]
	}
	if len(words) > 0 && (words[0] == "export" || words[0] == "unexport") {
		return words[1:]
	}
	return nil
}

// makefileControlAssignment returns a make control variable, or a computed
// name, that a makefile line assigns, defines or exports. Recipe lines are
// left to expandMakeTarget, and SHELL, .SHELLFLAGS and the shell startup names
// to makefileShellKnown.
func makefileControlAssignment(makefile string) (name string, found bool) {
	for _, line := range makefileTextLines(makefile) {
		for _, name := range makefileAssignedNames(strings.TrimLeft(line.text, " \t")) {
			switch {
			case name == "SHELL" || name == ".SHELLFLAGS" || isShellStartupName(name):
			case strings.Contains(name, "$") || isMakeControlVariable(name):
				return name, true
			}
		}
	}
	return "", false
}

// makefileShellKnown reports whether every SHELL the makefile assigns is sh or
// bash, every .SHELLFLAGS it assigns passes only known options before -c, and it
// never mentions a shell startup name (shellStartupNames). A variable name that holds a
// reference could be SHELL, included makefiles and eval calls could assign it
// unseen, and a recipe prefix other than a tab changes which lines are recipes.
// Only makefile text is read for assignments (makefileTextLines): a recipe line
// that starts with a reference is not one, while a tab-started line outside a
// rule is.
func makefileShellKnown(makefile string) bool {
	if makefileHidesLines(makefile) || len(mentionedShellStartupNames(makefile)) > 0 ||
		strings.Contains(makefile, ".RECIPEPREFIX") {
		return false
	}
	for _, logical := range makefileTextLines(makefile) {
		line := strings.TrimLeft(logical.text, " \t")
		if define := makeDefine.FindStringSubmatch(line); define != nil {
			name := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(define[1]), "=:?+!"))
			if name == "SHELL" || name == ".SHELLFLAGS" || strings.Contains(name, "$") {
				return false
			}
		}
		if makeLineIsRuleOrConditional(line) {
			continue
		}
		name, operator, value, ok := makeLineAssignment(line)
		if !ok {
			continue
		}
		if strings.Contains(name, "$") {
			return false
		}
		if name != "SHELL" && name != ".SHELLFLAGS" {
			continue
		}
		value, _, _ = strings.Cut(value, "#")
		if operator != "=" && operator != ":=" && operator != "::=" {
			return false
		}
		if name == ".SHELLFLAGS" {
			flags := strings.Fields(value)
			if len(flags) == 0 || !isPosixCommandStringOption(flags[len(flags)-1]) || !posixShellOptionsKnown(flags[:len(flags)-1]) {
				return false
			}
			continue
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

func TestMakefileLines(t *testing.T) {
	tests := []struct {
		name     string
		makefile string
		want     []makefileLine
	}{
		{name: "a continued line", makefile: "a \\\n  b", want: []makefileLine{{text: "a b", first: 0, last: 1}}},
		{name: "an even run of backslashes", makefile: "a \\\\\nb", want: []makefileLine{{text: "a \\\\", first: 0, last: 0}, {text: "b", first: 1, last: 1}}},
		{name: "an odd run of three backslashes", makefile: "a \\\\\\\nb", want: []makefileLine{{text: "a \\\\ b", first: 0, last: 1}}},
		{name: "three lines", makefile: "a\\\n\tb \\\nc\nd", want: []makefileLine{{text: "a b c", first: 0, last: 2}, {text: "d", first: 3, last: 3}}},
		{name: "windows line endings", makefile: "a \\\r\nb\r\n", want: []makefileLine{{text: "a b", first: 0, last: 1}, {text: "", first: 2, last: 2}}},
		{name: "a backslash on the last line", makefile: "a \\", want: []makefileLine{{text: "a \\", first: 0, last: 0}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, makefileLines(tt.makefile))
		})
	}
}

func TestMakefileTextLines(t *testing.T) {
	tests := []struct {
		name     string
		makefile string
		want     []string
	}{
		{name: "recipe lines are left out", makefile: "X = 1\nvet:\n\tgo vet ./...\n", want: []string{"X = 1", "vet:"}},
		{name: "a tab line before any rule is text", makefile: "X = 1\n\tSHELL := sh\nvet:\n", want: []string{"X = 1", "\tSHELL := sh", "vet:"}},
		{name: "blank and comment lines keep the rule", makefile: "vet:\n\ta\n\n# c\n\tb\n", want: []string{"vet:"}},
		{name: "an assignment ends the rule", makefile: "vet:\n\ta\nX = 1\n\tb\n", want: []string{"vet:", "X = 1", "\tb"}},
		{name: "a directive with a colon is no rule", makefile: "ifeq (a:b,a:b)\n\tb\nendif\n", want: []string{"ifeq (a:b,a:b)", "\tb", "endif"}},
		{name: "a continued recipe line takes the next line", makefile: "vet:\n\ta \\\nX = 1\n", want: []string{"vet:"}},
		{name: "an empty-target rule", makefile: ": foo\n\tb\n", want: []string{": foo"}},
		{name: "carriage returns", makefile: "vet:\r\n\ta\r\nX = 1\r\n", want: []string{"vet:", "X = 1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, line := range makefileTextLines(tt.makefile) {
				got = append(got, line.text)
			}
			require.Equal(t, tt.want, got)
		})
	}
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
		{name: "include old new and what-if files", line: "make -I dir -o file -W file test", wantProblem: `option "-o" marks "file" old or new, so make may skip recipes`},
		{name: "long forms of file options", line: "make --include-dir dir --old-file=a --assume-old b --what-if c --new-file d --assume-new=e test", wantProblem: `option "--old-file" marks "a" old or new`},
		{name: "include dir", line: "make -I dir test", wantTargets: []string{"test"}},
		{name: "include dir long", line: "make --include-dir dir test", wantTargets: []string{"test"}},
		{name: "include dir whose value looks like a mark", line: "make -I -o vet", wantTargets: []string{"vet"}},
		{name: "mark letter after end of options is a target", line: "make -- -o vet", wantTargets: []string{"-o", "vet"}},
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
		{name: "load average with two dots", line: "make -l 2.5.1 lint", wantTargets: []string{"lint"}},
		{name: "eval", line: "make -E 'x:=1' vet", wantProblem: `option "-E" reads makefile text the guard does not read`},
		{name: "eval long", line: "make --eval=x vet", wantProblem: `option "--eval" reads makefile text the guard does not read`},
		{name: "eval sets MAKEFLAGS", line: "make --eval=MAKEFLAGS=-n vet", wantProblem: `option "--eval" reads makefile text the guard does not read`},
		{name: "eval separate value", line: "make --eval MAKEFLAGS=-n vet", wantProblem: `option "--eval" reads makefile text the guard does not read`},
		{name: "eval abbreviation", line: "make --ev=MAKEFLAGS=-n vet", wantProblem: `option "--eval" reads makefile text the guard does not read`},
		{name: "eval short separate", line: "make -E MAKEFLAGS=-n vet", wantProblem: `option "-E" reads makefile text the guard does not read`},
		{name: "eval short attached", line: "make -EMAKEFLAGS=-n vet", wantProblem: `option "-E" reads makefile text the guard does not read`},
		{name: "eval grouped", line: "make -sE MAKEFLAGS=-n vet", wantProblem: `option "-E" reads makefile text the guard does not read`},
		{name: "eval grouped attached", line: "make -sEMAKEFLAGS=-n vet", wantProblem: `option "-E" reads makefile text the guard does not read`},
		{name: "eval adds a prerequisite", line: "make --eval 'vet: lint' vet", wantProblem: `option "--eval" reads makefile text the guard does not read`},
		{name: "temp-stdin", line: "make --temp-stdin=other.mk vet", wantProblem: `option "--temp-stdin" reads makefile text the guard does not read`},
		{name: "temp-stdin names the Makefile", line: "make --temp-stdin=Makefile vet", wantProblem: `option "--temp-stdin" reads makefile text the guard does not read`},
		{name: "jobserver style", line: "make --jobserver-style=fifo vet", wantTargets: []string{"vet"}},
		{name: "output sync is attached only", line: "make -O vet", wantTargets: []string{"vet"}},
		{name: "output sync with type", line: "make -Otarget vet", wantTargets: []string{"vet"}},
		{name: "output sync long", line: "make --output-sync vet", wantTargets: []string{"vet"}},
		{name: "flags without values", line: "make -s -k --no-print-directory --debug=b vet", wantTargets: []string{"vet"}},
		{name: "assignments", line: "make FOO=1 A:=b vet", wantTargets: []string{"vet"}},
		{name: "assignment with spaces", line: "make 'FOO=a b' vet", wantTargets: []string{"vet"}},
		{name: "MAKEFLAGS before the target", line: "make MAKEFLAGS=-n vet", wantProblem: "sets MAKEFLAGS, which the guard does not read"},
		{name: "MAKEFLAGS after the target", line: "make vet MAKEFLAGS=-n", wantProblem: "sets MAKEFLAGS, which the guard does not read"},
		{name: "appended MAKEFLAGS", line: "make MAKEFLAGS+=-n vet", wantProblem: "sets MAKEFLAGS, which the guard does not read"},
		{name: "simply expanded MAKEFLAGS", line: "make MAKEFLAGS:=-n vet", wantProblem: "sets MAKEFLAGS, which the guard does not read"},
		{name: "POSIX simply expanded MAKEFLAGS", line: "make MAKEFLAGS::=-n vet", wantProblem: "sets MAKEFLAGS, which the guard does not read"},
		{name: "conditional MAKEFLAGS", line: "make MAKEFLAGS?=-n vet", wantProblem: "sets MAKEFLAGS, which the guard does not read"},
		{name: "shell assignment to MAKEFLAGS", line: "make 'MAKEFLAGS!=echo -n' vet", wantProblem: "sets MAKEFLAGS, which the guard does not read"},
		{name: "MAKEFLAGS with blanks around its name", line: "make ' MAKEFLAGS :=-n' vet", wantProblem: "sets MAKEFLAGS, which the guard does not read"},
		{name: "GNUMAKEFLAGS", line: "make GNUMAKEFLAGS=-n vet", wantProblem: "sets GNUMAKEFLAGS, which the guard does not read"},
		{name: "MFLAGS", line: "make MFLAGS=-n vet", wantProblem: "sets MFLAGS, which the guard does not read"},
		{name: "MAKEFILES", line: "make MAKEFILES=x.mk vet", wantProblem: "sets MAKEFILES, which the guard does not read"},
		{name: "MAKE", line: "make MAKE=true ci", wantProblem: "sets MAKE, which the guard does not read"},
		{name: "MAKEOVERRIDES", line: "make MAKEOVERRIDES=SHELL=/bin/true ci", wantProblem: "sets MAKEOVERRIDES, which the guard does not read"},
		{name: "SHELL", line: "make SHELL=/bin/true vet", wantProblem: "sets SHELL, which the guard does not read"},
		{name: "shell flags", line: "make .SHELLFLAGS=-nc vet", wantProblem: "sets .SHELLFLAGS, which the guard does not read"},
		{name: "recipe prefix", line: "make .RECIPEPREFIX=x vet", wantProblem: "sets .RECIPEPREFIX, which the guard does not read"},
		{name: "BASH_ENV", line: "make BASH_ENV=x vet", wantProblem: "sets BASH_ENV, which the guard does not read"},
		{name: "a name under the MAKE prefix", line: "make MAKE_TERMOUT=1 vet", wantProblem: "sets MAKE_TERMOUT, which the guard does not read"},
		{name: "MAKEFLAGS after end of options", line: "make -- MAKEFLAGS=-n vet", wantProblem: "sets MAKEFLAGS, which the guard does not read"},
		{name: "a computed name", line: "make $V=-n vet", wantProblem: "sets $V, which the guard does not read"},
		{name: "a computed name reference", line: "make $(V)=-n vet", wantProblem: "sets $(V), which the guard does not read"},
		{name: "a computed name after end of options", line: "make -- ${V}=-n vet", wantProblem: "sets ${V}, which the guard does not read"},
		{name: "a name a substitution ends", line: "make $(echo SHELL)=x vet", wantProblem: "sets SHELL), which the guard does not read"},
		{name: "a name a parameter expansion ends", line: "make ${V:-a b}=-n vet", wantProblem: "sets b}, which the guard does not read"},
		{name: "a backquoted name", line: "make `echo GNUMAKEFLAGS`=-n vet", wantProblem: "sets GNUMAKEFLAGS`, which the guard does not read"},
		{name: "a computed value", line: "make vet FUZZTIME=$(T)", wantTargets: []string{"vet"}},
		{name: "a plain variable for a fuzz run", line: "make fuzz FUZZTIME=2m", wantTargets: []string{"fuzz"}},
		{name: "a plain variable", line: "make FOO=bar vet", wantTargets: []string{"vet"}},
		{name: "a name that only holds MAKEFLAGS", line: "make vet XMAKEFLAGS=-n", wantTargets: []string{"vet"}},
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
		{name: "unique prefix of temp-stdin takes value", line: "make --te vet", wantProblem: `option "--temp-stdin" reads makefile text the guard does not read`},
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
		{name: "valueless long option silent with value", line: "make --silent=1 vet", wantProblem: `option "--silent" takes no value`},
		{name: "valueless long option keep-going with value", line: "make --keep-going=x vet", wantProblem: `option "--keep-going" takes no value`},
		{name: "valueless long option keep-going with empty value", line: "make --keep-going= vet", wantProblem: `option "--keep-going" takes no value`},
		{name: "valueless long option abbreviation with value", line: "make --sil=1 vet", wantProblem: `option "--silent" takes no value`},
		{name: "valueless long option keep abbreviation with value", line: "make --keep=x vet", wantProblem: `option "--keep-going" takes no value`},
		{name: "valueless no-recipe long option dry-run with value", line: "make --dry-run=1 vet", wantProblem: `option "--dry-run" takes no value`},
		{name: "valueless no-recipe long option version with value", line: "make --version=1 vet", wantProblem: `option "--version" takes no value`},
		{name: "jobs attached non-number", line: "make -jX vet", wantProblem: `option "-j" needs a positive whole number`},
		{name: "jobs attached trailing garbage", line: "make -j4X vet", wantProblem: `option "-j" needs a positive whole number`},
		{name: "jobs attached zero", line: "make -j0 vet", wantProblem: `option "-j" needs a positive whole number`},
		{name: "jobs attached double zero", line: "make -j00 vet", wantProblem: `option "-j" needs a positive whole number`},
		{name: "jobs attached negative zero", line: "make -j-0 vet", wantProblem: `option "-j" needs a positive whole number`},
		{name: "jobs attached positive zero", line: "make -j+0 vet", wantProblem: `option "-j" needs a positive whole number`},
		{name: "jobs attached decimal", line: "make -j4.5 vet", wantProblem: `option "-j" needs a positive whole number`},
		{name: "jobs attached negative one", line: "make -j-1 vet", wantProblem: `option "-j" needs a positive whole number`},
		{name: "jobs attached negative five", line: "make -j-5 vet", wantProblem: `option "-j" needs a positive whole number`},
		{name: "jobs long non-number", line: "make --jobs=abc vet", wantProblem: `option "--jobs" needs a positive whole number`},
		{name: "jobs long trailing garbage", line: "make --jobs=4X vet", wantProblem: `option "--jobs" needs a positive whole number`},
		{name: "jobs long empty value", line: "make --jobs= vet", wantProblem: `option "--jobs" needs a positive whole number`},
		{name: "jobs long zero", line: "make --jobs=0 vet", wantProblem: `option "--jobs" needs a positive whole number`},
		{name: "jobs long double zero", line: "make --jobs=00 vet", wantProblem: `option "--jobs" needs a positive whole number`},
		{name: "jobs grouped attached trailing garbage", line: "make -sj4X vet", wantProblem: `option "-j" needs a positive whole number`},
		{name: "jobs separate zero", line: "make -j 0 vet", wantProblem: `option "-j" needs a positive whole number`},
		{name: "jobs separate double zero", line: "make -j 00 vet", wantProblem: `option "-j" needs a positive whole number`},
		{name: "jobs separate empty word", line: "make -j '' vet", wantProblem: `option "-j" needs a positive whole number`},
		{name: "jobs long separate zero", line: "make --jobs 0 vet", wantProblem: `option "--jobs" needs a positive whole number`},
		{name: "jobs long separate empty word", line: "make --jobs '' vet", wantProblem: `option "--jobs" needs a positive whole number`},
		{name: "jobs attached leading zero", line: "make -j04 vet", wantTargets: []string{"vet"}},
		{name: "jobs attached plus sign", line: "make -j+4 vet", wantTargets: []string{"vet"}},
		{name: "jobs long plus sign", line: "make --jobs=+4 vet", wantTargets: []string{"vet"}},
		{name: "jobs separate leading zero", line: "make -j 04 vet", wantTargets: []string{"vet"}},
		{name: "jobs separate uppercase non-number target", line: "make -j 4X vet", wantTargets: []string{"4X", "vet"}},
		{name: "jobs separate signed number is a target", line: "make -j +4 vet", wantTargets: []string{"+4", "vet"}},
		{name: "jobs separate decimal is a target", line: "make -j 4.5 vet", wantTargets: []string{"4.5", "vet"}},
		{name: "jobs long separate non-number target", line: "make --jobs abc vet", wantTargets: []string{"abc", "vet"}},
		{name: "jobs at the limit", line: "make -j1024 vet", wantTargets: []string{"vet"}},
		{name: "jobs at the limit with leading zeros", line: "make -j0001024 vet", wantTargets: []string{"vet"}},
		{name: "jobs at the limit long plus sign", line: "make --jobs=+1024 vet", wantTargets: []string{"vet"}},
		{name: "jobs at the limit separate", line: "make -j 1024 vet", wantTargets: []string{"vet"}},
		{name: "jobs above the limit", line: "make -j1025 vet", wantProblem: `option "-j" asks for more than 1024 jobs`},
		{name: "jobs above the limit with a leading zero", line: "make -j01025 vet", wantProblem: `option "-j" asks for more than 1024 jobs`},
		{name: "jobs above the limit separate", line: "make -j 1025 vet", wantProblem: `option "-j" asks for more than 1024 jobs`},
		{name: "jobs above the limit grouped", line: "make -sj2048 vet", wantProblem: `option "-j" asks for more than 1024 jobs`},
		{name: "jobs above the limit after a low count", line: "make -j4 -j1025 vet", wantProblem: `option "-j" asks for more than 1024 jobs`},
		{name: "jobs above the limit long", line: "make --jobs=1025 vet", wantProblem: `option "--jobs" asks for more than 1024 jobs`},
		{name: "jobs above the limit long separate", line: "make --jobs 2048 vet", wantProblem: `option "--jobs" asks for more than 1024 jobs`},
		{name: "jobs above the limit long plus sign", line: "make --jobs=+1025 vet", wantProblem: `option "--jobs" asks for more than 1024 jobs`},
		{name: "jobs above the pipe capacity", line: "make -j65538 vet", wantProblem: `option "-j" asks for more than 1024 jobs`},
		{name: "jobs that block make", line: "make -j999999999999 vet", wantProblem: `option "-j" asks for more than 1024 jobs`},
		{name: "jobs past the signed range", line: "make -j2147483648 vet", wantProblem: `option "-j" asks for more than 1024 jobs`},
		{name: "jobs at the unsigned maximum", line: "make -j4294967295 vet", wantProblem: `option "-j" asks for more than 1024 jobs`},
		{name: "jobs above 64 bits", line: "make -j99999999999999999999 vet", wantProblem: `option "-j" asks for more than 1024 jobs`},
		{name: "load average attached non-number", line: "make -lX vet", wantTargets: []string{"vet"}},
		{name: "load average attached trailing garbage", line: "make -l1.5X vet", wantTargets: []string{"vet"}},
		{name: "load average attached negative", line: "make -l-1 vet", wantTargets: []string{"vet"}},
		{name: "load average long non-number", line: "make --load-average=abc vet", wantTargets: []string{"vet"}},
		{name: "load average long empty", line: "make --load-average= vet", wantTargets: []string{"vet"}},
		{name: "max load long trailing garbage", line: "make --max-load=1.5x vet", wantTargets: []string{"vet"}},
		{name: "load average separate trailing garbage", line: "make -l 1.5X vet", wantTargets: []string{"vet"}},
		{name: "load average separate leading dot", line: "make -l .5 vet", wantTargets: []string{"vet"}},
		{name: "load average separate lone dot", line: "make -l . vet", wantTargets: []string{"vet"}},
		{name: "load average separate exponent", line: "make -l 1e3 vet", wantTargets: []string{"vet"}},
		{name: "load average separate non-number target", line: "make -l X1 vet", wantTargets: []string{"X1", "vet"}},
		{name: "load average separate signed number is a target", line: "make -l +1 vet", wantTargets: []string{"+1", "vet"}},
		{name: "output sync unknown attached type", line: "make -Ofoo vet", wantProblem: `option "-O" has an unknown type "foo"`},
		{name: "output sync uppercase attached type", line: "make -OLINE vet", wantProblem: `option "-O" has an unknown type "LINE"`},
		{name: "output sync attached trailing comma", line: "make -Oline, vet", wantProblem: `option "-O" has an unknown type "line,"`},
		{name: "output sync attached comma list", line: "make -Ofoo,line vet", wantProblem: `option "-O" has an unknown type "foo,line"`},
		{name: "output sync grouped unknown type", line: "make -kOfoo vet", wantProblem: `option "-O" has an unknown type "foo"`},
		{name: "output sync long unknown type", line: "make --output-sync=foo vet", wantProblem: `option "--output-sync" has an unknown type "foo"`},
		{name: "output sync long mixed case type", line: "make --output-sync=Line vet", wantProblem: `option "--output-sync" has an unknown type "Line"`},
		{name: "output sync long abbreviation unknown type", line: "make --out=foo vet", wantProblem: `option "--output-sync" has an unknown type "foo"`},
		{name: "output sync long empty value", line: "make --output-sync= vet", wantProblem: `option "--output-sync" needs a non-empty value`},
		{name: "output sync none", line: "make -Onone vet", wantTargets: []string{"vet"}},
		{name: "output sync line", line: "make -Oline vet", wantTargets: []string{"vet"}},
		{name: "output sync recurse", line: "make -Orecurse vet", wantTargets: []string{"vet"}},
		{name: "output sync long target", line: "make --output-sync=target vet", wantTargets: []string{"vet"}},
		{name: "debug unknown single letter", line: "make --debug=z vet", wantProblem: `option "--debug" has an unknown level "z"`},
		{name: "debug unknown word", line: "make --debug=x1 vet", wantProblem: `option "--debug" has an unknown level "x1"`},
		{name: "debug leading comma", line: "make --debug=,b vet", wantProblem: `option "--debug" has an unknown level ",b"`},
		{name: "debug double comma", line: "make --debug=b,,v vet", wantProblem: `option "--debug" has an unknown level ",v"`},
		{name: "debug second item unknown", line: "make --debug=b,z vet", wantProblem: `option "--debug" has an unknown level "z"`},
		{name: "debug space separated unknown", line: "make --debug='b z' vet", wantProblem: `option "--debug" has an unknown level "z"`},
		{name: "debug abbreviation unknown level", line: "make --deb=z vet", wantProblem: `option "--debug" has an unknown level "z"`},
		{name: "debug empty value", line: "make --debug= vet", wantProblem: `option "--debug" needs a non-empty value`},
		{name: "debug without value", line: "make --debug vet", wantTargets: []string{"vet"}},
		{name: "debug bogus starts with b", line: "make --debug=bogus vet", wantTargets: []string{"vet"}},
		{name: "debug uppercase letter", line: "make --debug=B vet", wantTargets: []string{"vet"}},
		{name: "debug trailing comma", line: "make --debug=b, vet", wantTargets: []string{"vet"}},
		{name: "debug comma list", line: "make --debug=b,v vet", wantTargets: []string{"vet"}},
		{name: "debug why", line: "make --debug=why vet", wantTargets: []string{"vet"}},
		{name: "shuffle unknown mode", line: "make --shuffle=bad vet", wantProblem: `option "--shuffle" has an unknown mode "bad"`},
		{name: "shuffle trailing garbage", line: "make --shuffle=1x vet", wantProblem: `option "--shuffle" has an unknown mode "1x"`},
		{name: "shuffle prefix rand", line: "make --shuffle=rand vet", wantProblem: `option "--shuffle" has an unknown mode "rand"`},
		{name: "shuffle hex number", line: "make --shuffle=0x10 vet", wantProblem: `option "--shuffle" has an unknown mode "0x10"`},
		{name: "shuffle abbreviation unknown mode", line: "make --sh=bad vet", wantProblem: `option "--shuffle" has an unknown mode "bad"`},
		{name: "shuffle empty value", line: "make --shuffle= vet", wantProblem: `option "--shuffle" needs a non-empty value`},
		{name: "shuffle uppercase random", line: "make --shuffle=RANDOM vet", wantTargets: []string{"vet"}},
		{name: "shuffle reverse", line: "make --shuffle=reverse vet", wantTargets: []string{"vet"}},
		{name: "shuffle none", line: "make --shuffle=none vet", wantTargets: []string{"vet"}},
		{name: "shuffle identity", line: "make --shuffle=identity vet", wantTargets: []string{"vet"}},
		{name: "shuffle seed", line: "make --shuffle=12345 vet", wantTargets: []string{"vet"}},
		{name: "shuffle negative seed", line: "make --shuffle=-1 vet", wantTargets: []string{"vet"}},
		{name: "shuffle positive signed seed", line: "make --shuffle=+5 vet", wantTargets: []string{"vet"}},
		{name: "shuffle without value", line: "make --shuffle vet", wantTargets: []string{"vet"}},
		{name: "empty short directory", line: "make -C '' vet", wantProblem: `option "-C" needs a non-empty value`},
		{name: "empty long directory attached", line: "make --directory= vet", wantProblem: `option "--directory" needs a non-empty value`},
		{name: "empty long directory separate", line: "make --directory '' vet", wantProblem: `option "--directory" needs a non-empty value`},
		{name: "empty directory abbreviation", line: "make --dir= vet", wantProblem: `option "--directory" needs a non-empty value`},
		{name: "empty second directory", line: "make -C . -C '' vet", wantProblem: `option "-C" needs a non-empty value`},
		{name: "empty short file", line: "make -f '' vet", wantProblem: `option "-f" needs a non-empty value`},
		{name: "empty long file", line: "make --file= vet", wantProblem: `option "--file" needs a non-empty value`},
		{name: "empty short include-dir", line: "make -I '' vet", wantProblem: `option "-I" needs a non-empty value`},
		{name: "empty long old-file", line: "make --old-file= vet", wantProblem: `option "--old-file" needs a non-empty value`},
		{name: "empty short what-if", line: "make -W '' vet", wantProblem: `option "-W" needs a non-empty value`},
		{name: "empty long eval separate", line: "make --eval '' vet", wantProblem: `option "--eval" needs a non-empty value`},
		{name: "empty jobserver-style", line: "make --jobserver-style= vet", wantProblem: `option "--jobserver-style" needs a non-empty value`},
		{name: "empty jobserver-auth", line: "make --jobserver-auth= vet", wantProblem: `option "--jobserver-auth" needs a non-empty value`},
		{name: "empty sync-mutex", line: "make --sync-mutex= vet", wantProblem: `option "--sync-mutex" needs a non-empty value`},
		{name: "empty temp-stdin", line: "make --temp-stdin= vet", wantProblem: `option "--temp-stdin" needs a non-empty value`},
		{name: "jobserver-style unknown still runs", line: "make --jobserver-style=bad vet", wantTargets: []string{"vet"}},
		{name: "what-if another file", line: "make --what-if=x vet", wantProblem: `option "--what-if" marks "x" old or new`},
		{name: "old-file another file", line: "make -o x vet", wantProblem: `option "-o" marks "x" old or new`},
		{name: "old short separate", line: "make -o vet vet", wantProblem: `option "-o" marks "vet" old or new`},
		{name: "old short attached", line: "make -ovet vet", wantProblem: `option "-o" marks "vet" old or new`},
		{name: "old short grouped", line: "make -so vet vet", wantProblem: `option "-o" marks "vet" old or new`},
		{name: "old short dot slash", line: "make -o ./vet vet", wantProblem: `option "-o" marks "./vet" old or new`},
		{name: "old mark after the target", line: "make vet -o vet", wantProblem: `option "-o" marks "vet" old or new`},
		{name: "old long equals", line: "make --old-file=vet vet", wantProblem: `option "--old-file" marks "vet" old or new`},
		{name: "old long abbreviation", line: "make --old=vet vet", wantProblem: `option "--old-file" marks "vet" old or new`},
		{name: "assume-old long equals", line: "make --assume-old=vet vet", wantProblem: `option "--assume-old" marks "vet" old or new`},
		{name: "assume-old abbreviation separate", line: "make --assume-o vet vet", wantProblem: `option "--assume-old" marks "vet" old or new`},
		{name: "what-if short separate", line: "make -W vet vet", wantProblem: `option "-W" marks "vet" old or new`},
		{name: "what-if short grouped attached", line: "make -sWvet vet", wantProblem: `option "-W" marks "vet" old or new`},
		{name: "what-if short another file", line: "make -W x vet", wantProblem: `option "-W" marks "x" old or new`},
		{name: "what-if long equals", line: "make --what-if=vet vet", wantProblem: `option "--what-if" marks "vet" old or new`},
		{name: "what-if abbreviation separate", line: "make --what vet vet", wantProblem: `option "--what-if" marks "vet" old or new`},
		{name: "new-file long equals", line: "make --new-file=vet vet", wantProblem: `option "--new-file" marks "vet" old or new`},
		{name: "new-file abbreviation", line: "make --new=vet vet", wantProblem: `option "--new-file" marks "vet" old or new`},
		{name: "assume-new long equals", line: "make --assume-new=vet vet", wantProblem: `option "--assume-new" marks "vet" old or new`},
		{name: "marked goal clears every goal", line: "make -o vet vet lint", wantProblem: `option "-o" marks "vet" old or new`},
		{name: "marked prerequisite", line: "make -o lint ci", wantProblem: `option "-o" marks "lint" old or new`},
		{name: "several marks", line: "make -o x -W vet vet", wantProblem: "option \"-o\" marks \"x\" old or new, so make may skip recipes\noption \"-W\" marks \"vet\" old or new"},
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
			problems := strings.Join(got.problems, "\n")
			require.Contains(t, problems, tt.wantProblem)
			if strings.Contains(tt.wantProblem, "non-empty value") {
				require.NotContains(t, problems, "old or new", "a rejected value gets one problem")
			}
		})
	}
}

func TestIsMakeControlVariable(t *testing.T) {
	for _, name := range []string{
		"MAKEFLAGS", "GNUMAKEFLAGS", "MFLAGS", "MAKEFILES", "MAKE", "MAKEOVERRIDES", "MAKELEVEL", "MAKE_TERMOUT",
		"SHELL", "BASH_ENV", "SHELLOPTS", "BASHOPTS", "CDPATH", "BASH_FUNC_go%%",
		".SHELLFLAGS", ".RECIPEPREFIX", ".EXTRA_PREREQS", ".DEFAULT_GOAL",
	} {
		require.True(t, isMakeControlVariable(name), name)
	}
	for _, name := range []string{"", "FUZZTIME", "IDS", "ARGS", "FOO", "GOFLAGS", "SHELLCHECK", "XMAKEFLAGS", "makeflags"} {
		require.False(t, isMakeControlVariable(name), name)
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
	for b, shortKind := range makeShortOptions {
		longName, ok := makeShortLongNames[b]
		require.True(t, ok, "short option -%c is missing from makeShortLongNames", b)
		longKind, ok := makeLongOptions[longName]
		require.True(t, ok, "long name %q for -%c is missing from makeLongOptions", longName, b)
		require.Equal(t, shortKind, longKind, "short option -%c and --%s disagree on option kind", b, longName)
	}
	for b := range makeShortLongNames {
		_, ok := makeShortOptions[b]
		require.True(t, ok, "extra short option -%c in makeShortLongNames is not in makeShortOptions", b)
	}
	for _, name := range makeFileMarkOptions {
		require.Equal(t, makeValue, makeLongOptions[name], "file mark option %q is not a value option in makeLongOptions", name)
	}
	for _, b := range []byte("oW") {
		require.Contains(t, makeFileMarkOptions, makeShortLongNames[b], "short option -%c is not a file mark option", b)
	}
}

func TestMakeValueProblem(t *testing.T) {
	t.Run("isMakeJobs", func(t *testing.T) {
		tests := []struct {
			value string
			want  bool
		}{
			{value: "4", want: true},
			{value: "04", want: true},
			{value: "+4", want: true},
			{value: "+04", want: true},
			{value: "", want: false},
			{value: "X", want: false},
			{value: "4X", want: false},
			{value: "0", want: false},
			{value: "00", want: false},
			{value: "-0", want: false},
			{value: "+0", want: false},
			{value: "4.5", want: false},
			{value: "1x", want: false},
			{value: "-", want: false},
			{value: "+", want: false},
			{value: "--1", want: false},
			{value: "++1", want: false},
			{value: "-1", want: false},
			{value: "-5", want: false},
			{value: "-x", want: false},
			{value: "abc", want: false},
		}
		for _, tt := range tests {
			require.Equal(t, tt.want, isMakeJobs(tt.value), "isMakeJobs(%q)", tt.value)
		}
	})

	t.Run("makeJobsAbove", func(t *testing.T) {
		maxInt := strconv.Itoa(math.MaxInt)
		tests := []struct {
			value string
			limit int
			want  bool
		}{
			{value: "1", limit: 1024, want: false},
			{value: "999", limit: 1024, want: false},
			{value: "1023", limit: 1024, want: false},
			{value: "1024", limit: 1024, want: false},
			{value: "+1024", limit: 1024, want: false},
			{value: "0001024", limit: 1024, want: false},
			{value: "+0000000000001", limit: 1024, want: false},
			{value: "1025", limit: 1024, want: true},
			{value: "+01025", limit: 1024, want: true},
			{value: "9999", limit: 1024, want: true},
			{value: "10000", limit: 1024, want: true},
			{value: "123456789012345678901234567890", limit: 1024, want: true},
			{value: maxInt, limit: math.MaxInt, want: false},
			{value: maxInt + "0", limit: math.MaxInt, want: true},
		}
		for _, tt := range tests {
			require.Equal(t, tt.want, makeJobsAbove(tt.value, tt.limit), "makeJobsAbove(%q, %d)", tt.value, tt.limit)
		}
	})

	t.Run("makeDebugProblem", func(t *testing.T) {
		tests := []struct {
			value string
			want  string
		}{
			{value: "b", want: ""},
			{value: "B", want: ""},
			{value: "a", want: ""},
			{value: "basic", want: ""},
			{value: "bogus", want: ""},
			{value: "b,", want: ""},
			{value: "b,v", want: ""},
			{value: "V", want: ""},
			{value: "i", want: ""},
			{value: "j", want: ""},
			{value: "m", want: ""},
			{value: "n", want: ""},
			{value: "p", want: ""},
			{value: "w", want: ""},
			{value: "why", want: ""},
			{value: "none", want: ""},
			{value: "all", want: ""},
			{value: "z", want: "z"},
			{value: "Z", want: "Z"},
			{value: "x1", want: "x1"},
			{value: "-b", want: "-b"},
			{value: ",b", want: ",b"},
			{value: "b,,v", want: ",v"},
			{value: "b,z", want: "z"},
			{value: "b z", want: "z"},
			{value: "n,z", want: "z"},
			{value: "b,,", want: ","},
		}
		for _, tt := range tests {
			require.Equal(t, tt.want, makeDebugProblem(tt.value), "makeDebugProblem(%q)", tt.value)
		}
	})

	t.Run("makeValueProblem", func(t *testing.T) {
		tests := []struct {
			spelled string
			name    string
			value   string
			want    string
		}{
			{spelled: "-j", name: "jobs", value: "4", want: ""},
			{spelled: "-j", name: "jobs", value: "04", want: ""},
			{spelled: "--jobs", name: "jobs", value: "+4", want: ""},
			{spelled: "-j", name: "jobs", value: "0", want: `option "-j" needs a positive whole number`},
			{spelled: "--jobs", name: "jobs", value: "", want: `option "--jobs" needs a positive whole number`},
			{spelled: "--jobs", name: "jobs", value: "abc", want: `option "--jobs" needs a positive whole number`},
			{spelled: "-j", name: "jobs", value: "1024", want: ""},
			{spelled: "--jobs", name: "jobs", value: "+1024", want: ""},
			{spelled: "-j", name: "jobs", value: "0001024", want: ""},
			{spelled: "-j", name: "jobs", value: "1025", want: `option "-j" asks for more than 1024 jobs`},
			{spelled: "-j", name: "jobs", value: "01025", want: `option "-j" asks for more than 1024 jobs`},
			{spelled: "--jobs", name: "jobs", value: "65538", want: `option "--jobs" asks for more than 1024 jobs`},
			{spelled: "-j", name: "jobs", value: "4294967296", want: `option "-j" asks for more than 1024 jobs`},
			{spelled: "-j", name: "jobs", value: "99999999999999999999", want: `option "-j" asks for more than 1024 jobs`},
			{spelled: "-j", name: "jobs", value: "-1", want: `option "-j" needs a positive whole number`},
			{spelled: "-l", name: "load-average", value: "", want: ""},
			{spelled: "-l", name: "load-average", value: "X", want: ""},
			{spelled: "--max-load", name: "max-load", value: "1.5x", want: ""},
			{spelled: "-O", name: "output-sync", value: "none", want: ""},
			{spelled: "-O", name: "output-sync", value: "line", want: ""},
			{spelled: "-O", name: "output-sync", value: "target", want: ""},
			{spelled: "-O", name: "output-sync", value: "recurse", want: ""},
			{spelled: "-O", name: "output-sync", value: "foo", want: `option "-O" has an unknown type "foo"`},
			{spelled: "-O", name: "output-sync", value: "LINE", want: `option "-O" has an unknown type "LINE"`},
			{spelled: "-O", name: "output-sync", value: "l", want: `option "-O" has an unknown type "l"`},
			{spelled: "-O", name: "output-sync", value: "t", want: `option "-O" has an unknown type "t"`},
			{spelled: "-O", name: "output-sync", value: "r", want: `option "-O" has an unknown type "r"`},
			{spelled: "-O", name: "output-sync", value: "n", want: `option "-O" has an unknown type "n"`},
			{spelled: "-O", name: "output-sync", value: "-", want: `option "-O" has an unknown type "-"`},
			{spelled: "-O", name: "output-sync", value: "line,", want: `option "-O" has an unknown type "line,"`},
			{spelled: "-O", name: "output-sync", value: "foo,line", want: `option "-O" has an unknown type "foo,line"`},
			{spelled: "--output-sync", name: "output-sync", value: "Line", want: `option "--output-sync" has an unknown type "Line"`},
			{spelled: "--output-sync", name: "output-sync", value: "", want: `option "--output-sync" needs a non-empty value`},
			{spelled: "--debug", name: "debug", value: "b,v", want: ""},
			{spelled: "--debug", name: "debug", value: "b,,v", want: `option "--debug" has an unknown level ",v"`},
			{spelled: "--debug", name: "debug", value: "z", want: `option "--debug" has an unknown level "z"`},
			{spelled: "--debug", name: "debug", value: "", want: `option "--debug" needs a non-empty value`},
			{spelled: "--shuffle", name: "shuffle", value: "random", want: ""},
			{spelled: "--shuffle", name: "shuffle", value: "RANDOM", want: ""},
			{spelled: "--shuffle", name: "shuffle", value: "reverse", want: ""},
			{spelled: "--shuffle", name: "shuffle", value: "Reverse", want: ""},
			{spelled: "--shuffle", name: "shuffle", value: "none", want: ""},
			{spelled: "--shuffle", name: "shuffle", value: "NONE", want: ""},
			{spelled: "--shuffle", name: "shuffle", value: "identity", want: ""},
			{spelled: "--shuffle", name: "shuffle", value: "12345", want: ""},
			{spelled: "--shuffle", name: "shuffle", value: "0", want: ""},
			{spelled: "--shuffle", name: "shuffle", value: "+5", want: ""},
			{spelled: "--shuffle", name: "shuffle", value: "-1", want: ""},
			{spelled: "--shuffle", name: "shuffle", value: "99999999999999999999", want: ""},
			{spelled: "--shuffle", name: "shuffle", value: "bad", want: `option "--shuffle" has an unknown mode "bad"`},
			{spelled: "--shuffle", name: "shuffle", value: "1x", want: `option "--shuffle" has an unknown mode "1x"`},
			{spelled: "--shuffle", name: "shuffle", value: "0x10", want: `option "--shuffle" has an unknown mode "0x10"`},
			{spelled: "--shuffle", name: "shuffle", value: "-x", want: `option "--shuffle" has an unknown mode "-x"`},
			{spelled: "--shuffle", name: "shuffle", value: "r", want: `option "--shuffle" has an unknown mode "r"`},
			{spelled: "--shuffle", name: "shuffle", value: "rand", want: `option "--shuffle" has an unknown mode "rand"`},
			{spelled: "--shuffle", name: "shuffle", value: "-", want: `option "--shuffle" has an unknown mode "-"`},
			{spelled: "--shuffle", name: "shuffle", value: "+", want: `option "--shuffle" has an unknown mode "+"`},
			{spelled: "--shuffle", name: "shuffle", value: "", want: `option "--shuffle" needs a non-empty value`},
		}
		for _, tt := range tests {
			require.Equal(t, tt.want, makeValueProblem(tt.spelled, tt.name, tt.value), "makeValueProblem(%q, %q, %q)", tt.spelled, tt.name, tt.value)
		}
		for name, kind := range makeLongOptions {
			if kind != makeValue {
				continue
			}
			spelled := "--" + name
			require.Equal(t, fmt.Sprintf("option %q needs a non-empty value", spelled), makeValueProblem(spelled, name, ""), "empty %s", name)
			require.Empty(t, makeValueProblem(spelled, name, "x"), "non-empty %s", name)
		}
	})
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
		"make --silent=1 vet",
		"make -j0 vet",
		"make -Ofoo vet",
		"make --debug=b,,v vet",
		"make --shuffle=1x vet",
		"make -C '' vet",
		"make -l 2.5.1 vet",
		"make -o vet vet",
		"make --assume-new=vet vet",
		"make -sWvet vet",
		"make -j1025 vet",
		"make --eval=MAKEFLAGS=-n vet",
		"make -sEMAKEFLAGS=-n vet",
		"make --te x.mk vet",
		"make --jobs=99999999999999999999 vet",
		"make MAKEFLAGS=-n vet",
		"make vet MAKEFLAGS+=-n",
		"make -- .SHELLFLAGS:=-nc vet",
		"make MAKEOVERRIDES=SHELL=/bin/true ci",
		"make $V=-n vet",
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

func TestMakeTargetCommandsRefuseControlVariables(t *testing.T) {
	for _, tt := range []struct {
		name         string
		makefile     string
		wantVariable string
	}{
		{name: "a Makefile with appended MAKEFLAGS", makefile: "MAKEFLAGS += -n\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a Makefile with overriding MAKEFLAGS", makefile: "override MAKEFLAGS := -n\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a Makefile with exported GNUMAKEFLAGS", makefile: "export GNUMAKEFLAGS = -n\nvet:\n\tgo vet ./...\n", wantVariable: "GNUMAKEFLAGS"},
		{name: "a Makefile with MFLAGS", makefile: "MFLAGS=-n\nvet:\n\tgo vet ./...\n", wantVariable: "MFLAGS"},
		{name: "a Makefile with MAKE", makefile: "MAKE := true\nvet:\n\tgo vet ./...\n", wantVariable: "MAKE"},
		{name: "a Makefile with MAKEOVERRIDES", makefile: "MAKEOVERRIDES := SHELL=/bin/true\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEOVERRIDES"},
		{name: "a Makefile with recipe prefix", makefile: ".RECIPEPREFIX := >\nvet:\n\tgo vet ./...\n", wantVariable: ".RECIPEPREFIX"},
		{name: "a Makefile with extra prerequisites", makefile: ".EXTRA_PREREQS := lint\nvet:\n\tgo vet ./...\n", wantVariable: ".EXTRA_PREREQS"},
		{name: "a Makefile with target-specific MAKEFLAGS", makefile: "vet: MAKEFLAGS := -n\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a Makefile with target-specific override", makefile: "vet: override MAKEFLAGS += -n\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a Makefile with defined MAKEFLAGS", makefile: "define MAKEFLAGS\n-n\nendef\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a Makefile with overriding define", makefile: "override define MAKEFLAGS =\n-n\nendef\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a Makefile with continued assignment", makefile: "MAKEFLAGS \\\n+= -n\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a Makefile with computed name", makefile: "$(M) += -n\nvet:\n\tgo vet ./...\n", wantVariable: "$(M)"},
		{name: "a Makefile with exported name", makefile: "export MAKEFLAGS\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a Makefile with unexported name", makefile: "unexport MAKEFILES\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFILES"},
		{name: "a Makefile with privately exported name", makefile: "private export FOO MAKEFLAGS # why\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a Makefile with computed exported name", makefile: "export $(VARS)\nvet:\n\tgo vet ./...\n", wantVariable: "$(VARS)"},
		{name: "a Makefile with assignment in a conditional", makefile: "ifdef X\nMAKEFLAGS=-n\nendif\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a Makefile with tab assignment before any rule", makefile: "\tMAKEFLAGS := -n\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a recipe with a leading assignment", makefile: "ci:\n\tMAKEFLAGS=-n $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a recipe with a silenced assignment", makefile: "ci:\n\t@MAKEFLAGS=-n $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a recipe with an export", makefile: "ci:\n\texport MAKEFLAGS=-n; $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a recipe with an export in a conditional", makefile: "ci:\n\tif true; then export MAKEFLAGS=-n; fi; $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a recipe with an env wrapper", makefile: "ci:\n\tenv MAKE=true $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: "MAKE"},
		{name: "a recipe with a command-line variable", makefile: "ci:\n\t$(MAKE) MAKEFLAGS=-n vet\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a recipe with a computed command-line name", makefile: "ci:\n\t$(MAKE) $(V)=-n vet\nvet:\n\tgo vet ./...\n", wantVariable: "$(V)"},
		{name: "a recipe with a computed env name", makefile: "ci:\n\tenv $(V)=-n $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: "$(V)"},
		{name: "a recipe with a computed exported name", makefile: "ci:\n\texport $(V)=-n; $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: "$(V)"},
		{name: "a recipe with an export in a case arm", makefile: "ci:\n\tcase x in x) export MAKEFLAGS=-n;; esac; $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a recipe with an export in a bracketed case arm", makefile: "ci:\n\tcase x in (x) export MAKEFLAGS=-n;; esac; $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a recipe with an export in a later case arm", makefile: "ci:\n\tcase x in y) true;; x) export MAKEFLAGS=-n;; esac; $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a recipe with an export in a spaced case arm", makefile: "ci:\n\tcase x in x ) export MAKEFLAGS=-n;; esac; $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a recipe with an export in a spaced function", makefile: "ci:\n\tf () { export MAKEFLAGS=-n; }; f; $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a recipe with an export glued to a case pattern", makefile: "ci:\n\tcase x in x)export MAKEFLAGS=-n;; esac; $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a recipe with an export glued to a function header", makefile: "ci:\n\tf(){ export MAKEFLAGS=-n; }; f; $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a recipe with an export after a background job", makefile: "ci:\n\ttrue & export MAKEFLAGS=-n; $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a recipe with an export after &> as dash reads it", makefile: "ci:\n\ttrue &>/dev/null export MAKEFLAGS=-n; $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a recipe with an export after a redirection", makefile: "ci:\n\t>/dev/null export MAKEFLAGS=-n; $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a recipe with eval", makefile: "ci:\n\teval 'export MAKEFLAGS=-n'; $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: `a variable through "eval"`},
		{name: "a recipe that sources a file", makefile: "ci:\n\t. ./vars.sh; $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: `a variable through "."`},
		{name: "a recipe with a loop variable", makefile: "ci:\n\tfor MAKEFLAGS in -n; do :; done; $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a recipe with read", makefile: "ci:\n\tread MAKEFLAGS < flags; $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a recipe with printf -v", makefile: "ci:\n\tprintf -v MAKEFLAGS -- -n; $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a recipe with an assigning expansion", makefile: "ci:\n\t: $${MAKEFLAGS:=-n}; $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a recipe with getopts after the end of the options", makefile: "ci:\n\tgetopts -- n MAKEFLAGS -n; $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: "MAKEFLAGS"},
		{name: "a recipe with an indirect assigning expansion", makefile: "ci:\n\tr=MAKEFLAGS; : $${!r:=-n}; $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: `a variable through "${!...}"`},
		{name: "a recipe with an indirect assignment in a prefix", makefile: "ci:\n\tr=MAKEFLAGS; FOO=$${!r:=-n} $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: `a variable through "${!...}"`},
		{name: "a recipe with a name glued to a redirection", makefile: "ci:\n\tread GNUMAKEFLAGS<flags; $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: "GNUMAKEFLAGS"},
		{name: "a recipe with printf -v glued to a redirection", makefile: "ci:\n\tprintf -vMFLAGS>/dev/null -- -n; $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: "MFLAGS"},
		{name: "a recipe with a non-assigning indirect expansion", makefile: "ci:\n\tr=FOO; : $${!r:-x} $${!r}; $(MAKE) vet\nvet:\n\tgo vet ./...\n"},
		{name: "a recipe with a trap on a signal", makefile: "ci:\n\ttrap 'export MAKEFLAGS=-n' DEBUG; $(MAKE) vet\nvet:\n\tgo vet ./...\n", wantVariable: `a variable through "trap"`},
		{name: "a recipe with a trap on exit", makefile: "ci:\n\ttrap 'rm -rf \"$$dir\"' EXIT; $(MAKE) vet\nvet:\n\tgo vet ./...\n"},
		{name: "a recipe with read of an array", makefile: "ci:\n\tread -r -a targets <<< \"$$TARGETS\"; $(MAKE) vet\nvet:\n\tgo vet ./...\n"},
		{name: "a plain variable", makefile: "FUZZTIME ?= 30s\nci:\n\t$(MAKE) vet\nvet:\n\tgo vet ./...\n"},
		{name: "a plain export", makefile: "export FUZZTIME\nci:\n\t$(MAKE) vet\nvet:\n\tgo vet ./...\n"},
		{name: "a bare export", makefile: "export\nci:\n\t$(MAKE) vet\nvet:\n\tgo vet ./...\n"},
		{name: "a conditional that compares with =", makefile: "ifneq ($(FUZZTIME),a=b)\nendif\nci:\n\t$(MAKE) vet\nvet:\n\tgo vet ./...\n"},
		{name: "shell settings", makefile: "SHELL := /bin/bash\n.SHELLFLAGS := -ec\nci:\n\t$(MAKE) vet\nvet:\n\tgo vet ./...\n"},
		{name: "a commented assignment", makefile: "# MAKEFLAGS=-n\nci:\n\t$(MAKE) vet\nvet:\n\tgo vet ./...\n"},
		{name: "an inline recipe", makefile: "other: ; $(GO) x=1\nci:\n\t$(MAKE) vet\nvet:\n\tgo vet ./...\n"},
		{name: "a recipe with a case arm that sets nothing", makefile: "ci:\n\tcase x in x) true;; esac; $(MAKE) vet\nvet:\n\tgo vet ./...\n"},
		{name: "a recipe of another target", makefile: "other:\n\tMAKEFLAGS=-n $(MAKE) ci\nci:\n\t$(MAKE) vet\nvet:\n\tgo vet ./...\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			target := "vet"
			if strings.Contains(tt.makefile, "ci:\n") {
				target = "ci"
			}
			commands, problems := makeTargetCommands(tt.makefile, target)
			_, matched := extractCommandPatterns(commands, isGoVetCommand, false)
			if tt.wantVariable == "" {
				require.Empty(t, problems)
				require.Equal(t, 1, matched)
				return
			}
			require.Len(t, problems, 1)
			require.Contains(t, problems[0], "sets "+tt.wantVariable+", which the guard does not read")
			require.Zero(t, matched, "a recipe that make may not run is credited")
		})
	}
}

func TestMakeTargetCommandsRefuseAnUnknownShell(t *testing.T) {
	const shellProblem = "the Makefile's shell may run other code first or nothing at all"
	for _, tt := range []struct {
		name     string
		makefile string
		want     []string
	}{
		{name: "a bash startup file", makefile: "SHELL := /bin/bash\nexport BASH_ENV := benv\nvet:\n\tgo vet ./...\n", want: []string{shellProblem}},
		{name: "shell flags that run nothing", makefile: ".SHELLFLAGS := -nc\nvet:\n\tgo vet ./...\n", want: []string{shellProblem}},
		{
			name:     "an unknown shell keeps the other problems in order",
			makefile: "SHELL := /bin/zsh\nvet:\n\tgo vet ./...\nvet:\n\tgo vet ./x\n",
			want:     []string{shellProblem, `make target "vet" may run a recipe from another rule`},
		},
		{
			name:     "an unknown target is still reported",
			makefile: "SHELL := /bin/zsh\nlint:\n\tgolangci-lint run\n",
			want:     []string{shellProblem, `unknown make target "vet"`},
		},
		{
			name:     "a control variable is the one problem when it also makes the shell unknown",
			makefile: ".RECIPEPREFIX := >\nvet:\n\tgo vet ./...\n",
			want:     []string{"the Makefile sets .RECIPEPREFIX, which the guard does not read"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			commands, problems := makeTargetCommands(tt.makefile, "vet")
			require.Empty(t, commands)
			require.Equal(t, tt.want, problems)
		})
	}
}

func TestTrimShellPrefixDropsRedirections(t *testing.T) {
	for _, tt := range []struct {
		name  string
		words []string
		want  []string
	}{
		{name: "a redirection with its target", words: []string{">/dev/null", "export", "X=1"}, want: []string{"export", "X=1"}},
		{name: "a numbered redirection", words: []string{"2>/dev/null", "X=1", "make"}, want: []string{"X=1", "make"}},
		{name: "an operator and its target", words: []string{">", "/dev/null", "export", "X=1"}, want: []string{"export", "X=1"}},
		{name: "a numbered operator and its target", words: []string{"2>>", "log", "make"}, want: []string{"make"}},
		{name: "both streams", words: []string{"&>", "log", "make"}, want: []string{"make"}},
		{name: "both streams glued to the target", words: []string{"&>>log", "make"}, want: []string{"make"}},
		{name: "a here-string operator and its word", words: []string{"<<<", "x", "make"}, want: []string{"make"}},
		{name: "a descriptor duplication holds its target", words: []string{"2>&1", "export", "X=1"}, want: []string{"export", "X=1"}},
		{name: "a descriptor duplication to a descriptor", words: []string{">&2", "export", "X=1"}, want: []string{"export", "X=1"}},
		{name: "a descriptor close", words: []string{"<&-", "export", "X=1"}, want: []string{"export", "X=1"}},
		{name: "a duplication operator and its target", words: []string{">&", "2", "make"}, want: []string{"make"}},
		{name: "two redirections", words: []string{">/dev/null", "2>&1", "make"}, want: []string{"make"}},
		{name: "a redirection after the command stays", words: []string{"make", ">/dev/null"}, want: []string{"make", ">/dev/null"}},
		{name: "a redirection that ends the words", words: []string{">"}, want: nil},
		{name: "no redirection", words: []string{"export", "X=1"}, want: []string{"export", "X=1"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := trimShellPrefix(tt.words)
			if len(tt.want) == 0 {
				require.Empty(t, got)
				return
			}
			require.Equal(t, tt.want, got)
		})
	}
}

func TestNamedSettings(t *testing.T) {
	for _, tt := range []struct {
		name    string
		command string
		want    []string
	}{
		{name: "read names", command: "read a b c", want: []string{"a", "b", "c"}},
		{name: "read with raw and no-split options", command: "read -r -s line", want: []string{"line"}},
		{name: "read with a prompt value", command: "read -p prompt line", want: []string{"line"}},
		{name: "read with a clustered prompt", command: "read -rp prompt line", want: []string{"line"}},
		{name: "read with an attached prompt", command: "read -rpprompt line", want: []string{"line"}},
		{name: "read with an attached count", command: "read -n1 line", want: []string{"line"}},
		{name: "read with a separate count", command: "read -n 1 line", want: []string{"line"}},
		{name: "read with an empty delimiter", command: "read -d '' line", want: []string{"line"}},
		{name: "read of an array", command: "read -r -a targets", want: nil},
		{name: "read of an array in a cluster", command: "read -ra targets", want: nil},
		{name: "read after the end of the options", command: "read -r -- -x y", want: []string{"-x", "y"}},
		{name: "read with a redirection and its target", command: "read -r < flags line", want: []string{"line"}},
		{name: "read with a glued redirection", command: "read -r line <flags", want: []string{"line"}},
		{name: "read with a here-string", command: "read line <<< -n", want: []string{"line"}},
		{name: "read with a descriptor duplication", command: "read line 2>&1", want: []string{"line"}},
		{name: "read with a descriptor", command: "read -u 3 line", want: []string{"line"}},
		{name: "read without a name", command: "read -r", want: nil},
		{name: "printf with a name", command: "printf -v name -- x", want: []string{"name"}},
		{name: "printf with an attached name", command: "printf -vname -- x", want: []string{"name"}},
		{name: "printf without -v", command: "printf '%s' x", want: nil},
		{name: "printf after the end of the options", command: "printf -- -v name", want: nil},
		{name: "getopts", command: "getopts ab: opt -a", want: []string{"opt"}},
		{name: "getopts without a name", command: "getopts ab:", want: nil},
		{name: "getopts after the end of the options", command: "getopts -- ab: opt -a", want: []string{"opt"}},
		{name: "getopts after the end of the options without a name", command: "getopts -- ab:", want: nil},
		{name: "getopts with only the end of the options", command: "getopts --", want: nil},
		{name: "getopts with a name glued to a redirection", command: "getopts ab: opt>/dev/null -a", want: []string{"opt"}},
		{name: "read with a name glued to a redirection", command: "read GNUMAKEFLAGS<flags", want: []string{"GNUMAKEFLAGS"}},
		{name: "read with a name glued to a here-string", command: "read -r BASH_ENV<<<x", want: []string{"BASH_ENV"}},
		{name: "read with a name glued to a descriptor", command: "read a b2>/dev/null", want: []string{"a", "b2"}},
		{name: "read with a name glued to both streams", command: "read GNUMAKEFLAGS&>/dev/null", want: []string{"GNUMAKEFLAGS"}},
		{name: "printf with an attached name and a redirection", command: "printf -vGNUMAKEFLAGS>/dev/null -- x", want: []string{"GNUMAKEFLAGS"}},
		{name: "printf with a name and a redirection", command: "printf -v MFLAGS>/dev/null -- x", want: []string{"MFLAGS"}},
		{name: "for with a name", command: "for SHELL in x", want: []string{"SHELL"}},
		{name: "for", command: "for d in a b", want: []string{"d"}},
		{name: "for with an arithmetic header", command: "for ((i", want: nil},
		{name: "select", command: "select d in a b", want: []string{"d"}},
		{name: "another command", command: "echo read x", want: nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, namedSettings(gatePatterns(tt.command)[0]))
		})
	}
}

func TestIndirectSetting(t *testing.T) {
	for _, tt := range []struct {
		command string
		want    string
	}{
		{command: "eval x", want: "eval"},
		{command: "source f", want: "source"},
		{command: ". f", want: "."},
		{command: "alias x=y", want: "alias"},
		{command: "mapfile -C cb x", want: "mapfile -C"},
		{command: "readarray -tC cb x", want: "readarray -C"},
		{command: "mapfile -t x", want: ""},
		{command: "declare -n r=x", want: "declare -n"},
		{command: "typeset -xn r=x", want: "typeset -n"},
		{command: "local -n r=x", want: "local -n"},
		{command: "declare -x r=x", want: ""},
		{command: "declare -- n", want: ""},
		{command: "declare -x -- -n", want: ""},
		{command: "export -n r", want: ""},
		{command: "trap cb DEBUG", want: "trap"},
		{command: "trap cb ERR", want: "trap"},
		{command: "trap cb USR1", want: "trap"},
		{command: "trap cb EXIT USR1", want: "trap"},
		{command: "trap -- cb USR1", want: "trap"},
		{command: "trap cb EXIT", want: ""},
		{command: "trap cb exit", want: ""},
		{command: "trap cb 0", want: ""},
		{command: "trap cb SIGEXIT", want: ""},
		{command: "trap - USR1", want: ""},
		{command: "trap '' USR1", want: ""},
		{command: "trap -p", want: ""},
		{command: "trap -l", want: ""},
		{command: "trap", want: ""},
		{command: "echo eval", want: ""},
	} {
		t.Run(tt.command, func(t *testing.T) {
			require.Equal(t, tt.want, indirectSetting(gatePatterns(tt.command)[0]))
		})
	}
	require.Equal(t, "", indirectSetting(nil))
}

func TestIndirectAssignedExpansion(t *testing.T) {
	for _, tt := range []struct {
		word string
		want bool
	}{
		{word: "${!r:=-n}", want: true},
		{word: "${!r=-n}", want: true},
		{word: "${!r[0]:=-n}", want: true},
		{word: "${!r[i+1]=-n}", want: true},
		{word: "${!1:=-n}", want: true},
		{word: "FOO=${!r:=-n}", want: true},
		{word: `"${!r:=-n}"`, want: true},
		{word: "x${!r:=-n}y", want: true},
		{word: "${!r}"},
		{word: "${!r:-x}"},
		{word: "${!r:+x}"},
		{word: "${!r:?x}"},
		{word: "${!r#=}"},
		{word: "${!r%=}"},
		{word: "${!r/=/x}"},
		{word: "${!r[@]}"},
		{word: "${!prefix*}"},
		{word: "${r:=x}"},
		{word: "${r=x}"},
		{word: "$!r=x"},
		{word: "${!}"},
	} {
		t.Run(tt.word, func(t *testing.T) {
			require.Equal(t, tt.want, indirectAssignedExpansion.MatchString(tt.word))
		})
	}
}

func TestMakeTargetCommandsCountABackgroundedListForNothing(t *testing.T) {
	const vet = "vet:\n\tgo vet ./...\n"
	for _, tt := range []struct {
		name         string
		makefile     string
		target       string
		wantProblems []string
		wantCommands [][]string
	}{
		{
			name:         "a backgrounded recursive make is a problem",
			makefile:     "ci:\n\t$(MAKE) vet &\n" + vet,
			target:       "ci",
			wantProblems: []string{`make target "ci" runs "$(MAKE) vet", which runs in the background, so its exit status is lost`},
		},
		{
			name:         "a recursive make backgrounded with a descriptor duplication",
			makefile:     "ci:\n\t$(MAKE) vet 2>&1 &\n" + vet,
			target:       "ci",
			wantProblems: []string{`make target "ci" runs "$(MAKE) vet 2>&1", which runs in the background, so its exit status is lost`},
		},
		{
			name:     "a backgrounded recipe command counts for nothing",
			makefile: "vet:\n\tgo vet ./... &\n",
			target:   "vet",
		},
		{
			name:         "a backgrounded brace group holds a recursive make",
			makefile:     "ci:\n\t{ $(MAKE) vet; } &\n" + vet,
			target:       "ci",
			wantProblems: []string{`make target "ci" runs "{ $(MAKE) vet", which runs in the background, so its exit status is lost`},
		},
		{
			name:         "a backgrounded subshell holds a recursive make",
			makefile:     "ci:\n\t($(MAKE) vet; true) &\n" + vet,
			target:       "ci",
			wantProblems: []string{`make target "ci" runs "($(MAKE) vet", which runs in the background, so its exit status is lost`},
		},
		{
			name:         "a backgrounded redirected subshell holds a recursive make",
			makefile:     "ci:\n\t($(MAKE) vet; true) >log 2>&1 &\n" + vet,
			target:       "ci",
			wantProblems: []string{`make target "ci" runs "($(MAKE) vet", which runs in the background, so its exit status is lost`},
		},
		{
			name:         "a redirected subshell after a recursive make runs here",
			makefile:     "ci:\n\t$(MAKE) vet && (true; true) >log; true\n" + vet,
			target:       "ci",
			wantCommands: [][]string{{"go", "vet", "./..."}, {"true"}, {"true)", ">log"}, {"true"}},
		},
		{
			name:         "a backgrounded one-command subshell holds a recursive make",
			makefile:     "ci:\n\t($(MAKE) vet) &\n" + vet,
			target:       "ci",
			wantProblems: []string{`make target "ci" runs "($(MAKE) vet)", which runs in the background, so its exit status is lost`},
		},
		{
			name:         "a wrapped recursive make in the background",
			makefile:     "ci:\n\tnice $(MAKE) vet &\n" + vet,
			target:       "ci",
			wantProblems: []string{`make target "ci" runs "nice $(MAKE) vet", which runs in the background, so its exit status is lost`},
		},
		{
			name:         "a backgrounded group in an and-or list holds a recursive make",
			makefile:     "ci:\n\t{ $(MAKE) vet; } && true &\n" + vet,
			target:       "ci",
			wantProblems: []string{`make target "ci" runs "{ $(MAKE) vet", which runs in the background, so its exit status is lost`},
		},
		{
			name:     "a backgrounded brace group counts for nothing",
			makefile: "vet:\n\t{ go vet ./...; } &\n",
			target:   "vet",
		},
		{
			name:     "a backgrounded subshell counts for nothing",
			makefile: "vet:\n\t(go vet ./...; true) &\n",
			target:   "vet",
		},
		{
			name:     "a backgrounded nested group counts for nothing",
			makefile: "vet:\n\t{ { go vet ./...; }; } &\n",
			target:   "vet",
		},
		{
			name:         "a brace group that runs here counts",
			makefile:     "ci:\n\t{ $(MAKE) vet; }; sleep 1 &\n" + vet,
			target:       "ci",
			wantCommands: [][]string{{"go", "vet", "./..."}},
		},
		{
			name:         "a command after a background job runs here",
			makefile:     "ci:\n\tsleep 1 & $(MAKE) vet\n" + vet,
			target:       "ci",
			wantCommands: [][]string{{"go", "vet", "./..."}},
		},
		{
			name:         "a recipe command ahead of a background job counts",
			makefile:     "ci:\n\tgo vet ./...; sleep 1 &\n",
			target:       "ci",
			wantCommands: [][]string{{"go", "vet", "./..."}},
		},
		{
			name:         "a descriptor duplication is no background job",
			makefile:     "ci:\n\tgo vet ./... 2>&1\n\t$(MAKE) vet >&2\n" + vet,
			target:       "ci",
			wantProblems: []string{`unknown make target ">&2"`},
			wantCommands: [][]string{{"go", "vet", "./...", "2>&1"}, {"go", "vet", "./..."}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			commands, problems := makeTargetCommands(tt.makefile, tt.target)
			require.Equal(t, tt.wantProblems, problems)
			require.Equal(t, tt.wantCommands, commands)
		})
	}
}

func TestMakeTargetCommandsAcceptTheRealMakefile(t *testing.T) {
	makefile, err := os.ReadFile("../../Makefile")
	require.NoError(t, err)
	_, found := makefileControlAssignment(string(makefile))
	require.False(t, found)
	for _, rule := range makefileRuleLines(string(makefile)) {
		for _, target := range rule.targets {
			if target == ".PHONY" {
				continue
			}
			_, problems := makeTargetCommands(string(makefile), target)
			require.Empty(t, problems, target)
		}
	}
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
			makefile:     "ci: FOO=vet\nci:\n\techo done\nvet:\n\tgo vet ./...\n",
			target:       "ci",
			wantCommands: [][]string{words("echo done")},
		},
		{
			name:         "a target specific assignment value is not a prerequisite",
			makefile:     "ci: FOO := vet\nci:\n\techo done\nvet:\n\tgo vet ./...\n",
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
			name:        "a recursive make with --eval is a problem",
			makefile:    "ci:\n\t$(MAKE) -E MAKEFLAGS=-n vet\nvet:\n\tgo vet ./...\n",
			target:      "ci",
			wantProblem: `make target "ci" option "-E" reads makefile text the guard does not read`,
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
		{
			name:        "a second rule with a recipe",
			makefile:    "vet:\n\tgo vet ./...\nvet:\n\tgo vet ./x\n",
			target:      "vet",
			wantProblem: `make target "vet" may run a recipe from another rule`,
		},
		{
			name:         "prerequisites merge across rule lines",
			makefile:     "vet: lint\nvet:\n\tgo vet ./...\nlint:\n\tgolangci-lint run ./...\n",
			target:       "vet",
			wantCommands: [][]string{words("golangci-lint run ./..."), words("go vet ./...")},
		},
		{
			name:        "a shell other than sh or bash is a problem",
			makefile:    "SHELL := /bin/zsh\nvet:\n\tgo vet ./...\n",
			target:      "vet",
			wantProblem: "the Makefile's shell may run other code first or nothing at all",
		},
		{
			name:        "an unknown shell keeps the other problems",
			makefile:    "SHELL := /bin/zsh\nvet:\n\tgo vet ./...\nvet:\n\tgo vet ./x\n",
			target:      "vet",
			wantProblem: `make target "vet" may run a recipe from another rule`,
		},
		{
			name:         "a repeated prerequisite runs once",
			makefile:     "ci: vet\nci: vet lint\n\techo done\nvet:\n\tgo vet ./...\nlint:\n\tgolangci-lint run\n",
			target:       "ci",
			wantCommands: [][]string{words("go vet ./..."), words("golangci-lint run"), words("echo done")},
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
