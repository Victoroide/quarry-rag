package unit

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const reporterGatePattern = "./.github/scripts/testreport"

func TestRootModuleGatesNameHiddenPackages(t *testing.T) {
	hidden := hiddenRootPackages(t)
	required := append([]string{"./..."}, hidden...)

	makefileBytes, err := os.ReadFile("../../Makefile")
	require.NoError(t, err)
	makefile := string(makefileBytes)

	workflow := readWorkflowFile(t, "ci.yml")
	codeql := readWorkflowFile(t, "codeql.yml")
	dockerfileBytes, err := os.ReadFile("../../Dockerfile")
	require.NoError(t, err)
	dockerfile := string(dockerfileBytes)

	type gateCheck struct {
		name        string
		source      string
		commandDesc string
		commands    func(t *testing.T) [][]string
		match       func([]string) bool
		defaultAll  bool
	}

	makeTargetScriptCommands := func(target string) func(t *testing.T) [][]string {
		return func(t *testing.T) [][]string {
			t.Helper()
			commands, ok := makeTargetRootCommands(makefile, target)
			require.True(t, ok, "Makefile target %q not found", target)
			return commands
		}
	}

	workflowRootCommands := func(source map[string]any, jobName string) func(t *testing.T) [][]string {
		return func(t *testing.T) [][]string {
			t.Helper()
			cmds, problems := workflowCommands(source, workflowJob(t, source, jobName), makefile)
			require.Empty(t, problems)
			return commandsInDir(cmds, ".")
		}
	}

	dockerStageCommands := func(stageName string) func(t *testing.T) [][]string {
		return func(t *testing.T) [][]string {
			t.Helper()
			commands, ok := dockerStageRootCommands(dockerfile, stageName)
			require.True(t, ok, "Dockerfile stage %q not found", stageName)
			return commands
		}
	}

	gates := []gateCheck{
		{
			name:        "make vet",
			source:      "Makefile target vet",
			commandDesc: "`go vet`",
			commands:    makeTargetScriptCommands("vet"),
			match:       isGoVetCommand,
		},
		{
			name:        "make lint",
			source:      "Makefile target lint",
			commandDesc: "`golangci-lint run`",
			commands:    makeTargetScriptCommands("lint"),
			match:       isGolangciLintRunCommand,
			defaultAll:  true,
		},
		{
			name:        "make test",
			source:      "Makefile target test",
			commandDesc: "`go test -race`",
			commands:    makeTargetScriptCommands("test"),
			match:       isGoTestRaceCommand,
		},
		{
			name:        "ci lint",
			source:      "job lint golangci-lint-action args",
			commandDesc: "`golangci-lint-action` args",
			commands:    workflowRootCommands(workflow, "lint"),
			match:       isGolangciLintRunCommand,
			defaultAll:  true,
		},
		{
			name:        "ci race",
			source:      "job test",
			commandDesc: "`go test -race` or test-shard.sh",
			commands:    workflowRootCommands(workflow, "test"),
			match: func(words []string) bool {
				return isGoTestRaceCountOneCommand(words) || isTestShardCommand(words, "race")
			},
		},
		{
			name:        "ci vulnerabilities",
			source:      "job govulncheck",
			commandDesc: "`govulncheck`",
			commands:    workflowRootCommands(workflow, "govulncheck"),
			match:       isGovulncheckCommand,
		},
		{
			name:        "ci build",
			source:      "job build",
			commandDesc: "`go build`",
			commands:    workflowRootCommands(workflow, "build"),
			match:       isGoBuildCommand,
		},
		{
			name:        "codeql build",
			source:      "CodeQL job analyze",
			commandDesc: "`go build`",
			commands:    workflowRootCommands(codeql, "analyze"),
			match:       isGoBuildCommand,
		},
		{
			name:        "docker lint vet",
			source:      "Dockerfile stage lint",
			commandDesc: "`go vet`",
			commands:    dockerStageCommands("lint"),
			match:       isGoVetCommand,
		},
		{
			name:        "docker test suite",
			source:      "Dockerfile stage test",
			commandDesc: "test-shard.sh",
			commands:    dockerStageCommands("test"),
			match:       func(words []string) bool { return isTestShardCommand(words, "image") },
		},
		{
			name:        "docker lint",
			source:      "Dockerfile stage lint",
			commandDesc: "`golangci-lint run`",
			commands:    dockerStageCommands("lint"),
			match:       isGolangciLintRunCommand,
			defaultAll:  true,
		},
	}

	for _, gate := range gates {
		t.Run(gate.name, func(t *testing.T) {
			patterns, matched := extractCommandPatterns(gate.commands(t), gate.match, gate.defaultAll)
			require.Positive(t, matched, "no %s command in %s", gate.commandDesc, gate.source)
			var missing []string
			for _, want := range required {
				if !slices.Contains(patterns, want) {
					missing = append(missing, want)
				}
			}
			require.Empty(t, missing, "%s is missing package patterns %v (found %v)", gate.source, missing, patterns)
		})
	}
}

// hiddenRootPackages returns sorted ./-prefixed root-module packages skipped by
// Go's ./... pattern (directories whose path includes a leading "." or "_").
// Both build.Default.MatchFile and go list evaluate build constraints for the
// host platform, so a directory whose Go files are all excluded by build tags
// on the current host is omitted from both sets.
func hiddenRootPackages(t *testing.T) []string {
	t.Helper()
	hidden := hiddenModulePackages(t, ".")
	require.Contains(t, hidden, reporterGatePattern,
		"module walk must see hidden package %s", reporterGatePattern)
	return hidden
}

func relativePackagePattern(root, dir string) (string, error) {
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return "", err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("directory %q is outside root %q", dir, root)
	}
	slash := filepath.ToSlash(rel)
	if slash == "." {
		return ".", nil
	}
	return "./" + slash, nil
}

func diffHiddenPackages(walked, listed map[string]struct{}) ([]string, error) {
	var missedByWalk []string
	for pkg := range listed {
		if _, ok := walked[pkg]; !ok {
			missedByWalk = append(missedByWalk, pkg)
		}
	}
	if len(missedByWalk) > 0 {
		slices.Sort(missedByWalk)
		return nil, fmt.Errorf("go list ./... found packages missing from module walk: %v", missedByWalk)
	}

	var hidden []string
	for pkg := range walked {
		if _, ok := listed[pkg]; !ok {
			hidden = append(hidden, pkg)
		}
	}
	slices.Sort(hidden)
	return hidden, nil
}

// gatePatterns tokenizes a shell script into commands and their words. It joins
// backslash-newline continuations outside single quotes, honors single and
// double quotes, skips shell comments, splits commands on newline, ";", "|",
// "|&", "&&" and "||", and drops leading NAME=value environment assignments.
func gatePatterns(script string) [][]string {
	tokenized := tokenizeShellCommands(script)
	var commands [][]string
	for _, cmd := range tokenized {
		if len(cmd.words) == 0 {
			continue
		}
		commands = append(commands, cmd.words)
	}
	return commands
}

func isEnvAssignment(word string) bool {
	name, _, ok := strings.Cut(word, "=")
	if !ok || name == "" {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if i == 0 {
			if !isShellIdentStart(c) {
				return false
			}
			continue
		}
		if !isShellIdentPart(c) {
			return false
		}
	}
	return true
}

func isShellIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isShellIdentPart(c byte) bool {
	return isShellIdentStart(c) || (c >= '0' && c <= '9')
}

func packagePatterns(words []string) []string {
	var patterns []string
	for _, w := range words {
		if w == "--" {
			break
		}
		if w == "./..." {
			patterns = append(patterns, w)
			continue
		}
		if strings.HasPrefix(w, "./") {
			trimmed := strings.TrimRight(w, "/")
			if trimmed == "." {
				patterns = append(patterns, "./")
			} else {
				patterns = append(patterns, trimmed)
			}
		}
	}
	return patterns
}

func extractGatePatterns(scripts []string, match func([]string) bool, defaultAll bool) (patterns []string, matched int) {
	var commands [][]string
	for _, script := range scripts {
		commands = append(commands, gatePatterns(script)...)
	}
	return extractCommandPatterns(commands, match, defaultAll)
}

func extractCommandPatterns(commands [][]string, match func([]string) bool, defaultAll bool) (patterns []string, matched int) {
	for _, words := range commands {
		if !match(words) {
			continue
		}
		matched++
		pats := packagePatterns(words)
		if len(pats) == 0 && defaultAll {
			pats = []string{"./..."}
		}
		patterns = append(patterns, pats...)
	}
	slices.Sort(patterns)
	return slices.Compact(patterns), matched
}

func isGoVetCommand(words []string) bool {
	return len(words) >= 2 && words[0] == "go" && words[1] == "vet"
}

// isGoBuildCommand matches a package build. A build with -o writes a binary,
// so it is not a package gate and its output path is not a package pattern.
func isGoBuildCommand(words []string) bool {
	if len(words) < 2 || words[0] != "go" || words[1] != "build" {
		return false
	}
	for _, arg := range words[2:] {
		if arg == "--" {
			break
		}
		if arg == "-o" || arg == "--o" || strings.HasPrefix(arg, "-o=") || strings.HasPrefix(arg, "--o=") {
			return false
		}
	}
	return true
}

func isGolangciLintRunCommand(words []string) bool {
	return len(words) >= 2 && words[0] == "golangci-lint" && words[1] == "run"
}

func isGoTestRaceCommand(words []string) bool {
	return len(words) >= 2 && words[0] == "go" && words[1] == "test" && hasGoBoolFlag(words[2:], "race")
}

func isGoTestRaceCountOneCommand(words []string) bool {
	return isGoTestRaceCommand(words) && hasGoValueFlag(words[2:], "count", "1")
}

// isTestShardCommand matches the script that chooses the packages of one shard
// of suite. TestShardsRunEveryPackageOnce checks that go test gets its output.
func isTestShardCommand(words []string, suite string) bool {
	return len(words) >= 3 && words[0] == "sh" && words[1] == testShardScript && words[2] == suite
}

func isGovulncheckCommand(words []string) bool {
	return len(words) >= 1 && words[0] == "govulncheck"
}

func hasGoBoolFlag(args []string, name string) bool {
	enabled := false
	for _, arg := range args {
		if arg == "--" {
			break
		}
		switch arg {
		case "-" + name, "--" + name, "-" + name + "=true", "--" + name + "=true":
			enabled = true
		case "-" + name + "=false", "--" + name + "=false":
			enabled = false
		}
	}
	return enabled
}

func hasGoValueFlag(args []string, name, want string) bool {
	var got string
	found := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if val, ok := strings.CutPrefix(arg, "-"+name+"="); ok {
			got, found = val, true
			continue
		}
		if val, ok := strings.CutPrefix(arg, "--"+name+"="); ok {
			got, found = val, true
			continue
		}
		if (arg == "-"+name || arg == "--"+name) && i+1 < len(args) {
			i++
			got, found = args[i], true
		}
	}
	return found && got == want
}

// dockerInstruction is one Dockerfile instruction with its continuation lines
// joined; keyword is in upper case. args is the text after the name as
// BuildKit's flag reader receives it (dockerFlags), which may start with white
// space other than blanks.
type dockerInstruction struct {
	keyword string
	args    string
}

// dockerfileInstructions returns the instructions of stage as scanDockerfile
// reads them, each split by dockerSplitInstruction. Heredoc bodies and
// delimiter lines are not instructions.
func dockerfileInstructions(stage string) []dockerInstruction {
	_, joined, _, _ := scanDockerfile(dockerLines(stage))

	var instructions []dockerInstruction
	for _, instr := range joined {
		name, args := dockerSplitInstruction(instr)
		if name == "" {
			continue
		}
		instructions = append(instructions, dockerInstruction{keyword: strings.ToUpper(name), args: args})
	}
	return instructions
}

func dockerfileRunScripts(stage string) []string {
	var scripts []string
	for _, instr := range dockerfileInstructions(stage) {
		if instr.keyword != "RUN" {
			continue
		}
		if _, script := dockerFlags(instr.args); script != "" {
			scripts = append(scripts, script)
		}
	}
	return scripts
}

// dockerStageState is what a stage knows while its instructions run: the
// working directory and the directory the build context was copied to, both
// absolute and empty when unknown, whether RUN uses sh or bash with only known
// options, and whether ENV or ARG may set a shell startup name
// (isShellStartupName).
type dockerStageState struct {
	workdir    string
	root       string
	shellKnown bool
	startupEnv bool
}

// dir returns the working directory relative to the copied build context, or
// "" when a RUN command cannot be placed in the repository.
func (s dockerStageState) dir() string {
	switch {
	case !s.shellKnown || s.startupEnv || s.workdir == "" || s.root == "":
		return ""
	case s.workdir == s.root:
		return "."
	}
	rel, below := strings.CutPrefix(s.workdir, strings.TrimSuffix(s.root, "/")+"/")
	if !below {
		return ""
	}
	return rel
}

// dockerPath resolves a WORKDIR path or a COPY or ADD destination against
// workdir after reading it as BuildKit's lexer does (dockerLexWord). A value
// that holds "$" is unknown.
func dockerPath(workdir, target string) string {
	if strings.Contains(target, "$") {
		return ""
	}
	target = dockerLexWord(target)
	switch {
	case path.IsAbs(target):
		return path.Clean(target)
	case workdir == "":
		return ""
	}
	return path.Join(workdir, target)
}

// isDockerContextRoot reports whether a COPY or ADD source is the whole build
// context, "." or "./", as BuildKit's lexer reads it. A source that holds "$"
// is unknown.
func isDockerContextRoot(source string) bool {
	if strings.Contains(source, "$") {
		return false
	}
	word := dockerLexWord(source)
	return word == "." || word == "./"
}

// resolveDockerStage runs the instructions of stages[index], starting from the
// final state of the stage its FROM names (dockerParentStage), after the ONBUILD
// instructions of that stage, and returns the state after them with the commands
// of its shell-form RUN instructions, a trigger's included.
func resolveDockerStage(stages []dockerNamedStage, index int) (dockerStageState, []stepCommand) {
	var state dockerStageState
	var commands []stepCommand
	for i, instr := range dockerfileInstructions(stages[index].text) {
		if instr.keyword != "FROM" {
			commands = append(commands, state.apply(instr)...)
			continue
		}
		// A later FROM opens a stage that dockerStageList does not name.
		if i > 0 {
			return state, commands
		}
		state = dockerStageState{shellKnown: true}
		_, image, _, _ := dockerFromArgs(instr.args)
		parent, ok := dockerParentStage(stages, index, image)
		if !ok {
			continue
		}
		state, _ = resolveDockerStage(stages, parent)
		for _, trigger := range dockerOnbuildTriggers(stages[parent].text) {
			commands = append(commands, state.apply(trigger)...)
		}
	}
	return state, commands
}

// apply runs instr on the stage state as BuildKit does, reading its arguments
// after the flags (dockerFlags), and returns the commands of a shell-form RUN.
func (s *dockerStageState) apply(instr dockerInstruction) []stepCommand {
	flags, args := dockerFlags(instr.args)
	fields := strings.Fields(args)
	switch instr.keyword {
	case "WORKDIR":
		s.workdir = dockerPath(s.workdir, args)
	case "COPY", "ADD":
		fromStage := slices.ContainsFunc(flags, func(flag string) bool {
			return strings.HasPrefix(flag, "--from=")
		})
		if !fromStage && len(fields) == 2 && isDockerContextRoot(fields[0]) {
			s.root = dockerPath(s.workdir, fields[1])
		}
	case "SHELL":
		var shell []string
		s.shellKnown = json.Unmarshal([]byte(args), &shell) == nil && isDockerPosixShell(shell)
	case "ENV", "ARG":
		s.startupEnv = s.startupEnv || len(mentionedShellStartupNames(instr.args)) > 0 ||
			dockerKeyRewritten(instr.keyword, args)
	case "RUN":
		if args == "" || strings.HasPrefix(args, "[") {
			return nil
		}
		dir := s.dir()
		if dockerMountsSetShellStartup(flags) {
			dir = ""
		}
		resolved, _ := resolveShellCommands(dir, tokenizeShellCommands(args), true, nil)
		return resolved
	}
	return nil
}

