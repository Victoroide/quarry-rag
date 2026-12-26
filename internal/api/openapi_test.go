package api

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api/handler"
	"github.com/Victoroide/quarry-rag/internal/api/middleware"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
	"go.yaml.in/yaml/v4/plugin/mergekey"
)

func readOpenAPI(t *testing.T) map[string]any {
	t.Helper()
	data, err := os.ReadFile("../../docs/openapi.yaml")
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, yaml.Load(data, &doc, yaml.WithPlugin(mergekey.New(mergekey.WithDisable(true)))))
	require.Equal(t, "3.1.0", doc["openapi"])
	return doc
}

func TestEvidenceExcerptReferenceDistinguishesPreviewLimit(t *testing.T) {
	data, err := os.ReadFile("../../docs/api.md")
	require.NoError(t, err)
	_, fields, found := strings.Cut(string(data), "| `rerank_score` |")
	require.True(t, found)
	fields, _, _ = strings.Cut(fields, "\n\n")
	for _, tt := range []struct {
		field string
		terms []string
	}{
		{"text", []string{"generated", "600 runes", "evidence", "sanitized", "context budget", "synthesis_context_tokens"}},
		{"excerpt", []string{"one-based", "selection"}},
		{"truncated", []string{"context budget"}},
	} {
		line := ""
		for candidate := range strings.SplitSeq(fields, "\n") {
			if strings.HasPrefix(candidate, "| `"+tt.field+"` |") {
				line = strings.ToLower(candidate)
				break
			}
		}
		for _, term := range tt.terms {
			assert.Contains(t, line, term, tt.field)
		}
	}
	assert.True(t, strings.Contains(string(data), "[scored chunk fields](#scored-chunks)"), "evidence section must link to scored chunk fields")
	doc := readOpenAPI(t)
	paths := openAPIObject(t, doc["paths"])
	query := openAPIObject(t, openAPIObject(t, paths["/query"])["post"])
	summary := strings.ToLower(query["summary"].(string))
	require.Contains(t, summary, "evidence")
	require.Contains(t, summary, " or ")
	require.Contains(t, summary, "answer")
}

func openAPIObject(t *testing.T, value any) map[string]any {
	t.Helper()
	object, ok := value.(map[string]any)
	require.True(t, ok, "expected object, got %T", value)
	return object
}

func openAPISchemas(t *testing.T, doc map[string]any) map[string]any {
	t.Helper()
	return openAPIObject(t, openAPIObject(t, doc["components"])["schemas"])
}

func parseAPISource(t *testing.T, path string) *ast.File {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	require.NoError(t, err)
	return file
}

func literalString(t *testing.T, expr ast.Expr) string {
	t.Helper()
	literal, ok := expr.(*ast.BasicLit)
	require.True(t, ok, "expected string literal, got %T", expr)
	value, err := strconv.Unquote(literal.Value)
	require.NoError(t, err)
	return value
}

func TestOpenAPIRoutes(t *testing.T) {
	doc := readOpenAPI(t)
	paths := openAPIObject(t, doc["paths"])
	codeRoutes := map[string]bool{}
	codePaths := map[string]bool{}
	ast.Inspect(parseAPISource(t, "router.go"), func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		selector, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || (selector.Sel.Name != "Handle" && selector.Sel.Name != "HandleFunc") {
			return true
		}
		require.Len(t, call.Args, 2)
		pattern := literalString(t, call.Args[0])
		method, path, found := strings.Cut(pattern, " ")
		require.True(t, found, "route must declare a method: %s", pattern)
		require.NotContains(t, codeRoutes, pattern, "duplicate router registration")
		kind := ""
		ast.Inspect(call.Args[1], func(node ast.Node) bool {
			switch n := node.(type) {
			case *ast.SelectorExpr:
				if n.Sel.Name == "RequireServiceTokens" {
					kind = "service"
				}
			case *ast.Ident:
				if n.Name == "protectData" && kind == "" {
					kind = "data"
				}
			}
			return true
		})
		codeRoutes[pattern] = kind != ""
		codePaths[path] = true
		require.Contains(t, paths, path, "%s missing from OpenAPI", pattern)
		pathItem := openAPIObject(t, paths[path])
		require.Contains(t, pathItem, strings.ToLower(method), "%s missing from OpenAPI", pattern)
		operation := openAPIObject(t, pathItem[strings.ToLower(method)])
		security := []any{}
		switch kind {
		case "service":
			security = []any{map[string]any{"ServiceToken": []any{}}}
		case "data":
			security = []any{
				map[string]any{"ServiceToken": []any{}},
				map[string]any{"ServiceToken": []any{}, "SubjectToken": []any{}},
			}
		}
		require.Equal(t, security, operation["security"], "%s authentication", pattern)
		return true
	})
	specRoutes := map[string]bool{}
	for path, value := range paths {
		for key := range openAPIObject(t, value) {
			if slices.Contains([]string{"get", "put", "post", "delete", "options", "head", "patch", "trace"}, key) {
				pattern := strings.ToUpper(key) + " " + path
				specRoutes[pattern] = true
			}
		}
	}
	require.NotEmpty(t, codeRoutes)
	require.Equal(t, slices.Sorted(maps.Keys(codePaths)), slices.Sorted(maps.Keys(paths)), "router and OpenAPI paths differ")
	require.Equal(t, slices.Sorted(maps.Keys(codeRoutes)), slices.Sorted(maps.Keys(specRoutes)), "router and OpenAPI routes differ")
	security := openAPIObject(t, openAPIObject(t, doc["components"])["securitySchemes"])
	require.Equal(t, map[string]any{"type": "apiKey", "in": "header", "name": "X-Service-Token"}, security["ServiceToken"])
	require.Equal(t, map[string]any{"type": "http", "scheme": "bearer", "bearerFormat": "JWT"}, security["SubjectToken"])
}

