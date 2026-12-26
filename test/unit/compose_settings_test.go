package unit

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
)

// composeService is the part of a Compose service that the settings tests read.
type composeService struct {
	Ports       []string           `yaml:"ports"`
	EnvFile     []string           `yaml:"env_file"`
	Environment map[string]*string `yaml:"environment"`
	Healthcheck struct {
		Test []string `yaml:"test"`
	} `yaml:"healthcheck"`
}

func readComposeApp(t *testing.T, path string) composeService {
	t.Helper()
	root, err := os.OpenRoot(filepath.Join("..", ".."))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	data, err := root.ReadFile(path)
	require.NoError(t, err)
	var file struct {
		Services map[string]composeService `yaml:"services"`
	}
	require.NoError(t, yaml.Unmarshal(data, &file))
	app, ok := file.Services["app"]
	require.True(t, ok, "%s has no service app", path)
	return app
}

// interpolate resolves the variable references of a Compose value the way
// "docker compose config" does: $$, $NAME, ${NAME}, ${NAME:-word}, ${NAME-word},
// ${NAME:+word}, ${NAME+word}, ${NAME:?message} and ${NAME?message}, with the
// words resolved again.
func interpolate(value string, env map[string]string) (string, error) {
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] != '$' {
			out.WriteByte(value[i])
			continue
		}
		i++
		if i >= len(value) {
			return "", fmt.Errorf("%q ends in $", value)
		}
		switch value[i] {
		case '$':
			out.WriteByte('$')
		case '{':
			depth, end := 1, -1
			for j := i + 1; j < len(value) && end < 0; j++ {
				switch {
				case value[j] == '$' && j+1 < len(value) && value[j+1] == '{':
					depth++
					j++
				case value[j] == '}':
					depth--
					if depth == 0 {
						end = j
					}
				}
			}
			if end < 0 {
				return "", fmt.Errorf("%q has an unclosed ${", value)
			}
			resolved, err := interpolateReference(value[i+1:end], env)
			if err != nil {
				return "", err
			}
			out.WriteString(resolved)
			i = end
		default:
			j := i
			for j < len(value) && (value[j] == '_' || value[j] >= 'A' && value[j] <= 'Z' || value[j] >= 'a' && value[j] <= 'z' || j > i && value[j] >= '0' && value[j] <= '9') {
				j++
			}
			if j == i {
				return "", fmt.Errorf("%q has a $ that names no variable", value)
			}
			out.WriteString(env[value[i:j]])
			i = j - 1
		}
	}
	return out.String(), nil
}

