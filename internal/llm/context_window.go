package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
)

const (
	// windowMemory is the time for which a context window, or that the server names none,
	// is not asked for again.
	windowMemory = time.Hour
	// windowTimeout keeps a server that is busy with loading a model from delaying a query.
	windowTimeout = time.Second
)

// WindowNotLoaded stands for the window of a model that Ollama has not loaded yet. Ollama
// chooses the window when it loads the model, and often takes a small one.
const WindowNotLoaded = -1

// ContextWindower tells the context window of a model in tokens, 0 if it is not known, or
// WindowNotLoaded.
type ContextWindower interface {
	ContextWindow(ctx context.Context, model string, answered bool) int
}

// contextWindows remembers the windows that a server named. The zero value is ready to use.
type contextWindows struct {
	mu     sync.Mutex
	models map[string]contextWindow
}

type contextWindow struct {
	tokens  int
	certain bool // false until an answer of the model has confirmed what the server said
	until   time.Time
}

// ContextWindow asks the server for the window with which it runs model, at most once an
// hour before an answer and once after it. With answered, the model has just answered. Only
// then does Ollama surely have it loaded, with the window that the answer had.
//
// vLLM and the llama.cpp server name the window in their list of models, and Ollama in its
// list of loaded models. The largest window that a model was trained for does not count,
// because it says nothing about the server.
func (c *OpenAIClient) ContextWindow(ctx context.Context, model string, answered bool) int {
	if c.http.base == embeddinginput.OpenAIEndpoint {
		return 0
	}
	c.windows.mu.Lock()
	defer c.windows.mu.Unlock()
	known := c.windows.models[model]
	if time.Now().Before(known.until) && (known.certain || !answered) {
		return known.tokens
	}
	askCtx, cancel := context.WithTimeout(ctx, windowTimeout)
	defer cancel()
	tokens, ollama := c.listedWindow(askCtx, model)
	certain := answered || tokens > 0
	if ollama {
		tokens = c.loadedWindow(askCtx, model)
	}
	if ctx.Err() != nil {
		return known.tokens // The caller left, which says nothing about the server.
	}
	if tokens <= 0 && known.tokens > 0 {
		tokens = known.tokens // Ollama unloads a model that is not used.
	}
	if c.windows.models == nil {
		c.windows.models = make(map[string]contextWindow)
	}
	c.windows.models[model] = contextWindow{tokens: tokens, certain: certain, until: time.Now().Add(windowMemory)}
	return tokens
}

// listedWindow reads the window from the list of models of vLLM or the llama.cpp server.
// ollama says that the list has the model with a tag and no window, as the one of Ollama.
// No other server is asked outside its base address, where it would get the key as well.
func (c *OpenAIClient) listedWindow(ctx context.Context, model string) (tokens int, ollama bool) {
	var list struct {
		Data []struct {
			ID          string `json:"id"`
			MaxModelLen int    `json:"max_model_len"`
			Meta        struct {
				Context int `json:"n_ctx"`
			} `json:"meta"`
		} `json:"data"`
	}
	if !c.http.read(ctx, c.http.base+"/models", &list) {
		return 0, false
	}
	for _, entry := range list.Data {
		// The llama.cpp server answers under any name with its only model.
		if entry.ID == model || len(list.Data) == 1 && entry.Meta.Context > 0 {
			tokens = max(entry.MaxModelLen, entry.Meta.Context, 0)
		}
		if tokens > 0 {
			return tokens, false
		}
		ollama = ollama || strings.Contains(entry.ID, ":") && strings.EqualFold(ollamaName(entry.ID), ollamaName(model))
	}
	return 0, ollama
}

// loadedWindow reads the window from the list of loaded models of Ollama. A model that is
// not in the list is not loaded, unless it runs in the cloud of Ollama.
func (c *OpenAIClient) loadedWindow(ctx context.Context, model string) int {
	root, ok := strings.CutSuffix(c.http.base, "/v1")
	if !ok || strings.HasSuffix(ollamaName(model), "cloud") {
		return 0
	}
	var list struct {
		Models []struct {
			Name    string `json:"name"`
			Context int    `json:"context_length"`
		} `json:"models"`
	}
	if !c.http.read(ctx, root+"/api/ps", &list) || list.Models == nil {
		if ctx.Err() != nil {
			return WindowNotLoaded // Ollama holds this answer back while it loads a model.
		}
		return 0
	}
	for _, entry := range list.Models {
		if strings.EqualFold(ollamaName(entry.Name), ollamaName(model)) {
			return max(entry.Context, 0)
		}
	}
	return WindowNotLoaded
}

// ollamaName is the name of a model with the parts that Ollama lets a caller leave out.
func ollamaName(name string) string {
	name = strings.TrimPrefix(strings.TrimPrefix(name, "registry.ollama.ai/"), "library/")
	if !strings.Contains(name[strings.LastIndex(name, "/")+1:], ":") {
		name += ":latest"
	}
	return name
}

// read decodes a JSON document of the server and reports whether it could.
func (c *OpenAIHTTPClient) read(ctx context.Context, address string, result any) bool {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, http.NoBody)
	if err != nil {
		return false
	}
	if c.key != "" {
		request.Header.Set("Authorization", "Bearer "+c.key)
	}
	response, err := c.client.Do(request)
	if err != nil {
		return false
	}
	defer func() { _ = response.Body.Close() }()
	return response.StatusCode == http.StatusOK &&
		json.NewDecoder(io.LimitReader(response.Body, maxOpenAIResponseBytes)).Decode(result) == nil
}