func TestOpenAPIMiddlewareErrorEnvelope(t *testing.T) {
	properties := openAPIObject(t, openAPIObject(t, openAPISchemas(t, readOpenAPI(t))["APIError"])["properties"])
	recorder := httptest.NewRecorder()
	middleware.RequireServiceTokens([]string{"token"}, nil)(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/documents", http.NoBody))
	var body map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
	require.ElementsMatch(t, slices.Collect(maps.Keys(properties)), slices.Collect(maps.Keys(body)), "middleware error envelope differs")
}

func TestOpenAPIJSONFields(t *testing.T) {
	schemas := openAPISchemas(t, readOpenAPI(t))
	types := map[string]reflect.Type{
		"HealthStatus":           reflect.TypeFor[handler.HealthStatus](),
		"IngestRequest":          reflect.TypeFor[handler.IngestRequest](),
		"IngestResponse":         reflect.TypeFor[handler.IngestResponse](),
		"QueryRequest":           reflect.TypeFor[handler.QueryRequest](),
		"MetadataCondition":      reflect.TypeFor[domain.MetadataCondition](),
		"QueryResponse":          reflect.TypeFor[handler.QueryResponse](),
		"ScoredChunkResponse":    reflect.TypeFor[handler.ScoredChunkResponse](),
		"TableRows":              reflect.TypeFor[domain.TableRows](),
		"Attachment":             reflect.TypeFor[domain.Attachment](),
		"HiddenParts":            reflect.TypeFor[domain.HiddenParts](),
		"QueryStreamContext":     reflect.TypeFor[handler.QueryStreamContext](),
		"QueryStreamDelta":       reflect.TypeFor[handler.QueryStreamDelta](),
		"QueryStreamDone":        reflect.TypeFor[handler.QueryStreamDone](),
		"CitationResponse":       reflect.TypeFor[handler.CitationResponse](),
		"CitationSupport":        reflect.TypeFor[handler.CitationSupport](),
		"CitationCoverage":       reflect.TypeFor[handler.CitationCoverage](),
		"TokenUsage":             reflect.TypeFor[domain.TokenUsage](),
		"DocumentSummary":        reflect.TypeFor[domain.DocumentMetadataSummary](),
		"DocumentExtraction":     reflect.TypeFor[domain.DocumentExtraction](),
		"DocumentIngestion":      reflect.TypeFor[domain.DocumentIngestion](),
		"DocumentSearchRequest":  reflect.TypeFor[handler.DocumentSearchRequest](),
		"MissingMetadata":        reflect.TypeFor[domain.MissingMetadata](),
		"DocumentChangeRequest":  reflect.TypeFor[handler.DocumentChangeRequest](),
		"DocumentChangeResponse": reflect.TypeFor[handler.DocumentChangeResponse](),
		"DeleteResponse":         reflect.TypeFor[handler.DeleteResponse](),
		"DeletionModeResponse":   reflect.TypeFor[handler.DeletionModeResponse](),
		"FileResponse":           reflect.TypeFor[handler.FileResponse](),
		"APIError":               reflect.TypeFor[handler.APIError](),
	}
	for name, typ := range types {
		t.Run(name, func(t *testing.T) {
			schema := openAPIObject(t, schemas[name])
			properties := openAPIObject(t, schema["properties"])
			fields := map[string]reflect.Type{}
			nullable := map[string]bool{}
			required := []string{}
			for _, field := range reflect.VisibleFields(typ) {
				if field.Anonymous && field.Tag.Get("json") == "" {
					continue
				}
				if field.IsExported() {
					fieldName := strings.Split(field.Tag.Get("json"), ",")[0]
					if fieldName == "" {
						fieldName = field.Name
					}
					if fieldName != "-" {
						fields[fieldName] = field.Type
						nullable[fieldName] = field.Type.Kind() == reflect.Pointer && !strings.Contains(field.Tag.Get("json"), ",omit")
						if !strings.Contains(field.Tag.Get("json"), ",omit") {
							required = append(required, fieldName)
						}
					}
				}
			}
			require.Equal(t, slices.Sorted(maps.Keys(fields)), slices.Sorted(maps.Keys(properties)), "%s JSON fields differ", name)
			switch name {
			case "IngestRequest":
				required = []string{"content"}
			case "QueryRequest":
				required = []string{"query"}
			case "DocumentSummary":
				// The metadata is present only on request.
				required = slices.DeleteFunc(required, func(field string) bool { return field == "metadata" })
			}
			require.ElementsMatch(t, required, schema["required"], "%s required fields differ", name)
			for field, typ := range fields {
				property := openAPIObject(t, properties[field])
				checkOpenAPIType(t, schemas, property, typ)
				if typ.Kind() != reflect.Map && typ.Kind() != reflect.Slice {
					types, _ := property["type"].([]any)
					require.Equal(t, nullable[field], slices.Contains(types, "null"), "%s.%s nullability", name, field)
				}
			}
		})
	}

	inline := map[string]struct{ file, function string }{
		"ProbeStatus":     {"handler/health.go", "writeProbeStatus"},
		"ExtractionError": {"handler/extract_errors.go", "writeExtractionError"},
		"IngestError":     {"handler/extract_errors.go", "writeExtractionError"},
		"DocumentList":    {"handler/document_listing.go", "listDocumentSummaries"},
		"FoundDocuments":  {"handler/document_search.go", "writeFoundDocuments"},
	}
	for name, source := range inline {
		fields := []string{}
		ast.Inspect(sourceFunction(t, source.file, source.function), func(node ast.Node) bool {
			if typ, ok := node.(*ast.StructType); ok {
				for _, field := range typ.Fields.List {
					require.NotNil(t, field.Tag)
					tag := reflect.StructTag(literalString(t, field.Tag))
					fields = append(fields, strings.Split(tag.Get("json"), ",")[0])
				}
			}
			return true
		})
		require.NotEmpty(t, fields)
		properties := openAPIObject(t, openAPIObject(t, schemas[name])["properties"])
		require.ElementsMatch(t, fields, slices.Collect(maps.Keys(properties)), "%s inline JSON fields differ", name)
	}

	// New handler payload types must be associated with a schema as well.
	files, err := filepath.Glob("handler/*.go")
	require.NoError(t, err)
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		ast.Inspect(parseAPISource(t, path), func(node ast.Node) bool {
			spec, ok := node.(*ast.TypeSpec)
			if !ok {
				return true
			}
			if typ, ok := spec.Type.(*ast.StructType); ok {
				for _, field := range typ.Fields.List {
					if field.Tag != nil && reflect.StructTag(literalString(t, field.Tag)).Get("json") != "" {
						require.Contains(t, types, spec.Name.Name, "add reflection coverage for handler payload")
					}
				}
			}
			return true
		})
	}
	for name, value := range schemas {
		if _, object := openAPIObject(t, value)["properties"]; object {
			_, named := types[name]
			_, anonymous := inline[name]
			require.True(t, named || anonymous || name == "MultipartIngestRequest", "schema %s has no matching Go payload", name)
		}
	}
}

