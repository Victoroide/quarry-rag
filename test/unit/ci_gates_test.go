package unit

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Victoroide/quarry-rag/internal/testutil"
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
	stages := dockerStages(t)

	type gateCheck struct {
		name        string
		source      string
		commandDesc string
		scripts     func(t *testing.T) []string
		match       func([]string) bool
		defaultAll  bool
	}

	makeTargetScripts := func(target string) func(t *testing.T) []string {
		return func(t *testing.T) []string {
			t.Helper()
			recipe, ok := makefileRecipe(makefile, target)
			require.True(t, ok, "Makefile target %q not found", target)
			return []string{recipe}
		}
	}

	workflowRunScripts := func(source map[string]any, jobName string) func(t *testing.T) []string {
		return func(t *testing.T) []string {
			t.Helper()
			return rootRunScripts(workflowSteps(t, workflowJob(t, source, jobName)))
		}
	}

	dockerStageScripts := func(stageName string) func(t *testing.T) []string {
		return func(t *testing.T) []string {
			t.Helper()
			stage, ok := stages[stageName]
			require.True(t, ok, "Dockerfile stage %q not found", stageName)
			return dockerfileRunScripts(stage)
		}
	}

	gates := []gateCheck{
		{
			name:        "make vet",
			source:      "Makefile target vet",
			commandDesc: "`go vet`",
			scripts:     makeTargetScripts("vet"),
			match:       isGoVetCommand,
		},
		{
			name:        "make lint",
			source:      "Makefile target lint",
			commandDesc: "`golangci-lint run`",
			scripts:     makeTargetScripts("lint"),
			match:       isGolangciLintRunCommand,
			defaultAll:  true,
		},
		{
			name:        "make test",
			source:      "Makefile target test",
			commandDesc: "`go test -race`",
			scripts:     makeTargetScripts("test"),
			match:       isGoTestRaceCommand,
		},
		{
			name:        "ci lint",
			source:      "job lint golangci-lint-action args",
			commandDesc: "`golangci-lint-action` args",
			scripts: func(t *testing.T) []string {
				t.Helper()
				steps := workflowSteps(t, workflowJob(t, workflow, "lint"))
				inputs := stepInputs(t, stepUsing(t, steps, "golangci/golangci-lint-action"))
				args, _ := inputs["args"].(string)
				args = strings.ReplaceAll(strings.ReplaceAll(args, "\r\n", " "), "\n", " ")
				return []string{"golangci-lint run " + args}
			},
			match:      isGolangciLintRunCommand,
			defaultAll: true,
		},
		{
			name:        "ci race",
			source:      "job test",
			commandDesc: "`go test -race`",
			scripts:     workflowRunScripts(workflow, "test"),
			match:       isGoTestRaceCountOneCommand,
		},
		{
			name:        "ci vulnerabilities",
			source:      "job govulncheck",
			commandDesc: "`govulncheck`",
			scripts:     workflowRunScripts(workflow, "govulncheck"),
			match:       isGovulncheckCommand,
		},
		{
			name:        "ci build",
			source:      "job build",
			commandDesc: "`go build`",
			scripts:     workflowRunScripts(workflow, "build"),
			match:       isGoBuildCommand,
		},
		{
			name:        "codeql build",
			source:      "CodeQL job analyze",
			commandDesc: "`go build`",
			scripts:     workflowRunScripts(codeql, "analyze"),
			match:       isGoBuildCommand,
		},
		{
			name:        "docker test vet",
			source:      "Dockerfile stage test",
			commandDesc: "`go vet`",
			scripts:     dockerStageScripts("test"),
			match:       isGoVetCommand,
		},
		{
			name:        "docker test suite",
			source:      "Dockerfile stage test",
			commandDesc: "`go test -race`",
			scripts:     dockerStageScripts("test"),
			match:       isGoTestRaceCommand,
		},
		{
			name:        "docker lint",
			source:      "Dockerfile stage lint",
			commandDesc: "`golangci-lint run`",
			scripts:     dockerStageScripts("lint"),
			match:       isGolangciLintRunCommand,
			defaultAll:  true,
		},
	}

	for _, gate := range gates {
		t.Run(gate.name, func(t *testing.T) {
			patterns, matched := extractGatePatterns(gate.scripts(t), gate.match, gate.defaultAll)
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

// rootRunScripts returns the run scripts of steps that execute in the
// repository root. A step with another working-directory builds a nested module,
// so its ./... must not satisfy a root-module gate.
func rootRunScripts(steps []map[string]any) []string {
	var scripts []string
	for _, step := range steps {
		workingDirectory, _ := step["working-directory"].(string)
		if workingDirectory = strings.TrimSpace(workingDirectory); workingDirectory != "" && path.Clean(workingDirectory) != "." {
			continue
		}
		if run, ok := step["run"].(string); ok && strings.TrimSpace(run) != "" {
			scripts = append(scripts, run)
		}
	}
	return scripts
}

func TestRootRunScriptsSkipNestedWorkingDirectories(t *testing.T) {
	rootStep := map[string]any{"run": "go build ./... ./.github/scripts/testreport"}
	nestedStep := map[string]any{"working-directory": "tools/diagrams", "run": "go build ./..."}
	dotStep := map[string]any{"working-directory": "./.", "run": "go vet ./..."}
	emptyStep := map[string]any{"run": "  "}
	usesStep := map[string]any{"uses": "actions/checkout@v1"}

	scripts := rootRunScripts([]map[string]any{usesStep, rootStep, nestedStep, dotStep, emptyStep})
	require.Equal(t, []string{"go build ./... ./.github/scripts/testreport", "go vet ./..."}, scripts)

	patterns, matched := extractGatePatterns(scripts, isGoBuildCommand, false)
	require.Equal(t, 1, matched)
	require.Contains(t, patterns, "./...")

	missingRoot := map[string]any{"run": "go build ./cmd/..."}
	scripts = rootRunScripts([]map[string]any{missingRoot, nestedStep})
	patterns, matched = extractGatePatterns(scripts, isGoBuildCommand, false)
	require.Equal(t, 1, matched)
	require.NotContains(t, patterns, "./...", "the nested module's ./... must not count for the root")

	scripts = rootRunScripts([]map[string]any{{"run": "go -C tools/diagrams build ./..."}})
	_, matched = extractGatePatterns(scripts, isGoBuildCommand, false)
	require.Zero(t, matched, "go -C is not a package build gate")
}

// hiddenRootPackages returns sorted ./-prefixed root-module packages skipped by
// Go's ./... pattern (directories whose path includes a leading "." or "_").
// Both build.Default.MatchFile and go list evaluate build constraints for the
// host platform, so a directory whose Go files are all excluded by build tags
// on the current host is omitted from both sets.
func hiddenRootPackages(t *testing.T) []string {
	t.Helper()
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOWORK", "off")

	root, err := filepath.Abs("../..")
	require.NoError(t, err)
	root, err = filepath.EvalSymlinks(root)
	require.NoError(t, err)

	goMod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	require.NoError(t, err)
	require.False(t, testutil.HasGoModIgnoreDirective(goMod),
		"go.mod contains an ignore directive; update this walk to model ignored directories")

	walked, err := walkRootModulePackages(root)
	require.NoError(t, err)

	listed := listRootModulePackages(t, root)

	hidden, err := diffHiddenPackages(walked, listed)
	require.NoError(t, err)
	require.Contains(t, hidden, reporterGatePattern,
		"module walk must see hidden package %s", reporterGatePattern)
	return hidden
}

func walkRootModulePackages(root string) (map[string]struct{}, error) {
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

func listRootModulePackages(t *testing.T, root string) map[string]struct{} {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(t.Context(), "go", "list", "-e", "-f", "{{.Dir}}", "./...")
	cmd.Dir = root
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Run(), "go list failed: %s", stderr.String())

	listed := make(map[string]struct{})
	for line := range strings.SplitSeq(strings.TrimSpace(stdout.String()), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		resolved, err := filepath.EvalSymlinks(line)
		require.NoError(t, err)
		pattern, err := relativePackagePattern(root, resolved)
		require.NoError(t, err)
		listed[pattern] = struct{}{}
	}
	return listed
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
// "&&" and "||", and drops leading NAME=value environment assignments.
func gatePatterns(script string) [][]string {
	s := strings.ReplaceAll(script, "\r\n", "\n")
	var commands [][]string
	var cmd []string
	var word strings.Builder
	inWord := false
	inSingle := false
	inDouble := false

	flushWord := func() {
		if inWord {
			cmd = append(cmd, word.String())
			word.Reset()
			inWord = false
		}
	}
	flushCmd := func() {
		flushWord()
		for len(cmd) > 0 && isEnvAssignment(cmd[0]) {
			cmd = cmd[1:]
		}
		if len(cmd) > 0 {
			commands = append(commands, cmd)
			cmd = nil
		}
	}

	for i := 0; i < len(s); i++ {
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
		case '\n', ';':
			flushCmd()
		case '|':
			flushCmd()
			if i+1 < len(s) && (s[i+1] == '|' || s[i+1] == '&') {
				i++
			}
		case '&':
			if i+1 < len(s) && s[i+1] == '&' {
				flushCmd()
				i++
			} else {
				word.WriteByte(c)
				inWord = true
			}
		default:
			word.WriteByte(c)
			inWord = true
		}
	}
	flushCmd()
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
	for _, script := range scripts {
		for _, words := range gatePatterns(script) {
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

func dockerfileRunScripts(stage string) []string {
	text := strings.ReplaceAll(stage, "\r\n", "\n")
	rawLines := strings.Split(text, "\n")

	var instructions []string
	var cur strings.Builder
	continuing := false
	for _, line := range rawLines {
		trimmed := strings.TrimSpace(line)
		if continuing && strings.HasPrefix(trimmed, "#") {
			continue
		}
		if !continuing {
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
		}
		withoutTrail := strings.TrimRight(line, " \t")
		if strings.HasSuffix(withoutTrail, "\\") {
			cur.WriteString(strings.TrimSuffix(withoutTrail, "\\"))
			cur.WriteByte(' ')
			continuing = true
			continue
		}
		cur.WriteString(line)
		instructions = append(instructions, cur.String())
		cur.Reset()
		continuing = false
	}
	if cur.Len() > 0 {
		instructions = append(instructions, cur.String())
	}

	var scripts []string
	for _, instr := range instructions {
		trimmed := strings.TrimSpace(instr)
		fields := strings.Fields(trimmed)
		if len(fields) < 2 || !strings.EqualFold(fields[0], "RUN") {
			continue
		}
		rest := strings.TrimSpace(trimmed[len(fields[0]):])
		for strings.HasPrefix(rest, "--") {
			idx := strings.IndexAny(rest, " \t")
			if idx < 0 {
				rest = ""
				break
			}
			rest = strings.TrimSpace(rest[idx+1:])
		}
		if rest != "" {
			scripts = append(scripts, rest)
		}
	}
	return scripts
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
// checked. Wrappers and subshells are removed with unwrapCommand first. gates
// reports the gates the commands cover.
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
		for _, written := range gatePatterns(script) {
			quoted := strings.Join(written, " ")
			words, problem := unwrapCommand(written)
			if problem != "" {
				problems = append(problems, fmt.Sprintf("%s quotes %q: %s", source, quoted, problem))
				continue
			}
			if len(words) == 0 {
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
			for _, target := range inv.targets {
				commands, targetProblems := makeTargetCommands(makefile, target)
				for _, problem := range targetProblems {
					problems = append(problems, fmt.Sprintf("%s quotes %q: %s", source, quoted, problem))
				}
				for _, command := range commands {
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
