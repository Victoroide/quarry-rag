package unit

import (
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
)

// stackImageDirectory is where the image holds the files of the local stack.
const stackImageDirectory = "/usr/share/quarry-rag/"

// stackFileNames are the Compose files and what they need beside them.
var stackFileNames = []string{"docker-compose.local.yml", "docker-compose.tika.json", "docker-compose.tika.yml"}

// A person who takes the files from the image has an empty directory and nothing
// else: every path of the files must be one of the files that the image holds,
// or a name that Compose makes itself.
func TestLocalStackFilesNeedOnlyEachOtherBesideThem(t *testing.T) {
	type compose struct {
		Include  any `yaml:"include"`
		Services map[string]struct {
			EnvFile any      `yaml:"env_file"`
			Extends any      `yaml:"extends"`
			Volumes []string `yaml:"volumes"`
			Build   struct {
				Context string `yaml:"context"`
			} `yaml:"build"`
			Secrets any `yaml:"secrets"`
			Configs any `yaml:"configs"`
		} `yaml:"services"`
		Volumes map[string]any `yaml:"volumes"`
	}
	root, err := os.OpenRoot(filepath.Join("..", ".."))
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()
	for _, name := range []string{"docker-compose.local.yml", "docker-compose.tika.yml"} {
		data, err := root.ReadFile(name)
		require.NoError(t, err)
		var file compose
		require.NoError(t, yaml.Unmarshal(data, &file))
		require.Nil(t, file.Include, "%s includes a file", name)
		for service, definition := range file.Services {
			require.Nil(t, definition.EnvFile, "%s: %s reads an env file, which the person does not have", name, service)
			require.Nil(t, definition.Extends, "%s: %s extends a file", name, service)
			require.Nil(t, definition.Secrets, "%s: %s mounts a secret from a file", name, service)
			require.Nil(t, definition.Configs, "%s: %s mounts a config from a file", name, service)
			if definition.Build.Context != "" {
				require.Equal(t, ".", definition.Build.Context, "%s: %s builds from another directory", name, service)
			}
			for _, volume := range definition.Volumes {
				source, _, _ := strings.Cut(volume, ":")
				if _, named := file.Volumes[source]; named {
					continue
				}
				require.True(t, strings.HasPrefix(source, "./"), "%s: %s mounts %q, which is neither a named volume nor a file beside the Compose file", name, service, source)
				require.Contains(t, stackFileNames, path.Base(source), "%s: %s mounts %q, which the image does not hold", name, service, source)
				require.Equal(t, path.Base(source), strings.TrimPrefix(source, "./"), "%s: %s mounts a file in a directory", name, service)
			}
		}
	}
}

// The files that the image holds are those that the Dockerfile copies, and each is a
// file of the repository.
func TestImageHoldsTheStackFiles(t *testing.T) {
	root, err := os.OpenRoot(filepath.Join("..", ".."))
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()
	data, err := root.ReadFile("Dockerfile")
	require.NoError(t, err)
	match := regexp.MustCompile(`(?m)^COPY (?:--chmod=0644 )?(docker-compose\.\S+(?: docker-compose\.\S+)*) ` + regexp.QuoteMeta(stackImageDirectory) + `$`).FindStringSubmatch(string(data))
	require.NotNil(t, match, "the runtime stage copies the stack files into %s", stackImageDirectory)
	// COPY --chmod gives a directory that it creates the mode of the files, which
	// closes it to the account of the service.
	before, _, _ := strings.Cut(string(data), match[0])
	require.Contains(t, before, "mkdir -m 0755 "+strings.TrimSuffix(stackImageDirectory, "/")+"\n", "the directory must exist before the files are copied")
	copied := strings.Fields(match[1])
	slices.Sort(copied)
	require.Equal(t, stackFileNames, copied)
	for _, name := range copied {
		info, statErr := root.Stat(name)
		require.NoError(t, statErr)
		require.True(t, info.Mode().IsRegular())
	}
	ignore, err := root.ReadFile(".dockerignore")
	require.NoError(t, err)
	for _, name := range stackFileNames {
		require.NotRegexp(t, `(?m)^/?`+regexp.QuoteMeta(name)+`$`, string(ignore), "%s must stay in the build context", name)
	}
}

// The model server keeps its models loaded, so that the first question after a
// pause does not wait for a load and is not cut to fewer excerpts.
func TestLocalComposeModelServerKeepsItsModelsLoaded(t *testing.T) {
	server := readLocalServices(t)["ollama"]
	require.Equal(t, "${QUARRY_OLLAMA_KEEP_ALIVE:--1}", server.Environment["OLLAMA_KEEP_ALIVE"], "-1 unless .env.local names another time")
	require.Empty(t, readLocalServices(t)["ollama-pull"].Environment["OLLAMA_KEEP_ALIVE"], "the job that downloads the models loads none")
}
