# API Reference

The [OpenAPI 3.1 description](openapi.yaml) provides machine-readable routes and
payload schemas. This reference owns endpoint behavior and limits.

The API uses `Content-Type: application/json` by default. See
[Streamed query answers](#streamed-query-answers) for the event-stream contract.
The standard JSON error envelope has this structure.

```json
{
  "error": "<error_category>",
  "message": "<descriptive_message>"
}
```

File content verification and extraction errors also include a stable `code`
field. Their messages are fixed; parser details are recorded in service logs.

JSON request bodies must be objects. Unknown request fields and duplicate
top-level keys return 400 with `unknown field "<name>"` or
`duplicate field "<name>"`. Trailing data after the object also returns 400.

Document labels (`doc_type`, `filter_doc_type` and `collection`) must be valid
UTF-8, are trimmed and normalized to Unicode NFC, limited to 128 UTF-8 bytes,
and must contain no control or Unicode format characters, including NUL. An
empty `doc_type` uses the default `document`; an empty query filter imposes no
document type restriction. On ingestion, an omitted or empty `collection` selects
the default collection (`""`); on queries and listings it imposes no collection
restriction.

Metadata is stored only in PostgreSQL. Its serialized JSON representation is
limited to 65,536 bytes (64 KiB), including JSON escaping, with at most eight
nested object or array levels counting the root object as level one. Keys and
string values must contain no NUL characters. Arbitrary metadata keys are
accepted; they do not become vector search filters.

## Request IDs

Send an optional `X-Request-ID` header to correlate a request with its logs. The
service accepts 1 to 128 ASCII letters, digits, periods, underscores, colons or
hyphens (`^[A-Za-z0-9._:-]{1,128}$`). Missing or invalid values are replaced with
a generated UUIDv7. Every response echoes the accepted or generated value in
`X-Request-ID`, including authentication errors and probe responses. Access logs
and recovered panic logs include the same value as `request_id`.

## Authentication

When `SERVICE_TOKEN` or `SERVICE_TOKENS` is configured, all mutating and sensitive endpoints require the `X-Service-Token` HTTP header matching any configured token:

- `POST /ingest`
- `POST /query`
- `GET /documents`
- `GET /documents/{doc_id}`
- `GET /documents/{doc_id}/file`
- `DELETE /documents/{doc_id}`
- `GET /deletion-mode`

Requests missing or presenting an empty or incorrect token receive `401 Unauthorized`. Each request hashes the header with SHA-256 and compares it against every configured digest in constant time, without stopping at a match. An empty combined token list is allowed only in offline mode and leaves service routes open.

`GET /deletion-mode` needs only the service token in every authorization mode.

When `AUTHZ_MODE=grants`, all six data routes (`POST /ingest`, `POST /query`, `GET /documents`, `GET /documents/{doc_id}`, `GET /documents/{doc_id}/file`, `DELETE /documents/{doc_id}`) also require a valid delegated `Authorization: Bearer <jwt>` credential verified against `AUTHZ_ISSUER`, `AUTHZ_AUDIENCE`, and `AUTHZ_JWKS_FILE`, fail closed with `403` for unprovisioned or disabled principals and unauthorized operations (`not_found` is returned for unauthorized status/file lookups where existence would leak), fail closed with `503` on verifier unavailability, audit failure, or corpus mode mismatch, and disable `/evaluation/fixtures*` (`503`). `POST /query` returns `422 scope_too_large` when a membership-filtered store scope exceeds `MAX_ALLOWED_DOCUMENT_IDS`.

The `GET /livez`, `GET /readyz` and `GET /health` endpoints are public and do not require authentication. In `AUTHZ_MODE=grants` (and whenever the database records a corpus mode marker), `GET /readyz` also checks that PostgreSQL's `grant_catalog_corpus_authz_mode()` matches the replica's `AUTHZ_MODE` and (in `grants` mode) that the local JWKS trust file is valid (`503 unavailable` otherwise). To change service tokens without downtime, follow [Service Token Rotation](deployment.md#service-token-rotation).

See [subject identity](grant-catalog.md#subject-identity) and [corpus cutover](grant-catalog.md#corpus-cutover-and-security-audit) for delegated credential details.

---

## Endpoints

### GET /livez

Returns HTTP 200 with `{"status":"ok"}` while the HTTP server is serving requests, including during the shutdown drain delay. It makes no dependency calls. Use this endpoint for startup and liveness checks.

### GET /readyz

Returns HTTP 200 with `{"status":"ready"}` when the cached PostgreSQL check succeeds. Returns HTTP 503 with `{"status":"unavailable"}` when PostgreSQL is unreachable, or `{"status":"draining"}` during shutdown. Vector index and file storage failures do not fail readiness. Use this endpoint for readiness checks.

### GET /health

Returns cached diagnostic status for backing data stores. Results are shared with readiness and may be up to [`HEALTH_CACHE_TTL`](configuration.md#environment-variables) old. On expiry, concurrent callers share one refresh, with checks running concurrently under separate 5-second timeouts. Use this endpoint for diagnostics.

- **Method**: `GET`
- **Path**: `/health`
- **Auth**: None (public)
- **Request Body**: None

#### Responses

- **200 OK**: All dependency probes responded within the 5-second timeout.
- **503 Service Unavailable**: One or more backing stores failed to respond within the timeout.

Response payload fields:

| Field | Type | Description |
|---|---|---|
| `status` | string | `"ok"` if all dependencies respond, or `"degraded"` if any probe fails |
| `pinecone` | string | `"ok"` or `"unreachable"` |
| `postgres` | string | `"ok"` or `"unreachable"` |
| `neon` | string | Deprecated alias of `postgres`, retained for compatibility |
| `s3` | string | `"ok"` or `"unreachable"`; `"ok"` when file storage is disabled |

#### Example

```sh
curl localhost:8081/health
```

---

### POST /ingest

Ingests textual content or document files for chunking, embedding, vector indexing, and relational storage. HTTP 202 means the parsed content or [pending OCR input](#image-only-pdf-ocr) and ingestion job have committed to PostgreSQL and survive restarts. Processing completes asynchronously. Content NUL characters are removed before validation and fingerprinting; metadata keys or values containing NUL return 400 `metadata must not contain NUL characters`.

A document's `status` becomes `completed` after its vectors and chunks are stored and search returns its last vector. When the [visibility wait](architecture.md#ingestion-stages) is disabled or ends first, the document completes anyway and can take a moment to become searchable.

- **Method**: `POST`
- **Path**: `/ingest`
- **Auth**: Required (`X-Service-Token`)

#### Document identity

A supplied `document_id` is retained in canonical UUID form. Reusing it with
the same content and collection follows the [retry rules](#queue-admission-and-retries).
Reusing an ID with different content or collection returns 409 `conflict`
with message `document_id already exists with different content`.
Existing documents are never overwritten.

When a release changes how a file format is extracted, existing documents keep
their stored text, chunks and vectors and are not extracted or embedded again.
Uploading an affected file again under its existing `document_id` returns 409,
also when retrying a failed document, and an upload without an ID is stored as
a new document. Upload it with a new ID and delete the old document once the
replacement has completed. Deleting first and reusing the ID can return 409,
because a deletion can keep the ID
[reserved](#id-only-deletion-across-activation).

When `document_id` is empty or omitted, a deployment using the default
`collection` policy may return the ID of a document registered for shared
matching with the same content and collection. With `off`, each accepted
upload without an explicit ID receives a new UUID. Documents accepted with
`off` remain excluded from content matching when the policy changes.
Document lookup or acceptance failures return 503 `unavailable`.

#### Queue admission and retries

New documents and retries of failed documents each require a slot in the
[persisted ingestion queue](configuration.md#environment-variables). At or above
the queue limit, either request returns 503 with error category
`queue` and `Retry-After: 30`. A rejected retry leaves the failed document and
its stored error intact. When a slot opens, a successful retry returns 202 and
requeues the same document UUID.

In-flight duplicates return 202 `processing` and completed duplicates return
200 `already_ingested`, both with the existing UUID, even when the queue is full.

#### Writer pause

While an operator [freezes writers](deployment.md#changing-models-or-vector-stores)
for a vector migration, every ingestion and deletion request returns 503 with
error category `frozen` and `Retry-After: 30`. An ingestion request stores
nothing, including a duplicate, and removes an upload's source object; a
deletion removes nothing. Queries, listings and downloads continue.

#### Variant A: JSON Request

- **Content-Type**: `application/json` (accepts standard parameters such as `charset=utf-8`)
- **Body Limit**: 8,097,152 bytes (six times the decoded-content limit plus 2 MiB of overhead)

Request fields:

| Field | Type | Required | Description |
|---|---|---|---|
| `content` | string | yes | Document text content (maximum 1,000,000 bytes after JSON decoding) |
| `collection` | string | no | Collection label, using the label rules above |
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
| `400 Bad Request` | `validation` | Content field missing, empty, blank whitespace, or exceeding 1,000,000 decoded bytes; malformed JSON, unknown fields, duplicate top-level keys or trailing data; invalid label or metadata; non-empty `document_id` is not a UUID (`document_id must be a UUID`) |
| `401 Unauthorized` | `unauthorized` | Missing or invalid `X-Service-Token` header |
| `409 Conflict` | `conflict` | Supplied `document_id` already exists with different content or collection |
| `413 Payload Too Large` | `validation` | JSON request payload exceeds 8,097,152 bytes |
| `415 Unsupported Media Type` | `validation` | Content-Type is not `application/json` or `multipart/form-data` |
| `503 Service Unavailable` | `queue` | See [queue admission and retries](#queue-admission-and-retries) |
| `503 Service Unavailable` | `frozen` | Writers are paused; see [writer pause](#writer-pause) |
| `503 Service Unavailable` | `unavailable` | Document lookup or atomic acceptance failed |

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

#### Variant B: Multipart Form Upload

- **Content-Type**: `multipart/form-data`
- **Body Limit**: Bounded by [`MAX_UPLOAD_BYTES`](configuration.md#environment-variables)

Form fields:

| Field | Type | Required | Description |
|---|---|---|---|
| `file` | file binary | yes | File to extract and ingest. Accepted formats: PDF, DOCX, DOC and UTF-8 or BOM-marked UTF-16 plain text (`.txt`, `.md`, `.markdown`) |
| `collection` | string | no | Collection label with the same scope, default and validation rules as JSON ingestion |
| `doc_type` | string | no | Document category label. Defaults to `"document"` if omitted |
| `document_id` | string | no | Optional document UUID. Malformed non-empty values return 400. See [document identity](#document-identity). |
| `metadata` | JSON object string | no | Optional metadata with the same limits as JSON ingestion; duplicate top-level keys and trailing data return 400. The stored object includes `source_file` set to the uploaded filename, overriding a caller value, and must still fit the size limit |

Fields come only from the multipart body, and each field, including `file`, may
appear once; a repeated field returns 400. A query parameter named
`document_id`, `doc_type`, `collection` or `metadata` returns 400 with
`<field> must be sent as a form field`, even with an empty value, and so does a
query string that cannot be parsed. Other query parameters are ignored. The
check runs before the upload takes a slot, with a service token alone and with
a subject.

Uploads are identified by content. A file that starts with a PDF header is a
PDF. A PDF header later in the first 1,024 bytes identifies a PDF only when the
file is not plain text or ends with the PDF end-of-file marker, so text can
quote one; a PDF whose header is not at the first byte is identified but cannot
be read, and returns 422. DOCX packages must contain a main document part or an
officeDocument relationship; DOC files must contain a WordDocument entry.
Plain text requires valid UTF-8 without NUL in an 8 KiB sample, or a UTF-16 BOM.
Known extensions must match the detected format; mismatches return 415. Files
with no extension or an unknown extension use the detected format. Content
that cannot be identified returns 415.

Plain text is decoded in process. Extraction strips a UTF-8 BOM, decodes
BOM-marked UTF-16, replaces invalid encoding sequences, removes NUL and trims
surrounding whitespace. The decoded text must fit the 1,000,000-byte limit.
Decoding is a single pass that keeps at most that much text, whatever the size
of the upload.
PDF, DOCX and DOC extraction uses an isolated process.

Outside the [mixed OCR](#mixed-pdf-ocr) and [layout](#pdf-layout-analysis)
modes, PDF text includes the text of forms that a page draws, and images,
including inline images, are skipped. A page that cannot be interpreted fails
the whole upload with `unparseable`. Text in composite fonts that have neither
a Unicode map nor a Unicode-based predefined encoding cannot be decoded and is
left out; when that is all the text of a page, the server logs a warning with
the number of such pages.

DOCX uploads use the deployment's [story selection](#docx-story-selection).

See [Word binary extraction](#word-binary-extraction) for `.doc` support.

Multipart uploads follow the same [document identity rules](#document-identity),
using extracted text or a PDF source identity in [image-only](#image-only-pdf-ocr)
or [mixed](#mixed-pdf-ocr) OCR mode.
A configured source store must accept the original file before a new document
is accepted. In collection mode, the service can resolve an explicit UUID or a
shared match before uploading a source. Each PUT uses a unique object key.
Cleanup uses best-effort deletion for objects confirmed unused and retains
objects when ownership is uncertain. The response is sent before that
cleanup, with `Connection: close`. With the
[source upload journal](deployment.md#source-upload-journal), an upload that
acceptance never adopts is reclaimed later instead of being retained.

Error Status Codes:

| Status | Error Category | Condition |
|---|---|---|
| `400 Bad Request` | `validation` | Form `file` part missing, repeated or unreadable; a repeated form field; a query parameter named like a form field; a query string that cannot be parsed; invalid label or metadata; non-empty `document_id` is not a UUID |
| `401 Unauthorized` | `unauthorized` | Missing or invalid `X-Service-Token` header |
| `409 Conflict` | `conflict` | Supplied `document_id` already exists with different extracted text, OCR input or collection, or a [mixed PDF retry](#mixed-pdf-ocr) requires its existing UUID or result expiry |
| `413 Payload Too Large` | `validation` | Upload exceeds `MAX_UPLOAD_BYTES` |
| `415 Unsupported Media Type` | `extraction` | Extension and content disagree, or content has no supported type |
| `422 Unprocessable Entity` | `extraction` | File parsing failed or exceeded the [extraction limits](architecture.md#extraction-boundaries) |
| `422 Unprocessable Entity` | `extraction` | Isolated parser failure: `document could not be parsed`; extraction timeout: `document extraction exceeded the time limit` |
| `503 Service Unavailable` | `busy` | All upload slots remain occupied beyond `EXTRACT_QUEUE_TIMEOUT`: `too many concurrent uploads`, with `Retry-After: 5` |
| `503 Service Unavailable` | `extraction` | The extraction child cannot be started or cannot set its memory limit: `document extraction is unavailable` |
| `503 Service Unavailable` | `storage` | Source upload failed: `source file storage is unavailable`; `Retry-After: 30` |
| `503 Service Unavailable` | `storage` | With the source upload journal, reclamation claimed the upload before acceptance: `source file upload expired before acceptance; retry the upload`; `Retry-After: 30` |
| `503 Service Unavailable` | `queue` | See [queue admission and retries](#queue-admission-and-retries) |
| `503 Service Unavailable` | `frozen` | Writers are paused; see [writer pause](#writer-pause) |
| `503 Service Unavailable` | `unavailable` | Document lookup or atomic acceptance failed |

Content verification and extraction error codes:

| Code | Status | Fixed message |
|---|---|---|
| `type_mismatch` | 415 | `file extension does not match its content` |
| `unsupported_type` | 415 | `unsupported file type; accepted formats: pdf, docx, doc, txt, md, markdown` |
| `too_large` | 422 | `extracted text exceeds the size limit` |
| `timeout` | 422 | `document extraction exceeded the time limit` |
| `unparseable` | 422 | `document could not be parsed` |
| `no_text` | 422 | `document contains no readable text` |
| `encrypted` | 422 | `encrypted documents are not supported` |
| `unsupported_version` | 422 | `document version is not supported` |
| `unavailable` | 503 | `document extraction is unavailable` |

With OCR disabled, a PDF without a readable text layer returns 422 with
`{"error":"extraction","message":"document contains no readable text","code":"no_text"}`.

Example:

```sh
curl -X POST localhost:8081/ingest \
  -H "X-Service-Token: dev-token" \
  -F "file=@technical_paper.pdf" \
  -F "doc_type=research" \
  -F 'metadata={"author":"research-team"}'
```

#### DOCX story selection

The service extracts selected stories from transitional and strict Open XML
documents. Body extraction includes text boxes. The parser follows internal
relationships to related stories, including renamed notes. For older packages
without a main-part relationship table, it also recognizes conventional notes
alongside `word/document.xml`.

Paragraphs are separated by a blank line and line breaks within a paragraph by
a newline. Cells of one table row are separated by tabs, and each row starts a
new paragraph. An empty cell adds nothing to its row. Paragraphs within a cell,
nested tables and text boxes keep their own paragraphs. Positional tabs become
tab characters. Equations are extracted as linear text in document order: `/`
separates a numerator from its denominator, `^` and `_` introduce superscripts
and subscripts, `√` precedes a radicand after any degree, delimiters and n-ary
operators keep their characters, matrix cells are separated by spaces, and
matrix and equation-array rows by `; `. An argument without text adds no
separator, and a structure removed by a tracked deletion adds nothing. A space
keeps the digits of neighboring parts apart, so one and a half reads `1 1/2`.
Accents, bars and other formatting are not reproduced, and compound arguments
are not parenthesized, so the quadratic formula reads `x=-b±√b^2-4ac/2a`.
Superscript and subscript formatting set on a run uses the same marks. A
superscript that starts with a digit or sign is preceded by `^` when it
directly follows other text, and such a subscript is preceded by `_` only after
a digit, so 10 with a raised 2 reads `10^2`, a note mark after 1998 reads
`1998^1` and a raised -19 reads `10^-19`. Subscripts after letters and scripts
that start with a letter keep their written form, as in `H2O`, `1st` and `2e`,
and digits on either side of a script stay apart. Alignment inherited from a
style and raised or lowered text are not read.

Headers and footers come from section references. The parser includes a shared
part once, in order of first reference within each story type. Comment
selection follows live anchors in the body, section headers and footers, and
referenced notes, even when their prose is excluded from the output. Tracked
deletions, moved-from content and notes referenced only by deleted text are
skipped. Unknown ignorable markup contributes content only when its children
are marked for processing, and an element or selected branch that must
understand a namespace the parser does not support fails the upload. Deleted
and moved-away paragraph marks join adjacent paragraphs through content
controls and other wrappers, but not across a table, table cell, text box,
note or comment boundary. Output groups body, footnotes, endnotes, headers,
footers and comments in that order. Each readable header, footer and comment
has its own text block labeled `[DOCX header]`, `[DOCX footer]` or
`[DOCX comment]`. Comment authors, initials, dates and IDs are excluded. Enable
comments only where annotations are intended for indexing.

An absent optional story is skipped. An unsafe or conflicting relationship,
a missing target part, an unresolved reference to a selected comment or
malformed XML fails extraction before the document is accepted.

Changes to [`DOCX_STORIES`](configuration.md#environment-variables) apply to
new uploads. To reprocess an existing document under a different selection,
upload the original file again. If the extracted text changes, use a new
document ID or delete the old document before reusing its ID. The
[document identity rules](#document-identity) apply to the newly extracted
text in its collection.

#### Word binary extraction

`.doc` extraction supports the Word 97–2003 format and its Word 2007 binary
revision. Word 6/95 and encrypted documents
return 422. Files that macOS writes with an allocation table of up to 108
sectors that omits the last sectors are read; any other file whose text or
directory leaves the table returns 422. By default, extraction returns body
text. Optional stories selected
through [`DOC_STORIES`](configuration.md#environment-variables) appear in
labeled sections after the body. Empty stories are omitted. Repeated headers
and footers appear once per section label. Comments require explicit opt-in.
All selected text and section headings share the extraction limit. Separator
stories, text boxes, comment author metadata, and field instructions are omitted.
Selecting stories also requires a recognized document version and consistent
story indexes, so a document accepted with the default profile can return 422.
Paragraph marks and page or section breaks become a blank line, and
consecutive empty paragraphs yield one. Line breaks become newlines. Table
cell and row-end marks become tabs, because the text does not distinguish a
row end from an empty cell, so the rows of a table share one paragraph.
Text removed by a tracked deletion or moved away is skipped, as are notes and
comments whose reference was deleted; inserted text is kept. A deleted paragraph
mark, section break or page break joins two paragraphs, except where the next
mark ends a table cell, and a deleted table row leaves its tabs. When the first
cell of the table holds several paragraphs, the text before the table still
joins it.
Superscript and subscript formatting set on characters uses the marks of
[DOCX extraction](#docx-story-selection), so 10 with a raised 2 reads `10^2`.
Alignment from a character style, formatting and deletions stored by fast saves,
and raised or lowered text are not read. When the character properties cannot be
read, the text is extracted as written, including deleted text.

Changes to `DOC_STORIES` apply to subsequent uploads. Existing documents continue
to serve their indexed text. If the extracted text is identical after a profile
change, the upload follows the existing [identity rules](#document-identity).
If the text changes, an upload using the old UUID returns 409. Use a new UUID
for explicitly addressed reingestion. For uploads that omit `document_id`, see
[document identity](#document-identity). Keep the existing document and source
until the desired replacement has completed, then delete the old UUID if it is
no longer needed.

#### Image-only PDF OCR

With [OCR enabled](configuration.md#environment-variables), a PDF whose parser
returns `no_text` (fewer than 10 bytes of embedded text after trimming
whitespace) qualifies for OCR. Newly accepted OCR jobs return HTTP 202
`processing` after the source file is saved to S3. Duplicate requests follow
the [document identity rules](#document-identity). PDFs with at least 10 bytes of trimmed embedded text,
including partly scanned documents, are ingested from that text without OCR.
PostgreSQL initially stores empty content and `text_source = 'ocr_pending'`.
The original PDF bytes determine content identity even after text detection.
When acceptance requires an original that cannot be stored, the API returns
503 `storage`.

During ingestion, Textract text detection runs against that original while the
job lease is renewed. All result pages are read; detected lines are ordered by
page, then top and left position, and joined with newlines. The detected content
and preview are saved with `text_source = 'ocr'` before chunking, embedding and
indexing. A retry uses saved text when available, and retries before persistence
reuse the detection request for that S3 object. A requeued failed document
reuses the same original and request, so a failed detection can return the same
result; delete the document and upload it again to request a new detection. Empty results fail ingestion with
`last_error = 'no_text'`; partial or failed detection and document or decoded-text
limit errors also fail ingestion. Poll [document status](#get-documentsdoc_id)
for the outcome. The decoded-text limit above still applies; provider limits,
permissions and billing are described in [deployment](deployment.md#optional-pdf-ocr).

#### Mixed PDF OCR

In [mixed mode](configuration.md#environment-variables), the isolated parser
checks every page before a source is accepted. Clean digital PDFs, including
text in Form XObjects, fonts selected through graphics-state dictionaries and
simple layout rules, go directly to ingestion. When
any page needs detection, Textract receives the full original. Raw, Flate and
ASCII85 samples—including the default Flate predictor with or without an explicit
setting—are decoded and checked against the declared dimensions and the
decoded-stream budget in the
[extraction limits](architecture.md#extraction-boundaries). Baseline, extended
and progressive JPEG images with `DCTDecode` as the only filter (optionally with
`ColorTransform` 0 or 1), 8-bit samples and one, three or four components are
checked without decoding pixels: Quarry verifies the marker structure through
the end-of-image marker—skipping bounded runs of extraneous non-marker bytes
between segments (up to 64 bytes per gap and 256 bytes per image)—and requires
the frame's dimensions and components to match the image dictionary. Device, indexed (non-JPEG) and ICC-based color
spaces with one, three or four components are supported. Inline images, JPEG in
encrypted PDFs, arithmetic, lossless, hierarchical and 12-bit JPEG, JPEG 2000,
JBIG2, CCITT and other unverifiable streams return an extraction error before
submission.

Quarry selects at most one text source per page and preserves page order. An
embedded page is considered readable with at least 10 trimmed UTF-8 bytes and
four Unicode letters after excluding running page labels. This applies across
scripts. Decoding loss leaves the readable portions available and marks the
page unresolved. Printable free-text annotations with nonblank text and no
appearance stream also leave the page unresolved. Their detected text can
contribute with partial coverage. Hidden annotations and blank pages contribute
no text.

Quarry keeps usable embedded text on pages with ambiguous imagery and reports
partial coverage. These pages alone do not trigger a Textract request. A sparse
overlay can use substantive OCR text while retaining partial coverage. Detection
that returns only running page labels also leaves coverage partial. A page with
no recognized lines can include unsupported handwriting. The stored page
result distinguishes it from a blank page, a missing provider page, or a provider
warning.

Selected [document summaries](#get-documents) report `pdf_coverage` for documents
accepted under mixed PDF OCR or [PDF layout analysis](#pdf-layout-analysis).
`pending` means extraction has yet to be saved, `complete` means all pages
resolved cleanly, `partial` means some pages remain unresolved under mixed OCR
or were flagged during layout analysis (rotated text beyond 10° or vertical
baselines, unlinked lines, unmatched layout tables, ambiguous table spans,
missing or unrecognized pages, or provider warnings), and `failed` means
extraction ended without a saved result. Per-page statuses and reasons are
persisted in `document_pdf_extractions` and are not returned in API responses.
Ingestion can complete with usable partial text. It fails with `no_text` when
the selected text has fewer than 10 trimmed UTF-8 bytes. Coverage describes
extraction evidence, and the ingestion status separately tracks indexing.

The collection, original bytes and versioned extraction policy determine mixed
PDF identity. Matching explicit UUID retries work across both modes on updated
replicas. Quarry checks the stored collection and policy, using original bytes
for mixed or legacy OCR identities and bounded legacy extraction for historical
parser identities.
For collection-wide uploads without a UUID, mixed mode matches existing mixed
or legacy OCR identities by original bytes before inspecting the PDF. On a miss
for a clean digital PDF, Quarry checks the
historical identity using the bounded legacy parser. If that parser fails for any
reason other than finding no text, the request returns the extraction error
before any source or document is stored, and the upload can be retried. To
upgrade an existing completed document, delete it and submit the source again.

Automatic retries reuse the same object and provider token for up to seven days
from the first start intent. Completed detection is saved before indexing, so
an indexing retry uses the saved text. Resubmit the same PDF and its existing
`document_id` to retry a terminal detection failure. When the prior result
expires, the retry creates a fresh provider token. Quarry measures this expiry
from the first acknowledged start, or uses the latest possible start when the
provider response is unknown. An unusable partial result or expired automatic
window returns 409 until this later expiry and an explicit UUID retry.

#### PDF layout analysis

Set [`PDF_LAYOUT_MODE=textract`](configuration.md#environment-variables) to
extract reading-order paragraphs and structured tables from eligible new PDFs,
including born-digital pages (all-blank PDFs are rejected with `422` before
object storage). Offline execution (`GO_RAG_FAKE_MODE=true`) invokes neither S3
nor Textract.

The worker submits one Textract `StartDocumentAnalysis` operation with `LAYOUT`
and `TABLES` features using the persisted seven-day `ClientRequestToken` window
and never starts `StartDocumentTextDetection` for layout jobs. Paginated
responses are collected into a bounded block graph before resolving
cross-page relationships and rejecting missing block IDs, dangling
relationships, cycles, repeated pagination tokens, over-limit spans and
decoded bytes, or decode work beyond a budget proportional to the size of the
response.

Layout reconstruction emits paragraphs in provider reading order, skips running
page-number labels, preserves captions and table titles/footers, and formats
tables as labeled rows with resolved column headers (including merged headers)
while preserving the input language, normalizing untrusted cell text, and
escaping cell boundaries (`\` and `|`). Text rotated more than 10° from
horizontal (or with vertical baselines), unlinked lines, unmatched layout
tables, ambiguous table spans, and provider warnings mark the affected page
`partial` with a stored reason. Extractor profile `quarry.pdf.layout.v1` and
page provenance persist in `document_pdf_extractions` (`pdf_coverage`), and
chunks carry document-scoped `pages`, `table_ids`, and `row_ids` coordinates in
vector metadata and query responses across the in-memory, Pinecone, and
PostgreSQL (`VECTOR_STORE=postgres`) vector stores. Legacy rows and non-layout
documents leave these fields unset and omit them from responses.

Existing documents continue serving their previously indexed text. Reprocessing
an existing document under `PDF_LAYOUT_MODE=textract` requires deleting the
document first or uploading with a new `document_id`; reusing an existing
`document_id` from a different extraction profile returns `409 Conflict`.

---

### POST /query

Executes vector similarity search and returns a grounded answer or selected excerpts.
Before routing or selecting evidence, PostgreSQL checks each hit against the
current completed document, caller scope, chunk identity and text. New Pinecone
and memory vectors carry the document incarnation at write time. Historical untagged
hits are accepted only for a document version whose untagged state PostgreSQL had
committed before searching.
pgvector reads the incarnation with the score. The service rechecks the accepted
incarnations before releasing evidence. Responses identify chunks by their
logical IDs.

- **Method**: `POST`
- **Path**: `/query`
- **Auth**: Required (`X-Service-Token`)
- **Content-Type**: `application/json`
- **Body Limit**: 1 MiB (1,048,576 bytes)

Request fields:

| Field | Type | Required | Description |
|---|---|---|---|
| `query` | string | yes | Natural-language query string (1 to 10,000 decoded bytes) |
| `mode` | string | no | Retrieval mode: `"auto"` (default), `"local"`, or `"global"`. Case-insensitive. Automatic routing follows [`ROUTING_POLICY`](configuration.md#environment-variables). Explicit `local` answers mainly from the most relevant authorized document, topped up from the authorized scope when that document has fewer visible matching chunks than three or `max_chunks`, whichever is smaller. That document's chunks come first, followed by the top-up. With no visible candidate, `local` uses `global`. Explicit `global` skips the routing probe. |
| `answer_mode` | string | no | `generated` or `evidence`. See [evidence-only queries](#evidence-only-queries) for the deployed default and evidence response |
| `filter_doc_type` | string | no | Restricts vector retrieval to chunks matching the given `doc_type`, using the label normalization and limits above |
| `collection` | string | no | Exact collection label, using the label rules above; omitted or empty searches all collections. Applied inside vector retrieval and routing, then checked against completed PostgreSQL documents. Intersects the type filter and document allowlist; vectors written before collection filtering need the [collection metadata backfill](development.md#collection-metadata-backfill) |
| `max_chunks` | int | no | Requested chunks to retrieve (0 to 100), capped by [`MAX_CHUNKS_PER_QUERY`](configuration.md#environment-variables). Omitted or zero uses that configured maximum |
| `include_citations` | bool | no | Request numbered inline citations, lexical checks, and [semantic assessment](#citation-support) where enabled. Defaults to false |
| `preserve_code` | bool | no | Requires `include_citations`; otherwise the service returns HTTP 400. Keeps Markdown code in the answer unchanged and treats bracketed numbers inside it as text, as described below. Defaults to false |
| `allowed_document_ids` | array of strings | no | Tenant/role allowlist of UUIDs, at most [`MAX_ALLOWED_DOCUMENT_IDS`](configuration.md#environment-variables) entries. IDs are canonicalized and deduplicated. Omitted or `null` means unrestricted unless `REQUIRE_DOCUMENT_ALLOWLIST=true`, which makes a non-null field mandatory. An empty list (`[]`) returns the no-information answer without embedding or search. The allowlist is applied inside vector search and routing |
| `document_set_id` | string | no | UUID of an immutable, expiring [document set](#document-sets) owned by the authenticated subject. Requires `DOCUMENT_SETS_ENABLED=true` under `AUTHZ_MODE=grants`. The set only narrows the request: it grants no access and a valid reference never causes an unrestricted query |

Response fields (200 OK):

| Field | Type | Description |
|---|---|---|
| `finish_reason` | string | Completion reason when available: `stop`, `max_tokens`, `filtered`, `context_exceeded`, `no_evidence`, or `evidence_only` |
| `answer` | string | Grounded answer in the question's language, an empty string for `evidence_only`, or the localized fixed no-information answer described below |
| `mode` | string | Retrieval mode executed: `"LOCAL"` or `"GLOBAL"`; automatic routing reflects only authorized, visible candidate documents |
| `chunks_used` | int | Count of chunks from completed documents remaining after visibility, allowlist and minimum relevance filtering |
| `context_chunks` | int | Count of chunks retained for context (optional) |
| `context_tokens` | int | Legacy `rune/4` estimate over assembled synthesis prompt plus system text, or selected evidence bodies (optional) |
| `count_method` | string | Counting strategy used under strict input budgeting, such as `bedrock_count_tokens`, `openai_o200k_chat` or `openai_cl100k_chat` (optional; omitted in legacy mode) |
| `model_input_tokens` | int | Counted input tokens for the complete serialized model request under strict input budgeting (optional; omitted in legacy mode) |
| `early_exit` | bool | Indicates whether query execution completed early (optional) |
| `stage_timings_ms` | map[string]int64 | Execution timings for pipeline stages in milliseconds (optional) |
| `token_usage` | object | LLM token usage metrics (`input_tokens`, `output_tokens`, `total_tokens`) |
| `scored_chunks` | array | Retrieved chunks ordered by reranking relevance when available, otherwise by vector similarity, with the routed document's chunks first under `LOCAL`. Evidence-only queries return the selected excerpts |
| `citations` | array | Citation checks; present whenever `include_citations` is true, including an empty array when no markers or evidence remain; otherwise omitted |
| `citation_coverage` | object | Optional counts of generated sentences and those with a valid citation. See [citation support](#citation-support) |

Each `citations` entry contains:

| Field | Type | Description |
|---|---|---|
| `excerpt` | int | One-based index of the excerpt sent to synthesis |
| `doc_id` | string | Source document identifier |
| `chunk_index` | int | Source chunk index |
| `offset` | int | Zero-based Unicode code point index of the marker's `[` in the cleaned JSON answer or unchanged streamed answer; references in one list marker share the offset |
| `verified` | bool | Whether the rounded lexical overlap is at least 0.30; this is not an entailment check |
| `overlap` | number | Fraction of distinct sentence tokens also found in the excerpt, rounded to two decimal places; zero for a sentence without tokens |
| `support` | object | Optional [semantic assessment](#citation-support) of the sentence against its cited excerpts |

For JSON responses with `include_citations`, markers match `[n]` or comma-separated lists of one-to-three-digit numbers, such as `[1, 2]`; adjacent markers are allowed. Numbers outside the excerpt range are removed. A marker with no valid numbers is removed with one preceding space. Retained markers list each valid number once, as comma-separated decimal numbers. Other bracketed text is unchanged. Without this option the answer is unchanged.

By default, cleanup also edits bracketed numbers inside Markdown code, and an in-range number inside code counts as a citation. With `preserve_code`, fenced and indented code blocks, as CommonMark 0.31.2 defines them in any container including list items and block quotes, and inline code spans are returned unchanged, and bracketed numbers inside them are not markers in JSON or streamed checks; markers outside code follow the rules above. A fence ends at its closing fence or when its container ends, so an unclosed fence ends with its list item or block quote and, at top level, with the answer. A bracketed marker that would enclose code is not a marker. HTML blocks and HTML code elements are not code. An inline span closes on the next backtick run of the same length and must close on the same line, so a stray backtick cannot hide later markers; a backslash escapes a backtick only outside a span. A line ends at a line feed, a carriage return and line feed, or a carriage return alone. An answer longer than 64 KiB, or with a line that nests more than 32 block quotes and list items (counting each marker and half the indentation columns before the text), is treated entirely as code: it is returned unchanged with no citations, and the service logs a warning without its text. Both modes return the same answer and offsets when no code contains a bracketed number; otherwise the option can change later offsets, the citation list and `cited_sentences`. Where citation assessment reads code differently from these rules, the affected citation stays `unchecked`. Replicas that predate the field reject it as unknown, so send it only after every replica is upgraded.

The referencing sentence begins after the previous `.`, `!`, `?`, `。`, `！`, `？` or newline before the marker and excludes other citation markers. Tokens are maximal runs of letters, combining marks and digits after NFC normalization and lowercasing, ignoring invisible format characters; runs of at least three code points or containing a digit are kept. Dense-script runs (Han, Hiragana, Katakana, Hangul, Thai, Lao, Khmer, Myanmar and Tibetan) use character bigrams, and script-neutral letters such as `ー` stay in the run they follow. Lexical checks use the actual sanitized, possibly truncated excerpt body rather than the response snippet.

A request that supplies `document_set_id` follows [its own rules](#document-sets). Malformed allowlist entries return 400 `allowed_document_ids must contain UUIDs`; a missing or null required allowlist returns 400 `allowed_document_ids is required`. Lists above `MAX_ALLOWED_DOCUMENT_IDS` return 400 before deduplication.

If retrieval, the document allowlist, `MIN_RELEVANCE_SCORE`, or dropping empty and control-only excerpt bodies leaves no usable evidence, the answer is a fixed message selected from the optional `Accept-Language` request header. Built-in languages are `en`, `es`, `pt`, `fr`, `de` and `it`. Deployments can add languages through the [translation catalog](configuration.md#no-evidence-translation-catalog).

The server considers BCP 47 basic language ranges in descending quality order. For each preference it tries the full canonical tag first. It then removes variant, extension and private-use subtags from the right side of the requested range as specified by RFC 4647 and canonicalizes each remaining candidate. A private-use-only range such as `x-lab-qa` can select an installed `x-lab` translation. The server keeps the requested script and region when comparing compatible translations. An unsupported script gives way to another preference. Catalog entries using subtags the language matcher does not represent, such as `hnm` or `isv-Latn`, are selected by canonical tag lookup. Related languages such as Galician (`gl`) and Spanish are considered after explicit language matches. A wildcard leaves selection to an explicit preference or the English default. Weights range from 0 to 1 and allow up to three decimal places. Zero-weight preferences are skipped. Missing, empty, malformed or unmatched headers and combined header values longer than 1,024 bytes use the English answer `No relevant information was found to answer this question.`

No-evidence responses include the selected catalog tag in `Content-Language` and set `Vary: Accept-Language`. They use zero synthesis tokens, set `early_exit` to `true` and return `finish_reason: "no_evidence"`. Evidence-backed synthesis follows the question's language.

A transient similarity-probe failure selects GLOBAL retrieval in automatic mode instead of failing the query; embedding or subsequent retrieval failures use the error mapping below.

Document visibility is checked against PostgreSQL before answer generation. Older processing rows with a stored fingerprint are treated as completed for compatibility. Failed, unfinished and missing documents contribute no chunks; a visibility lookup failure uses the error mapping below. The same empty-evidence response applies when visibility filtering removes all chunks.

`MIN_RELEVANCE_SCORE=0` disables the absolute relevance floor; positive values remove lower-scoring chunks before synthesis trimming.

Optional [Bedrock reranking](configuration.md#environment-variables) submits the original question and up to 100 authorized, visible candidate texts after retrieval and before synthesis context selection. Candidates are sorted by descending relevance; ties retain retrieval order. Under `LOCAL` this order applies to the routed document and the chunks added from other documents alike, so the synthesis context can omit the routed document when reranking places other chunks first; `mode` stays `LOCAL`. Reranking changes only the order: `MIN_RELEVANCE_SCORE` and `SYNTHESIS_RELATIVE_SCORE_FLOOR` still compare vector similarity, and candidates below the relative floor are skipped rather than ending selection (except for the leading usable candidate under the [first-candidate exception](architecture.md#query-stages)). A failed, timed-out or invalid reranking response preserves retrieval order and omits reranking scores; a warning and [outcome counter](configuration.md#metrics) record the fallback. The `rerank` entry in `stage_timings_ms` measures this step.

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

The service resolves the reference by tenant and authenticated subject before it embeds or searches anything. The documents searched are the intersection of the set's immutable membership, the principal's live read grants, each document's current incarnation, `allowed_document_ids`, `collection`, `filter_doc_type` and the existing completion rules. A grant made after the set was created cannot add a document the set does not name, and a revoked, deleted or recreated member yields nothing under its old grant. A resolved reference satisfies `REQUIRE_DOCUMENT_ALLOWLIST`. An explicit empty `allowed_document_ids` still means no matches. A valid empty intersection, including an empty set, returns the no-information answer with no embedding, search, reranking or generation call.

The request deadline, `max_chunks` and query admission limits apply as usual. A hosted store receives the intersection in partitions of at most 10,000 documents. The request spends at most `DOCUMENT_SET_MAX_BATCHES` hosted search attempts in total, counting the routing probe, the local pass, the sparse top-up, the global pass and every retry. A set with `B` partitions costs `B` attempts for one global pass. Automatic routing can need `2B + 1`, which is a probe of the whole scope, a one-document local pass and a top-up. When that does not fit, an automatic query takes one global pass up front, reports the route reason `search_budget`, and a query with an explicit `mode` that does not fit returns `422 scope_too_large` before anything is embedded. At the default ceiling of 100,000 members a global pass makes at most ten searches. A timed-out or failed partition fails the whole request, and the service never ranks from the partitions that answered. For a hosted store, an authorized scope larger than `DOCUMENT_SET_MAX_MEMBERS` also returns `422`.

The credential, principal, policy revision and set are checked again before each hosted batch, each reranker or model request and each JSON release, and before every `context`, `delta` and `done` frame. A set that expires or is removed after admission ends the request with `404 not_found` before the first byte, or with a terminal `error` event carrying the same body after streaming began. Nothing from the rejected disclosure is sent, and an unavailable authority fails closed. Responses are `Cache-Control: private, no-store`.

#### Citation support

If the deployment enables [citation assessment](configuration.md#citation-verifier) and the request asks for citations, each citation has a `support` object with `status`, `method`, `version`, and `evidence`. The method is `multilingual_nli_v1` and the version identifies the digest-pinned verifier. The evidence array contains the one-based excerpt numbers for the full sentence. Markers in that sentence share its assessment. A sentence can combine multiple claims, so support applies to the whole sentence against the cited set.

| Status | Meaning |
|---|---|
| `supported` | The verifier classified the cited evidence as supporting the sentence and met its calibrated threshold |
| `contradicted` | The verifier classified the evidence as contradicting the sentence and met its calibrated threshold |
| `insufficient` | The verifier classified the evidence as inadequate and met its calibrated threshold |
| `unchecked` | The assessment abstained, for example because of a missing claim, an unvalidated language pair, a budget limit or an unavailable verifier |

Assessments express model judgments about the supplied excerpts. The lexical `verified` and `overlap` fields describe lexical overlap. The `citation_coverage` object reports `sentences` and `cited_sentences` for generated answers. Sentence parsing recognizes Unicode punctuation, keeps decimals, leading-point names and recognizable abbreviations together, and retains punctuation inside quotations and inline code spans. Whitespace inside quotations and inline code spans is preserved in claims sent for assessment. Balanced parentheses keep a soft-wrapped clause in the surrounding sentence. Straight single quotes can enclose quoted text, and apostrophes within words stay with the word. After quoted terminal punctuation, a lowercase continuation on the next line stays with the preceding text. Blank lines and list items remain boundaries. A marker must follow claim text in the same sentence to count. A period after a capitalized, short or dotted token before a capital letter or digit can be part of an abbreviation. These ambiguous periods, ellipses and possible line wraps keep the surrounding text together and yield `unchecked`. When a quotation contains terminal punctuation, a capital letter, digit, uncased letter or another quotation later on the same line may start a new sentence. The parser keeps that text together and returns `unchecked`. An unclosed bracket, parenthesis, quotation or inline code span also yields `unchecked` for the affected text. The no-evidence answer has an empty citation array and omits coverage. SSE includes the assessment and coverage fields in `done`, with offsets in the original text.

A citation-shaped number inside a quotation can be literal text. When a quoted number is ambiguous, or when JSON citation cleanup without `preserve_code` changes literal text, the affected sentence is omitted from verification and its assessment is `unchecked`. A backslash before a quotation mark, other than an escaped double quote inside a straight double-quoted string, also yields `unchecked`.

#### Scored chunks

| Field | Type | Description |
|---|---|---|
| `doc_id` | string | Document UUID the chunk belongs to |
| `doc_type` | string | Document category label |
| `chunk_index` | int | Position index of the chunk within the source document |
| `score` | float64 | Cosine similarity score |
| `rerank_score` | float64 | Bedrock relevance score, including zero; omitted when reranking is disabled or fails. Does not replace `score` |
| `text` | string | Generated mode returns a preview of up to 600 runes. Evidence mode returns the selected sanitized excerpt body within the context budget set by `SYNTHESIS_CONTEXT_TOKENS` |
| `kind` | string | Chunk category: `body`, `header` or `contact`, described in the [ingestion stages](architecture.md#ingestion-stages) (optional) |
| `quality` | string | `high` or `low`, described in the [ingestion stages](architecture.md#ingestion-stages) (optional) |
| `pages` | []int | One-based page numbers covered by the chunk for [PDF layout analysis](#pdf-layout-analysis) (optional) |
| `table_ids` | []string | Document-scoped logical table identifiers covered by the chunk (optional) |
| `row_ids` | []string | Document-scoped logical table row identifiers covered by the chunk (optional) |
| `excerpt` | int | One-based selection index. Omitted for chunks outside the selection |
| `truncated` | bool | True when the context budget cuts the selected excerpt body. Omitted otherwise |

Layout fields are optional and are omitted individually when absent or empty.
For Pinecone records, a malformed list or element causes its entire layout field
to be omitted. The chunk and its other valid fields remain available.

#### Evidence-only queries

Set `answer_mode: "evidence"` to return selected excerpts. The service uses
generated answers when the field is omitted under `QUERY_ANSWER_POLICY=both`.
Under `QUERY_ANSWER_POLICY=evidence_only`, omission selects evidence and an
explicit request for `generated` returns HTTP 403 `forbidden`.
`include_citations: true` requires generated answers and returns HTTP 400 in
evidence mode.

Evidence mode uses the same retrieval scope, relevance floor and adaptive
context selection as generated answers. It embeds the question without calling
an external reranker, answer model or citation checker. Selected excerpts
preserve retrieval order under `ranked`, while under `diverse` the
selected excerpts and therefore evidence-mode `scored_chunks` follow selection
order. Hosted vector search receives the embedding and scope filters.
Deployments that export trace contents apply their existing egress policy.

With selected evidence, `scored_chunks` lists only the selected excerpts
using the [scored chunk fields](#scored-chunks).
`chunks_used` counts the candidates that passed filtering, and
`context_chunks` counts the returned excerpts. Synthesis usage is zero and
citations are omitted. Excerpts can contain misleading claims, markup, links
or instructions. Render them as escaped plain text and treat them as
untrusted data when passing them to downstream models.

Before sending JSON or each successful SSE frame, the service
rechecks the retrieval and routing candidates and their document categories. It recomputes routes that used document previews from the
same PostgreSQL snapshot as the release check. A scope change detected before
the response starts returns a pipeline error. After streaming starts, the
service terminates the stream with an error. Previously delivered evidence
remains with the recipient. With no evidence after filtering, both modes use
the same localized response above.

The same response-time checks apply to generated answers when
[hosted visibility refill](architecture.md#hosted-visibility-refill) is enabled.
The service rechecks current evidence before sending it to reranking or
generation, including later Bedrock rerank pages and SDK retries. For streamed
generation, it checks again after flushing the context frame and before
dispatch. A failed check stops the query. A partial hosted search uses the
ordinary response fields with the verified chunks it could recover.

#### Streamed query answers

Send `Accept: text/event-stream` to receive server-sent events. An explicit
`text/event-stream` preference with no `q` parameter or with `0 < q <= 1`
selects streaming regardless of other listed types and weights. Requests
without a qualifying preference receive JSON, including when `Accept` is
omitted, contains only wildcards, or gives `text/event-stream` a weight of zero.

The first frame commits HTTP 200 with `Content-Type: text/event-stream`,
`Cache-Control: no-cache` and `X-Accel-Buffering: no`. Each event is framed as
`event: <name>`, a `data: <JSON>` line, and a blank line. Text, including
newlines, is escaped inside JSON. Each frame is flushed. Bedrock generation
uses ConverseStream, OpenAI-compatible generation uses the [streaming chat
API](deployment.md#openai-compatible-providers), and offline generation emits
words incrementally.

| Event | Payload | When |
|---|---|---|
| `context` | `mode`, `chunks_used`, `context_chunks`, `scored_chunks` | Once, after evidence filtering and excerpt selection |
| `delta` | `{"text":"..."}` | Incremental answer text; concatenate `text` values in order |
| `done` | `finish_reason`, `token_usage`, `context_tokens`, optional `count_method`, `model_input_tokens`, `stage_timings_ms`, optional `early_exit`, `citations` when requested, and optional `citation_coverage` | Successful completion with timings for the completed stages |
| `error` | `{"error":"...","message":"..."}` | A failure after the first frame; error categories and messages follow the table below; the event does not carry the `Retry-After` value |

The context event uses the scored chunk fields above, including `excerpt` and `truncated`, to identify the chunks selected for context. Zero context counts are included. With `include_citations`, the `done` event always contains a citation array, including `[]` when no valid references remain. Citation checks run on the complete generated answer. Streaming preserves all text and markers as generated; checks omit out-of-range excerpt numbers and report each valid number in a marker once. The lexical check and offset definition above apply. With `preserve_code`, checks also skip bracketed numbers inside code.

A no-evidence response sends `context`, one localized `delta`, and `done`, with zero token usage and context counts, `early_exit: true`, and `finish_reason: "no_evidence"`. Its `Content-Language` header follows the language selection described above.

A successful evidence-only stream with selected excerpts sends `context`
followed by `done` with `finish_reason: "evidence_only"`. The context frame
contains the same excerpts as the JSON response.

Both formats use the same JSON request body and service-token permissions.
Validation, body and authorization limits, admission, deadlines, metrics and
tracing apply to both. Errors sent before the first frame use
`Content-Type: application/json` and the HTTP status codes below. Once
streaming starts, the status stays at 200 and the terminal event reports the
outcome. A client disconnect cancels generation, closes the upstream stream
and can prevent delivery of the terminal event. If the connection closes
before either `done` or `error` arrives, treat the answer as interrupted.
Discard partial answers from failed or interrupted streams. To retry, send a
new query request.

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

Error Status Codes:

| Status | Error Category | Condition |
|---|---|---|
| `400 Bad Request` | `validation` | Invalid query, retrieval mode, answer mode, chunk limit, type or collection filter, or JSON body. Also returned for a citation request in evidence mode, and for a `document_set_id` that is null, not a UUID or sent where document sets are not enabled |
| `400 Bad Request` | `embedding_input_too_long` | The query exceeds the [embedding input profile](configuration.md#embedding-input-profiles). The service skips this check for an empty allowlist. |
| `401 Unauthorized` | `unauthorized` | Missing or invalid `X-Service-Token` header |
| `403 Forbidden` | `forbidden` | The deployed answer policy disallows generated answers |
| `422 Unprocessable Entity` | `scope_too_large` | Under `AUTHZ_MODE=grants`, the authorized scope exceeds the supported size, or a document set query cannot fit its hosted search budget. Nothing was embedded or searched |
| `404 Not Found` | `not_found` | A well-formed `document_set_id` that is missing, foreign, deleted or expired, or one that expired before the response was released: `document set not found` |
| `413 Payload Too Large` | `validation` or `input_too_large` | Request body exceeds the 1 MiB limit (`validation`), or strict counting establishes that the base input or smallest excerpt exceeds the model context window after reserving output tokens (`input_too_large`) |
| `415 Unsupported Media Type` | `validation` | Content-Type is not `application/json` |
| `504 Gateway Timeout` | `timeout` | The query, synthesis or PostgreSQL vector search deadline expired, the embedding or synthesis provider reported a timeout (HTTP 408 or 504), or PostgreSQL returned SQLSTATE `57014` (`query_canceled`, shared by statement timeouts and administrative cancellations) while the request context remained active: `query processing timed out` |
| `503 Service Unavailable` | `overloaded` | Query admission exceeded `QUERY_QUEUE_TIMEOUT`: `too many concurrent queries`; `Retry-After: 1` |
| `503 Service Unavailable` | `upstream_throttled` | Upstream throttling, exhausted quota, or an embedding or synthesis provider that is temporarily unavailable or whose model is not ready: `upstream service is busy`; `Retry-After` is the wait an OpenAI-compatible provider asked for, in whole seconds from 2 to 120, and 2 when none is known |
| `502 Bad Gateway` | `synthesis` | Synthesis returned no text (`answer synthesis returned no text`; see [Synthesis Output Limit](deployment.md#synthesis-output-limit)) or strict counting failed or exhausted its attempts before confirming a fit (`synthesis input counting failed`) |
| `502 Bad Gateway` | `model_rejected` | The provider of the synthesis or embedding model refused the request: `model provider rejected the synthesis request` or `model provider rejected the embedding request`. Usual causes are a model identifier, request parameter, output limit, credential or permission that the provider itself does not accept. Do not retry: the same query fails until the operator changes the configuration. Without an [embedding input profile](configuration.md#embedding-input-profiles), a query that is too long for the embedding model also gets this answer |
| `502 Bad Gateway` | `model_failed` | The synthesis or embedding provider failed without refusing the request: an error answer such as HTTP 424, 500 or 502, no connection, an unreadable answer, or a response stream that reports an error or ends early: `request to the model provider failed`. A later retry can succeed; increase the wait between retries. If the failure persists, check the provider and its configured address |
| `502 Bad Gateway` | `embedding_model_limit` | The provider reports a model-window violation with an input profile enabled |
| `500 Internal Server Error` | `pipeline` | An unsupported strict input capability, evidence that changed before synthesis, AWS credentials that cannot be obtained, for example because the instance metadata service has no role, or because STS or a container credential endpoint refuses, or another pipeline failure: `query processing failed`; internal error details are recorded only in server logs |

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

- **Method**: `GET`
- **Path**: `/documents`
- **Auth**: Required (`X-Service-Token`)
- **Request Body**: None

Optional query parameters:

| Parameter | Type | Description |
|---|---|---|
| `limit` | int | Page size from 1 to 1000 |
| `after` | string | UUID cursor, exclusive; requires `limit` |
| `collection` | string | Exact collection label, using the label rules above; omitted or empty lists all collections. Filters both streaming and paginated listings before ordering and limiting |
| `include_incarnation` | bool | Send a single literal `true` to include the incarnation in each summary |
| `include_index_visibility` | bool | Send a single literal `true` to include the index visibility observation in each summary |
| `include_pdf_coverage` | bool | Send a single literal `true` to include recorded PDF coverage in each summary. Can be combined with `include_incarnation` |

Without pagination parameters, PostgreSQL streams the full listing without buffering every row. The response writes `documents` before `count`; an empty listing is `{"documents":[],"count":0}`. If a stream fails after it begins, its JSON is incomplete; discard the partial result and retry. Stores without summary support retain the reference listing and return an empty array when no documents exist.

In grants mode, a changed caller policy refreshes a paginated result before
release. An inactive principal receives `403` before any rows are sent, and
four consecutive policy mismatches return `503` before the response starts.
After a stream starts with `200`, a later batch that observes a policy change
or inactive principal ends the response with partial JSON and no final `count`.
Unrelated policy commits do not cause retries.

Response fields (200 OK):

| Field | Type | Description |
|---|---|---|
| `documents` | array | Document summaries; always an array, including when empty |
| `count` | int | Number of documents returned in this response |
| `next_after` | string or null | Present for paginated responses; last UUID when the page contains `limit` documents, otherwise null |

Use `next_after` as the next request's `after` value and keep the same `limit` and `collection`. A full final page may lead to one empty page before `next_after` becomes null. Each request reads the current inventory; concurrent ingestion and deletion can change later pages.

Document summary fields:

| Field | Type | Description |
|---|---|---|
| `document_id` | string | Document UUID |
| `collection` | string | Collection label, always present; `""` for the default collection |
| `doc_type` | string | Document category label |
| `s3_key` | string | S3 object key for the original upload, omitted when no original was stored |
| `status` | string | Ingestion state: `processing`, `completed` or `failed` |
| `chunk_count` | int | Number of stored chunks |
| `file_name` | string or null | Original uploaded filename |
| `file_type` | string or null | Original uploaded file type |
| `created_at` | string | Creation timestamp in RFC 3339 format |
| `updated_at` | string | Latest ingestion transition timestamp in RFC 3339 format |
| `completed_at` | string or null | Completion timestamp in RFC 3339 format |
| `index_visibility` | string | Opt-in evidence recorded for indexing during ingestion |
| `index_visibility_observed_at` | string | RFC 3339 timestamp included with a recorded observation when opted in |
| `last_error` | string | Last ingestion error, included only for failed documents when recorded |
| `pdf_coverage` | string | Opt-in extraction coverage (`pending`, `complete`, `partial`, or `failed`) when recorded by [mixed PDF OCR](#mixed-pdf-ocr) or [PDF layout analysis](#pdf-layout-analysis); per-page reasons are stored internally and not returned |
| `incarnation` | string | Opt-in UUID for one lifetime of a document. It stays stable through ingestion status changes. Rows present at migration use their document UUID. Reusing a document UUID creates a new incarnation |

| Index visibility | Meaning |
|---|---|
| `unknown` | Evidence is unavailable. This includes older rows, incomplete ingestion, missing or invalid receipt or watermark headers, and writes retried after a timeout, lost response or gateway error. |
| `disabled` | The visibility wait was disabled. |
| `timeout` | The visibility wait expired or shutdown ended it before confirmation. |
| `sample_seen` | A filtered search returned the sampled chunk ID. An earlier attempt can use the same ID. |
| `writes_indexed` | Pinecone reported index progress through every acknowledged write batch in the namespace. Subsequent operations may have already updated or deleted those records. |
| `transactional` | PostgreSQL committed the vectors with document completion. |

Observations describe one point in time. Completion can include any of these
outcomes. Status and inventory requests read the stored values from PostgreSQL.
The Go client exposes both fields on `DocumentSummary` through
`ListOptions.IncludeIndexVisibility` and `GetDocumentWithIndexVisibility`.

Error Status Codes:

| Status | Error Category | Condition |
|---|---|---|
| `400 Bad Request` | `validation` | Invalid `limit`, `after` or `collection`; duplicate pagination or `collection` parameters; `after` without `limit`; or a malformed query string |
| `401 Unauthorized` | `unauthorized` | Missing or invalid `X-Service-Token` header |
| `500 Internal Server Error` | `internal` | Database query failure |
| `503 Service Unavailable` | `unavailable` | The requested summary projection is unavailable |

Example:

```sh
curl localhost:8081/documents \
  -H "X-Service-Token: dev-token"

curl 'localhost:8081/documents?limit=100&after=8a3e792c-5df6-4b6e-a612-4f7db4959db2' \
  -H "X-Service-Token: dev-token"
```

---

### GET /documents/{doc_id}

Returns one document summary with the fields described above. Poll this endpoint after ingestion to observe completion or failure. Document content and caller metadata are excluded.

- **Method**: `GET`
- **Path**: `/documents/{doc_id}`
- **Auth**: Required (`X-Service-Token`)
- **Response**: The document summary object (200 OK)

Use `include_incarnation=true`, `include_index_visibility=true` and `include_pdf_coverage=true` as for [inventory](#get-documents). The Go client provides `GetDocumentWithIncarnation`, `GetDocumentWithIndexVisibility`, `GetDocumentWithPDFCoverage`, and `GetDocumentWithIncarnationAndPDFCoverage` for status reads. For inventory, use `ListOptions.IncludePDFCoverage` with either list method. The MCP tools `quarry_get_document` and `quarry_list_documents` accept `include_pdf_coverage`. Older servers may omit these optional fields.

| Status | Error Category | Condition |
|---|---|---|
| `400 Bad Request` | `validation` | `doc_id` is not a UUID |
| `401 Unauthorized` | `unauthorized` | Missing or invalid `X-Service-Token` header |
| `403 Forbidden` | `forbidden` | The verified principal is inactive in grants mode |
| `404 Not Found` | `not_found` | The document does not exist or its [deletion](#checkpointed-deletion) has begun |
| `500 Internal Server Error` | `internal` | Database lookup failure |
| `503 Service Unavailable` | `unavailable` | The requested summary projection is unavailable, or the caller's policy changes across four consecutive grants-mode rechecks |

---

### GET /documents/{doc_id}/file

Generates a presigned S3 URL for downloading the original uploaded file. Downloads are served as attachments using the stored filename and a content type derived from its extension.

- **Method**: `GET`
- **Path**: `/documents/{doc_id}/file`
- **Auth**: Required (`X-Service-Token`)
- **Parameters**: `doc_id` (path parameter, must be a valid UUID)
- **Request Body**: None

Response fields (200 OK):

| Field | Type | Description |
|---|---|---|
| `url` | string | Presigned GET URL generated for the S3 object |
| `expires_in` | int | Requested lifetime in seconds (900 seconds, or 15 minutes). This is the upper bound for starting a download. |

If the signing credentials have 60 seconds left when the URL is signed, S3
can accept new download requests for at most 60 seconds even though
`expires_in` is 900. See the [S3 deployment guidance](deployment.md#aws-s3-original-file-storage)
for credential and policy limits.

S3 must still be able to serve the object when the download starts. Deletion
or lifecycle expiration can make it unavailable sooner. An object retained
beyond the requested lifetime still needs a fresh URL. To obtain one, call
this endpoint again with a currently authorized service token. The new URL
is subject to the current S3 permissions and object availability.

Error Status Codes:

| Status | Error Category | Condition |
|---|---|---|
| `400 Bad Request` | `validation` | Invalid path or `doc_id` is not a valid UUID |
| `401 Unauthorized` | `unauthorized` | Missing or invalid `X-Service-Token` header |
| `404 Not Found` | `not_found` | S3 storage is disabled, the requested document has no stored object key, or its [deletion](#checkpointed-deletion) has begun |
| `500 Internal Server Error` | `internal` | Database lookup failure or error generating presigned URL |

Example:

```sh
curl localhost:8081/documents/8a3e792c-5df6-4b6e-a612-4f7db4959db2/file \
  -H "X-Service-Token: ${SERVICE_TOKEN}"
```

---

### DELETE /documents/{doc_id}

Deletes a document and all related artifacts across Pinecone, S3, and PostgreSQL.

Once a checkpointed intent commits, cleanup continues after the caller
disconnects, with a separate 60-second deadline. When a stored file exists but
file storage is missing from the configuration, deletion returns `503 Service Unavailable` before
removing any vectors or metadata.

- **Method**: `DELETE`
- **Path**: `/documents/{doc_id}`
- **Auth**: Required (`X-Service-Token`, plus a delegated bearer token in grants mode)
- **Parameters**: `doc_id` (path parameter, must be a valid UUID)
- **Request Body**: None

#### Grants mode

An active owner must read the document with `include_incarnation=true` and send its
original `X-Document-Incarnation` on every attempt, including retries of an open
intent or after a lost response. Go callers can use `Client.DeleteDocumentIncarnation`.
An empty, repeated, zero or malformed header returns `400`. For an authorized
live or deleting document, an unset deletion activation marker returns `412`.
Once active, omission returns `428` and a different incarnation returns `412`. The presence of `release_held` is unsupported and returns
`412`.

An active principal who cannot delete the document receives the same private
`404` as for an absent UUID, with or without a valid qualifier. An absent UUID
returns `200` only when the qualifier matches a finalized receipt for that active
owner. If the UUID has a live replacement, the request is evaluated against the
replacement and cannot acknowledge the earlier receipt. Missing or expired
credentials return `401`, and disabled principals receive `403`.

#### Service mode

`release_held` accepts zero or one literal `true` or `false` query value. `release_held=true` selects verified hold release on the offline service that owns the in-memory index (requires a canonical `X-Document-Incarnation`, never removes a live document, and works in either activation mode without activating the database); `release_held=false` or omission selects ordinary deletion under its usual preconditions. Malformed query encoding, empty values, noncanonical spellings and duplicate `release_held` parameters return `400 Bad Request` without touching storage. `X-Document-Incarnation` is reserved, including empty values, until the database activates [checkpointed deletion](#checkpointed-deletion). During a mixed rollout, older endpoints may ignore these selectors. Keep the originally observed incarnation on every attempt of an incarnation-qualified operation and send it only to an endpoint that enforces the qualifier. An ID-only DELETE addresses the document currently stored under `doc_id`.

An active [evaluation fixture](development.md#evidence-evaluation) returns
`412 Precondition Failed` before removing any data. Use the receipt-qualified
fixture endpoint for these IDs.

Deletion proceeds in this order.

1. Removes the legacy Pinecone document namespace (`doc_id`) when present.
2. Deletes untagged vector entries in the Pinecone default namespace where metadata `doc_id` matches.
3. Deletes the original uploaded file from S3 if an `s3_key` exists.
4. Deletes the document record from PostgreSQL (cascading foreign keys remove rows in `chunks` and `document_fingerprints`).
5. Repeats the untagged vector deletion by document ID after the PostgreSQL removal.

If an untagged worker mutation is pending when PostgreSQL checks the live document, removal returns an error and retains the row for retry.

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
| `400 Bad Request` | `validation` | Invalid `doc_id`, malformed query string, invalid `release_held` value or duplicate, or an empty, repeated or non-canonical `X-Document-Incarnation` on hold release or an activated database |
| `401 Unauthorized` | `unauthorized` | Missing or invalid `X-Service-Token` header |
| `404 Not Found` | `not_found` | Document does not exist in PostgreSQL, or no matching deletion receipt covers the qualified request |
| `412 Precondition Failed` | `precondition` | Incarnation-qualified deletion was requested before activation, the supplied incarnation does not match, `release_held=true` targeted a live document, non-offline store, wrong owner or unmatched receipt, or the document is an evaluation fixture |
| `428 Precondition Required` | `precondition` | A live document was addressed without `X-Document-Incarnation` on an activated database, or `release_held=true` omitted `X-Document-Incarnation` |
| `500 Internal Server Error` | `internal` | Database query failure, unconfirmed intent commit outcome, or external deletion error in Pinecone or S3. Repeat the same request with the original incarnation |
| `503 Service Unavailable` | `storage` | A stored file or the document's vectors need a store that is not configured; no data is deleted |
| `503 Service Unavailable` | `busy` | Another request holds the cleanup claim, or this replica already runs its limit of guarded ID-only deletions (`too many concurrent deletions`; see [legacy deletion reservations](deployment.md#legacy-deletion-reservations)). Nothing was changed; repeat the same request after `Retry-After: 5` |
| `503 Service Unavailable` | `frozen` | Writers are paused for a vector migration; no data is deleted. `Retry-After: 30` |
| `503 Service Unavailable` | `unavailable` | The deletion mode or the document store could not be read, this replica does not serve the active vector generation, or a scoped request was canceled before commit (`document deletion canceled`); nothing was changed. `Retry-After: 30` when the writer check failed |

Example:

```sh
curl -X DELETE localhost:8081/documents/8a3e792c-5df6-4b6e-a612-4f7db4959db2 \
  -H "X-Service-Token: dev-token"
```

#### Checkpointed deletion

A database that has set its deletion activation marker uses checkpointed deletion. Only the explicit [activation command](deployment.md#activate-checkpointed-deletion) sets the marker, once. Startup, requests, cleanup and tests only read it, and a replica's local settings cannot override it. [`GET /deletion-mode`](#get-deletion-mode) reports it. A request names the lifetime it observed in `X-Document-Incarnation`: read the value once with `include_incarnation=true`, then send the same canonical UUID on every attempt, including after a lost response. A missing value for a live document returns `428`, a different value returns `412`, and an empty, repeated or non-canonical value returns `400`. An absent UUID without a matching completed receipt returns `404`.

1. **Intent.** One short transaction locks the live row, checks the incarnation and the required storage, records the exact source key and vector target, marks the document `deleting` and cancels its ingestion job. From this commit status and listings omit the document and file requests sign no new address. Queries over JSON and SSE exclude it, and its worker can no longer complete or write vectors. An upload that supplies its `document_id` returns `409 Conflict`. Shared content no longer matches it, so a multipart duplicate stages its own source before it is accepted. A signature issued earlier keeps its normal storage semantics. On scoped deletions, a confirmed precommit cancellation or credential expiry leaves the document intact (`503` or `401`); if the intent `COMMIT` reply is lost, a bounded check verifies transaction status, writer identity, and exact `(document_id, incarnation)` receipt before resuming detached cleanup or returning a retryable `500` on an unconfirmed outcome or postcommit failure.
2. **Steps.** One request at a time holds a bounded claim. It removes the historical per-document namespace where one exists, then the vectors of that incarnation, then the recorded source object, and records each acknowledged step. For a document with manifested revisions, the vector step deletes each unretired revision by its recorded IDs and no namespace or document-wide deletion runs. A replica with `HOSTED_VECTOR_MANIFEST` disabled that resumes a manifested receipt skips the vector step and leaves unretired revisions for completion's trigger to hand to the drained cleanup queue, where a flag-enabled replica or `scripts/reconcile -apply` removes them. A step that fails or whose outcome is unknown stays pending. A step whose reply was lost is repeated, and a step whose acknowledgment was recorded is never repeated. A claim that has elapsed lets another request resume. It does not prove that a provider has settled an earlier request. Cleanup also waits for a worker vector write that is still in flight.
3. **Completion.** The document and its receipt are completed in one transaction. A later request with the same incarnation returns `200` while the UUID is absent, so it acknowledges a response that never arrived.

A deletion keeps its UUID reserved after it returns when it removed vectors written without an incarnation or when a worker write was never confirmed. Admission of that UUID returns `409` until the reservation is cleared. Vectors in the PostgreSQL vector store go with the document in the final transaction and never reserve the UUID.

A retry through a configured object bucket or vector index that differs from the ones recorded at the intent fails with `500` before it touches either store.

#### ID-only deletion across activation

An ID-only request addresses the live document until the database activates checkpointed deletion, and a repeat after removal returns `404`. The request reserves its original lifetime before it mutates any external store, as [legacy deletion reservations](deployment.md#legacy-deletion-reservations) describe.

1. **Mode.** The request holds the activation lock shared while it checks the marker. Activation commits only after a healthy request has returned. A request that meets an activated database follows the activated contract: `428` for a live document, `404` for an absent one.
2. **Reservation.** Before the first vector call the request commits a receipt for the observed incarnation, source object, vector backend and owner. It first waits for a worker vector write that is still in flight, and the reservation stops new worker leases and vector writes for the UUID. Duplicate requests do not share a claim: one that meets a live claim returns `503` with `Retry-After`. A claim that was released lets the same request resume. A retry through a source bucket, vector index or vector backend that differs from the recorded ones fails with `500` before it touches either store, and the receipt keeps the original target.
3. **Completion.** The receipt is completed after the last external call returns, not when PostgreSQL removes the row. Losing the database session releases the lock but not the receipt, so admission of the UUID returns `409` until the call that made the effect completes it. Hosted vectors written without an incarnation keep the UUID held after completion, and so does any hosted attempt that may have reached the provider, including one that a later automatic retry replaced with success. A failure of the final call after the row was removed returns `500` and leaves the reservation unfinished, so the UUID stays reserved. Vectors in the PostgreSQL vector store go with the row and need no receipt.
4. **Offline vectors.** An in-memory index belongs to one process. That process serializes deletions per UUID, so a concurrent duplicate returns `503`, and only it completes the receipt, on a fresh database connection if its session was lost. Another service, or an empty index elsewhere, cannot clear it. A clean completion permits reuse at once.

While a reservation exists and the row is live, status, `GET /documents/{doc_id}/file` and a same-content duplicate admission still succeed. An activated request that qualifies the original incarnation converts the reservation, keeps its hold and commits the visibility fence of [checkpointed deletion](#checkpointed-deletion). From that commit status and file requests return `404`, the signer is silent and a conflicting admission returns `409`. A reservation owned by another in-memory index is converted only by that index's service.

An incarnation-qualified request while the database is inactive returns `412` and deletes nothing. Send qualified requests only after every endpoint in the pool enforces the header, since an older endpoint ignores it.

---

### GET /deletion-mode

Reports whether the database the service itself uses has activated [checkpointed deletion](#checkpointed-deletion). The answer comes from the database marker, not from a local setting, so it describes the deployment that replies. The request only reads. Only the [activation command](deployment.md#activate-checkpointed-deletion) can change the mode.

- **Method**: `GET`
- **Path**: `/deletion-mode`
- **Auth**: Required (`X-Service-Token`) in every authorization mode. The response discloses no document, so no delegated credential is needed.
- **Request Body**: None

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