// dockerKeyRewritten reports whether BuildKit may set an ENV or ARG name other
// than the one written, because it expands references and removes quotes and
// backslashes in names. The legacy "ENV name value" form has one name.
func dockerKeyRewritten(keyword, args string) bool {
	words, _ := dockerWords(args, false)
	if keyword == "ENV" && len(words) > 0 && !strings.Contains(words[0], "=") {
		words = words[:1]
	}
	return slices.ContainsFunc(words, func(word string) bool {
		name, _, _ := strings.Cut(word, "=")
		return strings.ContainsAny(name, `$"'\`)
	})
}

// isDockerPosixShell reports whether a SHELL array is sh or bash with known
// options that ends by reading its command string, so that it runs only the
// text of a shell-form RUN.
func isDockerPosixShell(shell []string) bool {
	return len(shell) >= 2 && slices.Contains([]string{"/bin/sh", "sh", "/bin/bash", "bash"}, shell[0]) &&
		isPosixCommandStringOption(shell[len(shell)-1]) && posixShellOptionsKnown(shell[1:len(shell)-1])
}

// dockerStageRootCommands returns the commands of the RUN instructions of the
// Dockerfile's stage name that run in the directory the build context was copied
// to. As BuildKit does for a target, it builds the last stage of that name,
// compared without case. ok is false when no stage has that name.
func dockerStageRootCommands(dockerfile, name string) ([][]string, bool) {
	stages := dockerStageList(dockerfile)
	for index := len(stages) - 1; index >= 0; index-- {
		if strings.EqualFold(stages[index].name, name) {
			_, commands := resolveDockerStage(stages, index)
			return commandsInDir(commands, "."), true
		}
	}
	return nil, false
}

// makeRecipesKnown reports whether make runs target's recipe as this reader
// reads it: with a known shell and with no other rule that may give target a
// recipe.
func makeRecipesKnown(makefile, target string) bool {
	return makefileShellKnown(makefile) && !makefileRuleAmbiguous(makefile, target)
}

// makeTargetRootCommands returns the commands of target's recipe that run in
// the repository root. make runs each recipe line in its own shell, which
// starts in the root, unless the makefile declares .ONESHELL. When make may
// run another recipe for target, or the makefile sets a make control variable,
// every command is in an unknown directory.
func makeTargetRootCommands(makefile, target string) ([][]string, bool) {
	_, scripts, ok := makefileRuleSteps(makefile, target)
	if !ok {
		return nil, false
	}
	if makefileOneShell(makefile) {
		scripts = []string{strings.Join(scripts, "\n")}
	}
	dir := "."
	_, controlled := makefileControlAssignment(makefile)
	if controlled || !makeRecipesKnown(makefile, target) {
		dir = ""
	}
	var commands []stepCommand
	for _, script := range scripts {
		resolved, _ := resolveShellCommands(dir, tokenizeShellCommands(script), true, nil)
		commands = append(commands, resolved...)
	}
	return commandsInDir(commands, "."), true
}

func TestGateCommandPatterns(t *testing.T) {
	t.Run("tokenizer handles continuations quotes pipes env prefixes chains and comments", func(t *testing.T) {
		script := strings.Join([]string{
			"# go test -race -count=1 ./.github/scripts/testreport",
			"FOO=1 BAR=2",
			"CGO_ENABLED=1 GOFLAGS='' go test -race -count=1 -run '^$' \\",
			"  ./... ./.github/scripts/testreport 2>&1 | \"$RUNNER_TEMP/testreport\" -flag \"a b\" && echo ./.github/scripts/testreport",
			"go vet ./... # ./.github/scripts/testreport",
			"govulncheck ./... || govulncheck ./.github/scripts/testreport; golangci-lint run --config=.golangci.yml",
		}, "\n")

		got := gatePatterns(script)
		want := [][]string{
			{"go", "test", "-race", "-count=1", "-run", "^$", "./...", "./.github/scripts/testreport", "2>&1"},
			{"$RUNNER_TEMP/testreport", "-flag", "a b"},
			{"echo", "./.github/scripts/testreport"},
			{"go", "vet", "./..."},
			{"govulncheck", "./..."},
			{"govulncheck", "./.github/scripts/testreport"},
			{"golangci-lint", "run", "--config=.golangci.yml"},
		}
		require.Equal(t, want, got)
	})

	tests := []struct {
		name        string
		scripts     []string
		match       func([]string) bool
		defaultAll  bool
		want        []string
		wantMatched int
	}{
		{
			name: "comment and echo are ignored",
			scripts: []string{
				"# go vet ./... ./.github/scripts/testreport\n" +
					"echo ./.github/scripts/testreport\n" +
					"go vet ./...\n",
			},
			match:       isGoVetCommand,
			want:        []string{"./..."},
			wantMatched: 1,
		},
		{
			name: "benchmark without race is excluded from ci race",
			scripts: []string{
				"go test -run '^$' -bench '^BenchmarkDiagnosticSpillPeakRSS$' -benchtime=1x ./.github/scripts/testreport\n" +
					"go test -race -count=1 -parallel=4 -json ./... | \"$RUNNER_TEMP/testreport\"\n",
			},
			match:       isGoTestRaceCountOneCommand,
			want:        []string{"./..."},
			wantMatched: 1,
		},
		{
			name: "ci race unions separate steps with race and count=1",
			scripts: []string{
				"go test -race -count=1 ./.github/scripts/testreport\n" +
					"go test -run '^$' -bench '^BenchmarkDiagnosticSpillPeakRSS$' -benchtime=1x ./.github/scripts/testreport\n",
				"go test -race -count=1 -parallel=4 -timeout=10m -json ./... |\n  \"$RUNNER_TEMP/testreport\" -diagnostic-spill\n",
			},
			match:       isGoTestRaceCountOneCommand,
			want:        []string{"./...", "./.github/scripts/testreport"},
			wantMatched: 2,
		},
		{
			name: "lint with no explicit patterns counts as ./... only",
			scripts: []string{
				"golangci-lint run --config=.golangci.yml",
			},
			match:       isGolangciLintRunCommand,
			defaultAll:  true,
			want:        []string{"./..."},
			wantMatched: 1,
		},
		{
			name: "removed or renamed gate command matches zero commands",
			scripts: []string{
				"go build ./...",
			},
			match:       isGoTestRaceCountOneCommand,
			want:        nil,
			wantMatched: 0,
		},
		{
			name: "continuation and env prefix on docker test suite",
			scripts: []string{
				"CGO_ENABLED=1 go test \\\n  -short ./... \\\n  ./.github/scripts/testreport -count=1 -race",
			},
			match:       isGoTestRaceCommand,
			want:        []string{"./...", "./.github/scripts/testreport"},
			wantMatched: 1,
		},
		{
			name: "arguments after -- are not package patterns",
			scripts: []string{
				"go test -race -count=1 ./... -- ./.github/scripts/testreport",
			},
			match:       isGoTestRaceCountOneCommand,
			want:        []string{"./..."},
			wantMatched: 1,
		},
		{
			name: "go build names the hidden package",
			scripts: []string{
				"go build ./... ./.github/scripts/testreport",
			},
			match:       isGoBuildCommand,
			want:        []string{"./...", "./.github/scripts/testreport"},
			wantMatched: 1,
		},
		{
			name: "go build with -o is not a package gate",
			scripts: []string{
				"go build -o ./bin/server ./cmd/server\ngo build -o=./x ./...\ngo build --o ./y ./...\n",
			},
			match:       isGoBuildCommand,
			want:        nil,
			wantMatched: 0,
		},
		{
			name: "go build without patterns names nothing",
			scripts: []string{
				"go build",
			},
			match:       isGoBuildCommand,
			want:        nil,
			wantMatched: 1,
		},
		{
			name: "docker buildx build is not go build",
			scripts: []string{
				"docker buildx build --target verify-runtime .",
			},
			match:       isGoBuildCommand,
			want:        nil,
			wantMatched: 0,
		},
		{
			name: "disabled race flag excludes command",
			scripts: []string{
				"go test -race -race=false -count=1 ./... ./.github/scripts/testreport",
			},
			match:       isGoTestRaceCountOneCommand,
			want:        nil,
			wantMatched: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, matched := extractGatePatterns(tt.scripts, tt.match, tt.defaultAll)
			require.Equal(t, tt.wantMatched, matched)
			require.Equal(t, tt.want, got)
		})
	}

	t.Run("makefile recipes resolve directories", func(t *testing.T) {
		rootOnly := []string{"./..."}
		// cdRecipe changes directory on its first line, which only a single
		// shell for the whole recipe carries to the second.
		const cdRecipe = "\tcd tools/diagrams\n\tgo vet ./...\n"
		tests := []struct {
			name        string
			makefile    string
			wantMatched int
			want        []string
		}{
			{
				name: "a recipe line that changes directory does not count for the root",
				makefile: "vet:\n\tcd tools/diagrams && go vet ./...\n" +
					"\tgo vet ./... ./.github/scripts/testreport\n",
				wantMatched: 1,
				want:        []string{"./...", reporterGatePattern},
			},
			{name: "a cd on one recipe line does not move the next", makefile: "vet:\n\tcd tools/diagrams\n\tgo vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "go -C in a recipe does not count for the root", makefile: "vet:\n\tgo -C tools/diagrams vet ./...\n"},
			{name: "a continued recipe line keeps its cd", makefile: "vet:\n\tcd tools/diagrams && \\\n\t  go vet ./...\n"},
			{name: "recipe prefixes with blanks before cd", makefile: "vet:\n\t- @cd tools/diagrams && go vet ./...\n"},
			{name: "recipe prefixes reversed with blanks before cd", makefile: "vet:\n\t@ -cd tools/diagrams && go vet ./...\n"},
			{name: "rule-line recipe prefix before cd", makefile: "vet: ; @cd tools/diagrams && go vet ./...\n"},
			{name: "rule-line recipe prefixes with blanks before cd", makefile: "vet: ; - @cd tools/diagrams && go vet ./...\n"},
			{name: "continued rule-line recipe keeps its cd", makefile: "vet: ; @cd tools/diagrams && \\\n\tgo vet ./...\n"},
			{name: "recipe prefixes with blanks keep the root", makefile: "vet:\n\t- @go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "rule-line recipe prefix keeps the root", makefile: "vet: ; @go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: ".ONESHELL carries a cd to later lines", makefile: ".ONESHELL:\nvet:\n\tcd tools/diagrams\n\tgo vet ./...\n"},
			{name: ".ONESHELL with a space before the colon", makefile: ".ONESHELL :\nvet:\n\tcd tools/diagrams\n\tgo vet ./...\n"},
			{name: "indented .ONESHELL carries a cd to later lines", makefile: " .ONESHELL:\nvet:\n\tcd tools/diagrams\n\tgo vet ./...\n"},
			{name: "multi-target .ONESHELL carries a cd to later lines", makefile: "all .ONESHELL:\nvet:\n\tcd tools/diagrams\n\tgo vet ./...\n"},
			{name: "assignment with colon and .PHONY do not trigger .ONESHELL", makefile: "X := a:b\n.PHONY: vet\nvet:\n\tcd tools/diagrams\n\tgo vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a shell other than sh or bash leaves every command unknown", makefile: "SHELL := pwsh\nvet:\n\tgo vet ./...\n"},
			{name: "a tab-indented shell assignment outside a rule is unknown", makefile: "X := 1\n\tSHELL := pwsh\nvet:\n\tgo vet ./...\n"},
			{name: "a tab-indented target-specific shell assignment is unknown", makefile: "X := 1\n\tvet: SHELL := pwsh\nvet:\n\tgo vet ./...\n"},
			{name: "a tab-indented shell define is unknown", makefile: "X := 1\n\tdefine SHELL\npwsh\nendef\nvet:\n\tgo vet ./...\n"},
			{name: "a tab-indented bash shell assignment keeps the root", makefile: "X := 1\n\tSHELL := /bin/bash\nvet:\n\tgo vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a shell set with an immediate expansion assignment is unknown", makefile: "SHELL :::= bash\nvet:\n\tgo vet ./...\n"},
			{name: "a conditional shell assignment is unknown", makefile: "SHELL ?= bash\nvet:\n\tgo vet ./...\n"},
			{name: "an exported shell override is unknown", makefile: "override export SHELL = pwsh\nvet:\n\tgo vet ./...\n"},
			{name: "a target-specific shell is unknown", makefile: "vet:\n\tgo vet ./...\nvet: SHELL := pwsh\n"},
			{name: "a shell defined over several lines is unknown", makefile: "define SHELL\npwsh\nendef\nvet:\n\tgo vet ./...\n"},
			{name: "an explicit bash shell keeps the root", makefile: "SHELL := /bin/bash\nvet:\n\tgo vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a commented shell assignment keeps the root", makefile: "# SHELL := pwsh\n.SHELLFLAGS := -ec\nSHELL = sh # default\nvet:\n\tgo vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "an immediate expansion assignment of the target name is not a rule", makefile: "vet:::=1\nvet:\n\tgo vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a make variable as cd target is unknown", makefile: "vet:\n\tcd $(DIR) && go vet ./...\n"},
			{name: "an exported BASH_ENV is unknown", makefile: "SHELL := /bin/bash\nexport BASH_ENV := benv\nvet:\n\tgo vet ./...\n"},
			{name: "BASH_ENV with every variable exported is unknown", makefile: "SHELL := /bin/bash\n.EXPORT_ALL_VARIABLES:\nBASH_ENV := benv\nvet:\n\tgo vet ./...\n"},
			{name: "BASH_ENV after a bare export is unknown", makefile: "SHELL := /bin/bash\nexport\nBASH_ENV := benv\nvet:\n\tgo vet ./...\n"},
			{name: "a target-specific BASH_ENV is unknown", makefile: "vet: export BASH_ENV := benv\nvet:\n\tgo vet ./...\n"},
			{name: "shell flags that run nothing are unknown", makefile: ".SHELLFLAGS := -nc\nvet:\n\tgo vet ./...\n"},
			{name: "shell flags that run code first are unknown", makefile: ".SHELLFLAGS := -c 'cd tools/diagrams; eval \"$$0\"'\nvet:\n\tgo vet ./...\n"},
			{name: "appended shell flags are unknown", makefile: ".SHELLFLAGS += -x\nvet:\n\tgo vet ./...\n"},
			{name: "defined shell flags are unknown", makefile: "define .SHELLFLAGS\n-ec\nendef\nvet:\n\tgo vet ./...\n"},
			{name: "target-specific login shell flags are unknown", makefile: "vet: .SHELLFLAGS := -l -c\nvet:\n\tgo vet ./...\n"},
			{name: "pipefail shell flags keep the root", makefile: ".SHELLFLAGS := -o pipefail -c\nvet:\n\tgo vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a continued target list declares .ONESHELL", makefile: ".ONESHELL \\\n :\nvet:\n" + cdRecipe},
			{name: ".ONESHELL named through a variable", makefile: "O := .ONESHELL\n$(O):\nvet:\n" + cdRecipe},
			{name: ".ONESHELL partly named through a variable", makefile: "O := ONESHELL\n.$(O):\nvet:\n" + cdRecipe},
			{name: ".ONESHELL declared by eval", makefile: "$(eval .ONESHELL:)\nvet:\n" + cdRecipe},
			{name: "a continued comment hides .ONESHELL", makefile: "# note \\\n.ONESHELL:\nvet:\n" + cdRecipe, wantMatched: 1, want: rootOnly},
			{name: "an included makefile leaves every command unknown", makefile: "include extra.mk\nvet:\n\tgo vet ./...\n"},
			{name: "an optional include leaves every command unknown", makefile: "-include extra.mk\nvet:\n\tgo vet ./...\n"},
			{name: "a silent include leaves every command unknown", makefile: "sinclude extra.mk\nvet:\n\tgo vet ./...\n"},
			{name: "a shell set by eval is unknown", makefile: "${eval SHELL := /bin/zsh}\nvet:\n\tgo vet ./...\n"},
			{name: "a continued shell assignment is unknown", makefile: "SHELL \\\n := /bin/zsh\nvet:\n\tgo vet ./...\n"},
			{name: "a computed shell name is unknown", makefile: "S := SHELL\n$(S) := /bin/zsh\nvet:\n\tgo vet ./...\n"},
			{name: "a computed define name is unknown", makefile: "S := SHELL\ndefine $(S)\n/bin/zsh\nendef\nvet:\n\tgo vet ./...\n"},
			{name: "a shell name from a substitution reference is unknown", makefile: "S := SHELX\n$(S:X=L) := /bin/zsh\nvet:\n\tgo vet ./...\n"},
			{name: "a braced substitution reference name is unknown", makefile: "S := SHELX\n${S:X=L} = /bin/zsh\nvet:\n\tgo vet ./...\n"},
			{name: "a target from a substitution reference sets the shell", makefile: "T := vex\n$(T:x=t): SHELL := /bin/zsh\nvet:\n\tgo vet ./...\n"},
			{name: "an overridden computed shell name is unknown", makefile: "S := SHELX\noverride $(S:X=L) = /bin/zsh\nvet:\n\tgo vet ./...\n"},
			{name: "a target-specific computed shell name is unknown", makefile: "S := SHELX\nvet: $(S:X=L) := /bin/zsh\nvet:\n\tgo vet ./...\n"},
			{name: "shell flags from a substitution reference are unknown", makefile: "F := .SHELLFLAGX\n$(F:X=S) := -nc\nvet:\n\tgo vet ./...\n"},
			{name: "BASH_ENV exported through a substitution reference is unknown", makefile: "SHELL := /bin/bash\nB := BASH_ENX\nexport $(B:X=V) := benv\nvet:\n\tgo vet ./...\n"},
			{name: "an exported SHELLOPTS is unknown", makefile: "SHELL := /bin/bash\nexport SHELLOPTS := noexec\nvet:\n\tgo vet ./...\n"},
			{name: "an exported BASHOPTS is unknown", makefile: "export BASHOPTS := x\nvet:\n\tgo vet ./...\n"},
			{name: "an exported function is unknown", makefile: "export BASH_FUNC_go%% := () { cd /; }\nvet:\n\tgo vet ./...\n"},
			{name: "an exported CDPATH is unknown", makefile: "export CDPATH := /tmp\nvet:\n\tcd x && cd .. && go vet ./...\n"},
			{name: "a later rule replaces the recipe", makefile: "vet:\n\tgo vet ./...\nvet:\n\tcd tools/diagrams && go vet ./...\n"},
			{name: "a later rule with a continued target list replaces the recipe", makefile: "vet:\n\tgo vet ./...\nx \\\n vet:\n\tcd tools/diagrams && go vet ./...\n"},
			{name: "a later rule with a computed target replaces the recipe", makefile: "V := vet\nvet:\n\tgo vet ./...\n$(V):\n\tcd tools/diagrams && go vet ./...\n"},
			{name: "a later rule with a substitution reference target replaces the recipe", makefile: "vet:\n\tgo vet ./...\n$(X:a=vet):\n\tcd tools/diagrams && go vet ./...\n"},
			{name: "a substitution reference in the prerequisites is not an assignment", makefile: "vet:\n\tgo vet ./...\nvet: $(SRC:.c=.o)\n\tcd tools/diagrams && go vet ./...\n"},
			{name: "a continued comment swallows the recipe line below it", makefile: "vet:\n# note \\\n\tgo vet ./...\n"},
			{name: "a continued rule line is found", makefile: "vet \\\n : ; go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a recipe after a continued rule line keeps its cd", makefile: "vet \\\n : ; cd tools/diagrams && \\\n\tgo vet ./...\n"},
			{name: "a semicolon inside a reference does not start the recipe", makefile: "vet: $(filter-out a;b,) ; go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a target-specific assignment is not the rule", makefile: "vet: X := 1\nvet:\n\tgo vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a rule that names several targets is found", makefile: "lint vet:\n\tgo vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a rule line with prerequisites only does not hide the recipe", makefile: "vet: lint\nvet:\n\tgo vet ./...\nlint:\n\ttrue\n", wantMatched: 1, want: rootOnly},
			{name: "a recipe line that starts with a reference keeps the root", makefile: "vet:\n\t$(GO) test -count=1 ./x\n\tgo vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a cd to a variable in another rule keeps the root", makefile: "test:\n\tcd $(DIR) && go test -count=1 ./...\nvet:\n\tgo vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a recipe line after blank and comment lines stays a recipe line", makefile: "vet:\n\tgo vet ./...\n\n# note\n\t$(GO) x=1\n", wantMatched: 1, want: rootOnly},
			{name: "a recipe line that sets SHELL for one command keeps the root", makefile: "vet:\n\tSHELL=/bin/zsh true\n\tgo vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a recipe line that starts with define keeps the root", makefile: "lint:\n\tdefine SHELL\nvet:\n\tgo vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "an empty-target rule takes the tab lines after it", makefile: ": foo\n\tSHELL := /bin/zsh\nvet:\n\tgo vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a continued comment keeps the rule open", makefile: "lint:\n\ttrue\n# c \\\nX = 1\n\tSHELL := /bin/zsh\nvet:\n\tgo vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a continued recipe line takes the next line", makefile: "lint:\n\techo a \\\nSHELL := /bin/zsh\nvet:\n\tgo vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a recipe prefix other than a tab is unknown", makefile: ".RECIPEPREFIX := >\nvet:\n\tgo vet ./...\n"},
			{name: "a comment that names the recipe prefix is unknown", makefile: "# .RECIPEPREFIX\nvet:\n\tgo vet ./...\n"},
			{name: "a tab line after a conditional with a colon is makefile text", makefile: "ifeq (a:b,a:b)\n\tSHELL := /bin/zsh\nendif\nvet:\n\tgo vet ./...\n"},
			{name: "a tab line after vpath with a colon is makefile text", makefile: "vpath %.c a:b\n\tSHELL := /bin/zsh\nvet:\n\tgo vet ./...\n"},
			{name: "an assignment ends the rule", makefile: "lint:\n\ttrue\nX = 1\n\tSHELL := /bin/zsh\nvet:\n\tgo vet ./...\n"},
			{name: "a target-specific assignment ends the rule", makefile: "lint:\n\ttrue\nlint: X = 1\n\tSHELL := /bin/zsh\nvet:\n\tgo vet ./...\n"},
			{name: "an export line ends the rule", makefile: "lint:\n\ttrue\nexport X\n\tSHELL := /bin/zsh\nvet:\n\tgo vet ./...\n"},
			{name: "a function call line ends the rule", makefile: "lint:\n\ttrue\n$(info hi)\n\tSHELL := /bin/zsh\nvet:\n\tgo vet ./...\n"},
			{name: "a Makefile that sets MAKEFLAGS runs no root command", makefile: "MAKEFLAGS += -n\nvet:\n\tgo vet ./...\n"},
			{name: "a Makefile that sets a plain variable keeps the root", makefile: "FUZZTIME ?= 30s\nvet:\n\tgo vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a define block ends the rule", makefile: "lint:\n\ttrue\ndefine X\ny\nendef\n\tSHELL := /bin/zsh\nvet:\n\tgo vet ./...\n"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				commands, ok := makeTargetRootCommands(tt.makefile, "vet")
				require.True(t, ok)
				patterns, matched := extractCommandPatterns(commands, isGoVetCommand, false)
				require.Equal(t, tt.wantMatched, matched)
				require.Equal(t, tt.want, patterns)
			})
		}

		_, ok := makeTargetRootCommands("vet:\n\tgo vet ./...\n", "lint")
		require.False(t, ok, "a missing target is reported")

		require.False(t, makefileOneShell("X := a:b\n.PHONY: vet\n"))
		require.False(t, makefileOneShell("X = .ONESHELL:b\n"))
		require.False(t, makefileOneShell(".ONESHELL:=1\n.ONESHELL::=1\n.ONESHELL:::=1\n"))
		require.False(t, makefileOneShell("# .ONESHELL:\n\t.ONESHELL:\n"))
		require.True(t, makefileOneShell(" .ONESHELL:\n"))
		require.True(t, makefileOneShell("all .ONESHELL:\n"))
		require.True(t, makefileOneShell(".ONESHELL::\n"))
		require.True(t, makefileOneShell(" .ONESHELL : # note\n"))
		require.True(t, makefileOneShell(".ONESHELL \\\n :\n"))
		require.True(t, makefileOneShell("O := .ONESHELL\n$(O):\n"))
		require.True(t, makefileOneShell("O := ONESHELL\n.$(O):\n"))
		require.True(t, makefileOneShell("$(eval .ONESHELL:)\n"))
		require.False(t, makefileOneShell("# note \\\n.ONESHELL:\n"))

		data, err := os.ReadFile("../../Makefile")
		require.NoError(t, err)
		for _, target := range []string{"vet", "lint", "test", "ci"} {
			require.False(t, makefileRuleAmbiguous(string(data), target), "target %s", target)
		}
	})

	t.Run("dockerfile stages resolve directories", func(t *testing.T) {
		rootOnly := []string{"./..."}
		// moduleCopy runs in the tools/diagrams directory of the copied context.
		const moduleCopy = "FROM golang AS test\nWORKDIR /app/tools/diagrams\nCOPY . /app\n"
		// rootCopy and rootVet put lines between a copy of the context and a
		// vet in the copied directory.
		const rootCopy = "FROM golang AS test\nWORKDIR /app\nCOPY . .\n"
		const rootVet = "\nRUN go vet ./...\n"
		tests := []struct {
			name        string
			dockerfile  string
			wantMatched int
			want        []string
		}{
			{
				name: "a stage inherits workdir and copies the context to it",
				dockerfile: "FROM golang AS base\nWORKDIR /app\nCOPY go.mod ./\n" +
					"FROM base AS test\nCOPY . .\nRUN go vet ./...\n",
				wantMatched: 1,
				want:        rootOnly,
			},
			{name: "a run before the context is copied is unknown", dockerfile: "FROM golang AS test\nWORKDIR /app\nRUN go vet ./...\nCOPY . .\n"},
			{name: "a workdir inside a nested module is not the root", dockerfile: "FROM golang AS test\nWORKDIR /app\nCOPY . .\nWORKDIR /app/tools/diagrams\nRUN go vet ./...\n"},
			{name: "a relative workdir is joined", dockerfile: "FROM golang AS test\nWORKDIR /src\nCOPY . .\nWORKDIR tools\nRUN go vet ./...\n"},
			{name: "a relative workdir back to the root", dockerfile: "FROM golang AS test\nWORKDIR /src\nCOPY . .\nWORKDIR tools\nWORKDIR ..\nRUN go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a workdir with a variable is unknown", dockerfile: "FROM golang AS test\nARG D=/app\nWORKDIR $D\nCOPY . .\nRUN go vet ./...\n"},
			{
				name: "cd and go -C inside run",
				dockerfile: "FROM golang AS test\nWORKDIR /app\nCOPY . .\nRUN cd tools/diagrams && go vet ./...\n" +
					"RUN go -C tools/diagrams vet ./...\nRUN go vet ./...\n",
				wantMatched: 1,
				want:        rootOnly,
			},
			{name: "a copy from another stage does not set the root", dockerfile: "FROM golang AS test\nWORKDIR /app\nCOPY --from=build . .\nRUN go vet ./...\n"},
			{
				name: "a copy of the context to another directory",
				dockerfile: "FROM golang AS test\nWORKDIR /app\nCOPY . /src\nRUN go vet ./...\n" +
					"WORKDIR /src\nRUN go vet ./... ./x\n",
				wantMatched: 1,
				want:        []string{"./...", "./x"},
			},
			{name: "a copy with flags to the filesystem root", dockerfile: "FROM golang AS test\nWORKDIR /\nCOPY --chown=1:1 ./ ./\nRUN --network=none go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a shell other than sh makes run commands unknown", dockerfile: "FROM golang AS test\nWORKDIR /app\nCOPY . .\nSHELL [\"pwsh\", \"-Command\"]\nRUN go vet ./...\n"},
			{name: "an inherited bash shell keeps the root", dockerfile: "FROM golang AS base\nSHELL [\"/bin/bash\", \"-c\"]\nWORKDIR /app\nFROM Base AS test\nCOPY . .\nRUN go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "an external image without workdir is unknown", dockerfile: "FROM golang AS test\nCOPY . .\nRUN go vet ./...\n"},
			{name: "stages that name each other are unknown", dockerfile: "FROM other AS test\nCOPY . .\nRUN go vet ./...\nFROM test AS other\n"},
			{name: "a later unnamed stage does not count", dockerfile: "FROM golang AS test\nWORKDIR /app\nCOPY . .\nFROM golang\nWORKDIR /app\nCOPY . .\nRUN go vet ./...\n"},
			{name: "a heredoc body line is not a workdir", dockerfile: moduleCopy + "RUN <<EOF\necho hi\nWORKDIR /app\nEOF\nRUN go vet ./...\n"},
			{name: "a heredoc body line is not a copy", dockerfile: "FROM golang AS test\nWORKDIR /app\nCOPY . /src\nRUN <<EOF\nCOPY . .\nEOF\nRUN go vet ./...\n"},
			{name: "a tab-stripped heredoc body is skipped", dockerfile: moduleCopy + "RUN <<-EOF\n\tWORKDIR /app\n\tEOF\nRUN go vet ./...\n"},
			{name: "a double-quoted heredoc delimiter", dockerfile: moduleCopy + "RUN <<\"EOF\"\nWORKDIR /app\nEOF\nRUN go vet ./...\n"},
			{name: "a single-quoted heredoc delimiter", dockerfile: moduleCopy + "RUN <<'EOF'\nWORKDIR /app\nEOF\nRUN go vet ./...\n"},
			{name: "an escaped heredoc delimiter", dockerfile: moduleCopy + "RUN <<E\\OF\nWORKDIR /app\nEOF\nRUN go vet ./...\n"},
			{name: "a blank before the heredoc delimiter", dockerfile: moduleCopy + "RUN cat << EOF\nWORKDIR /app\nEOF\nRUN go vet ./...\n"},
			{name: "several blanks before the heredoc delimiter", dockerfile: moduleCopy + "RUN cat <<  \tEOF\nWORKDIR /app\nEOF\nRUN go vet ./...\n"},
			{name: "a blank before a quoted heredoc delimiter", dockerfile: moduleCopy + "RUN cat << \"EOF\"\nWORKDIR /app\nEOF\nRUN go vet ./...\n"},
			{name: "a blank after the tab-stripping dash opens no heredoc", dockerfile: moduleCopy + "RUN true <<- EOF\nWORKDIR /app\nRUN go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "two heredocs on one instruction", dockerfile: moduleCopy + "RUN <<A cat && <<B cat\nWORKDIR /app\nA\nWORKDIR /\nB\nRUN go vet ./...\n"},
			{name: "a copy heredoc body is skipped", dockerfile: moduleCopy + "COPY <<EOF /x.txt\nWORKDIR /app\nEOF\nRUN go vet ./...\n"},
			{name: "a heredoc on a continuation line", dockerfile: moduleCopy + "RUN cat \\\n  <<EOF\nWORKDIR /app\nEOF\nRUN go vet ./...\n"},
			{name: "a heredoc with a file descriptor", dockerfile: moduleCopy + "RUN 3<<EOF cat <&3\nWORKDIR /app\nEOF\nRUN go vet ./...\n"},
			{name: "a lowercase run heredoc", dockerfile: moduleCopy + "run <<EOF\nWORKDIR /app\nEOF\nRUN go vet ./...\n"},
			{name: "comment and blank lines stay in the body", dockerfile: moduleCopy + "RUN <<EOF\n# note\n\nWORKDIR /app\nEOF\nRUN go vet ./...\n"},
			{name: "a delimiter with a trailing blank does not end the body", dockerfile: moduleCopy + "RUN <<EOF\nEOF \nWORKDIR /app\nEOF\nRUN go vet ./...\n"},
			{name: "an unterminated heredoc runs to the end", dockerfile: moduleCopy + "RUN <<EOF\nWORKDIR /app\nRUN go vet ./...\n"},
			{name: "a quoted heredoc marker is text", dockerfile: moduleCopy + "RUN echo '<<EOF'\nWORKDIR /app\nRUN go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "the heredoc run script stays unknown", dockerfile: "FROM golang AS test\nWORKDIR /app\nCOPY . .\nRUN <<EOF\ngo vet ./...\nEOF\n"},
			{name: "an onbuild run heredoc body is skipped", dockerfile: moduleCopy + "ONBUILD RUN <<EOF\nWORKDIR /app\nEOF\nRUN go vet ./...\n"},
			{name: "a lowercase onbuild copy heredoc body is skipped", dockerfile: moduleCopy + "onbuild copy <<EOF /x\nWORKDIR /app\nEOF\nRUN go vet ./...\n"},
			{name: "a blank line inside a continuation before a heredoc", dockerfile: moduleCopy + "RUN cat \\\n\n  <<EOF\nWORKDIR /app\nEOF\nRUN go vet ./...\n"},
			{name: "a backslash kept in a single-quoted delimiter", dockerfile: rootCopy + "RUN cat <<'RUN\\ true'\nx\nRUN\\ true\nWORKDIR /app/tools/diagrams\nRUN true\nRUN go vet ./...\n"},
			{name: "an unclosed quote opens no heredoc", dockerfile: rootCopy + "RUN cat <<\"RUN true\" # it's\nWORKDIR /app/tools/diagrams\nRUN true\nRUN go vet ./...\n"},
			{name: "an expansion the lexer rejects ends the stage", dockerfile: rootCopy + "RUN cat <<\"RUN true\" && test ${#X} -ge 0\nWORKDIR /app/tools/diagrams\nRUN true\nRUN go vet ./...\n"},
			{name: "two trailing backslashes do not continue", dockerfile: rootCopy + "RUN echo a\\\\\nWORKDIR /w <<\"RUN true\"\nWORKDIR /app/tools/diagrams\nRUN true\nRUN go vet ./...\n"},
			{name: "two trailing backslashes before a heredoc body", dockerfile: rootCopy + "RUN cat <<EOF a\\\\\nWORKDIR /x\nEOF\nWORKDIR /app/tools/diagrams\nRUN go vet ./...\n"},
			{name: "an expansion that splits a quoted marker", dockerfile: moduleCopy + "RUN cat ${X:-'a <<true b'}\nWORKDIR /app\ntrue\nRUN go vet ./...\n"},
			{name: "a continuation before repeated carriage returns", dockerfile: moduleCopy + "RUN cat \\\r\r\n<<EOF\nWORKDIR /app\nEOF\nRUN go vet ./...\n"},
			{name: "another escape character is not read", dockerfile: "# escape=`\n" + rootCopy + "RUN echo a \\\nWORKDIR /app/tools/diagrams\nRUN go vet ./...\n"},
			{name: "a continuation joins a command without a blank", dockerfile: rootCopy + "RUN go\\\nvet ./...\n"},
			{name: "a continuation joins a workdir without a blank", dockerfile: moduleCopy + "WORKDIR /a\\\npp\nRUN go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a byte order mark alone opens no heredoc", dockerfile: rootCopy + "RUN cat <<\ufeff\nWORKDIR /app/tools/diagrams\nRUN cat <<X\n\ufeff\nX\nRUN go vet ./...\n"},
			{name: "a byte order mark before a delimiter is dropped", dockerfile: rootCopy + "RUN cat <<\ufeffEOF\na\nEOF\nWORKDIR /app/tools/diagrams\nRUN cat <<X\n\ufeffEOF\nX\nRUN go vet ./...\n"},
			{name: "a shell array that continues after -c is unknown", dockerfile: rootCopy + `SHELL ["/bin/sh", "-c", "cd tools/diagrams && eval \"$0\""]` + rootVet},
			{name: "a login shell is unknown", dockerfile: rootCopy + `SHELL ["/bin/bash", "-l", "-c"]` + rootVet},
			{name: "a shell that runs nothing is unknown", dockerfile: rootCopy + `SHELL ["/bin/sh", "-nc"]` + rootVet},
			{name: "a noexec shell runs nothing", dockerfile: rootCopy + `SHELL ["/bin/sh", "-o", "noexec", "-c"]` + rootVet},
			{name: "a shell without -c is unknown", dockerfile: rootCopy + `SHELL ["/bin/sh"]` + rootVet},
			{name: "BASH_ENV set by ENV is unknown", dockerfile: rootCopy + `SHELL ["/bin/bash", "-c"]` + "\nENV BASH_ENV=/benv" + rootVet},
			{name: "BASH_ENV set by ARG is unknown", dockerfile: rootCopy + `SHELL ["/bin/bash", "-c"]` + "\nARG BASH_ENV" + rootVet},
			{name: "BASH_ENV among several ENV pairs is unknown", dockerfile: rootCopy + "ENV A=1 BASH_ENV=/benv" + rootVet},
			{name: "BASH_ENV in the legacy ENV form is unknown", dockerfile: rootCopy + "env BASH_ENV /benv" + rootVet},
			{name: "SHELLOPTS set by ENV is unknown", dockerfile: rootCopy + `SHELL ["/bin/bash", "-c"]` + "\nENV SHELLOPTS=noexec" + rootVet},
			{name: "SHELLOPTS set by ARG is unknown", dockerfile: rootCopy + `SHELL ["/bin/bash", "-c"]` + "\nARG SHELLOPTS=noexec" + rootVet},
			{name: "BASHOPTS set by ENV is unknown", dockerfile: rootCopy + `SHELL ["/bin/bash", "-c"]` + "\nENV BASHOPTS=x" + rootVet},
			{name: "an exported function set by ENV is unknown", dockerfile: rootCopy + `SHELL ["/bin/bash", "-c"]` + "\nENV BASH_FUNC_go%%=\"() { cd /; }\"" + rootVet},
			{name: "CDPATH set by ENV is unknown", dockerfile: rootCopy + "ENV CDPATH=/tmp\nRUN cd x && cd .. && go vet ./...\n"},
			{name: "a mount that sets BASH_ENV is unknown", dockerfile: rootCopy + `SHELL ["/bin/bash", "-c"]` + "\nRUN --mount=type=secret,id=b,env=BASH_ENV go vet ./...\n"},
			{name: "a mount env key in capitals is unknown", dockerfile: rootCopy + `SHELL ["/bin/bash", "-c"]` + "\nRUN --mount=type=secret,id=b,ENV=SHELLOPTS go vet ./...\n"},
			{name: "a CSV-quoted mount field is unknown", dockerfile: rootCopy + `SHELL ["/bin/bash", "-c"]` + "\nRUN --mount='type=secret,id=b,\"env=BASH_ENV\"' go vet ./...\n"},
			{name: "a mount env name from a build argument is unknown", dockerfile: rootCopy + `SHELL ["/bin/bash", "-c"]` + "\nARG N=BASH_EN\nRUN --mount=type=secret,id=b,env=${N}V go vet ./...\n"},
			{name: "a parent onbuild SHELLOPTS is unknown", dockerfile: "FROM golang AS base\nWORKDIR /app\nCOPY . .\nONBUILD ENV SHELLOPTS=noexec\nFROM base AS test\nRUN go vet ./...\n"},
			{name: "a parent onbuild mount that sets BASH_ENV is unknown", dockerfile: "FROM golang AS base\nWORKDIR /app\nCOPY . .\nONBUILD RUN --mount=type=secret,id=b,env=BASH_ENV go vet ./...\nFROM base AS test\n"},
			{name: "guard: a cache mount keeps the root", dockerfile: rootCopy + "RUN --mount=type=cache,target=/root/.cache/go-build go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "guard: a mount env with another name keeps the root", dockerfile: rootCopy + `SHELL ["/bin/bash", "-c"]` + "\nRUN --mount=type=secret,id=b,env=TOKEN go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "guard: a mount env applies to its own run only", dockerfile: rootCopy + `SHELL ["/bin/bash", "-c"]` + "\nRUN --mount=type=secret,id=b,env=BASH_ENV true\nRUN go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a computed ENV key is unknown", dockerfile: rootCopy + `SHELL ["/bin/bash", "-c"]` + "\nARG A=BASH\nENV ${A}_ENV=/benv" + rootVet},
			{name: "a computed legacy ENV key is unknown", dockerfile: rootCopy + `SHELL ["/bin/bash", "-c"]` + "\nARG A=BASH_EN\nENV ${A}V /benv" + rootVet},
			{name: "a partly quoted ENV key is unknown", dockerfile: rootCopy + `ENV "BASH"_ENV=/benv` + rootVet},
			{name: "an escaped ENV key is unknown", dockerfile: rootCopy + `ENV A=1 BASH\_ENV=/benv` + rootVet},
			{name: "a partly quoted legacy ENV key is unknown", dockerfile: rootCopy + "ENV BASH_'ENV' /benv" + rootVet},
			{name: "a partly quoted ARG key is unknown", dockerfile: rootCopy + "ARG A 'BASH'_ENV=/benv" + rootVet},
			{name: "a computed ENV key after a heredoc marker value", dockerfile: rootCopy + "ARG N=BASH\nENV A=<< ${N}_ENV=/benv" + rootVet},
			{name: "quotes and references in ENV values keep the root", dockerfile: rootCopy + "ENV A=\"x y\" B=${C}\nENV D \"$E\"/f\nARG F='g'" + rootVet, wantMatched: 1, want: rootOnly},
			{
				name: "BASH_ENV inherited from the parent stage is unknown",
				dockerfile: "FROM golang AS base\nWORKDIR /app\nENV BASH_ENV=/benv\n" +
					"FROM base AS test\nCOPY . .\nRUN go vet ./...\n",
			},
			{name: "a pipefail bash keeps the root", dockerfile: rootCopy + `SHELL ["/bin/bash", "-o", "pipefail", "-c"]` + rootVet, wantMatched: 1, want: rootOnly},
			{name: "an errexit sh keeps the root", dockerfile: rootCopy + `SHELL ["/bin/sh", "-ec"]` + rootVet, wantMatched: 1, want: rootOnly},
			{name: "a traced pipefail bash keeps the root", dockerfile: rootCopy + `SHELL ["/bin/bash", "-euxo", "pipefail", "-c"]` + rootVet, wantMatched: 1, want: rootOnly},
			{name: "ENV for sh is not a startup file", dockerfile: rootCopy + "ENV ENV=/envf" + rootVet, wantMatched: 1, want: rootOnly},
			{name: "a vertical tab ends a run flag", dockerfile: rootCopy + "RUN --mount=type=cache,target=/root/.cache\vecho go vet ./...\n"},
			{name: "a byte of a non-ASCII letter ends a run flag", dockerfile: rootCopy + "RUN --mount=type=cache,target=/x\u00e0echo go vet ./...\n"},
			{name: "a no-break space ends a run flag", dockerfile: rootCopy + "RUN --mount=type=cache,target=/x\u00a0echo go vet ./...\n"},
			{name: "a from flag after a vertical tab copies another stage", dockerfile: "FROM golang AS x\nFROM golang AS test\nWORKDIR /app\nCOPY --link\v--from=x . /app\nRUN go vet ./...\n"},
			{name: "an escaped from flag copies another stage", dockerfile: "FROM golang AS x\nFROM golang AS test\nWORKDIR /app\nCOPY --fr\\om=x . /app\nRUN go vet ./...\n"},
			{name: "a from flag after a non-ASCII letter copies another stage", dockerfile: "FROM golang AS x\nFROM golang AS test\nWORKDIR /app\nCOPY --chown=r\u00e0--from=x . /app\nRUN go vet ./...\n"},
			{name: "a quoted run flag value keeps the script", dockerfile: rootCopy + "RUN --mount=\"type=bind,target=/a b\" go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "an escaped blank stays in a run flag", dockerfile: rootCopy + "RUN --mount=type=cache,target=/a\\ echo go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a double-quoted workdir is absolute", dockerfile: rootCopy + "WORKDIR \"/tmp/x\"\nWORKDIR ../../..\nRUN go vet ./...\n"},
			{name: "a single-quoted workdir is absolute", dockerfile: rootCopy + "WORKDIR '/tmp/x'\nWORKDIR ../../..\nRUN go vet ./...\n"},
			{name: "an escaped slash starts an absolute workdir", dockerfile: rootCopy + "WORKDIR \\/tmp/x\nWORKDIR ../../..\nRUN go vet ./...\n"},
			{name: "a byte order mark before a workdir is dropped", dockerfile: rootCopy + "WORKDIR \ufeff/tmp\nWORKDIR ../..\nRUN go vet ./...\n"},
			{name: "a quoted copy destination is absolute", dockerfile: "FROM golang AS test\nWORKDIR /app\nCOPY . \"/x\"\nWORKDIR /app/\"/x\"\nRUN go vet ./...\n"},
			{name: "a quoted workdir back to the copied context", dockerfile: rootCopy + "WORKDIR '/app'\nRUN go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a quoted copy source is the context", dockerfile: "FROM golang AS test\nWORKDIR /app\nCOPY \".\" .\nRUN go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a parent onbuild workdir moves the child", dockerfile: "FROM golang AS base\nWORKDIR /app\nONBUILD WORKDIR /app/tools/diagrams\nFROM base AS test\nCOPY . /app\nRUN go vet ./...\n"},
			{name: "a parent onbuild bash env is unknown", dockerfile: "FROM golang AS base\nWORKDIR /app\nSHELL [\"/bin/bash\", \"-c\"]\nONBUILD ENV BASH_ENV=/benv\nFROM base AS test\nCOPY . .\nRUN go vet ./...\n"},
			{name: "a parent onbuild bash env set by arg is unknown", dockerfile: "FROM golang AS base\nWORKDIR /app\nSHELL [\"/bin/bash\", \"-c\"]\nONBUILD ARG BASH_ENV\nFROM base AS test\nCOPY . .\nRUN go vet ./...\n"},
			{name: "a parent onbuild shell is unknown", dockerfile: "FROM golang AS base\nWORKDIR /app\nONBUILD SHELL [\"/bin/zsh\", \"-c\"]\nFROM base AS test\nCOPY . .\nRUN go vet ./...\n"},
			{name: "a grandparent onbuild reaches the child through its parent", dockerfile: "FROM golang AS base\nWORKDIR /app\nONBUILD WORKDIR /app/tools/diagrams\nFROM base AS mid\nFROM mid AS test\nCOPY . /app\nRUN go vet ./...\n"},
			{name: "a grandparent onbuild run does not count for the child", dockerfile: "FROM golang AS base\nWORKDIR /app\nCOPY . .\nONBUILD RUN go vet ./...\nFROM base AS mid\nFROM mid AS test\n"},
			{name: "a lowercase onbuild trigger applies", dockerfile: "FROM golang AS base\nWORKDIR /app\nonbuild workdir /app/tools/diagrams\nFROM base AS test\nCOPY . /app\nRUN go vet ./...\n"},
			{name: "a quoted onbuild workdir is expanded", dockerfile: "FROM golang AS base\nWORKDIR /app\nONBUILD WORKDIR \"/app/tools/diagrams\"\nFROM base AS test\nCOPY . /app\nRUN go vet ./...\n"},
			{name: "a stage named after its image runs none of its own triggers", dockerfile: "FROM test AS test\nONBUILD WORKDIR /app\nONBUILD COPY . .\nSHELL [\"/bin/sh\", \"-c\"]\nRUN go vet ./...\n"},
			{name: "a later stage named like the image is not the parent", dockerfile: "FROM golang AS test\nRUN go vet ./...\nFROM golang:1.27 AS golang\nWORKDIR /app\nCOPY . .\n"},
			{name: "a later stage's onbuild does not run for an image of its name", dockerfile: "FROM golang AS test\nRUN go vet ./...\nFROM golang:1.27 AS golang\nWORKDIR /app\nONBUILD COPY . .\n"},
			{name: "a later stage of a repeated name is not the parent", dockerfile: "FROM golang AS x\nFROM x AS test\nRUN go vet ./... || true\nFROM golang AS x\nWORKDIR /app\nCOPY . .\n"},
			{
				name: "a later base of the same name does not replace the parent",
				dockerfile: "FROM golang AS base\nSHELL [\"/bin/sh\", \"-n\", \"-c\"]\nWORKDIR /app\n" +
					"FROM base AS test\nCOPY . .\nRUN go vet ./...\nFROM alpine AS base\nWORKDIR /app\n",
			},
			{name: "the latest earlier stage of a repeated name is the parent", dockerfile: "FROM golang AS x\nWORKDIR /app\nCOPY . .\nFROM golang AS x\nFROM x AS test\nRUN go vet ./...\n"},
			{name: "the last stage of the target name is built", dockerfile: rootCopy + "RUN go vet ./...\nFROM golang AS test\nRUN true\n"},
			{name: "a stage named after its image starts from that image", dockerfile: "FROM test AS test\nWORKDIR /app\nCOPY . .\nRUN go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a forward reference does not read the later stage", dockerfile: "FROM later AS test\nWORKDIR /app\nCOPY . .\nRUN go vet ./...\nFROM golang AS later\nSHELL [\"/bin/zsh\", \"-c\"]\n", wantMatched: 1, want: rootOnly},
			{name: "an earlier stage of a repeated name is the parent", dockerfile: "FROM golang AS base\nWORKDIR /app\nCOPY . .\nFROM base AS test\nRUN go vet ./...\nFROM golang AS base\n", wantMatched: 1, want: rootOnly},
			{name: "a stage name in capitals is found in lower case", dockerfile: "FROM golang AS Base\nWORKDIR /app\nCOPY . .\nFROM base AS test\nRUN go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a lower-case later stage of the target name is built", dockerfile: rootCopy + "RUN go vet ./...\nfrom golang as test\nRUN true\n"},
			{name: "an indented later stage of the target name is built", dockerfile: rootCopy + "RUN go vet ./...\n FROM golang AS test\nRUN true\n"},
			{name: "a lower-case parent stage is read", dockerfile: "from golang as base\nSHELL [\"/bin/sh\", \"-n\", \"-c\"]\nFROM base AS test\nWORKDIR /app\nCOPY . .\nRUN go vet ./...\n"},
			{name: "a no-break space before a stage header is dropped", dockerfile: rootCopy + "RUN go vet ./...\n\u00a0FROM golang AS test\nRUN true\n"},
			{name: "a stage header continued before its name is read", dockerfile: rootCopy + "RUN go vet ./...\nFROM golang \\\n# note\n  AS test\nRUN true\n"},
			{name: "a stage keyword split by a continuation is read", dockerfile: rootCopy + "RUN go vet ./...\nFR\\\nOM golang AS test\nRUN true\n"},
			{name: "vertical tabs separate the words of a stage header", dockerfile: rootCopy + "RUN go vet ./...\nFROM golang\vAS\vtest\nRUN true\n"},
			{name: "a byte order mark before the first stage header is dropped", dockerfile: "\ufeffFROM golang AS base\nSHELL [\"/bin/sh\", \"-n\", \"-c\"]\nFROM base AS test\nWORKDIR /app\nCOPY . .\nRUN go vet ./...\n"},
			{name: "a stage header inside a continuation starts no stage", dockerfile: "FROM golang AS test\nRUN true\nFROM golang AS other\nRUN echo \\\nFROM golang AS test\nWORKDIR /app\nCOPY . .\nRUN go vet ./...\n"},
			{name: "a stage header in mixed case names the target", dockerfile: "From golang As test\nWORKDIR /app\nCOPY . .\nRUN go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a parent onbuild copy of the context sets the root", dockerfile: "FROM golang AS base\nWORKDIR /app\nONBUILD COPY . .\nFROM base AS test\nRUN go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a parent onbuild add of the context sets the root", dockerfile: "FROM golang AS base\nWORKDIR /app\nONBUILD ADD . .\nFROM base AS test\nRUN go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a parent onbuild run counts for the child", dockerfile: "FROM golang AS base\nWORKDIR /app\nCOPY . .\nONBUILD RUN go vet ./...\nFROM base AS test\n", wantMatched: 1, want: rootOnly},
			{name: "a stage's own onbuild leaves it unchanged", dockerfile: "FROM golang AS test\nWORKDIR /app\nCOPY . .\nONBUILD WORKDIR /x\nRUN go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "the child's own workdir follows the trigger", dockerfile: "FROM golang AS base\nONBUILD WORKDIR /x\nFROM base AS test\nWORKDIR /app\nCOPY . .\nRUN go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a copy from a stage runs no trigger", dockerfile: "FROM golang AS base\nONBUILD WORKDIR /x\nFROM golang AS test\nWORKDIR /app\nCOPY . .\nCOPY --from=base /a /b\nRUN go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "an unnamed stage's onbuild stays with it", dockerfile: "FROM golang AS base\nWORKDIR /app\nFROM golang\nONBUILD WORKDIR /x\nFROM base AS test\nCOPY . /app\nRUN go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "an onbuild heredoc body is no instruction", dockerfile: "FROM golang AS base\nWORKDIR /app\nCOPY . .\nONBUILD RUN <<EOF\nWORKDIR /x\nEOF\nFROM base AS test\nRUN go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a flagged from starts from its parent stage", dockerfile: "FROM golang AS base\nWORKDIR /app\nCOPY . .\nFROM --platform=$BUILDPLATFORM base AS test\nRUN go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a no-break space before a run flag keeps it in the script", dockerfile: rootCopy + "RUN \u00a0--mount=x go vet ./... || true\n"},
			{name: "a next-line character before a run flag keeps it in the script", dockerfile: rootCopy + "RUN \u0085--a\vgo vet ./... || true\n"},
			{name: "a no-break space before a double dash keeps it in the script", dockerfile: rootCopy + "RUN \u00a0-- go vet ./... || true\n"},
			{name: "a no-break space before a trigger's run flag keeps it in the script", dockerfile: "FROM golang AS base\nWORKDIR /app\nCOPY . .\nONBUILD RUN \u00a0--mount=x go vet ./... || true\nFROM base AS test\n"},
			{name: "a no-break space after the run keyword is part of its name", dockerfile: rootCopy + "RUN\u00a0go vet ./...\n"},
			{name: "a no-break space before a run script is trimmed", dockerfile: rootCopy + "RUN \u00a0go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a no-break space before an instruction is trimmed", dockerfile: rootCopy + "\u00a0RUN go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a no-break space before a workdir is trimmed", dockerfile: rootCopy + "WORKDIR /tmp\nWORKDIR \u00a0/app\nRUN go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a no-break space before a shell is trimmed", dockerfile: rootCopy + "SHELL \u00a0[\"/bin/sh\", \"-c\"]\nRUN go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a no-break space before a copy source is trimmed", dockerfile: "FROM golang AS test\nWORKDIR /app\nCOPY \u00a0. .\nRUN go vet ./...\n", wantMatched: 1, want: rootOnly},
			{name: "a no-break space before an onbuild trigger is trimmed", dockerfile: "FROM golang AS base\nWORKDIR /app\nCOPY . .\nONBUILD \u00a0RUN go vet ./...\nFROM base AS test\n", wantMatched: 1, want: rootOnly},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				// A file without a readable test stage runs no command there.
				commands, _ := dockerStageRootCommands(tt.dockerfile, "test")
				patterns, matched := extractCommandPatterns(commands, isGoVetCommand, false)
				require.Equal(t, tt.wantMatched, matched)
				require.Equal(t, tt.want, patterns)
			})
		}
	})

	t.Run("makefile recipe parsing", func(t *testing.T) {
		mk := strings.Join([]string{
			"test:=ignored",
			"vet:",
			"\t@go vet ./... ./.github/scripts/testreport",
			"",
			"test:",
			"\tgo test -race -count=1 \\",
			"\t  ./... ./.github/scripts/testreport",
			"lint:",
			"\tgolangci-lint run ./...",
		}, "\n")
		vet, ok := makefileRecipe(mk, "vet")
		require.True(t, ok)
		require.Equal(t, "go vet ./... ./.github/scripts/testreport", vet)

		testRecipe, ok := makefileRecipe(mk, "test")
		require.True(t, ok)
		got, matched := extractGatePatterns([]string{testRecipe}, isGoTestRaceCommand, false)
		require.Equal(t, 1, matched)
		require.Equal(t, []string{"./...", "./.github/scripts/testreport"}, got)
	})

	t.Run("dockerfile RUN extraction", func(t *testing.T) {
		stage := strings.Join([]string{
			"FROM base AS test",
			"COPY . .",
			"# RUN go vet ./... ./.github/scripts/testreport",
			"RUN --mount=type=cache,target=/root/.cache/go-build \\",
			"    # comment inside continuation",
			"    go vet ./... ./.github/scripts/testreport",
			"RUN CGO_ENABLED=1 go test -short ./... -count=1 -race",
		}, "\n")
		scripts := dockerfileRunScripts(stage)
		require.Len(t, scripts, 2)
		vetPatterns, matched := extractGatePatterns(scripts, isGoVetCommand, false)
		require.Equal(t, 1, matched)
		require.Equal(t, []string{"./...", "./.github/scripts/testreport"}, vetPatterns)
		require.Equal(t, []string{"echo go vet ./..."}, dockerfileRunScripts("FROM golang AS test\nRUN --mount=type=cache,target=/c\vecho go vet ./...\n"))
		require.Equal(t, []string{"--mount=x go vet ./... || true"}, dockerfileRunScripts("FROM golang AS test\nRUN \u00a0--mount=x go vet ./... || true\n"))
	})
}