func sourceFunction(t *testing.T, path, name string) *ast.FuncDecl {
	t.Helper()
	for _, decl := range parseAPISource(t, path).Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == name {
			return fn
		}
	}
	t.Fatalf("function %s missing from %s", name, path)
	return nil
}

func checkOpenAPIType(t *testing.T, schemas, schema map[string]any, typ reflect.Type) {
	t.Helper()
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if ref, ok := schema["$ref"].(string); ok {
		require.Equal(t, "#/components/schemas/"+typ.Name(), ref)
		require.Contains(t, schemas, typ.Name())
		return
	}
	if typ == reflect.TypeFor[time.Time]() {
		require.Equal(t, "date-time", schema["format"])
		typ = reflect.TypeFor[string]()
	}
	if typ == reflect.TypeFor[json.RawMessage]() {
		require.Equal(t, "object", schema["type"])
		return
	}
	want := ""
	switch typ.Kind() {
	case reflect.String:
		want = "string"
	case reflect.Bool:
		want = "boolean"
	case reflect.Int, reflect.Int32, reflect.Int64:
		want = "integer"
	case reflect.Float64:
		want = "number"
	case reflect.Map:
		want = "object"
		if typ.Elem().Kind() != reflect.Interface {
			checkOpenAPIType(t, schemas, openAPIObject(t, schema["additionalProperties"]), typ.Elem())
		}
	case reflect.Interface:
		require.IsType(t, []any{}, schema["type"], "a value of several types lists them")
		return
	case reflect.Slice:
		want = "array"
		checkOpenAPIType(t, schemas, openAPIObject(t, schema["items"]), typ.Elem())
	default:
		t.Fatalf("schema must reference Go type %s", typ)
	}
	if values, ok := schema["type"].([]any); ok {
		require.Contains(t, values, want)
	} else {
		require.Equal(t, want, schema["type"], "%s schema type", typ)
	}
}

