package llm

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/stretchr/testify/require"
)

// The bodies have the fields that the servers send according to their own source.
const (
	vllmModels   = `{"object":"list","data":[{"id":"lora","object":"model","parent":"chat"},{"id":"chat","object":"model","owned_by":"vllm","max_model_len":4096}]}`
	llamaModels  = `{"models":[{"name":"m.gguf"}],"object":"list","data":[{"id":"m.gguf","owned_by":"llamacpp","meta":{"vocab_type":2,"n_ctx":4096,"n_ctx_train":262144}}]}`
	ollamaModels = `{"object":"list","data":[{"id":"chat:latest","object":"model","created":1,"owned_by":"library"},{"id":"chat:4b","object":"model","owned_by":"library"},{"id":"chat:120b-cloud","object":"model","owned_by":"library"}]}`
	ollamaLoaded = `{"models":[{"name":"embed:0.6b","model":"embed:0.6b","context_length":2048},{"name":"chat:latest","model":"chat:latest","size":5,"context_length":4096}]}`
)

// windowServer answers the paths of answers, and every other path with 404.
func windowServer(t *testing.T, answers map[string]string) (client *OpenAIClient, asked *[]string) {
	t.Helper()
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		body, ok := answers[r.URL.Path]
		if !ok || r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer key" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprint(w, body)
	}))
	t.Cleanup(server.Close)
	client, err := NewOpenAIClient(&config.Config{OpenAIBaseURL: server.URL + "/v1/", OpenAIAPIKey: "key", OpenAIChatModel: "chat"})
	require.NoError(t, err)
	return client, &paths
}

func TestContextWindow(t *testing.T) {
	for _, tc := range []struct {
		name, model, models, loaded string
		want                        int
	}{
		{"vLLM", "chat", vllmModels, "", 4096},
		{"vLLM, another model", "other", vllmModels, "", 0},
		{"vLLM, adapter without a window", "lora", vllmModels, "", 0},
		{"llama.cpp answers under any name", "chat", llamaModels, "", 4096},
		{"llama.cpp before it named the window", "chat", `{"data":[{"id":"m.gguf","meta":{"n_ctx_train":262144}}]}`, "", 0},
		{"Ollama", "chat", ollamaModels, ollamaLoaded, 4096},
		{"Ollama, whole name", "registry.ollama.ai/library/Chat:latest", ollamaModels, ollamaLoaded, 4096},
		{"Ollama, another tag", "chat:4b", ollamaModels, ollamaLoaded, WindowNotLoaded},
		{"Ollama, model not loaded", "chat", ollamaModels, `{"models":[]}`, WindowNotLoaded},
		{"Ollama, model in its cloud", "chat:120b-cloud", ollamaModels, ollamaLoaded, 0},
		{"Ollama, model that it does not have", "other", ollamaModels, ollamaLoaded, 0},
		{"list of another server", "chat", ollamaModels, `{"loaded":[]}`, 0},
		{"Ollama before 0.10", "chat", ollamaModels, `{"models":[{"name":"chat:latest"}]}`, 0},
		{"gateway", "chat", `{"data":[{"id":"chat","object":"model","context_length":4096}]}`, "", 0},
		{"no list", "chat", "", "", 0},
		{"no JSON", "chat", "<html>", "<html>", 0},
		{"other types", "chat", `{"data":[{"id":"chat","max_model_len":"4096","meta":[]}]}`, "", 0},
		{"negative", "chat", `{"data":[{"id":"chat","max_model_len":-1}]}`, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answers := map[string]string{}
			for path, body := range map[string]string{"/v1/models": tc.models, "/api/ps": tc.loaded} {
				if body != "" {
					answers[path] = body
				}
			}
			client, _ := windowServer(t, answers)
			require.Equal(t, tc.want, client.ContextWindow(t.Context(), tc.model, false))
			require.Equal(t, tc.want, client.ContextWindow(t.Context(), tc.model, true))
		})
	}
}

