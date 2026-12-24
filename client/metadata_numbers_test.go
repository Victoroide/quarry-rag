package client_test

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/api/handler"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	numberDocumentID = "00000000-0000-4000-8000-000000000001"

	// storedMetadata holds the numbers that a 64-bit floating point value
	// cannot keep: an integer beyond 2^53, a long fraction, a trailing zero, a
	// number with an exponent and numbers in nested objects and arrays.
	storedMetadata = `{"order":1234567890123456789,"above":9007199254740993,"ratio":0.12345678901234567891,"one":1.0,"price":10.50,"scale":1E5,"negative":-1234567890123456789,"zero":0,"text":"1234567890123456789","flag":true,"none":null,` +
		`"nested":{"id":9007199254740993,"deeper":{"ratio":3.14159265358979323846}},"list":[12345678901234567890.5,1.50,{"id":1234567890123456789},[9007199254740993]]}`
)

// readsOfMetadata names every call that returns the metadata of a document.
var readsOfMetadata = map[string]func(context.Context, *client.Client) ([]map[string]any, error){
	"GetDocument": func(ctx context.Context, c *client.Client) ([]map[string]any, error) {
		got, err := c.GetDocument(ctx, numberDocumentID)
		return metadataOf(got, err)
	},
	"GetDocumentWithPDFCoverage": func(ctx context.Context, c *client.Client) ([]map[string]any, error) {
		got, err := c.GetDocumentWithPDFCoverage(ctx, numberDocumentID)
		return metadataOf(got, err)
	},
	"GetDocumentWithIndexVisibility": func(ctx context.Context, c *client.Client) ([]map[string]any, error) {
		got, err := c.GetDocumentWithIndexVisibility(ctx, numberDocumentID)
		return metadataOf(got, err)
	},
	"GetDocumentWithIndexVisibilityAndPDFCoverage": func(ctx context.Context, c *client.Client) ([]map[string]any, error) {
		got, err := c.GetDocumentWithIndexVisibilityAndPDFCoverage(ctx, numberDocumentID)
		return metadataOf(got, err)
	},
	"GetDocumentWithOptions": func(ctx context.Context, c *client.Client) ([]map[string]any, error) {
		got, err := c.GetDocumentWithOptions(ctx, numberDocumentID, client.DocumentOptions{IncludeMetadata: true})
		return metadataOf(&got.DocumentSummary, err)
	},
	"GetDocumentWithIncarnation": func(ctx context.Context, c *client.Client) ([]map[string]any, error) {
		got, err := c.GetDocumentWithIncarnation(ctx, numberDocumentID)
		return metadataOf(&got.DocumentSummary, err)
	},
	"UpdateDocument": func(ctx context.Context, c *client.Client) ([]map[string]any, error) {
		got, err := c.UpdateDocument(ctx, numberDocumentID, client.DocumentChangeRequest{SetMetadata: map[string]any{"a": 1}})
		if err != nil {
			return nil, err
		}
		return []map[string]any{got.Metadata}, nil
	},
	"GetDocumentWithIncarnationAndPDFCoverage": func(ctx context.Context, c *client.Client) ([]map[string]any, error) {
		got, err := c.GetDocumentWithIncarnationAndPDFCoverage(ctx, numberDocumentID)
		return metadataOf(&got.DocumentSummary, err)
	},
	"GetEvaluationFixture": func(ctx context.Context, c *client.Client) ([]map[string]any, error) {
		got, err := c.GetEvaluationFixture(ctx, numberDocumentID)
		return metadataOf(&got.DocumentSummary, err)
	},
	"FindDocuments": func(ctx context.Context, c *client.Client) ([]map[string]any, error) {
		found, err := c.FindDocuments(ctx, client.DocumentSearch{Conditions: []client.MetadataCondition{{Key: "id", Op: "gte", Value: 1}}, IncludeMetadata: true})
		if err != nil {
			return nil, err
		}
		var all []map[string]any
		for i := range found.Documents {
			all = append(all, found.Documents[i].Metadata)
		}
		return all, nil
	},
	"ListDocuments": func(ctx context.Context, c *client.Client) ([]map[string]any, error) {
		page, err := c.ListDocuments(ctx, client.ListOptions{IncludeMetadata: true})
		if err != nil {
			return nil, err
		}
		var all []map[string]any
		for _, document := range page.Documents {
			all = append(all, document.Metadata)
		}
		return all, nil
	},
	"ListDocumentsWithIncarnation": func(ctx context.Context, c *client.Client) ([]map[string]any, error) {
		page, err := c.ListDocumentsWithIncarnation(ctx, client.ListOptions{IncludeMetadata: true})
		if err != nil {
			return nil, err
		}
		var all []map[string]any
		for _, document := range page.Documents {
			all = append(all, document.Metadata)
		}
		return all, nil
	},
}

