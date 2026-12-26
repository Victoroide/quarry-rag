# API Reference

The [OpenAPI 3.1 description](openapi.yaml) provides machine-readable routes and payload schemas. This reference owns endpoint behavior and limits.

The API uses `Content-Type: application/json` by default. See [Streamed query answers](#streamed-query-answers) for the event-stream contract. The standard JSON error envelope has this structure.

```json
{
  "error": "<error_category>",
  "message": "<descriptive_message>"
}
```

File content verification and extraction errors also include a stable `code` field. Their messages are fixed; parser details are recorded in service logs. A refused file or query is logged at level `INFO`. Level `ERROR` is for failures of the service and for files that cannot be parsed or take too long.

An unknown route returns `404` and an unsupported method on a known route returns `405` with an `Allow` header. Both bodies are plain text, not the JSON envelope.

JSON request bodies must be objects. Unknown request fields and duplicate top-level keys return 400 with `unknown field "<name>"` or `duplicate field "<name>"`. A field name longer than 512 bytes as sent, including its quotes, is cut in the message. Trailing data after the object also returns 400. A value of the wrong type returns 400 with the field and what it accepts, such as `max_chunks must be an integer`, and an `answer_mode` that is not listed returns `answer_mode must be generated or evidence`. Neither message repeats the value.

A body of `POST /ingest`, `POST /query`, `POST /documents/search` or `PATCH /documents/{doc_id}` that is not complete within [`HTTP_READ_TIMEOUT`](configuration.md#environment-variables) returns 408 `timeout` with `request body not received within HTTP_READ_TIMEOUT; send it faster or ask the operator to raise HTTP_READ_TIMEOUT`. Nothing is stored, so the caller can send the body again. The time that an upload waits for a slot counts too. A body that is broken or ends early returns 400.

Document labels (`doc_type`, `filter_doc_type` and `collection`) must be valid UTF-8, are trimmed and normalized to Unicode NFC, limited to 128 UTF-8 bytes, and must contain no control or Unicode format characters, including NUL. An empty `doc_type` uses the default `document`; an empty query filter imposes no document type restriction. On ingestion, an omitted or empty `collection` selects the default collection (`""`); on queries and listings it imposes no collection restriction.

Metadata is stored only in PostgreSQL. Its serialized JSON representation is limited to 65,536 bytes (64 KiB), including JSON escaping, with at most eight nested object or array levels counting the root object as level one. As sent, including escaping and white space, it is limited to 393,216 bytes. Keys and string values must contain no NUL characters. Metadata is not copied to the vectors; a query can [filter by it](#metadata-filters) in PostgreSQL. Service mode accepts any key.

A number keeps every digit that was sent. PostgreSQL stores it without an exponent, so `1E5` reads back as `100000`, keeps trailing zeros, as in `1.50`, and reads `-0` back as `0`. The size limit counts a number as sent or as stored, whichever is longer, so `1e-9999` counts as 10,001 bytes. A number outside the range of a 64-bit floating point value, such as `1e400`, a number with more than 16,383 digits after the decimal point, and a number with an exponent above 1,000,000 or below -1,000,000 return 400.

In grants mode, these top-level metadata keys return 400 `metadata contains a reserved field name` in any letter case:

- **Ownership**: `tenant`, `tenant_id`, `owner`, `owner_id`, `principal` and `principal_id`.
- **Document**: `document_id`, `doc_id`, `document_incarnation`, `incarnation`, `document_revision`, `collection`, `doc_type` and `namespace`.
- **Chunk and vector**: `chunk_id`, `chunk_index`, `kind`, `quality`, `text`, `token_count`, `pages`, `table_ids`, `row_ids` and `vector_attempt`.

## Request IDs

Send an optional `X-Request-ID` header to correlate a request with its logs. The service accepts 1 to 128 ASCII letters, digits, periods, underscores, colons or hyphens (`^[A-Za-z0-9._:-]{1,128}$`). Missing or invalid values are replaced with a generated UUIDv7. Every response echoes the accepted or generated value in `X-Request-ID`, including authentication errors and probe responses. Access logs and recovered panic logs include the same value as `request_id`.

## Authentication

When `SERVICE_TOKEN` or `SERVICE_TOKENS` is configured, all mutating and sensitive endpoints require the `X-Service-Token` HTTP header matching any configured token:

- `POST /ingest`
- `POST /query`
- `GET /documents`
- `POST /documents/search`
- `GET /documents/{doc_id}`
- `GET /documents/{doc_id}/file`
- `GET /documents/{doc_id}/text`
- `PATCH /documents/{doc_id}`
- `DELETE /documents/{doc_id}`
- `GET /deletion-mode`

Requests missing or presenting an empty or incorrect token receive `401 Unauthorized`. Each request hashes the header with SHA-256 and compares it against every configured digest in constant time, without stopping at a match. An empty combined token list is allowed only in offline mode and leaves service routes open.

When `AUTHZ_MODE=grants`, all these routes except `GET /deletion-mode` enforce these additional rules:

- Require a valid delegated `Authorization: Bearer <jwt>` credential verified against `AUTHZ_ISSUER`, `AUTHZ_AUDIENCE` and `AUTHZ_JWKS_FILE`.
- Fail closed with `401` `invalid or missing credentials` when the delegated credential is missing, invalid or expired.
- Fail closed with `403` for unprovisioned or disabled principals and unauthorized operations, returning `not_found` for unauthorized status or file lookups where existence would leak.
- Fail closed with `503` on verifier unavailability, audit failure or corpus mode mismatch, and disable `/evaluation/fixtures*` with `503`.
- Send `Cache-Control: private, no-store` on every response.
- Return `422 scope_too_large` on `POST /query` when a membership-filtered store scope exceeds `MAX_ALLOWED_DOCUMENT_IDS`. In service mode, a [metadata filter](#metadata-filters) can return it too.

In service mode, all these routes except `GET /deletion-mode` return `503` `unavailable` with `document store unavailable` and `Retry-After: 30` while the service cannot read the authorization mode from PostgreSQL. The credentials are not the cause: repeat the same request when the database is reachable again. The server log names the cause.

In both modes, the service waits at most 5 seconds for each database read that admits a request: the authorization mode and, in grants mode, the principal. Without an answer the request gets `503`. If the token expires while either is read, it gets `401`. The work that follows is not subject to this limit.

The `GET /livez`, `GET /readyz` and `GET /health` endpoints need no authentication. To change service tokens without downtime, follow [Service Token Rotation](deployment.md#service-token-rotation).

See [subject identity](grant-catalog.md#subject-identity) and [corpus cutover](grant-catalog.md#corpus-cutover-and-security-audit) for delegated credential details.

---

## Endpoints

Opt-in `/evaluation/fixtures` routes for staging harnesses are documented under [Evidence evaluation](development.md#evidence-evaluation).

### GET /livez

Returns HTTP 200 with `{"status":"ok"}` while the HTTP server is serving requests, including during the shutdown drain delay. It makes no dependency calls. Use this endpoint for startup and liveness checks.

### GET /readyz

Returns HTTP 200 with `{"status":"ready"}` when the cached PostgreSQL check succeeds. Returns HTTP 503 with `{"status":"unavailable"}` when PostgreSQL is unreachable, or `{"status":"draining"}` during shutdown. In grants mode, and whenever the database records a corpus mode marker, it also returns 503 `unavailable` unless PostgreSQL's `grant_catalog_corpus_authz_mode()` matches the replica's `AUTHZ_MODE` and, in grants mode, the local JWKS trust file is valid. Vector index and file storage failures do not fail readiness. Use this endpoint for readiness checks.

A good result is reused for [`HEALTH_CACHE_TTL`](configuration.md#environment-variables), a failed one for at most 1 second; after a failure only PostgreSQL is asked again, and concurrent callers share that check.

None of the probes calls a model server, so a stopped one leaves them green while queries return `model_failed`; the [alert rule for model servers](configuration.md#metrics) reports it.

### GET /health

Returns cached diagnostic status for backing data stores. Results, failures included, may be up to [`HEALTH_CACHE_TTL`](configuration.md#environment-variables) old. On expiry, concurrent callers share one refresh, with checks running concurrently under separate 5-second timeouts. Use this endpoint for diagnostics.

- **Auth**: None (public)

#### Responses

Returns `200` with `status` `ok`, or `503` with `degraded` when any probe fails or exceeds its timeout.

Response payload fields:

| Field | Type | Description |
|---|---|---|
| `neon` | string | Deprecated alias of `postgres`, retained for compatibility |
| `pinecone` | string | `"ok"` or `"unreachable"`; reports the vector store in use, including PostgreSQL vectors and the memory store of offline mode |
| `postgres` | string | `"ok"` or `"unreachable"` |
| `s3` | string | `"ok"` or `"unreachable"`; `"ok"` when file storage is disabled |
| `status` | string | `"ok"` if all dependencies respond, or `"degraded"` if any probe fails |

#### Example

```sh
curl localhost:8081/health
```

---

### POST /ingest

Ingests textual content or document files for chunking, embedding, vector indexing, and relational storage. HTTP 202 means the parsed content or [pending OCR input](#image-only-pdf-ocr) and ingestion job have committed to PostgreSQL and survive restarts. Processing completes asynchronously. Content NUL characters are removed before validation and fingerprinting; metadata keys or values containing NUL return 400 `metadata must not contain NUL characters`.

A document's `status` becomes `completed` after its vectors and chunks are stored and search returns its last vector. When the [visibility wait](architecture.md#ingestion-stages) is disabled or ends first, the document completes anyway and can take a moment to become searchable.

- **Auth**: Required (`X-Service-Token`)

#### Document identity

A supplied `document_id` is retained in canonical UUID form. Reusing it with the same content and collection follows the [retry rules](#queue-admission-and-retries). Reusing an ID with different content or collection returns 409 `conflict` with message `document_id already exists with different content`. Existing documents are never overwritten.

An upload that resolves to an existing document, whether completed, in flight or failed and requeued, returns that document's ID and leaves the document as it is. Its `doc_type`, `metadata` and file name stay those of the first upload, and the labels of the new request are ignored, so a query with `filter_doc_type` set to the new `doc_type` does not find it. To change its metadata, send [`PATCH /documents/{doc_id}`](#patch-documentsdoc_id). To change its `doc_type`, upload it with a new `document_id` and delete the old document once the new one has completed, or upload it into a collection of its own.

When a release or a setting such as `DOCX_STORIES`, `DOC_STORIES` or `PDF_LAYOUT_MODE` changes how a file format is extracted, existing documents keep their stored text, chunks and vectors and are not extracted or embedded again. Uploading an affected file again under its existing `document_id` returns 409, also when retrying a failed document, and an upload without an ID is stored as a new document. Upload it with a new ID and delete the old document once the replacement has completed. Deleting first and reusing the ID can return 409, because a deletion can keep the ID [reserved](#id-only-deletion-across-activation).

When `document_id` is empty or omitted, a deployment using the default `collection` policy returns the ID of a stored document with the same content and collection, if there is one. Files are compared by their extracted text. A PDF that OCR reads is compared by its bytes, and so is every PDF with [mixed OCR](#mixed-pdf-ocr) or [layout analysis](#pdf-layout-analysis). With `off`, each accepted upload without an explicit ID receives a new UUID. Documents accepted with `off` remain excluded from content matching when the policy changes. Document lookup or acceptance failures return 503 `unavailable`.

With `collection`, every new document can be matched, also one that was uploaded with a chosen ID. An upload that receives an existing ID shares that document: nothing is stored for the second caller, and a deletion by one caller removes the document for all of them. To keep a document to yourself, use one of these:

- Use a collection of your own.
- Send a `document_id` with every upload. This avoids sharing only if all callers of the collection do it.
- Set `INGEST_CONTENT_DEDUP=off` for the deployment.

An upload with a new `document_id` is always stored, also when the same content exists. If several documents have the same content, an upload without an ID returns one of them. After its deletion, the next upload returns another one that is completed or still processing, and is stored as a new document if there is none. A document can therefore be replaced by uploading it with a new ID and deleting the old one once the replacement has completed.

While a document is being deleted, an upload can still receive its ID, unless the vectors are in PostgreSQL or [checkpointed deletion](#checkpointed-deletion) is active.

#### Queue admission and retries

New documents and retries of failed documents each require a slot in the [persisted ingestion queue](configuration.md#environment-variables). At or above the queue limit, or in grants mode the [places of a tenant](grant-catalog.md#transaction-and-completion), either request returns 503 with error category `queue` and `Retry-After: 30`. A rejected retry leaves the failed document and its stored error intact. When a slot opens, a successful retry returns 202 and requeues the same document UUID. A [scan for Tika](#scans-with-tika) also needs [room for its file](configuration.md#extraction-ocr-and-chunking); without it the answer is the same.

In-flight duplicates return 202 `processing` and completed duplicates return 200 `already_ingested`, both with the existing UUID, even when the queue is full.

#### Writer pause

While an operator [freezes writers](deployment.md#changing-models-or-vector-stores) for a vector migration, every ingestion, metadata change and deletion request returns 503 with error category `frozen` and `Retry-After: 30`. An ingestion request stores nothing, including a duplicate, and removes an upload's source object; a metadata change writes nothing and a deletion removes nothing. Queries, listings and downloads continue.

#### Variant A: JSON Request

- **Content-Type**: `application/json`, following the [JSON body rules](#json-body-rules)
- **Body Limit**: 8,097,152 bytes (six times the decoded-content limit for sixfold JSON escaping plus 2 MiB of metadata overhead)

Request fields:

| Field | Type | Required | Description |
|---|---|---|---|
| `collection` | string | no | Collection label, using the label rules above |
| `content` | string | yes | Document text content (maximum 1,000,000 bytes after JSON decoding) |
| `doc_type` | string | no | Document category label. Defaults to `"document"` if omitted |
| `document_id` | string | no | Optional document UUID. Malformed non-empty values return 400. See [document identity](#document-identity) for omitted or empty values. |
| `metadata` | object | no | Optional key-value metadata stored only in PostgreSQL, subject to the size, nesting and NUL limits above |

Response (New Document):
- **Status**: `202 Accepted`

```json
{
  "document_id": "8a3e792c-5df6-4b6e-a612-4f7db4959db2",
  "status": "processing"
}
```

Response (Duplicate Document):
- **Status**: `200 OK`

```json
{
  "document_id": "8a3e792c-5df6-4b6e-a612-4f7db4959db2",
  "status": "already_ingested"
}
```

Error Status Codes:

| Status | Error Category | Condition |
|---|---|---|
| `400 Bad Request` | `validation` | Invalid `content`, JSON syntax, structure or text, label, metadata, or non-empty `document_id` (details below); body field in the address |
| `401 Unauthorized` | `unauthorized` | Missing or invalid `X-Service-Token` header |
| `403 Forbidden` | `forbidden` | Grants mode denies the principal (`access denied`) |
| `404 Not Found` | `not_found` | In grants mode, `document_id` names no document the principal can address, including an unused UUID (`document not found`) |
| `408 Request Timeout` | `timeout` | The body is not complete within `HTTP_READ_TIMEOUT` |
| `409 Conflict` | `conflict` | Supplied `document_id` already exists with different content or collection, or a deletion keeps it [reserved](#id-only-deletion-across-activation) |
| `413 Payload Too Large` | `validation` | JSON request payload exceeds 8,097,152 bytes |
| `415 Unsupported Media Type` | `validation` | Content-Type is not `application/json` or `multipart/form-data` |
| `503 Service Unavailable` | `busy` | No room for the decoded request: `too many concurrent ingestion requests`, with `Retry-After: 5` |
| `503 Service Unavailable` | `queue` | See [queue admission and retries](#queue-admission-and-retries) |
| `503 Service Unavailable` | `frozen` | Writers are paused; see [writer pause](#writer-pause) |
| `503 Service Unavailable` | `unavailable` | Document lookup or atomic acceptance failed |

Each replica has room for 64 MiB of complete JSON ingestion requests. Once its body is complete, a request takes room for its text and for 48 times its metadata as sent, and gives it back with its answer. All callers, `POST /evaluation/fixtures` and `PATCH /documents/{doc_id}` share the room in order of arrival; a request that finds none within five seconds returns `busy`. Requests that are still arriving or waiting come on top: see [concurrency limits](deployment.md#concurrency-limits).

`content` that is missing, empty or only whitespace returns 400, and a non-empty `document_id` that is not a UUID returns `document_id must be a UUID`.

Example:

```sh
curl -X POST localhost:8081/ingest \
  -H "X-Service-Token: dev-token" \
  -H "Content-Type: application/json" \
  -d '{
    "content": "Operational procedures for network routing nodes...",
    "doc_type": "handbook",
    "metadata": {
      "author": "infrastructure-team",
      "version": "1.4"
    }
  }'
```

#### JSON body rules

`POST /ingest`, `POST /query`, `POST /documents/search`, `PATCH /documents/{doc_id}` and `POST /evaluation/fixtures` read a JSON body by the same rules:

- **Text**: JSON is UTF-8. A string or field name with other bytes returns 400 with `<field> must be valid UTF-8`. For text inside `metadata`, the field is `metadata`. An escaped surrogate without its pair, such as `\ud83d` from a text cut inside an emoji, is read as `U+FFFD`.
- **Content-Type**: Parameters such as `charset` have no effect. Text in another encoding is refused by its bytes.
- **Query parameters**: A query parameter with the name of a body field returns 400 with `<field> must be sent in the JSON body`, even with an empty value. The name must be spelled as listed, and other query parameters are ignored.

#### Variant B: Multipart Form Upload

- **Content-Type**: `multipart/form-data`
- **Body Limit**: Bounded by [`MAX_UPLOAD_BYTES`](configuration.md#environment-variables)

Form fields:

| Field | Type | Required | Description |
|---|---|---|---|
| `collection` | string | no | Collection label with the same scope, default and validation rules as JSON ingestion |
| `doc_type` | string | no | Document category label. Defaults to `"document"` if omitted |
| `document_id` | string | no | Optional document UUID. Malformed non-empty values return 400. See [document identity](#document-identity). |
| `encoding` | string | no | `utf-8` or `windows-1252`, in any case of the letters. See [text encoding](#text-encoding) |
| `file` | file binary | yes | One file, in a format of the [list below](#variant-b-multipart-form-upload) |
| `metadata` | JSON object string | no | JSON ingestion limits and [text rules](#json-body-rules); duplicate top-level keys and trailing data return 400. Stored with `source_file` set to the uploaded filename |

In `metadata`, `source_file` overrides any caller-supplied value, and the resulting object must still fit the 65,536-byte limit. A file name longer than 1,024 bytes, or that is not valid UTF-8, returns 400.

Fields come only from the multipart body, and each field, including `file`, may appear once; a repeated field returns 400. A query parameter named `document_id`, `doc_type`, `collection`, `metadata` or `encoding` returns 400 with `<field> must be sent as a form field`, even with an empty value, and so does a query string that cannot be parsed. Other query parameters are ignored. The check runs before the upload takes a slot, with a service token alone and with a subject.

A repeated `file` returns `file field must be supplied exactly once`, and a missing one `file field is required`. A body that cannot be read as a form returns `request body is not a valid multipart form`, or `Content-Type multipart/form-data requires a boundary parameter` when the header has none.

The file is a PDF, DOCX, DOC, PPTX, XLSX, `.eml`, `.odt` or `.ods` file, or in UTF-8 or BOM-marked UTF-16 an HTML page (`.html`, `.htm`), text (`.txt`, `.md`, `.markdown`) or table (`.csv`, `.tsv`). With text recognition it can also be a [picture of a page](#pictures-of-pages).

Uploads are identified by content:

- **PDF**: A file starting with a PDF header is a PDF. A PDF header later in the first 1,024 bytes identifies a PDF only when the file is not plain text or ends with the PDF end-of-file marker, so text can quote one; a PDF whose header is not at the first byte is identified but cannot be read and returns 422.
- **DOCX, PPTX and DOC**: DOCX packages must contain a main document part or an officeDocument relationship. In a PPTX package, that relationship must lead to a presentation. DOC files must contain a WordDocument entry.
- **Protected files**: A DOCX, XLSX, PPTX, ODT or ODS file that needs a password to open returns 422 (`encrypted`), whatever its extension is. A protected DOC file with a matching or unknown extension returns the same code.
- **Plain text**: Requires valid UTF-8 without NUL in an 8 KiB sample, or a UTF-16 BOM. Decoding then checks the rest of the file.
- **HTML pages**: A file with the extension `.html` or `.htm` is text, so the checks for plain text apply and `file_type` is `text`. [HTML pages](#html-pages) says how the text of a page is read.
- **Tables**: A file with the extension `.csv` or `.tsv` is checked like plain text and then read as a [table](#csv-and-tsv-files). Its `file_type` is `csv`.
- **Workbooks**: The tables of an `.xlsx` file are [read from its sheets](#excel-workbooks). Its `file_type` is `xlsx`, and the answer has `hidden` next to `document_id` and `status`. An `.ods` file is read the same way, as [OpenDocument](#opendocument-files), and has `file_type` `ods` and the same answer.
- **OpenDocument texts**: A package whose `mimetype` part names a text of OpenDocument, or a template of one, is an `.odt` file. Its `file_type` is `odt`.
- **Pictures**: A file that starts as a PNG, JPEG or TIFF file is a [picture of a page](#pictures-of-pages), whatever its name is. Its `file_type` is `png`, `jpeg` or `tiff`.
- **Messages**: A file with the extension `.eml` whose content is no other known format is read as an [e-mail message](#e-mail-messages). Its `file_type` is `eml`, and the answer has `attachments` next to `document_id` and `status`.
- **Extensions**: Known extensions must match the detected format; mismatches return 415. Files with no extension or an unknown extension use the detected format. Unidentifiable content returns 415.
- **Coded files**: A file that starts with `{\rtf` (RTF) or `%!PS` (PostScript) returns 415 (`unsupported_type`) under any name, also as `.doc`, and not `type_mismatch`. A byte order mark, blank lines and the first lines of a print job before the signature do not hide it; a text that mentions it later is text. The message names the format and what to do, and nothing is stored.
- **Refused names**: A file named `.mht`, `.mhtml`, `.mbox`, `.xls`, `.fodt` or `.fods` returns the same 415 when its content is text or not known. A PDF or Office file with such a name, such as an Excel workbook exported as `.xls`, is read as what it is.
- **Other unknown extensions**: Such a file is stored as text, character by character, with everything that is coded in it, such as the pictures of a notebook (`.ipynb`).

Every upload format enforces the 1,000,000-byte decoded-text limit. Plain text is decoded in process: extraction strips a UTF-8 BOM, decodes BOM-marked UTF-16, refuses UTF-8 that is invalid, removes NUL and trims surrounding whitespace in a single pass that keeps at most 1,000,000 bytes regardless of upload size; longer text is refused with `too_large`, and a file with only white space with `no_text`. A DOCX or ODT file, and a PDF read without OCR, needs at least 10 bytes of text. PDF, DOCX, DOC, PPTX, XLSX, EML, ODT and ODS extraction uses an isolated process.

A text file with a byte that is not valid UTF-8, at any position and also when the file ends inside a letter, returns 415 `unsupported_type` before anything is stored. The message gives the offset of the first such byte, counted from 0 at the start of the file with a byte order mark included, and never repeats text of the file.

A letter of several bytes is valid wherever the reading of the file splits it. When the text is already too large before that byte, the answer is `too_large`. In BOM-marked UTF-16, an unpaired surrogate or an odd last byte is still read as U+FFFD.

If the file is in Windows-1252, name it as its [text encoding](#text-encoding). Otherwise convert the file and upload it again, for example `iconv -f ISO-8859-2 -t UTF-8 page.txt > page-utf8.txt`, naming the file's own encoding after `-f`. Or save it as UTF-16 with a byte order mark.

Before this check covered the whole file, a file whose first wrong byte lay past its first 8 KiB was accepted, and each wrong letter was stored as U+FFFD (`�`). To list the documents of that kind, run `SELECT id, file_name FROM documents WHERE file_type = 'text' AND position(chr(65533) IN content) > 0`. A document that really contains U+FFFD is listed too. If an earlier release stored them, [`outdated_extraction=true`](#extraction-version) lists these documents as well, and a [new cut](development.md#new-cut-of-stored-documents-scriptsrecut) leaves them in that list.

Sending the damaged file again returns 415, and its stored document stays. Upload the converted file, or the same file with its [encoding](#text-encoding) named, as a new document, then delete the damaged one with `DELETE /documents/{doc_id}`. A page that declares windows-1252 needs no conversion.

Before coded files were refused, an RTF or PostScript file was stored as text with its control codes. To list the documents of that kind, run `SELECT id, file_name FROM documents WHERE left(content, 5) IN ('{\rtf', chr(4) || '%!PS') OR left(content, 4) = '%!PS' OR left(content, 9) = chr(27) || '%-12345X'`. They stay until you delete them with `DELETE /documents/{doc_id}`. Upload the text of the file again in a form that is read.

Outside the [mixed OCR](#mixed-pdf-ocr) and [layout](#pdf-layout-analysis) modes, plain-text PDF extraction (`PDF_LAYOUT_MODE=plain`) derives word and line breaks from text positions and does not reconstruct table structure or guarantee reading order in complex layouts. It includes the text of forms that a page draws and skips images, including inline images. A page that cannot be interpreted fails the whole upload with `unparseable`. Text in composite fonts without a Unicode map or a Unicode-based predefined encoding cannot be decoded and is left out; when that is all the text of a page, the server logs a warning with the number of such pages.

DOCX uploads use the deployment's [story selection](#docx-story-selection). See [Word binary extraction](#word-binary-extraction) for `.doc` support.

Multipart uploads follow the same [document identity rules](#document-identity), using extracted text or a PDF source identity in [image-only](#image-only-pdf-ocr) or [mixed](#mixed-pdf-ocr) OCR mode. A configured source store must accept the original file before a new document is accepted. In collection mode, the service can resolve an explicit UUID or a shared match before uploading a source.

Each source PUT uses a unique object key. Cleanup uses best-effort deletion for objects confirmed unused and retains objects when ownership is uncertain. The response is sent before that cleanup, with `Connection: close`. With the [source upload journal](deployment.md#source-upload-journal), an upload that acceptance never adopts is reclaimed later instead of being retained.

Error Status Codes:

| Status | Error Category | Condition |
|---|---|---|
| `400 Bad Request` | `validation` | Missing, repeated or unreadable `file`; repeated form field; form-field name in query or unparseable query; invalid label, metadata or `document_id` |
| `401 Unauthorized` | `unauthorized` | Missing or invalid `X-Service-Token` header |
| `403 Forbidden` | `forbidden` | Grants mode denies the principal (`access denied`) |
| `404 Not Found` | `not_found` | In grants mode, `document_id` names no document the principal can address, including an unused UUID (`document not found`) |
| `408 Request Timeout` | `timeout` | The body is not complete within `HTTP_READ_TIMEOUT` |
| `409 Conflict` | `conflict` | `document_id` exists with different extracted text, OCR input or collection, is [reserved](#id-only-deletion-across-activation), or a [mixed PDF retry](#mixed-pdf-ocr) needs its existing UUID or result expiry |
| `413 Payload Too Large` | `validation` | Upload exceeds `MAX_UPLOAD_BYTES` |
| `415 Unsupported Media Type` | `extraction` | Extension and content disagree, or content has no supported type |
| `422 Unprocessable Entity` | `extraction` | File parsing failed, timed out or exceeded the [extraction limits](architecture.md#extraction-boundaries) (see codes below) |
| `503 Service Unavailable` | `busy` | No [upload slot](deployment.md#concurrency-limits) is free for the caller within `EXTRACT_QUEUE_TIMEOUT`: `too many concurrent uploads`, with `Retry-After: 5` |
| `503 Service Unavailable` | `extraction` | Extraction child cannot start or set its memory limit, or a stored mixed PDF needs OCR that is off (not in grants mode): `document extraction is unavailable` |
| `503 Service Unavailable` | `storage` | Source upload failed or journal reclamation claimed the upload before acceptance (`Retry-After: 30`; messages below) |
| `503 Service Unavailable` | `queue` | See [queue admission and retries](#queue-admission-and-retries) |
| `503 Service Unavailable` | `frozen` | Writers are paused; see [writer pause](#writer-pause) |
| `503 Service Unavailable` | `unavailable` | Document lookup or atomic acceptance failed |

`503` `storage` returns `source file storage is unavailable` when the source upload fails, or `source file upload expired before acceptance; retry the upload` when journal reclamation claimed the upload first.

Content verification and extraction error codes:

| Code | Status | Fixed message |
|---|---|---|
| `encrypted` | 422 | `encrypted documents are not supported` |
| `invalid_table` | 422 | Not fixed: why a [table](#csv-and-tsv-files) or [workbook](#excel-workbooks) cannot be read, with the line of the file or the sheet and row |
| `no_text` | 422 | `document contains no readable text` |
| `ocr_page_limit` | 422 | `scanned document has too many pages, or its number of pages cannot be read`; for a [TIFF file](#pictures-of-pages) with several pages, advice to save it as PDF |
| `timeout` | 422 | `document extraction exceeded the time limit` |
| `too_large` | 422 | `extracted text exceeds the size limit`; for a [picture](#pictures-of-pages), the limit of pixels or of bytes that it breaks |
| `type_mismatch` | 415 | `file extension does not match its content` |
| `unavailable` | 503 | `document extraction is unavailable` |
| `unparseable` | 422 | `document could not be parsed`; for a [picture](#pictures-of-pages), that its header cannot be read |
| `unsupported_type` | 415 | Not fixed: the accepted formats, what to do with a coded file or a refused name, where a text is not valid UTF-8, `file is empty`, or a [picture](#pictures-of-pages) that is not read |
| `unsupported_version` | 422 | `document version is not supported` |

With OCR disabled, a PDF without a readable text layer returns 422 with `{"error":"extraction","message":"document contains no readable text","code":"no_text"}`.

Example:

```sh
curl -X POST localhost:8081/ingest \
  -H "X-Service-Token: dev-token" \
  -F "file=@technical_paper.pdf" \
  -F "doc_type=research" \
  -F 'metadata={"author":"research-team"}'
```

#### HTML pages

Upload a page as it was saved, with the extension `.html` or `.htm`. Quarry does not fetch pages and does not run scripts. It cleans the page in the same way for every upload, over HTTP, in the Go client and through MCP, so one page gives one text.

- **Kept:** the title, headings, paragraphs, lists (ordered lists with their numbers), table cells (cells apart, rows as paragraphs), the text of links without their addresses, captions and code.
- **Left out:** `script` and `style` elements, comments, the doctype and XML declarations, the markup itself, attributes (also the `alt` text of images), and, in a page that starts with a doctype or an `html` element, hidden controls such as menus that carry `hidden` or `display:none`. [Architecture](architecture.md#html-stripping-and-text-normalization) lists the rules.
- **Stays in the text:** menus, headers, footers, side bars and cookie notices that the page shows. Quarry cannot tell them from content, and a wrong guess would remove content. Other hidden text, such as a closed answer or tab, stays too.
- **Size:** the 1,000,000-byte limit counts the markup of the page, not only its text, so a page with much markup can be refused with `too_large`. A page with deep nesting, many unclosed tags or many entities is read in time linear in its size, and an unclosed `script`, `style` or comment stays as text.

The encoding of a page is read as for any text, with one addition. A page that declares `windows-1252` or `ISO-8859-1` (also `latin1`, `cp1252` and the other usual names) in the first `meta` element that names an encoding, or without one in its XML declaration, is decoded as windows-1252, if its bytes are not valid UTF-8. The declaration must end within the first 1,024 bytes, and one in a comment does not count. A byte order mark decides before a declaration, and a page whose bytes are valid UTF-8 is read as UTF-8 whatever it declares.

A page that declares another encoding, such as `shift_jis`, is read as UTF-8. If a byte is not valid, the 415 message names the declared encoding and the position of that byte. The same answer refuses a page that declares windows-1252 but has a byte that this encoding does not define (0x81, 0x8D, 0x8F, 0x90, 0x9D), since its declaration is wrong. Files with other extensions ignore any declaration.

#### DOCX story selection

The service extracts selected stories from transitional and strict Open XML documents. Body extraction includes text boxes. The parser follows internal relationships to related stories, including renamed notes. For older packages without a main-part relationship table, it also recognizes conventional notes alongside `word/document.xml`.

Text, tables, equations and scripts are extracted with these rules:

- **Paragraphs and tables**: Paragraphs are separated by a blank line and line breaks within a paragraph by a newline. Cells of one table row are separated by tabs, and each row starts a new paragraph; an empty cell adds nothing to its row. Paragraphs within a cell, nested tables and text boxes keep their own paragraphs. Positional tabs become tab characters.
- **Numbers of headings and lists**: The automatic number of a paragraph comes before its text with a space, as in `2. Liability` or `Section 1.02 Reading`. It is counted as Word does, also when it comes from a style. Decimal, letter and Roman numbers are written, but no bullets. A paragraph without text counts, and its number is written only when its table cell holds nothing else. DOC files are read without these numbers.
- **What counts together**: The body, the footnotes, the endnotes, the comments and each text box count their lists on their own. Footers continue the numbers of the headers that are read. Paragraphs removed by a tracked deletion or hidden together with their mark do not count.
- **Numbers left out**: A paragraph has no number in the text when its format is another one, its definition is missing or damaged, or its number is longer than the 31 characters that Word allows. A document is extracted without numbers when its numbering part cannot be read or leaves too little of the [XML limit](architecture.md#extraction-boundaries) for the text, or when only the numbers make its text too long.
- **Symbols**: A character inserted from the Symbol or Wingdings font becomes its Unicode character, so `5 μg` and `≤ 7` keep their sign. A symbol without a known character, such as one of another symbol font, becomes `�`.
- **Text typed in the Symbol or Wingdings font**: Basic letters, digits and signs, and the private characters U+F000 to U+F0FF, follow the same table, so the letter `m` in the Symbol font becomes `μ`. The font comes from the run, its character style, its paragraph style and the document defaults. Text stays as stored in any other font, in equations, and when the font is not certain, such as one from a theme or a table style.
- **Letters above U+007F in these fonts**: Any other character stays as stored, because some programs store the sign itself, such as `×`. A file that stores the code of a sign as such a letter therefore keeps the letter: `£` where the Symbol font shows `≤`, or `ü` where Wingdings shows `✓`.
- **Hidden text**: Text with the format Hidden is left out, also when a paragraph style, a character style or the document defaults set it, together with notes and comments whose reference is hidden. A hidden paragraph mark still ends its paragraph. The format is not read from table styles, nor from any style when the style sheet cannot be read.
- **Phonetic guides**: The word is kept and its reading, such as furigana, is left out.
- **Equations**: Extracted as linear text in document order: `/` separates a numerator from its denominator, `^` and `_` introduce superscripts and subscripts, `√` precedes a radicand and any degree, as in `√_3 27`, and delimiters and n-ary operators keep their characters. Parts with more than one term get parentheses, as in `x=(-b±√(b^2-4ac))/(2a)`, and so does a fraction after `÷`: `6÷(1/2)`. One term has none: `1/2`, `10^-6`. Spaces separate matrix cells, and `; ` matrix and equation-array rows.
- **Equation limits**: An argument that has no text, is hidden or was removed by a tracked deletion adds nothing. A space separates a part from text that would continue it, as in `1 1/2`, `x^k a`, `1/2 √3`, `sin x dx` and `lim n→∞ a`; `H_2O` has none. Accents, bars and other formatting are lost. Letters typed together count as one word, so `1/ab` stays, and a grouping Word does not show, as in `sin x+1`, gets no parentheses.
- **Primes and degree signs in equations**: A superscript that holds only primes, a degree sign or a ring, the degree sign of LaTeX, is written without `^`, as in `f′(x)`, `20°C` and `90∘`.
- **Superscripts and subscripts**: Formatting set on a run uses the same marks. A superscript that starts with a digit or sign is preceded by `^` when it directly follows other text, so 10 with a raised 2 reads `10^2`, a note mark after 1998 reads `1998^1` and a raised -19 reads `10^-19`. Such a subscript is preceded by `_` only after a digit.
- **Scripts without marks**: Subscripts after letters and scripts that start with a letter keep their written form, as in `H2O`, `1st` and `2e`. Digits on either side of a script stay apart. Alignment inherited from a style and raised or lowered text are not read.

Story selection, tracked changes and output order follow these rules:

- **Headers, footers and comments**: Headers and footers come from section references, with each shared part included once in order of first reference per story type. Comment selection follows live anchors in the body, section headers and footers, and referenced notes, even when their prose is excluded. Comment authors, initials, dates and IDs are excluded; enable comments only when annotations are intended for indexing.
- **Tracked changes and markup**: Tracked deletions, moved-from content and notes referenced only by deleted text are skipped. Unknown ignorable markup contributes content only when its children are marked for processing; an element or selected branch requiring an unsupported namespace fails the upload. Deleted and moved-away paragraph marks join adjacent paragraphs through content controls and wrappers, but not across a table, table cell, text box, note or comment boundary.
- **Output order and labels**: Output groups body, footnotes, endnotes, headers, footers and comments in that order. Each readable header, footer and comment has its own text block labeled `[DOCX header]`, `[DOCX footer]` or `[DOCX comment]`.

An absent optional story is skipped. An unsafe or conflicting relationship, a missing target part, an unresolved reference to a selected comment or malformed XML fails extraction before the document is accepted.

Changes to [`DOCX_STORIES`](configuration.md#environment-variables) apply to new uploads. To reprocess an existing document, follow the [re-upload rule](#document-identity).

#### Word binary extraction

`.doc` extraction supports the Word 97–2003 format and its Word 2007 binary revision. Word 6/95 binaries return 422 (`unsupported_version`) and encrypted documents return 422 (`encrypted`); the API accepts no decryption password. Files that macOS writes with an allocation table of up to 108 sectors that omits the last sectors are read; any other file whose text or directory leaves the table returns 422.

Extraction rules for `.doc` uploads:

- **Stories**: By default, extraction returns body text. Optional stories selected through [`DOC_STORIES`](configuration.md#environment-variables) appear in labeled sections after the body; empty stories are omitted, repeated headers and footers appear once per section label, and comments require explicit opt-in. Selecting stories requires a recognized document version and consistent story indexes, so a document accepted with the default profile can return 422.
- **Exclusions and budget**: All selected text and section headings share the extraction limit. Separator stories, text boxes, comment author metadata, field instructions and the marks of content controls are omitted; the text of a content control is kept.
- **Paragraphs and tables**: Paragraph marks and page or section breaks become a blank line, and consecutive empty paragraphs yield one. Line breaks become newlines. Table cell and row-end marks become tabs because the text does not distinguish a row end from an empty cell, so table rows share one paragraph.
- **Tracked changes**: Text removed by a tracked deletion or moved away is skipped, as are notes and comments whose reference was deleted; inserted text is kept. A deleted paragraph mark, section break or page break joins two paragraphs except where the next mark ends a table cell, and a deleted table row leaves its tabs. When the first cell of a table holds several paragraphs, the text before the table still joins it.
- **Scripts and character properties**: Character superscript and subscript formatting uses the marks of [DOCX extraction](#docx-story-selection) (`10^2`), and symbols and hidden text follow its rules. Text in a symbol font stays as stored where a fast save stored formatting with it. Alignment from a character style, formatting, hidden text and deletions stored by fast saves, and raised or lowered text are not read. When character properties cannot be read, the text is extracted as written, including deleted and hidden text.

Changes to `DOC_STORIES` apply to new uploads, and an upload whose text is unchanged follows the ordinary identity rules. To reprocess an existing document, follow the [re-upload rule](#document-identity). For uploads that omit `document_id`, see [document identity](#document-identity).

#### PowerPoint files

A `.pptx` file, transitional or strict, is stored as the text of its slides in the order of the presentation.

- **Order in a slide**: The title comes first, then every other shape in the order of the file, with the shapes of a group in their place. This is the navigation order of the file. It can differ from the order that the slide shows, and Quarry does not sort shapes by position.
- **Speaker notes are read and become searchable.** They follow the text of their slide under the label `[Notes]`. Remove them before the upload if readers of the collection must not see them.
- **Slide numbers**: Each hit names its slides in `pages`, for example `[7, 8]`. The number is the position of the slide in the file. Hidden slides and slides without text are not read but keep their number.
- **Chunks**: Whole slides share a chunk up to about 200 tokens, or up to `CHUNK_TOKEN_SIZE` if that is smaller. Such chunks do not overlap. A larger slide has a chunk of its own, and only one that exceeds `CHUNK_TOKEN_SIZE` is cut, with the usual overlap.
- **Charts** follow the text of their slide: the titles, the names of the series, and one row for each category with the stored values. Percentages are written as `29%`, dates as `2024-01-01` and a missing value before others as `|`. Higher levels of categories, such as years above quarters, have lines of their own. The newer chart types of Office 2016, such as waterfall and treemap, are not read.
- **SmartArt** follows as the text of its shapes, without sample texts.
- **Tables, equations and scripts** follow the rules of [DOCX extraction](#docx-story-selection). The text of merged cells is written once.
- **List numbers** are written when they are set on the paragraph itself, in Arabic or Roman numbers or letters, as in `2.` or `b)`. Numbers that come from a layout, circled numbers and bullets are not written.
- **Symbols**: Private characters that a run shows in the Symbol or Wingdings font become their Unicode character, as in DOCX files.
- **Left out of the text**: Hidden slides with their notes, hidden shapes, footers, dates and slide numbers, comments, alternative texts, pictures and embedded files. Text that stands only in a layout or master, such as "Click to add title" or a closing slide that is part of the template, is not read. An original file that the service keeps still has all of them.
- **Refused**: A presentation without readable text, for example one of pictures, returns 422 (`no_text`), and a protected one `encrypted`. The kinds `.ppt`, `.pptm`, `.ppsx`, `.ppsm`, `.potx` and `.potm` return 415. [Architecture](architecture.md#extraction-boundaries) lists the limits.

#### Text encoding

Plain text, Markdown, CSV and TSV files are read as UTF-8, or as UTF-16 if they start with its byte order mark. The form field `encoding=windows-1252` reads such a file in Windows-1252 instead, the usual encoding of older Western European programs:

```sh
curl -X POST localhost:8081/ingest \
  -H "X-Service-Token: dev-token" \
  -F "file=@prices.csv" \
  -F "encoding=windows-1252"
```

- **The service never guesses.** It believes the name, also for a file that is valid UTF-8. A wrong name stores wrong letters, such as `Ã¶` for `ö`. `utf-8` is the same as no name.
- **Refused**: a byte without a meaning in Windows-1252 returns 415 with its offset, and so does a file with a byte order mark. Another name returns 400, and so does the field for any other type of file. An [HTML page](#html-pages) declares its encoding itself.
- **Stored text** is UTF-8 in any case. The same text in two encodings counts as the same content.

A `charset` in the `Content-Type` of the file part has no effect.

#### CSV and TSV files

A `.csv` or `.tsv` file is read row by row. Every chunk holds whole rows with the name of its column in front of every cell, as in `Article: A17 | Net price: 16.50`. A question about a value in a row, such as "What is the net price of valve A17?", finds both.

**Totals are not reliable.** A search returns some rows of a table, not all. Do not trust an answer that adds up, counts or compares over a whole table; use a spreadsheet or a database for that. Each chunk names its rows in `table_rows`, for example `{"first": 41, "last": 80, "total": 300}`, so a program can tell that rows are missing. It cannot tell that all are there: the numbers describe the stored chunk, and the `text` of an answer is [often shorter](#scored-chunks).

**The answer says that rows are missing.** While the model sees only a part of a table, the prompt ends with the numbers, such as `The excerpts show only 47 of the 137 rows of this file.`, and asks the model to begin its answer with a sentence that says so.

- A total behind that sentence covers only the rows shown, and a model can leave the sentence out. In a test with 100 questions about totals, averages, counts and largest values, 1 answer of a small model gave a number without the sentence, instead of 78 before this change of the prompt. In 9 of 250 answers the model also repeated the request for the sentence. So the advice above stays.
- The sentence can also stand in front of an answer about a single value.
- If the sentence has a marker, its citation mostly has `verified: false`, because the numbers come from the prompt and not from the excerpt.
- A table that is shown whole, or that was stored without row numbers, brings no such sentence.

**Turn on the word search** ([`KEYWORD_SEARCH=on`](configuration.md#word-search)) if you store tables. In a test with 330 questions that named a row and a column, the right row was among the first five chunks for 72 to 73 percent instead of 32 to 43 percent. The questions named the key of the row and the column as written in the file. A question that automatic routing sends to one document is searched there only; see the [limits of the word search](configuration.md#word-search).

- **Separator**: A first line such as `sep=;` names it. Otherwise a `.tsv` file has tabs, and in a `.csv` file it is the comma, semicolon, tab or vertical bar that gives the first 50 records the same number of cells, at least two. A file with none of these characters has one column.
- **Names**: The first record that is not blank holds the names of the columns, also when the file has a title there or no names at all. So remove title and comment lines above the names before the upload; mostly the file is refused because of them. A column without a name is called `column 7`, and a repeated name gets its position, as in `Price (column 5)`.
- **Row numbers** count from 1, without the names. A row that is divided between chunks counts in each of them, and a row without text belongs to the chunk before it. The [document](#get-documents) has their total, to compare it with the file. A table that was stored before the service kept these numbers has none until a [new cut](development.md#new-cut-of-stored-documents-scriptsrecut).
- **Rows**: No row is left out, and each has as many cells as there are names. Otherwise the file is refused with the line of the row, because its cells would stand under the names of other columns. Empty lines are no rows.
- **One table for each file**: A second table below the first is refused too, unless it has as many columns. Then its rows get the names of the first, so give it a file of its own.
- **Quotes**: A cell with the separator, a quote or a line end stands in quotes, and a quote inside is doubled.
- **Encoding**: UTF-8, or UTF-16 with a byte order mark, as for plain text. Spreadsheet programs offer this as "CSV UTF-8" when they save a file. In Western Europe their ordinary CSV is mostly Windows-1252, which has to be named as [text encoding](#text-encoding).
- **Cost**: With the names in front of the cells, a table makes about twice as many chunks and embedding calls as plain text of the same size, and more with long names.
- **Chunks**: Rows do not overlap. Only a row that exceeds `CHUNK_TOKEN_SIZE` is divided, between two cells, and each part starts with the first cell of the row. A name that takes more than a quarter of a chunk is shortened there.
- **Stored text**: The rows with tabs between the cells, whatever the separator of the file was. The same rows in another file therefore count as the same content.
- **Refused with 422** (`invalid_table`): no separator fits or several do, a row has more or fewer cells than there are names, a quote does not end or stands inside a cell without quotes, no row below the names has text, or the file has a NUL character. The message says which line or what to change, and never repeats text of the file.
- **Limits**: A table above the text limit is refused as a whole (`too_large`). The ingestion of one that becomes more than 25,000 chunks fails, so divide the file or raise `CHUNK_TOKEN_SIZE`. With a name in front of every cell it may reach eight times that limit; longer names give `invalid_table`.

#### Excel workbooks

An `.xlsx` file is one document. Every visible sheet is read as tables, whose rows are cut like those of [CSV files](#csv-and-tsv-files). What is said there about totals and the word search holds here too. The name of the sheet and the lines above a table are a chunk of their own in front of its rows, as in `Prices: Spring 2024`.

A question can name the sheet or the title, as in "What is the turnover of Bern in 2023?". The text of a chunk with rows does not have them, but its vector and its words in the [word search](configuration.md#word-search) do. This needs no setting and no more embedding requests. It was measured with 380 public workbooks, two embedding models and 1,384 questions that a program made. The numbers are the mean of both models:

| Questions with the right row among the first five hits | Word search | Before | Now |
|---|---|---:|---:|
| 395 that name the table | off | 36.3% | 53.5% |
| 395 that name the table | on | 54.2% | 79.4% |
| 989 that do not | off | 52.0% | 53.3% |
| 989 that do not | on | 83.8% | 83.9% |

For questions that do not name the table, one model gained 4.7 points without the word search, and the other, `bge-m3`, lost 2.1. The questions that name it began with the name as it stands in the workbook. With only a part of that name, 9.9 points were gained without the word search and 20.5 with it. The search was exact, without the approximate index. Not measured: answers of a model, `.ods` files and [names in vectors](configuration.md#names-in-vectors), which are added first if they are on.

The `score` of a row changes with its vector, so check `MIN_RELEVANCE_SCORE` and `LOCAL_RETRIEVAL_THRESHOLD` with some of your questions.

Workbooks that an earlier release stored are found as before until a [new cut](deployment.md#workbooks-stored-before-0250).

- **Values**: A formula counts with the result that is stored in the file. A formula without one refuses the file; open and save it in a spreadsheet program once. Dates become `2024-03-01`, durations `36:00:00`, and percentages keep their sign. Other numbers stand as stored, with at most 15 digits, so currency signs, units and rounding of the display are missing.
- **Stale results**: Some programs store 0 for each formula and mark the file to be calculated when it is opened. A file with this mark and a formula is refused too, even if its results are right. Opening and saving it once helps here as well.
- **Names**: The first row that fills at least half of the columns holds the names. Names in several rows are joined, as in `Schools / Pupils`.
- **Merged cells**: Each row of the area gets its value.
- **Several tables on a sheet**: An empty row ends a table only if a row of names and a row with a number follow. The next one is called `Prices (2)`. Two tables next to each other become one.
- **Hidden parts**: Hidden sheets are left out of the text. Hidden rows and columns are read, so delete those that nobody may find before the upload. An original file that the service keeps still has all hidden sheets. The answer to the upload counts all three, for example `"hidden": {"sheets": 1, "rows": 0, "columns": 2}`.
- **What counts as hidden**: rows and columns that the file marks as hidden, or whose height or width is 0. A value that cannot be seen for another reason, such as its color, is read and not counted.
- **Values under a wrong name**: Some layouts are not recognized. Every value stays in the stored text, but one that becomes the name of an otherwise empty column is in no chunk, so no search finds it. Look at the stored text if a sheet has one of them:
  - A list without names gets its first row as names.
  - A later table on a sheet stays part of the one above it if its names are numbers other than years, or if a line of two cells or a row of units stands directly around them.
  - A line of two texts or of sums directly above the names, such as `Author: | Anna`, becomes part of them.
  - Directly below merged names, marks such as `x` or `n/a`, numbers stored as text, and a first row of values that are all between 1900 and 2100 become part of the names.
  - A single name above the second column becomes a title. So can the names of a table with many columns without a name.
- **Zeros**: Leading zeros of a format are kept only if it consists of zeros, as `00000`. `000-00-0000` loses them.
- **Row numbers** count through all tables of the workbook, in their order, so they are not those of a sheet. A hit has them and its document.
- **The sheet of a hit** and the titles of its table are in `table_heading`, as in `2023: Shops`. The field is absent if the table has neither, for the chunk that holds only them, and for workbooks from before 0.25.0 until a [new cut](deployment.md#workbooks-stored-before-0250). The answering model does not get it.
- **All tables of a workbook** can be found in the [stored text](#get-documentsdoc_idtext), if the operator allows its download. Read it as CSV with tabs. A record whose first cell starts with a form feed has the name of the sheet and the titles, or `Prices (2)` for a second table. The next record has the names of the columns, and each one after it counts as a row, up to the next form feed.
- **Not read**: charts, pictures, comments and links. Macro workbooks (`.xlsm`) and files in the formats of `.xls` and `.xlsb` return 415, so save them as `.xlsx`. A workbook of OpenDocument (`.ods`) needs no conversion: see [OpenDocument files](#opendocument-files).

A file is refused if it has more than 1,000,000 bytes of text, 1,000 sheets or 5,000 tables, two sheets with the same name, no value on a visible sheet, or a password. Unpacked, a sheet can have 16 MiB and the workbook 50 MiB. Formats of empty cells count there, so clear them if a sheet with little text is too large. The ingestion of a file that becomes more than 25,000 chunks fails, as for CSV files.

A refusal because of one sheet names it, counted among the visible ones, and mostly the row. It never repeats a value.

#### OpenDocument files

An `.odt` file is read as a text and an `.ods` file as a workbook, one document each. The stored text and the cut are those of a Word file and of an Excel workbook, so what is said about [rows, totals and the word search](#excel-workbooks) holds for `.ods` too. A template is read like the file that it makes, over HTTP also with the name `.ott` or `.ots`. Single-file XML (`.fodt`, `.fods`), presentations, drawings and the files of OpenOffice 1 return 415.

- **Texts**: Paragraphs, headings, lists and tables, with a tab between the cells of a row, as in a [Word file](#docx-story-selection). Footnotes and endnotes follow the body. Text in frames and shapes comes before the paragraph that holds it. A row or a cell that the file repeats is stored once.
- **Raised and lowered text** of an `.odt` file is marked as in a [Word file](#docx-story-selection), as in `10^2`.
- **Numbers of headings and lists** come from the list styles and the numbering of the headings in the file, as `1.`, `1.2`, `a)` or `iv.`. A bullet, an unknown format or a level without a number has none. After z the letters go on with aa, bb, where LibreOffice shows aa, ab.
- **Numbers that differ**: A list that goes on after another of its style continues the newest one. A number that a file builds from its own text, such as `1-1`, appears as `1.1`.
- **Left out of texts**: Headers and footers, comments, the deleted text of tracked changes, pictures, formulas, charts, embedded objects and the phonetic guide of a word. Text that a style or the file marks as hidden is left out, also a section that its condition hides. A condition that the file does not mark is not evaluated.
- **Values of workbooks**: A cell keeps its value in the form of an `.xlsx` file: a number with at most 15 digits, a currency without its sign, a share with its percent sign, a day as `2026-03-24`, a time as `13:45:00` and a truth as `TRUE` or `FALSE`. Signs that only the format of a text adds are missing. Formulas are never calculated.
- **Shown text of workbooks**: A cell without a usable value keeps the text that the program shows, or else what the file stores. The error of a formula stays, also where the file saves it as 0, and so do zeros in front of a whole number, as in `01067`.
- **Names, merged cells and tables** follow the rules of [Excel workbooks](#excel-workbooks). The values that a merged area covers are left out.
- **Hidden parts** of a workbook are counted in `hidden` as for Excel. A sheet that the file does not show is left out. Rows and columns that the file marks as hidden or filtered, or whose height or width is 0, are read. The saved values of another file that a sheet has are no sheet.
- **Left out of workbooks**: Charts, pictures, shapes, comments, named ranges, lists of valid values and links.
- **Limits**: As for [Excel workbooks](#excel-workbooks), with all sheets in one part: unpacked, a workbook can have 48 MiB and a text 16 MiB. A cell, a row or a space that the file repeats counts with every repetition toward the text limit, and an empty repetition costs nothing.
- **Protected files** return 422 (`encrypted`). A file whose content is another known format, such as a text named `.ods`, returns 415 (`type_mismatch`), as for `.docx` and `.xlsx`, and a damaged package 415 (`unsupported_type`).

#### E-mail messages

An `.eml` file is one document. Its text has the lines `Subject`, `From`, `To`, `Cc` and `Date`, then the text of the message, and at the end the names of the attached files. Only the name of the file tells a message from other text: without `.eml` it is stored as plain text, with all of its headers and coded files.

- **Addresses can be found**: The names and addresses of the sender and of all recipients are in the text and its embeddings, so a search or an answer can show them. Bcc and all other headers are left out of the text.
- **Text**: The plain text of the message, or its HTML page if there is no plain one, read like [other pages](#html-pages). Quoted answers stay, without the `>` in front; before a number, as in `>10 pieces`, the sign stays. If the plain text only says that the message needs a program for HTML, only that sentence is stored.
- **Attached files are not read.** The answer names each one, for example `"attachments": [{"name": "prices.pdf", "type": "application/pdf", "size": 48213}]`, and has an empty list if there is none. The list is not stored: if you need it again, upload the same message again, which returns the stored document. The sender chooses name and type, so use a name only after a check of your own.
- **Attached messages** count as files. One without a file name is named by its subject. The digest of a mailing list consists of them, so only their subjects are stored.
- **Encrypted messages** return 422 (`encrypted`). If a readable text comes first, it is stored, and the encrypted part is listed as a file. A message that S/MIME signs as one block (`smime.p7m`) is stored without its text.
- **Damaged messages**: A missing end is accepted. A message whose parts cannot be told apart, or that exceeds the [limits](architecture.md#extraction-boundaries), returns 422 (`unparseable`, or `too_large` for its text).
- **Wrong letters**: UTF-7 and ISO-2022-KR are not read, and a text that names no character set and is not UTF-8 is read as Windows-1252. Files in uuencode inside a text stay there as code.
- **Not read**: Outlook files (`.msg`) and mailboxes.

This script uploads a message, and then each file with a name that it carries as a document of its own. Set `QUARRY_SERVICE_TOKEN`, and `QUARRY_ADDRESS` if the service is not at `localhost:8081`; the script uses HTTP without encryption. The service refuses formats that it does not read, such as pictures, and the script prints why. It leaves out attached messages and the files in them.

The metadata of the files has the ID of the message, so a [metadata filter](#metadata-filters) finds them. A file that is already stored [keeps its document and metadata](#document-identity). One that several messages carry is therefore found only under the first.

```python
# upload_message.py: python3 upload_message.py message.eml
import http.client, json, os, sys, uuid
from email import message_from_bytes, policy


def upload(name, data, metadata):
    mark = uuid.uuid4().hex
    name = "".join(c if c.isprintable() and c not in '"\\/' else "_" for c in name)
    head = (
        f'--{mark}\r\nContent-Disposition: form-data; name="metadata"\r\n\r\n{json.dumps(metadata)}\r\n'
        f'--{mark}\r\nContent-Disposition: form-data; name="file"; filename="{name}"\r\n\r\n'
    )
    body = head.encode() + data + f"\r\n--{mark}--\r\n".encode()
    service = http.client.HTTPConnection(os.environ.get("QUARRY_ADDRESS", "localhost:8081"))
    service.request("POST", "/ingest", body, {
        "Content-Type": f"multipart/form-data; boundary={mark}",
        "X-Service-Token": os.environ["QUARRY_SERVICE_TOKEN"],
    })
    answer = service.getresponse()
    result = json.loads(answer.read())
    print(answer.status, name, result.get("document_id") or result.get("message"))
    return result.get("document_id")


def files(part):
    if part.get_content_maintype() == "multipart":
        for inner in part.iter_parts():
            yield from files(inner)
    elif part.get_filename() and not part.is_multipart():
        yield part


with open(sys.argv[1], "rb") as file:
    message = file.read()
document_id = upload(os.path.basename(sys.argv[1]), message, {})
if not document_id:
    sys.exit(1)
for part in files(message_from_bytes(message, policy=policy.default)):
    upload(part.get_filename(), part.get_payload(decode=True), {"message_document_id": document_id})
```

#### Image-only PDF OCR

With [OCR enabled](configuration.md#environment-variables), a PDF whose parser returns `no_text` (fewer than 10 bytes of embedded text after trimming whitespace) qualifies for OCR. Newly accepted OCR jobs return HTTP 202 `processing` after the file is saved, for Amazon Textract to S3 and for [Tika](#scans-with-tika) to PostgreSQL. When it cannot be stored there, the API returns 503 `storage` or, for PostgreSQL, `unavailable`.

PDFs with at least 10 bytes of trimmed embedded text, including partly scanned documents, are ingested from that text without OCR. PostgreSQL initially stores empty content and `text_source = 'ocr_pending'`. The original PDF bytes determine content identity even after text detection.

During ingestion, Textract text detection runs against that original while the job lease is renewed. All result pages are read; detected lines are ordered by page, then top and left position, and joined with newlines. The detected content and preview are saved with `text_source = 'ocr'` before chunking, embedding and indexing.

A retry uses saved text when available, and retries before persistence reuse the detection request for that S3 object. A requeued failed document reuses the same original and request, so a failed detection can return the same result. To request a new detection, upload the file with a new `document_id`, then delete the failed document, which also deletes its stored original. Empty results fail ingestion with `last_error = 'no_text'`; partial or failed detection and document or decoded-text limit errors also fail ingestion. Poll [document status](#get-documentsdoc_id) for the outcome. Provider limits, permissions and billing are described in [deployment](deployment.md#optional-pdf-ocr).

#### Scans with Tika

With [`OCR_PROVIDER=tika`](configuration.md#environment-variables), an Apache Tika 4 server reads image-only PDFs and [pictures of pages](#pictures-of-pages). [Deployment](deployment.md#scans-with-tika) describes its limits, languages and an example.

- **Upload**: A scan with more than `OCR_MAX_PAGES` pages, or whose number of pages cannot be read, returns 422 `ocr_page_limit`.
- **File**: PostgreSQL keeps the file until the text is stored, the document fails or its deletion begins. With `S3_BUCKET`, the original is also stored there, as for every other upload.
- **Text**: The text of the pages is stored with `text_source = 'ocr'`. Bookmarks and attached files are left out.
- **Pages**: Each hit names its pages in `pages`, for example `[7, 8]`. A page without text keeps its number. A scan of one page has no `pages`.
- **Chunks**: Whole pages share a chunk by the rules for [slides](#powerpoint-files).
- **Incomplete answers**: Quarry stores no text when Tika reports an error in the file, returns another number of pages or runs out of time.
- **Attempts**: After an error in the file, the document fails at once. [Other failures](architecture.md#scans-that-tika-cannot-read-now) allow two counted attempts. If Tika names pages, `last_error` lists those without text.
- **Another try**: Upload the same file again, with the `document_id` if there is one. This stores the file again and requeues the failed document.

#### Pictures of pages

With `OCR_PROVIDER=tika` or `textract`, a `.png`, `.jpg`, `.jpeg`, `.tif` or `.tiff` file is a scan of one page. It waits, is read, retried and deleted like a [scanned PDF](#scans-with-tika), and `text_source` is `ocr`. HEIC and WebP return 415.

- **Content**: The first bytes decide, not the name. A picture named `.pdf`, a PDF named `.png` or a JPEG named `.png` returns 415 `type_mismatch`.
- **Without a provider**: 415 `unsupported_type`. The message names `OCR_PROVIDER` if text recognition would take the picture.
- **Header**: The service reads the size and the number of pages from the header and never decodes a picture. A header that is cut off, or has no size, returns 422 `unparseable`.
- **Limits**: They are checked before the queue and store nothing. A picture has at most 50,000,000 pixels and 10,000 on one side, otherwise 422 `too_large`. The same limits hold for the tiles of a TIFF file; a tile with a tag that is not one number, or with a size of 0, returns 422 `unparseable`. With Textract, a PNG or JPEG file has at most 10 MB, otherwise 422 `too_large`.
- **Formats**: With text recognition on, the list of accepted formats in a 415 names the pictures.
- **Pages**: A picture is one page. A TIFF file with several directories returns 422 `ocr_page_limit`, because Tika joins such pages without a border. Save it as PDF. A BigTIFF file returns 415 `unsupported_type`.
- **Text**: A hit has no `pages`, as for a scan of one page. A picture without readable text fails with `no_text`.
- **Unreadable**: If Tika cannot decode a picture whose header was fine, the answer was 202 and the document fails. `last_error` says that the server refused the file or reported an error in it.
- **Original**: With `S3_BUCKET` the file is stored there with the content type `image/png`, `image/jpeg` or `image/tiff`.
- **Folder and MCP**: The folder program and the MCP upload tool leave pictures out, because most pictures in a folder are not pages.

What was measured is in [Pictures of pages](deployment.md#pictures-of-pages) of the deployment guide.

#### Mixed PDF OCR

In [mixed mode](configuration.md#environment-variables), the isolated parser checks every page before a source is accepted. Clean digital PDFs, including text in Form XObjects, fonts selected through graphics-state dictionaries and simple layout rules, go directly to ingestion. When any page needs detection, Textract receives the full original.

Image and stream verification before submission:

- **Decoded streams**: Raw, Flate and ASCII85 samples—including the default Flate predictor with or without an explicit setting—are decoded and checked against the declared dimensions and the decoded-stream budget in the [extraction limits](architecture.md#extraction-boundaries).
- **JPEG images**: Baseline, extended and progressive JPEGs with `DCTDecode` as the only filter (optionally with `ColorTransform` 0 or 1), 8-bit samples and one, three or four components are checked without decoding pixels. Quarry verifies markers through end-of-image—skipping bounded runs of extraneous non-marker bytes between segments (up to 64 bytes per gap and 256 bytes per image)—and requires frame dimensions and components to match the image dictionary.
- **Color spaces**: Device, indexed (non-JPEG) and ICC-based color spaces with one, three or four components are supported.
- **Rejected streams**: Inline images, JPEG in encrypted PDFs, arithmetic, lossless, hierarchical and 12-bit JPEG, JPEG 2000, JBIG2, CCITT and other unverifiable streams return an extraction error before submission.

Quarry selects at most one text source per page and preserves page order. An embedded page is considered readable with at least 10 trimmed UTF-8 bytes and four Unicode letters after excluding running page labels. This applies across scripts. Decoding loss leaves the readable portions available and marks the page unresolved. Printable free-text annotations with nonblank text and no appearance stream also leave the page unresolved. Their detected text can contribute with partial coverage. Hidden annotations and blank pages contribute no text.

Quarry keeps usable embedded text on pages with ambiguous imagery and reports partial coverage. These pages alone do not trigger a Textract request. A sparse overlay can use substantive OCR text while retaining partial coverage. Detection that returns only running page labels also leaves coverage partial. A page with no recognized lines can include unsupported handwriting. The stored page result distinguishes it from a blank page, a missing provider page, or a provider warning.

Selected [document summaries](#get-documents) report `pdf_coverage` for documents accepted under mixed PDF OCR or [PDF layout analysis](#pdf-layout-analysis):

- `pending`: Extraction has yet to be saved.
- `complete`: All pages resolved cleanly.
- `partial`: Some pages remain unresolved under mixed OCR or were flagged during layout analysis (rotated text beyond 10° or vertical baselines, unlinked lines, unmatched layout tables, ambiguous table spans, missing or unrecognized pages, or provider warnings).
- `failed`: Extraction ended without a saved result.

Per-page statuses and reasons are persisted in `document_pdf_extractions` and are not returned in API responses. Ingestion can complete with usable partial text, and fails with `no_text` when the selected text has fewer than 10 trimmed UTF-8 bytes. Coverage describes extraction evidence, and ingestion status separately tracks indexing.

The collection, original bytes and versioned extraction policy determine mixed PDF identity. Matching explicit UUID retries work across both modes on updated replicas. Quarry checks the stored collection and policy, using original bytes for mixed or legacy OCR identities and bounded legacy extraction for historical parser identities.

For collection-wide uploads without a UUID, mixed mode matches existing mixed or legacy OCR identities by original bytes before inspecting the PDF. On a miss for a clean digital PDF, Quarry checks the historical identity using the bounded legacy parser. If that parser fails for any reason other than finding no text, the request returns the extraction error before any source or document is stored, and the upload can be retried. To upgrade an existing completed document, submit the source with a new `document_id` and delete the old document once the new one has completed.

Automatic retries reuse the same object and provider token for up to seven days from the first start intent. Completed detection is saved before indexing, so an indexing retry uses the saved text. Resubmit the same PDF and its existing `document_id` to retry a terminal detection failure. When the prior result expires, the retry creates a fresh provider token. Quarry measures this expiry from the first acknowledged start, or uses the latest possible start when the provider response is unknown. An unusable partial result or expired automatic window returns 409 until this later expiry and an explicit UUID retry.

#### PDF layout analysis

Set [`PDF_LAYOUT_MODE=textract`](configuration.md#environment-variables) to extract reading-order paragraphs and structured tables from eligible new PDFs, including born-digital pages (all-blank PDFs are rejected with `422` before object storage). Offline execution (`GO_RAG_FAKE_MODE=true`) invokes neither S3 nor Textract.

The worker submits one Textract `StartDocumentAnalysis` operation with `LAYOUT` and `TABLES` features using the persisted seven-day `ClientRequestToken` window and never starts `StartDocumentTextDetection` for layout jobs. Paginated responses are collected into a bounded block graph before resolving cross-page relationships and rejecting missing block IDs, dangling relationships, cycles, repeated pagination tokens, over-limit spans and decoded bytes, or decode work beyond a budget proportional to the size of the response.

The provider bills the analysis before the result is read. A response that exceeds one of these limits is charged and then fails for good with `ocr_text_too_large`, and a retry or a new upload fails the same way:

- 250,000 blocks, 4,096 relationships on one block and 1,000,000 relationships in all.
- 4,000,000 bytes of recognized text before cleaning and 1,000,000 bytes of stored text.
- Tables of at most 1,000 rows and 200 columns, with cells that span at most 100 rows or columns.
- Grid slots over all tables of the document: twice the number of cells in the response, and at least 20,000. A sparse table counts with its full grid, so it can exceed this limit although it holds few cells.

Layout reconstruction emits paragraphs in provider reading order, skips running page-number labels, preserves captions and table titles/footers, and formats tables as labeled rows with resolved column headers (including merged headers; a table without data rows keeps its header rows as rows) while preserving the input language, normalizing untrusted cell text, and escaping cell boundaries (`\` and `|`). Pages with the layout problems listed for [`partial`](#mixed-pdf-ocr) keep a stored reason.

Extractor profile `quarry.pdf.layout.v1` and page provenance persist in `document_pdf_extractions` (`pdf_coverage`). Chunks carry document-scoped `pages`, `table_ids`, and `row_ids` coordinates in vector metadata and query responses across the in-memory, Pinecone, and PostgreSQL (`VECTOR_STORE=postgres`) vector stores. Hits in PowerPoint files have only `pages`, their slide numbers. Legacy rows and other documents leave these fields unset and omit them from responses.

The [re-upload rule](#document-identity) also applies when `PDF_LAYOUT_MODE` changes: a `document_id` stored under a different extraction profile returns `409 Conflict`.

---

### POST /query

Executes vector similarity search and returns a grounded answer or selected excerpts. Before routing or selecting evidence, PostgreSQL checks each hit against the current completed document, caller scope, chunk identity and text. New Pinecone and memory vectors carry the document incarnation at write time. Historical untagged hits are accepted only for a document version whose untagged state PostgreSQL had committed before searching. pgvector reads the incarnation with the score. The service rechecks the accepted incarnations before releasing evidence. Responses identify chunks by their logical IDs.

- **Auth**: Required (`X-Service-Token`)
- **Content-Type**: `application/json`, following the [JSON body rules](#json-body-rules)
- **Body Limit**: 1 MiB (1,048,576 bytes)

Request fields:

| Field | Type | Required | Description |
|---|---|---|---|
| `allowed_document_ids` | array of strings | no | UUID allowlist, at most [`MAX_ALLOWED_DOCUMENT_IDS`](configuration.md#environment-variables) entries; applied in vector search and routing (rules below) |
| `answer_mode` | string | no | `generated` or `evidence`. See [evidence-only queries](#evidence-only-queries) for the deployed default and evidence response |
| `collection` | string | no | Exact collection label using the label rules above; omitted or empty searches all collections (rules below) |
| `document_set_id` | string | no | UUID of an immutable, expiring [document set](#document-sets) owned by the subject; requires `DOCUMENT_SETS_ENABLED=true` under `AUTHZ_MODE=grants` |
| `filter_doc_type` | string | no | Restricts vector retrieval to chunks matching the given `doc_type`, using the label normalization and limits above |
| `filter_metadata` | array of objects | no | 1 to 8 conditions that the stored metadata of a document must satisfy; not access control. See [metadata filters](#metadata-filters) |
| `include_citations` | bool | no | Request numbered inline citations, lexical checks, and [semantic assessment](#citation-support) where enabled. Defaults to false |
| `include_file_name` | bool | no | Returns the stored `file_name` of each [scored chunk](#scored-chunks)'s document. Defaults to false |
| `max_chunks` | int | no | Requested chunks to retrieve (0 to 100), capped by [`MAX_CHUNKS_PER_QUERY`](configuration.md#environment-variables). Omitted or zero uses that configured maximum |
| `mode` | string | no | Retrieval mode: `"auto"` (default), `"local"`, or `"global"` (case-insensitive); see mode rules below |
| `preserve_code` | bool | no | Requires `include_citations` (otherwise HTTP 400). Keeps Markdown code unchanged and ignores bracketed numbers inside it. Defaults to false |
| `query` | string | yes | Natural-language query string (1 to 10,000 decoded bytes) |

Additional request-field behavior:

- **`mode`**: Automatic routing follows [`ROUTING_POLICY`](configuration.md#environment-variables). Explicit `local` answers mainly from the most relevant authorized document, topped up from the authorized scope when that document has fewer visible matching chunks than three or `max_chunks`, whichever is smaller; that document's chunks come first, followed by the top-up. With no visible candidate, `local` uses `global`. Explicit `global` skips the routing probe.
- **`collection`**: Applied inside vector retrieval and routing, then checked against completed PostgreSQL documents. Intersects the type filter and document allowlist; vectors written before collection filtering need the [collection metadata backfill](development.md#collection-metadata-backfill). A Pinecone index with selective metadata indexing needs `collection` filterable ([Metadata Indexing](deployment.md#metadata-indexing)).
- **`allowed_document_ids`**: Tenant/role allowlist whose IDs are canonicalized and deduplicated. Omitted or `null` means unrestricted unless `REQUIRE_DOCUMENT_ALLOWLIST=true`, which makes a non-null field mandatory. An empty list (`[]`) returns the no-information answer without embedding or search.
- **Excluding a document**: A phrase such as `not the Heron manual` in the question is recognized only in some forms, and `mode: "local"` ignores it ([RoutingStage](architecture.md#routingstage)). Send the documents that may be used in `allowed_document_ids` instead.
- **`document_set_id`**: Only narrows the request; it grants no access, and a valid reference never causes an unrestricted query.

Response fields (200 OK):

| Field | Type | Description |
|---|---|---|
| `answer` | string | Grounded answer in the question's language, an empty string for `evidence_only`, or the localized fixed no-information answer described below |
| `chunks_used` | int | Count of chunks from completed documents remaining after visibility, allowlist and minimum relevance filtering |
| `citation_coverage` | object | Optional counts of generated sentences and those with a valid citation. See [citation support](#citation-support) |
| `citations` | array | Citation checks; present whenever `include_citations` is true, including an empty array when no markers or evidence remain; otherwise omitted |
| `context_chunks` | int | Count of chunks retained for context (optional) |
| `context_tokens` | int | [Estimate](architecture.md#token-estimation-and-chunk-labels) over the synthesis prompt plus system text, or the selected evidence bodies (optional) |
| `count_method` | string | Counting strategy used under strict input budgeting, such as `bedrock_count_tokens`, `openai_o200k_chat` or `openai_cl100k_chat` (optional; omitted in legacy mode) |
| `early_exit` | bool | Indicates whether query execution completed early (optional) |
| `filter_matched` | bool | Only with `filter_metadata`: whether a document in scope satisfies the [conditions](#metadata-filters) |
| `finish_reason` | string | Completion reason when available: `stop`, `max_tokens`, `filtered`, `context_exceeded`, `no_evidence`, or `evidence_only` |
| `mode` | string | Retrieval mode executed: `"LOCAL"` or `"GLOBAL"`; automatic routing reflects only authorized, visible candidate documents |
| `model_input_tokens` | int | Counted input tokens for the complete serialized model request under strict input budgeting (optional; omitted in legacy mode) |
| `scored_chunks` | array | Retrieved chunks by reranking relevance, else by both searches or vector similarity, routed document first under `LOCAL`. Selected excerpts in evidence mode |
| `stage_timings_ms` | map[string]int64 | Execution timings for pipeline stages in milliseconds (optional) |
| `token_usage` | object | LLM token usage metrics (`input_tokens`, `output_tokens`, `total_tokens`) |

Each `citations` entry contains:

| Field | Type | Description |
|---|---|---|
| `chunk_index` | int | Position of the cited chunk, as in the [scored chunks](#scored-chunks) |
| `doc_id` | string | Source document identifier |
| `excerpt` | int | One-based index of the excerpt sent to synthesis |
| `offset` | int | Zero-based Unicode code point index of the marker's `[` in the cleaned JSON answer or unchanged streamed answer; references in one list marker share the offset |
| `overlap` | number | Fraction of distinct sentence tokens also in the excerpt, to two decimal places; zero without tokens. [Forms of a number](#citations-and-code-preservation) are equal |
| `table_heading` | string | Optional sheet and titles of the cited table, as in the [scored chunk](#scored-chunks) |
| `support` | object | Optional [semantic assessment](#citation-support) of the sentence against its cited excerpts |
| `unmatched_numbers` | array | Optional [numbers that the cited excerpt does not contain](#unmatched-numbers), as the answer writes them |
| `verified` | bool | Whether the rounded lexical overlap is at least 0.30; this is not an entailment check |

#### Unmatched numbers

A wrong number changes one word of many, so a sentence with a wrong dose or amount can still have `verified: true`. `unmatched_numbers` lists such numbers and does not change `verified` or `overlap`. The field is present only when it lists at least one number, and it lists at most 32.

- **Which numbers belong to a marker:** those between it and the previous marker of the sentence. Adjacent markers and the numbers of one list marker share them, and a number is listed only when none of these excerpts contains it. When adjacent markers repeat an excerpt, only its first citation has the list.
- **Which text is searched:** the excerpt as the model received it. A number after the cut of a `truncated` excerpt is not contained. The two numbers of a sentence such as `47 of the 137 rows` are not listed, in either order, if the prompt gave them for a [table](#csv-and-tsv-files) of a cited excerpt. The same holds for the excerpt numbers in front of them if the prompt named these. Alone, each of them is a number like any other.
- **Same number:** `1,250`, `1.250` and `1250`; `4.70` and `4.7`; `5%` and `5 percent`; `2024-05-03` and `May 3, 2024`; `14:30` and `2:30 pm`; `10⁶` and `1,000,000`; a phone number with other spacing.
- **Number words:** English and Spanish cardinal numbers of the excerpt from two on, and zero, count as digits: `seven years` contains 7, `treinta y cinco días` 35, `four point five` 4.5, `two and a half` 2.5, and `two million` both `2,000,000` and `2 million`. All words of a number belong together, so `seven hundred` contains neither 7 nor 100. Number words of the answer are not compared.
- **Words that do not count:** `one`, `un` and `una` alone, which are mostly articles or pronouns, ordinals (`third`, `twenty-first`), fractions (`two thirds`), `dozen`, `half a million` and `a couple`.
- **Words of several languages:** `ten`, `dos`, `once`, `doce`, `quince` and `mil` also have other meanings. Without another number word beside them, they count only when the excerpt has more common words of their language than of another one. A very short excerpt can have none: `hay mil razones` does not contain 1,000.
- **More than one reading:** One matching reading is enough. `1,250` also matches 1.25, and an excerpt with `4,7` also matches 4 and 7. Seven or more digits also match inside a longer digit sequence. Month names are known in English and Spanish; with another month name, only day and year are compared.
- **Listed as one number:** a date in digits, a time, a fraction, a power and a version. The two ends of a range are separate numbers.
- **Not compared:** citation markers, a number at the start of a line with a period or parenthesis after it, as in a list (also the answer `42. [1]`), digits that follow a letter directly (`B12`, `CO2`, `USD50`) or that letters join to more digits (`14h30`), signs, also of a power, units with their powers, `am` and `pm`, a month written as a word, and numbers longer than 64 bytes.

A listed number is not always wrong. A number word that does not count or is in another language, an amount, time or phone number in several words (`twenty pounds and fifty pence`, `half past ten`), a computed sum, a rounded value, a converted unit, a fraction written as a decimal, a day and month in digits (`15/08` for 15 August) and a number that a line or page break divides are listed too.

A number that is not listed is not always right: the excerpt can contain it in another place, for example when two numbers are swapped, and it can differ in something that is not compared.

In the question sets of the repository, which are mostly English, the field appeared in 0 of 1,740 correct answers that copy a sentence or write its numbers with other separators, spaces or dashes, and in 8,184 of 8,478 answers (97%) with one changed digit. It appeared in 0 of 141 correct answers that write the number words of a sentence in digits, and in 1,780 of 1,845 (96%) of these with one changed digit. In 432 composed English and Spanish sentences, it appeared in 0 correct answers and in 7,752 of 7,776 (99.7%) with one changed digit.

#### Citations and code preservation

Citation markers in JSON responses with `include_citations` follow these rules:

- Markers match `[n]` or comma-separated lists of one-to-three-digit numbers, such as `[1, 2]`; adjacent markers are allowed.
- Numbers outside the excerpt range are removed; a marker with no valid numbers is removed with one preceding space.
- Retained markers list each valid number once, as comma-separated decimal numbers.
- Other bracketed text is unchanged, and without `include_citations` the answer is unchanged.

Code handling with `preserve_code`:

- By default, cleanup also edits bracketed numbers inside Markdown code, and an in-range number inside code counts as a citation.
- With `preserve_code`, fenced and indented code blocks (as CommonMark 0.31.2 defines them in any container, including list items and block quotes) and inline code spans are returned unchanged, and bracketed numbers inside them are not markers in JSON or streamed checks; markers outside code follow the rules above.
- A fence ends at its closing fence or when its container ends, so an unclosed fence ends with its list item or block quote and, at top level, with the answer. A bracketed marker that would enclose code is not a marker. HTML blocks and HTML code elements are not code.
- An inline span closes on the next backtick run of the same length and must close on the same line, so a stray backtick cannot hide later markers; a backslash escapes a backtick only outside a span. A line ends at a line feed, a carriage return and line feed, or a carriage return alone.
- An answer longer than 64 KiB, or with a line nesting more than 32 block quotes and list items (counting each marker and half the indentation columns before the text), is treated entirely as code: it is returned unchanged with no citations, and the service logs a warning without its text.
- Both modes return the same answer and offsets when no code contains a bracketed number; otherwise `preserve_code` can change later offsets, the citation list and `cited_sentences`. Where citation assessment reads code differently from these rules, the affected citation stays `unchecked`. Replicas that predate `preserve_code` reject it as unknown, so send it only after every replica is upgraded.

Sentence segmentation and token counting for lexical citation checks:

- The referencing sentence begins after the previous end of a sentence or newline before the marker and excludes other citation markers. If no word stands between them, as in `The dose is 4.7 mg. [1]`, the sentence that ends before the marker on the same line is compared.
- `.`, `!` and `?` end a sentence only before white space, a marker or the end of the text, after any closing quotation marks and brackets. Other sentence marks, such as `。` and `।`, always do. The commas `၊`, `᭞` and `꧈`, `᭎` and the leader dot `․` never do. Periods in numbers, versions, file names, titles, initials and likely abbreviations do not.
- Tokens are maximal runs of letters, combining marks and digits after NFC normalization and lowercasing, ignoring invisible format characters; runs of at least three code points or containing a digit are kept.
- Dense-script runs (Han, Hiragana, Katakana, Hangul, Thai, Lao, Khmer, Myanmar and Tibetan) use character bigrams, and script-neutral letters such as `ー` stay in the run they follow.
- Full-width letters and digits equal normal ones.
- A number with separators between its groups of three digits counts like the same number without them, and the reverse: `1,234,567` or `1.234.567` like `1234567`. The same holds for a day with one meaning, such as `March 1, 2024` or `01.03.2024` for `2024-03-01`, but not `01/03/2024`. Neither counts for a citation with `unmatched_numbers`. Month names are known in English and Spanish.
- `1.234` in an excerpt can be a decimal, so it does not count like `1234`.
- Lexical checks use the actual sanitized, possibly truncated excerpt body rather than the response snippet.

#### Allowlists and no-evidence answers

A request that supplies `document_set_id` follows [its own rules](#document-sets). Malformed allowlist entries return 400 `allowed_document_ids must contain UUIDs`; a missing or null required allowlist returns 400 `allowed_document_ids is required`. Lists above `MAX_ALLOWED_DOCUMENT_IDS` return 400 before deduplication.

If retrieval, the document allowlist, `MIN_RELEVANCE_SCORE`, or dropping empty and control-only excerpt bodies leaves no usable evidence, the answer is a fixed message selected from the optional `Accept-Language` request header. Built-in languages are `en`, `es`, `pt`, `fr`, `de` and `it`. Deployments can add languages through the [translation catalog](configuration.md#no-evidence-translation-catalog).

`Accept-Language` matching rules:

- The server considers BCP 47 basic language ranges in descending quality order. Weights range from 0 to 1 with up to three decimal places; zero-weight preferences are skipped.
- For each preference, the server tries the full canonical tag first, then removes variant, extension and private-use subtags from the right side per RFC 4647 and canonicalizes each remaining candidate. A private-use-only range such as `x-lab-qa` can select an installed `x-lab` translation.
- The server keeps the requested script and region when comparing compatible translations; an unsupported script gives way to another preference. Catalog entries using subtags the language matcher does not represent, such as `hnm` or `isv-Latn`, are selected by canonical tag lookup.
- Related languages such as Galician (`gl`) and Spanish are considered after explicit language matches. A wildcard leaves selection to an explicit preference or the English default.
- Missing, empty, malformed or unmatched headers and combined header values longer than 1,024 bytes use the English answer `No relevant information was found to answer this question.`

No-evidence responses include the selected catalog tag in `Content-Language` and set `Vary: Accept-Language`. They use zero synthesis tokens, set `early_exit` to `true` and return `finish_reason: "no_evidence"`. Evidence-backed synthesis follows the question's language.

#### Metadata filters

`filter_metadata` limits a query to documents whose [stored metadata](#document-metadata) satisfies every listed condition.

**It is not access control.** Whoever sends a document chooses its metadata, and whoever sends a query chooses its filter. The filter does not replace `allowed_document_ids` and does not satisfy `REQUIRE_DOCUMENT_ALLOWLIST`.

```json
{
  "query": "Which notice periods apply?",
  "filter_metadata": [
    {"key": "department", "op": "eq", "value": "legal"},
    {"key": "year", "op": "gte", "value": 2024}
  ]
}
```

| `op` | `value` | A document matches when |
|---|---|---|
| `eq` | String, number or boolean | The field equals the value |
| `in` | List of 1 to 20 strings, numbers or booleans | The field equals one of them |
| `gte` | String or number | The field has the same type and is not smaller |
| `lte` | String or number | The field has the same type and is not larger |

- **Types**: They never convert. `"2024"` is not `2024`, while `2024.0` equals `2024`. A field of another type does not match.
- **Text**: It is compared exactly, with upper and lower case. `gte` and `lte` compare character by character in Unicode order, whatever the collation of the database: `Z` comes before `a`. This orders dates written as `2024-03-01`. A longer text such as `2024-03-01T09:00` comes after that date.
- **Lists**: A field that holds a list matches when one of its values does.
- **Missing fields**: A document without the field, or with `null` or an object in it, never matches.
- **Keys**: `key` names a top-level field and is taken literally, so `a.b` is a field with that name. It has 1 to 256 bytes. A text value has at most 1,024 bytes, and a number follows the [limits for metadata numbers](#api-reference).

The filter combines with `allowed_document_ids`, `collection` and `filter_doc_type`: a document must satisfy all of them.

The answer has `filter_matched`. It is `false` when no document in scope satisfies the conditions, for example because a key is misspelled. The query then returns the [no-evidence answer](#allowlists-and-no-evidence-answers), and nothing is embedded or searched. If it is `true` and the answer still has no evidence, documents matched but held nothing relevant.

Grants mode answers 400 `filter_metadata is unavailable with AUTHZ_MODE=grants`.

How the filter is applied depends on the vector store:

- **PostgreSQL vectors**: The conditions are part of each search, and any number of documents can match.
- **Pinecone and offline mode**: The service finds the matching documents in PostgreSQL and then searches only those, as for `allowed_document_ids`. At most [`MAX_ALLOWED_DOCUMENT_IDS`](configuration.md#environment-variables) documents can match. With more, the query returns 422 `scope_too_large` before anything is embedded; add a condition or a collection.

**Missing hits with PostgreSQL vectors**: Up to 250,000 matching chunks, the [search](architecture.md#search-with-a-filter) compares the question with every one of them and misses none. Without grants, the same holds for `collection`, `filter_doc_type` and `allowed_document_ids`. Above that it uses the vector index. Some of the nearest chunks can then be missing, above all when the filter chooses documents about other subjects than the question, and the answer does not show it.

A query without a filter misses none in a store of up to 10,000 chunks. In a larger store it uses the vector index. So does a collection or type of more than 10,000 chunks that holds at least 95 percent of all chunks, with at most 50,000 outside it. Both can [miss a few hits](architecture.md#postgresql-vector-schema), more of them in a larger store. Such a query needs the [index in memory](deployment.md#postgresql-vectors) to be fast.

No index covers the metadata, so a filter with few matches reads the metadata of every document.

**Speed with PostgreSQL vectors**: A query looks for one matching document. If there is one, it runs one to three searches, and each search reads the metadata two or three times. One search, or one look without a match, took this long with 100,000 documents on a test machine (half of the calls, 95 percent of them):

| Filter | About 300 bytes of metadata | About 1.7 KB of metadata |
|---|---|---|
| No match | 25 ms, 49 ms | 129 ms, 193 ms |
| One or two conditions, up to 10,000 chunks | 31 to 49 ms, 33 to 68 ms | 128 to 244 ms, 142 to 303 ms |
| List of 20 values | 80 ms, 102 ms | 189 ms, 223 ms |
| One condition, 10,100 to 75,000 chunks | 87 to 171 ms, 102 to 261 ms | 230 to 467 ms, 422 to 760 ms |
| 30,000 chunks, list of 5 values | 152 ms, 194 ms | 362 ms, 1.2 s |

**Speed with Pinecone and in offline mode**: PostgreSQL reads the metadata of the documents once, before the question is embedded. With 100,000 documents on a test machine, half of the calls took up to 19 ms with one condition and 94 ms with a list of 20 values, at about 250 bytes of metadata. With 1.6 KB they took up to 123 ms and 172 ms.

Each search then sends Pinecone one request for up to 10,000 matching documents and one more for each further 10,000. A question runs one to three searches, one of them for a single document. With 25,000 matching documents that is three to seven requests with 1 to 2 MB of document IDs, without retries and [visibility refill](architecture.md#hosted-visibility-refill). The speed and cost at Pinecone were not measured.

Above about 1 KB, PostgreSQL keeps no statistics of the metadata and usually stores it apart from the record. For a list of several values it has no statistics at any length. It then usually ranks every matching chunk without the vector index, which finds every hit but takes longer the more chunks match. Sixteen searches at the same time took three to eight times as long as one. Metadata that you filter by is best kept short.

#### Reranking and visibility

A transient similarity-probe failure selects GLOBAL retrieval in automatic mode instead of failing the query; embedding or subsequent retrieval failures use the error mapping below.

Document visibility is checked against PostgreSQL before answer generation. Older processing rows with a stored fingerprint are treated as completed for compatibility. Failed, unfinished and missing documents contribute no chunks; a visibility lookup failure uses the error mapping below. The same empty-evidence response applies when visibility filtering removes all chunks.

`MIN_RELEVANCE_SCORE=0` disables the absolute relevance floor; positive values remove lower-scoring chunks before synthesis trimming.

Optional reranking, through [Bedrock](configuration.md#environment-variables) or an [HTTP endpoint](configuration.md#http-reranking), applies after retrieval and before synthesis context selection:

- Submits the original question and up to 100 authorized, visible candidate texts, sorting candidates by descending relevance while ties retain retrieval order.
- Under `LOCAL`, this order applies to the routed document and chunks added from other documents alike, so synthesis context can omit the routed document when reranking places other chunks first; `mode` stays `LOCAL`.
- Changes only the order: `MIN_RELEVANCE_SCORE` and `SYNTHESIS_RELATIVE_SCORE_FLOOR` still compare vector similarity, and candidates below the relative floor are skipped rather than ending selection (except for the leading usable candidate under the [first-candidate exception](architecture.md#query-stages)).
- A failed, timed-out or invalid reranking response preserves retrieval order and omits reranking scores; a warning and [outcome counter](configuration.md#metrics) record the fallback. The `rerank` entry in `stage_timings_ms` measures this step.

Admitted queries run under the [query time budget](architecture.md#query-time-budget). A canceled request produces no further response bytes. Nonempty truncated or filtered answers retain their completion reason; empty synthesis text uses the `synthesis` error category below.

#### Document sets

A document set lets one query name a large, arbitrary selection of documents with a reference of constant size, where an inline `allowed_document_ids` list would compete with the 1 MiB body limit and the entry limit. An operator creates the set for one principal with the [document set command](grant-catalog.md#document-sets). The set is immutable, expires after at most 24 hours and belongs to one tenant and one principal. It is a selector only. It grants its holder no permission.

Document sets are off by default. Setting `DOCUMENT_SETS_ENABLED=true` requires `AUTHZ_MODE=grants` and a vector store that can confine a search to the set. If sets are enabled and the vector store lacks that capability, the service refuses set queries with `503 unavailable`. A client cannot supply an owner, revision, tenant or batch budget. Existing requests that omit the field keep their contract.

| Reference | Result |
|---|---|
| Omitted | The request follows its existing rules |
| `null`, a non-string, an empty string or a value that is not a UUID | `400 validation` |
| Any value where document sets are not enabled, including `AUTHZ_MODE=service` | `400 validation` |
| A reference submitted by an inactive principal | `403 forbidden` before the set is resolved |
| A UUID that is missing, owned by another principal or tenant, deleted or expired | `404 not_found`, the same response for each, even when `allowed_document_ids` is `[]` |
| A UUID owned by the authenticated principal and unexpired | The request is narrowed to the set |

The service resolves the reference by tenant and authenticated subject before it embeds or searches anything. The documents searched are the intersection of the set's immutable membership, the principal's live read grants, each document's current incarnation, `allowed_document_ids`, `collection`, `filter_doc_type` and the existing completion rules. A grant made after the set was created cannot add a document the set does not name, and a revoked, deleted or recreated member yields nothing under its old grant.

A resolved reference satisfies `REQUIRE_DOCUMENT_ALLOWLIST`. An explicit empty `allowed_document_ids` still means no matches. A valid empty intersection, including an empty set, returns the no-information answer with no embedding, search, reranking or generation call.

The request deadline, `max_chunks` and query admission limits apply as usual. Hosted search partitioning and budget rules:

- A hosted store receives the intersection in partitions of at most 10,000 documents. For a hosted store, an authorized scope larger than `DOCUMENT_SET_MAX_MEMBERS` returns `422`.
- The request spends at most `DOCUMENT_SET_MAX_BATCHES` hosted search attempts in total, counting the routing probe, the local pass, the sparse top-up, the global pass and every retry.
- A set with `B` partitions costs `B` attempts for one global pass (at most ten searches at the default ceiling of 100,000 members). Automatic routing can need `2B + 1` (a probe of the whole scope, a one-document local pass and a top-up).
- When `2B + 1` does not fit, an automatic query takes one global pass up front and reports the route reason `search_budget`; a query with an explicit `mode` that does not fit returns `422 scope_too_large` before anything is embedded.
- A timed-out or failed partition fails the whole request, and the service never ranks from the partitions that answered.

The credential, principal, policy revision and set are checked again before each hosted batch, each reranker or model request and each JSON release, and before every `context`, `delta` and `done` frame. A set that expires or is removed after admission ends the request with `404 not_found` before the first byte, or with a terminal `error` event carrying the same body after streaming began. Nothing from the rejected disclosure is sent, and an unavailable authority fails closed. Responses are `Cache-Control: private, no-store`.

#### Citation support

If the deployment enables [citation assessment](configuration.md#citation-verifier) and the request asks for citations, each citation has a `support` object with `status`, `method`, `version`, and `evidence`. The method is `multilingual_nli_v1` and the version identifies the digest-pinned verifier. The evidence array contains the one-based excerpt numbers for the full sentence. Markers in that sentence share its assessment. A sentence can combine multiple claims, so support applies to the whole sentence against the cited set.

| Status | Meaning |
|---|---|
| `contradicted` | The verifier classified the evidence as contradicting the sentence and met its calibrated threshold |
| `insufficient` | The verifier classified the evidence as inadequate and met its calibrated threshold |
| `supported` | The verifier classified the cited evidence as supporting the sentence and met its calibrated threshold |
| `unchecked` | The assessment abstained, for example because of a missing claim, an unvalidated language pair, a budget limit or an unavailable verifier |

Assessments express model judgments about the supplied excerpts; the lexical `verified` and `overlap` fields describe lexical overlap. The `citation_coverage` object reports `sentences` and `cited_sentences` for generated answers. The no-evidence answer has an empty citation array and omits coverage. SSE includes the assessment and coverage fields in `done`, with offsets in the original text.

Sentence parsing and ambiguity rules for semantic assessment:

- Recognizes Unicode punctuation, keeps decimals, leading-point names and recognizable abbreviations together, and retains punctuation inside quotations and inline code spans. Whitespace inside quotations and inline code spans is preserved in claims sent for assessment.
- Balanced parentheses keep a soft-wrapped clause in the surrounding sentence. Straight single quotes can enclose quoted text, and apostrophes within words stay with the word. After quoted terminal punctuation, a lowercase continuation on the next line stays with the preceding text. Blank lines and list items remain boundaries. A marker must follow claim text in the same sentence to count.
- The items of a list whose preceding text ends in a colon or question mark yield `unchecked`, because an item alone loses words such as "does not cover:". The list ends at unindented text after a blank line.
- A period after a capitalized, short or dotted token before a capital letter or digit can be part of an abbreviation; these ambiguous periods, ellipses and possible line wraps keep the surrounding text together and yield `unchecked`.
- When a quotation contains terminal punctuation, a capital letter, digit, uncased letter or another quotation later on the same line may start a new sentence; the parser keeps that text together and returns `unchecked`. An unclosed bracket, parenthesis, quotation or inline code span also yields `unchecked` for the affected text.

A citation-shaped number inside a quotation can be literal text. When a quoted number is ambiguous, or when JSON citation cleanup without `preserve_code` changes literal text, the affected sentence is omitted from verification and its assessment is `unchecked`. A backslash before a quotation mark, other than an escaped double quote inside a straight double-quoted string, also yields `unchecked`.

#### Scored chunks

| Field | Type | Description |
|---|---|---|
| `doc_id` | string | Document UUID the chunk belongs to |
| `doc_type` | string | Document category label |
| `file_name` | string | Stored file name of the document, only with `include_file_name`; see below (optional) |
| `chunk_index` | int | Position of the chunk in its document. A [new cut](development.md#new-cut-of-stored-documents-scriptsrecut) can give it to another passage |
| `score` | float64 | Cosine similarity score |
| `rerank_score` | float64 | Relevance score from the reranker, including zero, on a scale specific to its model; omitted when reranking is disabled or fails. Does not replace `score` |
| `matched_by` | []string | The searches that found the chunk: `vector`, `words` or both. Only if a [word search](configuration.md#word-search) took part; the chunks then follow both searches, not `score` (optional) |
| `table_rows` | object | For [CSV and TSV files](#csv-and-tsv-files) and [workbooks](#excel-workbooks): `first` and `last` row of the stored chunk, of which `text` can show fewer, and the `total` of the table (optional) |
| `table_heading` | string | Name of the sheet and titles of the table that a chunk of a [workbook](#excel-workbooks) has rows of, cut at a word to at most 1,024 bytes (optional) |
| `text` | string | Generated mode: preview up to 600 runes. Evidence mode: selected sanitized excerpt body within the [`SYNTHESIS_CONTEXT_TOKENS` context budget](configuration.md#excerpt-tokens) |
| `kind` | string | Chunk category: `body`, `header` or `contact`, described in the [ingestion stages](architecture.md#ingestion-stages) (optional) |
| `quality` | string | `high` or `low`, described in the [ingestion stages](architecture.md#ingestion-stages) (optional) |
| `pages` | []int | One-based numbers of the pages in [layout PDFs](#pdf-layout-analysis) and [scans](#scans-with-tika), or of the [slides](#powerpoint-files) (optional) |
| `table_ids` | []string | Document-scoped logical table identifiers covered by the chunk (optional) |
| `row_ids` | []string | Document-scoped logical table row identifiers covered by the chunk (optional) |
| `excerpt` | int | One-based selection index. Omitted for chunks outside the selection |
| `truncated` | bool | True when the context budget cuts the selected excerpt body. Omitted otherwise |

`file_name` is omitted when the document has no stored name, as with JSON ingestion, or when the name exceeds 1,024 bytes. The uploader supplies this text: show it as escaped plain text and do not use it as a path.

Layout fields are optional and are omitted individually when absent or empty. For Pinecone records, a malformed list or element causes its entire layout field to be omitted. The chunk and its other valid fields remain available.

#### Evidence-only queries

Set `answer_mode: "evidence"` to return selected excerpts. The service uses generated answers when the field is omitted under `QUERY_ANSWER_POLICY=both`. Under `QUERY_ANSWER_POLICY=evidence_only`, omission selects evidence and an explicit request for `generated` returns HTTP 403 `forbidden`. `include_citations: true` requires generated answers and returns HTTP 400 in evidence mode.

Evidence mode uses the same retrieval scope, relevance floor and adaptive context selection as generated answers. It embeds the question without calling an external reranker, answer model or citation checker. Selected excerpts preserve retrieval order. Hosted vector search receives the embedding and scope filters. Deployments that export trace contents apply their existing egress policy.

With selected evidence, `scored_chunks` lists only the selected excerpts using the [scored chunk fields](#scored-chunks). `chunks_used` counts the candidates that passed filtering, and `context_chunks` counts the returned excerpts. Synthesis usage is zero and citations are omitted. Excerpts can contain misleading claims, markup, links or instructions. Render them as escaped plain text and treat them as untrusted data when passing them to downstream models.

Before sending JSON or each successful SSE frame, the service rechecks the retrieval and routing candidates, their document categories and requested file names. It recomputes routes that used document previews from the same PostgreSQL snapshot as the release check. A scope change detected before the response starts returns a pipeline error. After streaming starts, the service terminates the stream with an error. Previously delivered evidence remains with the recipient. With no evidence after filtering, both modes use the same localized response above.

The same response-time checks apply to generated answers when [hosted visibility refill](architecture.md#hosted-visibility-refill) is enabled. The service rechecks current evidence before sending it to reranking or generation, including later Bedrock rerank pages and SDK retries. For streamed generation, it checks again before dispatch, after the context frame if that is sent first. A failed check stops the query. A partial hosted search uses the ordinary response fields with the verified chunks it could recover.

#### Streamed query answers

Send `Accept: text/event-stream` to receive server-sent events. An explicit `text/event-stream` preference with no `q` parameter or with `0 < q <= 1` selects streaming regardless of other listed types and weights. To get JSON, do not list it. Requests without a qualifying preference receive JSON, including when `Accept` is omitted, contains only wildcards, or gives `text/event-stream` a weight of zero.

The first frame commits HTTP 200 with `Content-Type: text/event-stream`, `Cache-Control: no-cache` (`private, no-store` in grants mode) and `X-Accel-Buffering: no`. Each event is framed as `event: <name>`, a `data: <JSON>` line, and a blank line. Text, including newlines, is escaped inside JSON. Each frame is flushed. Bedrock generation uses ConverseStream, OpenAI-compatible generation uses the [streaming chat API](deployment.md#openai-compatible-providers), and offline generation has no pauses, so its answer usually arrives in one or two `delta` events.

The first text is sent at once. Text that arrives less than 50 ms after the last `delta` event is joined and sent when the 50 ms are over, also when the model pauses, or earlier when the answer ends or 64 KiB of text wait. An event ends only where a piece of text from the model ends. It never splits a character, but a word or a citation marker can continue in the next event, so read markers from the joined text.

| Event | Payload | When |
|---|---|---|
| `context` | `mode`, `chunks_used`, `context_chunks`, `scored_chunks`, and `filter_matched` with `filter_metadata` | Once, after evidence filtering and excerpt selection, and at the latest before the first `delta` |
| `delta` | `{"text":"..."}` | Incremental answer text, one or more pieces from the model; concatenate `text` values in order |
| `done` | `finish_reason`, `token_usage`, `context_tokens`, `stage_timings_ms`, plus optional fields listed below | Successful completion with timings for the completed stages |
| `error` | `{"error":"...","message":"..."}` | Failure after the first frame; categories and messages follow the table below, without `Retry-After` |

Optional fields in `done`: `count_method`, `model_input_tokens`, `early_exit`, `citations` when requested, and `citation_coverage`.

The context event uses the scored chunk fields above, including `excerpt` and `truncated`, to identify the chunks selected for context. Zero context counts are included. With `include_citations`, the `done` event always contains a citation array, including `[]` when no valid references remain. Citation checks run on the complete generated answer. Streaming preserves all text and markers as generated, except for [reasoning that begins the answer](deployment.md#openai-chat-request-parameters); checks omit out-of-range excerpt numbers and report each valid number in a marker once. The lexical check and offset definition above apply. With `preserve_code`, checks also skip bracketed numbers inside code.

While `SYNTHESIS_CONTEXT_TOKENS` is not set, `context` waits for the first text until the model has taken ten long prompts in a row, because a refused prompt is [tried again with fewer excerpts](configuration.md#excerpt-tokens). If the time runs out before that text, the answer is a JSON error.

After the ten prompts `context` comes before the model starts. The count starts again after a refusal and after a restart. If the model refuses a prompt even then, it reads only the first of the named excerpts, and the last one can be shorter. The numbers do not change, and `context_tokens` and `citations` in `done` belong to the prompt that was answered.

A no-evidence response sends `context`, one localized `delta`, and `done`, with zero context counts and the fields and `Content-Language` header of [no-evidence answers](#allowlists-and-no-evidence-answers).

A successful evidence-only stream with selected excerpts sends `context` followed by `done` with `finish_reason: "evidence_only"`. The context frame contains the same excerpts as the JSON response.

Both formats use the same JSON request body and service-token permissions. Validation, body and authorization limits, admission, deadlines, metrics and tracing apply to both. Errors sent before the first frame use `Content-Type: application/json` and the HTTP status codes below.

Once streaming starts, the status stays at 200 and the terminal event reports the outcome. A client disconnect cancels generation, closes the upstream stream and can prevent delivery of the terminal event. If the connection closes before either `done` or `error` arrives, treat the answer as interrupted. Discard partial answers from failed or interrupted streams. To retry, send a new query request.

For example, add `-N -H "Accept: text/event-stream"` to the query command to display frames as they arrive:

```text
event: context
data: {"mode":"GLOBAL","chunks_used":1,"context_chunks":1,"scored_chunks":[{"doc_id":"example-document","doc_type":"guide","chunk_index":0,"score":0.9,"text":"Archive evidence","excerpt":1}]}

event: delta
data: {"text":"Archive evidence [1]."}

event: done
data: {"finish_reason":"stop","token_usage":{"input_tokens":100,"output_tokens":6,"total_tokens":106},"context_tokens":100,"stage_timings_ms":{"query_decomposition":0,"retrieval_routing":1,"retrieval":2,"synthesis":5},"citations":[{"excerpt":1,"doc_id":"example-document","chunk_index":0,"offset":17,"verified":true,"overlap":1}]}

```

The [Go client](mcp.md#go-client) reads this stream with `QueryStream`.

#### Query status codes

| Status | Error Category | Cause | Retry |
|---|---|---|---|
| `400 Bad Request` | `validation` | Invalid query field, filter, JSON body or `document_set_id`, or body field in the address; details below | Fix request; do not retry unchanged |
| `400 Bad Request` | `embedding_input_too_long` | Query exceeds the [embedding input profile](configuration.md#embedding-input-profiles) (skipped for an empty allowlist) | Shorten query; do not retry unchanged |
| `401 Unauthorized` | `unauthorized` | Missing or invalid `X-Service-Token` header | Fix credentials |
| `403 Forbidden` | `forbidden` | Deployed answer policy disallows generated answers, or grants mode denies the principal (`access denied`) | Use `evidence` mode or change the policy; a denied principal needs access |
| `404 Not Found` | `not_found` | Well-formed `document_set_id` is missing, foreign, deleted, expired, or expired before release | Do not retry same set |
| `408 Request Timeout` | `timeout` | The body is not complete within `HTTP_READ_TIMEOUT` | Send it faster; the operator can raise the limit |
| `413 Payload Too Large` | `validation` or `input_too_large` | Body exceeds 1 MiB (`validation`), or strict counting finds that the input exceeds the model context window (`input_too_large`) | Reduce request or input size |
| `415 Unsupported Media Type` | `validation` | Content-Type is not `application/json` | Fix header |
| `422 Unprocessable Entity` | `scope_too_large` | Grants scope or [metadata filter](#metadata-filters) exceeds limit, or document set exceeds hosted search budget; nothing embedded or searched | Narrow the scope; a document set over the search budget can also use automatic mode |
| `500 Internal Server Error` | `pipeline` | Unsupported strict capability, unavailable AWS credentials, or other pipeline failure | Retry; if the failure persists, the operator checks the server logs |
| `502 Bad Gateway` | `embedding_model_limit` | Provider reports a model-window violation with an input profile enabled | Shorten the query, or the operator corrects the profile |
| `502 Bad Gateway` | `model_failed` | Embedding or synthesis provider failed without refusing the request | Retry with increasing backoff |
| `502 Bad Gateway` | `model_rejected` | Embedding or synthesis provider refused the request | Do not retry until config changes |
| `502 Bad Gateway` | `synthesis` | Synthesis returned no text (the model stopped at the output limit, refused, or was filtered), or strict counting failed or exhausted its attempts | Check the [output limit](deployment.md#synthesis-output-limit), or retry |
| `503 Service Unavailable` | `evidence_changed` | A document that the query used changed or was removed while the query ran, or one that it found was cut again or replaced | Send the query again after `Retry-After: 1`, a few times at most; a query changes nothing |
| `503 Service Unavailable` | `overloaded` | Query admission exceeded `QUERY_QUEUE_TIMEOUT` | Retry after `Retry-After: 1` |
| `503 Service Unavailable` | `unavailable` | `document store unavailable`: PostgreSQL cannot be read in service mode; see [authentication](#authentication) | Retry after `Retry-After: 30` |
| `503 Service Unavailable` | `unavailable` | `authorization unavailable`: grants mode cannot check the authorization, or the vector store cannot confine the search to the scope | Retry later; an unsupported store needs a configuration change |
| `503 Service Unavailable` | `unavailable` | `metadata filters are unavailable`: the service has no database, or a store that cannot search a list of documents | Leave `filter_metadata` out |
| `503 Service Unavailable` | `upstream_throttled` | Upstream throttling or exhausted quota, or a provider that is temporarily unavailable, not ready, or reports a rate limit or overload in a chat answer | Retry after `Retry-After` |
| `504 Gateway Timeout` | `timeout` | A query, synthesis, search or provider deadline expired; details below | Retry later |

Exact messages, `Retry-After` headers and additional status details:

- `400` `validation`: Covers invalid query, retrieval mode, answer mode, chunk limit, type or collection filter, or JSON body; a citation request in evidence mode; a [metadata condition](#metadata-filters), whose message names its position and never its key or value; and a `document_set_id` that is null, not a UUID or sent where document sets are not enabled.
- `400` `embedding_input_too_long`: Returns `query exceeds the embedding input profile limit`.
- `404` `not_found`: Returns `document set not found`.
- `413` `input_too_large`: Returns `synthesis input exceeds model context budget` when strict counting establishes that the base input or smallest excerpt exceeds the model context window after reserving output tokens.
- `500` `pipeline`: Returns `query processing failed`; internal error details are recorded only in server logs. Causes include an unsupported strict input capability, AWS credentials that cannot be obtained (for example because the instance metadata service has no role, or because STS or a container credential endpoint refuses), or another pipeline failure.
- `502` `embedding_model_limit`: Returns `embedding model rejected the input length`.
- `502` `model_failed`: Returns `request to the model provider failed` on an error answer such as HTTP 424, 500 or 502, no connection, an unreadable answer, or an answer or response stream that reports an error other than a rate limit or overload, or ends early. If the failure persists, check the provider and its configured address.
- `502` `model_rejected`: Returns `model provider rejected the synthesis request` or `model provider rejected the embedding request`. Usual causes are a model identifier, request parameter, output limit, credential or permission the provider does not accept, or a prompt that does not fit the [context window](configuration.md#excerpt-tokens). Without an [embedding input profile](configuration.md#embedding-input-profiles), a query that is too long for the embedding model also gets this answer.
- `502` `synthesis`: Returns `answer synthesis returned no text`, when the model stopped at its output limit, refused, or was filtered (see [Synthesis Output Limit](deployment.md#synthesis-output-limit)) or `synthesis input counting failed` when strict counting failed or exhausted its attempts before confirming a fit.
- `503` `evidence_changed`: Returns `documents changed during the query`. A document that the query used was replaced, edited, renamed, cut again or removed meanwhile, or one that it only found was replaced or cut again. A stream can have sent text already; discard it. A retry uses the current documents, but constant changes can end each one, so wait longer each time and stop after a few. In grants mode most of these changes answer `403` `forbidden`; see [disclosure checks](grant-catalog.md#disclosure-checks).
- `503` `overloaded`: Returns `too many concurrent queries`.
- `503` `upstream_throttled`: Returns `upstream service is busy`. `Retry-After` is the wait that an OpenAI-compatible provider, or Bedrock for an embedding, asked for, in whole seconds from 2 to 120, and 2 when none is known.
- `504` `timeout`: Returns `query processing timed out` when the query, synthesis or PostgreSQL vector search deadline expired, the embedding or synthesis provider reported a timeout (HTTP 408 or 504), or PostgreSQL returned SQLSTATE `57014` (`query_canceled`, shared by statement timeouts and administrative cancellations) while the request context remained active.

Example:

```sh
curl -X POST localhost:8081/query \
  -H "X-Service-Token: dev-token" \
  -H "Content-Type: application/json" \
  -d '{
    "query": "Which routing algorithms are supported in version 2?",
    "mode": "auto",
    "filter_doc_type": "handbook",
    "max_chunks": 5
  }'
```

---

### GET /documents

Returns document summaries for inventory verification and orphan vector reconciliation. PostgreSQL returns summaries in ascending UUID order, including processing, completed and failed documents.

- **Auth**: Required (`X-Service-Token`)

Optional query parameters:

| Parameter | Type | Description |
|---|---|---|
| `after` | string | UUID cursor, exclusive; requires `limit` |
| `collection` | string | Exact collection label (label rules above); omitted or empty lists all collections. Filters streaming and paginated listings before ordering and limiting |
| `include_extraction` | bool | Send a single literal `true` to include the [extraction version](#extraction-version) in each summary |
| `include_incarnation` | bool | Send a single literal `true` to include the incarnation in each summary |
| `include_index_visibility` | bool | Send a single literal `true` to include the index visibility observation in each summary |
| `include_pdf_coverage` | bool | Send a single literal `true` to include recorded PDF coverage in each summary. Can be combined with `include_incarnation` |
| `include_metadata` | bool | Send a single literal `true` to include the stored [metadata](#document-metadata) in each summary |
| `limit` | int | Page size from 1 to 1000, or from 1 to 100 with `include_metadata` |
| `outdated_extraction` | bool | `true` lists only documents of older [extraction rules](#extraction-version); any value but one `true` or `false` returns 400 |

Any other value of an `include_` option, such as `1` or `TRUE`, and a repeated option are ignored without an error.

Without pagination parameters, PostgreSQL streams the full listing without buffering every row. The response writes `documents` before `count`; an empty listing is `{"documents":[],"count":0}`. If a stream fails after it begins, its JSON is incomplete; discard the partial result and retry. Stores without summary support retain the reference listing and return an empty array when no documents exist.

In grants mode, a changed caller policy refreshes a paginated result before release. An inactive principal receives `403` before any rows are sent, and four consecutive policy mismatches return `503` before the response starts. After a stream starts with `200`, a later batch that observes a policy change, an inactive principal or a credential that is no longer valid ends the response with partial JSON and no final `count`. Unrelated policy commits do not cause retries.

Response fields (200 OK):

| Field | Type | Description |
|---|---|---|
| `count` | int | Number of documents returned in this response |
| `documents` | array | Document summaries; always an array, including when empty |
| `next_after` | string or null | Present only when the request sets `limit`: UUID of the last document examined when more can follow, otherwise null |

Use `next_after` as the next request's `after` value and keep the same `limit` and `collection`. Only a null `next_after` ends the listing: a page with `include_metadata` or `outdated_extraction` can hold fewer documents than `limit`, and a full final page may lead to one empty page. Each request reads the current inventory; concurrent ingestion and deletion can change later pages.

Document summary fields:

| Field | Type | Description |
|---|---|---|
| `chunk_count` | int | Number of stored chunks |
| `collection` | string | Collection label, always present; `""` for the default collection |
| `completed_at` | string or null | Completion timestamp in RFC 3339 format |
| `created_at` | string | Creation timestamp in RFC 3339 format |
| `doc_type` | string | Document category label |
| `document_id` | string | Document UUID |
| `extraction` | object | Opt-in [extraction version](#extraction-version) |
| `file_name` | string or null | Original uploaded filename |
| `file_type` | string or null | Original uploaded file type |
| `incarnation` | string | Opt-in UUID for one lifetime of a document; stable across status changes, new when a UUID is reused (note below) |
| `index_visibility` | string | Opt-in evidence recorded for indexing during ingestion |
| `index_visibility_observed_at` | string | RFC 3339 timestamp included with a recorded observation when opted in |
| `ingestion` | object | Attempts of a document that is being processed, only in [the status of one document](#ingestion-attempts) |
| `last_error` | string | Last ingestion error, included only for failed documents when recorded |
| `metadata` | object | Opt-in [stored metadata](#document-metadata) |
| `pdf_coverage` | string | Opt-in coverage (`pending`, `complete`, `partial`, or `failed`) from [mixed PDF OCR](#mixed-pdf-ocr) or [PDF layout analysis](#pdf-layout-analysis) |
| `table_rows` | int | Number of rows of a completed [CSV or TSV file](#csv-and-tsv-files) or [workbook](#excel-workbooks), without the names of its columns (optional) |
| `s3_key` | string | S3 object key for the original upload, omitted when no original was stored |
| `status` | string | Ingestion state: `processing`, `completed` or `failed` |
| `updated_at` | string | Time of the latest ingestion transition or new cut, in RFC 3339 format |

Rows present at migration use their document UUID as their `incarnation`.

| Index visibility | Meaning |
|---|---|
| `disabled` | The visibility wait was disabled. |
| `sample_seen` | A filtered search returned the sampled chunk ID. An earlier attempt can use the same ID. |
| `timeout` | The visibility wait expired or shutdown ended it before confirmation. |
| `transactional` | PostgreSQL committed the vectors with document completion. |
| `unknown` | Unavailable: older rows, incomplete ingestion, missing/invalid receipt or watermark headers, or retries after timeout, lost response or gateway error. |
| `writes_indexed` | Pinecone reported index progress through every acknowledged write batch in the namespace. Later operations may have updated or deleted them. |

Observations describe one point in time. Completion can include any of these outcomes. Status and inventory requests read the stored values from PostgreSQL. The Go client exposes both fields on `DocumentSummary` through `ListOptions.IncludeIndexVisibility` and `GetDocumentWithIndexVisibility`.

Error Status Codes:

| Status | Error Category | Condition |
|---|---|---|
| `400 Bad Request` | `validation` | Invalid or repeated `limit`, `after`, `collection` or `outdated_extraction`; invalid [`include_metadata`](#document-metadata) request; `after` without `limit`; or a malformed query string |
| `401 Unauthorized` | `unauthorized` | Missing or invalid `X-Service-Token` header |
| `403 Forbidden` | `forbidden` | The verified principal is inactive in grants mode (`access denied`) |
| `500 Internal Server Error` | `internal` | Database query failure |
| `503 Service Unavailable` | `unavailable` | The requested summary projection is unavailable, or the caller's policy changes across four consecutive grants-mode rechecks |
| `503 Service Unavailable` | `unavailable` | Grants mode cannot check the authorization: `authorization unavailable` |

Example:

```sh
curl localhost:8081/documents \
  -H "X-Service-Token: dev-token"

curl 'localhost:8081/documents?limit=100&after=8a3e792c-5df6-4b6e-a612-4f7db4959db2' \
  -H "X-Service-Token: dev-token"
```

#### Document metadata

`include_metadata=true` adds the metadata object stored in PostgreSQL and can be combined with the other `include_` parameters. The listing requires `limit` from 1 to 100, so the unpaginated form never returns metadata. A page ends once its metadata text reaches 8 MiB, so it can hold fewer than `limit` documents; follow `next_after` until it is null.

The service sets `doc_type` on every ingested document and `source_file` on file uploads, replacing caller values under the same names. Other fields can be [changed](#patch-documentsdoc_id) later. The object is `{}` when nothing is stored. Key order and duplicate keys are not preserved. Numbers come back with the digits that were stored.

In grants mode, both routes answer 400 `include_metadata is unavailable with AUTHZ_MODE=grants`.

#### Extraction version

With `outdated_extraction=true`, `limit` counts the documents that are examined, so an empty page is not the end: the list ends when `next_after` is null. The filter selects completed documents whose text or chunks were made by older rules than the current ones. Use it after an upgrade to find the documents to [bring up to date](deployment.md#documents-stored-before).

Every file type (`text`, `pdf`, `docx`, `doc`, `pptx`, `xlsx`, `csv`, `eml`, `odt`, `ods`, `png`, `jpeg`, `tiff`) has a number for the rules that extract, clean and split its text. A release that changes the text of the chunks of a type raises its number and names the type in the changelog. HTML, Markdown and text sent as JSON count as `text`. Settings such as the chunk size do not change the number.

A `.csv`, `.tsv` or `.eml` file that an earlier release stored as `text` is measured against the number of `csv` or `eml` and is therefore outdated. Upload it again and delete the old document. A text with the name `.odt` or `.ods` is not listed: an earlier release could not store a file of OpenDocument, so such a document is only a text with an unusual name.

`include_extraction=true` adds an `extraction` object to each summary, in the listing and in the document status:

| Field | Type | Description |
|---|---|---|
| `outdated` | bool | `true` for a completed document whose `version` is null or below the current number of its type |
| `version` | int or null | Number of the rules behind the text and the chunks; when two releases took part, the lower one |

`version` is null until the document completes. It stays null for documents from before 0.6.0, and for documents that a replica from before 0.6.0 accepted or processed during an upgrade. A [new cut](development.md#new-cut-of-stored-documents-scriptsrecut) sets the current number if only the splitting has changed since the text was read.

This loop prints the ID, type and name of every outdated document:

```sh
after=''
while :; do
  page=$(curl -fsS "localhost:8081/documents?outdated_extraction=true&limit=1000$after" \
    -H "X-Service-Token: dev-token") || break
  printf '%s' "$page" | jq -r '.documents[] | [.document_id, .file_type, .file_name] | @tsv'
  next=$(printf '%s' "$page" | jq -r '.next_after // empty')
  [ -n "$next" ] || break
  after="&after=$next"
done
```

A pass with `limit=1000` over 100,000 documents took 0.4 seconds, and over 1,000,000 documents 60 to 70 seconds. PostgreSQL ran in a container with 2 GB of memory, and no document was outdated.

In the Go client, `OutdatedDocuments` follows the pages to the end. `ListOptions.IncludeExtraction` and `DocumentOptions.IncludeExtraction` request the field. The MCP tool `quarry_list_documents` reads on with `outdated_extraction` until it has found `limit` documents or reached the end.

---

### POST /documents/search

Finds and counts the completed documents whose [stored metadata](#document-metadata) satisfies every condition, without a model. The list is complete and the numbers are exact. The request changes nothing.

- **Auth**: Required (`X-Service-Token`, plus a delegated bearer token in grants mode)
- **Content-Type**: `application/json`, following the [JSON body rules](#json-body-rules)
- **Body Limit**: 1,048,576 bytes

```sh
curl -X POST localhost:8081/documents/search \
  -H "X-Service-Token: dev-token" \
  -H "Content-Type: application/json" \
  -d '{
    "collection": "contracts",
    "filter_metadata": [
      {"key": "end_date", "op": "gte", "value": "2027-01-01"},
      {"key": "end_date", "op": "lte", "value": "2027-12-31"}
    ],
    "limit": 0
  }'
```

```json
{
  "documents": [],
  "count": 0,
  "total": 41,
  "not_completed": 1,
  "missing": [{"key": "end_date", "documents": 12}],
  "next_after": null
}
```

| Field | Type | Required | Description |
|---|---|---|---|
| `filter_metadata` | array of objects | yes | 1 to 8 [conditions](#metadata-filters), with the operators, limits and errors of `POST /query` |
| `after` | string | no | UUID cursor, exclusive: `next_after` of the page before |
| `collection` | string | no | Exact collection label; omitted or empty searches all collections |
| `filter_doc_type` | string | no | Exact document type; omitted or empty searches all types |
| `include_metadata` | bool | no | Adds the stored [metadata](#document-metadata) to each summary |
| `limit` | int | no | Page size from 0 to 100, 100 if omitted. With 0 the answer has only the numbers |

| Response field | Type | Description |
|---|---|---|
| `count` | int | Number of documents on this page |
| `documents` | array | [Document summaries](#get-documents) in ascending UUID order |
| `missing` | array | For each key of the conditions, the number of completed documents that a condition on it can never select |
| `next_after` | string or null | Cursor for the next page; null after the last one, and with `limit` 0 |
| `not_completed` | int | Matching documents that are still `processing` or have `failed`; neither listed nor part of `total` |
| `total` | int | Number of all matching completed documents, the same on every page unless documents change |

- **Documents without the field**: They never match, and `missing` counts them, so the answer shows what it cannot know. The count covers the same collection and type. It includes `null`, an object, an empty list, and a value of another type: a number stored as text counts as missing for a condition with a number.
- **One state**: The page and the numbers of an answer describe the same moment. The next page reads the store again, so its numbers can differ.
- **Pages**: Repeat the request with `after` until `next_after` is null. A document that matches during the whole time is returned exactly once, whatever happens to others. One that is stored or changed in between can be missing.
- **Size**: With `include_metadata`, a page also ends once its metadata text reaches 8 MiB.
- **Access**: Like `filter_metadata`, the search is not access control. Like `GET /documents`, it is not limited by `REQUIRE_DOCUMENT_ALLOWLIST`, which applies to queries only. Grants mode refuses it.

No index covers the metadata, so each page reads the metadata of every document of the collection and type. These searches share the [connections for broad searches](architecture.md#search-with-a-filter) with filtered queries, and wait for their turn within `QUERY_TIMEOUT`.

One page took this long on a busy test machine, with about 1.7 KB of metadata for each document and PostgreSQL in a container with 2 GB of memory:

| Search | Half of the calls | 95 percent |
|---|---|---|
| 100,000 documents, one or two conditions on one field | 222 ms | 287 to 399 ms |
| 100,000 documents, 8 conditions | 397 ms | 879 ms |

With 1,000,000 documents, which did not fit into that memory, a page took 4 to 22 seconds. Select a collection or a type there, use the largest `limit`, and ask for the numbers alone when you need no list.

| Status | Error Category | Condition |
|---|---|---|
| `400 Bad Request` | `validation` | Invalid condition, label, `limit` or `after`; no `filter_metadata`; body field in the address |
| `400 Bad Request` | `validation` | Grants mode: `filter_metadata is unavailable with AUTHZ_MODE=grants` |
| `401 Unauthorized` | `unauthorized` | Missing or invalid credentials |
| `403 Forbidden` | `forbidden` | The verified principal is inactive in grants mode (`access denied`) |
| `408 Request Timeout` | `timeout` | The body is not complete within `HTTP_READ_TIMEOUT` |
| `413 Payload Too Large` | `validation` | The body exceeds its limit |
| `415 Unsupported Media Type` | `validation` | Content-Type is not `application/json` |
| `500 Internal Server Error` | `internal` | Database query failure |
| `503 Service Unavailable` | `unavailable` | The document store cannot be read, or cannot search metadata |
| `504 Gateway Timeout` | `timeout` | The search did not end within `QUERY_TIMEOUT` or the `statement_timeout` of the database; add a collection or a type |

The Go client has `FindDocuments`, and the MCP tool `quarry_list_documents` takes the same [conditions](mcp.md#tools). A service from before this endpoint answers `405`.

---

### GET /documents/{doc_id}

Returns one document summary with the fields described above. Poll this endpoint after ingestion to observe completion or failure. Document content is excluded, and metadata is returned only on request.

- **Auth**: Required (`X-Service-Token`)
- **Response**: The document summary object (200 OK)

Use `include_extraction=true`, `include_incarnation=true`, `include_index_visibility=true`, `include_pdf_coverage=true` and `include_metadata=true` as for [inventory](#get-documents). The Go client reads any combination of the five with `GetDocumentWithOptions` and `DocumentOptions`, and keeps `GetDocumentWithIncarnation`, `GetDocumentWithIndexVisibility`, `GetDocumentWithPDFCoverage` and `GetDocumentWithIncarnationAndPDFCoverage`. For inventory, set `ListOptions.IncludeIndexVisibility`, `IncludePDFCoverage` or `IncludeMetadata` with either list method. The Go client reads metadata numbers as `float64` unless it is built with `WithExactMetadataNumbers`, which keeps every digit as a `json.Number` ([Go client](mcp.md#go-client)). The MCP tool `quarry_get_document` accepts all five arguments; `quarry_list_documents` accepts all but `include_metadata`. Older servers may omit these optional fields.

#### Ingestion attempts

While a document is `processing`, the answer has an object `ingestion` that tells how many attempts were made and when the next one may start. A document that is `completed` or `failed` has none, and nor has a listing.

The Go client returns the object in `DocumentSummary.Ingestion`, and `quarry_get_document` shows it; neither needs an option, and an older server omits it. Grants mode returns the same fields to a caller who can read the document. No field holds the text of an error, because it can name internal addresses; the cause stays in the log and, after the last attempt, in `last_error`.

| Field | Type | Description |
|---|---|---|
| `attempt` | int | Number of the present or last attempt, 0 before the first, never above `max_attempts` |
| `max_attempts` | int | Attempts before the document fails: [`INGEST_MAX_ATTEMPTS`](configuration.md#environment-variables) of the server that answers |
| `next_attempt_at` | string | RFC 3339 time from which the next attempt may start, absent while an attempt runs |

| Situation | `attempt` | `next_attempt_at` |
|---|---|---|
| An attempt runs, also while it waits for a rate limit or for text detection | Its number | Absent |
| An attempt failed and the document waits for a retry | The failed attempt | The time of the retry, in the future |
| Accepted or due, and no worker has taken it: see the reasons below | The last attempt, 0 before the first | The time it became due, in the past |
| An attempt found a server away and [does not count](architecture.md#documents-that-wait-for-a-server) | The attempt before it | The time from which the document can be tried again, in the future |
| A stopping server gave the document back and used no attempt | The attempt before it | The time of the release, in the past |
| A server stopped in the middle and its lease ended | The attempt that stopped | The end of the lease, in the past |

A time in the past means that the document is due and waits for a free worker. The caller has nothing to do, and sending the document again does not help. The more documents are in the queue, the longer the wait. If the same time stays for much longer than usual, the operator can look for one of these reasons:

- All workers are busy with other documents, or no server with a worker runs.
- The model server, the vector store or text detection is away, and the document [waits for it](architecture.md#documents-that-wait-for-a-server). It continues by itself when the server is back. The log names the server and the error.
- No running server can read the document, such as a scan when none has text detection.
- An earlier write of vectors ended without a known result. The document can then wait up to five minutes more.

After a server stopped in the middle, its document is due when the lease ends, at most [`INGEST_LEASE`](configuration.md#environment-variables) later. The next claim counts as a new attempt. When `attempt` equals `max_attempts`, no attempt is left, and that claim fails the document at once.

Use the same `INGEST_MAX_ATTEMPTS` on all servers. A server with a lower value shows its own limit, also for `attempt`, while another one still tries again. A `processing` document that has no job has no object.

| Status | Error Category | Condition |
|---|---|---|
| `400 Bad Request` | `validation` | `doc_id` is not a UUID, or `include_metadata` is requested in grants mode |
| `401 Unauthorized` | `unauthorized` | Missing or invalid `X-Service-Token` header |
| `403 Forbidden` | `forbidden` | The verified principal is inactive in grants mode |
| `404 Not Found` | `not_found` | The document does not exist or its [deletion](#checkpointed-deletion) has begun |
| `500 Internal Server Error` | `internal` | Database lookup failure |
| `503 Service Unavailable` | `unavailable` | The requested summary projection is unavailable, or the caller's policy changes across four consecutive grants-mode rechecks |
| `503 Service Unavailable` | `unavailable` | Grants mode cannot check the authorization: `authorization unavailable` |

---

### GET /documents/{doc_id}/file

Generates a presigned S3 URL for downloading the original uploaded file. Downloads are served as attachments using the stored filename and a content type derived from its extension. A file that the service reads has the type that its upload stored, and a `.tsv` file has `text/csv`.

- **Auth**: Required (`X-Service-Token`)
- **Parameters**: `doc_id` (path parameter, must be a valid UUID)

Response fields (200 OK):

| Field | Type | Description |
|---|---|---|
| `expires_in` | int | Requested lifetime in seconds, the upper bound for starting a download: 900, or in grants mode the whole seconds left on the credential if fewer |
| `url` | string | Presigned GET URL generated for the S3 object |

If the signing credentials have 60 seconds left when the URL is signed, S3 can accept new download requests for at most 60 seconds even though `expires_in` is 900. See the [S3 deployment guidance](deployment.md#aws-s3-original-file-storage) for credential and policy limits.

S3 must still be able to serve the object when the download starts. Deletion or lifecycle expiration can make it unavailable sooner. An object retained beyond the requested lifetime still needs a fresh URL. To obtain one, call this endpoint again with a currently authorized service token. The new URL is subject to the current S3 permissions and object availability.

Error Status Codes:

| Status | Error Category | Condition |
|---|---|---|
| `400 Bad Request` | `validation` | Invalid path or `doc_id` is not a valid UUID |
| `401 Unauthorized` | `unauthorized` | Missing or invalid `X-Service-Token` header |
| `403 Forbidden` | `forbidden` | The verified principal is inactive in grants mode (`access denied`) |
| `404 Not Found` | `not_found` | S3 storage is disabled, the requested document has no stored object key, or its [deletion](#checkpointed-deletion) has begun |
| `500 Internal Server Error` | `internal` | Database lookup failure, or signing the URL failed or took longer than 5 seconds |
| `503 Service Unavailable` | `unavailable` | Grants mode cannot check the authorization or sign the URL: `authorization unavailable`, `document file access is unavailable` or `file signing is unavailable` |

Example:

```sh
curl localhost:8081/documents/8a3e792c-5df6-4b6e-a612-4f7db4959db2/file \
  -H "X-Service-Token: ${SERVICE_TOKEN}"
```

---

### GET /documents/{doc_id}/text

Returns the whole text that the service stores for a completed document: the text sent as JSON, or the text read from an uploaded file. It is off unless the operator sets [`DOCUMENT_TEXT_DOWNLOAD=true`](configuration.md#authorization-and-tokens). To get the uploaded file itself, use [`GET /documents/{doc_id}/file`](#get-documentsdoc_idfile).

- **Auth**: Required (`X-Service-Token`)
- **Parameters**: `doc_id` (path parameter, must be a valid UUID)
- **Answer**: `text/plain; charset=utf-8`, at most 1,000,000 bytes, in one piece and not compressed

Response headers (200 OK):

| Header | Description |
|---|---|
| `Content-Length` | Size of the text in bytes |
| `ETag` | SHA-256 digest of the text in hexadecimal digits, in quotation marks. The service does not evaluate `If-None-Match` |
| `X-Document-Incarnation` | Incarnation of the document that the text belongs to. It differs from an earlier one when the document was deleted and stored again under its ID |

`HEAD` returns the same headers without the text. The text never appears in the access log.

| Status | Error Category | Condition |
|---|---|---|
| `400 Bad Request` | `validation` | `doc_id` is not a UUID, or grants mode, which records the refusal |
| `401 Unauthorized` | `unauthorized` | Missing or invalid `X-Service-Token` header |
| `403 Forbidden` | `forbidden` | `DOCUMENT_TEXT_DOWNLOAD` is off, or the verified principal is inactive in grants mode |
| `404 Not Found` | `not_found` | The document does not exist, is not completed, or its [deletion](#checkpointed-deletion) has begun. The answer does not say which |
| `500 Internal Server Error` | `internal` | Database lookup failure |
| `503 Service Unavailable` | `unavailable` | The document store is unavailable, or grants mode cannot check the authorization |

```sh
curl localhost:8081/documents/8a3e792c-5df6-4b6e-a612-4f7db4959db2/text \
  -H "X-Service-Token: ${SERVICE_TOKEN}"
```

The Go client has `DocumentText`, which checks the digest. No MCP tool uses this route.

---

### PATCH /documents/{doc_id}

Sets and removes [metadata](#document-metadata) fields of a stored document. Its text, chunks, vectors, incarnation and `updated_at` stay as they are, and nothing is embedded again.

- **Auth**: Required (`X-Service-Token`, plus a delegated bearer token in grants mode)
- **Parameters**: `doc_id` (path parameter, must be a valid UUID)
- **Content-Type**: `application/json`, following the [JSON body rules](#json-body-rules)
- **Body Limit**: 1,048,576 bytes

```sh
curl -X PATCH localhost:8081/documents/10000000-0000-4000-8000-000000000004 \
  -H "X-Service-Token: dev-token" \
  -H "Content-Type: application/json" \
  -d '{"set_metadata": {"department": "legal", "year": 2024}, "remove_metadata": ["draft"]}'
```

The answer has the stored metadata after the change:

```json
{
  "document_id": "10000000-0000-4000-8000-000000000004",
  "incarnation": "20000000-0000-4000-8000-000000000005",
  "metadata": {"doc_type": "contract", "department": "legal", "year": 2024}
}
```

| Field | Type | Description |
|---|---|---|
| `set_metadata` | object | Fields to write, with the [metadata limits](#api-reference) of an upload |
| `remove_metadata` | list of 1 to 100 strings | Names of fields to remove. A name that is not stored has no effect |

- **At least one field**: The request names one field to set or to remove. `null` for either list means the same as leaving it out.
- **Whole fields**: A field is replaced as a whole, also when it holds an object or a list. `null` is stored as a value; name the field in `remove_metadata` to remove it. Names are taken literally, so `a.b` is a field with that name.
- **Repeated names**: If `set_metadata` names a field twice, the last value counts, as in a JSON upload.
- **Service fields**: `doc_type` and `source_file` cannot be changed, also when a JSON upload brought its own `source_file`.
- **Size**: The metadata after the change is limited to 65,536 bytes, measured as at the upload. The `doc_type` that the service adds does not count.
- **Concurrent changes**: Changes to different fields never lose each other. For the same field, the last one wins.
- **Same document**: Send the document's incarnation in the optional `X-Document-Incarnation` header to refuse the change with 412 when another document was uploaded under the ID.
- **Repeating**: After a lost answer, send the same request again. A change to the values that are already stored writes nothing and returns 200.

The change is possible while the document is processing, completed or failed. A [filtered query](#metadata-filters) sent after the answer uses the new values. One that is already running, and whose document no longer matches, ends with `evidence_changed` and can be sent again. With shared content, all uploads that returned this document ID see the change.

| Status | Error Category | Condition |
|---|---|---|
| `400 Bad Request` | `validation` | Invalid ID, header, field or size; service field named; field in both lists; nothing to change |
| `400 Bad Request` | `validation` | Grants mode: `metadata changes are unavailable with AUTHZ_MODE=grants` |
| `401 Unauthorized` | `unauthorized` | Missing or invalid credentials |
| `403 Forbidden` | `forbidden` | The verified principal is inactive in grants mode (`access denied`) |
| `404 Not Found` | `not_found` | No such document, or its checkpointed deletion has begun |
| `408 Request Timeout` | `timeout` | The body is not complete within `HTTP_READ_TIMEOUT` |
| `409 Conflict` | `conflict` | An unfinished deletion can still remove the document |
| `412 Precondition Failed` | `precondition` | The stored document has another incarnation |
| `413 Payload Too Large` | `validation` | The body exceeds its limit |
| `415 Unsupported Media Type` | `validation` | Content-Type is not `application/json` |
| `503 Service Unavailable` | `busy` | Another operation kept the change waiting for 5 seconds, or no room for the decoded request; `Retry-After: 5` |
| `503 Service Unavailable` | `frozen` | Writers are paused; see [writer pause](#writer-pause) |
| `503 Service Unavailable` | `unavailable` | The document store cannot make the change |

A server from before this endpoint answers 405. During a rolling upgrade, send changes when every replica is upgraded.

---

### DELETE /documents/{doc_id}

Deletes a document and all related artifacts across Pinecone, S3, and PostgreSQL.

Once a checkpointed intent commits, cleanup continues after the caller disconnects, with a separate 60-second deadline. When a stored file exists but file storage is missing from the configuration, deletion returns `503 Service Unavailable` before removing any vectors or metadata.

- **Auth**: Required (`X-Service-Token`, plus a delegated bearer token in grants mode)
- **Parameters**: `doc_id` (path parameter, must be a valid UUID)
- **Request Body**: None

#### Grants mode

An active owner must read the document with `include_incarnation=true` and send its original `X-Document-Incarnation` on every attempt, including retries of an open intent or after a lost response. Go callers can use `Client.DeleteDocumentIncarnation`. An empty, repeated, zero or malformed header returns `400`. For an authorized live or deleting document, an unset deletion activation marker returns `412`. Once active, omission returns `428` and a different incarnation returns `412`. The presence of `release_held` is unsupported and returns `412`.

An active principal who cannot delete the document receives the same private `404` as for an absent UUID, with or without a valid qualifier. An absent UUID returns `200` only when the qualifier matches a finalized receipt for that active owner. If the UUID has a live replacement, the request is evaluated against the replacement and cannot acknowledge the earlier receipt. Missing or expired credentials return `401`, and disabled principals receive `403`.

#### Service mode

Request selectors in service mode:

- **`release_held`**: Accepts zero or one literal `true` or `false` query value. `release_held=true` selects verified hold release on the offline service that owns the in-memory index (requires a canonical `X-Document-Incarnation`, never removes a live document, and works in either activation mode without activating the database); `release_held=false` or omission selects ordinary deletion under its usual preconditions. Malformed query encoding, empty values, noncanonical spellings and duplicate `release_held` parameters return `400 Bad Request` without touching storage.
- **`X-Document-Incarnation`**: Reserved, including empty values, until the database activates [checkpointed deletion](#checkpointed-deletion).

During a mixed rollout, older endpoints may ignore `release_held` and `X-Document-Incarnation`. Keep the originally observed incarnation on every attempt of an incarnation-qualified operation, and send it only to an endpoint that enforces the qualifier. An ID-only DELETE addresses the document currently stored under `doc_id`.

An active [evaluation fixture](development.md#evidence-evaluation) returns `412 Precondition Failed` before removing any data. Use the receipt-qualified fixture endpoint for these IDs.

Deletion proceeds in this order.

1. Removes the legacy Pinecone document namespace (`doc_id`) when present.
2. Deletes untagged vector entries in the Pinecone default namespace where metadata `doc_id` matches.
3. Deletes the original uploaded file from S3 if an `s3_key` exists.
4. Deletes the document record from PostgreSQL (cascading foreign keys remove rows in `chunks` and `document_fingerprints`).
5. Repeats the untagged vector deletion by document ID after the PostgreSQL removal.

While a worker is writing untagged vectors of the document, the request changes nothing and returns `503` `busy` with `Retry-After: 5`, whichever vector store is in use. With the PostgreSQL vector store, ingestion writes the vectors when it completes the document, so a delete during ingestion normally succeeds. If a worker stopped during such a write and the document has not failed, the request returns `500` and keeps the document and its file.

A document whose vectors were written with [`HOSTED_VECTOR_MANIFEST`](configuration.md#environment-variables) differs in three ways. Steps 2 and 5 delete each unretired revision by the exact vector IDs its manifest recorded, and the document-wide deletion is skipped. The PostgreSQL removal hands every revision that is still unretired to the background sweeper, which deletes and verifies it after `HOSTED_VECTOR_DRAIN_DELAY`, so a write that was in flight at removal cannot leave a vector behind. A manifested write never sets the untagged-mutation marker, so the refusal above does not apply to it.

A vector or object-store failure before PostgreSQL removal returns `500 Internal Server Error` with the document record still present. A failure in the final vector sweep also returns `500`, after the record has been removed. While the UUID is absent, a subsequent ID-only DELETE returns `404` without retrying the sweep. If the UUID has been reused, the request targets the replacement. [Checkpointed deletion](#checkpointed-deletion) removes this window.

After deletion returns successfully, subsequent queries exclude the document from answers and scored chunks immediately, even while vector deletion is still propagating through the index.

Response fields (200 OK):

| Field | Type | Description |
|---|---|---|
| `deleted` | bool | Always `true` on successful deletion |
| `doc_id` | string | UUID of the deleted document |

Error Status Codes:

| Status | Error Category | Condition |
|---|---|---|
| `400 Bad Request` | `validation` | Invalid `doc_id`, query string, `release_held` or `X-Document-Incarnation`; details below |
| `401 Unauthorized` | `unauthorized` | Missing or invalid `X-Service-Token` header |
| `403 Forbidden` | `forbidden` | The principal is disabled in grants mode |
| `404 Not Found` | `not_found` | Document does not exist in PostgreSQL, or no matching deletion receipt covers the qualified request |
| `412 Precondition Failed` | `precondition` | Refused qualifier, `release_held=true` target or evaluation fixture; details below |
| `428 Precondition Required` | `precondition` | A live document was addressed without `X-Document-Incarnation` on an activated database, or `release_held=true` omitted `X-Document-Incarnation` |
| `500 Internal Server Error` | `internal` | Database query failure, unconfirmed intent commit outcome, or external deletion error in Pinecone or S3. Repeat the same request with the original incarnation |
| `503 Service Unavailable` | `storage` | A stored file or the document's vectors need a store that is not configured; no data is deleted |
| `503 Service Unavailable` | `busy` | Another request holds the cleanup claim, or this replica hit its guarded ID-only deletion limit (details below) |
| `503 Service Unavailable` | `frozen` | Writers are paused for a vector migration; no data is deleted. `Retry-After: 30` |
| `503 Service Unavailable` | `unavailable` | Mode or store unreadable, wrong vector generation, or scoped delete canceled; details below |

Additional error details for `DELETE /documents/{doc_id}`:

- `400` `validation`: Covers an invalid `doc_id`, malformed query string, invalid or duplicate `release_held`, or an empty, repeated or non-canonical `X-Document-Incarnation` on hold release or an activated database.
- `412` `precondition`: Covers incarnation-qualified deletion before activation, a non-matching incarnation, `release_held=true` targeting a live document, non-offline store, wrong owner or unmatched receipt, or an evaluation fixture.
- `503` `busy`: Nothing was changed; repeat the same request after `Retry-After: 5`. Guarded ID-only deletions over the replica limit return `too many concurrent deletions; retry later` (see [legacy deletion reservations](deployment.md#legacy-deletion-reservations)).
- `503` `unavailable`: Nothing was changed. Covers unreadable deletion mode or document store, a replica that does not serve the active vector generation (`Retry-After: 30` when the writer check or the authorization mode read failed), or a scoped request canceled before commit (`document deletion canceled`).

Example:

```sh
curl -X DELETE localhost:8081/documents/8a3e792c-5df6-4b6e-a612-4f7db4959db2 \
  -H "X-Service-Token: dev-token"
```

#### Checkpointed deletion

A database that has set its deletion activation marker uses checkpointed deletion. Only the explicit [activation command](deployment.md#activate-checkpointed-deletion) sets the marker, once. Startup, requests, cleanup and tests only read it, and a replica's local settings cannot override it. [`GET /deletion-mode`](#get-deletion-mode) reports it.

A request names the lifetime it observed in `X-Document-Incarnation`: read the value once with `include_incarnation=true`, then send the same canonical UUID on every attempt, including after a lost response. Qualifier outcomes:

- `400`: Empty, repeated or non-canonical `X-Document-Incarnation`.
- `404`: Absent UUID without a matching completed receipt.
- `412`: Supplied `X-Document-Incarnation` differs from the stored document.
- `428`: Missing `X-Document-Incarnation` for a live document.

Checkpointed deletion runs in three phases:

1. **Intent.** One short transaction locks the live row, checks the incarnation and required storage, records the exact source key and vector target, marks the document `deleting` and cancels its ingestion job.
   - From this commit, status and listings omit the document, file requests sign no new address (an earlier signature keeps its normal storage semantics), queries over JSON and SSE exclude it, and its worker can no longer complete or write vectors.
   - An upload supplying its `document_id` returns `409 Conflict`. Shared content no longer matches it, so a multipart duplicate stages its own source before acceptance.
   - On scoped deletions, a confirmed precommit cancellation or credential expiry leaves the document intact (`503` or `401`). If the intent `COMMIT` reply is lost, a bounded check verifies transaction status, writer identity, and exact `(document_id, incarnation)` receipt before resuming detached cleanup or returning a retryable `500` on an unconfirmed outcome or postcommit failure.
2. **Steps.** One request at a time holds a bounded claim, removes external artifacts, and records each acknowledged step.
   - By default, cleanup removes the historical per-document namespace where one exists, then the vectors of that incarnation, then the recorded source object.
   - For a document with manifested revisions, the vector step deletes each unretired revision by its recorded IDs and no namespace or document-wide deletion runs. A replica with `HOSTED_VECTOR_MANIFEST` disabled that resumes a manifested receipt skips the vector step and leaves unretired revisions for completion's trigger to hand to the drained cleanup queue, where a flag-enabled replica or `scripts/reconcile -apply` removes them.
   - A deletion that converted an [ID-only reservation](#id-only-deletion-across-activation) runs the cleanup that the reservation recorded instead, and completion hands the revisions to the drained cleanup queue.
   - Cleanup also waits for a worker vector write that is still in flight.
   - A step that fails or whose outcome is unknown stays pending; a step whose reply was lost is repeated, and an acknowledged step is never repeated. An elapsed claim lets another request resume, though it does not prove a provider settled an earlier request.
3. **Completion.** The document and its receipt are completed in one transaction. A later request with the same incarnation returns `200` while the UUID is absent, so it acknowledges a response that never arrived.

A deletion keeps its UUID reserved after it returns when it removed vectors written without an incarnation or when a worker write was never confirmed. Admission of that UUID returns `409` until the reservation is cleared. Vectors in the PostgreSQL vector store go with the document in the final transaction, so a completed deletion frees the UUID.

A retry through a configured object bucket or vector index that differs from the ones recorded at the intent fails with `500` before it touches either store.

#### ID-only deletion across activation

An ID-only request addresses the live document until the database activates checkpointed deletion, and a repeat after removal returns `404`. The request reserves its original lifetime before it mutates any external store, as [legacy deletion reservations](deployment.md#legacy-deletion-reservations) describe.

1. **Mode.** The request holds the activation lock shared while it checks the marker. Activation commits only after a healthy request has returned. A request that meets an activated database follows the activated contract: `428` for a live document and `404` for an absent one.
2. **Reservation.** Before it deletes a vector or the original file, the request commits a receipt for the observed incarnation, source object, vector backend and owner, stopping new worker leases and vector writes for the UUID. This applies to every vector store. A request refused before that commit has changed nothing.
   - Duplicate requests do not share a claim: one meeting a live claim returns `503` with `Retry-After`, while a released claim lets the same request resume.
   - A retry through a source bucket, vector index or vector backend that differs from the recorded ones fails with `500` before it touches either store, and the receipt keeps the original target.
3. **Completion.** The receipt is completed after the last external call returns, not when PostgreSQL removes the row. Losing the database session releases the lock but not the receipt, so admission of the UUID returns `409` until the call that made the effect completes it.
   - Hosted vectors written without an incarnation keep the UUID held after completion, and so does any hosted attempt that may have reached the provider, including one that a later automatic retry replaced with success.
   - A failure of the final call after the row was removed returns `500` and leaves the reservation unfinished, so the UUID stays reserved.
   - Vectors in the PostgreSQL vector store go with the row, so the commit that removes the row also completes the receipt and frees the UUID.
   - If the server stops or the file cannot be deleted, a receipt for the PostgreSQL vector store stays open and the document stays live. The next delete of the UUID finishes it, and so does the next server start, once the claim of the stopped server has ended (at most 60 seconds). A start removes only the lifetime that the receipt names, never a newer document under the same UUID.
4. **Offline vectors.** An in-memory index belongs to one process. That process serializes deletions per UUID, so a concurrent duplicate returns `503`, and only it completes the receipt, on a fresh database connection if its session was lost. Another service, or an empty index elsewhere, cannot clear it. A clean completion permits reuse at once.

While a reservation exists and the row is live, status and `GET /documents/{doc_id}/file` still succeed, and so does a same-content duplicate admission.

With the PostgreSQL vector store such an upload returns `409` instead, because the open deletion will still remove the document; without a `document_id` the content is stored as a new document.

An activated request that qualifies the original incarnation converts the reservation, keeps its hold and commits the visibility fence of [checkpointed deletion](#checkpointed-deletion). From that commit status and file requests return `404`, the signer is silent and a conflicting admission returns `409`. A reservation owned by another in-memory index is converted only by that index's service.

An incarnation-qualified request while the database is inactive returns `412` and deletes nothing. Send qualified requests only after every endpoint in the pool enforces the header, since an older endpoint ignores it.

---

### GET /deletion-mode

Reports whether the database the service itself uses has activated [checkpointed deletion](#checkpointed-deletion). The answer comes from the database marker, so it describes the deployment that replies.

- **Auth**: Required (`X-Service-Token`) in every authorization mode. The response discloses no document, so no delegated credential is needed.

Response fields (200 OK):

| Field | Type | Description |
|---|---|---|
| `deletion_mode` | string | `inactive` before activation, `active` afterwards |

Error Status Codes:

| Status | Error Category | Condition |
|---|---|---|
| `401 Unauthorized` | `unauthorized` | Missing or invalid `X-Service-Token` header |
| `503 Service Unavailable` | `unavailable` | The database could not be read. No mode is assumed and nothing was changed |

Tools that write documents check this mode before their first ingest, because their cleanup needs a saved incarnation. See the [staging procedure](deployment.md#smoke-testing-a-staging-deployment).

Example:

```sh
curl localhost:8081/deletion-mode -H "X-Service-Token: dev-token"
```
