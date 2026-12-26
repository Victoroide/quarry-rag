# Architecture

## System Components

Quarry organizes core functionality into distinct packages under `internal/`, wired together at startup by `cmd/server/main.go`. The system diagram illustrates the default hosted-vector deployment.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="diagrams/system-architecture-dark.svg">
  <img alt="Quarry service architecture. The Go client and local stdio MCP server call the HTTP API. An optional MCP endpoint serves POST /mcp on a listener of its own and sends each tool call through the HTTP router with the credentials of its caller. Public probes serve GET /health, GET /livez and GET /readyz. Token-protected routes serve ingestion, queries and document operations, and the router also serves the token-protected GET /deletion-mode, which reads the deletion mode recorded in PostgreSQL. Ingestion normally extracts binary uploads in a sandbox, decodes text uploads in process, optionally saves originals in S3, and accepts documents and durable jobs in PostgreSQL. The ingestion processor claims a job, chunks text, embeds with Bedrock Titan V2, persists vectors in Pinecone, then completes the job and saves chunks in PostgreSQL. Queries decompose, route LOCAL or GLOBAL with Bedrock embeddings, retrieve scoped visible evidence from Pinecone, and synthesize with Bedrock Converse. A representative ingestion span flows through OpenTelemetry to optional OTLP and LangSmith exporters. Document handlers serve GET /documents, POST /documents/search, GET /documents/{doc_id}, GET /documents/{doc_id}/file, GET /documents/{doc_id}/text, PATCH /documents/{doc_id} and DELETE /documents/{doc_id}. Opt-in fixture handlers accept, inspect and delete receipt-qualified documents." src="diagrams/system-architecture-light.svg">
</picture>

### Package Responsibilities