func TestOpenAPIMultipartFields(t *testing.T) {
	fields := map[string]bool{}
	// The file part is read where the form is read, and the other fields where
	// the upload is handled.
	for _, read := range [][2]string{{"handler/ingest.go", "handleFileIngest"}, {"handler/upload_form.go", "readUploadFile"}, {"handler/extract_errors.go", "uploadEncoding"}} {
		ast.Inspect(sourceFunction(t, read[0], read[1]), func(node ast.Node) bool {
			switch expr := node.(type) {
			case *ast.CallExpr:
				if ident, ok := expr.Fun.(*ast.Ident); ok && ident.Name == "formField" {
					fields[literalString(t, expr.Args[1])] = true
				}
			case *ast.IndexExpr:
				if sel, ok := expr.X.(*ast.SelectorExpr); ok && (sel.Sel.Name == "Value" || sel.Sel.Name == "File") {
					fields[literalString(t, expr.Index)] = true
				}
			}
			return true
		})
	}
	schemas := openAPISchemas(t, readOpenAPI(t))
	properties := openAPIObject(t, openAPIObject(t, schemas["MultipartIngestRequest"])["properties"])
	require.Equal(t, slices.Sorted(maps.Keys(fields)), slices.Sorted(maps.Keys(properties)), "multipart fields differ")
}

// TestHandlersReadNoURLFormValues keeps request fields out of the URL query:
// Request.Form, FormValue and FormFile merge or parse query parameters.
func TestHandlersReadNoURLFormValues(t *testing.T) {
	files, err := filepath.Glob("handler/*.go")
	require.NoError(t, err)
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file := parseAPISource(t, path)
		packages := map[string]bool{}
		for _, spec := range file.Imports {
			name, unquoteErr := strconv.Unquote(spec.Path.Value)
			require.NoError(t, unquoteErr)
			if spec.Name != nil {
				name = spec.Name.Name
			}
			packages[name[strings.LastIndex(name, "/")+1:]] = true
		}
		ast.Inspect(file, func(node ast.Node) bool {
			sel, ok := node.(*ast.SelectorExpr)
			if !ok || !slices.Contains([]string{"Form", "PostForm", "FormValue", "PostFormValue", "FormFile", "ParseForm"}, sel.Sel.Name) {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); ok && packages[pkg.Name] {
				return true
			}
			t.Errorf("%s reads %s", path, sel.Sel.Name)
			return true
		})
	}
}

// TestDocumentPathIDsHaveOneReader keeps the raw doc_id path text out of
// stores, logs and responses: only pathDocumentID reads it.
func TestDocumentPathIDsHaveOneReader(t *testing.T) {
	files, err := filepath.Glob("handler/*.go")
	require.NoError(t, err)
	readers := 0
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		for _, decl := range parseAPISource(t, path).Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "PathValue" {
					require.Equal(t, "pathDocumentID", fn.Name.Name, "%s reads a path value outside the helper", path)
					readers++
				}
				return true
			})
		}
	}
	require.Equal(t, 1, readers, "pathDocumentID is the only reader of path values")
}