var composeReference = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)(?:(:?[-+?])(.*))?$`)

func interpolateReference(body string, env map[string]string) (string, error) {
	match := composeReference.FindStringSubmatch(body)
	if match == nil {
		return "", fmt.Errorf("unsupported reference ${%s}", body)
	}
	name, operator, word := match[1], match[2], match[3]
	value, set := env[name]
	missing := !set || (strings.HasPrefix(operator, ":") && value == "")
	switch strings.TrimPrefix(operator, ":") {
	case "":
		return value, nil
	case "-":
		if missing {
			return interpolate(word, env)
		}
		return value, nil
	case "+":
		if missing {
			return "", nil
		}
		return interpolate(word, env)
	default:
		if missing {
			return "", fmt.Errorf("required variable %s is missing: %s", name, word)
		}
		return value, nil
	}
}

var composeVariable = regexp.MustCompile(`\$\{?([A-Za-z_][A-Za-z0-9_]*)`)

// composeReferences returns the names of the variables that a value reads.
func composeReferences(value string) []string {
	var names []string
	for _, match := range composeVariable.FindAllStringSubmatch(strings.ReplaceAll(value, "$$", ""), -1) {
		names = append(names, match[1])
	}
	return names
}

// publishedPorts returns the host and container port of every published port
// of a service after interpolation.
func publishedPorts(t *testing.T, app composeService, env map[string]string) [][2]string {
	t.Helper()
	var ports [][2]string
	for _, spec := range app.Ports {
		resolved, err := interpolate(spec, env)
		require.NoError(t, err)
		parts := strings.Split(resolved, ":")
		require.GreaterOrEqual(t, len(parts), 2, "port %q", resolved)
		ports = append(ports, [2]string{parts[len(parts)-2], parts[len(parts)-1]})
	}
	return ports
}

func TestComposePublishesThePortTheServerListensOn(t *testing.T) {
	secrets := map[string]string{"QUARRY_POSTGRES_PASSWORD": "password", "QUARRY_SERVICE_TOKEN": "token"}
	for _, tt := range []struct {
		file, setting string
		secrets       bool
	}{
		{"docker-compose.yml", "SERVER_PORT", false},
		{"docker-compose.local.yml", "QUARRY_SERVER_PORT", true},
	} {
		for _, value := range []string{"", "8081", "9090", "65535"} {
			t.Run(fmt.Sprintf("%s %s=%q", tt.file, tt.setting, value), func(t *testing.T) {
				app := readComposeApp(t, tt.file)
				// Compose reads .env for the interpolation, and the service reads
				// the same file through env_file.
				file := map[string]string{}
				if value != "" {
					file[tt.setting] = value
				}
				interpolation := mergeVariables(file, nil)
				if tt.secrets {
					interpolation = mergeVariables(file, secrets)
				}
				container := map[string]string{}
				if slices.Contains(app.EnvFile, ".env") {
					container = mergeVariables(file, nil)
				}
				for name, entry := range app.Environment {
					require.NotNil(t, entry, "%s passes %s from the shell", tt.file, name)
					resolved, err := interpolate(*entry, interpolation)
					require.NoError(t, err)
					container[name] = resolved
				}

				t.Setenv("SERVER_PORT", container["SERVER_PORT"])
				t.Setenv("GO_RAG_FAKE_MODE", "true")
				t.Setenv("VECTOR_STORE", "postgres")
				t.Setenv("DATABASE_URL", "postgres://rag:password@db:5432/rag")
				cfg, err := config.Load()
				require.NoError(t, err)

				ports := publishedPorts(t, app, interpolation)
				require.Len(t, ports, 1)
				require.Equal(t, [2]string{cfg.ServerPort, cfg.ServerPort}, ports[0],
					"the host reaches port %s of the container, where the server listens on %s", ports[0][1], cfg.ServerPort)
				if value == "" {
					require.Equal(t, "8081", cfg.ServerPort, "without the setting the port stays 8081")
				}
				if len(app.Healthcheck.Test) > 0 {
					check, err := interpolate(strings.Join(app.Healthcheck.Test, " "), interpolation)
					require.NoError(t, err)
					require.Contains(t, check, "127.0.0.1:"+cfg.ServerPort+"/readyz", "the health check asks the port of the server")
				}
			})
		}
	}
}

func mergeVariables(a, b map[string]string) map[string]string {
	merged := map[string]string{}
	for _, m := range []map[string]string{a, b} {
		for k, v := range m {
			merged[k] = v
		}
	}
	return merged
}

// fakeModeAlias names the settings that the local stack reads under a shorter
// name that its guides use.
var fakeModeAlias = map[string]string{"GO_RAG_FAKE_MODE": "QUARRY_FAKE_MODE"}

// serviceSettings returns the names of the environment variables that the
// server reads: the variables of the guide, every name that the server code
// passes to an environment lookup, and every string of internal/config with the
// shape of a name, because the tables there pass their names as variables.
func serviceSettings(t *testing.T) []string {
	t.Helper()
	names := map[string]bool{}
	guide, err := os.ReadFile("../../docs/configuration.md")
	require.NoError(t, err)
	text, _, _ := strings.Cut(string(guide), "## MCP Server Environment")
	for _, match := range regexp.MustCompile("(?m)^\\| `([A-Z][A-Z0-9_]*)` \\|").FindAllStringSubmatch(text, -1) {
		names[match[1]] = true
	}
	require.NotEmpty(t, names, "docs/configuration.md lists no variable")

	shape := regexp.MustCompile(`^[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+$`)
	for _, root := range []string{"../../internal", "../../cmd/server"} {
		require.NoError(t, filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() && entry.Name() == "testutil" {
				return filepath.SkipDir
			}
			if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				return err
			}
			inConfig := filepath.Base(filepath.Dir(path)) == "config"
			ast.Inspect(file, func(n ast.Node) bool {
				if literal, ok := n.(*ast.BasicLit); ok && inConfig && literal.Kind == token.STRING {
					if value, err := strconv.Unquote(literal.Value); err == nil && shape.MatchString(value) {
						names[value] = true
					}
				}
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) == 0 {
					return true
				}
				var callee string
				switch fun := call.Fun.(type) {
				case *ast.Ident:
					callee = fun.Name
				case *ast.SelectorExpr:
					callee = fun.Sel.Name
				}
				name, ok := call.Args[0].(*ast.BasicLit)
				if !ok || name.Kind != token.STRING || !strings.Contains(strings.ToLower(callee), "env") {
					return true
				}
				if value, err := strconv.Unquote(name.Value); err == nil && shape.MatchString(value) {
					names[value] = true
				}
				return true
			})
			return nil
		}))
	}
	// These settings have no effect. A start names them only to warn, or to refuse a wrong value.
	for _, retired := range []string{"PINECONE_ENVIRONMENT", "PRESERVE_SOURCE_LINE_BOUNDARIES", "SYNTHESIS_CONTEXT_POLICY"} {
		delete(names, retired)
	}
	sorted := make([]string, 0, len(names))
	for name := range names {
		sorted = append(sorted, name)
	}
	sort.Strings(sorted)
	return sorted
}

// localStackEnvironment resolves the environment of the local stack's service
// with the given variables of the interpolation.
func localStackEnvironment(t *testing.T, interpolation map[string]string) map[string]string {
	t.Helper()
	app := readComposeApp(t, "docker-compose.local.yml")
	container := map[string]string{}
	for name, entry := range app.Environment {
		require.NotNil(t, entry, "docker-compose.local.yml passes %s from the shell", name)
		resolved, err := interpolate(*entry, interpolation)
		require.NoError(t, err, name)
		container[name] = resolved
	}
	return container
}

func TestLocalComposePassesEverySetting(t *testing.T) {
	app := readComposeApp(t, "docker-compose.local.yml")
	settings := serviceSettings(t)

	var missing, extra, shell []string
	for _, name := range settings {
		if _, ok := app.Environment[name]; !ok {
			missing = append(missing, name)
		}
	}
	for name, entry := range app.Environment {
		if !slices.Contains(settings, name) {
			extra = append(extra, name)
		}
		if entry == nil {
			shell = append(shell, name)
			continue
		}
		for _, reference := range composeReferences(*entry) {
			if !strings.HasPrefix(reference, "QUARRY_") {
				shell = append(shell, name+" reads "+reference)
			}
		}
	}
	sort.Strings(extra)
	sort.Strings(shell)
	require.Empty(t, missing, "docker-compose.local.yml drops these settings of the server without a message; pass each as NAME: ${QUARRY_NAME:-}")
	require.Empty(t, extra, "docker-compose.local.yml passes names that the server no longer reads")
	require.Empty(t, shell, "docker-compose.local.yml reads variables that do not start with QUARRY_")

	secrets := map[string]string{"QUARRY_POSTGRES_PASSWORD": "password", "QUARRY_SERVICE_TOKEN": "token"}
	named, leaked := map[string]string{}, map[string]string{}
	for name := range app.Environment {
		reference := "QUARRY_" + name
		if alias, ok := fakeModeAlias[name]; ok {
			reference = alias
		}
		named[reference] = "set-" + name
		leaked[name] = "shell-" + name
	}
	for _, name := range []string{"QUARRY_POSTGRES_PASSWORD", "QUARRY_SERVICE_TOKEN"} {
		named[name], leaked[name] = secrets[name], secrets[name]
	}
	// A name with the prefix reaches the server; the same name without it does not.
	fromPrefixed := localStackEnvironment(t, named)
	fromShell := localStackEnvironment(t, leaked)
	for name := range app.Environment {
		if name == "SERVICE_TOKEN" {
			continue
		}
		require.Equal(t, "set-"+name, fromPrefixed[name], "QUARRY_%s does not reach %s", name, name)
		require.NotEqual(t, "shell-"+name, fromShell[name], "%s is passed from the shell", name)
	}
}

// The local stack passes every setting, set or not, so a setting that it
// leaves empty must behave exactly like one that is not set.
func TestEmptySettingEqualsNoSetting(t *testing.T) {
	secrets := map[string]string{"QUARRY_POSTGRES_PASSWORD": "password", "QUARRY_SERVICE_TOKEN": "token"}
	container := localStackEnvironment(t, secrets)
	var empty []string
	for name, value := range container {
		if value == "" {
			empty = append(empty, name)
		}
	}
	sort.Strings(empty)
	require.NotEmpty(t, empty)

	load := func(t *testing.T, unset bool) *config.Config {
		for name, value := range container {
			t.Setenv(name, value)
			if unset && value == "" {
				require.NoError(t, os.Unsetenv(name))
			}
		}
		cfg, err := config.Load()
		require.NoError(t, err)
		return cfg
	}
	var withEmpty, withoutValue *config.Config
	t.Run("empty", func(t *testing.T) { withEmpty = load(t, false) })
	t.Run("unset", func(t *testing.T) { withoutValue = load(t, true) })
	require.Equal(t, withoutValue, withEmpty, "an empty value differs from no value for one of %v", empty)
}
