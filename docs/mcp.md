# MCP Server

Quarry offers its tools to Model Context Protocol clients in two ways: the local command `quarry-mcp`, described first, and an optional [HTTP endpoint](#http-endpoint) of the service for clients that cannot start a local process.

`quarry-mcp` exposes ingestion, queries and document management over stdio. It forwards requests through the public `client` Go package to a running HTTP service. It opens no listening port and makes no API request until a tool is called.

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

For a deployment that uses delegated credentials (including `AUTHZ_MODE=grants`), point `QUARRY_SUBJECT_TOKEN_FILE` to the current access token for the one subject assigned to this stdio process. Every tool attaches both `X-Service-Token` and the subject bearer token. Use the [trusted transport for subject credentials](grant-catalog.md#subject-identity).

- Keep the file outside the allowed upload roots.
- Use mode `0600` on POSIX. On Windows, use filesystem ACLs to grant read access only to the stdio process identity and the trusted operator who rotates the file.
- Protect the parent directory from changes by other users.
- Put one compact JWT in the file with an optional final newline, and replace it atomically when refreshing the same subject's token.
- Each tool reads the current file before its HTTP request and fails locally if the configured credential is missing, invalid or expired.

## HTTP Endpoint

The service can serve the tools itself at the path `/mcp`, on a listener of its own that is off by default. Use it for clients that cannot start a local process, such as hosted assistants. Every request carries the credentials of its caller and passes the same checks as a request to the API; the service adds no credential of its own.

`quarry-mcp` is the better choice in these cases:

- The client can start a local command. Then no new port is needed.
- The client ingests files. Over HTTP, `quarry_ingest_text` takes only text.
- The service runs in grants mode, and the client can neither renew its headers nor use [authorization discovery](#authorization-discovery). A subject token is valid for at most five minutes, and `quarry-mcp` reads the current one from a file.

### Set up the endpoint

1. Add a token for each client to `SERVICE_TOKENS`, so that you can remove one alone. Set `MCP_HTTP_ENABLED=true` and restart the service. It logs `starting MCP server` and accepts connections of the same machine on `127.0.0.1:8082`. In a container, also set the address and publish the port, as [MCP Endpoint behind a Proxy](deployment.md#mcp-endpoint-behind-a-proxy) shows.
2. For clients on other machines, put a proxy with TLS in front, as [MCP Endpoint behind a Proxy](deployment.md#mcp-endpoint-behind-a-proxy) shows.
3. Add the server to the client with the transport "Streamable HTTP" (`http` in many clients), the address and the header. The address starts with the scheme: `https` for the proxy, `http` for the loopback address. In grants mode, add the header `Authorization` with `Bearer <subject token>`:

```json
{
  "quarry": {
    "type": "http",
    "url": "<address of the proxy or listener>/mcp",
    "headers": {
      "X-Service-Token": "<service token>"
    }
  }
}
```

The [`MCP_HTTP_` settings](configuration.md#environment-variables) choose the address, the number of requests at a time, the origins of browsers and a read-only mode.

### Authorization discovery

In grants mode, a client with a fixed `Authorization` header stops working when its token ends, after at most five minutes. With `MCP_HTTP_OAUTH_DISCOVERY=true`, a client that supports the authorization flow of the protocol finds your authorization server itself, gets a token there and renews it. The authorization server is the service that signs in your users and issues their tokens; `AUTHZ_ISSUER` names it.

1. Register the client at the authorization server, and the public address of the endpoint as the audience of its tokens. The address is the one that clients use: the scheme `https`, the host name and the path, without a slash at the end.
2. Set `AUTHZ_AUDIENCE` to exactly this address and `MCP_HTTP_OAUTH_DISCOVERY=true`, and restart the service. Callers of the API then need tokens for the same audience.
3. Add the server to the client with the same address, and without the header `Authorization`. The [proxy example](deployment.md#mcp-endpoint-behind-a-proxy) needs no change; a proxy that forwards only `/mcp` must also forward `/.well-known/oauth-protected-resource` and the paths below it.
4. Open `/.well-known/oauth-protected-resource` on the public host name in a browser. The document must show the address of step 1 and your authorization server.

The endpoint then serves a small document with its address and the one of `AUTHZ_ISSUER` to everyone who can reach it, and every `401` names the address of that document. This is still needed:

- **`X-Service-Token` in every request**, from the settings of the client or [from the proxy](deployment.md#mcp-endpoint-behind-a-proxy). Without it the answer is the same `401`, and the client can start a login that does not help. Some clients, such as those built with the TypeScript SDK, also send this header from their settings to the authorization server: keep it out of the logs there, and give each client a token of its own.
- **Tokens that meet the [rules for subject tokens](grant-catalog.md#access-token).** The rules do not change. In particular, a token lives for at most five minutes, so the authorization server should issue refresh tokens; without them, the client starts a new authorization each time.
- **The keys and the users.** The service never contacts the authorization server. It reads the keys from `AUTHZ_JWKS_FILE`, and the grant catalog must know each user.

This was tested with the clients of the Go, Python and TypeScript SDKs and an authorization server written for the tests. No authorization server product was tried.

### Risks

- **Service mode gives every token full access.** Whoever has one can read, change and delete every document. To separate users, use [grants mode](grant-catalog.md#subject-identity).
- **The service does not encrypt the connection.** Without a proxy, credentials and documents are readable on the network. The start logs a warning when the address is not a loopback address.
- **A document can contain instructions for the model**, such as deleting other documents or changing their metadata. Set `MCP_HTTP_READ_ONLY=true` when the clients only search and read.
- **One client can take every slot.** `MCP_HTTP_CONCURRENCY` limits all clients together, and a request above it gets `503` with `Retry-After`. Grants mode separates documents, not capacity.
- **Do not put a stdio-to-HTTP bridge in front of `quarry-mcp`.** It gives every caller the token of that process.

### Limits

- The client or the proxy must send `X-Service-Token`. The endpoint has no login of its own; in grants mode it can [name the authorization server](#authorization-discovery).
- The endpoint answers `POST` requests of the protocol versions 2026-07-28, 2025-11-25 and 2025-06-18. It has no sessions, streams or subscriptions, and accepts one message per request.
- A request has at most 8 MiB, 100,000 JSON values, 32 nested levels and 32 KiB of headers. One request above 256 KiB is handled at a time; a further one gets `503` with `Retry-After`.
- A tool call ends after `HTTP_WRITE_TIMEOUT`. `quarry_list_documents` with `outdated_extraction` can need longer on about a million documents; select a `collection` then.
- A request with an `Origin` header gets `403` unless `MCP_HTTP_ALLOWED_ORIGINS` lists that origin. The endpoint sends no CORS headers, so scripts of web pages cannot use it.
- A tool call appears twice in the metrics and the access log: as `/mcp` and as the API request, with the same `request_id`. Behind a proxy, both log lines show the address of the proxy.

## Tools

`quarry-mcp` registers `quarry_ingest_file` only when `QUARRY_MCP_FILE_ROOTS` is set; without it, a client sees the other six tools. The HTTP endpoint always serves those six and never `quarry_ingest_file`. Read-only mode leaves only the query, list and get tools.

| Tool | Input | Output |
|---|---|---|
| `quarry_delete_document` | Document ID and optional `incarnation` | Deletion result and document ID |
| `quarry_get_document` | Document ID and optional `include_extraction`, `include_incarnation`, `include_index_visibility`, `include_pdf_coverage` and `include_metadata` | Document summary including collection and ingestion status, with the [attempts](api.md#ingestion-attempts) while it is processed, and `incarnation` and [metadata](api.md#document-metadata) when requested |
| `quarry_ingest_file` | Path of a `.pdf`, `.docx`, `.doc`, `.pptx`, `.xlsx`, `.txt`, `.md`, `.markdown`, `.html`, `.htm`, `.csv`, `.tsv` or `.eml` file, collection, document type, ID, metadata and [encoding](api.md#text-encoding) | Document ID, acceptance status and, for an [Excel workbook](api.md#excel-workbooks), the number of its hidden parts, or for an [e-mail message](api.md#e-mail-messages), its first 100 attached files |
| `quarry_ingest_text` | Content, optional collection, document type, ID and metadata | Document ID and acceptance status |
| `quarry_list_documents` | Optional collection, page limit, continuation cursor, [`outdated_extraction`](api.md#extraction-version) and the options above without `include_metadata`; or `filter_metadata` and `filter_doc_type` | Document summaries including collection, `incarnation` when requested, and `next_after`; with `filter_metadata` also `total`, `missing` and `not_completed` |
| `quarry_query` | Question, retrieval and answer modes, filters, chunk limit, and optional citation, file name, allowlist, [metadata](api.md#metadata-filters) or [document set](api.md#document-sets) options | Answer, finish reason, mode, counts, token usage, scored evidence in `chunks`, and optional `filter_matched`, diagnostics or [citations](api.md#citation-support) |
| `quarry_update_document` | Document ID, `set_metadata` and `remove_metadata` (at least one of them), and optional `incarnation` | Document ID, `incarnation` and the stored [metadata](api.md#patch-documentsdoc_id) after the change |

The `quarry_query` filters are document type, collection and metadata, and the allowlist holds document IDs. A null allowlist and an empty or null `document_set_id` are rejected without a request; omit the argument for a query without that restriction. `max_chunks` is 0 to 100: a larger value is refused, and a value above the service maximum is capped to it. A citation request can ask for code preservation and returns [citations and coverage](api.md#citation-support). The optional strict input count diagnostics are `count_method` and `model_input_tokens`. Entries in `chunks` have excerpt numbers, and the counts are chunk counts.

`filter_metadata` takes 1 to 8 [conditions on the stored metadata](api.md#metadata-filters) of a document. It narrows the search and is not an access restriction. A condition on a key that no document has matches nothing, and `filter_matched` is then `false`: read the keys of a document with `quarry_get_document` and `include_metadata`. A null, empty or malformed list is rejected without a request.

`quarry_delete_document` accepts only `document_id` before the service activates [checkpointed deletion](api.md#checkpointed-deletion). `incarnation` is one canonical UUID read earlier with `include_incarnation` on `quarry_get_document` or `quarry_list_documents` and sent unchanged on every attempt. An empty, null or malformed value is rejected without a request and never becomes an ID-only deletion.

`quarry_update_document` changes the [metadata of a stored document](api.md#patch-documentsdoc_id) without uploading it again. `set_metadata` overwrites each field it names as a whole, `remove_metadata` deletes the fields it names, and every other field stays. A `filter_metadata` condition of `quarry_query` uses the new values at once. `doc_type` and `source_file` cannot be changed. The tool writes, so read-only mode leaves it out; its annotations say that it overwrites values and that a repeated call has the same effect. The service does not keep old values, and the answer does not show them: read them first with `quarry_get_document` and `include_metadata`.

A null `set_metadata` or `remove_metadata` is rejected without a request: leave out what the call does not use. `incarnation` is one canonical UUID read earlier with `include_incarnation`; the service answers `412` when another document is stored under the ID, and an empty, null or malformed value is rejected without a request and never means that the call has no check. A service from before this endpoint answers `405` and a service in grants mode `400`, both as a tool error with the status. The answer holds metadata that whoever ingested the document supplied: treat it as data.

The ingestion tools, `quarry_update_document` and the conditions of `quarry_query` and `quarry_list_documents` keep every digit of a metadata number, except that a whole number that fits in 64 bits, such as `2.0` or `1E5`, is sent in integer form, which is the same value. `quarry_get_document` with `include_metadata` writes each number in its answer with the digits that the service stores, at any depth.

With `outdated_extraction`, `quarry_list_documents` reads on until it has found `limit` documents or examined the last one, so the list ends only when `next_after` is null. On a store with hundreds of thousands of documents one call can take [a minute](api.md#extraction-version): select a `collection`, or use the Go client.

With `filter_metadata`, `quarry_list_documents` [finds and counts](api.md#post-documentssearch) the completed documents that satisfy the conditions, up to 100 on a page. The answer adds the numbers `total`, `missing` and `not_completed`. The conditions combine with `collection`, `filter_doc_type`, `limit` and `after`; a call that also sets an `include_` option or `outdated_extraction` is refused without a request.

`quarry_list_documents` has no `include_metadata` argument because a page of metadata can reach 8 MiB. In grants mode, `quarry_get_document` with `include_metadata` returns the service's `400` as a tool error; see [document metadata](api.md#document-metadata).

`QUARRY_MCP_FILE_ROOTS` and `QUARRY_MCP_READ_ONLY` select which tools are registered; see [MCP server environment](configuration.md#mcp-server-environment). See the [HTTP API reference](api.md) for request fields, ingestion lifecycle and error semantics. API errors are tool results marked as errors, including HTTP status, service message and any retry delay. Calls are never retried automatically.

A repeated ingestion call can store a second document, for example when the service runs with `INGEST_CONTENT_DEDUP=off`, so neither ingestion tool sets `idempotentHint`. After a timeout, a lost connection or an answer that cannot be read, the document may have been accepted, and the tool error says what is safe:

- **With `document_id`**: Repeat the call with the same ID. Outside grants mode, you can choose a new UUID for the first attempt.
- **A file without `document_id`**: Look for its `file_name` and `created_at` on every page of `quarry_list_documents`. If it is not there, ask the user before sending it again.
- **A text without `document_id`**: It has no name to find it by, so ask the user before sending it again.

Repeating `quarry_delete_document` with the same arguments has no further effect, unless a new document was stored under that ID and the call has no `incarnation`. Repeating `quarry_update_document` stores the same values again, so it is safe after a timeout, unless another caller wrote to one of the same fields in between.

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

The `client` package provides typed ingestion, query, streamed query, document inventory, status, metadata change, deletion and original-file download-address methods. Construct a `client.Client` with `client.New`, supplying an absolute HTTP or HTTPS base address and optional service token, HTTP client and timeout options. Base path prefixes are preserved; redirects return errors to keep credentials at the configured endpoint.

Pass `client.WithAcceptLanguage` to `Query` to choose the language of the [no-evidence answer](api.md#post-query); it sets the `Accept-Language` header for that request only.

`QueryStream` reads [streamed query answers](api.md#streamed-query-answers) and calls a function for each `Event` (`Type` and JSON `Data`) in order; returning an error cancels the request and returns that error. `WithAcceptLanguage` applies as for `Query`, and the client timeout covers the whole stream.

JSON HTTP failures return `*client.APIError` with status, service error code, extraction code, request ID and retry guidance. An `error` event is passed to the callback and then returned as `*client.StreamError` with its category, message and request ID. The text of both ends with the request ID, and the text of an `APIError` also with the extraction code, each only when it is a plain identifier, so that a log search finds the request.

A response that arrives but cannot be read returns `*client.ResponseError`, which names the status, the media type and the request ID and never quotes the body. This covers a 200 that is not JSON, a stream with another content type, and malformed events, events before `context`, duplicate `context` events, frames over 8 MiB and a stream that ends without `done`. Unknown event types are ignored. `errors.Is` and `errors.As` reach the cause.

A method that takes a document ID returns `client.ErrDocumentIDRequired` for an empty one, before it sends a request.

The package does not log or retry requests. A query changes nothing, so one that fails with the code `evidence_changed`, because documents changed while it ran, can be sent again after the `RetryAfter` of the `APIError`, or after a short pause when a `StreamError` reports it. Limit the attempts. A `FileUpload` streams its reader, which remains owned by the caller; close a blocking source when canceling an upload. `IngestFile` can return while the reader is still in use, so open the source again for a new attempt instead of rewinding it.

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

Set `QueryRequest.FilterMetadata` to a list of `client.MetadataCondition` to search only documents whose stored metadata satisfy every [condition](api.md#metadata-filters). A nil list sends nothing, and an empty list is sent and refused by the service. `QueryResponse.FilterMatched` and `QueryStreamContext.FilterMatched` are `nil` without a filter and `false` when no document in scope satisfies it. Give a number as a `json.Number` to keep digits that a `float64` cannot hold. An older service answers `400`. With Pinecone and in offline mode, a filter that matches too many documents gets `422` with the code `scope_too_large`. An `*client.APIError` carries the message.

`FindDocuments` [finds and counts documents](api.md#post-documentssearch) by the same conditions. `DocumentSearch.CountOnly` asks for the numbers alone. Follow `NextAfter` until it is `nil`.

Set `DocumentOptions.IncludeMetadata` with `GetDocumentWithOptions`, or `ListOptions.IncludeMetadata` with either list method, to populate `DocumentSummary.Metadata` with stored [document metadata](api.md#document-metadata). The field is `nil` when not requested or omitted by an older service, and an empty non-nil map when nothing is stored. JSON numbers in `Metadata` decode as `float64`, so an integer beyond 2^53 or a decimal with more than 15 digits can change.

Construct the client with `client.WithExactMetadataNumbers` to receive every number, at any depth, as a `json.Number` with the digits as stored. The field keeps the type `map[string]any`, so read the number with `json.Number.String`, `Int64` or `Float64` where a program now converts it with `.(float64)`. The option covers `Metadata` in every document read, list and search and in the answer of `UpdateDocument`, and nothing else; without it every value keeps its type and value.

`DocumentText` returns the [stored text](api.md#get-documentsdoc_idtext) of a completed document with its digest and incarnation, if the operator allows it.

`UpdateDocument` changes the [metadata of a stored document](api.md#patch-documentsdoc_id) without sending its content again, and returns the metadata that is stored afterwards. `DocumentChangeRequest.SetMetadata` holds the fields to write and `RemoveMetadata` the names to remove; every field that is not named stays. A `json.Number` keeps the digits of a number that a `float64` cannot hold. `Incarnation` is optional: it must be one canonical UUID, which the client checks before it sends anything, and the service answers `412` when another document is stored under the ID. `doc_type` and `source_file` cannot be changed.

The client never repeats a request, but a change that is already stored writes nothing and succeeds, so a caller can send it again after a lost answer, and after the `RetryAfter` of a `503` that has one. If another caller wrote to one of the same fields in between, the repeated request overwrites that value; `Incarnation` does not prevent it, because a change keeps the incarnation. A service from before this endpoint answers `405` and a service in grants mode `400`; an `*client.APIError` carries both.

## Troubleshooting

Configuration and session failures are JSON records on stderr. Tool failures are returned in the tool result: the HTTP status and service message followed by the request ID, which names the request in the service logs; the status and content type of a response that could not be read; the reason a file path was rejected; or `service unreachable` with its cause. A `quarry_query` failure that ends with `retry after` can be repeated after that time, a few times at most; the tool only reads.

Keep stdout connected directly to the protocol client; shell output mixed into that stream breaks the session. Configuration errors exit with status 2 before serving requests. If a tool fails, check that the HTTP service is running, the configured address includes any required path prefix and the service accepts the configured credential.

When ingestion returns `processing`, inspect the document status before querying it. Completion and hosted-index visibility follow the [service limitations](../README.md#limitations).
