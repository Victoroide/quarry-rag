# Configuration

Configuration parameters are loaded exclusively from environment variables at startup via `internal/config/config.go`. A setting that is in use and is missing, empty after trimming, malformed or outside its limits stops the start before the first database connection; see [Start Checks](#start-checks).

## Environment Variables

Boolean settings in this table and under [Tracing](#tracing) accept `1`, `true`, `yes`, `y`, `on` and `0`, `false`, `no`, `n`, `off` in any letter case after trimming surrounding whitespace; empty uses the default. `QUARRY_MCP_READ_ONLY` is the exception; see [MCP Server Environment](#mcp-server-environment).

| Variable | Default | Meaning and bounds |
|---|---|---|
| `AUTHZ_AUDIENCE` | `""` | Quarry-specific [subject authority](grant-catalog.md#subject-identity) audience reserved at the issuer; required when `AUTHZ_MODE=grants`. |
| `AUTHZ_ISSUER` | `""` | Exact HTTPS subject authority issuer without credentials, query or fragment; required when `AUTHZ_MODE=grants`. |
| `AUTHZ_JWKS_FILE` | `""` | Local JWKS public key set path; required and validated at startup when `AUTHZ_MODE=grants`. |
| `AUTHZ_MODE` | `service` | Authorization mode: `service` or `grants`. See [Authorization and Tokens](#authorization-and-tokens). |
| `AWS_ACCESS_KEY_ID` | `""` | Optional static AWS access key ID; set with `AWS_SECRET_ACCESS_KEY` or leave both empty to use the default credential chain. |
| `AWS_MAX_ATTEMPTS` | `4` | Integer, 1 to 10. Maximum AWS request attempts, including the first; see [AWS retries](deployment.md#aws-retries-and-deadlines). |
| `AWS_REGION` | `""` | Valid AWS region for Bedrock, Bedrock reranking and S3. Required outside offline mode when Bedrock, Bedrock reranking or S3 is used. |
| `AWS_SECRET_ACCESS_KEY` | `""` | Optional static AWS secret access key; set together with `AWS_ACCESS_KEY_ID`, or leave both empty. |
| `AWS_SESSION_TOKEN` | `""` | Session token for temporary static AWS credentials. |
| `BEDROCK_EMBED_MODEL` | `"amazon.titan-embed-text-v2:0"` | Bedrock model identifier used for generating text embeddings; no whitespace or control characters. |
| `BEDROCK_FALLBACK_MODEL` | `"us.meta.llama4-maverick-17b-instruct-v1:0"` | Bedrock model identifier for answer synthesis and fallback routing; no whitespace or control characters. |
| `BEDROCK_FALLBACK_SAMPLING` | `auto` | Sampling for `BEDROCK_FALLBACK_MODEL`: `auto`, `temperature_top_p`, `temperature` or `none`. See [Providers](#providers-embeddings-and-synthesis). |
| `BEDROCK_GUARDRAIL_ID` | `""` (disabled) | Optional Bedrock guardrail ID for Converse and ConverseStream; no whitespace or control characters. See [Providers](#providers-embeddings-and-synthesis). |
| `BEDROCK_GUARDRAIL_VERSION` | `""` (disabled) | Guardrail version: `DRAFT` or positive decimal integer without leading zeros. Set with `BEDROCK_GUARDRAIL_ID`. |
| `BEDROCK_PRIMARY_MODEL` | `"amazon.nova-micro-v1:0"` | Bedrock model identifier for low-latency reasoning and fast answer synthesis; no whitespace or control characters. |
| `BEDROCK_PRIMARY_SAMPLING` | `auto` | Sampling for `BEDROCK_PRIMARY_MODEL`; same values and rules as `BEDROCK_FALLBACK_SAMPLING`. See [Providers](#providers-embeddings-and-synthesis). |
| `CHUNK_OVERLAP` | `64` | Integer, 0 to `CHUNK_TOKEN_SIZE/2` (integer division). Max estimated tokens kept from previous chunk. See [Extraction](#extraction-ocr-and-chunking). |
| `CHUNK_TOKEN_SIZE` | `512` | Integer, 2 to 8192. Max estimated tokens per chunk; dense scripts count one token per character and chunks never exceed 30,000 bytes. |
| `CITATION_SUPPORT_CALIBRATION_FILE` | `""` | Path to local JSON file up to 8 MiB loading the [held-out evaluation](development.md#citation-verifier-calibration) at startup. |
| `CITATION_SUPPORT_ENDPOINT` | `""` | Absolute verifier address; empty uses HTTP `127.0.0.1:8091` at `/citation-support/v1`. See [Citation Verifier](#citation-verifier). |
| `CITATION_SUPPORT_MAX_PAIRS` | `8` | Integer, 1 to 32. Distinct claim and excerpt-body pairs per answer. |
| `CITATION_SUPPORT_MODEL` | `""` | Immutable `name@sha256:<digest>` enabling [semantic citation assessment](#citation-verifier) when citations are requested. |
| `CITATION_SUPPORT_TIMEOUT` | `2s` | Duration, positive and below `QUERY_TIMEOUT`. Optional assessment budget within the query deadline. |
| `CITATION_SUPPORT_TOKEN` | `""` | Secret bearer token authenticating verifier requests; optional for literal loopback. See [Citation Verifier](#citation-verifier). |
| `DATABASE_SCHEMA` | `""` (search path) | Verbatim PostgreSQL schema name (at most 63 bytes). See [Storage](#storage-vectors-and-visibility). |
| `DATABASE_URL` | `""` | Valid PostgreSQL connection string for metadata and chunks; always required. See [PostgreSQL Connection Settings](#postgresql-connection-settings). |
| `DOC_STORIES` | `body` | Comma-separated [Word binary stories](api.md#word-binary-extraction) for new uploads; body always included. See [Extraction](#extraction-ocr-and-chunking). |
| `DOCUMENT_SET_MAX_BATCHES` | `10` | Integer, 1 to 10. Total hosted search attempts per [document set](api.md#document-sets) query. See [Query and Routing](#query-document-sets-and-routing). |
| `DOCUMENT_SET_MAX_MEMBERS` | `100000` | Integer, 1 to 100000. Max members per [document set](grant-catalog.md#document-sets) and authorized docs per set query. See [Query](#query-document-sets-and-routing). |
| `DOCUMENT_SETS_ENABLED` | `false` | Boolean; `true` requires `AUTHZ_MODE=grants`. Enables `document_set_id` queries. See [Query and Routing](#query-document-sets-and-routing). |
| `DOCUMENT_TEXT_DOWNLOAD` | `false` | Boolean. `true` serves the whole text of stored documents. See [Authorization and Tokens](#authorization-and-tokens). |
| `DOCX_STORIES` | `body,footnotes,endnotes` | Comma-separated [DOCX story selection](api.md#docx-story-selection) for uploads. See [Extraction](#extraction-ocr-and-chunking). |
| `EMBED_CONCURRENCY` | `10` | Integer, 1 to 50. Maximum number of concurrent embedding requests dispatched to the selected provider. |
| `EMBED_TIMEOUT` | `15s` | Duration, 1s to 2m. Deadline per embedding call after acquiring a slot, including AWS SDK retries. See [Providers](#providers-embeddings-and-synthesis). |
| `EMBEDDING_CONTEXT` | `none` | `none` or `name`. `name` puts the [name of the document](#names-in-vectors) into each vector. It needs `KEYWORD_SEARCH=on`. |
| `EMBEDDING_DIMENSIONS` | `1024` | Integer: Bedrock 256, 512 or 1024; OpenAI 1 to 4096; PostgreSQL at most 2000. See [Providers](#providers-embeddings-and-synthesis). |
| `EMBEDDING_INPUT_PROFILE` | `""` (disabled) | File path to a local JSON profile for the configured embedding provider and model. See [Embedding input profiles](#embedding-input-profiles). |
| `EMBEDDING_MODEL_CHECK` | `true` | Boolean. Refuse the start when another model wrote the stored vectors. `false` can mix vectors of two models: [Check at the start](deployment.md#check-at-the-start). |
| `EMBEDDING_MODEL_REVISION` | `""` | Immutable model or deployment identity for recorded profiles. See [Providers](#providers-embeddings-and-synthesis). |
| `EMBEDDING_PROVIDER` | `bedrock` | Embedding backend: `bedrock` or `openai`; selected independently of the synthesis provider. |
| `EVALUATION_COLLECTION_PREFIX` | `""` | 1–40 lowercase ASCII letters, digits or hyphens starting with letter or digit; enables [staging fixture routes and query diagnostic](development.md#evidence-evaluation) for that prefix. |
| `EXTRACT_CONCURRENCY` | `2` | Integer, 1 to 64. Upload slots of one replica. See [Concurrency Limits](deployment.md#concurrency-limits). |
| `EXTRACT_ISOLATION` | `true` | Boolean. Extract PDF, DOCX, DOC, PPTX, XLSX, EML, ODT and ODS text in a separate process. See [Extraction](#extraction-ocr-and-chunking). |
| `EXTRACT_MEMORY_LIMIT_MB` | `512` | Integer, 64 to 8192. Go memory limit per extraction child in MiB. See [Extraction](#extraction-ocr-and-chunking). |
| `EXTRACT_QUEUE_TIMEOUT` | `5s` | Duration, 0s to 60s. Maximum wait for an upload slot; zero rejects immediately when full. |
| `EXTRACT_TIMEOUT` | `30s` | Duration, 1s to 10m. Maximum wall-clock time for each isolated extraction. |
| `EXTRACTION_CHUNK_VERSION` | `""` | Extraction and chunking release identifier, required for a reindex or an attestation. See [Providers](#providers-embeddings-and-synthesis). |
| `GO_RAG_FAKE_MODE` | `false` | Boolean. [Offline mode](#storage-vectors-and-visibility) with mock models and vectors in memory. Never enable it on a database with documents that you need. |
| `HEALTH_CACHE_TTL` | `10s` | Duration, 1s to 5m. Lifetime of the dependency checks behind [`GET /health` and `GET /readyz`](api.md#get-readyz), failures included; readiness keeps a failure for at most 1s. |
| `HOSTED_VECTOR_CONVERGENCE_DELAY` | `5s` | Duration, `0s` to `1h`. Post-delete wait before checking residue on a retired revision. |
| `HOSTED_VECTOR_DRAIN_DELAY` | `30s` | Duration, `0s` to `1h`. Minimum wait between retiring a revision and first sweeper claim. See [Storage](#storage-vectors-and-visibility). |
| `HOSTED_VECTOR_MANIFEST` | `false` | Boolean. Enables revision-fenced hosted vector manifests. See [Storage](#storage-vectors-and-visibility). |
| `HOSTED_VECTOR_SWEEP_BUDGET` | `1000` | Integer, 1 to 100000. Maximum external vector deletions attempted per background sweep tick. |
| `HOSTED_VECTOR_SWEEP_INTERVAL` | `10s` | Duration, `0s` or `100ms` to `1h`. Background poll interval for retired hosted vector sweeper when `HOSTED_VECTOR_MANIFEST=true`; zero disables. |
| `HOSTED_VECTOR_SWEEP_PAGE_SIZE` | `100` | Integer, 1 to 1000. External vector IDs deleted or checked per sweeper page. |
| `HOSTED_VISIBILITY_EXTRA_REQUESTS` | `1` | Integer, non-negative. Max extra Pinecone requests per enabled query; zero keeps current-chunk checks and allows no extra requests. |
| `HOSTED_VISIBILITY_REFILL` | `false` | Boolean. Enable [visibility refill](architecture.md#hosted-visibility-refill) for Pinecone queries; independent of `INDEX_VISIBILITY_MODE`. |
| `HTTP_IDLE_TIMEOUT` | `60s` | Duration, positive. Idle keep-alive connection timeout. |
| `HTTP_READ_TIMEOUT` | `60s` | Duration, 5s to 30m. Maximum time to read a complete HTTP request, including the body and the wait for an upload slot; a later body gets `408 timeout`. |
| `HTTP_WRITE_TIMEOUT` | `QUERY_TIMEOUT + 15s` | Duration, greater than `QUERY_TIMEOUT` (75s with default query budget). Time to write a response from first byte. See [Query](#query-document-sets-and-routing). |
| `INDEX_VISIBILITY_MODE` | `sample` | `sample` or `lsn` Pinecone visibility check mode. See [Storage](#storage-vectors-and-visibility). |
| `INDEX_VISIBILITY_TIMEOUT` | `30s` | Duration, 0s to 5m and less than `INGEST_JOB_TIMEOUT`. Max Pinecone visibility wait; zero disables waiting; timeout warns and completes. |
| `INGEST_CONTENT_DEDUP` | `collection` | `collection` or `off`. Selects [document identity policy](api.md#document-identity) for new uploads; see [rollout and rollback](deployment.md#content-deduplication-rollout). |
| `INGEST_JOB_TIMEOUT` | `15m` | Duration, 1m to 2h and greater than `INGEST_LEASE`. Max processing time per attempt, including embedding rate-limit waits. |
| `INGEST_LEASE` | `2m` | Duration, 30s to 30m. Renewed every third of it. A failed renewal is repeated every twelfth; work stops shortly before the lease ends. |
| `INGEST_MAX_ATTEMPTS` | `5` | Integer, 1 to 20. Maximum processing attempts before recording terminal failure. Attempts that found a server away [normally do not count](architecture.md#documents-that-wait-for-a-server). |
| `INGEST_OUTAGE_LIMIT` | `24h` | Duration, 0s to 168h. Time from acceptance in which attempts that found a server away normally do not count; `0` counts every attempt. |
| `INGEST_POLL_INTERVAL` | `1s` | Duration, 100ms to 1m. Polling interval for ready jobs across replicas. |
| `INGEST_WORKERS` | `2` | Integer, 1 to 32. Parallel document claim loops per replica. |
| `KEYWORD_SEARCH` | `off` | `on` or `off`. PostgreSQL vectors only, not with grants. Also searches for the words of a question. See [Word search](#word-search). |
| `LEGACY_DELETION_CONCURRENCY` | `0` (derived) | Integer, 0 to 64. Concurrent guarded ID-only deletions per process outside the pool. See [Storage](#storage-vectors-and-visibility). |
| `LLM_PROVIDER` | `bedrock` | Answer synthesis backend: `bedrock` or `openai`. Bedrock guardrails with `openai` fail startup validation. |
| `LOCAL_RETRIEVAL_THRESHOLD` | `0.70` | Float64, 0.0 to 1.0. Cosine similarity threshold for routing single-need queries to LOCAL retrieval mode. |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error` (case-insensitive, trimmed). Minimum JSON severity on stderr; access logs use info, panics use error. |
| `MAX_ALLOWED_DOCUMENT_IDS` | `25000` | Integer, 1 to 100000. Max allowlist entries per query before deduplication; also limits metadata filters. See [Query and Routing](#query-document-sets-and-routing). |
| `MAX_CHUNKS_PER_QUERY` | `10` | Integer, 1 to 100. Max chunks per query; omitted or zero `max_chunks` uses this value, larger requests cap here. |
| `MAX_UPLOAD_BYTES` | `20971520` (20 MiB) | Int64, 1 to 104857600 (100 MiB). Maximum accepted request payload size for multipart file uploads in bytes. |
| `MCP_HTTP_ADDR` | `127.0.0.1:8082` | Listen address `host:port` of the [MCP endpoint](mcp.md#http-endpoint). The host is required; `0.0.0.0` means every interface. |
| `MCP_HTTP_ALLOWED_ORIGINS` | `""` | Comma-separated origins that requests with an `Origin` header may name, at most 32. Empty refuses all of them. See [Start Checks](#start-checks). |
| `MCP_HTTP_CONCURRENCY` | `8` | Integer, 1 to 1024. MCP requests that one replica answers at the same time; a further one gets `503`. Keep it below `pool_max_conns`. |
| `MCP_HTTP_ENABLED` | `false` | Boolean. Serves the [MCP tools over HTTP](mcp.md#http-endpoint) on a separate listener; `true` requires a service token. |
| `MCP_HTTP_OAUTH_DISCOVERY` | `false` | Boolean. Tells MCP clients [where to get a subject token](mcp.md#authorization-discovery); `true` requires grants mode. |
| `MCP_HTTP_READ_ONLY` | `false` | Boolean. Leaves out the MCP tools over HTTP that ingest, delete or change documents. |
| `METRICS_ADDR` | `""` (disabled) | Optional listen address `host:port` or `:port` for the separate metrics listener; not the host and port of the API. See [Metrics](deployment.md#metrics). |
| `MIN_RELEVANCE_SCORE` | `0` | Float64, 0 to 1, finite. Absolute relevance floor before adaptive context selection; zero disables this floor. |
| `NO_EVIDENCE_CATALOG_FILE` | `""` | Empty or readable local file path for the optional [no-evidence translation catalog](#no-evidence-translation-catalog). |
| `OCR_BASE_URL` | `""` | Absolute HTTP/HTTPS address of an Apache Tika 4 server; only with `OCR_PROVIDER=tika`, which requires it. See [Extraction](#extraction-ocr-and-chunking). |
| `OCR_CONCURRENCY` | `1` | Integer, at least 1 and below `INGEST_WORKERS`; 1 with one worker. Scans that a replica reads with Tika at the same time. |
| `OCR_MAX_PAGES` | `100` | Integer, 1 to 1000. Most pages of a scan for Tika; one with more pages returns 422 `ocr_page_limit`. |
| `OCR_PDF_MODE` | `image_only` | `image_only` or `mixed`; selects whole-document or page-aware PDF detection. See [Extraction](#extraction-ocr-and-chunking). |
| `OCR_PROVIDER` | `none` | `none`, `textract` (requires `S3_BUCKET`) or `tika` (requires `OCR_BASE_URL`). Reads scanned PDFs and [pictures of pages](api.md#pictures-of-pages); offline fake mode keeps parser-only ingestion. |
| `OCR_QUEUE_MAX_BYTES` | `1073741824` | Integer, at least `MAX_UPLOAD_BYTES`, in grants mode twice that. Limits the [files of scans for Tika](#extraction-ocr-and-chunking). |
| `OCR_TIMEOUT` | `10m` | Duration, positive; below `INGEST_JOB_TIMEOUT` with OCR enabled. Time per attempt for Tika, or Textract start, polling and paging; earlier job cancellation wins. |
| `OPENAI_API_KEY` | `""` | Optional secret bearer credential; no whitespace or control characters. See [Providers](#providers-embeddings-and-synthesis). |
| `OPENAI_BASE_URL` | `""` | Absolute HTTP/HTTPS API base address; required when `openai` serves chat, or embeddings without their own address. See [Providers](#providers-embeddings-and-synthesis). |
| `OPENAI_CHAT_MODEL` | `""` | Chat completion model name without control characters; required when `LLM_PROVIDER=openai`. Replaces Bedrock synthesis routing for this provider. |
| `OPENAI_CHAT_SAMPLING` | `temperature` | `temperature` or `none` (`none` requires `LLM_PROVIDER=openai`). Controls `temperature` in [OpenAI chat requests](deployment.md#openai-chat-request-parameters). |
| `OPENAI_CHAT_TOKEN_LIMIT_FIELD` | `max_tokens` | `max_tokens` or `max_completion_tokens` (`max_completion_tokens` requires `LLM_PROVIDER=openai`). Token limit field in [OpenAI chat requests](deployment.md#openai-chat-request-parameters). |
| `OPENAI_EMBEDDING_API_KEY` | `""` | Optional secret bearer credential for `OPENAI_EMBEDDING_BASE_URL`; no whitespace or control characters; requires `OPENAI_EMBEDDING_BASE_URL`. See [Providers](#providers-embeddings-and-synthesis). |
| `OPENAI_EMBEDDING_BASE_URL` | `""` | API base address for embeddings only; requires `EMBEDDING_PROVIDER=openai`. Empty uses `OPENAI_BASE_URL`. See [Providers](#providers-embeddings-and-synthesis). |
| `OPENAI_EMBEDDING_MODEL` | `""` | Embedding model name without control characters; required when `EMBEDDING_PROVIDER=openai`. The endpoint and the vector index must support it. |
| `PDF_LAYOUT_MODE` | `plain` | `plain` or `textract`; controls new PDF upload admissions only. See [Extraction](#extraction-ocr-and-chunking). |
| `PGVECTOR_EXACT_SCOPE_MAX` | `0` (disabled) | Integer, `0` to `100000`. PostgreSQL vectors only; matching completed chunk limit for exact cosine search with grants. See [Storage](#storage-vectors-and-visibility). |
| `PINECONE_API_KEY` | `""` | Non-empty API key for Pinecone vector indices; required when `GO_RAG_FAKE_MODE=false` and `VECTOR_STORE=pinecone`. |
| `PINECONE_INDEX_NAME` | `""` | Target Pinecone index (e.g. `quarry-rag`, no default); required if `GO_RAG_FAKE_MODE=false` and `VECTOR_STORE=pinecone`, optional with PostgreSQL or fake mode. |
| `PINECONE_MAX_ATTEMPTS` | `5` | Integer, 1 to 10. See [Pinecone request limits and retries](deployment.md#pinecone-vector-index). |
| `PINECONE_TIMEOUT` | `10s` | Duration, 1s to 2m. Timeout for each vector index request attempt, and for a whole vector cleanup by query. |
| `PINECONE_UPSERT_BATCH_SIZE` | `100` | Integer, 1 to 1000. Maximum records per vector upsert; each batch also has a 1.5 MiB estimated size limit. |
| `QUERY_ANSWER_POLICY` | `both` | `both` or `evidence_only`. Deployment policy for [query answer modes](api.md#evidence-only-queries). |
| `QUERY_CONCURRENCY` | `32` | Integer, 1 to 1024. Maximum concurrent queries per handler instance. |
| `QUERY_QUEUE_TIMEOUT` | `2s` | Duration, 0s to 60s. Maximum wait for query admission; zero rejects immediately when all slots are occupied. |
| `QUERY_TIMEOUT` | `60s` | Duration, 5s to 10m. Total query budget after admission; earlier caller deadlines take precedence. |
| `REQUIRE_DOCUMENT_ALLOWLIST` | `false` | Boolean. Require non-null `allowed_document_ids` on every query; an empty list is accepted and skips embedding and search. |
| `RERANK_API_KEY` | `""` | Optional secret bearer credential for `RERANK_BASE_URL`; no whitespace or control characters. |
| `RERANK_BASE_URL` | `""` | Absolute HTTP/HTTPS base address of a rerank server, with the same rules as `OPENAI_BASE_URL`; enables [HTTP reranking](#http-reranking), ignored in fake mode. |
| `RERANK_MODEL` | `""` | Reranking model name; required with `RERANK_BASE_URL`; no whitespace or control characters. |
| `RERANK_MODEL_ARN` | `""` | Empty or `arn:` value, no whitespace or control characters; enables Bedrock [reranking](api.md#post-query), ignored in fake mode; excludes `RERANK_BASE_URL`. See [Bedrock permissions](deployment.md#bedrock-reranking). |
| `RERANK_TIMEOUT` | `5s` | Duration, 1s to 60s. Reranking call budget, including SDK retries and paginated results; earlier query or caller deadlines win. |
| `ROUTING_EMBEDDING_REVISION` | `""` | Immutable revision label up to 256 bytes without spaces or control characters, for OpenAI-compatible [profile matching](routing-calibration.md). |
| `ROUTING_MARGIN` | calibrated profile margin | Float64, 0 to 1, finite. Minimum score lead for `evidence` routing; overrides matching profile when set; ignored under `legacy`. |
| `ROUTING_POLICY` | `"legacy"` | `legacy` or `evidence`. Automatic query routing policy; see [RoutingStage](architecture.md#query-stages) and [Query and Routing](#query-document-sets-and-routing). |
| `ROUTING_PROFILE_FILE` | `""` | Existing regular JSON file up to 1 MiB for [calibration profile set](routing-calibration.md) under `ROUTING_POLICY=evidence`; ignored under `legacy`. |
| `S3_BUCKET` | `""` | Explicit S3 bucket name for original uploads; empty disables source storage with a startup warning. See [Storage](#storage-vectors-and-visibility). |
| `S3_EXPECTED_BUCKET_OWNER` | `""` | Empty or exactly 12 ASCII digits. Optional AWS account ID expected to own the bucket; sent on upload, delete and check, omitted from presigned downloads. |
| `SERVER_HOST` | `""` (all interfaces) | IPv4 or IPv6 address without brackets or zone, or ASCII host name. Refused: spaces, ports, schemes, paths, underscores, trailing dot, numeric last label. |
| `SERVER_PORT` | `"8081"` | Integer string, 1 to 65535. TCP port on which the HTTP server listens. |
| `SERVICE_TOKEN` | `""` | Shared secret merged with `SERVICE_TOKENS`. See [Authorization and Tokens](#authorization-and-tokens). |
| `SERVICE_TOKENS` | `""` | Comma-separated secrets accepted in `X-Service-Token` for rotation. See [Authorization and Tokens](#authorization-and-tokens). |
| `SHUTDOWN_DRAIN_DELAY` | `5s` | Duration, 0s to 60s. Delay after readiness starts returning draining, before HTTP shutdown; a second termination signal skips the rest. |
| `SOURCE_UPLOAD_JOURNAL` | `false` | Boolean; `true` requires `S3_BUCKET`. Records original-file ownership in PostgreSQL before S3 write. See [Storage](#storage-vectors-and-visibility). |
| `SYNTHESIS_CONTEXT_TOKENS` | `4000` | Integer, 256 to 100000. Estimated tokens of all excerpts in a prompt, without instructions, question and markers. See [Excerpt Tokens](#excerpt-tokens). |
| `SYNTHESIS_INPUT_PROFILE` | `""` | `""` or `"strict"`. Enables [strict synthesis budgets](#strict-synthesis-budgets); incompatible with `GO_RAG_FAKE_MODE=true`. |
| `SYNTHESIS_MAX_OUTPUT_TOKENS` | `1024` | Integer, 1024 to 128000. Output token limit per answer, including reasoning tokens; see [synthesis output limit](deployment.md#synthesis-output-limit). |
| `SYNTHESIS_MODEL` | `"fallback"` | `"primary"`, `"fallback"` or `"hybrid"`. Bedrock synthesis routing policy; not used with `LLM_PROVIDER=openai` outside offline mode. See [Providers](#providers-embeddings-and-synthesis). |
| `SYNTHESIS_OPENAI_DEPLOYMENT` | `""` | `chatml-v1\|<model-revision>\|<base-address>`. Explicit deployment match for strict OpenAI-compatible synthesis. |
| `SYNTHESIS_RELATIVE_SCORE_FLOOR` | `0.55` | Float64, 0 to 1, finite. Minimum candidate score relative to the best retrieved score. |
| `SYNTHESIS_TIMEOUT` | `45s` | Duration, positive and below `QUERY_TIMEOUT`. Synthesis call budget, including SDK retries with Bedrock. |
| `VECTOR_GENERATION` | `""` | Empty, or 1 to 24 lowercase letters, digits or underscores starting with a letter; unavailable in fake mode. See [Storage](#storage-vectors-and-visibility). |
| `VECTOR_STORE` | `"pinecone"` | `pinecone` or `postgres` (offline fake mode uses memory). PostgreSQL requires [deployment prerequisites](deployment.md#postgresql-vectors). |
| `WORKER_QUEUE_SIZE` | `1000` | Integer, 1 to 100000. Maximum outstanding persisted ingestion jobs across replicas, including pending, delayed and running jobs. |

`SERVER_HOST` configures only the API listener, not `METRICS_ADDR` or `MCP_HTTP_ADDR`, and an address the machine does not have stops the startup. A host name binds one address, the first IPv4 address when it has one, so `localhost` does not accept connections on `::1`. Use an IP address to choose. `0.0.0.0` and `::` listen on every interface, like the empty value.

### Start Checks

Every setting that is in use is checked before the first database connection and the first migration. A value that is missing, empty after trimming, malformed or outside its limits stops the start. The message names the setting and what it accepts, such as `true or false`, `a duration such as 30s` or a range, but never the value, because a value can be a secret. Only the path of a file that cannot be read is shown, except in grants mode.

A `DATABASE_URL` of only whitespace counts as empty, unless `PGHOST`, `PGHOSTADDR` or `PGSERVICE` names the server: the driver then completes the connection from the PostgreSQL environment.

`METRICS_ADDR` is checked for its form and for a clash with `SERVER_HOST` and `SERVER_PORT`. A port that another program holds stops the start at the listener, with a message that names `METRICS_ADDR`.

With `MCP_HTTP_ENABLED=true`, these rules apply as well:

- `MCP_HTTP_ADDR` follows the rules of `SERVER_HOST` for its host, which must not be empty. Its port must differ from `SERVER_PORT` and the port of `METRICS_ADDR`, unless the listeners use different interfaces. A port that another program holds stops the start at the listener.
- `MCP_HTTP_ALLOWED_ORIGINS` lists each origin exactly as a browser sends it: `scheme://host` or `scheme://host:port` in lower case, without a path or the default port. `*` and `null` are refused.
- `MCP_HTTP_OAUTH_DISCOVERY=true` needs `AUTHZ_MODE=grants`, and in `AUTHZ_AUDIENCE` the public address of the MCP endpoint: `https`, a host in lower case, a port only if it is not 443, and the path, without a user, query or fragment.

The MCP library reads the variable `MCPGODEBUG` at every start, also while the endpoint is off, and a malformed value ends the server with a panic. Leave it unset.

These settings do not stop the start while nothing uses them, so that an upgrade does not break a running installation. The start logs one warning that names the setting and the reason:

- The names of the Bedrock and OpenAI models, when the name is malformed and offline mode is on or the provider is not selected. A name for an OpenAI-compatible endpoint may contain spaces, so only a blank one is malformed; it stops the start when its provider is selected, also in offline mode.
- `BEDROCK_PRIMARY_MODEL` and `BEDROCK_FALLBACK_MODEL`, when the name is malformed and `QUERY_ANSWER_POLICY=evidence_only`. The same holds for the primary model with `SYNTHESIS_MODEL=fallback`, and for the fallback model with `SYNTHESIS_MODEL=primary`, where only a very long context calls it.
- `SYNTHESIS_MODEL` other than `fallback`, when `LLM_PROVIDER=openai` outside offline mode: this provider has one chat model and no routing.
- `CITATION_SUPPORT_ENDPOINT`, `CITATION_SUPPORT_TOKEN`, `CITATION_SUPPORT_CALIBRATION_FILE`, `CITATION_SUPPORT_TIMEOUT` and `CITATION_SUPPORT_MAX_PAIRS`, when `CITATION_SUPPORT_MODEL` is empty or offline mode is on, and the model itself in offline mode. A timeout or number of pairs equal to its default gives no warning.
- `MCP_HTTP_ADDR`, `MCP_HTTP_ALLOWED_ORIGINS`, `MCP_HTTP_CONCURRENCY`, `MCP_HTTP_OAUTH_DISCOVERY` and `MCP_HTTP_READ_ONLY`, when `MCP_HTTP_ENABLED` is off. A value equal to its default gives no warning.
- `EMBEDDING_DIMENSIONS` above 2000 with `VECTOR_STORE=postgres`, when offline mode keeps the vectors in memory.
- `SYNTHESIS_CONTEXT_POLICY` and `PRESERVE_SOURCE_LINE_BOUNDARIES`, which no longer have an effect: excerpts always follow their rank, and no line boundaries are stored. Any value that earlier releases accepted gives the warning, and the line can go; a value that they refused still stops the start. `PINECONE_ENVIRONMENT` is ignored in the same way when it is not empty.

Every other setting is checked whether or not its feature is on.

### Authorization and Tokens

- `AUTHZ_MODE=grants` enables per-subject tenant and grant checks on all routes. It requires `GO_RAG_FAKE_MODE=false`, at least one `SERVICE_TOKEN` or `SERVICE_TOKENS` entry, valid `AUTHZ_ISSUER`, `AUTHZ_AUDIENCE` and `AUTHZ_JWKS_FILE`, `INGEST_CONTENT_DEDUP=off`, `VECTOR_STORE` in `{postgres,pinecone}`, `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT=false` and empty `EVALUATION_COLLECTION_PREFIX`. See [corpus cutover](grant-catalog.md#corpus-cutover-and-security-audit).
- `DOCUMENT_TEXT_DOWNLOAD=true` lets every service token read the [whole text](api.md#get-documentsdoc_idtext) of every completed document, also where no original file is kept. Without it, a token reads original files and the excerpts of answers, so a lost token gives away less. Turn it on for as long as you need it, for example for an export. In grants mode the route refuses every request, whatever the setting.
- `SERVICE_TOKEN` and `SERVICE_TOKENS` are trimmed, empty entries are dropped, and duplicates are removed across both variables. Tokens must contain no whitespace or control characters after trimming. At least one token is required when `GO_RAG_FAKE_MODE=false`; an empty combined list leaves routes open only in offline mode. Startup warns with only the count of tokens shorter than 32 bytes; use secrets of at least 32 bytes. See [Service Token Rotation](deployment.md#service-token-rotation).

### Extraction, OCR and Chunking

- `CHUNK_OVERLAP` ensures each chunk starts at least halfway through the previous one, in estimated tokens and bytes, so total chunk text is at most twice the normalized input.
- `DOC_STORIES` accepts any subset of `body`, `footnotes`, `endnotes`, `headers`, `footers` and `comments` (case-insensitive, surrounding whitespace trimmed). The body is always included; empty entries, duplicate names and unknown names are configuration errors.
- `DOCX_STORIES` accepts any nonempty subset of `body`, `footnotes`, `endnotes`, `headers`, `footers` and `comments`. Names are case-sensitive, surrounding whitespace is trimmed, duplicate or empty entries are invalid, and unset or empty uses the default (`body,footnotes,endnotes`). Keep the same set on all replicas that accept uploads.
- `EXTRACT_ISOLATION=false` runs extraction in the server process without crash isolation, without a forced end at `EXTRACT_TIMEOUT` and without a memory limit; use it only for trusted documents.
- `EXTRACT_MEMORY_LIMIT_MB`: on Linux the child also has a hard limit. [Document Extraction Processes](deployment.md#document-extraction-processes) gives the container memory it needs. Keep the setting at least three times `MAX_UPLOAD_BYTES` in MiB; below that, large uploads can return 422 `unparseable` and the server logs a warning at startup.
- `OCR_BASE_URL` must have no credentials, query or fragment. Use HTTPS when the server runs on another machine. Endpoint paths are appended to this address, and redirects are not followed. See [scans with Tika](api.md#scans-with-tika).
- `OCR_QUEUE_MAX_BYTES` counts the files in PostgreSQL and those removed in the last hour. The scans also take at most a quarter of `WORKER_QUEUE_SIZE`, and at least one place. With `AUTHZ_MODE=grants`, one tenant can use half of each limit. Beyond a limit, an upload returns [503 `queue`](api.md#queue-admission-and-retries).
- `OCR_PDF_MODE=mixed` selects [page-aware detection](api.md#mixed-pdf-ocr) instead of [whole-document detection](api.md#image-only-pdf-ocr) and requires `OCR_PROVIDER=textract`, `S3_BUCKET`, `EXTRACT_ISOLATION=true` and `GO_RAG_FAKE_MODE=false`. Follow the [rollout procedure](deployment.md#mixed-pdf-ocr-rollout) before enabling `mixed`.
- `PDF_LAYOUT_MODE=textract` requires `OCR_PROVIDER=textract`, `S3_BUCKET`, `EXTRACT_ISOLATION=true` and `GO_RAG_FAKE_MODE=false`. It controls only new PDF upload admissions for [PDF layout analysis](api.md#pdf-layout-analysis) (reading order and tables, overriding `OCR_PDF_MODE=mixed` for new uploads). Worker processing of already-queued layout jobs is governed by the worker's OCR capability (`OCR_PROVIDER=textract`, `GO_RAG_FAKE_MODE=false`), not this flag; see the [rollout procedure](deployment.md#pdf-layout-analysis-rollout).

### Providers, Embeddings and Synthesis

- `BEDROCK_FALLBACK_SAMPLING` and `BEDROCK_PRIMARY_SAMPLING` require `LLM_PROVIDER=bedrock` for values other than `auto`, and both settings must match when `BEDROCK_PRIMARY_MODEL` and `BEDROCK_FALLBACK_MODEL` are the same. See [Bedrock sampling parameters](deployment.md#bedrock-sampling-parameters).
- `BEDROCK_GUARDRAIL_ID` and `BEDROCK_GUARDRAIL_VERSION` require `LLM_PROVIDER=bedrock` and must be set together or both empty. See [synthesis behavior](architecture.md#query-stages) and [required permissions](deployment.md#bedrock-guardrails).
- `EMBED_TIMEOUT`: the caller context also bounds waiting for a slot, and an earlier caller deadline takes precedence.
- `EMBEDDING_DIMENSIONS` requests the vector size from Bedrock Titan or states the output size of an OpenAI-compatible model. Responses with a different length, missing values or non-finite values are rejected. It must match the vector index dimensions. With `VECTOR_STORE=postgres` it is at most 2000, the limit of the vector index, and a larger value stops the start.
- `EMBEDDING_MODEL_REVISION` is required for recorded profiles when the configured model ID does not itself identify an immutable Bedrock foundation model version. For an OpenAI-compatible endpoint, use a deployment-specific revision and configure the endpoint to serve that exact revision for the model name.
- `EXTRACTION_CHUNK_VERSION` is combined with the effective chunk size, overlap, OCR provider and Word story selections. See the [profile format](development.md#vector-reindex-scriptsreindex). A server can run with [other values than the recorded ones](deployment.md#documents-stored-before).
- `OPENAI_API_KEY` is read only from configuration and sent only to the configured endpoint; redirects are rejected. Keep it in secret storage and out of logs.
- `OPENAI_BASE_URL` must have no credentials, query or fragment and must include its version prefix when required. Endpoint paths are appended to this address; there is no implicit public endpoint. Use HTTPS for remote endpoints.
- `OPENAI_EMBEDDING_BASE_URL` sends embedding requests, and only those, to a different server, for example when the embedding model and the chat model run in separate processes. `OPENAI_EMBEDDING_API_KEY` is sent only to this address, and `OPENAI_API_KEY` is never sent to it: an address without its own key sends none.
- Changing `OPENAI_EMBEDDING_BASE_URL` does not change the [embedding profile](development.md#vector-reindex-scriptsreindex) of an existing index, so serve the same model and revision at the new address or reindex. With an [exact input profile](#embedding-input-profiles), startup fails at any address except the public OpenAI one, and changing that profile changes the embedding profile. [Calibrated routing](routing-calibration.md) uses `GLOBAL` until its calibration matches the new address.
- `SYNTHESIS_MODEL`: `"fallback"` uses Llama 4 Maverick, `"primary"` uses Nova Micro, and `"hybrid"` dynamically selects between models based on query complexity.

### Excerpt Tokens

`SYNTHESIS_CONTEXT_TOKENS` limits how much of the found passages the model reads. A returned chunk without an `excerpt` was found, but did not fit.

| Measured | 2,400 | 4,000 (default) |
|---|---:|---:|
| Right answers, needed passage only in the larger prompt (10% of the questions) | 11 of 129 | 107 of 129 |
| Right answers, needed passage in both prompts (58%) | 255 of 300 | 250 of 300 |
| Right answers, needed passage in neither prompt (32%) | 17 of 300 | 16 of 300 |
| Right answers about encyclopedia articles | 321 of 400 | 320 of 400 |
| Input tokens, median and highest | 3,080 and 4,233 | 4,940 and 6,604 |
| Seconds for an answer, median and 95th percentile | 5 and 9 | 8 and 12 |
| Context window that the model needs | 4,096, with little to spare | 8,192 |

The first three rows are questions about annual reports. Weighted by their shares, right answers rose from 52 to 58 percent and wrong ones fell from 16 to 14; the others said that the information is missing. Two readers judged every answer without knowing its limit. All values come from one small local model, `qwen3:4b-instruct` with Ollama on one computer, so other models and documents can give other results.

- **Small windows:** 86 percent of the prompts with 4,000 did not fit in 4,096 tokens, the window that Ollama takes on many computers. While the setting is empty, the service [asks the server for the window](deployment.md#how-the-service-learns-the-window) and uses 2,400 from the start if it is too small.
- **Unknown windows:** If the model refuses a prompt as too long, the query is tried once more with 2,400. This needs a server whose refusal [the service recognizes](deployment.md#openai-compatible-providers). With another one, raise the window or set 2,400.
- **Memory of a refusal:** The service then uses 2,400 for this model for an hour before it tries 4,000 again, and logs `the model refused a prompt as too long` once. A restart ends the hour. A single refusal after ten accepted prompts is taken as an exception and not remembered.
- **Answers without room:** An answer that ends for its length before the output limit, or because of a full context window, as Bedrock can report, had too little room. It is treated like a refusal, so a whole answer is made once more with 2,400 if enough time is left.
- **A value that you set** is never changed or tried again. `SYNTHESIS_CONTEXT_TOKENS=2400` gives the behavior before 0.17.0. With 4,000 or more, a model with a small window fails with `model_rejected`, so [raise the window](deployment.md#context-length) first.
- **Streams:** While the setting is empty, the [`context` event](api.md#streamed-query-answers) can wait for the first text of the answer.
- **Servers that cut:** Some servers shorten a long prompt without an error. The service notices [most of these cuts](deployment.md#prompts-that-a-server-cuts) and treats them as a refusal, but remembers them for a day. With a value that you set it only writes a log line.
- **Cost:** An answer reads about 1,900 more input tokens than with 2,400. [Evidence-only queries](api.md#evidence-only-queries) return the larger excerpts too, so the model that receives them also reads more.
- **Slow servers:** `SYNTHESIS_TIMEOUT` (45 seconds) covers reading the prompt and writing the answer. Reading alone needs about 150 input tokens per second for the longest of these prompts, and about 95 with 2,400. A timeout is not tried again. Without a graphics processor, start with 2,400.

### Storage, Vectors and Visibility

- `DATABASE_SCHEMA` is a verbatim schema name: at most 63 bytes, valid UTF-8, no control characters, no leading or trailing whitespace, not `$user` or `information_schema` and not starting with `pg_`. Case is significant. It binds metadata access, writer admission and freeze to one schema regardless of search path; the schema must exist and the login needs `USAGE` on it.
- A server that starts with another `DATABASE_SCHEMA` creates a new, empty store there if the login may, and so do `make cleanup` and `scripts/grant-catalog -migrate`. They log a warning first if another schema that the login may read holds documents, and name that schema. The documents stay there; set its name again to find them. Commands that apply no migrations refuse a schema without a store.
- The server, the maintenance commands and, from `.env`, the end-to-end simulation read `DATABASE_SCHEMA`; changing it requires a restart. Pooled connections recheck the schema when acquired, and a connection failure reports its class and SQLSTATE as without the setting. See the [metadata schema rule](deployment.md#postgresql-metadata-schema).
- `GO_RAG_FAKE_MODE=true` on a database with documents finds none of them. It also takes waiting uploads from the queue and completes them without storing vectors, so they stay unfound after you turn it off. Upload those again under new IDs. Only a [recorded profile](development.md#vector-reindex-scriptsreindex) stops this.
- `HOSTED_VECTOR_DRAIN_DELAY`: supersession, failure or document deletion retires a revision. `scripts/reconcile -apply` uses the same value.
- `HOSTED_VECTOR_MANIFEST` enables revision-fenced hosted vector manifests (`<docID>#<revisionID>#<index>`), active-revision completion fencing and retired cleanup sweeping.
- `INDEX_VISIBILITY_MODE` selects `sample` (searches Pinecone for the last embedded chunk) or `lsn` (checks the serverless index's write receipts and query watermark). With the durable writer barrier enabled, guarded Pinecone deletes, including those from `make reconcile`, also use the HTTP data plane in `lsn` mode so their sequence numbers are journaled.
- `LEGACY_DELETION_CONCURRENCY` caps guarded ID-only deletions ([legacy deletion reservations](deployment.md#legacy-deletion-reservations)) per process, each on a PostgreSQL session outside the pool. `0` selects a quarter of `pool_max_conns` (at least one), and values above `pool_max_conns` cap at it. Requests over the limit return `503` `busy`. See [PostgreSQL connections](deployment.md#concurrency-limits).
- The limit of `PGVECTOR_EXACT_SCOPE_MAX` applies to searches and routing probes in grants mode. In every mode a positive value makes startup build two label indexes. Without grants, a search limited by `collection`, `filter_doc_type`, `allowed_document_ids` or `filter_metadata` does not follow it, but has [an exact limit of its own](architecture.md#search-with-a-filter), which is higher than any value here. See [PostgreSQL rollout](deployment.md#postgresql-vectors), [vector search](architecture.md#postgresql-vector-schema) and [latency by scope size](grant-catalog.md#tune-pgvector-exact-search).
- `S3_BUCKET` checks bucket access within 10 seconds at startup: a broken AWS client configuration (such as a missing `AWS_PROFILE`), a 403 or a 404 prevents startup, while transient errors and unavailable credentials log a warning and startup continues. The documents do not record their bucket: with another name, downloads of earlier files fail and deletions leave them in the old bucket, so [move the files](deployment.md#move-the-files-to-another-bucket).
- `SOURCE_UPLOAD_JOURNAL` lets unadopted uploads be [reclaimed](deployment.md#source-upload-journal). Enable only after every replica runs a release with migration 014 and this setting.
- `VECTOR_GENERATION` selects the served vector generation (empty selects `legacy`). At startup the service binds `legacy` to the configured store and target; after a profile is recorded, startup requires the active generation, recorded target and full profile to match. PostgreSQL uses `chunk_vectors` for legacy and `chunk_vectors_<name>` for a named generation; Pinecone uses the recorded `PINECONE_INDEX_NAME`. Replicas sharing the ingestion queue need the same generation and profile.

### Word Search

`KEYWORD_SEARCH=on` makes every query search twice: for the vectors that are closest to the question, and for the chunks whose words fit it best. This finds codes, names and numbers that a vector does not tell apart, such as `KX-200`. Each search gives 50 hits, the one for vectors more if `max_chunks` is larger, and both lists are joined by their places. A chunk that both searches find usually comes before one that a single search finds. `matched_by` in each chunk of an answer names the searches that found it, and `score` stays the cosine similarity.

1. Set it for every server and restart them. The first one makes the table of words, and each upload stores its words from then on. If the servers have a database login of their own, the owner of the vector table first [makes the table and gives them rights](development.md#words-of-stored-chunks-scriptswords), because they do not start without them.
2. Run [`make words ARGS="-apply"`](development.md#words-of-stored-chunks-scriptswords) for the chunks that are already stored. Until none is missing, the vectors answer alone.
3. Check it with `make words`: `chunks_without_words` is `0`. The servers count about once a minute, and then the chunks of an answer have `matched_by`.

- **A routed question is searched in one document.** With automatic routing a question can be answered from one document, and the words are then searched only there; `"mode": "global"` searches all documents.
- **Numbers and days** of a question are also searched in the form that a workbook stores: `1,234,567` or `1.234.567` as `1234567`, `16.50` as `16.5`, and `March 1, 2024` or `01.03.2024` as `2024-03-01`. A day that can be read in two ways, such as `01/03/2024`, is searched only as written, and month names are known in English and Spanish. A stored number with separators is found only in the same form.
- **Rare words count more.** Word search weighs a word by how often it occurs in the chunks that a request searches. If your application shows its users only a part of the store, pass that part as conditions of the request instead of removing hits afterwards. Only the first 64 different words of a question count, before other forms of its numbers.
- **When the vectors answer alone**: if more than 50,000 chunks or 20,000 documents match the conditions of a request, if the chosen (rarest) words of a question without conditions are in more than about 50,000 chunks, as with "the" alone, if a question has letters of a script without spaces between words, such as Chinese, Japanese or Thai, or if the search takes more than 250 ms. The chunks then have no `matched_by`, and `quarry_word_search_total` counts the reason.
- **Time of a search**: With 100,000 stored chunks, 95 of 100 searches took at most 15 ms, or 56 ms if 50,000 chunks matched the conditions, in documents of about ten chunks. Few large or many small documents take longer: 74 to 93 ms for five documents of 10,000 chunks, 98 ms for 20,000 documents with 50,000 chunks. 50,000 documents of one chunk took 134 ms, so there is a limit for documents too.
- **Many queries at once**: With eight at once, PostgreSQL answered about 60 percent as many searches as by vectors alone, and a third in a collection of 1,000 chunks.
- **Limits by similarity stay**: `MIN_RELEVANCE_SCORE` and `SYNTHESIS_RELATIVE_SCORE_FLOOR` look at `score`, so they can keep a chunk that only its words found out of the prompt.
- **Room and time**: about 2.3 KB for each chunk of 300 words, and one more database connection for each query.
- **All servers alike**: An upload through a server without the setting leaves chunks without words. All queries then use the vectors alone until `make words ARGS="-apply"` runs again.
- **Going back**: Set it to `off` and restart all servers, because one that still has it on cannot store uploads without the table. `make words ARGS="-drop -apply"` then removes the table.

### Names in Vectors

`EMBEDDING_CONTEXT=name` sends the name of the document in front of each chunk to the embedding model. This helps with many similar documents and questions that name one of them, such as annual reports, contracts or manuals for several sites. Texts, excerpts, citations and prompts stay as they are.

| Questions with the needed passage among the first five hits | Model | `none` | `name` |
|---|---|---:|---:|
| 748 about annual reports | `qwen3-embedding:0.6b` | 67.5% | 85.7% |
| 748 about annual reports | `bge-m3` | 70.6% | 85.6% |
| 942 that need several news articles | `qwen3-embedding:0.6b` | 70.9% | 69.8% |
| 942 that need several news articles | `bge-m3` | 70.1% | 69.6% |

These names had a file name that says nothing, such as `scan-0001`, and the right title in the first line. With a file name such as `AAL-2010` and no title, the annual reports gained 9.1 and 7.6 points. Not tested: PDF files, collections in which only a part of the documents has names, and searches without the word search.

- **The name** is the name of the file without its ending, and the first line of the text that has a letter. CSV files and workbooks have only the file name, and texts sent as JSON only the first line. It has at most 64 estimated tokens. It helps only if it holds the words that people ask with.
- **Needs**: `KEYWORD_SEARCH=on`, so PostgreSQL vectors and no grants. A database login with rights on single columns needs [a grant](grant-catalog.md#pgvector-and-generation-privileges). Without it the server does not start, and `server check` says so.
- **Input limits**: with an [input profile](#embedding-input-profiles), the name takes at most a quarter of each limit, and the chunks get smaller by as much. A document that only fits without its name gets none. The profile must allow at least 256 tokens, 1,024 bytes and 1,024 characters.
- **Models with short inputs**: without a profile, the name comes on top of `CHUNK_TOKEN_SIZE`. For a model that takes 512 tokens, lower that setting by 64 before you turn names on. Otherwise it can refuse uploads that it takes today, and some model servers drop the end of a chunk without an error.
- **Data**: file names and first lines can hold personal data. They go to the embedding provider with every chunk, and into traces if these record content.
- **Scores**: `score` changes with the vectors, so check `MIN_RELEVANCE_SCORE` and `LOCAL_RETRIEVAL_THRESHOLD` with some of your questions.

To turn names on:

1. Update all servers to this release. Turn on the [word search](#word-search) and wait until `chunks_without_words` is `0`.
2. Set `EMBEDDING_CONTEXT=name` for every server and restart them. New uploads now get names.
3. Run [`make recut`](development.md#new-cut-of-stored-documents-scriptsrecut) with `-context name` for the stored documents. It embeds every chunk again, but needs no file and takes no document out of the answers. Without `-apply` it shows the number of requests.

- **Meanwhile**: stored documents keep their vectors, and searches find both kinds. The run can stop at any time and go on later.
- **To turn names off**: set `none` for every server, restart them, and run `make recut` with `-context none`. Turn off the word search only after that. Without the run, stored names stay in the vectors and searches still work.
- **Servers with different settings** do no harm. Each upload follows the server that completes it, and the store remembers which name the vectors of each document hold.

### HTTP Reranking

`RERANK_BASE_URL` selects a compatible rerank server in place of Bedrock and needs no AWS setting. Include the version prefix; the service appends `/rerank`. Startup fails if `RERANK_MODEL_ARN` is also set, or if `RERANK_MODEL` or `RERANK_API_KEY` is set without the address.

Each query sends one request with `model`, `query` and `documents`. The response must hold `results` with one `index` and one finite `relevance_score` for each document; other fields are ignored. The llama.cpp server and vLLM document this format. The llama.cpp server needs a reranking model and its reranking option, and its documentation warns that the endpoint may change.

The server receives the question and up to 100 chunk texts, so use HTTPS outside the local machine. `RERANK_API_KEY` is sent only to this address, `OPENAI_API_KEY` is never sent to it, and redirects are refused.

Startup does not contact the server. A response over 4 MiB counts as a failure and causes the [fallback](api.md#reranking-and-visibility). vLLM returns the text of each document, so very large chunks can reach that limit.

### Query, Document Sets and Routing

- `DOCUMENT_SET_MAX_BATCHES` counts probe, local, global and top-up searches and retries. A route that cannot fit returns `422` before any embedding.
- `DOCUMENT_SET_MAX_MEMBERS` is also read by the operator command, which rejects a manifest with more raw entries.
- `DOCUMENT_SETS_ENABLED=true` accepts `document_set_id` on `POST /query`, the Go client and the stdio query tool. Serving logins need the [set privileges](grant-catalog.md#upgrade-an-existing-serving-role) first.
- `HTTP_WRITE_TIMEOUT` does not count receiving the request body or pre-response work.
- `MAX_ALLOWED_DOCUMENT_IDS` applies alongside the 1 MiB query body limit. It also limits how many documents a [metadata filter](api.md#metadata-filters) can match with Pinecone or in offline mode. Pinecone queries split lists into groups of at most 10000 IDs and merge the top results.
- `ROUTING_POLICY=legacy` preserves single-document threshold and structural heuristics. `ROUTING_POLICY=evidence` requires calibration matching the active embedding profile and defaults conservatively to `GLOBAL` when missing or mismatched.

---

## Embedding input profiles

Set `EMBEDDING_INPUT_PROFILE` to the path of a UTF-8 JSON file. Mount the profile and any tokenizer artifact as read-only files accessible to the service. Startup validates both files locally. An empty setting retains estimated chunking. Profiles require a configured provider and are unavailable in offline fake mode.

Every profile declares `provider`, `model` and `revision`. The first two must match the embedding provider and model settings. Use the provider's revision identifier when one is available. For a compatible endpoint, bind the revision to the deployment that serves the configured model ID and update the profile when the deployment changes. Every declared allowance is a positive integer. `max_bytes` measures UTF-8 text bytes and `max_characters` counts Unicode code points. The service checks every declared allowance.

For Titan Text Embeddings V2, use the published character ceiling or a lower allowance. Byte-only profiles still enforce the 50,000-character ceiling. The model also has an 8,192-token window. This profile checks characters and provides no exact token counts.

```json
{
  "provider": "bedrock",
  "model": "amazon.titan-embed-text-v2:0",
  "revision": "0",
  "max_characters": 50000
}
```

For the public OpenAI embeddings endpoint, `text-embedding-3-small`, `text-embedding-3-large` and `text-embedding-ada-002` support exact counting with `cl100k_base`. Use the published model ID as the revision for these IDs and set `max_tokens` to at most 8192. Obtain the published `cl100k_base.tiktoken` vocabulary out of band and specify its path, relative to the profile or absolute. Startup checks its SHA-256 against the published digest.

Exact mode rejects other endpoints and model IDs. For a compatible server with documented character or byte limits, declare those limits and omit `max_tokens` and the tokenizer. Exact profiles include the version of the local Unicode 16 pre-tokenizer in their fingerprint.

```json
{
  "provider": "openai",
  "model": "text-embedding-3-small",
  "revision": "text-embedding-3-small",
  "max_tokens": 8192,
  "tokenizer": {
    "type": "tiktoken",
    "version": "cl100k_base",
    "sha256": "223921b76ee99bde995b7ff738513eef100fb51d18c93597a113bcffe865b2a7",
    "artifact": "cl100k_base.tiktoken"
  }
}
```

Ingestion applies the profile before embedding or persisting chunks. It splits normalized text at Unicode 17 grapheme boundaries, preferring nearby word boundaries and omitting overlap when splitting to meet the profile. It can revisit earlier boundaries when the first split leaves text that cannot fit. Ingestion fails if no valid partition fits the limits and the 10,000-chunk cap, which is 25,000 chunks for a [table](api.md#csv-and-tsv-files). It also fails if the provider rejects an input for its model window. A model-window rejection ends the attempt without rechunking from the provider response. See [query errors](api.md#post-query) for the query response.

Profiled chunk IDs incorporate the chunking algorithm version, profile fingerprint and chunk settings. Activate one profile across all replicas that share an ingestion queue. Drain pending and in-flight work before changing profile or rolling back so attempts use consistent settings. Existing completed documents retain their stored chunks and IDs.

[`make recut`](development.md#new-cut-of-stored-documents-scriptsrecut) cuts existing completed documents again under the new profile.

To rebuild documents whose vectors in Pinecone have [no tags](development.md#new-cut-with-pinecone), replay stored document text into an isolated Quarry deployment with a fresh metadata database and vector target. Supply each original document UUID, collection, document type and caller metadata. The [document identity rules](api.md#document-identity) explain when a submission resolves to an existing document instead of queuing new work. Before cutover, check that replacement chunk IDs and vectors are present and that queries with citations resolve to the rebuilt chunk indices. Copying stored chunks to another vector backend preserves their geometry.

## Strict synthesis budgets

With `SYNTHESIS_INPUT_PROFILE=strict`, startup checks every reachable synthesis model. With the setting empty, queries use the [excerpt estimate](architecture.md#token-estimation-and-chunk-labels). A model can count more, so the excerpts can need more tokens than `SYNTHESIS_CONTEXT_TOKENS`. The table shows how many tokens two OpenAI encodings count for each estimated token of Wikipedia articles. Strict mode counts the whole prompt exactly, with the token count of the model.

| Text | `cl100k_base` | `o200k_base` |
|---|---:|---:|
| Arabic | 2.8 | 1.3 |
| Hebrew | 3.8 | 1.6 |
| Hindi | 3.9 | 1.3 |
| Greek | 3.5 | 1.5 |
| Cyrillic (Bulgarian, Russian, Ukrainian) | 2.0 to 2.4 | 1.2 to 1.5 |
| Chinese, Japanese, Korean | 1.3 to 1.5 | 0.9 to 1.0 |
| Thai | 1.0 | 0.5 |
| Burmese, Khmer, Lao, Tibetan | 1.7 to 2.2 | 0.6 to 1.9 |
| English, Spanish | 0.8 to 1.1 | 0.8 to 0.9 |

For Bedrock, choose an exact model or inference profile ID and source Region from the table. Startup sends one synthetic Converse-form `CountTokens` request to the regional Bedrock Runtime endpoint for each distinct reachable model. The request includes text guardrail blocks when configured. The configured deployment must accept that shape and return a valid count before the server starts. Custom runtime endpoints are unsupported. Strict mode requires replacing the default fallback model. See [Bedrock IAM permissions](deployment.md#aws-bedrock-models).

| Bedrock model or inference profile ID | Context / max output | Source Regions for startup validation | Inference routing |
|---|---:|---|---|
| `amazon.nova-micro-v1:0` | 128,000 / 10,000 | `us-east-1`, `eu-west-2`, `ap-southeast-2` | In-Region |
| `us.anthropic.claude-haiku-4-5-20251001-v1:0` | 200,000 / 64,000 | `us-east-1`, `us-east-2`, `us-west-1`, `us-west-2`, `ca-central-1` | Geographic cross-Region |

For OpenAI-compatible generation, set `SYNTHESIS_OPENAI_DEPLOYMENT` to `chatml-v1|<model-revision>|<base-address>` using the exact revision and `OPENAI_BASE_URL` with trailing slashes removed. Set this only for a deployment whose immutable revision uses the stated tokenizer, window and ChatML v1 text framing in both JSON and streaming requests.

The deployment must encode roles and contents as ordinary text, add three framing tokens per message and three assistant priming tokens, and apply no additional input transformations or instructions. Local counting uses the pre-tokenization and merge ranks of tiktoken 0.14.0. Floating aliases and Bedrock guardrail settings are unsupported in this configuration.

| Model revision | Tokenizer | Context window | Maximum output |
|---|---|---:|---:|
| `gpt-4-0613` | `cl100k_base` | 8,192 | 4,096 |
| `gpt-4o-2024-08-06` | `o200k_base` | 128,000 | 16,384 |
| `gpt-4o-mini-2024-07-18` | `o200k_base` | 128,000 | 16,384 |

`SYNTHESIS_MAX_OUTPUT_TOKENS` is reserved from the context window for every query, so a larger limit leaves less room for evidence. Startup fails when it exceeds the maximum output of a reachable model.

See [query stages](architecture.md#query-stages) for fitting and [POST /query](api.md#post-query) for the response fields and statuses.

## No-evidence translation catalog

Leave `NO_EVIDENCE_CATALOG_FILE` empty to use the built-in translations. Point it to a local UTF-8 JSON object to add languages for [no-evidence answers](api.md#post-query). Keys are BCP 47 tags checked against the IANA Language Subtag Registry dated 2026-11-18, and values are operator-authored plain text. An extended-language subtag must follow its registered prefix, as in `zh-cmn`. Each tag is canonicalized with the registry's preferred values, so `zh-hnm` and `hnm`, or the deprecated `dek` and `sqm`, name one translation and one `Content-Language` value.

Unicode locale attributes, keyword groups and transformed-content fields are ordered canonically. Repeated Unicode locale attributes count once, and the second character of each Unicode locale keyword must be a letter. A keyword with the sole value `true` is equivalent to the keyword alone. Unicode locale keyword and transformed-content field values use CLDR 49 aliases. For example, `ar-u-ca-islamicc` uses `ar-u-ca-islamic-civil`, and `ar-t-m0-names` uses `ar-t-m0-prprname`. Private-use subtags retain their identifiers, with case normalized to lowercase.

```json
{
  "ar": "لم نجد معلومات ذات صلة للإجابة عن هذا السؤال.",
  "ja": "この質問に答えるための関連情報が見つかりませんでした。"
}
```

Use a regular file of up to 64 KiB with at most 128 additional translations. Canonical tags can contain up to 1,024 bytes and each decoded translation can contain up to 1 KiB of UTF-8 text. The server rejects invalid UTF-8 or JSON, invalid tags, duplicate canonical tags including built-in tags, and messages consisting solely of whitespace or invisible characters. It rejects control characters, bidi embeddings, overrides and isolates. Right-to-left text, standalone direction marks and script joining marks are preserved in valid messages.

The server reads the file once at startup. An unreadable or invalid catalog prevents startup. Deploy the same file on every replica and restart the server to apply changes.

## Tracing

Tracing is disabled unless a destination is explicitly enabled. Generic OTLP and LangSmith can be enabled together. Other OTLP exporter variables (including TLS and compression) and batch processor variables defined by the OpenTelemetry Go SDK pass through to the generic destination and processors respectively. LangSmith uses its own endpoint, headers, system trust store, protobuf encoding and 10-second export timeout, independent of generic exporter settings. LangSmith exports do not follow redirects, and generic exports follow one only on the same host, never from HTTPS to HTTP, so configure the final address. Otherwise the export fails, and the log gives the status.

| Variable | Default | Meaning and bounds |
|---|---|---|
| `LANGSMITH_API_KEY` | `""` | LangSmith auth key (never logged); required when LangSmith is enabled unless SDK is disabled; no whitespace or control characters. |
| `LANGSMITH_ENDPOINT` | LangSmith US API address | Absolute regional or self-hosted HTTP/HTTPS API address (no credentials, query or fragment); self-hosted includes `/api/v1`; service appends `/otel/v1/traces`. |
| `LANGSMITH_PROJECT` | `""` | Optional `Langsmith-Project` header (no control characters); omitted uses the destination's default project. |
| `LANGSMITH_TRACING` | `false` | Boolean. Enables LangSmith export independently of the generic exporter. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | SDK loopback collector address | Base OTLP/HTTP collector address; the SDK appends the trace path. Used only for the generic destination. |
| `OTEL_EXPORTER_OTLP_HEADERS` | `""` | Comma-separated, percent-encoded key-value pairs for generic destination headers. |
| `OTEL_EXPORTER_OTLP_PROTOCOL` | `http/protobuf` | Generic payload encoding: `http/protobuf` or `http/json` when tracing is enabled. gRPC is unsupported. |
| `OTEL_EXPORTER_OTLP_TIMEOUT` | `10000` | Integer. Generic export deadline in milliseconds. |
| `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | Derived from base address | Complete OTLP/HTTP trace address including its path; takes precedence over `OTEL_EXPORTER_OTLP_ENDPOINT`. |
| `OTEL_EXPORTER_OTLP_TRACES_HEADERS` | Unset | Comma-separated, percent-encoded key-value pairs for trace requests to the generic destination; overrides `OTEL_EXPORTER_OTLP_HEADERS`. |
| `OTEL_EXPORTER_OTLP_TRACES_PROTOCOL` | Inherits generic protocol | Trace-specific generic encoding: `http/protobuf` or `http/json` when tracing is enabled. |
| `OTEL_EXPORTER_OTLP_TRACES_TIMEOUT` | Inherits generic timeout | Integer. Trace-specific generic export deadline in milliseconds. |
| `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT` | `false` | Boolean. Adds question, prompt, document excerpt, embedding input and answer text to recorded spans. |
| `OTEL_RESOURCE_ATTRIBUTES` | `""` | Comma-separated key-value pairs overriding resource attributes, including the default service name and build version. |
| `OTEL_SDK_DISABLED` | `false` | Boolean. Disables both destinations even when otherwise enabled. |
| `OTEL_SERVICE_NAME` | `quarry-rag` | Resource service name; takes precedence over `OTEL_RESOURCE_ATTRIBUTES`. |
| `OTEL_TRACES_EXPORTER` | `none` | `none` or `otlp`. Explicitly enables the generic OTLP/HTTP exporter; other values fail startup. |
| `OTEL_TRACES_SAMPLER` | `parentbased_always_on` | Sampler for both destinations: `always_on`, `always_off`, `traceidratio`, `parentbased_always_on`, `parentbased_always_off` or `parentbased_traceidratio`. |
| `OTEL_TRACES_SAMPLER_ARG` | Unset | Ratio from 0 to 1 for ratio-based sampling. |

When tracing is enabled, an unsupported `OTEL_TRACES_SAMPLER` value or a malformed `OTEL_TRACES_SAMPLER_ARG` ratio fails startup.

---

## Citation Verifier

Serve the digest-pinned multilingual verifier within the deployment's authorized data boundary. The endpoint and token come from service configuration. The service sends a single POST with JSON and denies redirects. Configure egress rules for the allowed deployment-owned address.

- `CITATION_SUPPORT_MODEL` must match `name@sha256:<digest>`, where `name` is 1 to 128 characters starting with an ASCII letter or digit and using only ASCII letters, digits, `.`, `_`, `/` or `-`, and `<digest>` is 64 lowercase hexadecimal digits.
- `CITATION_SUPPORT_ENDPOINT`: HTTP is permitted only for literal loopback addresses; an external address requires HTTPS without credentials, query or fragment and requires `CITATION_SUPPORT_TOKEN`.

The verifier protocol sends `model`, `pairs`, and `claims`. Each pair has a generated `claim` and the exact sanitized, possibly truncated excerpt `body` that reached synthesis. Each entry in `claims` is an array of zero-based pair indices for one claim and its complete evidence set. The batch contains at most 32 claim groups and occupies at most 32 KiB as encoded JSON. The request includes no question, document identifiers or other metadata. A joint set must fit as a whole.

Return HTTP 200 with the same digest-pinned `model` and a `results` array in claim order. Each result has a `claim_language` and an `evidence_languages` array in the referenced pair order. Use canonical BCP 47 tags and `und` when the language cannot be established. Supply `scores` with `supported`, `contradicted`, and `insufficient` probabilities that sum to one, or `null` to abstain. The response is capped at 32 KiB. Mixed source languages within a set abstain. Single excerpts and joint sets require their own calibration.

The service ignores verifier settings when the model is empty or `GO_RAG_FAKE_MODE` is enabled. With a model and no qualifying calibration profiles, citation support reports `unchecked` without a verifier request. A malformed configured file or model digest mismatch fails startup when verifier settings are active.

## MCP Server Environment

The local stdio command reads these variables separately from the HTTP service. Invalid settings prevent startup. See [MCP server usage](mcp.md).

| Variable | Default | Meaning and bounds |
|---|---|---|
| `QUARRY_MCP_FILE_ROOTS` | `""` (disabled) | Path list of existing directories (OS path-list separator) allowed for file ingestion. See below for confinement rules. |
| `QUARRY_MCP_READ_ONLY` | `false` | Boolean. Registers only the query, list and get tools. |
| `QUARRY_SERVICE_TOKEN` | `""` | Secret sent only in `X-Service-Token`; no whitespace or control characters after trimming. |
| `QUARRY_SUBJECT_TOKEN_FILE` | `""` | Path to protected regular file for the optional [stdio subject credential](mcp.md#subject-credential). |
| `QUARRY_TIMEOUT` | `90s` | Duration, 1s to 10m. HTTP request timeout, including upload and response transfer. |
| `QUARRY_URL` | Required | HTTP API base address (absolute HTTP/HTTPS, or `host:port` for plain HTTP); no credentials, query or fragment; path prefix preserved. |

Keep `QUARRY_TIMEOUT` above `QUERY_QUEUE_TIMEOUT + QUERY_TIMEOUT` of the service. Otherwise a slow question always ends with `request timed out`, and each new try starts the same work at the model provider again. `QUARRY_TIMEOUT` cannot exceed 10 minutes, so the sum must stay below that for MCP clients.

`QUARRY_MCP_FILE_ROOTS` resolves both roots and file paths through symlinks. Only regular files with `.pdf`, `.docx`, `.doc`, `.pptx`, `.xlsx`, `.txt`, `.md`, `.markdown`, `.html`, `.htm`, `.csv`, `.tsv`, `.eml`, `.odt` or `.ods` extensions are accepted, case-insensitively.

`QUARRY_MCP_READ_ONLY` is parsed with Go's `strconv.ParseBool` and accepts only `1`, `t`, `T`, `TRUE`, `true`, `True`, `0`, `f`, `F`, `FALSE`, `false` and `False`.

## PostgreSQL Connection Settings

### Pool and Timeouts

Application connections default to `pool_max_conns=16`, `statement_timeout=30000` (milliseconds) and `client_encoding=UTF8`. Explicit settings in `DATABASE_URL` override the pool size and the timeout, including `statement_timeout=0` to disable the timeout.

After startup, each new pooled connection has 10 seconds for each address of the database host, not counting name resolution. Set `connect_timeout` in `DATABASE_URL`, or `PGCONNECT_TIMEOUT`, to a number of seconds to replace this limit, for example when the database needs longer to wake from a pause; `0` selects the pgx limit of two minutes. By default, the first connection at startup may use the whole startup time.

Server startup and one-shot commands such as reindex and reconcile accept `pool_health_check_period` in URI or keyword format as a positive Go duration such as `30s`. If omitted, pgx defaults to one minute.

Set `synchronous_commit=on` in `DATABASE_URL` to opt in to the [writer journal durability policy](deployment.md#postgresql-writer-journal-durability). PostgreSQL otherwise supplies the effective commit mode. The DSN settings are applied when opening both pooled and dedicated sessions.

### Options and PGOPTIONS

A `statement_timeout` switch in the `options` connection setting or in `PGOPTIONS`, such as `-c statement_timeout=0` or `--statement-timeout=0`, also replaces the default. PostgreSQL splits `options` into words at the spaces of the database's `LC_CTYPE` locale, and some locales count bytes of non-ASCII characters as spaces: UTF-8 locales on macOS count the second byte of `à`.

The switch therefore replaces the default only when no such split can change how PostgreSQL reads the switches before it. The default stays when, before the switch, a word, setting name or switch argument starts with a non-ASCII character, a switch letter is one, or a `-` comes right after one, as in `-c application_name=café-api`; other non-ASCII text, such as the value in `-c application_name=Ñandú`, does not matter.

Put the switch first, or use the `statement_timeout` setting. When both are given, the `statement_timeout` setting wins, because PostgreSQL applies it after `options`.

### Client and Server Encoding

The service exchanges text as UTF-8. An explicit `client_encoding` is sent as given and must resolve to UTF8; the `client_encoding` startup parameter overrides the defaults of the role and the database. The aliases `utf-8` and `unicode` are accepted.

A connection whose session reports any other client encoding, for example because `DATABASE_URL` sets `client_encoding=LATIN1` or a pooler rewrites it, is refused with `postgres: configure pool: client_encoding is not UTF8 on a new connection; set it to UTF8 or remove it from the connection settings`.

With a database whose server encoding is not UTF8, PostgreSQL rejects text that the encoding cannot represent, and byte limits count the server's bytes.

### Connection String Forms and Setting Names

Both URI query parameters and keyword connection strings are supported. For example, `host=localhost dbname=rag pool_max_conns=24 statement_timeout=10000` sets 24 connections and a 10-second statement timeout. When `sslcert` and `sslkey` point to files, keep both files readable after startup so new PostgreSQL connections can pick up rotated client certificates and keys during TLS handshakes.

Startup validates connection setting names across the connection string, any service file and the `PG` environment variables before opening a connection. An invalid setting stops startup with an error that names it, for example `postgres: configure pool: invalid pool_health_check_period`, without repeating connection string values. A well-formed name that the server does not recognize still fails when connecting.

- **Invalid name or URI scheme:** A setting name that is not one or more identifiers joined by dots, such as `1abc`, stops startup as `postgres: configure pool: invalid setting name; a connection URI must use the postgres or postgresql scheme`. A URI with another scheme, such as `Postgres://` or `pg://`, gets this error when it contains `=`, because pgx then reads it as keyword/value settings whose first name holds the URI.
- **Connection keyword case:** PostgreSQL accepts setting names in any case, but pgx recognizes connection keywords only in lowercase and would send another spelling to the server as a setting. Writing a connection keyword such as `host`, `password`, `sslmode`, `dbname`, `ssl` or a `pool_` setting in another case stops startup as `postgres: configure pool: invalid setting name; connection keywords are lowercase`.
- **Service-managed settings:** Writing `statement_timeout`, `client_encoding` or `search_path`, which the service also sets, in another case stops startup as `... settings that the service also sets are lowercase`.
- **Repeated setting in different case:** Providing one setting in two spellings, such as `TimeZone` in `DATABASE_URL` and `timezone` from `PGTZ`, stops startup as `... a setting is repeated in a different case`.

### Multiple Hosts and Startup Errors

A connection that fails when startup opens the pool, in the server or in a one-shot command, reports only its failure class after `postgres: ping:`, for example `postgres: ping: connection refused`, and never the host, port, user, database or password. When `DATABASE_URL` lists several hosts, the distinct classes appear in attempt order, separated by semicolons.

Reported failure classes:

- `canceled`
- `timed out`
- `host name lookup failed`
- `TLS failure`
- `authentication failed`
- `server rejected by target_session_attrs`
- `protocol failure`
- `connection refused`
- `connection closed by the server`
- `network error`
- `connection failed`
- `server error SQLSTATE` followed by the five-character code, such as `28P01` for a rejected password or `3D000` for a missing database, or `server error` when the server sends no valid code

Cancellation and deadlines stay matchable as `context.Canceled` and `context.DeadlineExceeded`, and the SQLSTATE stays available as a `*pgconn.PgError` that holds no server message.

These cases report failures as follows:

- With `DATABASE_SCHEMA` set, a connection or server failure during the metadata corpus check reports the same classes after `postgres: check the metadata corpus:`. A failure while a new connection reads its current schema is reported the same way; only a schema that does not resolve first is reported as a metadata schema refusal.
- A new pooled connection, or a session opened outside the pool by the writer barrier, generation fence, guarded legacy deletion or held deletion release, reports the same classes when it fails later: after `postgres: ping:` for the readiness probe and after `postgres: connect:` inside other errors.
- A read or write that fails on an already open connection keeps the driver's description, such as `read tcp: read: connection reset by peer`, without the local or server address or port.
- Startup stops waiting for password, service and TLS files when its startup deadline expires or startup is interrupted. A file read that never completes, such as a named pipe without a writer, is abandoned and the process exits with the startup error.

## Schema Migrations

Database schema migrations are SQL files named with a three-digit version and a descriptive suffix, such as `006_add_index.sql`. Every file under `internal/store/postgres/migrations` matching `NNN_name.sql` is embedded in the binary automatically. Versions must be unique and are applied in ascending order by `internal/store/postgres/migrate.go`.

On startup, the runner applies the missing versions one after the other, each in a transaction of its own. A start that fails or is stopped keeps the migrations that finished, and the next start continues with the one that failed. A database without `schema_migrations` gets all versions in one transaction, so a first start that fails leaves nothing behind. The standalone cleanup command uses the same runner with a 30-second migration deadline before starting cleanup.

The `schema_migrations` table records each version, filename, SHA-256 checksum and application timestamp. Every one of these transactions first acquires the same PostgreSQL advisory lock and then reads this table. Servers that start at the same time therefore take turns, and none applies a version again.

Subsequent startups verify checksums and skip applied SQL, avoiding table locks on document data when no migration is pending. Never edit an applied migration; add a new numbered file instead. A checksum mismatch stops startup. Existing databases without migration history apply the original idempotent files once and record them without removing stored documents.

### Migration Lock Timeouts

Each migration transaction disables statement and lock timeouts while waiting for the advisory lock, then uses a 15-second lock timeout when applying SQL. A deadlock or lock timeout rolls this migration back, not the ones before it, and keeps its PostgreSQL error code; the error tells the schema owner to pause conflicting metadata activity and rerun the migrations.

A failed migration, or a failed vector schema initialization under the same lock, has five seconds to roll back. If PostgreSQL does not confirm the rollback in time, the process closes that connection and returns the original error. PostgreSQL then releases the advisory lock and the table locks when the session ends, so replicas waiting for the lock continue. Transaction-local settings do not change application connection settings after commit or rollback.

### Migration List

[Migration Notes](#migration-notes) add locks, privileges and steps for some of these migrations.

| File | Description |
|---|---|
| `001_init.sql` | Enables `pgcrypto` and creates `documents`, `chunks` (`ON DELETE CASCADE`) and the indexed deduplication table `document_fingerprints`. |
| `002_add_file_storage.sql` | Adds nullable columns `file_name`, `file_type`, and `s3_key` to `documents` to track raw uploaded files stored in S3. |
| `003_add_content_preview.sql` | Adds `content_preview` to `documents`, backfills existing rows with the first 120 characters of `content` and indexes `LOWER(content_preview)`. |
| `004_add_doc_type.sql` | Adds the `doc_type` column to `documents` and backfills values from `metadata->>'doc_type'`. |
| `005_document_default.sql` | Sets the default column value for `doc_type` in `documents` to `'document'`. |
| `006_ingest_jobs.sql` | Adds durable ingestion jobs, leases, failure tracking, completion timestamps and fingerprints. |
| `007_document_collections.sql` | Adds collection labels to documents and an index on `(collection, id)`; existing rows belong to the default collection. |
| `008_document_text_source.sql` | Adds `text_source` to documents with the default `parser`, including existing rows; see [image-only PDF OCR](api.md#image-only-pdf-ocr). |
| `009_content_dedup.sql` | Stores each upload's dedup policy on its document, defaults existing rows to `collection` and keeps private documents from registering shared fingerprints. |
| `010_document_deletions.sql` | Adds nullable `incarnation` (random UUID default for new rows), an empty deletion receipt table and an unset activation singleton. Existing rows stay in place. |
| `011_grant_catalog.sql` | Installs the [operator grant catalog](grant-catalog.md) with an empty policy at revision zero. |
| `012_index_visibility.sql` | Adds index visibility observations to documents and a lease token to ingestion jobs. |
| `013_vector_mutations.sql` | Records each document's vector format, published attempt and vector mutation state. |
| `014_source_uploads.sql` | Adds an empty journal of original-file uploads with a unique object key per bucket and a foreign key to the adopting document. |
| `015_mixed_pdf_ocr.sql` | Records page manifests, versioned extraction provenance, and coverage. Adds a lease constraint for jobs that require a mixed-PDF worker. |
| `016_vector_generations.sql` | Adds empty vector generation tables, a per-document write ledger and the active-generation singleton (`legacy`, unset freeze). Leaves existing rows in place. |
| `017_evaluation_fixtures.sql` | Adds durable receipts and UUID reservations for the [opt-in evaluation fixtures](development.md#evidence-evaluation). |
| `018_evaluation_vector_identity.sql` | Binds fixture receipts to their vector store and permits reservations for durably retired submissions. |
| `019_evaluation_fixture_guards.sql` | Moves fixture reservation checks into owner-defined predicates. |
| `020_owned_ingestion.sql` | Adds the [owned ingestion](grant-catalog.md#owned-ingestion) entry points and an ownership origin to the grant catalog. |
| `023_deletion_predicates.sql` | Adds owner-defined deletion-activation and UUID-reservation predicates for restricted logins. |
| `024_document_operations.sql` | Adds owner-defined entry points and deletion-owner receipts for [scoped document operations](grant-catalog.md#scoped-document-operations). |
| `025_hosted_vector_manifest.sql` | Adds hosted vector manifest tables, reader predicate and retirement triggers. |
| `026_authorized_retrieval.sql` | Adds the per-principal readable documents relation and policy revision function for [authorized retrieval](grant-catalog.md#authorized-retrieval). |
| `027_untagged_vector_stamps.sql` | Adds the transaction stamp for historical untagged vectors. Existing rows keep a null stamp without a table rewrite. |
| `029_authz_corpus_mode.sql` | Adds the corpus authorization mode marker and security audit log. |
| `030_deletion_mode_lock.sql` | Adds an owner-defined function reading the deletion activation marker in share mode. |
| `031_document_sets.sql` | Adds immutable [document sets](grant-catalog.md#document-sets), live relations and operator functions. |
| `033_active_vector_cleanup.sql` | Adds a pending active cleanup batch to `vector_state` and guards on generation changes. See [superseded vector cleanup](deployment.md#superseded-vector-cleanup). |
| `034_scoped_file_advisory.sql` | Adds owner-defined advisory lock functions for scoped original-file signing and grant imports. |
| `035_restrict_runtime_security_audit.sql` | Adds a private validator for runtime security audit actions and outcomes, and makes the audit writer call it. See [audit retention](grant-catalog.md#recovery-and-retention). |
| `036_corpus_writer_mode_lock.sql` | Adds an owner-defined shared corpus-mode lock for serving writer transactions. |
| `037_inventory_policy_revisions.sql` | Adds per-principal revisions for [scoped inventory and status](grant-catalog.md#scoped-document-operations). |
| `038_grants_require_deletion_activation.sql` | Requires the checkpointed-deletion marker for grants activation and preview. |
| `039_vector_layout_provenance.sql` | Adds nullable, size-checked `pages`, `table_ids` and `row_ids` arrays to the schema's PostgreSQL vector tables. Pause writers first; see [migration notes](#migration-notes). |
| `040_layout_pdf_claim_capability.sql` | Adds `layout_claim_attempt` to `ingest_jobs`, a lease check and a claim trigger. Locks `ingest_jobs`; see [migration notes](#migration-notes). |
| `041_generation_pending_write_id.sql` | Adds `pending_write_id` to `vector_generations` and enforces agreement with `pending_write`. |
| `042_active_cleanup_sender.sql` | Adds a pending cleanup sender to `vector_state` and extends the cleanup guard. See [superseded vector cleanup](deployment.md#superseded-vector-cleanup). |
| `043_grant_catalog_stable_source_version.sql` | Replaces the grant source view without scanning or rewriting documents or ownership rows. First follow [Upgrade the source version](grant-catalog.md#upgrade-the-source-version). |
| `044_hosted_backfill_snapshot.sql` | Adds operator entry points for hosted scoped backfill. See [Upgrade hosted scoped backfill](grant-catalog.md#upgrade-hosted-scoped-backfill). |
| `045_vector_writer_operations.sql` | Adds the maintenance writer journal and per-database `vector_state.writer_operations_enabled` switch, which defaults to false. See [activation and recovery](deployment.md#durable-maintenance-writer-barrier). |
| `046_chunk_source_line_boundaries.sql` | Adds nullable array `chunks.source_line_boundaries`, which this release does not write, and a trigger that clears it on a new text. See [ingestion stages](architecture.md#ingestion-stages). |
| `047_hosted_manifest_cutover_guard.sql` | Adds guards requiring drained hosted manifests before activating a PostgreSQL generation. |
| `048_hosted_manifest_legacy_binding_guard.sql` | Extends hosted manifest drain guards to unbound legacy generations routing to PostgreSQL. |
| `049_active_vector_binding_guard.sql` | Replaces the 048 registry triggers with guards that make the active vector route immutable in place. |
| `050_vector_writer_attempts.sql` | Adds the per-request attempt journal of the maintenance writer barrier and the release state of its reservations. See [attempt evidence](deployment.md#attempt-evidence). |
| `051_activation_switch_isolation.sql` | Requires `READ COMMITTED` and a registered target (except `legacy`) to switch active generation. |
| `052_grant_catalog_access_per_document.sql` | Replaces grant-catalog access views and set-member checks in place for per-document evaluation. |
| `053_grant_catalog_principal_indexes.sql` | Adds principal indexes on the grant catalog ownership and read grants. |
| `054_vector_writer_settlement_pages.sql` | Lets a writer settlement pass list the journal after a start position, so it reaches rows past the oldest 1,000. See [settle released operations](deployment.md#settle-released-operations). |
| `055_document_extraction_version.sql` | Adds the extraction version of each document and of the embedded text of a mixed PDF, and a trigger that clears the version when the text is replaced. |
| `056_document_fingerprint_index.sql` | Adds an index on `documents.fingerprint` for the `collection` policy, so that an upload without an ID finds another copy of its content. |
| `057_table_rows.sql` | Adds the row numbers of [tables](api.md#csv-and-tsv-files) to `chunks` and `documents`. Locks both tables for a moment; see [migration notes](#migration-notes). |
| `058_waiting_scans.sql` | Adds `waiting_scans` for the files of [scans with Tika](api.md#scans-with-tika), `removed_scans` for the sizes of removed files, and their triggers. |
| `059_embedded_name.sql` | Adds `embedded_name` to `documents`, for the name that the vectors of a document hold beside its text. |
| `060_sheet_lines.sql` | Adds `sheet_line` and `sheet_line_chunk` to `chunks`, for the sheet and the titles that the vectors of [workbooks](api.md#excel-workbooks) hold. |

### Migration Notes

#### Migrations 001 to 034

- **006:** Normalizes persisted `processing` rows with fingerprints to `completed` and requeues other `processing` rows.
- **014:** Leaves existing rows in place and never infers ownership of earlier objects.
- **019:** The predicates cover the reservation checks used by ordinary admission, leasing and removal, so a restricted serving login needs no access to the receipt table.
- **023:** Reports whether checkpointed deletion is active and whether an unfinished or held deletion reserves a document UUID. Admission and deletion call them, so a restricted serving login needs no access to the marker table.
- **025:** Adds `hosted_vector_manifests`, `hosted_vector_revisions`, `hosted_vector_cleanups`, the `hosted_vector_revision_visible` reader predicate and owner-defined triggers that retire every unretired revision when a document is deleted or its status becomes `failed`. Also lets a deletion receipt record a manifested vector target. A restricted serving login needs no privilege on the three tables unless it enables `HOSTED_VECTOR_MANIFEST`.
- **026:** Service-mode queries do not use the new relation or policy revision function.
- **030:** Admission reads the deletion activation marker through this function while holding it in share mode, so a restricted serving login can select the tagged vector format without access to the marker table.
- **031:** Adds membership with composite tenant constraints, two live relations for the serving login and owner-defined functions to create and purge sets. Service-mode queries and deployments that leave `DOCUMENT_SETS_ENABLED` off do not use them.
- **033:** Triggers refuse changes to the active generation and its registered binding while a batch is pending.
- **034:** Makes grant imports take the same lock. The serving login needs execution of the two new functions; see the [serving-role upgrade](grant-catalog.md#upgrade-an-existing-serving-role).

#### Migrations 039 to 060

For 047, 048, 049 and 051, see [drain hosted manifests before PostgreSQL](deployment.md#drain-hosted-manifests-before-postgresql).

- **039:** See the [writer cutover](deployment.md#pdf-layout-analysis-rollout) and column privileges in [database roles](grant-catalog.md#database-roles).
- **040:** The trigger only lets a layout-capable claim lease a layout PDF job. Locks `ingest_jobs` and refuses to apply while a layout PDF lease is active; see [PDF layout analysis rollout](deployment.md#pdf-layout-analysis-rollout).
- **041:** Gives each existing pending write an identity without settling it; see [changing models or vector stores](deployment.md#changing-models-or-vector-stores).
- **042:** Extends the cleanup guard to keep the sender unchanged while a batch is pending.
- **046:** The size check is not validated against existing rows.
- **047:** Owner-defined guards refuse to activate a PostgreSQL generation until the hosted manifest journal is drained, and refuse hosted manifest inserts while one is active. The migration also adds the counts that inventory reports.
- **048:** Replaces the `vector_state` guard and adds triggers on `vector_generations` and `hosted_vector_manifests` applying the same drain when an unbound legacy generation first routes to PostgreSQL.
- **049:** Takes exclusive locks on `vector_state` and `vector_generations` without waiting and fails if either is busy.
- **051:** Locks `vector_state` without waiting and fails if the table is busy.
- **052:** Replaces `grant_catalog_document_access`, `grant_catalog_document_set_readable` and the member check of document-set creation in place so each document's access is checked on its own without listing every readable document first. Rows, columns, results, owner and privileges are unchanged, restricted logins need no new grant, and older binaries read both views unchanged.
- **053:** Writes to both tables wait while the indexes build.
- **055:** Adds two nullable columns to `documents` and one to `document_pdf_extractions` without reading or rewriting their rows. It needs an exclusive lock for a moment: it waits up to 15 seconds for running transactions, and requests for documents wait with it. If it cannot get the lock, the server stops and applies the migration at its next start. Existing documents have no version. The published roles need no new privilege.
- **056:** Uploads, completions and deletions wait while the index is built. A metadata change waits at most 5 seconds and then returns 503. Reads do not wait. With 300,000 documents it took 4 seconds, the table had 586 MB and the index 27 MB. First it waits for running writes, with the limit and outcome of 055. A release before 0.10.0 can run beside this one, but its uploads find no other copies. The published roles need no new privilege.
- **057:** Adds one nullable column to `documents` and two to `chunks` without rewriting their rows: 26 milliseconds with 2,000,000 chunks (884 MB). It locks both tables for that moment. It tries for up to 15 seconds and gives way after each 0.2 seconds, so requests wait only as long. A longer transaction has the outcome of 055. An older release can run beside this one, without row numbers for its tables. Only [rights on single columns](grant-catalog.md#pgvector-and-generation-privileges) need a new grant.
- **058:** Creates two empty tables and a trigger on `documents`. Writes to `documents` wait for a moment, reads do not. First it waits for running writes, with the limit and outcome of 055. Only a login that serves with `OCR_PROVIDER=tika` needs [new privileges](grant-catalog.md#database-roles).
- **059:** Adds one nullable column to `documents` without reading or rewriting its rows. It locks the table for a moment, and tries and gives way as 057 does. A longer transaction has the outcome of 055. The column stays empty with `EMBEDDING_CONTEXT=none`. An older release can run beside this one, but not its [`make recut` and `make reindex`](deployment.md#going-back) once documents have names. Only [rights on single columns](grant-catalog.md#pgvector-and-generation-privileges) need a new grant, for `make recut`, `make reindex` and names.
- **060:** Adds two nullable columns to `chunks` without reading or rewriting its rows. It locks the table for a moment, and tries and gives way as 057 does. A longer transaction has the outcome of 055. An older release can run beside this one and stores workbooks as before, but do not run its [`make recut` and `make reindex`](deployment.md#going-back). Only [rights on single columns](grant-catalog.md#pgvector-and-generation-privileges) need a new grant.

057, 059 and 060 also give way to a running vacuum of the tables that they lock. If it takes longer than 15 seconds, the server stops, and the migration is applied at its next start.

A start has 30 seconds for all its migrations. If the index of 056 needs longer, the server stops, nothing of the index is kept, and the next start begins again with 056. A table with 3,000,000 documents and 2.6 GB took 4 seconds, and 24 seconds with 0.4 processors. For a large table or a slow database, build the index before the upgrade, while the older release runs. Writes do not wait for this build, and the migration keeps the index:

```sql
CREATE INDEX CONCURRENTLY idx_documents_fingerprint ON documents (fingerprint) WHERE content_dedup = 'collection';
```

The migration refuses an index that an interrupted build left behind. Remove it with `DROP INDEX CONCURRENTLY idx_documents_fingerprint` and build it again.

### Upgrade and Rollback Order

The service can roll back to the previous binary with migration 010 and its checksum still recorded. After applying migration 019, 020, 023, 024, 025, 026, 029, 030, 031, 034, 036 or 037, follow the [serving-role upgrade procedure](grant-catalog.md#upgrade-an-existing-serving-role) for restricted logins. For deployments with evaluation fixtures, follow the [fixture upgrade and rollback order](development.md#evidence-evaluation). See [document deletion](api.md#delete-documentsdoc_id) for fixture reservations.

The activation marker starts unset. See the [checkpointed deletion upgrade order](deployment.md#upgrade-order) and the [grants cutover procedure](deployment.md#grants-cutover). The service never sets the marker. After activation, the admission transaction selects the tagged format from the marker. Drain in-progress worker mutations before rolling back the binary. While production data uses only the untagged format, the additive migrations and their checksums can stay in place. During a vector migration, follow the [rollback rules](deployment.md#changing-models-or-vector-stores). Older binaries ignore the writer freeze and the active-generation pin.

The optional vector schema is initialized separately after base migrations, under the same advisory lock; see the [vector data model](architecture.md#postgresql-vector-schema).

## Metrics

Set `METRICS_ADDR` to enable `GET /metrics` on a separate listener. The main API listener does not serve metrics. See [Metrics](deployment.md#metrics) for listener exposure guidance.

Metrics use Prometheus text format:

- `quarry_http_requests_total{route,code}` counts HTTP responses. A [streamed query answer](api.md#streamed-query-answers) that fails after its first event keeps code `200`; `quarry_queries_total` counts it by its error code, and the failure is logged as `query processing failed`, with that code in `api_error`.
- An alert on 5xx answers of `POST /query` also fires for `evidence_changed`, which is normal while documents change and is logged at `INFO`. Build that alert on `quarry_queries_total` without this outcome, and give the outcome its own, higher limit: a share that stays high without document changes needs a look.
- `quarry_queries_total{outcome}` counts each request to `POST /query` once, for complete and streamed answers. `outcome` is `completed`, `refused` (4xx status before the query runs, also when the body ends early), `canceled` (the connection ended first, because the caller left or the service stopped) or the error code of the failure: `embedding_input_too_long`, `embedding_model_limit`, `evidence_changed`, `forbidden`, `input_too_large`, `internal`, `model_failed`, `model_rejected`, `not_found`, `overloaded`, `pipeline`, `synthesis`, `timeout`, `unauthorized`, `unavailable` or `upstream_throttled`. A credential that expires while the query waits to run counts as `unauthorized`.
- `quarry_model_calls_total{purpose,model,result}` counts calls to model providers. `purpose` is `answer`, `embedding` (documents and questions), `reranking` or `citation_check`. `model` is `primary` or `fallback` for answers of the two Bedrock models (`fallback` when both settings name one model), and `configured` otherwise. `result` is `completed`, `throttled` (rate limit or overload), `rejected` (the provider refused the request itself), `failed`, `timeout`, or `canceled` when the service ended the call.
- A call counts once with all retries of the AWS SDK, and not at all when no request was sent. Requests that only count tokens are not included. A new attempt of an ingestion job makes new calls.
- `quarry_model_tokens_total{purpose,model,direction}` adds the `input` and `output` tokens that providers reported for these calls, also for replies that could not be used. A call without a report adds nothing: Bedrock reranking and the citation verifier never report tokens, some OpenAI-compatible servers do not, and an answer that ends early usually has no report.
- For the cost, multiply the tokens by the prices of your models. Bedrock guardrails, text detection with Amazon Textract and hosted vector stores are not included.
- `quarry_http_request_duration_seconds{route}` observes request duration.
- `quarry_pipeline_stage_duration_seconds{stage}` observes executed ingestion and retrieval stages, including stages that return an error.
- `quarry_ingest_jobs_total{result}` counts successful `completed`, `retried`, `postponed`, `failed` and `released` transitions made by the ingestion processor. Rejected or failed state updates do not increment counters. Expired-lease cleanup performed by the claim query is outside these processor outcome counters.
- `quarry_ingest_leases_expired_total` counts jobs that a claim found with an ended lease and no result, for example after a worker crashed. The claim starts the next attempt, or fails the job when none is left. A rising value means that attempts are lost. A replica of an older version does not count the jobs that it takes up, so the value can be too low during an upgrade.
- While the database cannot be reached, the first failed claim of a job writes one `claim ingestion job` ERROR line at once. After that the whole server writes one such line every 10 seconds, with `suppressed`, the number of failures left out, and one `claim ingestion job works again` INFO line when a claim works. A refused login or a full connection limit counts as not reached. A claim that fails for another reason writes its line every time.
- Each counted `retried` transition writes one WARN line and each counted `failed` transition one ERROR line, with the attempt and the cause. A retry line adds the delay and any wait the provider asked for. While documents [wait for a server](architecture.md#documents-that-wait-for-a-server), the lines of attempts that found it away have level DEBUG. A state update that fails is not counted; its `update ingestion state` line names the cause too.
- While documents wait for a server, `ingestion waits for a server that is away` appears about every minute, and at most every 10 seconds, for the whole queue of a replica. This WARN line has the number of documents in the queue, the time to the next trial, the error and the `server`: `embedding`, `text_detection`, or `storage` for the vector store and PostgreSQL. `ingestion continues, the server answers again` follows at INFO.
- An attempt that ends with its lease counts nothing and writes one `ingestion attempt ended with its lease` line: ERROR with the last renewal error, or WARN when the job is no longer owned, for example because its document was deleted. A `renew ingestion lease` line alone does not end an attempt. When the ownership check before a final failure fails until the lease ends, the `update ingestion state` line names the cause instead.
- In grants mode these lines have no document ID and give only the category of each error. When `INGEST_JOB_TIMEOUT` ended the attempt, the recorded reason starts with `ingestion did not finish within INGEST_JOB_TIMEOUT`.
- `quarry_ingest_jobs_pending` counts pending rows in `ingest_jobs`, including delayed retries and excluding running jobs.
- `quarry_ingest_jobs_running` counts running jobs, including those whose lease ended and that no worker has claimed again.
- `quarry_ingest_paused_servers` is the number of servers that are away and that the documents of this process wait for, from 0 to 3. It does not say that a server is there, because only ingestion sets it. When no document is left that needs the vector store or Textract, the value falls about 10 minutes after the next trial was due.
- `quarry_ingest_oldest_job_age_seconds` is the time since the oldest pending or running job was accepted, or 0 without such a job. Retries do not reset it.
- One query reads these three gauges, and concurrent scrapes share its result for 10 seconds per process, including a failed refresh. A scrape waits at most one second for the database and then gets the last good values, or `NaN` initially. The gauges are shared across replicas through the database; do not sum them across replicas.
- `quarry_query_mode_total{mode}` counts each routed query once using its effective `LOCAL` or `GLOBAL` mode, including queries that subsequently fail synthesis.
- `quarry_hosted_visibility_refill_total{result}` counts each applicable outcome once per completed retrieval. `budget_exhausted` means the request allowance prevented an optional partition or retry attempt, `upstream_error` means an optional search failed without hitting that limit, and `underfill` means visibility filtering left fewer than the requested number of chunks after recovery. A retrieval may have multiple outcomes.
- `quarry_query_route_reason_total{policy,mode,reason}` counts each routed query using its active routing policy (`legacy` or `evidence`), effective mode, and bounded route reason (`empty_scope`, `explicit_global`, `explicit_local`, `probe_failed`, `empty_probe`, `missing_calibration`, `multi_need`, `ambiguous_entities`, `negated_entity`, `named_entity`, `ambiguous_margin`, `score_threshold`, `strong_lead`, `low_score`, `search_budget`).
- `quarry_rerank_total{result,cause}` counts optional reranking attempts: `reranked` for success and `fallback` for errors, invalid results or an expired `RERANK_TIMEOUT`. `cause` is empty for `reranked`; for `fallback` it is `status`, `invalid_response`, `incomplete`, `timeout`, `network` or `other`, and the warning carries it too, also when identifiers are redacted. Disabled reranking, empty candidate lists and queries canceled or timed out during reranking are not counted. Under `AUTHZ_MODE=service`, the warning has `http_status` when an HTTP rerank server answered outside 2xx.
- `quarry_citation_support_total{result}` counts answers with cited claims for the [citation verifier](#citation-verifier): `assessed` for a usable reply, even if every claim stays `unchecked`, `skipped` when no calibration profile qualifies and no request is sent, and `failed` otherwise. Answers with no claim to assess and queries that were canceled or reached `QUERY_TIMEOUT` are not counted.
- Each `failed` assessment writes one `citation verification failed` WARN line with a `reason`: `timeout` (`CITATION_SUPPORT_TIMEOUT` expired, also before the request was sent), `status` (any HTTP status but 200, given in `http_status`), `invalid` (unusable reply) or `unavailable` (no HTTP reply, for example a refused connection or an untrusted certificate). The answer is returned and its citations stay `unchecked`.
- `quarry_index_visibility_waits_total{result}` counts started visibility waits. `visible` means the sample was found. `writes_indexed` and `unknown` are LSN probe outcomes. `timeout` counts expired waits and interrupted worker shutdowns. A document whose [index visibility](api.md#get-documents) is `disabled` or `transactional` started no wait and is not counted. The `persist` stage duration includes the wait.
- `quarry_pgvector_search_total{strategy,status}` counts PostgreSQL vector searches by `strategy` (`exact`, `hnsw`, `probe`) and `status` (`ok`, `partial`, `timeout`, `canceled`, `error`). On `hnsw`, `partial` indicates fewer results than `topK`. Explicit caller cancellation is recorded as `canceled`. A PostgreSQL cancellation with an active caller is recorded according to the [query timeout policy](api.md#post-query).
- `quarry_word_search_total{status}` counts searches for the [words of chunks](development.md#words-of-stored-chunks-scriptswords). Only `ok` gives hits, and `no_match` took part without finding a chunk. Otherwise the vectors answer alone: `incomplete` (some chunks have no words), `too_broad` (more than 50,000 chunks or 20,000 documents match the conditions, or more than about 50,000 chunks hold the chosen words), `unspaced` (a question in a script without spaces between words), `timeout` (longer than 250 ms), `canceled` and `error`. Without `KEYWORD_SEARCH=on` it stays without a value.
- `quarry_hosted_vector_cleanups_total{result}` counts retired hosted vector revision sweep outcomes by `result` (`completed`, `deferred`, `unresolved`, `failed`, and `lease_lost`).

The `route` label holds the matched method and path pattern, or `unmatched` for requests with no matching pattern. All durations are in seconds. Histograms use boundaries 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60 and 120 seconds, plus the cumulative positive-infinity bucket. Counters and histograms describe the current process and reset on restart. Labels take values from fixed lists. One process has at most 18 series of `quarry_queries_total`, 20 of `quarry_model_calls_total` and 6 of `quarry_model_tokens_total`.

`QuarryIngestionStuck` in this example of Prometheus rules reports a queue that does not move: a job is unfinished for more than 30 minutes, and no job completed or failed in that time. A long queue that moves gives no alert. After a long stop of the service, it reports an old queue until the first job ends. While the database cannot be read, the age keeps its last value, so this rule does not report a database failure; `GET /readyz` does. Keep both times above `INGEST_JOB_TIMEOUT`, or one long document gives an alert.

```yaml
groups:
  - name: quarry
    rules:
      - alert: QuarryIngestionStuck
        expr: >-
          max(quarry_ingest_oldest_job_age_seconds) > 1800
          unless sum(increase(quarry_ingest_jobs_total{result=~"completed|failed"}[30m])) > 0
        for: 5m
      - alert: QuarryModelServerAway
        expr: >-
          sum by (purpose) (increase(quarry_model_calls_total{result=~"failed|timeout"}[5m])) > 0
          unless sum by (purpose) (increase(quarry_model_calls_total{result="completed"}[5m])) > 0
        for: 5m
      - alert: QuarryIngestionPaused
        expr: >-
          max(quarry_ingest_paused_servers) > 0
          and max(quarry_ingest_jobs_pending) > 0
        for: 5m
```

`QuarryIngestionPaused` reports that documents [wait for a server](architecture.md#documents-that-wait-for-a-server) for more than 5 minutes. It also covers the vector store, the text detection and a model server that answers 503, which the next rule does not count.

`QuarryModelServerAway` reports a model server that is away: for one `purpose`, calls failed or timed out for more than 5 minutes and none completed. Throttled and rejected calls are counted apart, so they give no alert. Only calls count: a server that is called less often than every 5 minutes gives none either, so with little traffic raise `[5m]` in both lines. While documents wait for the embedding server, ingestion calls it about every minute.

The `/readyz` and `/health` probes do not call model servers, so this rule is the check for them. Outside grants mode, the log line of a failed call names the cause: see the [troubleshooting table](deployment.md#troubleshooting).