func metadataOf(summary *client.DocumentSummary, err error) ([]map[string]any, error) {
	if err != nil {
		return nil, err
	}
	return []map[string]any{summary.Metadata}, nil
}

func metadataServer(t *testing.T, metadata string, opts ...client.Option) *client.Client {
	t.Helper()
	document := `{"document_id":"` + numberDocumentID + `","doc_type":"guide","collection":"","status":"completed","chunk_count":3,"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z","metadata":` + metadata + `}`
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body := document
		if r.URL.Path == "/documents" || r.URL.Path == "/documents/search" {
			body = `{"documents":[` + document + `,` + document + `],"count":2,"next_after":null}`
		}
		_, err := w.Write([]byte(body))
		assert.NoError(t, err)
	}))
	t.Cleanup(s.Close)
	c, err := client.New(s.URL, opts...)
	require.NoError(t, err)
	return c
}

// Without the option every value keeps the type and the value that
// encoding/json gives it by default.
func TestMetadataNumbersDecodeAsFloat64WithoutTheOption(t *testing.T) {
	var want map[string]any
	require.NoError(t, json.Unmarshal([]byte(storedMetadata), &want))
	require.Equal(t, float64(1234567890123456800), want["order"], "the reference decoder is the default one")
	c := metadataServer(t, storedMetadata)
	for name, read := range readsOfMetadata {
		t.Run(name, func(t *testing.T) {
			got, err := read(t.Context(), c)
			require.NoError(t, err)
			require.NotEmpty(t, got)
			for _, metadata := range got {
				assert.Equal(t, want, metadata)
			}
		})
	}
}