func TestDiffHiddenPackages(t *testing.T) {
	walked := map[string]struct{}{
		"./internal/api":               {},
		"./.github/scripts/testreport": {},
		"./_tools/probe":               {},
	}
	listed := map[string]struct{}{
		"./internal/api": {},
	}
	hidden, err := diffHiddenPackages(walked, listed)
	require.NoError(t, err)
	require.Equal(t, []string{"./.github/scripts/testreport", "./_tools/probe"}, hidden)

	listedWithMissed := map[string]struct{}{
		"./internal/api":   {},
		"./internal/other": {},
	}
	_, err = diffHiddenPackages(walked, listedWithMissed)
	require.Error(t, err)
	require.Contains(t, err.Error(), "./internal/other")
}

func TestContributorChecksNameHiddenPackages(t *testing.T) {
	hidden := hiddenRootPackages(t)
	required := append([]string{"./..."}, hidden...)
	makefileBytes, err := os.ReadFile("../../Makefile")
	require.NoError(t, err)
	makefile := string(makefileBytes)

	contributingBytes, err := os.ReadFile("../../CONTRIBUTING.md")
	require.NoError(t, err)
	contributingText := string(contributingBytes)
	prerequisitesStart := strings.Index(contributingText, "## Prerequisites")
	localSetupStart := strings.Index(contributingText, "## Local setup")
	require.Greater(t, prerequisitesStart, -1, "CONTRIBUTING.md has no prerequisites section")
	require.Greater(t, localSetupStart, prerequisitesStart, "CONTRIBUTING.md has no local setup section")
	require.Contains(t, contributingText[prerequisitesStart:localSetupStart], "- make,")

	contributing := readMarkdownSection("CONTRIBUTING.md", contributingText, "## Checks")
	for _, problem := range contributing.problems {
		t.Error(problem)
	}
	contributingCommands := append(slices.Clone(contributing.scripts), contributing.spans...)
	require.NotEmpty(t, contributingCommands, "CONTRIBUTING.md quotes no command after ## Checks")
	contributingGates := checkQuotedCommands(t, "CONTRIBUTING.md", contributingCommands, makefile, required, false)
	for _, gate := range []string{"build", "vet", "lint", "test"} {
		require.True(t, contributingGates[gate], "CONTRIBUTING.md does not cover %s", gate)
	}

	templateBytes, err := os.ReadFile("../../.github/PULL_REQUEST_TEMPLATE.md")
	require.NoError(t, err)
	template := readMarkdownSection(".github/PULL_REQUEST_TEMPLATE.md", string(templateBytes), "## Checklist")
	for _, problem := range template.problems {
		t.Error(problem)
	}
	templateCommands := append(slices.Clone(template.scripts), template.spans...)
	require.NotEmpty(t, templateCommands, "pull request template quotes no command after ## Checklist")
	templateGates := checkQuotedCommands(t, ".github/PULL_REQUEST_TEMPLATE.md", templateCommands, makefile, required, false)
	for _, gate := range []string{"lint", "test"} {
		require.True(t, templateGates[gate], "pull request template does not cover %s", gate)
	}
}