func TestOpenAPIReferences(t *testing.T) {
	doc := readOpenAPI(t)
	var visit func(any)
	visit = func(value any) {
		switch value := value.(type) {
		case map[string]any:
			if ref, ok := value["$ref"].(string); ok {
				require.True(t, strings.HasPrefix(ref, "#/"), "only local references are supported")
				var target any = doc
				for _, segment := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
					target = openAPIObject(t, target)[segment]
					require.NotNil(t, target, "unresolved reference %s", ref)
				}
			}
			for _, child := range value {
				visit(child)
			}
		case []any:
			for _, child := range value {
				visit(child)
			}
		}
	}
	visit(doc)
}

func TestOpenAPIPayloadBindings(t *testing.T) {
	doc := readOpenAPI(t)
	paths := openAPIObject(t, doc["paths"])
	for _, route := range []struct {
		method, path, request, response string
		statuses                        []string
	}{
		{"get", "/health", "", "HealthStatus", []string{"200", "503"}},
		{"get", "/livez", "", "ProbeStatus", []string{"200"}},
		{"get", "/readyz", "", "ProbeStatus", []string{"200", "503"}},
		{"post", "/ingest", "IngestRequest", "IngestResponse", []string{"200", "202"}},
		{"post", "/query", "QueryRequest", "QueryResponse", []string{"200"}},
		{"get", "/documents", "", "DocumentList", []string{"200"}},
		{"post", "/documents/search", "DocumentSearchRequest", "FoundDocuments", []string{"200"}},
		{"get", "/documents/{doc_id}", "", "DocumentSummary", []string{"200"}},
		{"patch", "/documents/{doc_id}", "DocumentChangeRequest", "DocumentChangeResponse", []string{"200"}},
		{"delete", "/documents/{doc_id}", "", "DeleteResponse", []string{"200"}},
		{"get", "/documents/{doc_id}/file", "", "FileResponse", []string{"200"}},
		{"get", "/deletion-mode", "", "DeletionModeResponse", []string{"200"}},
	} {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			path := openAPIObject(t, paths[route.path])
			operation := openAPIObject(t, path[route.method])
			require.Contains(t, path["parameters"], map[string]any{"$ref": "#/components/parameters/RequestID"})
			if strings.Contains(route.path, "{doc_id}") {
				require.Contains(t, path["parameters"], map[string]any{"$ref": "#/components/parameters/DocumentID"})
			}
			if route.request != "" {
				body := openAPIObject(t, operation["requestBody"])
				require.Equal(t, true, body["required"])
				checkOpenAPIContent(t, body, route.request)
				if route.path == "/ingest" {
					content := openAPIObject(t, body["content"])
					media := openAPIObject(t, content["multipart/form-data"])
					require.Equal(t, map[string]any{"$ref": "#/components/schemas/MultipartIngestRequest"}, media["schema"])
				}
			} else {
				require.NotContains(t, operation, "requestBody")
			}
			responses := openAPIObject(t, operation["responses"])
			for _, status := range route.statuses {
				response := resolveOpenAPIObject(t, doc, responses[status])
				checkOpenAPIContent(t, response, route.response)
			}
			if route.path == "/query" {
				parameters, ok := operation["parameters"].([]any)
				require.True(t, ok, "query must document Accept-Language")
				var acceptLanguage map[string]any
				for _, value := range parameters {
					parameter := resolveOpenAPIObject(t, doc, value)
					if parameter["name"] == "Accept-Language" && parameter["in"] == "header" {
						acceptLanguage = parameter
					}
				}
				require.NotNil(t, acceptLanguage)
				require.Equal(t, "string", openAPIObject(t, acceptLanguage["schema"])["type"])
				response := resolveOpenAPIObject(t, doc, responses["200"])
				require.Contains(t, response["description"], "text/event-stream", "the description must say how to ask for a stream")
				headers := openAPIObject(t, response["headers"])
				contentLanguage := resolveOpenAPIObject(t, doc, headers["Content-Language"])
				require.Equal(t, "string", openAPIObject(t, contentLanguage["schema"])["type"])
				vary := resolveOpenAPIObject(t, doc, headers["Vary"])
				require.Equal(t, "string", openAPIObject(t, vary["schema"])["type"])
			}
			for _, value := range responses {
				response := resolveOpenAPIObject(t, doc, value)
				headers := openAPIObject(t, response["headers"])
				require.Equal(t, map[string]any{"$ref": "#/components/headers/RequestID"}, headers["X-Request-ID"])
			}
		})
	}
}

