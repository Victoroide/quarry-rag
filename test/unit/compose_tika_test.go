package unit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"

	"github.com/Victoroide/quarry-rag/internal/config"
)

var pinnedTika = regexp.MustCompile(`^apache/tika:4\.\d+\.\d+-\d+-full@sha256:[0-9a-f]{64}$`)

// TestTikaExampleClosesTheServer checks that only the service reaches the server, and what its container can use.
func TestTikaExampleClosesTheServer(t *testing.T) {
	var file struct {
		Services map[string]map[string]any `yaml:"services"`
		Networks map[string]map[string]any `yaml:"networks"`
	}
	data, err := os.ReadFile(filepath.Join("..", "..", "docker-compose.tika.yml"))
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(data, &file))
	require.Len(t, file.Services, 2, "the file adds a server and changes only the service")
	require.Equal(t, map[string]any{
		"environment": map[string]any{"OCR_PROVIDER": "tika", "OCR_BASE_URL": "http://tika:9998"},
		"networks":    []any{"default", "tika"},
	}, file.Services["app"])
	require.Equal(t, map[string]map[string]any{"tika": {"internal": true}}, file.Networks)

	server := file.Services["tika"]
	require.Regexp(t, pinnedTika, server["image"])
	delete(server, "image")
	require.Equal(t, map[string]any{
		"command":       []any{"-c", "/tika-config.json"},
		"volumes":       []any{"./docker-compose.tika.json:/tika-config.json:ro"},
		"networks":      []any{"tika"},
		"read_only":     true,
		"tmpfs":         []any{"/tmp:size=512m,mode=1777"},
		"cap_drop":      []any{"ALL"},
		"security_opt":  []any{"no-new-privileges:true"},
		"mem_limit":     "2g",
		"memswap_limit": "2g",
		"cpus":          2,
		"pids_limit":    300,
		"logging":       map[string]any{"driver": "json-file", "options": map[string]any{"max-size": "10m", "max-file": "3"}},
		"restart":       "unless-stopped",
	}, server)
}

// TestTikaExampleHasTheLimitsOfTheService compares the configuration of the server with the defaults of the settings.
func TestTikaExampleHasTheLimitsOfTheService(t *testing.T) {
	for name, value := range map[string]string{
		"GO_RAG_FAKE_MODE": "true", "DATABASE_URL": "host=localhost dbname=rag", "OCR_PROVIDER": "tika", "OCR_BASE_URL": "http://tika:9998",
		"MAX_UPLOAD_BYTES": "", "OCR_MAX_PAGES": "", "OCR_TIMEOUT": "", "INGEST_JOB_TIMEOUT": "", "OCR_QUEUE_MAX_BYTES": "", "OCR_CONCURRENCY": "", "INGEST_WORKERS": "",
	} {
		t.Setenv(name, value)
	}
	defaults, err := config.Load()
	require.NoError(t, err)

	var file struct {
		Parsers []map[string]struct {
			MaxPages int `json:"maxPages"`
			Pages    struct {
				OCR struct {
					MaxPages int `json:"maxPages"`
				} `json:"ocr"`
			} `json:"pages"`
		} `json:"parsers"`
		Context struct {
			Time struct {
				Total    int64 `json:"totalTaskTimeoutMillis"`
				Progress int64 `json:"progressTimeoutMillis"`
			} `json:"timeout-limits"`
			Temp struct {
				Bytes int64 `json:"maxTempBytes"`
			} `json:"temp-limits"`
		} `json:"parse-context"`
		Pipes  map[string]any `json:"pipes"`
		Server map[string]any `json:"server"`
	}
	data, err := os.ReadFile(filepath.Join("..", "..", "docker-compose.tika.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &file))
	require.Equal(t, map[string]any{
		"endpoints": []any{"tika", "version"}, "allowPipes": false, "allowPerRequestConfig": false,
		"maxRequestSizeBytes": float64(defaults.MaxUploadBytes),
	}, file.Server)
	require.Equal(t, map[string]any{"numClients": float64(1), "forkedJvmArgs": []any{"-Xmx1g"}}, file.Pipes, "one process, with half of the memory of the container")
	require.Len(t, file.Parsers, 2)
	require.Equal(t, defaults.OCRMaxPages, file.Parsers[1]["pdf-parser"].MaxPages)
	require.Equal(t, defaults.OCRMaxPages, file.Parsers[1]["pdf-parser"].Pages.OCR.MaxPages)
	require.Less(t, file.Context.Time.Total, defaults.OCRTimeout.Milliseconds(), "the server ends before the service stops waiting")
	require.Positive(t, file.Context.Time.Progress)
	require.LessOrEqual(t, file.Context.Time.Progress, file.Context.Time.Total)
	require.EqualValues(t, 256<<20, file.Context.Temp.Bytes, "half of the temporary folder")
}