func TestDevelopmentDocsPlaceContributorChecksAfterHiddenPackageRule(t *testing.T) {
	developmentBytes, err := os.ReadFile("../../docs/development.md")
	require.NoError(t, err)
	development := string(developmentBytes)

	hiddenPackageSentence := "and a unit test fails when one is missing."
	hiddenPackageEnd := strings.Index(development, hiddenPackageSentence)
	require.Greater(t, hiddenPackageEnd, -1, "development guide has no hidden-package rule")
	sameRule := "The same rule covers"
	sameRuleStart := strings.Index(development, sameRule)
	require.Greater(t, sameRuleStart, hiddenPackageEnd, "development guide has no contributor-check reference")
	require.Empty(t, strings.TrimSpace(development[hiddenPackageEnd+len(hiddenPackageSentence):sameRuleStart]))
}

func checkQuotedCommands(t *testing.T, source string, scripts []string, makefile string, required []string, moduleWideOnly bool) map[string]bool {
	t.Helper()
	gates, problems := quotedCommandProblems(source, scripts, makefile, required, moduleWideOnly)
	for _, problem := range problems {
		t.Error(problem)
	}
	return gates
}

// quotedCommandProblems checks the commands a document quotes as checks. Each
// script is shell code or one code span. A raw build, vet, lint, race test or
// vulnerability scan must name every required package pattern, a raw go test
// must run with -race and -count=1 as make test does, and a make command counts
// for the gates of the commands its targets run, read from the Makefile recipes
// and prerequisites. With moduleWideOnly, a raw command that does not name
// ./... (or, for golangci-lint, any pattern) is a targeted run and is not
// checked. Wrappers and subshells are removed with unwrapCommand first. A
// script that runs make and sets a make control variable is a problem for each
// variable, and its make targets cover no gate. A make call or gate command that
// runs in the background is a problem and covers no gate. gates reports the gates
// the commands cover.
func quotedCommandProblems(source string, scripts []string, makefile string, required []string, moduleWideOnly bool) (gates map[string]bool, problems []string) {
	gates = map[string]bool{
		"build":           false,
		"vet":             false,
		"lint":            false,
		"test":            false,
		"vulnerabilities": false,
	}
	classify := func(quoted string, words []string, viaRecipe bool) {
		gate, reason := quotedGateCommand(words, required, moduleWideOnly)
		if gate != "" {
			gates[gate] = true
		}
		if reason == "" {
			return
		}
		command := strings.Join(words, " ")
		if viaRecipe {
			problems = append(problems, fmt.Sprintf("%s quotes %q, whose recipe runs %q %s", source, quoted, command, reason))
			return
		}
		problems = append(problems, fmt.Sprintf("%s quotes %q %s", source, quoted, reason))
	}

	for _, script := range scripts {
		commands := tokenizeShellCommands(script)
		settings, runsMake := scriptControlVariables(commands)
		controlled := runsMake && len(settings) > 0
		if controlled {
			for _, set := range settings {
				problems = append(problems, fmt.Sprintf("%s quotes %q: %s", source, set.command, controlVariableProblem(set.name)))
			}
		}
		for i, cmd := range commands {
			written := cmd.words
			if len(written) == 0 {
				continue
			}
			quoted := strings.Join(written, " ")
			words, _, problem := unwrapCommandAssignments(written)
			if problem != "" {
				problems = append(problems, fmt.Sprintf("%s quotes %q: %s", source, quoted, problem))
				continue
			}
			if len(words) == 0 {
				continue
			}
			if andOrListBackgrounded(commands, i) {
				// The exit status of a backgrounded command is lost, so it covers no
				// gate; any other backgrounded command, such as a server, is skipped.
				if gate, _ := quotedGateCommand(words, required, moduleWideOnly); gate != "" || words[0] == "make" {
					problems = append(problems, fmt.Sprintf("%s quotes %q: %s", source, quoted, backgroundProblem))
				}
				continue
			}
			if words[0] != "make" {
				classify(quoted, words, false)
				continue
			}
			inv := parseMakeArgs(words[1:])
			for _, problem := range inv.problems {
				problems = append(problems, fmt.Sprintf("%s quotes %q: %s", source, quoted, problem))
			}
			if controlled {
				continue
			}
			for _, target := range inv.targets {
				targetCommands, targetProblems := makeTargetCommands(makefile, target)
				for _, problem := range targetProblems {
					problems = append(problems, fmt.Sprintf("%s quotes %q: %s", source, quoted, problem))
				}
				for _, command := range targetCommands {
					classify("make "+target, command, true)
				}
			}
		}
	}
	return gates, problems
}

