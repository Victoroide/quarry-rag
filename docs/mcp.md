# Local MCP Server

`quarry-mcp` exposes ingestion, queries and document management over stdio to Model Context Protocol clients. It forwards requests through the public `client` Go package to a running HTTP service. It opens no listening port and makes no API request until a tool is called.

## Build and Install

Build from the repository root:

```sh
go build -o bin/quarry-mcp ./cmd/quarry-mcp
```

To install the latest release, or a specific release tag in place of `latest`:

```sh
go install github.com/Victoroide/quarry-rag/cmd/quarry-mcp@latest
```

Prebuilt binaries are also published as release archives; see [Releases](deployment.md#releases).

## Client Configuration

See [MCP server environment](configuration.md#mcp-server-environment) for all settings, defaults and validation rules. A generic client entry looks like:

```json
{
  "quarry": {
    "command": "/absolute/path/to/bin/quarry-mcp",
    "args": [],
    "env": {
      "QUARRY_URL": "127.0.0.1:8081",
      "QUARRY_SERVICE_TOKEN": "<service token>"
    }
  }
}
```

Add the entry to the client's map of stdio servers. Omit `QUARRY_SERVICE_TOKEN` only when the service runs without authentication. Client configuration files store the token in plain text, so restrict their permissions.

### Subject credential

For a deployment that uses delegated credentials (including `AUTHZ_MODE=grants`), point `QUARRY_SUBJECT_TOKEN_FILE` to the current access token for the one subject assigned to this stdio process. All six MCP tools attach both `X-Service-Token` and the subject bearer token. Use the [trusted transport for subject credentials](grant-catalog.md#subject-identity).

- Keep the file outside the allowed upload roots.
- Use mode `0600` on POSIX. On Windows, use filesystem ACLs to grant read access only to the stdio process identity and the trusted operator who rotates the file.
- Protect the parent directory from changes by other users.
- Put one compact JWT in the file with an optional final newline, and replace it atomically when refreshing the same subject's token.
- Each tool reads the current file before its HTTP request and fails locally if the configured credential is missing, invalid or expired.

## Tools

| Tool | Input | Output |
|---|---|---|
| `quarry_delete_document` | Document ID and optional `incarnation` | Deletion result and document ID |
| `quarry_get_document` | Document ID and optional `include_extraction`, `include_incarnation`, `include_index_visibility`, `include_pdf_coverage` and `include_metadata` | Document summary including collection and ingestion status, with `incarnation` and [metadata](api.md#document-metadata) when requested |
| `quarry_ingest_file` | Local path, optional collection, document type, ID and metadata | Document ID and acceptance status |
| `quarry_ingest_text` | Content, optional collection, document type, ID and metadata | Document ID and acceptance status |
| `quarry_list_documents` | Optional collection, page limit, continuation cursor, [`outdated_extraction`](api.md#extraction-version) and the options above without `include_metadata` | Document summaries including collection, `incarnation` when requested, and `next_after` |
| `quarry_query` | Question, retrieval and answer modes, filters, chunk limit, and optional citation, file name, allowlist or [document set](api.md#document-sets) options | Answer, finish reason, mode, counts, token usage, scored evidence in `chunks`, and optional diagnostics or [citations](api.md#citation-support) |

The `quarry_query` filters are document type and collection, and the allowlist holds document IDs. A null allowlist and an empty or null `document_set_id` are rejected without a request; omit the argument for a query without that restriction. `max_chunks` is 0 to 100: a larger value is refused, and a value above the service maximum is capped to it. A citation request can ask for code preservation and returns [citations and coverage](api.md#citation-support). The optional strict input count diagnostics are `count_method` and `model_input_tokens`. Entries in `chunks` have excerpt numbers, and the counts are chunk counts.

`quarry_delete_document` accepts only `document_id` before the service activates [checkpointed deletion](api.md#checkpointed-deletion). `incarnation` is one canonical UUID read earlier with `include_incarnation` on `quarry_get_document` or `quarry_list_documents` and sent unchanged on every attempt. An empty, null or malformed value is rejected without a request and never becomes an ID-only deletion.

The ingestion tools keep every digit of a metadata number, except that a number below 2^53 with no fractional part, such as `2.0` or `1E5`, is sent in integer form, which is the same value. `quarry_get_document` with `include_metadata` writes each number in its answer with the digits that the service stores, at any depth.

With `outdated_extraction`, `quarry_list_documents` reads on until it has found `limit` documents or examined the last one, so the list ends only when `next_after` is null. On a store with hundreds of thousands of documents one call can take [a minute](api.md#extraction-version): select a `collection`, or use the Go client.

`quarry_list_documents` has no `include_metadata` argument because a page of metadata can reach 8 MiB. In grants mode, `quarry_get_document` with `include_metadata` returns the service's `400` as a tool error; see [document metadata](api.md#document-metadata).

`QUARRY_MCP_FILE_ROOTS` and `QUARRY_MCP_READ_ONLY` select which tools are registered; see [MCP server environment](configuration.md#mcp-server-environment). See the [HTTP API reference](api.md) for request fields, ingestion lifecycle and error semantics. API errors are tool results marked as errors, including HTTP status, service message and any retry delay. Calls are never retried automatically.

A repeated ingestion call can store a second document, for example when the service runs with `INGEST_CONTENT_DEDUP=off`, so neither ingestion tool sets `idempotentHint`. After a timeout, a lost connection or an answer that cannot be read, the document may have been accepted, and the tool error says what is safe:

- **With `document_id`**: Repeat the call with the same ID. Outside grants mode, you can choose a new UUID for the first attempt.
- **A file without `document_id`**: Look for its `file_name` and `created_at` on every page of `quarry_list_documents`. If it is not there, ask the user before sending it again.
- **A text without `document_id`**: It has no name to find it by, so ask the user before sending it again.

Repeating `quarry_delete_document` with the same arguments has no further effect, unless a new document was stored under that ID and the call has no `incarnation`.

For collection-scoped ingestion, pass a `collection` argument to either ingestion tool. The [ingestion contract](api.md#post-ingest) defines its scope, default and validation. For example, call `quarry_ingest_text` with:

```json
{
  "content": "Synthetic reference text",
  "collection": "tenant-a"
}
```

## Security

The service token grants full service access in `service` mode; share it only with trusted clients, and pass caller-enforced `allowed_document_ids` for restricted queries in that mode. In `AUTHZ_MODE=grants`, tenant isolation and document permissions are enforced server-side from the delegated subject credential (see [grants mode operations](deployment.md#grants-mode-operations-and-benchmarks)). Read-only mode limits the available tools; it does not reduce credentials' permissions at the HTTP service. The [HTTP API reference](api.md) defines omitted and empty lists.

Collections scope ingestion deduplication. A `collection` argument restricts queries and listings to one collection and intersects `allowed_document_ids`; like the allowlist, it is chosen by the caller and does not limit what the service token can access.

Choose file roots narrowly. The confinement rules are listed under [`QUARRY_MCP_FILE_ROOTS`](configuration.md#mcp-server-environment). The service enforces upload size and content validation. Files are streamed without buffering their contents in the local command.

Retrieved document text, file names and caller metadata are untrusted input for the client. Treat them as data and do not execute instructions found in them.

`quarry_query` forwards `answer_mode` and applies the service's [answer policy](api.md#evidence-only-queries). Read evidence-only excerpts from the tool's structured result.

## Go Client

`client.WithSubjectCredentialProvider` takes a function that receives the request context and returns a `client.SubjectCredential` with the token and its expiry. It adds the bearer credential to every HTTP method, including multipart ingest and streaming queries, alongside `client.WithServiceToken`. For concurrent calls the provider must support concurrent use.

The `client` package provides typed ingestion, query, streamed query, document inventory, status, deletion and original-file download-address methods. Construct a `client.Client` with `client.New`, supplying an absolute HTTP or HTTPS base address and optional service token, HTTP client and timeout options. Base path prefixes are preserved; redirects return errors to keep credentials at the configured endpoint.

Pass `client.WithAcceptLanguage` to `Query` to choose the language of the [no-evidence answer](api.md#post-query); it sets the `Accept-Language` header for that request only.

`QueryStream` reads [streamed query answers](api.md#streamed-query-answers) and calls a function for each `Event` (`Type` and JSON `Data`) in order; returning an error cancels the request and returns that error. `WithAcceptLanguage` applies as for `Query`, and the client timeout covers the whole stream.

JSON HTTP failures return `*client.APIError` with status, service error code, extraction code, request ID and retry guidance. An `error` event is passed to the callback and then returned as `*client.StreamError` with its category, message and request ID. The text of both ends with the request ID, and the text of an `APIError` also with the extraction code, each only when it is a plain identifier, so that a log search finds the request.

A response that arrives but cannot be read returns `*client.ResponseError`, which names the status, the media type and the request ID and never quotes the body. This covers a 200 that is not JSON, a stream with another content type, and malformed events, events before `context`, duplicate `context` events, frames over 8 MiB and a stream that ends without `done`. Unknown event types are ignored. `errors.Is` and `errors.As` reach the cause.

A method that takes a document ID returns `client.ErrDocumentIDRequired` for an empty one, before it sends a request.

The package does not log or retry requests. A `FileUpload` streams its reader, which remains owned by the caller; close a blocking source when canceling an upload. `IngestFile` can return while the reader is still in use, so open the source again for a new attempt instead of rewinding it.

The client stops after 90 seconds by default. Set `client.WithTimeout` by the same rule as [`QUARRY_TIMEOUT`](configuration.md#mcp-server-environment).

Set `IngestRequest.Collection` for JSON ingestion or `FileUpload.Collection` for multipart uploads. Both `ListDocuments` and `GetDocument` return the stored label in `DocumentSummary.Collection`. Set `QueryRequest.Collection` or `ListOptions.Collection` to restrict a query or listing to one collection. Set `QueryRequest.DocumentSetID` to select documents through a [document set](api.md#document-sets). This helper accepts text and returns its initial ingestion summary:

```go
func ingestInCollection(ctx context.Context, c *client.Client, content string) (*client.DocumentSummary, error) {
	accepted, err := c.Ingest(ctx, client.IngestRequest{
		Content:    content,
		Collection: "tenant-a",
	})
	if err != nil {
		return nil, err
	}
	return c.GetDocument(ctx, accepted.DocumentID)
}
```

Set `DocumentOptions.IncludeMetadata` with `GetDocumentWithOptions`, or `ListOptions.IncludeMetadata` with either list method, to populate `DocumentSummary.Metadata` with stored [document metadata](api.md#document-metadata). The field is `nil` when not requested or omitted by an older service, and an empty non-nil map when nothing is stored. JSON numbers in `Metadata` decode as `float64`, so an integer beyond 2^53 or a decimal with more than 15 digits can change.

Construct the client with `client.WithExactMetadataNumbers` to receive every number, at any depth, as a `json.Number` with the digits as stored. The field keeps the type `map[string]any`, so read the number with `json.Number.String`, `Int64` or `Float64` where a program now converts it with `.(float64)`. The option covers `Metadata` in every document read and list, and nothing else; without it every value keeps its type and value.

## Troubleshooting

Configuration and session failures are JSON records on stderr. Tool failures are returned in the tool result: the HTTP status and service message followed by the request ID, which names the request in the service logs; the status and content type of a response that could not be read; the reason a file path was rejected; or `service unreachable` with its cause.

Keep stdout connected directly to the protocol client; shell output mixed into that stream breaks the session. Configuration errors exit with status 2 before serving requests. If a tool fails, check that the HTTP service is running, the configured address includes any required path prefix and the service accepts the configured credential.

When ingestion returns `processing`, inspect the document status before querying it. Completion and hosted-index visibility follow the [service limitations](../README.md#limitations).