// TestOpenAPIAnswersHaveOneShape keeps every answer, also an error, readable for
// generated clients. Some try each schema of a choice without rejecting unknown
// fields, so similar schemas all match, and some ask for every listed media type.
func TestOpenAPIAnswersHaveOneShape(t *testing.T) {
	doc := readOpenAPI(t)
	answers := 0
	for path, value := range openAPIObject(t, doc["paths"]) {
		for method, value := range openAPIObject(t, value) {
			if method == "parameters" {
				continue
			}
			for status, value := range openAPIObject(t, openAPIObject(t, value)["responses"]) {
				content, ok := resolveOpenAPIObject(t, doc, value)["content"].(map[string]any)
				if !ok {
					continue
				}
				answers++
				t.Run(method+" "+path+" "+status, func(t *testing.T) {
					require.Len(t, content, 1, "list one media type and name any other in the description of the answer: some clients ask for every listed type")
					requireNoOpenAPIChoice(t, doc, content, "content", map[string]bool{})
				})
			}
		}
	}
	require.Positive(t, answers)
}

func requireNoOpenAPIChoice(t *testing.T, doc map[string]any, value any, name string, seen map[string]bool) {
	t.Helper()
	switch value := value.(type) {
	case map[string]any:
		if ref, ok := value["$ref"].(string); ok && !seen[ref] {
			seen[ref] = true
			requireNoOpenAPIChoice(t, doc, resolveOpenAPIObject(t, doc, value), name+" "+ref, seen)
		}
		for key, child := range value {
			require.NotContains(t, []string{"oneOf", "anyOf"}, key, "%s offers a choice of schemas: use one schema with optional fields and say in their descriptions when they are present", name)
			requireNoOpenAPIChoice(t, doc, child, name, seen)
		}
	case []any:
		for _, child := range value {
			requireNoOpenAPIChoice(t, doc, child, name, seen)
		}
	}
}

// TestOpenAPIIngestErrorReadsBothForms covers the statuses that a refused file
// and any other failed request share: only the first has a code.
func TestOpenAPIIngestErrorReadsBothForms(t *testing.T) {
	doc := readOpenAPI(t)
	schemas := openAPISchemas(t, doc)
	ingest := openAPIObject(t, schemas["IngestError"])
	require.ElementsMatch(t, openAPIObject(t, schemas["APIError"])["required"], ingest["required"], "an error without a code must be valid")
	properties := openAPIObject(t, ingest["properties"])
	require.Contains(t, openAPIObject(t, properties["code"])["description"], "Present when")
	delete(properties, "code")
	require.Equal(t, openAPIObject(t, schemas["APIError"])["properties"], properties)
	post := openAPIObject(t, openAPIObject(t, openAPIObject(t, doc["paths"])["/ingest"])["post"])
	for _, status := range []string{"415", "503"} {
		checkOpenAPIContent(t, resolveOpenAPIObject(t, doc, openAPIObject(t, post["responses"])[status]), "IngestError")
	}
}

// TestOpenAPIHasNoYAMLAliases covers generators that refuse a file with aliases.
func TestOpenAPIHasNoYAMLAliases(t *testing.T) {
	data, err := os.ReadFile("../../docs/openapi.yaml")
	require.NoError(t, err)
	var root yaml.Node
	require.NoError(t, yaml.Load(data, &root))
	var visit func(node *yaml.Node)
	visit = func(node *yaml.Node) {
		require.NotEqual(t, yaml.AliasNode, node.Kind, "line %d uses the alias %s: write the value out, or make it a component and use $ref", node.Line, node.Value)
		for _, child := range node.Content {
			visit(child)
		}
	}
	require.NotEmpty(t, root.Content)
	visit(&root)
}