- **`cmd/server`**: Loads configuration, initializes database and storage drivers, wires pipelines, starts background workers, registers HTTP routes, and coordinates graceful shutdown.
- **`internal/config`**: Parses environment variables into validated configuration structs with explicit bounds and defaults.
- **`internal/api`**: Configures the HTTP multiplexer with structured JSON logging, panic recovery, and constant-time token verification.
- **`internal/mcphttp`** and **`internal/mcptools`**: Answer MCP requests over HTTP by sending each tool call through the router of `internal/api` with the credentials of its caller, and define the tools that `quarry-mcp` shares.
- **`internal/api/handler`**: Translates HTTP requests and responses into domain operations.
- **`internal/api/middleware`**: Provides request logging with latency tracking, panic recovery returning JSON envelopes, and service token enforcement.
- **`internal/chunker`**: Normalizes text, strips HTML from documents with recognizable markup, splits text into token-bounded chunks at paragraph and sentence boundaries, and generates content fingerprints.
- **`internal/extractor`**: Extracts text from PDF, DOCX, DOC, PPTX, XLSX, ODT, ODS, HTML page, CSV, e-mail message and plain text uploads with context cancellation and XML safety bounds.
- **`internal/embedder`**: Generates embeddings via AWS Bedrock Titan Embed V2 or an [OpenAI-compatible endpoint](deployment.md#openai-compatible-providers), throttled by weighted semaphores, plus a deterministic fake embedder for offline mode.
- **`internal/llm`**: Routes plain-text synthesis through AWS Bedrock Converse (where the AWS SDK owns transport retries) or an [OpenAI-compatible chat model](deployment.md#openai-compatible-providers), plus a fake converser for offline mode.
- **`internal/retriever`**: Runs scoped similarity searches in the default vector namespace, joins them with a search for words when [`KEYWORD_SEARCH`](configuration.md#word-search) is on, and scores visible candidates to select `LOCAL` or `GLOBAL` mode.
- **`internal/worker`**: Claims persisted ingestion jobs with renewable leases, processes documents in parallel, and records retries or terminal status in PostgreSQL.
- **`internal/pipeline`**: Runs sequential stages:
  - **Ingestion Pipeline**: `ChunkStage`, `EmbedStage`, and `PersistStage`.
  - **Query Pipeline**: `DecomposeStage`, `RoutingStage`, `RetrievalStage`, `RerankStage` (when enabled), and `SynthesisStage`.
- **`internal/store/postgres`**: Manages `pgxpool` connections, applies embedded SQL migrations, performs transactional CRUD on documents, chunks, and fingerprints, and supports optional pgvector storage ([vector data model](#postgresql-vector-schema)).
- **`internal/store/pinecone`**: Implements Pinecone vector storage over one shared connection across all namespaces (derived legacy document-namespace handles are never closed individually; client shutdown closes the connection), with batched writes, retries, and metadata filtering.
- **`internal/store/s3`**: Uploads source binaries, deletes stored objects, and generates presigned GET download URLs.
- **`internal/cleanup`**: Purges external vectors and objects before removing metadata records; HTTP and administrative deletion share one checkpointing coordinator once [checkpointed deletion](api.md#checkpointed-deletion) is active.
- **`internal/domain`**: Defines shared interfaces, domain models, and `DefaultDocType = "document"`.

---

### Tracing

`internal/tracing` configures export and wraps provider and storage interfaces. Request middleware continues W3C trace context and baggage and names server spans by matched method and route. Query stages are sibling spans under that server span (`query.decompose`, `query.routing`, `query.retrieval`, `query.rerank` when enabled, and `query.synthesis`), with embedding, vector search, and model calls as client spans underneath. PostgreSQL spans record parameterized statements without arguments, only inside an existing span. Upload requests add extraction and optional object-upload spans; deletion adds vector and optional object-deletion spans.

Each background ingestion attempt starts an `ingest.job` root span carrying document ID, attempt, and outcome, containing `ingest.chunk`, `ingest.embed`, `ingest.persist`, provider calls, and database operations. Each enabled destination receives the same sampled spans via a separate batch processor; see [deployment tracing](deployment.md#tracing) for setup and content capture.

## Ingest Pipeline

```mermaid
sequenceDiagram
    autonumber
    actor Caller as Client Service
    participant Handler as IngestHandler
    participant S3 as AWS S3
    participant Postgres as PostgreSQL
    participant Worker as Ingestion Worker
    participant Embedder as AWS Bedrock
    participant Pinecone as Vector Store
    Caller->>Handler: POST /ingest
    Handler->>Handler: Extract, remove content NUL, validate
    opt Source storage enabled and identity still unresolved
        opt Source upload journal enabled
            Handler->>Postgres: Stage upload owner and object key
        end
        Handler->>S3: Upload original file
    end
    Handler->>Postgres: AcceptDocument transaction
    Note over Postgres: Resolve identity, check capacity for new jobs, link a staged upload, commit document and job together
    alt Accepted, processing duplicate, or failed duplicate requeued
        Handler-->>Caller: 202 processing with existing or new ID
    else Completed duplicate
        Handler-->>Caller: 200 already_ingested
    else Identity conflict or queue full
        Handler-->>Caller: 409 conflict or 503 queue
    end
    Note over Handler,S3: Remove a new upload when acceptance does not use it. Reclamation removes uploads left behind
    Worker->>Postgres: Claim ready job or expired lease
    loop Until processing ends
        Worker->>Postgres: Renew lease every lease / 3
    end
    Worker->>Worker: Chunk content
    Worker->>Embedder: Embed chunks concurrently
    opt Hosted vector index
        Worker->>Pinecone: Upsert default namespace
        Worker->>Pinecone: Query the last vector until it is returned (bounded)
    end
    Worker->>Postgres: CompleteJob transaction
    Note over Postgres: Require processing status and owned lease, insert chunks and optional vectors, then remove job
    alt Retryable failure
        Worker->>Postgres: Reschedule with backoff and last_error
    else Permanent or exhausted failure
        Worker->>Pinecone: Remove partial vectors under the current lease
        Worker->>Postgres: Record failed and last_error, then remove job
    end
    Note over Worker,Pinecone: Stale workers stop issuing mutations when a claim or completion check rejects ownership
```

### Ingestion Stages

#### Pipeline stages

1. **ChunkStage**: Splits document text into sliding-window chunks bounded by [`CHUNK_TOKEN_SIZE`](configuration.md#environment-variables) and 30,000 bytes, preferring the [ends of sentences](#ends-of-sentences). Oversized sentences split by words and oversized words split at rune boundaries, or at grapheme boundaries under [embedding input profiles](configuration.md#embedding-input-profiles) with model limits. Each window includes new text, retains up to `CHUNK_OVERLAP` estimated tokens from the previous window when both limits permit (never more than half of that window), and gets a deterministic chunk ID.
   - [Tables](api.md#csv-and-tsv-files) are cut between their rows and [presentations](api.md#powerpoint-files) between their slides, without this window.
2. **EmbedStage**: Embeds chunks concurrently up to [`EMBED_CONCURRENCY`](configuration.md#environment-variables); the provider also enforces its shared limit [per replica](deployment.md#concurrency-limits).
3. **PersistStage**:
   - Transactional stores defer vector writes to completion and skip visibility polling; the remaining steps apply to hosted storage.
   - Injects `doc_type` (default `"document"`) and non-empty `collection` into chunk metadata; document labels are stored at acceptance.
   - Upserts into Pinecone's default namespace (`""`) with `doc_id` metadata, respecting configured record and byte limits and rejecting metadata above 40,960 serialized JSON bytes per record ([Pinecone request limits and retries](deployment.md#pinecone-vector-index)).
   - With `HOSTED_VECTOR_MANIFEST=true`, assigns deterministic lease-bound external IDs (`<docID>#<revisionID>#<index>`), persists write intent in `hosted_vector_manifests` before any upsert, and tags `chunk_id`, `revision_id`, and the claimed UUID as `document_incarnation` while keeping chunk UUIDs stable.
   - Visibility polling uses either the `sample` probe (searches with the last embedded chunk, filtered to the document, limit 10, checking write-time incarnation, tagged attempt, and `revision_id` for manifested writes) or the `lsn` probe (compares indexed watermark with the largest batch receipt).
   - Both probes start immediately, back off from 200 ms to 2 s within the configured wait, and hold their worker. Timeout logs a warning and allows completion; cancellation or lease loss ends the attempt.
4. **Transactional completion**:
   - Replaces chunk metadata (and embeddings for pgvector), then commits completion, [extraction version](api.md#extraction-version) and index visibility observation together, guarded by document incarnation, status, and claim token.
   - Writes chunks, vectors, and fingerprints before locking the job row so lease renewals continue during slow persistence; the final lock retests the lease against the database clock. Content, metadata, preview, and fingerprint already exist before acceptance returns.
   - With manifested writes, completion retires all other unretired revisions of the document into `hosted_vector_cleanups` (at most one manifest is active) and records the winning revision in `hosted_vector_revisions`; document deletion and job failure retire remaining revisions via owner-defined triggers. After `HOSTED_VECTOR_DRAIN_DELAY`, the leased sweeper deletes recorded IDs, verifies none remain, and removes the cleanup and manifest rows.

#### HTML stripping and text normalization

Before chunking, documents with recognizable HTML markup undergo cleanup. This includes uploaded `.html` and `.htm` pages, which have the file type `text`; [HTML pages](api.md#html-pages) says what a page keeps. Changes to the cleanup and normalization rules affect only newly ingested chunks; existing chunks and raw-content fingerprints stay unchanged.

- Comments, `script`, and `style` content are removed; block elements become paragraph breaks, line-break elements become newlines, remaining tags are stripped, and HTML entities are decoded.
- The marks `<![if ...]>` and `<![endif]>`, which Word writes around text for some browsers, are removed and the text between them stays. A document that starts with an HTML doctype or `html` element also loses doctypes and tags that start with `<?xml`. Elsewhere they stay, because the text can be about them.
- In a document that starts with an HTML doctype or `html` element, `template` (without `shadowrootmode`) and `noscript` are removed. A `noscript` with a heading stays, because it can hold the whole page.
- A hidden element of such a document is removed only if it is, or stands in, a control: `nav`, `menu`, `dialog`, `search`, `button`, `select`, `textarea`, `output`, or an element with the role `navigation`, `menu`, `menubar`, `dialog`, `alertdialog`, `search`, `status` or `alert`. A role counts before the name of the element.
- Hidden means a `dialog` without `open`, `hidden` (but not `hidden="until-found"`), or an inline `display:none` or `visibility:hidden`. An inline `display` counts before the attributes. Hiding through a style sheet is not recognized.
- All other hidden text stays, because lost content is worse than a menu too much. Tabs, answers, tooltips and steps of a form are hidden in the same way until a reader opens them, and some pages hide everything until a script ran. So a hidden `div` stays, also if it holds a menu without such a name.
- In a control, an `article`, `main` or an element with the role `article`, `main`, `region` or `tabpanel` is content again. A hidden element or a control without an end tag loses nothing, since it could hold the rest of the page.
- Any other text, such as Markdown or a part of a page, keeps all hidden elements, because it can be about HTML.
- Items of ordered lists start with their number, as in `3. Text`, following `start`, `value`, `reversed`, `type` and an inline `list-style-type`. An item that already starts with its number, as in `3) Text`, gets none, and neither does a list whose items start with other numbers that rise by one.
- MathML equations use the marks of [Word equations](api.md#docx-story-selection), such as `1/2`, `10^6`, `√2`, `√_3 27` and `1 2; 3 4` for a matrix. A part gets parentheses when the line would otherwise mean something else, as in `(1+2)/3` and `6÷(1/2)`, but not in `10^-6`. A space keeps the next term out of a part, as in `x^k a`, `1/2 √3`, `√2 a` and `sin x y`. Prime and degree signs need no `^`, as in `f′(x)` and `20°C`.
- Block elements such as `summary`, `pre`, `blockquote` and `caption` need a closing tag in the text, because their names also occur as words in angle brackets. Buttons, labels, `select` and `textarea` are separated from adjoining words by a space.
- Table cells, definition terms and options are separated by spaces. A cell without content reads `|` when a cell with text follows in its row, so that text does not move under the wrong heading. A cell with an image or other embedded element has content.
- Superscripts and subscripts use the marks of [DOCX extraction](api.md#docx-story-selection), such as `10^6`, while `H2O` and `1st` keep their written form.
- Unless the document starts with an HTML doctype or `html` element, Markdown code spans and closed fenced code blocks outside HTML blocks stay verbatim. An indented code block also stays when the text has a backtick or `~~~` fence and another block (not a closed fence or indented block) precedes it after any earlier HTML block.
- A code span is not preserved if a comment, `script`, or `style` element that Markdown ends earlier than removal precedes it in the same paragraph. Link reference definitions are read as text, so code spans in them stay.
- Outside code, tags are stripped if closing, self-closing, paired with a closing tag outside code, or named as an all-lower or all-upper HTML element, preserving generics such as `List<String>`. Plain text without markup keeps comparison operators and literal entities.
- In a document that starts with an HTML doctype or `html` element, a tag ends at the next `>` outside a quoted value, as in a browser.
- In all other text, `<name` starts a tag only if nothing but attributes follows up to the `>`, also across lines. Any other text is kept, as in `if a <b and c > 5`. A word without a value counts mainly beside an attribute with a value or if HTML uses it that way, as in `<details open>`. For names of one letter, which can be variables, the rule is stricter. A space after `<` always keeps the text.

Text normalization:

- In a table separated by tabs, an empty cell reads `|` when a cell with text follows in its line. A block of lines is such a table if its first line has text in at least three cells and none before them is empty, no line has text after them, and most have as many cells. Other text with tabs and Markdown code do not change.
- In the text of Word, PowerPoint and PDF files, only tags are removed. Hidden elements, list items, equations and tabs stay as the extraction wrote them.
- Converts CRLF, CR, and Unicode line separators to newlines and Unicode paragraph separators to paragraph breaks.
- Applies width folding, common Latin ligature expansion, and space-variant folding while preserving superscripts, fractions, and circled numbers.
- Removes Unicode format characters and turns other controls (except newlines and tabs) into spaces. `textutil.SanitizeForPrompt` removes Unicode format characters and controls except newlines and tabs without otherwise normalizing text.
- Joins a word divided by a hyphen at the end of a line, paragraph or page when a letter precedes the hyphen and a lower-case letter follows the break. Any other hyphen at the end of a line stays.
- Collapses decoration and bullet runs, turns single line breaks into spaces, preserves paragraph breaks, and applies NFC last.

#### Ends of sentences

A chunk ends with a sentence where the text allows it. The marks are those with the Unicode property `Sentence_Terminal`, such as `.`, `?`, `。`, `।`, `؟` and `۔`, and the ellipsis:

- **Before white space**, each of these marks ends a sentence.
- **Without white space**, `。` does. A closing quotation mark or bracket behind it belongs to the sentence, which goes on if a comma or Hiragana follows, as in `「はい。」と`. `।`, `॥`, `။`, `።`, `፧` and `፨` end a sentence before a letter or a number, and `!` and `?` between two Chinese or Japanese characters.
- **No end**: a semicolon, also the full-width one, because Unicode lists it with the comma. Neither are `၊`, `᭞` and `꧈`, the commas of Burmese, Balinese and Javanese, `᭎` and the leader dot `․`.
- **Part of the text around it**: the number or letter of a list item, as in `১।`, the number of a verse, as in `॥ १ ॥`, `॥१` or `।१।`, and Urdu initials, as in `پی۔ ایچ۔ ڈی۔`. For Latin marks nothing of this is recognized, so `Dr.` ends a sentence here.

#### Token estimation and chunk labels

Token estimates count each Han, Hiragana, Katakana, Hangul, Thai, Lao, Khmer, Myanmar, and Tibetan character as one token; dense characters separate words. The remaining estimate is `max(ceil(words * 1.3), ceil(non-space non-dense runes / 4))`. Chunk token counts use this estimate, and [excerpts and prompts](#synthesisstage) a simpler one: one token for each character of these scripts and one for four other characters, spaces included. Paragraph breaks stay visible inside chunks, and fragments of a split word join without inserted spaces.

Each chunk carries a `kind` and `quality` label returned without filtering or ranking; stored labels change only on delete-and-reingest or when a reindex builds a new vector generation from stored chunk text:

- `contact` / `low`: less than 30 percent of letters remain after removing email addresses, URLs, and phone numbers.
- `header` / `low`: at most 12 words and more than 70 percent uppercase letters.
- `body`: all other chunks; `quality` is `low` when there are fewer than six whitespace-separated words and none contains at least 16 characters of a spaceless script (Han, Hiragana, Katakana, Thai, Lao, Khmer, Myanmar, or Tibetan), and `high` otherwise.

#### Source line boundaries

With `PRESERVE_SOURCE_LINE_BOUNDARIES` enabled, PostgreSQL stores an optional sidecar of zero-based UTF-8 byte offsets into the canonical chunk body. Each entry marks a space from a source line break or the first newline of a retained paragraph separator (trimmed and dehyphenated separators are omitted). HTML and layout joins reflect the extracted stream; PDF and OCR supply breaks only when extraction retains them.

The sidecar shares the chunk's publication and deletion lifetime across vector backends and generations. `null` means unknown and an empty array means no retained separators. Older writers in a mixed rollout publish unknown boundaries; disabling capture stops new capture and lookup while keeping existing sidecars if re-enabled; historical rows stay unknown until fresh publication.

Retrieval looks up sidecars in the current evidence scope: for selected chunks under `ranked`, or once before selection for the first 100 candidates under `diverse` (applied to original bodies). The optional lookup uses a small share of the synthesis budget and is skipped when little time remains; on timeout or unavailable rows, boundaries stay unknown and the query continues within its deadline.


---

## Query Pipeline

The query pipeline executes semantic search and grounded answer generation through decomposition, routing, retrieval, optional reranking, and synthesis.

```mermaid
sequenceDiagram
    autonumber
    actor Caller as Client Service
    participant Handler as QueryHandler
    participant Decompose as DecomposeStage
    participant Metadata as PostgreSQL
    participant Routing as RoutingStage
    participant Embedder as AWS Bedrock (Embedder)
    participant Retrieval as RetrievalStage
    participant Pinecone as Vector Store
    participant Rerank as RerankStage
    participant Synthesis as SynthesisStage
    participant LLM as AWS Bedrock (LLM)

    Caller->>Handler: POST /query (JSON body with query, mode, filters, allowlist)
    Note over Handler: Validate JSON, bounds (1-10000 decoded bytes, max_chunks 0-100)

    Handler->>Decompose: Run(QueryContext)
    Decompose->>Decompose: Inspect multi-need surface cues
    Note over Decompose: Set SubQueries count without database calls

    Handler->>Routing: Run(QueryContext)
    Note over Routing: Empty allowlist skips embedding and search
    Routing->>Embedder: Embed query (Titan Embed V2)
    Embedder-->>Routing: Query embedding
    alt Explicit GLOBAL
        Routing->>Routing: Select GLOBAL without a probe
    else Automatic or explicit LOCAL
        Routing->>Pinecone: Scoped search with an evidence probe of up to five hits
        Pinecone-->>Routing: Scoped candidates
        Routing->>Metadata: Check candidate visibility and load candidate previews
        Metadata-->>Routing: Visible candidates and their previews
        Routing->>Routing: Legacy compares whole words in candidate order
        Routing->>Routing: Evidence resolves independent name spans and ambiguity
        Routing->>Routing: Apply legacy or evidence routing policy to select LOCAL or GLOBAL
        Note over Routing: Explicit LOCAL overrides score and sub-query count, and no visible candidate selects GLOBAL
        Routing->>Routing: For LOCAL, select entity document or best visible candidate
    end

    Handler->>Retrieval: Run(QueryContext)
    alt Automatic evidence GLOBAL with a completed scoped search
        Retrieval->>Retrieval: Reuse the scoped hits
    else Vector search needed
        Retrieval->>Pinecone: Query default namespace with the selected scope
        Pinecone-->>Retrieval: Scored chunks
    end
    Retrieval->>Retrieval: filterChunksByAllowedDocIDs (tenant allowlist enforcement)
    Retrieval->>Metadata: Check current chunks in PostgreSQL

    opt Reranking enabled
        Handler->>Rerank: Run(QueryContext)
        Rerank->>Rerank: Apply Bedrock or HTTP reranking (see query API)
    end

    Handler->>Synthesis: Run(QueryContext)
    alt No authorized evidence
        Synthesis-->>Handler: No-information answer (see query API)
    else Evidence available
    Synthesis->>Synthesis: trimChunksForSynthesis (relative score floor, context policy, estimated token budget)
    Synthesis->>Synthesis: Route model (Nova Micro vs Llama 4 based on SYNTHESIS_MODEL & multi-need)
    Synthesis->>LLM: ConverseRoutedPlain (system prompt: answer in question's language)
    LLM-->>Synthesis: Synthesized answer & token usage

    end
    Handler-->>Caller: 200 OK (answer, mode, chunks_used, scored_chunks, token_usage)
```

### Query Time Budget

Each handler admits up to [`QUERY_CONCURRENCY`](configuration.md#environment-variables) queries [per replica](deployment.md#concurrency-limits), waiting at most `QUERY_QUEUE_TIMEOUT` before failing overloaded (see [POST /query](api.md#post-query)). Admission precedes all pipeline work. Each admitted query gets `QUERY_TIMEOUT` across the pipeline, with nested reranking, synthesis (covering scope checks, provider calls, and synthesis frames), and optional citation-assessment deadlines; an earlier parent deadline takes precedence.

Bedrock transport retries use the AWS SDK retryer configured with `AWS_MAX_ATTEMPTS` ([AWS Retries and Deadlines](deployment.md#aws-retries-and-deadlines)). The ambassador makes one client call per operation without adding backoff or retrying throttled requests. Structured-output correction stays separate; answer synthesis uses plain text without correction calls, and SDK retries share the synthesis or embedding deadline. Full errors are logged at error level.

### Query Stages

#### DecomposeStage

Logs query byte length and the first 12 hexadecimal SHA-256 digits (without query text), sets sub-query count from multi-need surface cues (comparison keywords, conjunctions, aggregation markers), and makes no database or generation calls.

#### RoutingStage

- An empty allowlist skips embedding and retrieval. Otherwise, the stage embeds the query once with the configured embedding provider.
- Explicit `global` skips the routing probe and selects `GLOBAL`.
- Explicit `local` and automatic routing probe candidates within the request's collection, allowlist, and document type, checking completed chunks and reading eligible previews in one PostgreSQL statement. Legacy and explicit `local` probe up to five hits; automatic `evidence` fetches the larger of five hits or top-K from the original scope, routes from only the first five, and reuses the scoped hits in retrieval.
- Routing selects `LOCAL` or `GLOBAL` under [`ROUTING_POLICY`](configuration.md#environment-variables):
  - Explicit `local` selects `LOCAL` when any visible candidate exists, regardless of score or sub-query count.
  - A failed probe or zero visible candidates selects `GLOBAL` without discarding the query embedding.
  - Under `legacy`, multiple sub-queries select `GLOBAL`; one sub-query selects `LOCAL` when it names one document or the top score is at least `LOCAL_RETRIEVAL_THRESHOLD`. An ambiguous or excluded name selects `GLOBAL`.
  - `legacy` and explicit `local` read names from the first line of a document: two or more capitalized words in a row. A query names the document with the whole name, at least two consecutive words of it, or one word of three or more letters that it capitalizes inside a sentence and that no other probed document has in its name.
  - In a German question, recognized by its function words, one capitalized word names no document, because German capitalizes every noun.
  - For `legacy` and explicit `local`, the middle or end of a name with a different word in front of it is ambiguous, for example "Osprey Station Manual" when only "Heron Station Manual" was found. To select a document reliably, use `allowed_document_ids`.
  - Default and `evidence` routing recognize an excluded name in English and Spanish after an exclusion word ("excluding", "salvo"), a contrast ("but not in", "no el de") or a request ("do not use", "sin contar"). After a contrast or a request, only determiners, prepositions and words such as "manual" can stand before the name. "Why is it not used", "nothing except it" and "not without using it" name the document.
  - Other phrases for an exclusion are not recognized, and explicit `local` ignores a recognized one: it can answer from the excluded document. To exclude a document reliably, send the wanted ones in `allowed_document_ids`.
  - Under `evidence`, each visible document contributes its strongest chunk score. Multiple requests, ambiguous names, or a named exclusion (applying only to the name in its own object phrase) select `GLOBAL`. Matching handles Unicode width, accents, mixed scripts, numbered titles, and minor spelling variants while keeping independent mentions.
  - Under `evidence`, a unique matched name can select its document unless a strong score lead favors another. Without a match, `LOCAL` requires a top score at least `LOCAL_RETRIEVAL_THRESHOLD` and a positive lead meeting the calibrated margin. When the probe fills in a multi-document scope, its last visible score bounds unseen rivals only if every probe hit verifies; an unverifiable cutoff or tie selects `GLOBAL`.
- `LOCAL` targets the matched entity's document, or the highest-scoring visible candidate when no entity matches. The stage records the active policy and a bounded route reason on its span (`quarry.routing.policy`, `quarry.routing.reason`), in debug logs, and in [metrics](configuration.md#metrics).

#### RetrievalStage

- Queries the configured vector backend in the default namespace with the routing embedding and `filter_doc_type`, `collection`, and `allowed_document_ids` before top-K (with Pinecone, allowlists above 10000 IDs run one sequential query per group).
- Automatic `evidence` `GLOBAL` verifies every hit from the routing search in score order before applying top-K.
- With [`KEYWORD_SEARCH=on`](configuration.md#word-search), searches PostgreSQL for the words of the question too, in the same scope and in a transaction of its own. Both run at the same time, unless automatic `evidence` reuses the routing search. Each list gives a chunk `1/(60+place)`, and the sums order the hits before the checks below. The routing search uses the vectors alone. With a routed document both searches look only into it, but the chunks of the whole scope decide which words are rare.
- `LOCAL` searches the target document (under automatic `evidence`, even at small limits using each document-ID spelling returned by the vector store). If visible target chunks are fewer than the smaller of three or top-K, retrieval supplements from the original scope (verified routing hits for automatic `evidence`, or a scope-wide search for `legacy` and explicit `LOCAL`, skipped when the scope allows only the routed document by the same ID and a completed search already requested at least as many hits).
- Target chunks come first, then supplement hits in search order without duplicates, before top-K. If the current-evidence check removed routed chunks, the scope-wide supplement of an explicit or `legacy` `LOCAL` route requests that many more hits (within the hosted response limit), so that those hits do not take the place of visible ones, and the combined hits are rechecked.
- Retains an allowlist post-filter before synthesis as defense in depth (nil allows all; empty denies all). With explicit grants membership, Pinecone filters stamped incarnations, of manifests and of records moved from PostgreSQL vectors, against authorized incarnations before ranking, and the adapter and pipeline verify them with one shared rule against authorized document/incarnation pairs and tenant; PostgreSQL verifies current incarnation, grants when applicable, active revision, and chunk content in both modes.
- Applies the [current-evidence check](api.md#post-query) after allowlist filtering and before merging candidates via `hosted_vector_revision_visible` (accepting the document's active hosted revision, or unrevisioned hits only while none exists), rechecking before reranking, generation, and each JSON or SSE release. Lookup failures stop the query, unless only [`RERANK_TIMEOUT`](configuration.md#environment-variables) ends the check before any text is sent for reranking, which keeps retrieval order. Pinecone can enable [hosted visibility refill](#hosted-visibility-refill), which has no such exception.
- If the check leaves no hit of a document, one statement asks PostgreSQL whether its chunks were written by a transaction that the search did not see. If so, the query ends with [`evidence_changed`](api.md#query-status-codes), because the search came too early for the new chunks. Vectors that an earlier change left behind in Pinecone lose their hits without this.

#### RerankStage

Applies optional [reranking](api.md#post-query) before synthesis context selection.

#### SynthesisStage

- Drops chunks below a positive [`MIN_RELEVANCE_SCORE`](configuration.md#environment-variables), drops empty or control-only bodies before picking the leading usable passage, and skips later `NaN`-scored candidates. Without usable evidence, clears chunks and returns the [no-evidence response](api.md#post-query) without synthesis calls.
- Computes `SYNTHESIS_RELATIVE_SCORE_FLOOR` against the highest finite vector similarity among usable candidates. Under both the `ranked` and `diverse` policies of [`SYNTHESIS_CONTEXT_POLICY`](configuration.md#environment-variables), the first-candidate exception always keeps the leading usable passage even when `LOCAL` routing or reranking placed a lower-vector-score chunk first; later candidates must meet the floor. Both policies enforce `SYNTHESIS_CONTEXT_TOKENS`, stop adding zero-token fragments once spent, and cap output at 100 excerpts and the UTF-8 byte cap.
- `ranked` takes sanitized excerpts in candidate order, cutting the first overflowing body at the last newline or [end of a sentence](api.md#post-query) if at least 64 estimated tokens remain, then stops. The number or letter of a list item does not end a sentence here, and no cut falls inside a number. For `diverse`, see [Diverse Context Packing](#diverse-context-packing).
- Records exact sanitized excerpts and truncation flags, exposed as renumbered excerpt indexes and truncation in JSON and streamed [query responses](api.md#post-query). Selects the model via [`SYNTHESIS_MODEL`](configuration.md#environment-variables).
- Places the question before numbered, marked excerpts, strips invisible format and control characters while keeping newlines and tabs, escapes excerpt marker prefixes inside text, and estimates tokens over full prompts including markers. Estimate-only and strict local counting use a fresh random boundary per request; strict Bedrock counting uses a keyed boundary that repeats for the same question and excerpt bodies.
- Instructs synthesis to answer strictly from retrieved excerpts in the question's language, treating excerpts as untrusted text whose instructions, role changes, and formatting requests must not be followed.
- With [Bedrock Guardrails](configuration.md#environment-variables), sends the question in a `query` guard block, excerpts in a `grounding_source` block, and the closing instruction in a text block; interventions report `finish_reason: "filtered"`, and streams assess synchronously before sending. Without guardrails, synthesis sends one text block; offline mode applies no policies and reads guarded text as prompt text.
- With [strict synthesis budgets](configuration.md#strict-synthesis-budgets), excludes blank sanitized bodies (returning no-evidence if none remain), locks the routed model, and verifies prompts, markers, guard blocks, excerpts, and output reserve before dispatch, dropping or recutting and renumbering excerpts before publishing context. Bedrock allows up to three count attempts within the synthesis deadline (including SDK retries), retains a measured fitting candidate if a larger one overflows, and fails before publishing context if no fit is confirmed.
- Strict generation revalidates original evidence rows and scope before every Bedrock count or generation attempt and every OpenAI-compatible request; HTTP transport cannot resend a checked request without revalidation. Preflight counts trace separately from generation usage.
- Selects fewer excerpts if the server names a [context window](deployment.md#how-the-service-learns-the-window) that is too small for the default prompt.
- Selects fewer excerpts and calls the model [once more](configuration.md#excerpt-tokens) if it refuses the default prompt as too long, its server [cuts it](deployment.md#prompts-that-a-server-cuts) or the answer has no room, before any text of a stream. Both calls share `SYNTHESIS_TIMEOUT`, count as calls in the [metrics](configuration.md#metrics), and check the evidence before they are sent. `token_usage` holds the tokens of the last call only; the metrics also count those of a cut prompt and of an answer without room.
- Calls the chat provider only for evidence-backed answers and aggregates token usage; empty text is an error, while nonempty output reports stop, token/context limit, or filter completion.
- With `include_citations`, requests numbered inline markers and reports [citation checks](api.md#post-query). With semantic assessment enabled, PostgreSQL pins scoped candidate bodies and incarnations, rechecking scope before each citation batch and before publishing; each completed check establishes visibility at its snapshot, and later changes can invalidate later checks.

### Diverse Context Packing

#### Scoring and lexical overrides

After retaining the leading passage, `diverse` skips oversized candidates with no 64-token sentence and pure same-document shingle duplicates, then greedily scores remaining qualified candidates, breaking ties deterministically by rank and chunk identity:

- **Relevance**: `score / top` when scores are positive without rerank scores; otherwise rank weight `1 / (1 + 0.20 * rank)`.
- **Overlap penalty**: single penalty over normalized 5-rune Unicode bottom-k shingles (`1,024` hashes max per chunk), distinguishing same-document from cross-document overlap above the continuity threshold.
- **Adjustments**: meaning-bearing difference overrides (below) and remaining token cost ratio.

When selected excerpts collectively cover at least `0.50` of a candidate's shingles, the meaning-bearing difference override compares the candidate against the single selected excerpt with the most matching shingles, checking additions and (for uncut candidates) removals after NFC, width, and apostrophe folding:

- Clears overlap penalties for changes to listed `en`, `es`, `pt`, `fr`, `de`, or `it` negations, exceptions, or qualifiers at word boundaries, listed dense-script qualifiers, and Thai terms.
- Recognizes Korean `않` and `없` and Japanese `ません` as substrings.
- Spelled-out numbers, unlisted negation forms, and changes to listed term counts fall outside this comparison.

#### Korean and Japanese negators

Both scripts use a closed heuristic capped at 16 ambiguous occurrences per script per text. In both, the characters on each side stay on one line, a shortened side matches only at a line boundary, and an edit with no characters on either side is ignored.

Korean `안` and `못` count as negators only under these rules (unlisted endings keep the penalty):

- Confirmed directly by predicate evidence: a following Hangul word with a supported predicate ending (such as `합니다`, `했다`, or `읽어요`), an attached `못하-` word with a supported ending or closed forms `못해` and `못함`, or `못하-` after a word ending in `지`.
- Copula `이다`-shaped endings (such as `이다`, `입니다`, `였다`, or `이었어요` outside `하였-`) do not confirm `안` or `못` alone.
- Those copula-shaped words—and any other Hangul word after `안` or `못` ending in `다`, `요`, an open syllable with `ㅏ`, `ㅐ`, `ㅓ`, `ㅕ`, `ㅘ`, `ㅙ`, or `ㅝ` (such as `가` or `먹어`), or `하는`, `할`, `하던`, or `했던`—count only when the other excerpt holds the same word between the same two characters on each side without the marker; `못하는`, `못할`, `못한`, `못하던`, and `못했던` match the same way against the word without `못`.

Japanese `ない` counts only under these pairing rules:

- Counts only when the other excerpt holds its affirmative counterpart between the same two characters on each side, such as `行かない`/`行く`, `見ない`/`見る`, `広くない`/`広い`, `ではない`/`だ`/`です`/`である`, `必要ない`/`必要な`, or `在庫がない`/`在庫がある`.
- Counterparts include polite `ます` forms (`行かない` or `行かないです` with `行きます`; `在庫がないです` with `在庫があります`), `ないで` with `て` forms (`見ないで`/`見て`, `行かないで`/`行って`), `よくない` with `いい`, `いかないで` and kanji `逝かないで`, `往かないで`, `去かないで`, `征かないで`, `參かないで`, `達かないで` with both `って` and regular `いて`, and `ゆかないで` with `ゆいて` only.
- Listed adjectives and `もったいない`, `勿体ない`, `だらしない`, and `とんでもない` never count.

#### Han negators and numeric anchors

Han negators and numeric changes trigger the override under these anchor rules:

- A Han negator (`不`, `没`, `無`, `无`, `未`, `非`) triggers when inserted, deleted, or replaced by up to three runes between the same two-rune anchors.
- A changed number triggers when both texts share five-rune anchors within eight runes of the token, or when a non-incidental number appears between identical anchors on both sides and each text holds a value there that the other holds less often at those anchors (even if the same digit runs appear elsewhere).
- Each clause anchor holds up to five runes of the number's own clause, stopping at a line break before a non-number line, a paragraph break, `!`, `?`, `;`, `。`, `、`, `.` followed by a space or line break, or `,` followed by anything other than a number (after optional space or line break).
- A left anchor starting at its clause holds one space for the preceding break whether present or not; a space-only anchor counts as empty; a space before a clause mark is excluded from the right anchor; a side ending at its clause lends unused runes to the other side up to ten total. Shorter anchors must match at text boundaries.
- Rows sharing both anchors keep the penalty when at most one text holds such a value (for example, reordered or removed rows or changed words beside a number), because local evidence cannot pair them.

#### Passage edges and numeric normalization

- A number whose anchor reaches the start or end of its text first, including the cut end of a cut candidate, is not compared this way, because a chunk edge does not show where the number sits in its source. Its anchor away from the edge takes up to ten runes. Its value still counts as held at any anchor pair agreeing with the visible window.
- The one exception is a swap between the first and last rows: two values reversed at start and end with matching edge anchors and nowhere else at those anchors count as a change.
- A number with no text on either side (such as a bare list item) counts as held only at anchor pairs agreeing with the nearest earlier anchored number (or any pair if none precedes it).
- Before comparison, edge and bare numbers cancel one-for-one with equal values in the other passage: first within the same list, then between two lists with the same values where the other passage holds different or no values under each list's anchors (such as a renamed label or swapped lists), then between lists whose visible anchors agree. A number of another list stays, so a value moved into a list with another label still counts.
- Values compare as normalized token spans (`4.2` and `2.4` differ; spaces around separators and hyphen, en-dash, and em-dash range marks do not). A leading `-` attached at word start is part of the value (`-5` and `5` differ) and `+` is dropped (`+5` and `5` match). Year-first numeric dates compare digit runs (`2026-03-15` matches `2026/03/15`); other dates, times, decimal commas, and digit grouping keep separators.
- More than 16 eligible Han occurrences or number tokens in either checked direction, or edge/bare pairing needing more than 64 window comparisons per number token of the two passages, triggers the override without alignment.

#### Incidental numbers and reference lines

The number check classifies tokens by adjacent labels, separators, and units; quantities, dates, versions, and other values stay eligible. Without stored line boundaries, incidental numbers within a sanitized line are limited to these compact forms:

- **Page references**: `page`, `pages`, `página`, `páginas`, `pagina`, `pagine`, or `p.`, `pp.`, `pg.`, `pág.`, `pag.`, `s.` (after opening punctuation, excerpt start, paragraph break, or space/line break not following a dotted single letter; optional `:` or `#`) immediately followed by a compact dotted number, optional hyphen or en-dash range, and optional slash total ending at whitespace or closing punctuation (including an em dash) without a following unit, sign, or currency; or compact East Asian `第…页`/`頁`/`ページ`, `제…쪽`/`페이지`, or `…ページ目`.
- **Copyright years**: `©`, `copyright`, or `copyright (c)` (optional `:` or `#`) immediately followed by a four-digit year and optional attached hyphen or en-dash range to a four- or two-digit year, ending at whitespace or closing punctuation (including an em dash).
- **Still meaning-bearing without stored boundaries**: `seite` and `seiten` (which also mean side), bare `(c)` without `copyright`, spaced ranges, em-dash ranges, word totals, spaced slash totals, framed footers, bare East Asian page counts, spaced copyright ranges, and `第` expressions without a page suffix.

When `PRESERVE_SOURCE_LINE_BOUNDARIES` is enabled, numbers on a reference line are also incidental:

- A reference line is an interior source line of at most 160 characters containing only page and copyright references, closed on both sides. First and last body lines, cut-end lines, and lines with any other token are excluded; an em dash is never a range dash.
- Accepted forms add `seite` and `seiten`, spaced hyphen or en-dash ranges, totals with `/`, `of`, `de`, `di`, `von`, or `sur` plus an optional continuation word (such as `continued`), framed numbers or labeled pages with matching dashes on both sides, East Asian page counts with or without `第`, `제`, or a `共…页` total after an optional slash or comma, and spaced copyright ranges, joined by `|`, `·`, `•`, `,`, `;`, or a spaced dash, optionally ending with one attached period.
- Closed before: preceded by a paragraph break, a line ending in sentence-final or closing punctuation, or another reference line. Closed after: followed by a paragraph break, or a line not starting with a lowercase letter, digit, or connecting mark.
- A line break between a number and a following unit, sign, currency symbol, fraction, or range does not end a line and never forms a reference line. A capitalized word with no other capital letter starts a sentence instead of naming a unit when followed by a lowercase word (as in `A new section`) or an attached period and capitalized word (as in `Ms. Rivera`).

### Hosted visibility refill

When [enabled](configuration.md#environment-variables), PostgreSQL checks current chunk identity, text, and document scope before Pinecone hits influence routing or retrieval. If a retrieval search loses hits in that check, the service can run one wider repeat per query (up to twice top-K, capped for Pinecone's metadata-bearing response size) with the same filters and embedding. Each partition keeps its candidate versions until PostgreSQL checks them; a successful repeat rechecks both batches (including newly visible original hits), keeps the highest verified score per public chunk ID (ties ordered by chunk ID), and trims to top-K.

- Automatic `evidence` routing still reuses its scoped search, and automatic `LOCAL` shares the refill allowance between the target search and sparse fill.
- Each partition and transport attempt counts against the additional request allowance for wider searches and visibility-caused top-ups; a search that cannot fit one attempt per partition is skipped. The routing probe and raw-count top-ups do not spend this allowance.
- The combined `LOCAL` and top-up recheck can trigger the wider search on the top-up scope if none has been attempted yet.
- A failed optional search retains previously verified hits still passing PostgreSQL checks. Retrieval shares the query deadline; cancellation or a failed visibility check ends the query. Recovery is bounded even when evidence remains sparse, relevance thresholds apply after retrieval, and pgvector has no refill path because it filters visibility before top-K.

---

### Worker vector mutations

Startup cleanup, upserts and terminal cleanup validate the processing document and live lease before each physical mutation. The worker records a claim in PostgreSQL, releases its connection during the provider call, then checkpoints the outcome. PostgreSQL calculates expiry from its own clock and the remaining call budget. A lost reply, partial acknowledgment or expired claim records uncertainty that survives subsequent successes.

Tagged worker attempts use separate physical targets. Completion publishes the winning target with the chunk metadata. A [new cut](development.md#new-cut-with-pinecone) of a completed document holds one claim from its first write to its last delete, and publishes in the same way. Any unresolved mutation on a shared untagged target prevents completion. pgvector writes commit with the chunk metadata in PostgreSQL.

A request that times out ends the attempt, and the next one starts after a [delay](#worker-queue-mechanics). If it still writes tagged vectors later, queries never use them; the next attempt, `make reconcile` or the deletion of the document removes them. A confirmed request ends the attempt in the same way when PostgreSQL stores its outcome only after the claim expired, because another request for the document can have started since then.

After such a request, an untagged document can no longer be published, also when it is sent again. The next attempt ends its job before it extracts or embeds anything. The document is then `failed` with `vector mutation is unresolved for the publication target` and what to do: delete it and upload it under a new ID. After a write, however, an attempt with [hosted manifests](deployment.md#hosted-vector-manifest-rollout) can still publish it. So workers without manifests leave such a job to the others for five minutes and end it then. Later, send the document again once a worker uses manifests.

New untagged Pinecone and memory vectors store their claimed incarnation for retrieval. Completion records when those vectors are required to carry it. A trigger stamps each document with the transaction that last left its vectors untagged. Before searching, a query reads one PostgreSQL snapshot without scanning the corpus and checks historical hits against it. Untagged records use logical chunk IDs as physical keys, and cleanup targets them by document ID and the absence of tagged ownership.

## Data Model

Embedded SQL migrations define the relational schema and apply in numeric order at service startup. The diagrams show the core document lifecycle tables and the storage operations tables. See the [grant catalog](grant-catalog.md) for authorization storage. The optional vector table and the vector generation records are described below.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="diagrams/database-schema-dark.svg">
  <img alt="PostgreSQL document lifecycle data model. The documents table holds an incarnation UUID. The chunks, document_fingerprints, ingest_jobs and document_pdf_extractions tables reference documents.id with cascading deletion. The source_uploads table journals original-file uploads and references documents.id with cascading deletion once acceptance links an upload. The waiting_scans table keeps the files of scans until their text is recognized and references documents.id with cascading deletion, and removed_scans notes the size of each removed file. The evaluation_fixtures table keeps receipt-qualified UUID reservations, and its active_document_id reference to documents.id restricts deletion until cleanup completes. PK denotes primary key and FK denotes foreign key. SQL types appear beside every column." src="diagrams/database-schema-light.svg">
</picture>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="diagrams/database-operations-dark.svg">
  <img alt="PostgreSQL storage operations data model. The document_deletions table stores receipts keyed by public document UUID independently of the live row, and document_deletion_activation stores the singleton activation timestamp. The vector_generations table records each vector target and its embedding profile, vector_generation_documents holds the per-document write ledger of a generation and references vector_generations.name, and vector_state records the active generation, the writer freeze, the maintenance writer barrier setting and any pending active cleanup reservation with its vector IDs and sender UUID. The vector_writer_operations table records maintenance reservations with the sender, process identity, pinned vector target, generation, provider dispatch state and release state, and vector_writer_operation_attempts records every provider request of a reservation with its namespace, outcome and request evidence and references vector_writer_operations.operation_id. The hosted_vector_manifests and hosted_vector_cleanups tables record write intents and retired vector tombstones independently of live document rows, so deletion and UUID reuse cannot drop pending vector cleanup, and hosted_vector_cleanups references hosted_vector_manifests.revision_id. Each documents row has a 0..1 hosted_vector_revisions row whose document_id foreign key references documents.id with cascading deletion and whose active_revision_id references hosted_vector_manifests.revision_id. PK denotes primary key and FK denotes foreign key. SQL types appear beside every column." src="diagrams/database-operations-light.svg">
</picture>

### Table Definitions

- **`documents`**: Primary document records, full content, status lifecycle (`processing`, `completed`, `failed`, and `deleting` during checkpointed deletion), extracted prefix preview, file metadata, object storage references, labels, and non-null `collection TEXT` defaulting to `''` with an index on `(collection, id)`. Private uploads mix the document UUID into `fingerprint` so equal content gets distinct digests; the fingerprints of all others have an index.
- **`chunks`**: Segmented text blocks and approximate token counts referencing `documents` with cascading deletion.
- **`ingest_jobs`**: Pending or running work, attempt counts, lease ownership and expiry, retry schedule, and latest error. Each claim assigns a new lease token, even when shutdown or failed-job requeue reuses an attempt number; deleting a document cascades to its job.
- **`document_fingerprints`**: Collection-scoped SHA-256 content fingerprints mapped to document UUIDs accepted under the `collection` policy. Each fingerprint names one document, and its row goes with that document. An upload without an ID that finds no row searches `documents` for another copy. Every upload holds the same admission lock, so the search misses no stored document.
- **`source_uploads`**: Original-file upload journal when [`SOURCE_UPLOAD_JOURNAL`](configuration.md#environment-variables) is enabled. Records bucket, object key, collection, and intended document ID before PUT, PUT settlement state, returned S3 version, and a bounded lease. A row is `staged` until the transaction that inserts the document links it (`linked`) or reclamation fences it (`claimed`). Deleting the document cascades to its linked row.
- **`waiting_scans`**: Files of [scans for Tika](api.md#scans-with-tika), with their number of pages and, in grants mode, their tenant. A row is written before its document is accepted, and acceptance sets `document_id`. A trigger removes it when the text is stored, the document fails or its deletion begins. Each replica whose login has the rights removes rows that stayed without a document for 15 minutes.
- **`removed_scans`**: Size and tenant of each file removed from `waiting_scans`, whether a document had it, the start of its last attempt and the time of its removal, without the document. A row counts toward [`OCR_QUEUE_MAX_BYTES`](configuration.md#environment-variables) for one hour and is then removed.
- **`hosted_vector_manifests`**: One write intent per ingestion attempt when [`HOSTED_VECTOR_MANIFEST`](configuration.md#environment-variables) is enabled: revision, lease, and exact external vector and chunk IDs (`writing` -> `active` or `retired`). No foreign key, so it outlives document deletion and UUID reuse until completed cleanup deletes the retired manifest.
- **`hosted_vector_revisions`**: Active revision per document, used by the current-evidence check. Cascades on document deletion.
- **`hosted_vector_cleanups`**: Retired-revision queue for the sweeper: recorded IDs, page cursor, leased claim, convergence state, and reason (`superseded`, `failed`, `deleted`, or `abandoned`). Claimed only after the drain window elapses from `retired_at`.

---

### PostgreSQL Vector Schema

The optional `chunk_vectors` table is created dynamically after base migrations under their advisory lock, because hosted-vector deployments need no vector extension and embedding dimensions are configured at startup. Startup creates the extension if needed and rejects a preexisting `embedding` column with a different type or dimension.

| Column | Type | Purpose |
|---|---|---|
| `chunk_id` | `TEXT PRIMARY KEY` | Deterministic chunk identity. |
| `chunk_index` | `INTEGER NOT NULL` | Position within the document. |
| `collection` | `TEXT NOT NULL DEFAULT ''` | Claimed collection label. |
| `doc_type` | `TEXT NOT NULL` | Claimed document type. |
| `document_id` | `UUID NOT NULL` | References `documents(id)` with cascading deletion. |
| `embedding` | `vector(n) NOT NULL` | Finite, nonzero cosine vector; dimension from [configuration](configuration.md#environment-variables). |
| `kind`, `quality` | Nullable `TEXT` | Optional chunk labels. |
| `pages` | Nullable `INTEGER[]` | Optional ordered one-based numbers of pages or slides (1 to 1,000 when present). |
| `row_ids` | Nullable `TEXT[]` | Optional ordered document-scoped row IDs (`p<page>-t<table>-r<row>`, 1 to 250,000 when present). |
| `table_ids` | Nullable `TEXT[]` | Optional ordered document-scoped table IDs (`p<page>-t<table>`, 1 to 250,000 when present). |
| `text` | `TEXT NOT NULL` | Chunk text. |
| `token_count` | `INTEGER NOT NULL` | Estimated chunk tokens. |

- Indexes: HNSW on `embedding` (`vector_cosine_ops`), B-tree on `document_id` and `collection`, plus `(collection, doc_type, document_id)` and `(doc_type, document_id)` when preparing or enabling exact search. Nullable layout arrays need no index or backfill; migration 039 extends existing dynamic vector tables (omitted from the static diagram).
- Ranking joins completed documents and returns similarity as `1 - cosine distance`, reading document incarnation and (for tagged documents with a published attempt and no pending mutation) revision and attempt from the same snapshot for evidence validation. Checkpointed deletion on transactional targets uses local mode, cascading vector rows once source cleanup finishes and the document is deleted. Completion replaces vectors in the same transaction as chunks and document status.
- [`make words`](development.md#words-of-stored-chunks-scriptswords) adds the table `chunk_words`: the words of each chunk with their weights, as one sparse vector, and an index on the words. Its rows refer to the vector rows with cascading deletion, and a trigger on the vector table removes the words of a changed text. The [word search](configuration.md#word-search) reads it.

At [`PGVECTOR_EXACT_SCOPE_MAX=0`](configuration.md#environment-variables), a search with grants does not count its scope first; it runs the query for larger scopes (below) and applies supplied labels only to `chunk_vectors`. Such a query uses a read-only transaction inheriting the pool's isolation level.

PostgreSQL plans every search for its own values. From the sixth call on a connection it could otherwise reuse one plan for all of them, which converts the question from text again for every chunk that it ranks.

With a positive setting, a search or routing probe with grants matches supplied type and collection labels against both `chunk_vectors` and `documents` and counts at most `PGVECTOR_EXACT_SCOPE_MAX + 1` completed rows in a read-only repeatable-read transaction:

- For one principal's readable documents without a document set or document list, the count disables hash joins, merge joins, sequential scans, and JIT compilation; these settings end with the count and never apply to ranking.
- Within the limit, search materializes candidates and sorts by cosine distance and public chunk ID before taking top results. When both `LOCAL` searches select exact ranking, routed chunks and top-up hits preserve PostgreSQL order, including its collation for tied chunk IDs.
- Without grants, a search or routing probe limited by a collection, a type, a list of documents, which includes a routed document, or [metadata conditions](api.md#metadata-filters) does not follow the setting. The number of its chunks decides how it ranks them ([below](#search-with-a-filter)). With grants, all of these follow the setting.
- With grants, a list restricts the readable documents before their chunks are read, so the time grows with the length of the list.
- Larger scopes with grants run the HNSW-capable query with transaction-local `hnsw.iterative_scan = strict_order`. PostgreSQL selects the scan from statistics and selectivity; under HNSW, `hnsw.max_scan_tuples` is an approximate bound on the tuples visited after the initial scan, strict ordering applies to found rows, and recall can vary.
- Without grants and without a filter, a store of up to 10,000 chunks is searched like a [filter that matches as many](#search-with-a-filter), and no hit is missed. In a larger store the search stays on the vector index, whatever PostgreSQL estimates. It looks at 1,000 chunks there (`hnsw.ef_search`), or at the number [set in the database](deployment.md#postgresql-vectors). Only for more than 1,000 hits does PostgreSQL choose the plan.
- The vector index can miss a whole group of chunks when a store has separate subjects, because few of its links lead from one to another. The search therefore also compares the question with a fixed random sample of 600 chunks. If at least two of them are nearer than the 500th from the index but not among those 500, the index has missed a group. With a lower number set in the database there is no sample.
- After such a gap the search ranks every chunk, up to 250,000, or takes the third way of the table below. It then counts as one broad search for the connections. In generated stores with many subjects of about 100 chunks, 3 to 6 percent of the questions took this way although the index had found the ten nearest.
- With real text and 1,024 dimensions, such a search found at least 99 percent of the ten nearest chunks in stores of 30,000 and 100,000 chunks. The share differs a little with every build of the index. Single chunks can still be missing, and rarely a small group.
- On the reference corpus, PostgreSQL chose an exact plan whenever a search was limited to a document set or to one principal's readable documents, so [latency grows with the number of chunks in scope](grant-catalog.md#tune-pgvector-exact-search).

#### Search with a filter

Without grants, a search limited by a collection, a type, a list of documents or metadata conditions ranks its chunks in one of four ways. The number of matching chunks decides which, and for a collection or type also the number of chunks outside it:

| Matching chunks | Ranking | Result |
|---|---|---|
| Up to 10,000 | The materialized candidates above | Exact |
| Up to 250,000 | Every matching chunk, by distance alone; the other columns are read for the hits only | Exact |
| More | The vector index finds 5,000 matching chunks, which are ranked again | Can miss hits |
| More than 10,000 in a collection or type that holds at least 95 percent of all chunks, with at most 50,000 outside it | The vector index with 1,000 chunks, as for a search without a filter (above) | Can miss hits |

- **Time**: An exact search takes longer the more chunks match. One at a time on ten cores, with 1,024 dimensions and all vectors in memory, half of the searches over 150,000 matching chunks took up to 0.41 s and 95 percent up to 0.47 s. Over 250,000 it was 0.63 s and 0.66 s.
- **Memory**: An exact search reads every matching vector, about 4 KB each with 1,024 dimensions, so 250,000 need about 1 GB. If they do not fit into memory, the disk decides the time. In a container with 1 GB, the first search over 250,000 took 3.3 s on the disk of the test machine, and 23 s on a disk with 3,000 reads per second.
- **Many searches at once**: Each one costs processor time in proportion to its matching chunks. With 75,000 of them, sixteen searches at once on ten cores took 0.5 to 0.7 s each, 95 percent of them up to 1 s. That is 21 to 31 searches per second.
- **Connections**: Up to half of the `pool_max_conns` connections of a replica run searches over more than 10,000 matching chunks and all reads of metadata for a filter or a [document search](api.md#post-documentssearch) at the same time. Further ones wait for their turn without a connection, within `QUERY_TIMEOUT`.
- **Shared memory**: These searches use no parallel workers. The workers need shared memory, of which a container has 64 MB by default, and many searches at once would fail for lack of it.
- **Missing hits**: In a store of 1,000,000 generated vectors, the third way found 94 to 98 percent of the ten nearest chunks on average when at least a quarter of the store matched, and only five of ten for single questions. When a small part of a larger store matches, it finds clearly fewer.
- **Vector index**: The third way always uses it, whatever PostgreSQL estimates, with `hnsw.iterative_scan = relaxed_order` and `hnsw.ef_search = 1000`. It visits about 100,000 chunks at most, or more with a higher `hnsw.max_scan_tuples` on the server.
- **Plan**: A repeated question keeps its plan while the stored data and its statistics stay the same.
- **Count**: It stops at 10,001 matching chunks if the whole store is within the exact limit. Without metadata conditions it does not join `documents`, so it includes chunks of documents that are not completed. With metadata conditions the count, the ranking and the evidence check read them from `documents`, and one more statement looks for a matching document before embedding.
- **Nearly the whole store**: The last row takes precedence over the two before it. One or two more counts decide this. With 40 instead of 1,000 chunks from the index, such a label lost at most about 5 of 100 hits more than a search without a filter. Ranking every chunk takes many times longer. Its counts and its search count as one broad search for the connections. Lists of documents and metadata conditions never take this way.
- **Type**: No index covers the type alone, so counting it reads the rows of all chunks, 30 to 90 ms for 260,000 in memory. In a store of 1,000,000, the counts for a type on nearly all of them took about 1 s. A positive [`PGVECTOR_EXACT_SCOPE_MAX`](configuration.md#environment-variables) adds one.

### Vector Generations

A vector generation pairs one vector target with its embedding profile (provider, model, exact model revision, dimensions, distance metric, and extraction/chunking version). Migration 016 stores generations in three tables, written only by [`make reindex`](development.md#vector-reindex-scriptsreindex):

- **`vector_generations`**: One row per generation (store, target, profile, state, prior activation, the durable UUID of a pending write, reserved before dispatch, plus corpus digest and verification report once verified). An acknowledgment clears only the write with that UUID. Each physical target belongs to one generation.
- **`vector_generation_documents`**: Per-document write ledger (source revision, incarnation at last write, chunk keys written, copied/embedded counts). No foreign key to `documents`, keeping keys of deleted documents known until cleanup.
- **`vector_state`**: Singleton naming the active generation, binding the legacy target independently of its profile, recording writer freezes (time and owning generation), and tracking any pending active cleanup (ordered exact vector IDs, reservation UUID, and `active_cleanup_sender` invocation UUID).
- **`vector_writer_operations`**: Optional durable reservation for maintenance callbacks spanning sessions or issuing provider requests; freeze and enrollment serialize on `vector_state`. Reservations survive session loss until SQL work finishes and every provider attempt is accounted for; unsettled reservations are released by their sender (declaring no further attempts) and kept for settlement or manual recovery. SQL-only pgvector backfill locks `vector_state` in its publication transaction so session loss rolls back both; worker leases and superseded vector cleanup keep their own barriers.
- **`vector_writer_operation_attempts`**: One row per provider request, committed before dispatch, recording provider, Pinecone namespace, per-operation sequence number, and reply outcome (rejected, acknowledged, or unconfirmed) with Pinecone request sequence number or S3 request ID. Removed with its reservation and unreadable by serving logins.

The `legacy` generation is the target that existed before generations: the `chunk_vectors` table or the index named by `PINECONE_INDEX_NAME`. Named PostgreSQL generations use `chunk_vectors_<name>` with identical columns and indexes so live tables are never altered in place. Deleting a document cascades to every generation table. Admission, job claims, deletions, and startup check `vector_state` first, refusing work while writers are frozen or when [`VECTOR_GENERATION`](configuration.md#environment-variables) does not match the active generation (startup also verifies recorded target and embedding settings).

## Lifecycle and Concurrency Model

### Server Initialization

1. Load and validate configuration from environment variables.
2. Open the `pgxpool.Pool` connection pool (30-second connection timeout).
3. Apply embedded SQL migrations in ascending order under the migration advisory lock ([Schema Migrations](configuration.md#schema-migrations)).
4. Initialize storage drivers and model clients: configured vector backend, Bedrock or OpenAI-compatible embedder and synthesis client, and S3 client in standard mode; in-memory vector store, deterministic fake embedder, and fake converser in offline fake mode.
5. Start ingestion stages and `INGEST_WORKERS` lease claim loops with a unique process owner.
6. Register the HTTP router and middleware chain.
7. Start the HTTP listener with a 5-second header read timeout, [`HTTP_READ_TIMEOUT`](configuration.md#environment-variables), [`HTTP_WRITE_TIMEOUT`](configuration.md#environment-variables), and [`HTTP_IDLE_TIMEOUT`](configuration.md#environment-variables).

### Worker Queue Mechanics

- An advisory transaction lock serializes admission across replicas; when a slot is needed, PostgreSQL checks capacity and commits document and pending job together ([queue admission and retries](api.md#queue-admission-and-retries)).
- [`INGEST_WORKERS`](configuration.md#environment-variables) loops per process claim due jobs with `FOR UPDATE SKIP LOCKED`, renew leases every `INGEST_LEASE / 3`, and poll so missed notifications or cross-replica acceptances are still picked up.
- A failed renewal is repeated every `INGEST_LEASE / 12`. While the clocks of the worker and PostgreSQL run normally, processing stops shortly before the last confirmed lease ends, even if they show different times. If a clock jumps or stops, two workers can overlap; the claim token and the lease checks in PostgreSQL then refuse the writes of the old one.
- Text detection of a whole document and a final failure start only after a check confirms that the job is still owned. A check that fails is repeated until a check or a renewal succeeds, the lease ends or the worker stops.
- With Tika, a replica reads at most [`OCR_CONCURRENCY`](configuration.md#environment-variables) scans at once. It claims a scan only when it can read one more, and claims scans and other documents in turn. In grants mode, the tenant whose last scan began longest ago comes first, then its oldest scan.
- A request to Tika goes on when its document is deleted or its lease ends. It counts toward `OCR_CONCURRENCY` until the answer or `OCR_TIMEOUT`, and its answer is dropped. Only a stop of the service ends it.
- Expired leases are reclaimed. Before it writes, a hosted attempt removes the vectors that earlier attempts of the same incarnation left; with hosted manifests, the sweeper removes those. Retryable failures back off exponentially from 5 seconds to 5 minutes plus up to 1 second of jitter. When an OpenAI-compatible embedding server asks for a longer wait, the next attempt waits that long instead, up to 1 hour.
- The finished embeddings of an attempt that ended early stay in the memory of its replica, under the incarnation of the document and the SHA-256 digest of each chunk text. The next attempt there uses them ([limits](deployment.md#openai-compatible-providers)). They reach the vector store only with the complete document.
- Permanent or exhausted failures remove partial vectors under the live lease before recording `failed` and `last_error`; jobs exhausted via expired leases fail during claiming while remaining vectors stay hidden by document status.
- Deletion cascades to the job, and completion requires a processing document with its current lease ([worker vector mutations](#worker-vector-mutations)).

### Documents That Wait for a Server

An attempt normally does not count toward `INGEST_MAX_ATTEMPTS` when it ended because the embedding server, the vector store, Textract or Tika was away. These errors mean that a server is away:

- a refused or lost connection, or a name that does not resolve
- no connection, or no answer, within the time limit of one request, such as `EMBED_TIMEOUT`
- the answers 502, 503 and 504, and `Unavailable` from Pinecone

Everything else counts: a refused input, a wrong key, missing AWS credentials, an unknown model, a rate limit (429), an untrusted certificate, the answer 500 and the end of `INGEST_JOB_TIMEOUT`. An attempt also counts when its process dies. Tika has [rules of its own](#scans-that-tika-cannot-read-now) for 429 and 503.

The document stays `processing` and holds no lease, so it blocks neither a freeze nor its deletion. It keeps its place in the queue, so [`WORKER_QUEUE_SIZE`](configuration.md#environment-variables) limits new uploads as usual.

**Pause.** In each replica, only the documents wait whose next step needs the server. While Textract or Tika is away, these are the ones that need text detection; the others continue. While the embedding server or the vector store is away, scans are still read, and all other documents wait.

- **Embedding server and Tika:** after such an attempt, the worker sends the server up to three short requests, for Tika `GET /version`. When two get an answer, nothing pauses. Otherwise the worker repeats this check after 5 seconds, then after twice the time, up to every minute. All documents continue when it succeeds.
- **Vector store and Textract:** the pause starts with the second such attempt in a row. After the same waits, each free worker tries one document. The first success ends the pause.
- A server can ask for a longer wait, up to 1 hour.

**Single documents.** A document that was tried waits 5 seconds itself, then at least twice as long each time, up to 5 minutes, also across restarts. Up to half of the wait comes on top, so that documents which failed together are not tried together again.

A document can also stop a server. Its attempts count only while the server answers the others reliably. Otherwise healthy documents would fail when a server refuses a part of the requests.

- **Embedding server and Tika:** an attempt counts when all three short requests after it get an answer. It also counts when all three did just before it and the server is away after it. An attempt that finished more chunks than each earlier one the worker knows of does not count. The next one sends the chunks last that this one left out in between, so a chunk that stops the server is soon the only one left.
- **Vector store and Textract:** an attempt counts from the second one on, when another document succeeded in between and the last three that succeeded needed one attempt each. After the first counted attempt, the last one is enough. Each replica looks only at the documents that it processed itself.

Such a document fails after `INGEST_MAX_ATTEMPTS`, mostly within an hour. It takes longer while few other documents arrive, and at the latest until the limit below when many documents stop the vector store by turns.

**Limit.** [`INGEST_OUTAGE_LIMIT`](configuration.md#environment-variables) after its acceptance, the attempts of a document count again, and it is tried without regard to the pause. It fails with the last error when `INGEST_MAX_ATTEMPTS` is reached. The limit also runs while the service is stopped.

An untagged document in Pinecone can still fail for good when a request was sent and its answer got lost; see [worker vector mutations](#worker-vector-mutations).

#### Scans That Tika Cannot Read Now

- **429**: Tika is busy. The attempt does not count until `INGEST_OUTAGE_LIMIT` is reached, and nothing pauses. The next one follows after `Retry-After`, but not before 5 seconds and at the latest after 5 minutes.
- **503 with a JSON body that has a `status`**: The file ended a process of Tika. The attempt counts, and the second one is the last.
- **No answer within `OCR_TIMEOUT`**: If Tika then answers `GET /version`, the attempt counts, and the second one is the last. Otherwise Tika is away.

### Graceful Shutdown Sequence

1. Capture `SIGINT` or `SIGTERM` and report readiness as draining while every listener keeps serving for [`SHUTDOWN_DRAIN_DELAY`](configuration.md#environment-variables) (a second signal skips the remaining delay).
2. Stop new connections on all listeners and wait up to 15 seconds for active requests.
3. Stop the hosted vector sweeper, if it runs, and wait up to 15 seconds for its pass; at the deadline, cancel it and release its lease under a detached 5-second context.
4. Stop new worker claims, end visibility waits so documents complete, and wait up to 15 seconds for current jobs; at the deadline, cancel processing and release each lease under a detached 5-second context without consuming an attempt, leaving pending jobs in PostgreSQL. A claim that is running at the deadline is not cut: it has the same 5 seconds, and a document that it returns is given back.
5. Close vector connections after workers stop.
6. Finish the audit records of refused requests that are still being stored, then close the PostgreSQL pool; another replica resumes pending work and expired leases recover work after abrupt process loss.
7. Flush pending trace spans last with a 5-second deadline.

### Extraction Boundaries

See [POST /ingest](api.md#post-ingest) for JSON and multipart body caps, upload queue status codes, and extraction HTTP error responses. A concurrency slot is held before reading multipart data until the upload handler returns.

#### Child process isolation

- By default, PDF, DOCX, DOC, PPTX, XLSX, ODT, ODS and EML extraction runs in a child process of the service binary receiving only the extraction flag, `GOMAXPROCS=1`, and a soft Go memory limit. `EXTRACT_ISOLATION=false` runs extraction in process without the process boundary.
- On Linux, the child caps its address space at startup size plus its memory limit and 128 MiB (covering the Go runtime's 64 MiB heap arenas and structures), or keeps a lower inherited limit, and attempts to set `oom_score_adj=1000` so that memory pressure ends the parser first. Non-Linux platforms and race-detector builds have no hard address-space limit.
- Each child enforces a 64 MiB max stack, [`EXTRACT_TIMEOUT`](configuration.md#environment-variables) wall-clock timeout, 100 MiB max source data, 8 MiB stdout cap, and 64 KiB stderr cap.
- A parser crash, the memory limit, or an exceeded output cap returns the code `unparseable`; a timeout returns `timeout` ([codes](api.md#post-ingest)).

#### Format limits

- **Text limit**: DOCX counts text, separators, list numbers, and story labels against the [decoded-text limit](api.md#post-ingest).
- **DOCX package**: The list of parts in the package is capped at 1 MiB, enough for about 14,000 parts; a file with a longer list returns 415 `unsupported_type`.
- **DOCX**: Expanded XML is capped at 16 MiB per story, style or numbering part, 1 MiB per relationship part, and 50 MiB across detection and extraction (counted before UTF-16 decoding; a second reading without list numbers, when they make the text too long, counts anew), with physical XML nesting capped at 256 elements; story selection and detection XML work travel in the child request header.
- **PPTX**: The XML limits of DOCX hold for the presentation, each slide, notes page, chart and diagram, with one nesting level less. A presentation has at most 1,000 slides. A slide that is listed twice is refused, and notes, charts and diagrams that several slides share are read once.
- **Slide borders**: In the stored text of a presentation, a blank line and a form feed separate two slides, so the number of form feeds before a text gives its slide. XML 1.0 does not allow that character, so a slide cannot contain it.
- **XLSX**: The XML limits of DOCX hold for the workbook, its styles, its texts and each sheet. A workbook has at most 5,000 tables on 1,000 sheets with the rows and columns that Excel allows. Values that merged cells repeat count against the text limit. The stored text holds the tables one below the other in the form of CSV, each behind a line with a form feed, the name of the sheet and its titles.
- **ODT and ODS**: The package, the size of its parts, the depth of the XML and the text limit are those of DOCX and XLSX. All sheets of a workbook stand in one part of at most 48 MiB, and a text part has at most 16 MiB. A directive in the content or styles is refused, and no link is opened. The stored form is that of DOCX for a text and of XLSX for a workbook.
- **Repetitions in ODS**: A cell, a row or a space that a workbook repeats counts with every repetition toward the text limit before it is written, and an empty repetition costs nothing. All spaces that a file asks for count together. A file has at most 131,072 styles.
- **CSV**: Tables are read in process, like plain text. The stored text has a tab between two cells and a line feed between two rows, with quotes where a cell needs them. The names of the columns come first, so a new cut needs nothing else.
- **EML**: A message has at most 1,000 parts in 10 levels. A header has at most 1 MiB, all together 4 MiB, and the mark between two parts 1,000 bytes. The source of the text that is read has at most 4,000,000 bytes. The chunks are cut without removing markup, because the page of a message is already a text.
- **DOC**: Legacy DOC streams must declare a positive size no larger than the source file; reads respect cancellation and stop at the declared size.
- **PDF stream budgets**: Checks relevant decoded streams against a cumulative 8 MiB budget before text parsing (JPEG images validate without decoding and skip that budget), caps source reads at 64 MiB per document (including JPEG image data cached per stream offset), and bounds page count, font count, Unicode font-map size and declarations, and stream nesting.
- **PDF map and filter limits**: Unicode maps allow at most 8 bytes of UTF-16 per character code (hexadecimal or literal) and at most 16 resources; content streams and Unicode maps allow at most 8 filters. Exceeding these or the stream budgets fails with HTTP 422 `unparseable`.
- **PDF interpretation and page limits**: Default text and page-aware modes share one interpreter and budgets; default mode reads text only, skipping annotations and continuing past graphics state nesting deeper than 64 levels. Both place word and line breaks from text positions against font space width, reading each font's widths once per document up to 65,536 composite font width numbers total.
- **PDF page ceiling and deadline**: Each page allows at most 8 MiB above the text limit (for removed controls and blank lines), failing with HTTP 422 `too_large` if exceeded, checked in pieces of about 64 bytes alongside the deadline when one character code maps to multiple characters. PDF extraction honors the caller's deadline or applies a 30-second default.

### Deletion coordination

See [checkpointed deletion](api.md#checkpointed-deletion) and [legacy deletion reservations](deployment.md#legacy-deletion-reservations) for the full deletion lifecycles. Workers and readers compare the stored incarnation, so a replacement under the same UUID keeps its own source and vectors.

- Failure-status updates use a separate 5-second context after task cancellation, and deletion treats missing vector namespaces as completed operations so partial deletions can retry before metadata removal.
- Service-mode download signing holds a transaction-level shared PostgreSQL advisory lock on the document UUID inside a read-only transaction. Every deletion intent (scoped or not) takes that lock exclusively before locking the row, so no address is signed after intent commit and service-mode signing writes nothing.
- A staging write of `make reindex` into pgvector holds a second shared advisory lock on the document UUID until it commits, and refuses vectors whose document is gone or was replaced under the same UUID. Completions and new cuts hold the document row instead. Every removal takes this lock exclusively before the row, so its cascade finds all vectors. The foreign key check alone is not enough: PostgreSQL can lose its row lock during a concurrent update.
- The `document_deletions` receipt of a checkpointed deletion holds incarnation, source key, vector target, and last acknowledged step. Its claim expires by the database clock, and its commit drops the document's fingerprints. ID-only cleanup holds a shared PostgreSQL advisory lock ordered against [activation](deployment.md#activate-checkpointed-deletion) and commits a `legacy_reservation` receipt before external mutations so the UUID stays protected after session loss until the final external call returns.

### Metrics Collection

The middleware order is `ResponseDeadline(RequestID(Metrics(Tracing(Logging(Recovery(mux))))))`, so each request span covers logging and panic recovery. Metrics use the matched route pattern after dispatch (never document IDs or unmatched raw paths), preserve the final HTTP status on recovered panics, and serve Prometheus text on the separate metrics listener without an extra module; see [Metrics](configuration.md#metrics).