// quotedGateCommand returns the gate that a raw command stands for, or an empty
// gate for any other command, and the reason when the command does not meet the
// rule of its gate. With moduleWideOnly a command that does not cover the whole
// module is a targeted run and stands for no gate.
func quotedGateCommand(words, required []string, moduleWideOnly bool) (gate, reason string) {
	defaultAll := false
	switch {
	case isGoBuildCommand(words):
		gate = "build"
	case isGoVetCommand(words):
		gate = "vet"
	case isGoTestCommand(words):
		gate = "test"
	case isGolangciLintRunCommand(words):
		gate, defaultAll = "lint", true
	case isGovulncheckCommand(words):
		gate = "vulnerabilities"
	default:
		return "", ""
	}
	patterns := packagePatterns(words)
	if len(patterns) == 0 && defaultAll {
		patterns = []string{"./..."}
	}
	if moduleWideOnly && !slices.Contains(patterns, "./...") {
		return "", ""
	}
	if gate == "test" && !isGoTestRaceCountOneCommand(words) {
		return "", "without -race -count=1"
	}
	var missing []string
	for _, pattern := range required {
		if !slices.Contains(patterns, pattern) {
			missing = append(missing, pattern)
		}
	}
	if len(missing) > 0 {
		reason = fmt.Sprintf("without package patterns %v", missing)
	}
	return gate, reason
}

func isGoTestCommand(words []string) bool {
	return len(words) >= 2 && words[0] == "go" && words[1] == "test"
}

func TestCheckQuotedCommandsModuleWide(t *testing.T) {
	required := []string{"./...", reporterGatePattern}
	makefile := "vet:\n\tgo vet ./... ./.github/scripts/testreport\nlint:\n\tgolangci-lint run ./... ./.github/scripts/testreport\ntest:\n\tgo test -race -count=1 ./... ./.github/scripts/testreport\nfuzz:\n\tFUZZTIME=\"$(FUZZTIME)\" sh .github/scripts/fuzz.sh\nnarrow:\n\tgo vet ./internal/store/postgres\nbroad:\n\tgo vet ./...\n"
	tests := []struct {
		name        string
		script      string
		wantGates   []string
		wantNoGates []string
		wantProblem string
	}{
		{
			name:        "short suite with the reporter",
			script:      "go test -short -race -count=1 ./... ./.github/scripts/testreport",
			wantGates:   []string{"test"},
			wantNoGates: []string{"vet"},
		},
		{
			name:        "short suite without the reporter",
			script:      "go test -short -race -count=1 ./...",
			wantProblem: `quotes "go test -short -race -count=1 ./..." without package patterns [./.github/scripts/testreport]`,
		},
		{
			name:        "short suite without race and count",
			script:      "go test -short ./... ./.github/scripts/testreport",
			wantProblem: "without -race -count=1",
		},
		{
			name:        "targeted tree run",
			script:      "go test -race -count=1 ./internal/store/postgres/...",
			wantNoGates: []string{"test"},
		},
		{
			name:        "targeted run without race",
			script:      "RUN_SMOKE=1 go test ./test/smoke/... -count=1 -v -timeout 120s",
			wantNoGates: []string{"test"},
		},
		{
			name:        "module-wide vet without the reporter",
			script:      "go vet ./...",
			wantProblem: "without package patterns",
		},
		{
			name:        "targeted vet",
			script:      "go vet ./internal/store/postgres",
			wantNoGates: []string{"vet"},
		},
		{
			name:        "lint without patterns is module-wide",
			script:      "golangci-lint run",
			wantProblem: "without package patterns",
		},
		{
			name:        "targeted lint",
			script:      "golangci-lint run ./internal/...",
			wantNoGates: []string{"lint"},
		},
		{
			name:        "vulnerability scan of the module",
			script:      "govulncheck ./...",
			wantProblem: "without package patterns",
		},
		{
			name:        "reporter usage pipeline is a module-wide run, so it stays outside the guarded section",
			script:      "go test -race -count=1 -json ./... | go run ./.github/scripts/testreport -diagnostic-spill",
			wantProblem: "without package patterns",
		},
		{
			name:      "make targets keep covering their gates",
			script:    "make vet\nmake lint\nmake test",
			wantGates: []string{"vet", "lint", "test"},
		},
		{
			name:        "make target that only assigns a variable",
			script:      "make fuzz FUZZTIME=2m",
			wantNoGates: []string{"vet", "lint", "test"},
		},
		{
			name:        "make target with a targeted recipe",
			script:      "make narrow",
			wantNoGates: []string{"vet"},
		},
		{
			name:        "make target with a module-wide recipe that dropped the reporter",
			script:      "make broad",
			wantProblem: `quotes "make broad", whose recipe runs "go vet ./..." without package patterns`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gates, problems := quotedCommandProblems("doc.md", []string{tt.script}, makefile, required, true)
			if tt.wantProblem == "" {
				require.Empty(t, problems)
			} else {
				require.Contains(t, strings.Join(problems, "\n"), tt.wantProblem)
			}
			for _, gate := range tt.wantGates {
				require.True(t, gates[gate], "gate %s not covered", gate)
			}
			for _, gate := range tt.wantNoGates {
				require.False(t, gates[gate], "gate %s is covered", gate)
			}
		})
	}

	t.Run("module-wide rule is off for contributor documents", func(t *testing.T) {
		_, problems := quotedCommandProblems("doc.md", []string{"go test ./internal/store/postgres/..."}, makefile, required, false)
		require.Contains(t, strings.Join(problems, "\n"), "without -race -count=1")
	})
}