// TestOpenAPIDocumentSummaryReadsEveryProjection compares the one summary schema
// with the bodies that the opt-in parameters select.
func TestOpenAPIDocumentSummaryReadsEveryProjection(t *testing.T) {
	schema := openAPIObject(t, openAPISchemas(t, readOpenAPI(t))["DocumentSummary"])
	properties := openAPIObject(t, schema["properties"])
	text, now := "text", time.Now()
	full := domain.DocumentSummary{
		S3Key: &text, FileName: &text, FileType: &text, CompletedAt: &now, LastError: &text, Status: "failed",
		Incarnation: text, IndexVisibility: "unknown", IndexVisibilityObservedAt: &now, PDFCoverage: "complete", TableRows: new(3),
	}
	for name, body := range map[string]any{
		"default":                  domain.DocumentSummary{},
		"incarnation":              full.WithIncarnation(),
		"metadata":                 full.WithMetadata(false),
		"incarnation and metadata": full.WithMetadata(true),
	} {
		encoded, err := json.Marshal(body)
		require.NoError(t, err)
		var fields map[string]any
		require.NoError(t, json.Unmarshal(encoded, &fields))
		if name == "default" {
			require.ElementsMatch(t, slices.Collect(maps.Keys(fields)), schema["required"], "only fields of every answer are required")
		}
		for field := range fields {
			require.Contains(t, properties, field, name)
		}
	}
	for _, field := range []string{"incarnation", "metadata"} {
		require.Contains(t, openAPIObject(t, properties[field])["description"], "include_"+field)
	}
}

func TestOpenAPIQueryScopeDescriptions(t *testing.T) {
	properties := openAPIObject(t, openAPIObject(t, openAPISchemas(t, readOpenAPI(t))["QueryRequest"])["properties"])
	for field, terms := range map[string][]string{
		"allowed_document_ids": {"Left out or `null`", "every document", "`[]`", "none", "`AUTHZ_MODE=grants`", "`REQUIRE_DOCUMENT_ALLOWLIST=true`"},
		"collection":           {"Left out or empty", "every collection"},
		"filter_doc_type":      {"Left out or empty", "every type"},
	} {
		for _, term := range terms {
			require.Contains(t, openAPIObject(t, properties[field])["description"], term, field)
		}
	}
}

func TestOpenAPIMetadataFilterLimits(t *testing.T) {
	schemas := openAPISchemas(t, readOpenAPI(t))
	for _, request := range []string{"QueryRequest", "DocumentSearchRequest"} {
		filter := openAPIObject(t, openAPIObject(t, openAPIObject(t, schemas[request])["properties"])["filter_metadata"])
		require.EqualValues(t, 1, filter["minItems"], request)
		require.EqualValues(t, domain.MaxMetadataConditions, filter["maxItems"], request)
		require.Contains(t, filter["description"], "not access control", request)
	}
	condition := openAPIObject(t, openAPIObject(t, schemas["MetadataCondition"])["properties"])
	require.Equal(t, []any{"eq", "in", "gte", "lte"}, openAPIObject(t, condition["op"])["enum"])
	value := openAPIObject(t, condition["value"])
	require.EqualValues(t, 1, value["minItems"])
	require.EqualValues(t, domain.MaxMetadataValues, value["maxItems"])
	require.Contains(t, openAPIObject(t, condition["key"])["description"], strconv.Itoa(domain.MaxMetadataKeyBytes))
}

func TestOpenAPIDocumentTextIsPlainText(t *testing.T) {
	operation := openAPIObject(t, openAPIObject(t, openAPIObject(t, readOpenAPI(t)["paths"])["/documents/{doc_id}/text"])["get"])
	answer := openAPIObject(t, openAPIObject(t, operation["responses"])["200"])
	require.Equal(t, map[string]any{"text/plain": map[string]any{"schema": map[string]any{"type": "string"}}}, answer["content"])
	require.Subset(t, slices.Collect(maps.Keys(openAPIObject(t, answer["headers"]))), []string{"ETag", "X-Document-Incarnation", "X-Request-ID"})
}

func TestOpenAPIDocumentIncarnationSelectors(t *testing.T) {
	doc := readOpenAPI(t)
	paths := openAPIObject(t, doc["paths"])
	for _, path := range []string{"/documents", "/documents/{doc_id}"} {
		operation := openAPIObject(t, openAPIObject(t, paths[path])["get"])
		require.Contains(t, operation["parameters"], map[string]any{"$ref": "#/components/parameters/IncludeIncarnation"})
		require.Contains(t, operation["parameters"], map[string]any{"$ref": "#/components/parameters/IncludeIndexVisibility"})
		require.Contains(t, operation["parameters"], map[string]any{"$ref": "#/components/parameters/IncludePDFCoverage"})
		require.Contains(t, operation["parameters"], map[string]any{"$ref": "#/components/parameters/IncludeMetadata"})
	}
	operation := openAPIObject(t, openAPIObject(t, paths["/documents/{doc_id}"])["delete"])
	parameters, ok := operation["parameters"].([]any)
	require.True(t, ok)
	selectors := make(map[string]any)
	for _, value := range parameters {
		parameter := resolveOpenAPIObject(t, doc, value)
		name, ok := parameter["name"].(string)
		require.True(t, ok)
		selectors[name] = parameter["in"]
	}
	require.Equal(t, map[string]any{"X-Document-Incarnation": "header", "release_held": "query"}, selectors)
	require.Contains(t, openAPIObject(t, operation["responses"]), "412")
}