// A table of values: the default type and value of each number, and the digits
// that the option returns.
func TestMetadataNumberValues(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stored  string
		float   float64
		decimal string
	}{
		{"integer above 2^53", `1234567890123456789`, 1234567890123456768, `1234567890123456789`},
		{"first integer a float cannot hold", `9007199254740993`, 9007199254740992, `9007199254740993`},
		{"2^53 itself", `9007199254740992`, 9007199254740992, `9007199254740992`},
		{"negative integer above 2^53", `-1234567890123456789`, -1234567890123456768, `-1234567890123456789`},
		{"long fraction", `0.12345678901234567891`, 0.12345678901234568, `0.12345678901234567891`},
		{"one with a fraction part", `1.0`, 1, `1.0`},
		{"trailing zero", `10.50`, 10.5, `10.50`},
		{"exponent", `1E5`, 100000, `1E5`},
		{"small integer", `42`, 42, `42`},
		{"zero", `0`, 0, `0`},
		{"fraction beyond 17 digits with an exponent", `1.23456789012345678901e-7`, 1.2345678901234568e-07, `1.23456789012345678901e-7`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"value":` + tc.stored + `,"nested":{"deep":[` + tc.stored + `]}}`
			for name, read := range readsOfMetadata {
				t.Run(name+"/default", func(t *testing.T) {
					got, err := read(t.Context(), metadataServer(t, body))
					require.NoError(t, err)
					for _, metadata := range got {
						assert.Equal(t, tc.float, metadata["value"])
						assert.Equal(t, []any{tc.float}, metadata["nested"].(map[string]any)["deep"])
					}
				})
				t.Run(name+"/exact", func(t *testing.T) {
					got, err := read(t.Context(), metadataServer(t, body, client.WithExactMetadataNumbers()))
					require.NoError(t, err)
					for _, metadata := range got {
						assert.Equal(t, json.Number(tc.decimal), metadata["value"])
						assert.Equal(t, []any{json.Number(tc.decimal)}, metadata["nested"].(map[string]any)["deep"])
					}
				})
			}
		})
	}
}

func TestMetadataNumbersKeepEveryDigitWithTheOption(t *testing.T) {
	c := metadataServer(t, storedMetadata, client.WithExactMetadataNumbers())
	for name, read := range readsOfMetadata {
		t.Run(name, func(t *testing.T) {
			got, err := read(t.Context(), c)
			require.NoError(t, err)
			require.NotEmpty(t, got)
			for _, metadata := range got {
				assert.Equal(t, json.Number("1234567890123456789"), metadata["order"])
				assert.Equal(t, json.Number("9007199254740993"), metadata["above"])
				assert.Equal(t, json.Number("0.12345678901234567891"), metadata["ratio"])
				assert.Equal(t, json.Number("1.0"), metadata["one"])
				assert.Equal(t, json.Number("10.50"), metadata["price"])
				assert.Equal(t, json.Number("1E5"), metadata["scale"])
				assert.Equal(t, json.Number("-1234567890123456789"), metadata["negative"])
				assert.Equal(t, json.Number("0"), metadata["zero"])

				// Values that are not numbers keep the type they have by default.
				assert.Equal(t, "1234567890123456789", metadata["text"])
				assert.Equal(t, true, metadata["flag"])
				assert.Contains(t, metadata, "none")
				assert.Nil(t, metadata["none"])

				nested, ok := metadata["nested"].(map[string]any)
				require.True(t, ok)
				assert.Equal(t, json.Number("9007199254740993"), nested["id"])
				assert.Equal(t, json.Number("3.14159265358979323846"), nested["deeper"].(map[string]any)["ratio"])

				list, ok := metadata["list"].([]any)
				require.True(t, ok)
				require.Len(t, list, 4)
				assert.Equal(t, json.Number("12345678901234567890.5"), list[0])
				assert.Equal(t, json.Number("1.50"), list[1])
				assert.Equal(t, json.Number("1234567890123456789"), list[2].(map[string]any)["id"])
				assert.Equal(t, []any{json.Number("9007199254740993")}, list[3])

				// The program can write the metadata back as it read it. Both sides
				// hold json.Number, so only the order of the keys is normalized.
				encoded, err := json.Marshal(metadata)
				require.NoError(t, err)
				decoder := json.NewDecoder(strings.NewReader(storedMetadata))
				decoder.UseNumber()
				var stored map[string]any
				require.NoError(t, decoder.Decode(&stored))
				want, err := json.Marshal(stored)
				require.NoError(t, err)
				assert.Equal(t, string(want), string(encoded))
			}
		})
	}
}

// The states of the field do not depend on the option.
func TestMetadataStatesDoNotDependOnTheOption(t *testing.T) {
	for name, opts := range map[string][]client.Option{"default": nil, "exact": {client.WithExactMetadataNumbers()}} {
		t.Run(name, func(t *testing.T) {
			empty, err := readsOfMetadata["GetDocumentWithOptions"](t.Context(), metadataServer(t, `{}`, opts...))
			require.NoError(t, err)
			require.NotNil(t, empty[0])
			assert.Empty(t, empty[0])

			missing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, writeErr := w.Write([]byte(`{"document_id":"` + numberDocumentID + `","status":"completed","chunk_count":3}`))
				assert.NoError(t, writeErr)
			}))
			defer missing.Close()
			c, err := client.New(missing.URL, opts...)
			require.NoError(t, err)
			got, err := c.GetDocument(t.Context(), numberDocumentID)
			require.NoError(t, err)
			assert.Nil(t, got.Metadata)
			assert.Equal(t, 3, got.ChunkCount)
		})
	}
}

// The option covers the metadata of a document and nothing else: the other
// answers decode to the same values with and without it.
func TestExactMetadataNumbersLeaveOtherAnswersAlone(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body string
		switch r.Method + " " + r.URL.Path {
		case "POST /query":
			body = `{"answer":"ok","finish_reason":"stop","mode":"auto","chunks_used":1,"context_chunks":1,"scored_chunks":[{"doc_id":"` + numberDocumentID + `","doc_type":"guide","chunk_index":0,"score":0.12345678901234567891,"text":"x"}]}`
		case "DELETE /documents/" + numberDocumentID:
			body = `{"deleted":true,"doc_id":"` + numberDocumentID + `"}`
		case "POST /ingest":
			body = `{"document_id":"` + numberDocumentID + `","status":"processing"}`
		default:
			body = `{"url":"x","expires_in":3600}`
		}
		_, err := w.Write([]byte(body))
		assert.NoError(t, err)
	}))
	defer s.Close()
	plain, err := client.New(s.URL)
	require.NoError(t, err)
	exact, err := client.New(s.URL, client.WithExactMetadataNumbers())
	require.NoError(t, err)

	for name, call := range map[string]func(*client.Client) (any, error){
		"Query":          func(c *client.Client) (any, error) { return c.Query(t.Context(), client.QueryRequest{Query: "q"}) },
		"DeleteDocument": func(c *client.Client) (any, error) { return c.DeleteDocument(t.Context(), numberDocumentID) },
		"Ingest": func(c *client.Client) (any, error) {
			return c.Ingest(t.Context(), client.IngestRequest{Content: "x", Metadata: map[string]any{"n": json.Number("1234567890123456789")}})
		},
		"DocumentFileURL": func(c *client.Client) (any, error) { return c.DocumentFileURL(t.Context(), numberDocumentID) },
	} {
		t.Run(name, func(t *testing.T) {
			want, err := call(plain)
			require.NoError(t, err)
			got, err := call(exact)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

// The option decodes every open-typed value of the answers that it covers as a
// json.Number. The metadata of a document must be the only such value in any
// answer, and readsOfMetadata must name every method that returns it. A new
// method or answer field of that kind needs a decision about the option before
// it passes here.
func TestOnlyDocumentMetadataIsOpenTypedInAnswers(t *testing.T) {
	var open []string
	var walk func(path string, typ reflect.Type, seen map[reflect.Type]bool)
	walk = func(path string, typ reflect.Type, seen map[reflect.Type]bool) {
		switch typ.Kind() {
		case reflect.Interface:
			open = append(open, path)
		case reflect.Pointer, reflect.Slice, reflect.Array:
			walk(path, typ.Elem(), seen)
		case reflect.Map:
			walk(path+"[key]", typ.Key(), seen)
			walk(path+"[value]", typ.Elem(), seen)
		case reflect.Struct:
			if seen[typ] {
				return
			}
			seen[typ] = true
			for field := range typ.Fields() {
				if field.IsExported() || field.Anonymous {
					walk(path+"."+field.Name, field.Type, seen)
				}
			}
		}
	}
	var methods []string
	for method := range reflect.TypeFor[*client.Client]().Methods() {
		open = nil
		for answer := range method.Type.Outs() {
			if answer != reflect.TypeFor[error]() {
				walk(method.Name, answer, map[reflect.Type]bool{})
			}
		}
		for _, path := range open {
			assert.True(t, strings.HasSuffix(path, ".Metadata[value]"), path)
		}
		if len(open) > 0 {
			methods = append(methods, method.Name)
		}
	}
	assert.ElementsMatch(t, slices.Collect(maps.Keys(readsOfMetadata)), methods)

	// These reach the caller through the stream callback or as an error.
	open = nil
	for _, typ := range []reflect.Type{
		reflect.TypeFor[client.Event](), reflect.TypeFor[client.QueryStreamContext](), reflect.TypeFor[client.QueryStreamDone](),
		reflect.TypeFor[client.StreamError](), reflect.TypeFor[client.APIError](),
	} {
		walk(typ.Name(), typ, map[reflect.Type]bool{})
	}
	assert.Empty(t, open)
}

// A client of the real handler reads the digits that the service stores.
func TestExactMetadataNumbersReadTheDigitsTheHandlerSends(t *testing.T) {
	docs := []domain.DocumentSummary{{ID: numberDocumentID, DocType: "guide", Status: "completed", Metadata: json.RawMessage(storedMetadata)}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /documents", handler.ListDocumentsHandler(summaryStore{docs: docs}))
	mux.HandleFunc("GET /documents/{doc_id}", handler.DocumentStatusHandler(summaryStore{docs: docs}))
	server := httptest.NewServer(mux)
	defer server.Close()

	exact, err := client.New(server.URL, client.WithExactMetadataNumbers())
	require.NoError(t, err)
	plain, err := client.New(server.URL)
	require.NoError(t, err)

	got, err := exact.GetDocumentWithOptions(t.Context(), numberDocumentID, client.DocumentOptions{IncludeMetadata: true})
	require.NoError(t, err)
	assert.Equal(t, json.Number("1234567890123456789"), got.Metadata["order"])
	page, err := exact.ListDocuments(t.Context(), client.ListOptions{IncludeMetadata: true})
	require.NoError(t, err)
	require.Len(t, page.Documents, 1)
	assert.Equal(t, json.Number("0.12345678901234567891"), page.Documents[0].Metadata["ratio"])

	lossy, err := plain.GetDocumentWithOptions(t.Context(), numberDocumentID, client.DocumentOptions{IncludeMetadata: true})
	require.NoError(t, err)
	assert.Equal(t, float64(1234567890123456768), lossy.Metadata["order"])
}

func TestExactMetadataNumbersCombineWithTheOtherOptions(t *testing.T) {
	token := ""
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token = r.Header.Get("X-Service-Token")
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{"document_id":"` + numberDocumentID + `","status":"completed","metadata":{"n":1234567890123456789}}`))
		assert.NoError(t, err)
	}))
	defer s.Close()
	for name, opts := range map[string][]client.Option{
		"before": {client.WithExactMetadataNumbers(), client.WithServiceToken("synthetic-token")},
		"after":  {client.WithServiceToken("synthetic-token"), client.WithExactMetadataNumbers()},
		"twice":  {client.WithExactMetadataNumbers(), client.WithServiceToken("synthetic-token"), client.WithExactMetadataNumbers()},
	} {
		t.Run(name, func(t *testing.T) {
			token = ""
			c, err := client.New(s.URL, opts...)
			require.NoError(t, err)
			got, err := c.GetDocumentWithOptions(t.Context(), numberDocumentID, client.DocumentOptions{IncludeMetadata: true})
			require.NoError(t, err)
			assert.Equal(t, json.Number("1234567890123456789"), got.Metadata["n"])
			assert.Equal(t, "synthetic-token", token)
		})
	}
}