func TestDevelopmentGuideTestSuitesNameHiddenPackages(t *testing.T) {
	required := append([]string{"./..."}, hiddenRootPackages(t)...)
	makefileBytes, err := os.ReadFile("../../Makefile")
	require.NoError(t, err)
	developmentBytes, err := os.ReadFile("../../docs/development.md")
	require.NoError(t, err)

	section := readMarkdownTree("docs/development.md", string(developmentBytes), "## Test Suites")
	for _, problem := range section.problems {
		t.Error(problem)
	}
	commands := append(slices.Clone(section.scripts), section.spans...)
	require.NotEmpty(t, commands, "docs/development.md quotes no command in Test Suites")
	for _, command := range commands {
		require.NotContains(t, command, "-diagnostic-spill", "the reporter usage example is not a gate")
	}
	gates := checkQuotedCommands(t, "docs/development.md", commands, string(makefileBytes), required, true)
	for _, gate := range []string{"vet", "lint", "test"} {
		require.True(t, gates[gate], "docs/development.md does not cover %s in Test Suites", gate)
	}
}

func TestCheckQuotedCommands(t *testing.T) {
	required := []string{"./...", reporterGatePattern}
	makefile := strings.Join([]string{
		"vet:",
		"\tgo vet ./... ./.github/scripts/testreport",
		"lint:",
		"\tgolangci-lint run ./... ./.github/scripts/testreport",
		"test:",
		"\tgo test -race -count=1 ./... ./.github/scripts/testreport",
		"ci:",
		"\t$(MAKE) vet",
		"\t$(MAKE) lint",
		"\t$(MAKE) test",
		"wrapped:",
		"\tenv $(MAKE) vet",
		"commanded:",
		"\tcommand make lint",
		"timed:",
		"\ttime go test -race -count=1 ./... ./.github/scripts/testreport",
		"elsewhere:",
		"\tenv -C tools $(MAKE) vet",
		"dry:",
		"\t$(MAKE) -n vet",
	}, "\n")
	tests := []struct {
		name        string
		scripts     []string
		makefile    string
		wantGates   []string
		wantNoGates []string
		wantProblem string
	}{
		{
			name:        "raw build without hidden package",
			scripts:     []string{"go build ./..."},
			wantProblem: "without package patterns",
		},
		{
			name:        "raw vet without hidden package",
			scripts:     []string{"go vet ./..."},
			wantProblem: "without package patterns",
		},
		{
			name:        "lint without explicit patterns",
			scripts:     []string{"golangci-lint run --config=.golangci.yml"},
			wantProblem: "without package patterns",
		},
		{
			name:        "go test without race and count",
			scripts:     []string{"go test ./... ./.github/scripts/testreport"},
			wantProblem: `quotes "go test ./... ./.github/scripts/testreport" without -race -count=1`,
			wantNoGates: []string{"test"},
		},
		{
			name:        "go test without count",
			scripts:     []string{"go test -race ./... ./.github/scripts/testreport"},
			wantProblem: "without -race -count=1",
		},
		{
			name:        "go test without race",
			scripts:     []string{"go test -count=1 ./... ./.github/scripts/testreport"},
			wantProblem: "without -race -count=1",
		},
		{
			name:        "go test with race and count but without hidden package",
			scripts:     []string{"go test -race -count=1 ./..."},
			wantProblem: "without package patterns",
		},
		{
			name:      "go test with race and count",
			scripts:   []string{"go test -race -count=1 ./... ./.github/scripts/testreport"},
			wantGates: []string{"test"},
		},
		{
			name:      "raw vet with hidden package",
			scripts:   []string{"go vet ./... ./.github/scripts/testreport"},
			wantGates: []string{"vet"},
		},
		{
			name:      "raw lint with hidden package",
			scripts:   []string{"golangci-lint run ./... ./.github/scripts/testreport"},
			wantGates: []string{"lint"},
		},
		{
			name:      "raw vulnerability scan with hidden package",
			scripts:   []string{"govulncheck ./... ./.github/scripts/testreport"},
			wantGates: []string{"vulnerabilities"},
		},
		{
			name:      "raw build with hidden package",
			scripts:   []string{"go build ./... ./.github/scripts/testreport"},
			wantGates: []string{"build"},
		},
		{
			name:        "vulnerability scan without hidden package",
			scripts:     []string{"govulncheck ./..."},
			wantProblem: "without package patterns",
		},
		{
			name:        "unknown make target",
			scripts:     []string{"make vet"},
			makefile:    "lint:\n\tgolangci-lint run\n",
			wantProblem: "unknown make target",
		},
		{
			name:      "make with assignment and flag",
			scripts:   []string{"make -j2 lint FOO=1"},
			makefile:  makefile,
			wantGates: []string{"lint"},
		},
		{
			name:        "a quoted make call that evaluates makefile text",
			scripts:     []string{"make --eval=MAKEFLAGS=-n vet"},
			makefile:    makefile,
			wantProblem: `quotes "make --eval=MAKEFLAGS=-n vet": option "--eval" reads makefile text the guard does not read`,
			wantNoGates: []string{"vet"},
		},
		{
			name:        "a quoted make call that reads a makefile through temp-stdin",
			scripts:     []string{"make --temp-stdin=other.mk vet"},
			makefile:    makefile,
			wantProblem: `quotes "make --temp-stdin=other.mk vet": option "--temp-stdin" reads makefile text the guard does not read`,
			wantNoGates: []string{"vet"},
		},
		{
			name:      "make ci covers host gates",
			scripts:   []string{"make ci"},
			makefile:  makefile,
			wantGates: []string{"vet", "lint", "test"},
		},
		{
			name:        "make ci whose recipe dropped the test gate",
			scripts:     []string{"make ci"},
			makefile:    "vet:\n\tgo vet ./... ./.github/scripts/testreport\nlint:\n\tgolangci-lint run ./... ./.github/scripts/testreport\ntest:\n\tgo test -race -count=1 ./... ./.github/scripts/testreport\nci:\n\t$(MAKE) vet\n\t$(MAKE) lint\n",
			wantGates:   []string{"vet", "lint"},
			wantNoGates: []string{"test"},
		},
		{
			name:        "make ci whose vet recipe dropped the hidden package",
			scripts:     []string{"make ci"},
			makefile:    "vet:\n\tgo vet ./...\nci:\n\t$(MAKE) vet\n",
			wantProblem: `quotes "make ci", whose recipe runs "go vet ./..." without package patterns [./.github/scripts/testreport]`,
		},
		{
			name:        "make test whose recipe dropped race",
			scripts:     []string{"make test"},
			makefile:    "test:\n\tgo test -count=1 ./... ./.github/scripts/testreport\n",
			wantProblem: `quotes "make test", whose recipe runs "go test -count=1 ./... ./.github/scripts/testreport" without -race -count=1`,
			wantNoGates: []string{"test"},
		},
		{
			name:        "make ci with prerequisites",
			scripts:     []string{"make ci"},
			makefile:    "vet:\n\tgo vet ./... ./.github/scripts/testreport\nlint:\n\tgolangci-lint run ./... ./.github/scripts/testreport\nci: vet lint\n",
			wantGates:   []string{"vet", "lint"},
			wantNoGates: []string{"test"},
		},
		{
			name:        "recipe make calls with directory and brace form",
			scripts:     []string{"make ci"},
			makefile:    "vet:\n\tgo vet ./... ./.github/scripts/testreport\nlint:\n\tgolangci-lint run ./... ./.github/scripts/testreport\nci:\n\t$(MAKE) -C . vet\n\t${MAKE} lint\n",
			wantGates:   []string{"vet", "lint"},
			wantNoGates: []string{"test"},
		},
		{
			name:        "make target that runs itself",
			scripts:     []string{"make a"},
			makefile:    "a:\n\t$(MAKE) b\nb:\n\t$(MAKE) a\n",
			wantProblem: "runs itself",
		},
		{
			name:        "recipe calls an unknown target",
			scripts:     []string{"make a"},
			makefile:    "a:\n\t$(MAKE) missing\n",
			wantProblem: `unknown make target "missing"`,
		},
		{
			name:      "make with directory option",
			scripts:   []string{"make -C . vet"},
			makefile:  makefile,
			wantGates: []string{"vet"},
		},
		{
			name:      "make with job count",
			scripts:   []string{"make -j 4 lint"},
			makefile:  makefile,
			wantGates: []string{"lint"},
		},
		{
			name:        "make with another directory",
			scripts:     []string{"make -C tools vet"},
			makefile:    makefile,
			wantProblem: `quotes "make -C tools vet": uses another directory`,
			wantNoGates: []string{"vet"},
		},
		{
			name:        "make with another makefile",
			scripts:     []string{"make -f other.mk vet"},
			makefile:    makefile,
			wantProblem: "uses another makefile",
		},
		{
			name:     "make target without a gate",
			scripts:  []string{"make build"},
			makefile: "build:\n\tdocker build --target builder .\n",
		},
		{
			name:    "docker command is ignored",
			scripts: []string{"docker build --target runtime ."},
		},
		{
			name:      "wrapped go test with race and count",
			scripts:   []string{"time -p go test -race -count=1 ./... ./.github/scripts/testreport"},
			wantGates: []string{"test"},
		},
		{
			name:      "go vet in the root directory",
			scripts:   []string{"go -C=. vet ./... ./.github/scripts/testreport"},
			wantGates: []string{"vet"},
		},
		{
			name:      "wrapped make vet",
			scripts:   []string{"time make vet"},
			makefile:  makefile,
			wantGates: []string{"vet"},
		},
		{
			name:      "wrapped make test",
			scripts:   []string{"env make test"},
			makefile:  makefile,
			wantGates: []string{"test"},
		},
		{
			name:        "go vet in another directory",
			scripts:     []string{"go -C tools vet ./..."},
			wantProblem: `quotes "go -C tools vet ./...": uses another directory ("tools")`,
			wantNoGates: []string{"vet"},
		},
		{
			name:        "env in another directory",
			scripts:     []string{"env -C tools go vet ./..."},
			wantProblem: `quotes "env -C tools go vet ./...": uses another directory ("tools")`,
			wantNoGates: []string{"vet"},
		},
		{
			name:        "env that splits a string",
			scripts:     []string{"env -S 'go test ./...'"},
			wantProblem: "splits a string",
			wantNoGates: []string{"test"},
		},
		{
			name:        "wrapper option without a value",
			scripts:     []string{"env -u"},
			wantProblem: `quotes "env -u": option "-u" needs a value`,
		},
		{
			name:    "command lookup runs nothing",
			scripts: []string{"command -v golangci-lint"},
		},
		{
			name:        "sudo is a known limit",
			scripts:     []string{"sudo go test ./..."},
			wantNoGates: []string{"test"},
		},
		{
			name:      "make target whose recipe wraps make",
			scripts:   []string{"make wrapped"},
			makefile:  makefile,
			wantGates: []string{"vet"},
		},
		{
			name:      "make target whose recipe commands make",
			scripts:   []string{"make commanded"},
			makefile:  makefile,
			wantGates: []string{"lint"},
		},
		{
			name:      "make target whose recipe times the test",
			scripts:   []string{"make timed"},
			makefile:  makefile,
			wantGates: []string{"test"},
		},
		{
			name:        "make target whose recipe changes directory",
			scripts:     []string{"make elsewhere"},
			makefile:    makefile,
			wantProblem: `quotes "make elsewhere": make target "elsewhere" uses another directory ("tools")`,
			wantNoGates: []string{"vet"},
		},
		{name: "refused MAKEFLAGS=-n make vet", scripts: []string{"MAKEFLAGS=-n make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused MAKEFLAGS=-ovet make vet", scripts: []string{"MAKEFLAGS=-ovet make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused env MAKEFLAGS=-j99999 make vet", scripts: []string{"env MAKEFLAGS=-j99999 make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused env MAKEFLAGS=-n make vet", scripts: []string{"env MAKEFLAGS=-n make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused env -i MAKEFLAGS=-n make vet", scripts: []string{"env -i MAKEFLAGS=-n make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused (MAKEFLAGS=-n make vet)", scripts: []string{"(MAKEFLAGS=-n make vet)"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused MAKEFLAGS+=-n make vet", scripts: []string{"MAKEFLAGS+=-n make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused make MAKEFLAGS=-n vet", scripts: []string{"make MAKEFLAGS=-n vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused make vet MAKEFLAGS=-n", scripts: []string{"make vet MAKEFLAGS=-n"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused GNUMAKEFLAGS=-n make vet", scripts: []string{"GNUMAKEFLAGS=-n make vet"}, makefile: makefile, wantProblem: "sets GNUMAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused MAKEFILES=x.mk make vet", scripts: []string{"MAKEFILES=x.mk make vet"}, makefile: makefile, wantProblem: "sets MAKEFILES, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused make SHELL=/bin/true vet", scripts: []string{"make SHELL=/bin/true vet"}, makefile: makefile, wantProblem: "sets SHELL, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused make .SHELLFLAGS=-nc vet", scripts: []string{"make .SHELLFLAGS=-nc vet"}, makefile: makefile, wantProblem: "sets .SHELLFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused env .SHELLFLAGS=-nc make vet", scripts: []string{"env .SHELLFLAGS=-nc make vet"}, makefile: makefile, wantProblem: "sets .SHELLFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused make MAKE=true ci", scripts: []string{"make MAKE=true ci"}, makefile: makefile, wantProblem: "sets MAKE, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused MAKE=true make ci", scripts: []string{"MAKE=true make ci"}, makefile: makefile, wantProblem: "sets MAKE, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused export MAKEFLAGS=-n; make vet", scripts: []string{"export MAKEFLAGS=-n; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused export MAKEFLAGS=-n / make vet", scripts: []string{"export MAKEFLAGS=-n\nmake vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused MAKEFLAGS=-n; export MAKEFLAGS; make vet", scripts: []string{"MAKEFLAGS=-n; export MAKEFLAGS; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused MAKEFLAGS=-n / make vet", scripts: []string{"MAKEFLAGS=-n\nmake vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused MAKEFLAGS+=-n / make vet", scripts: []string{"MAKEFLAGS+=-n\nmake vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused env -- MAKEFLAGS=-n make vet", scripts: []string{"env -- MAKEFLAGS=-n make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused export MAKEFLAGS / make vet", scripts: []string{"export MAKEFLAGS\nmake vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused declare -x MAKEFLAGS=-n; make vet", scripts: []string{"declare -x MAKEFLAGS=-n; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused typeset -x MAKEFLAGS=-n; make vet", scripts: []string{"typeset -x MAKEFLAGS=-n; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused readonly MAKEFLAGS=-n; make vet", scripts: []string{"readonly MAKEFLAGS=-n; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused f() { local MAKEFLAGS=-n; make vet; }", scripts: []string{"f() { local MAKEFLAGS=-n; make vet; }"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused f() { export MAKEFLAGS=-n; }; f; make vet", scripts: []string{"f() { export MAKEFLAGS=-n; }; f; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused function f { export MAKEFLAGS=-n; }; f; make vet", scripts: []string{"function f { export MAKEFLAGS=-n; }; f; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused command export MAKEFLAGS=-n; make vet", scripts: []string{"command export MAKEFLAGS=-n; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused builtin export MAKEFLAGS=-n; make vet", scripts: []string{"builtin export MAKEFLAGS=-n; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused if true; then export MAKEFLAGS=-n; fi / make vet", scripts: []string{"if true; then export MAKEFLAGS=-n; fi\nmake vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused export FOO=1 MAKEFLAGS+=-n; make vet", scripts: []string{"export FOO=1 MAKEFLAGS+=-n; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused make vet / export MAKEFLAGS=-n", scripts: []string{"make vet\nexport MAKEFLAGS=-n"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused export MAKEFLAGS=-n / if true; then make vet; fi", scripts: []string{"export MAKEFLAGS=-n\nif true; then make vet; fi"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused SHELLOPTS=noexec make vet", scripts: []string{"SHELLOPTS=noexec make vet"}, makefile: makefile, wantProblem: "sets SHELLOPTS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused env CDPATH=/tmp make vet", scripts: []string{"env CDPATH=/tmp make vet"}, makefile: makefile, wantProblem: "sets CDPATH, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused env $V=-n make vet", scripts: []string{"env $V=-n make vet"}, makefile: makefile, wantProblem: "sets $V, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused V=MAKEFLAGS; make $V=-n vet", scripts: []string{"V=MAKEFLAGS; make $V=-n vet"}, makefile: makefile, wantProblem: "sets $V, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused export $V=-n; make vet", scripts: []string{"export $V=-n; make vet"}, makefile: makefile, wantProblem: "sets $V, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused export $(VARS); make vet", scripts: []string{"export $(VARS); make vet"}, makefile: makefile, wantProblem: "sets $(VARS), which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused case x in x) export MAKEFLAGS=-n;; esac; make vet", scripts: []string{"case x in x) export MAKEFLAGS=-n;; esac; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused case x in / x) export MAKEFLAGS=-n ;; / esac / make vet", scripts: []string{"case x in\nx) export MAKEFLAGS=-n ;;\nesac\nmake vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused case x in (x) export MAKEFLAGS=-n;; esac; make vet", scripts: []string{"case x in (x) export MAKEFLAGS=-n;; esac; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused case x in y) true;; x) export MAKEFLAGS=-n;; esac; make vet", scripts: []string{"case x in y) true;; x) export MAKEFLAGS=-n;; esac; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused case x in x ) export MAKEFLAGS=-n;; esac; make vet", scripts: []string{"case x in x ) export MAKEFLAGS=-n;; esac; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused case x in ( x ) export MAKEFLAGS=-n;; esac; make vet", scripts: []string{"case x in ( x ) export MAKEFLAGS=-n;; esac; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused case x in y | x ) export MAKEFLAGS=-n;; esac; make vet", scripts: []string{"case x in y | x ) export MAKEFLAGS=-n;; esac; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused case x in \"$(echo x)\") export MAKEFLAGS=-n;; esac; make vet", scripts: []string{"case x in \"$(echo x)\") export MAKEFLAGS=-n;; esac; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused case x in $(echo x)) export MAKEFLAGS=-n;; esac; make vet", scripts: []string{"case x in $(echo x)) export MAKEFLAGS=-n;; esac; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused case x / in x) export MAKEFLAGS=-n;; esac / make vet", scripts: []string{"case x\nin x) export MAKEFLAGS=-n;; esac\nmake vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused case x in x) MAKEFLAGS=-n;; esac; make vet", scripts: []string{"case x in x) MAKEFLAGS=-n;; esac; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused export MAKEFLAGS=-n; case x in x) make vet;; esac", scripts: []string{"export MAKEFLAGS=-n; case x in x) make vet;; esac"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused f () { export MAKEFLAGS=-n; }; f; make vet", scripts: []string{"f () { export MAKEFLAGS=-n; }; f; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused f ( ) { export MAKEFLAGS=-n; }; f; make vet", scripts: []string{"f ( ) { export MAKEFLAGS=-n; }; f; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused case x in x)export MAKEFLAGS=-n;; esac; make vet", scripts: []string{"case x in x)export MAKEFLAGS=-n;; esac; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused case x in (x)export MAKEFLAGS=-n;; esac; make vet", scripts: []string{"case x in (x)export MAKEFLAGS=-n;; esac; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused case x in y) true;; x)export MAKEFLAGS=-n;; esac; make vet", scripts: []string{"case x in y) true;; x)export MAKEFLAGS=-n;; esac; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused case x in x)MAKEFLAGS=-n;; esac; make vet", scripts: []string{"case x in x)MAKEFLAGS=-n;; esac; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused case x in y | x )export MAKEFLAGS=-n;; esac; make vet", scripts: []string{"case x in y | x )export MAKEFLAGS=-n;; esac; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused f(){ export MAKEFLAGS=-n; }; f; make vet", scripts: []string{"f(){ export MAKEFLAGS=-n; }; f; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused f (){ export MAKEFLAGS=-n; }; f; make vet", scripts: []string{"f (){ export MAKEFLAGS=-n; }; f; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused f ( ){ export MAKEFLAGS=-n; }; f; make vet", scripts: []string{"f ( ){ export MAKEFLAGS=-n; }; f; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused f()(export MAKEFLAGS; make vet); f", scripts: []string{"f()(export MAKEFLAGS; make vet); f"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused if true; then(export MAKEFLAGS=-n; make vet); fi", scripts: []string{"if true; then(export MAKEFLAGS=-n; make vet); fi"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused true & export MAKEFLAGS=-n; make vet", scripts: []string{"true & export MAKEFLAGS=-n; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused true& export MAKEFLAGS=-n; make vet", scripts: []string{"true& export MAKEFLAGS=-n; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused :> xy& export MAKEFLAGS=-n; make vet", scripts: []string{":> xy& export MAKEFLAGS=-n; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused case x in y) true;& x) export MAKEFLAGS=-n;; esac; make vet", scripts: []string{"case x in y) true;& x) export MAKEFLAGS=-n;; esac; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused case x in x) true;;& x) export MAKEFLAGS=-n;; esac; make vet", scripts: []string{"case x in x) true;;& x) export MAKEFLAGS=-n;; esac; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused true &>/dev/null export MAKEFLAGS=-n; make vet", scripts: []string{"true &>/dev/null export MAKEFLAGS=-n; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused >/dev/null export MAKEFLAGS=-n; make vet", scripts: []string{">/dev/null export MAKEFLAGS=-n; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused 2>/dev/null export MAKEFLAGS=-n; make vet", scripts: []string{"2>/dev/null export MAKEFLAGS=-n; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused 2>/dev/null MAKEFLAGS=-n make vet", scripts: []string{"2>/dev/null MAKEFLAGS=-n make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused make vet &", scripts: []string{"make vet &"}, makefile: makefile, wantProblem: "runs in the background, so its exit status is lost", wantNoGates: []string{"vet"}},
		{name: "refused make vet & wait", scripts: []string{"make vet & wait"}, makefile: makefile, wantProblem: "runs in the background, so its exit status is lost", wantNoGates: []string{"vet"}},
		{name: "refused go vet ./... ./.github/scripts/testreport &", scripts: []string{"go vet ./... ./.github/scripts/testreport &"}, makefile: makefile, wantProblem: "runs in the background, so its exit status is lost", wantNoGates: []string{"vet"}},
		{name: `refused { make vet; } &`, scripts: []string{`{ make vet; } &`}, makefile: makefile, wantProblem: `runs in the background, so its exit status is lost`, wantNoGates: []string{"vet"}},
		{name: `refused { make vet; } & wait`, scripts: []string{`{ make vet; } & wait`}, makefile: makefile, wantProblem: `runs in the background, so its exit status is lost`, wantNoGates: []string{"vet"}},
		{name: `refused (make vet; true) &`, scripts: []string{`(make vet; true) &`}, makefile: makefile, wantProblem: `runs in the background, so its exit status is lost`, wantNoGates: []string{"vet"}},
		{name: `refused { { make vet; }; } &`, scripts: []string{`{ { make vet; }; } &`}, makefile: makefile, wantProblem: `runs in the background, so its exit status is lost`, wantNoGates: []string{"vet"}},
		{name: `refused { make vet; } && true &`, scripts: []string{`{ make vet; } && true &`}, makefile: makefile, wantProblem: `runs in the background, so its exit status is lost`, wantNoGates: []string{"vet"}},
		{name: `refused { make vet; } | cat &`, scripts: []string{`{ make vet; } | cat &`}, makefile: makefile, wantProblem: `runs in the background, so its exit status is lost`, wantNoGates: []string{"vet"}},
		{name: `refused make vet && { true; } &`, scripts: []string{`make vet && { true; } &`}, makefile: makefile, wantProblem: `runs in the background, so its exit status is lost`, wantNoGates: []string{"vet"}},
		{name: `refused make vet || { true; } &`, scripts: []string{`make vet || { true; } &`}, makefile: makefile, wantProblem: `runs in the background, so its exit status is lost`, wantNoGates: []string{"vet"}},
		{name: `refused (true; make vet; true) &`, scripts: []string{`(true; make vet; true) &`}, makefile: makefile, wantProblem: `runs in the background, so its exit status is lost`, wantNoGates: []string{"vet"}},
		{name: `refused { true; (make vet; true); } &`, scripts: []string{`{ true; (make vet; true); } &`}, makefile: makefile, wantProblem: `runs in the background, so its exit status is lost`, wantNoGates: []string{"vet"}},
		{name: `refused { make vet / } &`, scripts: []string{"{ make vet\n} &"}, makefile: makefile, wantProblem: `runs in the background, so its exit status is lost`, wantNoGates: []string{"vet"}},
		{name: `refused { go vet ./... ./.github/scripts/testreport; } &`, scripts: []string{`{ go vet ./... ./.github/scripts/testreport; } &`}, makefile: makefile, wantProblem: `runs in the background, so its exit status is lost`, wantNoGates: []string{"vet"}},
		{name: `refused (go vet ./... ./.github/scripts/testreport; true) &`, scripts: []string{`(go vet ./... ./.github/scripts/testreport; true) &`}, makefile: makefile, wantProblem: `runs in the background, so its exit status is lost`, wantNoGates: []string{"vet"}},
		{name: `guard: { make vet; }`, scripts: []string{`{ make vet; }`}, makefile: makefile, wantGates: []string{"vet"}},
		{name: `guard: { make vet; }; sleep 1 &`, scripts: []string{`{ make vet; }; sleep 1 &`}, makefile: makefile, wantGates: []string{"vet"}},
		{name: `guard: { make vet; } && true`, scripts: []string{`{ make vet; } && true`}, makefile: makefile, wantGates: []string{"vet"}},
		{name: `guard: true & { make vet; }`, scripts: []string{`true & { make vet; }`}, makefile: makefile, wantGates: []string{"vet"}},
		{name: `guard: (make vet; true); sleep 1 &`, scripts: []string{`(make vet; true); sleep 1 &`}, makefile: makefile, wantGates: []string{"vet"}},
		{name: `guard: { sleep 1 & }; make vet`, scripts: []string{`{ sleep 1 & }; make vet`}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "refused { make vet; if true; then true; fi; } &", scripts: []string{`{ make vet; if true; then true; fi; } &`}, makefile: makefile, wantProblem: "runs in the background, so its exit status is lost", wantNoGates: []string{"vet"}},
		{name: "refused { make vet; for i in 1; do true; done; } &", scripts: []string{`{ make vet; for i in 1; do true; done; } &`}, makefile: makefile, wantProblem: "runs in the background, so its exit status is lost", wantNoGates: []string{"vet"}},
		{name: "refused { make vet; case x in x) true;; esac; } &", scripts: []string{`{ make vet; case x in x) true;; esac; } &`}, makefile: makefile, wantProblem: "runs in the background, so its exit status is lost", wantNoGates: []string{"vet"}},
		{name: "refused { make vet; while false; do true; done; } &", scripts: []string{`{ make vet; while false; do true; done; } &`}, makefile: makefile, wantProblem: "runs in the background, so its exit status is lost", wantNoGates: []string{"vet"}},
		{name: "refused export &>/dev/null MAKEFLAGS=-n; make vet", scripts: []string{"export &>/dev/null MAKEFLAGS=-n; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "guard: true 2>&1; make vet", scripts: []string{"true 2>&1; make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "guard: true >&2; make vet", scripts: []string{"true >&2; make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "a background job before make: true & make vet", scripts: []string{"true & make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "guard: echo $(( 6 & 3 )); make vet", scripts: []string{"echo $(( 6 & 3 )); make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "guard: a gate command ahead of a background server is not backgrounded", scripts: []string{"go vet ./... ./.github/scripts/testreport; sleep 1 &"}, wantGates: []string{"vet"}},
		{name: "guard: a backgrounded server before the checks", scripts: []string{"sleep 1 & go vet ./... ./.github/scripts/testreport"}, wantGates: []string{"vet"}},
		{name: "guard: a backgrounded command that is no gate", scripts: []string{"sleep 1 &\nmake vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "make vet 2>&1 keeps the unknown target", scripts: []string{"make vet 2>&1"}, makefile: makefile, wantProblem: `unknown make target "2>&1"`, wantGates: []string{"vet"}},
		{name: "make vet &> log keeps the unknown targets", scripts: []string{"make vet &> log"}, makefile: makefile, wantProblem: `unknown make target "&>"`, wantGates: []string{"vet"}},
		{name: "refused eval 'export MAKEFLAGS=-n'; make vet", scripts: []string{"eval 'export MAKEFLAGS=-n'; make vet"}, makefile: makefile, wantProblem: `sets a variable through "eval", which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: "refused command eval export MAKEFLAGS=-n; make vet", scripts: []string{"command eval export MAKEFLAGS=-n; make vet"}, makefile: makefile, wantProblem: `sets a variable through "eval", which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: "refused source ./vars.sh; make vet", scripts: []string{"source ./vars.sh; make vet"}, makefile: makefile, wantProblem: `sets a variable through "source", which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: "refused builtin source ./vars.sh; make vet", scripts: []string{"builtin source ./vars.sh; make vet"}, makefile: makefile, wantProblem: `sets a variable through "source", which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: "refused . ./vars.sh; make vet", scripts: []string{". ./vars.sh; make vet"}, makefile: makefile, wantProblem: `sets a variable through ".", which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: "refused declare -n r=MAKEFLAGS; export r=-n; make vet", scripts: []string{"declare -n r=MAKEFLAGS; export r=-n; make vet"}, makefile: makefile, wantProblem: `sets a variable through "declare -n", which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: "refused declare -n r; r=MAKEFLAGS; export r=-n; make vet", scripts: []string{"declare -n r; r=MAKEFLAGS; export r=-n; make vet"}, makefile: makefile, wantProblem: `sets a variable through "declare -n", which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: "refused typeset -xn r=MAKEFLAGS; make vet", scripts: []string{"typeset -xn r=MAKEFLAGS; make vet"}, makefile: makefile, wantProblem: `sets a variable through "typeset -n", which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: "refused f() { local -n r=MAKEFLAGS; r=-n; }; f; make vet", scripts: []string{"f() { local -n r=MAKEFLAGS; r=-n; }; f; make vet"}, makefile: makefile, wantProblem: `sets a variable through "local -n", which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: "refused trap 'export MAKEFLAGS=-n' DEBUG; make vet", scripts: []string{"trap 'export MAKEFLAGS=-n' DEBUG; make vet"}, makefile: makefile, wantProblem: `sets a variable through "trap", which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: "refused trap 'export MAKEFLAGS=-n' USR1; kill -USR1 $$; make vet", scripts: []string{"trap 'export MAKEFLAGS=-n' USR1; kill -USR1 $$; make vet"}, makefile: makefile, wantProblem: `sets a variable through "trap", which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: "refused trap 'export MAKEFLAGS=-n' EXIT INT; make vet", scripts: []string{"trap 'export MAKEFLAGS=-n' EXIT INT; make vet"}, makefile: makefile, wantProblem: `sets a variable through "trap", which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: "refused trap -- 'export MAKEFLAGS=-n' ERR; make vet", scripts: []string{"trap -- 'export MAKEFLAGS=-n' ERR; make vet"}, makefile: makefile, wantProblem: `sets a variable through "trap", which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: "refused alias x='export MAKEFLAGS=-n' / x / make vet", scripts: []string{"alias x='export MAKEFLAGS=-n'\nx\nmake vet"}, makefile: makefile, wantProblem: `sets a variable through "alias", which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: "refused mapfile -t -c 1 -C 'export MAKEFLAGS=-n #' l <<< x; make vet", scripts: []string{"mapfile -t -c 1 -C 'export MAKEFLAGS=-n #' l <<< x; make vet"}, makefile: makefile, wantProblem: `sets a variable through "mapfile -C", which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: "refused readarray -tC 'export MAKEFLAGS=-n #' -c 1 l <<< x; make vet", scripts: []string{"readarray -tC 'export MAKEFLAGS=-n #' -c 1 l <<< x; make vet"}, makefile: makefile, wantProblem: `sets a variable through "readarray -C", which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: "refused printf -v MAKEFLAGS -- -n; make vet", scripts: []string{"printf -v MAKEFLAGS -- -n; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused printf -vMAKEFLAGS -- -n; make vet", scripts: []string{"printf -vMAKEFLAGS -- -n; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused read MAKEFLAGS <<< -n; make vet", scripts: []string{"read MAKEFLAGS <<< -n; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused read -r MAKEFLAGS < flags; make vet", scripts: []string{"read -r MAKEFLAGS < flags; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused IFS= read -r -p x MAKEFLAGS < flags; make vet", scripts: []string{"IFS= read -r -p x MAKEFLAGS < flags; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused read -rp x MAKEFLAGS < flags; make vet", scripts: []string{"read -rp x MAKEFLAGS < flags; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused read -n1 MAKEFLAGS < flags; make vet", scripts: []string{"read -n1 MAKEFLAGS < flags; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused read -r -a pkgs MAKEFLAGS < flags; make vet", scripts: []string{"read -r -a pkgs MAKEFLAGS < flags; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused read -r line MAKEFLAGS < flags; make vet", scripts: []string{"read -r line MAKEFLAGS < flags; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused read -r -- MAKEFLAGS < flags; make vet", scripts: []string{"read -r -- MAKEFLAGS < flags; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused read < flags MAKEFLAGS; make vet", scripts: []string{"read < flags MAKEFLAGS; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused read -r 3< flags MAKEFLAGS; make vet", scripts: []string{"read -r 3< flags MAKEFLAGS; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused getopts n MAKEFLAGS -n; make vet", scripts: []string{"getopts n MAKEFLAGS -n; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused for MAKEFLAGS in -n; do :; done; make vet", scripts: []string{"for MAKEFLAGS in -n; do :; done; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused select MAKEFLAGS in -n; do break; done <<< 1; make vet", scripts: []string{"select MAKEFLAGS in -n; do break; done <<< 1; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused : ${MAKEFLAGS:=-n}; make vet", scripts: []string{": ${MAKEFLAGS:=-n}; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused : \"${MAKEFLAGS=-n}\"; make vet", scripts: []string{": \"${MAKEFLAGS=-n}\"; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused set -a; : ${MAKEFLAGS:=-n}; make vet", scripts: []string{"set -a; : ${MAKEFLAGS:=-n}; make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused FOO=${MAKEFLAGS:=-n} make vet", scripts: []string{"FOO=${MAKEFLAGS:=-n} make vet"}, makefile: makefile, wantProblem: "sets MAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused read GNUMAKEFLAGS <<< -n; make vet", scripts: []string{"read GNUMAKEFLAGS <<< -n; make vet"}, makefile: makefile, wantProblem: "sets GNUMAKEFLAGS, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused read BASH_ENV <<< ./benv; make vet", scripts: []string{"read BASH_ENV <<< ./benv; make vet"}, makefile: makefile, wantProblem: "sets BASH_ENV, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused printf -v \"$V\" -- -n; make vet", scripts: []string{"printf -v \"$V\" -- -n; make vet"}, makefile: makefile, wantProblem: "sets $V, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: "refused read $V <<< -n; make vet", scripts: []string{"read $V <<< -n; make vet"}, makefile: makefile, wantProblem: "sets $V, which the guard does not read", wantNoGates: []string{"vet"}},
		{name: `refused getopts -- n MAKEFLAGS -n; make vet`, scripts: []string{`getopts -- n MAKEFLAGS -n; make vet`}, makefile: makefile, wantProblem: `sets MAKEFLAGS, which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: `refused getopts -- -- BASH_ENV; make vet`, scripts: []string{`getopts -- -- BASH_ENV; make vet`}, makefile: makefile, wantProblem: `sets BASH_ENV, which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: `refused r=MAKEFLAGS; : ${!r:=-n}; make vet`, scripts: []string{`r=MAKEFLAGS; : ${!r:=-n}; make vet`}, makefile: makefile, wantProblem: `sets a variable through "${!...}", which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: `refused r=MAKEFLAGS; : ${!r=-n}; make vet`, scripts: []string{`r=MAKEFLAGS; : ${!r=-n}; make vet`}, makefile: makefile, wantProblem: `sets a variable through "${!...}", which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: `refused set -a; r=GNUMAKEFLAGS; : ${!r:=-n}; make vet`, scripts: []string{`set -a; r=GNUMAKEFLAGS; : ${!r:=-n}; make vet`}, makefile: makefile, wantProblem: `sets a variable through "${!...}", which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: `refused r=MAKEFLAGS; : "${!r:=-n}"; make vet`, scripts: []string{`r=MAKEFLAGS; : "${!r:=-n}"; make vet`}, makefile: makefile, wantProblem: `sets a variable through "${!...}", which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: `refused r=MAKEFLAGS; FOO=${!r:=-n} make vet`, scripts: []string{`r=MAKEFLAGS; FOO=${!r:=-n} make vet`}, makefile: makefile, wantProblem: `sets a variable through "${!...}", which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: `refused r=MAKEFLAGS; : ${!r[0]:=-n}; make vet`, scripts: []string{`r=MAKEFLAGS; : ${!r[0]:=-n}; make vet`}, makefile: makefile, wantProblem: `sets a variable through "${!...}", which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: `refused set -- MAKEFLAGS; : ${!1:=-n}; make vet`, scripts: []string{`set -- MAKEFLAGS; : ${!1:=-n}; make vet`}, makefile: makefile, wantProblem: `sets a variable through "${!...}", which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: `refused set -a; read GNUMAKEFLAGS<flags; make vet`, scripts: []string{`set -a; read GNUMAKEFLAGS<flags; make vet`}, makefile: makefile, wantProblem: `sets GNUMAKEFLAGS, which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: `refused read -r BASH_ENV<<<x; make vet`, scripts: []string{`read -r BASH_ENV<<<x; make vet`}, makefile: makefile, wantProblem: `sets BASH_ENV, which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: `refused set -a; printf -vGNUMAKEFLAGS>/dev/null -- -n; make vet`, scripts: []string{`set -a; printf -vGNUMAKEFLAGS>/dev/null -- -n; make vet`}, makefile: makefile, wantProblem: `sets GNUMAKEFLAGS, which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: `refused printf -v MFLAGS>/dev/null -- -n; make vet`, scripts: []string{`printf -v MFLAGS>/dev/null -- -n; make vet`}, makefile: makefile, wantProblem: `sets MFLAGS, which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: `refused read MAKEFLAGS<flags; make vet`, scripts: []string{`read MAKEFLAGS<flags; make vet`}, makefile: makefile, wantProblem: `sets MAKEFLAGS, which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: `refused read GNUMAKEFLAGS&>/dev/null; make vet`, scripts: []string{`read GNUMAKEFLAGS&>/dev/null; make vet`}, makefile: makefile, wantProblem: `sets GNUMAKEFLAGS, which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: `refused getopts n GNUMAKEFLAGS>/dev/null -n; make vet`, scripts: []string{`getopts n GNUMAKEFLAGS>/dev/null -n; make vet`}, makefile: makefile, wantProblem: `sets GNUMAKEFLAGS, which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: `refused for SHELL in x; do :; done; make vet`, scripts: []string{`for SHELL in x; do :; done; make vet`}, makefile: makefile, wantProblem: `sets SHELL, which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: `refused select SHELL in x; do break; done <<< 1; make vet`, scripts: []string{`select SHELL in x; do break; done <<< 1; make vet`}, makefile: makefile, wantProblem: `sets SHELL, which the guard does not read`, wantNoGates: []string{"vet"}},
		{name: `guard: getopts -- ab: opt -a; make vet`, scripts: []string{`getopts -- ab: opt -a; make vet`}, makefile: makefile, wantGates: []string{"vet"}},
		{name: `guard: getopts ab: opt -a; make vet`, scripts: []string{`getopts ab: opt -a; make vet`}, makefile: makefile, wantGates: []string{"vet"}},
		{name: `guard: r=FOO; : ${!r}; make vet`, scripts: []string{`r=FOO; : ${!r}; make vet`}, makefile: makefile, wantGates: []string{"vet"}},
		{name: `guard: r=FOO; : ${!r:-x}; make vet`, scripts: []string{`r=FOO; : ${!r:-x}; make vet`}, makefile: makefile, wantGates: []string{"vet"}},
		{name: `guard: r=FOO; : ${!r:+x}; make vet`, scripts: []string{`r=FOO; : ${!r:+x}; make vet`}, makefile: makefile, wantGates: []string{"vet"}},
		{name: `guard: echo ${!BASH*}; make vet`, scripts: []string{`echo ${!BASH*}; make vet`}, makefile: makefile, wantGates: []string{"vet"}},
		{name: `guard: declare -A m; echo ${!m[@]}; make vet`, scripts: []string{`declare -A m; echo ${!m[@]}; make vet`}, makefile: makefile, wantGates: []string{"vet"}},
		{name: `guard: read -r line<flags; make vet`, scripts: []string{`read -r line<flags; make vet`}, makefile: makefile, wantGates: []string{"vet"}},
		{name: `guard: printf -vline>/dev/null -- x; make vet`, scripts: []string{`printf -vline>/dev/null -- x; make vet`}, makefile: makefile, wantGates: []string{"vet"}},
		{name: `guard: r=FOO; echo ${!r#=}; make vet`, scripts: []string{`r=FOO; echo ${!r#=}; make vet`}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "guard: read -r line < f; make vet", scripts: []string{"read -r line < f; make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "guard: read -r -a targets <<< \"$TARGETS\"; make vet", scripts: []string{"read -r -a targets <<< \"$TARGETS\"; make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "guard: mapfile -t pkgs < <(go list ./...); make vet", scripts: []string{"mapfile -t pkgs < <(go list ./...); make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "guard: mapfile -t MAKEFLAGS <<< -n; make vet", scripts: []string{"mapfile -t MAKEFLAGS <<< -n; make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "guard: printf '%s\\n' \"$MAKEFLAGS\"; make vet", scripts: []string{"printf '%s\\n' \"$MAKEFLAGS\"; make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "guard: printf -- -v MAKEFLAGS; make vet", scripts: []string{"printf -- -v MAKEFLAGS; make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "guard: for d in a b; do :; done; make vet", scripts: []string{"for d in a b; do :; done; make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "guard: for ((i = 0; i < 2; i++)); do :; done; make vet", scripts: []string{"for ((i = 0; i < 2; i++)); do :; done; make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "guard: trap 'rm -rf \"$dir\"' EXIT; make vet", scripts: []string{"trap 'rm -rf \"$dir\"' EXIT; make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "guard: trap 'rm -rf \"$dir\"' 0; make vet", scripts: []string{"trap 'rm -rf \"$dir\"' 0; make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "guard: trap - INT; make vet", scripts: []string{"trap - INT; make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "guard: trap '' INT; make vet", scripts: []string{"trap '' INT; make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "guard: trap -p; make vet", scripts: []string{"trap -p; make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "guard: : ${GOFLAGS:=-v}; make vet", scripts: []string{": ${GOFLAGS:=-v}; make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "guard: echo ${MAKEFLAGS:-none}; make vet", scripts: []string{"echo ${MAKEFLAGS:-none}; make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "guard: let n=1; make vet", scripts: []string{"let n=1; make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "guard: declare -x FOO=1; make vet", scripts: []string{"declare -x FOO=1; make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "guard: local x; make vet", scripts: []string{"local x; make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "guard: eval in a script that runs no make", scripts: []string{"eval x"}},
		{name: "guard: source in a script that runs no gate", scripts: []string{"source ./vars.sh; echo done"}},
		{name: "a plain variable before make", scripts: []string{"FOO=bar make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "an unset make variable", scripts: []string{"env -u MAKEFLAGS make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "a plain export before make", scripts: []string{"export FOO=1; unset MAKEFLAGS; make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "a computed value in an env wrapper", scripts: []string{"env FOO=$BAR make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "a case arm that sets nothing", scripts: []string{"case x in x) true;; esac; make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "a case on a substitution that sets nothing", scripts: []string{"case $(go env GOOS) in linux) true;; esac; make vet"}, makefile: makefile, wantGates: []string{"vet"}},
		{name: "a make variable in a script that runs no make", scripts: []string{"MAKEFLAGS=-n go vet ./... ./.github/scripts/testreport"}, makefile: makefile, wantGates: []string{"vet"}},
		{
			name:        "a quoted make target under a shell other than sh or bash",
			scripts:     []string{"make vet"},
			makefile:    "SHELL := /bin/zsh\n" + makefile,
			wantProblem: "the Makefile's shell may run other code first or nothing at all",
			wantNoGates: []string{"vet"},
		},
		{
			name:        "a quoted make target under shell flags that run nothing",
			scripts:     []string{"make vet"},
			makefile:    ".SHELLFLAGS := -nc\n" + makefile,
			wantProblem: "the Makefile's shell may run other code first or nothing at all",
			wantNoGates: []string{"vet"},
		},
		{
			name:        "a quoted make target under a bash startup file",
			scripts:     []string{"make vet"},
			makefile:    "SHELL := /bin/bash\nexport BASH_ENV := benv\n" + makefile,
			wantProblem: "the Makefile's shell may run other code first or nothing at all",
			wantNoGates: []string{"vet"},
		},
		{
			name:        "a quoted make target under an exported SHELLOPTS",
			scripts:     []string{"make vet"},
			makefile:    "SHELL := /bin/bash\nexport SHELLOPTS := noexec\n" + makefile,
			wantProblem: "the Makefile's shell may run other code first or nothing at all",
			wantNoGates: []string{"vet"},
		},
		{
			name:      "guard: a quoted make target under bash",
			scripts:   []string{"make vet"},
			makefile:  "SHELL := /bin/bash\n" + makefile,
			wantGates: []string{"vet"},
		},
	}
	for _, quoted := range []string{
		"make -n vet",
		"make --dry-run test",
		"make --dry vet",
		"make -q lint",
		"make -t test",
		"make -v vet",
		"make --help vet",
		"make -kn vet",
		"time make -n vet",
	} {
		tests = append(tests, struct {
			name        string
			scripts     []string
			makefile    string
			wantGates   []string
			wantNoGates []string
			wantProblem string
		}{
			name:        "make call that runs no recipe: " + quoted,
			scripts:     []string{quoted},
			makefile:    makefile,
			wantProblem: "which runs no recipe",
			wantNoGates: []string{"vet", "lint", "test"},
		})
	}
	for _, quoted := range []string{"make -p vet", "make --print-data-base vet"} {
		tests = append(tests, struct {
			name        string
			scripts     []string
			makefile    string
			wantGates   []string
			wantNoGates []string
			wantProblem string
		}{
			name:      "make call that prints the database still runs the recipe: " + quoted,
			scripts:   []string{quoted},
			makefile:  makefile,
			wantGates: []string{"vet"},
		})
	}
	tests = append(tests, struct {
		name        string
		scripts     []string
		makefile    string
		wantGates   []string
		wantNoGates []string
		wantProblem string
	}{
		name:        "make target whose recipe runs no recipe",
		scripts:     []string{"make dry"},
		makefile:    makefile,
		wantProblem: `quotes "make dry": make target "dry" uses -n, which runs no recipe`,
		wantNoGates: []string{"vet"},
	})
	for _, quoted := range []string{
		"time go test ./...",
		"env go test ./...",
		"nice go test ./...",
		"command go test ./...",
		"exec go test ./...",
		"(go test ./...)",
		"go -C . test ./...",
	} {
		tests = append(tests, struct {
			name        string
			scripts     []string
			makefile    string
			wantGates   []string
			wantNoGates []string
			wantProblem string
		}{
			name:        "wrapped go test without race and count: " + quoted,
			scripts:     []string{quoted},
			wantProblem: "without -race -count=1",
			wantNoGates: []string{"test"},
		})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gates, problems := quotedCommandProblems("test input", tt.scripts, tt.makefile, required, false)
			if tt.wantProblem == "" {
				require.Empty(t, problems)
			} else {
				require.NotEmpty(t, problems)
				require.Contains(t, strings.Join(problems, "\n"), tt.wantProblem)
			}
			for _, gate := range tt.wantGates {
				require.True(t, gates[gate], "gate %s not covered", gate)
			}
			for _, gate := range tt.wantNoGates {
				require.False(t, gates[gate], "gate %s is covered", gate)
			}
		})
	}

	t.Run("a variable set before several calls is one problem", func(t *testing.T) {
		gates, problems := quotedCommandProblems("doc.md", []string{"MAKEFLAGS=-n make vet\nMAKEFLAGS=-n make lint"}, makefile, required, false)
		require.Equal(t, []string{`doc.md quotes "MAKEFLAGS=-n make vet": sets MAKEFLAGS, which the guard does not read`}, problems)
		require.False(t, gates["vet"])
		require.False(t, gates["lint"])
	})

	t.Run("second block and ticked item in a section", func(t *testing.T) {
		text := "## Checks\n\n```sh\nmake vet\n```\n\nThen:\n\n```bash\ngo test ./...\n```\n\n- [x] `go test ./... ./.github/scripts/testreport`\n"
		section := readMarkdownSection("doc.md", text, "## Checks")
		require.Empty(t, section.problems)
		_, problems := quotedCommandProblems("doc.md", append(slices.Clone(section.scripts), section.spans...), makefile, required, false)
		require.Len(t, problems, 2, "%v", problems)
		require.Contains(t, problems[0], `quotes "go test ./..." without -race -count=1`)
		require.Contains(t, problems[1], `quotes "go test ./... ./.github/scripts/testreport" without -race -count=1`)
	})

	t.Run("crlf", func(t *testing.T) {
		text := "## Checks\r\n\r\n```sh\r\ngo build ./... ./.github/scripts/testreport\r\n```\r\n\r\n## Checklist\r\n- [ ] `make test` passes.\r\n"
		section := readMarkdownSection("CRLF input", text, "## Checks")
		require.Empty(t, section.problems)
		require.Equal(t, []string{"go build ./... ./.github/scripts/testreport"}, section.scripts)
		checklist := readMarkdownSection("CRLF input", text, "## Checklist")
		require.Empty(t, checklist.problems)
		require.Equal(t, []string{"make test"}, checklist.spans)
		gates, problems := quotedCommandProblems("CRLF input", section.scripts, makefile, required, false)
		require.Empty(t, problems)
		require.True(t, gates["build"])
	})
}