// A window that vLLM names is asked for once. Ollama is asked again after an answer,
// because only then the model is surely loaded with the window that the answer had.
func TestContextWindowIsAskedSeldom(t *testing.T) {
	client, paths := windowServer(t, map[string]string{"/v1/models": vllmModels})
	for range 3 {
		require.Equal(t, 4096, client.ContextWindow(t.Context(), "chat", false))
		require.Equal(t, 4096, client.ContextWindow(t.Context(), "chat", true))
	}
	require.Equal(t, []string{"/v1/models"}, *paths)

	answers := map[string]string{"/v1/models": ollamaModels, "/api/ps": `{"models":[]}`}
	client, paths = windowServer(t, answers)
	require.Equal(t, WindowNotLoaded, client.ContextWindow(t.Context(), "chat", false))
	require.Equal(t, WindowNotLoaded, client.ContextWindow(t.Context(), "chat", false))
	require.Len(t, *paths, 2)
	answers["/api/ps"] = ollamaLoaded
	require.Equal(t, WindowNotLoaded, client.ContextWindow(t.Context(), "chat", false))
	require.Equal(t, 4096, client.ContextWindow(t.Context(), "chat", true))
	require.Equal(t, 4096, client.ContextWindow(t.Context(), "chat", false))
	require.Equal(t, 4096, client.ContextWindow(t.Context(), "chat", true))
	require.Len(t, *paths, 4)

	client, paths = windowServer(t, nil)
	for range 3 {
		require.Zero(t, client.ContextWindow(t.Context(), "chat", false))
		require.Zero(t, client.ContextWindow(t.Context(), "chat", true))
	}
	require.Equal(t, []string{"/v1/models", "/v1/models"}, *paths, "a server that names no window is not asked for every query")

	client, paths = windowServer(t, map[string]string{"/v1/models": `{"data":[{"id":"chat"}]}`, "/api/ps": ollamaLoaded})
	require.Zero(t, client.ContextWindow(t.Context(), "chat", false))
	require.Equal(t, []string{"/v1/models"}, *paths, "only Ollama is asked outside the base address")

	client, _ = windowServer(t, map[string]string{"/v1/models": vllmModels})
	left, leave := context.WithCancel(t.Context())
	leave()
	require.Zero(t, client.ContextWindow(left, "chat", true))
	require.Equal(t, 4096, client.ContextWindow(t.Context(), "chat", false), "a caller that left spoils nothing")
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestContextWindowIsAskedAgainAfterAnHour(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, err := NewOpenAIClient(&config.Config{OpenAIBaseURL: "http://models.invalid/v1", OpenAIChatModel: "chat"})
		require.NoError(t, err)
		calls, loaded := 0, ollamaLoaded
		client.http.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			calls++
			rec := httptest.NewRecorder()
			if r.URL.Path == "/api/ps" {
				_, _ = rec.WriteString(loaded)
			} else {
				_, _ = rec.WriteString(ollamaModels)
			}
			return rec.Result(), nil
		})
		require.Equal(t, 4096, client.ContextWindow(t.Context(), "chat", true))
		time.Sleep(windowMemory - time.Nanosecond)
		require.Equal(t, 4096, client.ContextWindow(t.Context(), "chat", false))
		require.Equal(t, 2, calls)
		time.Sleep(time.Nanosecond)
		loaded = `{"models":[]}`
		require.Equal(t, 4096, client.ContextWindow(t.Context(), "chat", false), "an unloaded model keeps its window")
		loaded = `{"models":[{"name":"chat:latest","context_length":8192}]}`
		require.Equal(t, 8192, client.ContextWindow(t.Context(), "chat", true))

		// With OLLAMA_KEEP_ALIVE=0 the model is gone after each answer.
		loaded = `{"models":[]}`
		for range 2 {
			require.Equal(t, WindowNotLoaded, client.ContextWindow(t.Context(), "chat:4b", false))
			require.Equal(t, WindowNotLoaded, client.ContextWindow(t.Context(), "chat:4b", true))
			time.Sleep(windowMemory)
		}

		// Ollama holds its answer back while it loads a model.
		for slow, want := range map[string]int{"/api/ps": WindowNotLoaded, "/v1/models": 0} {
			client.windows = contextWindows{}
			client.http.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == slow {
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				rec := httptest.NewRecorder()
				_, _ = rec.WriteString(ollamaModels)
				return rec.Result(), nil
			})
			start := time.Now()
			for range 2 {
				require.Equal(t, want, client.ContextWindow(t.Context(), "chat", false), slow)
				require.Equal(t, windowTimeout, time.Since(start), "the next query does not wait")
			}
		}
	})
}

func TestContextWindowIsNotAskedOfOpenAI(t *testing.T) {
	client, err := NewOpenAIClient(&config.Config{OpenAIBaseURL: embeddinginput.OpenAIEndpoint, OpenAIChatModel: "chat"})
	require.NoError(t, err)
	client.http.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
		t.Error("a request left the service")
		return nil, context.Canceled
	})
	require.Zero(t, client.ContextWindow(t.Context(), "chat", true))
}
