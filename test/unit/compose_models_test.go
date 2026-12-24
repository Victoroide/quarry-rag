package unit

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
)

// modelService is the part of a Compose service that the model group tests read.
type modelService struct {
	Image       string             `yaml:"image"`
	Profiles    []string           `yaml:"profiles"`
	Ports       []any              `yaml:"ports"`
	Expose      []any              `yaml:"expose"`
	NetworkMode string             `yaml:"network_mode"`
	Volumes     []string           `yaml:"volumes"`
	Restart     string             `yaml:"restart"`
	Entrypoint  []string           `yaml:"entrypoint"`
	Command     []string           `yaml:"command"`
	Environment map[string]string  `yaml:"environment"`
	DependsOn   map[string]modelOn `yaml:"depends_on"`
	Build       map[string]string  `yaml:"build"`
}

type modelOn struct {
	Condition string `yaml:"condition"`
}

func readLocalServices(t *testing.T) map[string]modelService {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "docker-compose.local.yml"))
	require.NoError(t, err)
	var file struct {
		Services map[string]modelService `yaml:"services"`
	}
	require.NoError(t, yaml.Unmarshal(data, &file))
	return file.Services
}

var pinnedOllama = regexp.MustCompile(`^ollama/ollama:(\d+\.\d+\.\d+)@sha256:[0-9a-f]{64}$`)

// The group "models" must add services and change none of the others: without
// the group the stack is what it was, and "docker compose config" shows the
// same file.
func TestLocalComposeModelGroupChangesNothingElse(t *testing.T) {
	services := readLocalServices(t)
	require.Contains(t, services, "db")
	require.Contains(t, services, "app")
	require.Empty(t, services["db"].Profiles, "db is part of the stack without the group")
	require.Empty(t, services["app"].Profiles, "app is part of the stack without the group")
	require.Equal(t, map[string]modelOn{"db": {Condition: "service_healthy"}}, services["app"].DependsOn,
		"app may wait only for the database: a dependency on a service of the group shows in the output of config without the group")

	var group []string
	for name, service := range services {
		if len(service.Profiles) > 0 {
			require.Equal(t, []string{"models"}, service.Profiles, "%s is in a group other than models", name)
			group = append(group, name)
		}
	}
	sort.Strings(group)
	require.Equal(t, []string{"ollama", "ollama-pull"}, group)
}

// The model server is reached by its name on the network of the stack. A port
// or the network of the host would open it to the machine's network.
func TestLocalComposeModelServerPublishesNothing(t *testing.T) {
	for name, service := range readLocalServices(t) {
		if name != "ollama" && name != "ollama-pull" {
			continue
		}
		require.Empty(t, service.Ports, "%s publishes a port", name)
		require.Empty(t, service.Expose, "%s exposes a port", name)
		require.Empty(t, service.NetworkMode, "%s sets network_mode", name)
	}
}

// One version of Ollama, the same in the server and in the job that downloads
// the models, and the version that the guide names.
func TestLocalComposeOllamaVersionIsFixed(t *testing.T) {
	services := readLocalServices(t)
	server, pull := services["ollama"], services["ollama-pull"]
	match := pinnedOllama.FindStringSubmatch(server.Image)
	require.NotNil(t, match, "ollama must name a version and a digest, got %q", server.Image)
	require.Equal(t, server.Image, pull.Image, "the job and the server run one image")
	guide, err := os.ReadFile(filepath.Join("..", "..", "docs", "deployment.md"))
	require.NoError(t, err)
	require.Contains(t, string(guide), "Ollama "+match[1], "the guide must name the version of the image")
}

// The server starts after the job has downloaded the models into the volume
// that the server mounts, and the job does not start again by itself.
func TestLocalComposeModelsAreDownloadedBeforeTheServerStarts(t *testing.T) {
	services := readLocalServices(t)
	server, pull := services["ollama"], services["ollama-pull"]
	require.Equal(t, map[string]modelOn{"ollama-pull": {Condition: "service_completed_successfully"}}, server.DependsOn)
	require.Equal(t, "no", pull.Restart)
	require.Equal(t, server.Volumes, pull.Volumes)
	require.Equal(t, []string{"ollama:/root/.ollama"}, server.Volumes)
	require.NotEqual(t, "unless-stopped", pull.Restart)
}

// The job downloads the two models of the guide, and each only when it is not in
// the volume, so a second start needs no network.
func TestLocalComposeDownloadsTheModelsOfTheGuide(t *testing.T) {
	pull := readLocalServices(t)["ollama-pull"]
	script := strings.Join(pull.Command, "\n")
	guide, err := os.ReadFile(filepath.Join("..", "..", "docs", "deployment.md"))
	require.NoError(t, err)
	for _, setting := range []string{"QUARRY_OPENAI_CHAT_MODEL", "QUARRY_OPENAI_EMBEDDING_MODEL"} {
		match := regexp.MustCompile(setting + `=([^\\ ]+)`).FindStringSubmatch(string(guide))
		require.NotNil(t, match, "the guide sets %s", setting)
		require.Contains(t, script, match[1], "the job does not download %s", match[1])
	}
	require.Contains(t, script, `ollama show "$$model"`, "a model that is in the volume is not downloaded again")
	require.Equal(t, []string{"/bin/sh", "-ec"}, pull.Entrypoint, "-e ends the job with an error when a download fails")
}

// A prompt of the size that the service builds needs more than the 4,096 tokens
// that Ollama takes without a graphics processor.
func TestLocalComposeModelServerTakesTheWindowOfTheGuide(t *testing.T) {
	server := readLocalServices(t)["ollama"]
	require.Equal(t, "8192", server.Environment["OLLAMA_CONTEXT_LENGTH"])
}

// QUARRY_IMAGE names a published image. Empty means building the checkout, so
// the build stays and the empty value gives no image.
func TestLocalComposeImageSettingChoosesBetweenImageAndBuild(t *testing.T) {
	app := readLocalServices(t)["app"]
	require.Equal(t, "${QUARRY_IMAGE:-}", app.Image)
	require.Equal(t, "runtime", app.Build["target"])
	empty, err := interpolate(app.Image, map[string]string{})
	require.NoError(t, err)
	require.Empty(t, empty)
	named, err := interpolate(app.Image, map[string]string{"QUARRY_IMAGE": "registry.example/quarry:1.2.3"})
	require.NoError(t, err)
	require.Equal(t, "registry.example/quarry:1.2.3", named)
}
