# Quarry

[![CI](https://github.com/Victoroide/quarry-rag/actions/workflows/ci.yml/badge.svg)](https://github.com/Victoroide/quarry-rag/actions/workflows/ci.yml)
[![CodeQL](https://github.com/Victoroide/quarry-rag/actions/workflows/codeql.yml/badge.svg)](https://github.com/Victoroide/quarry-rag/actions/workflows/codeql.yml)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/Victoroide/quarry-rag/badge)](https://scorecard.dev/viewer/?uri=github.com/Victoroide/quarry-rag)
[![Go Version](https://img.shields.io/github/go-mod/go-version/Victoroide/quarry-rag)](go.mod)
[![License: MIT](https://img.shields.io/badge/license-MIT-green.svg)](LICENSE)
[![Go Reference](https://pkg.go.dev/badge/github.com/Victoroide/quarry-rag.svg)](https://pkg.go.dev/github.com/Victoroide/quarry-rag)
[![Release](https://img.shields.io/github/v/release/Victoroide/quarry-rag)](https://github.com/Victoroide/quarry-rag/releases/latest)

Quarry (`quarry-rag`) is a domain-agnostic retrieval-augmented generation (RAG) microservice written in Go. It provides HTTP endpoints for backend applications and distributed services to ingest textual documents (raw JSON or multipart files), generate vector embeddings, persist document metadata, and answer natural-language queries grounded in the indexed corpus.

## Features

- **Durable document ingestion**: Accepts text or PDF, DOCX, DOC, PPTX, XLSX, ODT, ODS, CSV, HTML pages, e-mail messages and UTF-8 or UTF-16 plain text uploads into PostgreSQL before responding, with content verification, atomic deduplication, parallel processing, leased retries and restart recovery.
- **Adaptive retrieval**: Evaluates query complexity and similarity signals to route between LOCAL and GLOBAL vector search using the configured backend. With PostgreSQL vectors, a [word search](docs/configuration.md#word-search) can also find codes, names and numbers.
- **Optional reranking**: [Reranking](docs/api.md#post-query) through Bedrock or a compatible HTTP endpoint orders retrieved evidence before synthesis context selection.
- **Tenant and document filtering**: Supports metadata filtering by document type and query-time document ID allowlists enforced before synthesis.
- **Grounded synthesis**: Generates answers in the language of the incoming question using Bedrock or OpenAI-compatible chat models when evidence is available; see the [query API](docs/api.md#post-query) for empty results.
- **Offline development mode**: Runs fully offline with deterministic in-memory vector storage and mock model providers via `GO_RAG_FAKE_MODE`.
- **Service authentication**: Restricts operational and query routes with constant-time `X-Service-Token` verification.
- **Tracing**: optional OpenTelemetry export over OTLP/HTTP, including LangSmith, for requests, pipeline stages, model calls and storage operations.
- **MCP server**: exposes ingestion, queries and document management to MCP clients, over stdio with `quarry-mcp` or through an optional [HTTP endpoint](docs/mcp.md#http-endpoint) of the service.

## Architecture Overview

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/diagrams/system-architecture-dark.svg">
  <img alt="Quarry service architecture. The Go client and local stdio MCP server call the HTTP API. An optional MCP endpoint serves POST /mcp on a listener of its own and sends each tool call through the HTTP router with the credentials of its caller. Public probes serve GET /health, GET /livez and GET /readyz. Token-protected routes serve ingestion, queries and document operations, and the router also serves the token-protected GET /deletion-mode, which reads the deletion mode recorded in PostgreSQL. Ingestion normally extracts binary uploads in a sandbox, decodes text uploads in process, optionally saves originals in S3, and accepts documents and durable jobs in PostgreSQL. The ingestion processor claims a job, chunks text, embeds with Bedrock Titan V2, persists vectors in Pinecone, then completes the job and saves chunks in PostgreSQL. Queries decompose, route LOCAL or GLOBAL with Bedrock embeddings, retrieve scoped visible evidence from Pinecone, and synthesize with Bedrock Converse. A representative ingestion span flows through OpenTelemetry to optional OTLP and LangSmith exporters. Document handlers serve GET /documents, POST /documents/search, GET /documents/{doc_id}, GET /documents/{doc_id}/file, GET /documents/{doc_id}/text, PATCH /documents/{doc_id} and DELETE /documents/{doc_id}. Opt-in fixture handlers accept, inspect and delete receipt-qualified documents." src="docs/diagrams/system-architecture-light.svg">
</picture>

## Requirements

- Go at the version in [go.mod](go.mod) to build from source; the badge shows it, and [CONTRIBUTING.md](CONTRIBUTING.md) lists the tool versions.
- Docker for the full test suite and image builds.
- See the [deployment prerequisite matrix](docs/deployment.md#required-external-services) for database, vector store, provider and optional service requirements.

## Installation

- **Container image:** `docker pull ghcr.io/victoroide/quarry-rag:<version>`, where `<version>` is a release number such as `0.20.0`, for `linux/amd64` and `linux/arm64`.
- **Release archives:** `quarry-server` for Linux and macOS, and `quarry-mcp` and `quarry-folder` for Linux, macOS and Windows, each for `amd64` and `arm64`. [Releases](docs/deployment.md#releases) describes checksum and provenance verification.
- **MCP server:** install `quarry-mcp` with `go install` or from a release archive; see [MCP Server](docs/mcp.md#build-and-install).
- **Folder program:** install `quarry-folder` with `go install` or from a release archive; see [Folder Synchronization](docs/folder.md#install).
- **From source:** `go build -o bin/server ./cmd/server` with the Go version in [go.mod](go.mod).

## Quick Start

### Offline Fake Mode

Follow the offline entry in the [deployment prerequisites](docs/deployment.md#required-external-services). See [offline mode internals](docs/development.md#offline-fake-mode-internals) for the local components.

1. Start a local PostgreSQL instance:

```sh
docker run --detach --name rag-dev-db \
  --env POSTGRES_DB=rag \
  --env POSTGRES_USER=rag \
  --env POSTGRES_PASSWORD=rag \
  --publish 127.0.0.1:5432:5432 \
  postgres:16.13-alpine3.23
```

2. Run the service from the root of the source code:

```sh
export GO_RAG_FAKE_MODE=true
export DATABASE_URL="host=127.0.0.1 port=5432 user=rag password=rag dbname=rag sslmode=disable"
export SERVICE_TOKEN="dev-token"
export SERVER_HOST=127.0.0.1
go run ./cmd/server
```

Without the source code, replace the last line with these two:

```sh
GOBIN="$PWD" go install github.com/Victoroide/quarry-rag/cmd/server@latest
./server
```

3. In another terminal, set the token that the examples below send, and check readiness:

```sh
export QUARRY_SERVICE_TOKEN=dev-token
curl localhost:8081/readyz
```

The response is `{"status":"ready"}`.

### Docker Execution

To run the service with PostgreSQL and pgvector on your machine, create `.env.local` with two generated secrets. Use hexadecimal values because the password becomes part of the database connection address. The `umask` keeps the file readable only by you:

```sh
(umask 077; printf 'QUARRY_POSTGRES_PASSWORD=%s\nQUARRY_SERVICE_TOKEN=%s\n' "$(openssl rand -hex 24)" "$(openssl rand -hex 32)" > .env.local)
```

The examples below send the token from `QUARRY_SERVICE_TOKEN` in your shell. A value exported in the shell wins over `.env.local`, so set it from the file before you start the stack:

```sh
export QUARRY_SERVICE_TOKEN="$(sed -n 's/^QUARRY_SERVICE_TOKEN=//p' .env.local)"
```

Start the stack and wait until it is ready. The service listens only on `127.0.0.1:8081` and the database publishes no port:

```sh
docker compose -f docker-compose.local.yml --env-file .env.local up --build -d --wait
```

Then check the setup. The command asks every server that the settings name one small question and prints one line for each; it ends with `1` if a line says `FAILED`. In offline mode its first line says that answers and search results mean nothing:

```sh
docker compose -f docker-compose.local.yml --env-file .env.local exec app /app/server check
```

If the service does not start, replace `exec app /app/server check` with `run --rm app check`. See [Check the Setup](docs/deployment.md#check-the-setup) for what each line asks.

Only variables that start with `QUARRY_` configure this stack, so variables exported in your shell for other tools have no effect. Every [setting of the service](docs/configuration.md#environment-variables) is read under its name with that prefix, for example `QUARRY_QUERY_TIMEOUT` for `QUERY_TIMEOUT`; see [Local Compose stack](docs/deployment.md#local-compose-stack).

Offline mode is the default. It checks the installation and gives sample answers, but it keeps vectors in memory, so after a restart documents still show as completed while queries find nothing.

To use an OpenAI-compatible model server on the host, first remove the volume with `docker compose -f docker-compose.local.yml --env-file .env.local down -v`. This deletes every document in the stack. Then set `QUARRY_FAKE_MODE=false`, `QUARRY_OPENAI_CHAT_MODEL`, `QUARRY_OPENAI_EMBEDDING_MODEL` and `QUARRY_EMBEDDING_DIMENSIONS` in `.env.local`, and optionally `QUARRY_OPENAI_BASE_URL` and `QUARRY_OPENAI_API_KEY`. Both model names are required when offline mode is off.

If the service does not become healthy, or you change the database password later, see [Local Compose stack](docs/deployment.md#local-compose-stack).

For a complete setup with chat and embeddings on this machine, see [Local Model Server](docs/deployment.md#local-model-server). On Linux the stack can start the model server too, and `QUARRY_IMAGE` runs a published image without compiling; see [Run a published image](docs/deployment.md#run-a-published-image).

To run only the application container against an existing database and external services, copy `.env.example` to `.env`, set the required variables from the [deployment prerequisite matrix](docs/deployment.md#required-external-services) and a [service token](docs/configuration.md#environment-variables), and run `docker compose up --build -d`. The container publishes the port that `SERVER_PORT` names, 8081 when it is empty. For a file that a setting names, such as a routing profile, see [Files that Settings Name](docs/deployment.md#files-that-settings-name).

## Usage

### Ingest a Document

```sh
curl -X POST localhost:8081/ingest \
  -H "X-Service-Token: $QUARRY_SERVICE_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "content": "The storage engine distributes records across replicated partitions for fault tolerance.",
    "doc_type": "technical_spec"
  }'
```

### Ingest a File or a Folder

Send a file as a multipart form. This one is an Excel workbook:

```sh
curl -X POST localhost:8081/ingest \
  -H "X-Service-Token: $QUARRY_SERVICE_TOKEN" \
  -F "file=@prices.xlsx" \
  -F "doc_type=price_list"
```

An e-mail message works the same way, with `-F "file=@offer.eml"`. The [accepted files](docs/api.md#variant-b-multipart-form-upload) also include PDF, DOCX, DOC, PPTX, ODT, ODS, CSV, TSV, HTML and text. A workbook is read as [tables](docs/api.md#excel-workbooks), sheet by sheet. A message is stored as its headers and text, and the response lists its [attached files](docs/api.md#e-mail-messages), which are not read. To keep a whole folder in step with the service, use [`quarry-folder`](docs/folder.md#first-run).

A file that the service refuses returns 413, 415 or 422 with the reason, and nothing is stored. Examples are an unknown type, an RTF, PostScript or `.xls` file, a text that is not UTF-8, and an encrypted file. The [error codes](docs/api.md#variant-b-multipart-form-upload) list them all. A file that is accepted and then fails, such as a table that becomes too many chunks, stays as a document with `status` `failed` and a `last_error`, as shown next.

### Check Ingestion Status

Replace `<document_id>` with the identifier returned by ingestion:

```sh
curl "localhost:8081/documents/<document_id>" -H "X-Service-Token: $QUARRY_SERVICE_TOKEN"
```

Ingestion is asynchronous: query after `status` changes from `processing` to `completed`; failed documents report `last_error`. While the model server cannot be reached, a document stays `processing`, and the log names the cause.

### Query the Corpus

```sh
curl -X POST localhost:8081/query \
  -H "X-Service-Token: $QUARRY_SERVICE_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "query": "How does the storage engine achieve fault tolerance?",
    "mode": "auto"
  }'
```

In offline mode the vectors are a hash of the text, so the order of the results means nothing unless the query repeats a passage exactly. Relevant results need a model server.

For incremental answers, see [streamed query answers](docs/api.md#streamed-query-answers).

## Configuration

The service reads configuration only from environment variables. [Configuration](docs/configuration.md) lists every variable with its default and bounds, and [.env.example](.env.example) is a starting point for Docker Compose.

## Operations

`GET /livez` and `GET /readyz` serve liveness and readiness probes, and `GET /health` reports dependency status. Setting `METRICS_ADDR` starts a separate Prometheus-format metrics listener. Logs are JSON on stderr and carry each request's `X-Request-ID`. [Deployment](docs/deployment.md) covers logging, probes, metrics, shutdown and token rotation, and [Tracing](docs/deployment.md#tracing) covers optional trace export, including LangSmith, sampling and content capture. [Upgrades and Going Back](docs/deployment.md#upgrades-and-going-back) gives the order of an upgrade and says when an older version can run again.

## Limitations

- **Request and extraction limits.** Oversized bodies return 413 and extraction-limit failures return 422; see [POST /ingest](docs/api.md#post-ingest), [POST /query](docs/api.md#post-query) and [extraction boundaries](docs/architecture.md#extraction-boundaries).
- **Scanned PDF pages need optional OCR.** Unless [`OCR_PROVIDER`](docs/configuration.md#environment-variables) names Amazon Textract or an Apache Tika server, image-only PDFs return 422 with `no_text`. The [local stack](docs/deployment.md#tika-in-the-local-stack) can include Tika. See [image-only](docs/api.md#image-only-pdf-ocr) and [mixed PDF OCR](docs/api.md#mixed-pdf-ocr).
- **PDF layout fidelity depends on the mode.** Plain extraction (`PDF_LAYOUT_MODE=plain`) does not reconstruct table structure or guarantee reading order; enable [PDF layout analysis](docs/api.md#pdf-layout-analysis) (`PDF_LAYOUT_MODE=textract`) when layout matters.
- **Encrypted DOCX, DOC, PPTX, XLSX, ODT and ODS files, encrypted messages and Word 6/95 binaries are unsupported.** All return 422 (`encrypted` or `unsupported_version`), and the API accepts no decryption password; convert them before uploading ([Word binary extraction](docs/api.md#word-binary-extraction)).
- **Hosted-index documents can take a moment to become searchable.** Completion waits up to [`INDEX_VISIBILITY_TIMEOUT`](docs/configuration.md#environment-variables) and completes anyway on timeout, while PostgreSQL vectors have no delay. Deleted documents are excluded immediately ([POST /ingest](docs/api.md#post-ingest), [DELETE /documents/{doc_id}](docs/api.md#delete-documentsdoc_id)).
- **Ingestion processing is at least once.** Expired leases can repeat an attempt, and because PostgreSQL and the hosted index do not share a transaction, a crash between external writes and cleanup can leave orphaned vectors that answers exclude. The PostgreSQL vector store writes vectors in the completion transaction and cascades document deletion, so it leaves none; see [worker queue mechanics](docs/architecture.md#worker-queue-mechanics) and [orphan reconciliation](docs/development.md#orphan-reconciliation-scriptsreconcile).
- **Retrieved text can still steer answers.** Excerpt markers, sanitization, synthesis instructions and optional Bedrock Guardrails ([`BEDROCK_GUARDRAIL_ID`](docs/configuration.md#environment-variables)) reduce prompt injection, but hostile text in authorized documents can still influence answers ([Query Stages](docs/architecture.md#query-stages)).
- **Token counts are estimated by default.** Chunk estimates and the 30,000-byte cap bound input size; configure an [embedding input profile](docs/configuration.md#embedding-input-profiles) for model-specific limits.
- **Synthesis uses a bounded part of the evidence.** Excerpts fill the [`SYNTHESIS_CONTEXT_TOKENS`](docs/configuration.md#excerpt-tokens) budget in the order set by [`SYNTHESIS_CONTEXT_POLICY`](docs/configuration.md#environment-variables), and chunks below the relative score floor are skipped. Unselected chunks omit `excerpt` and cut excerpts set `truncated` ([Query Stages](docs/architecture.md#query-stages), [scored chunks](docs/api.md#scored-chunks)).
- **Citation checks.** Requested citations report lexical overlap with synthesis excerpts and [numbers that an excerpt does not contain](docs/api.md#unmatched-numbers); deployments can enable [calibrated semantic assessment](docs/api.md#citation-support).
- **Individual-user authorization belongs to the caller in service mode.** Service credentials authenticate trusted applications, which must supply each user's `allowed_document_ids`; [`REQUIRE_DOCUMENT_ALLOWLIST`](docs/configuration.md#environment-variables) can require that field, but the service does not determine which documents a user may read. For per-subject access control, see [authentication](docs/api.md#authentication) and the [grant catalog](docs/grant-catalog.md).
- **Content deduplication can reveal that identical content exists within a collection.** A collection-mode upload without `document_id` can return the ID of a stored document with the same content in that collection, unless the document was accepted with `INGEST_CONTENT_DEDUP=off`; see [document identity](docs/api.md#document-identity).
- **Concurrency limits apply per replica.** Query admission, embedding and extraction limits are process-local; see [Deployment](docs/deployment.md#concurrency-limits).
- **No-evidence answers are fixed messages.** See [POST /query](docs/api.md#post-query) for language selection and the [translation catalog](docs/configuration.md#no-evidence-translation-catalog) for custom translations.
- **Document allowlists have size limits.** [`MAX_ALLOWED_DOCUMENT_IDS`](docs/configuration.md#environment-variables) and the query body limit bound inline allowlists; use `collection` or, under `AUTHZ_MODE=grants`, an operator-created [document set](docs/api.md#document-sets) (up to 100,000 documents).
- **Offline mode does not measure hosted behavior.** Its vector writes are immediately consistent and its answer generator echoes prompt context. It exercises contracts and storage limits, while answer quality and hosted-index latency require external-service testing ([offline mode internals](docs/development.md#offline-fake-mode-internals)).

## Documentation

| Document | Description |
|---|---|
| [Architecture](docs/architecture.md) | Package organization, sequence diagrams, database entity-relationship model, and runtime lifecycles |
| [API Reference](docs/api.md) | Route definitions, authentication headers, request and response structures, and HTTP status codes |
| [OpenAPI Description](docs/openapi.yaml) | Machine-readable HTTP API contract |
| [MCP Server](docs/mcp.md) | Local stdio command, HTTP endpoint, client setup, tools and Go client package |
| [Folder Synchronization](docs/folder.md) | Local command that keeps the documents of a folder in step with its files, and copies a collection into another installation |
| [Configuration](docs/configuration.md) | Environment variables, validation constraints, default parameters, and database schema migrations |
| [Deployment](docs/deployment.md) | Container image build, non-root user execution, external service requirements, and token rotation |
| [Backup and Restore](docs/backup-restore.md) | What to save, how to restore it, what is lost, and how to practise the restore safely |
| [Development](docs/development.md) | Repository directory structure, unit and integration test suites, continuous integration workflows, operational scripts, and fake mode mechanics |

## Contributing

Read [CONTRIBUTING.md](CONTRIBUTING.md) and [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md) before opening a pull request.

With the prerequisites listed in CONTRIBUTING.md available, run the full host checks and build:

```sh
make ci
```

`make test` runs the full race suite and needs a Docker daemon for isolated database tests. The Docker `test` stage runs the short suite without a daemon. Delete explicit documents with `make cleanup IDS="<uuid> <uuid>"`.

## Security

Report vulnerabilities privately as described in [SECURITY.md](SECURITY.md), which also states the deployment boundaries the service relies on.

## License

[MIT](LICENSE)