func TestOpenAPIEvaluationFixtureRecoveryContract(t *testing.T) {
	doc := readOpenAPI(t)
	paths := openAPIObject(t, doc["paths"])
	post := openAPIObject(t, openAPIObject(t, paths["/evaluation/fixtures"])["post"])
	body := openAPIObject(t, post["requestBody"])
	content := openAPIObject(t, openAPIObject(t, body["content"])["application/json"])
	fixture := resolveOpenAPIObject(t, doc, content["schema"])
	require.Contains(t, fixture, "allOf")
	require.Contains(t, openAPIObject(t, post["responses"]), "413")
	parts := fixture["allOf"].([]any)
	require.Contains(t, parts, map[string]any{"$ref": "#/components/schemas/IngestRequest"})
	require.Contains(t, parts, map[string]any{"required": []any{"document_id", "collection"}})
	path := openAPIObject(t, paths["/evaluation/fixtures/{doc_id}"])
	for _, response := range []struct{ method, code string }{{"get", "409"}, {"delete", "409"}, {"delete", "412"}} {
		op := openAPIObject(t, path[response.method])
		responses := openAPIObject(t, op["responses"])
		headers := openAPIObject(t, resolveOpenAPIObject(t, doc, responses[response.code])["headers"])
		require.Contains(t, headers, "X-Quarry-Evaluation-State")
		require.Contains(t, headers, "X-Document-Incarnation")
	}
}

func TestOpenAPIQueryMaxChunksBounds(t *testing.T) {
	schemas := openAPISchemas(t, readOpenAPI(t))
	queryReq := openAPIObject(t, schemas["QueryRequest"])
	properties := openAPIObject(t, queryReq["properties"])
	maxChunks := openAPIObject(t, properties["max_chunks"])
	require.Contains(t, maxChunks, "minimum")
	require.Contains(t, maxChunks, "maximum")
	assert.EqualValues(t, 0, maxChunks["minimum"])
	assert.EqualValues(t, domain.MaxQueryChunks, maxChunks["maximum"])
}

func TestOpenAPILimitsModesAndMissingAnswers(t *testing.T) {
	doc := readOpenAPI(t)
	paths := openAPIObject(t, doc["paths"])

	documents := openAPIObject(t, openAPIObject(t, paths["/documents"])["get"])
	parameters, ok := documents["parameters"].([]any)
	require.True(t, ok)
	var limit map[string]any
	for _, value := range parameters {
		parameter := resolveOpenAPIObject(t, doc, value)
		if parameter["name"] == "limit" {
			limit = openAPIObject(t, parameter["schema"])
			break
		}
	}
	require.NotNil(t, limit)
	assert.EqualValues(t, 1, limit["minimum"])
	assert.EqualValues(t, 1000, limit["maximum"])

	schemas := openAPISchemas(t, doc)
	queryRequest := openAPIObject(t, schemas["QueryRequest"])
	mode := openAPIObject(t, openAPIObject(t, queryRequest["properties"])["mode"])
	require.NotContains(t, mode, "enum")
	description := strings.ToLower(mode["description"].(string))
	for _, value := range []string{"auto", "local", "global", "empty"} {
		require.Contains(t, description, value)
	}

	ingest := openAPIObject(t, openAPIObject(t, paths["/ingest"])["post"])
	require.Contains(t, openAPIObject(t, ingest["responses"]), "404")
}

func checkOpenAPIContent(t *testing.T, object map[string]any, name string) {
	t.Helper()
	content := openAPIObject(t, object["content"])
	media := openAPIObject(t, content["application/json"])
	require.Equal(t, map[string]any{"$ref": "#/components/schemas/" + name}, media["schema"])
}

func resolveOpenAPIObject(t *testing.T, doc map[string]any, value any) map[string]any {
	t.Helper()
	object := openAPIObject(t, value)
	if ref, ok := object["$ref"].(string); ok {
		for _, segment := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
			doc = openAPIObject(t, doc[segment])
		}
		return doc
	}
	return object
}
