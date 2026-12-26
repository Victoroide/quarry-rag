# Quarry

[![CI](https://github.com/Victoroide/quarry-rag/actions/workflows/ci.yml/badge.svg)](https://github.com/Victoroide/quarry-rag/actions/workflows/ci.yml)
[![CodeQL](https://github.com/Victoroide/quarry-rag/actions/workflows/codeql.yml/badge.svg)](https://github.com/Victoroide/quarry-rag/actions/workflows/codeql.yml)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/Victoroide/quarry-rag/badge)](https://scorecard.dev/viewer/?uri=github.com/Victoroide/quarry-rag)
[![Go Version](https://img.shields.io/github/go-mod/go-version/Victoroide/quarry-rag)](go.mod)
[![License: MIT](https://img.shields.io/badge/license-MIT-green.svg)](LICENSE)
[![Go Reference](https://pkg.go.dev/badge/github.com/Victoroide/quarry-rag.svg)](https://pkg.go.dev/github.com/Victoroide/quarry-rag)
[![Release](https://img.shields.io/github/v/release/Victoroide/quarry-rag)](https://github.com/Victoroide/quarry-rag/releases/latest)

Quarry (`quarry-rag`) is a domain-agnostic retrieval-augmented generation (RAG) microservice written in Go. It provides HTTP endpoints for backend applications and distributed services to ingest textual documents (raw JSON or multipart files), generate vector embeddings, persist document metadata, and answer natural-language queries grounded in the indexed corpus.

## Quick Start

This starts Quarry with PostgreSQL and a model server of its own on one machine, so documents and questions stay there. It needs no Git, no Go and no build. Linux and macOS with bash or zsh are covered. Windows is not: inside WSL 2 the Linux steps may work, but nobody tried them.

You need:

- Docker with the Compose plugin: `docker compose version` must print a version, and your user must be allowed to run `docker`.
- `curl`, 6 GB of free memory, 15 GB of free disk and port 8081 free. On Linux the first start downloads about 6.5 GB: the Ollama image (3.5 GB, 8.6 GB on the disk) and two models (3.0 GB). On macOS it is only the models.

### Get the files

An empty directory is enough. The image holds the Compose file that fits its version, so name a version and not `latest`, which moves with each release.

```sh
mkdir quarry && cd quarry
image=ghcr.io/victoroide/quarry-rag:0.20.0
docker run --rm --entrypoint cat "$image" /usr/share/quarry-rag/docker-compose.local.yml > docker-compose.local.yml
```

This downloads the image (36 MB) and prints nothing. After an error the file is empty: the version does not exist or is too old to hold the file.

### Write the settings

**Warning:** This replaces `.env.local` and the database password in it. The stack has the same name in every directory, so an earlier one on this computer, also from a checkout, left a database with the old password. `docker volume ls -q -f name=quarry-local` prints nothing if there was none. Otherwise [delete the old stack](docs/deployment.md#stop-and-clean-up) and its documents first.

Stay in the same terminal. The commands write a random database password and service token, the image and the models into `.env.local`, which only you can read. They print no secret and leave none in the history of the shell:

```sh
hex() { head -c "$1" /dev/urandom | od -An -vtx1 | tr -d ' \n'; }
(umask 077; rm -f .env.local; printf 'QUARRY_POSTGRES_PASSWORD=%s\nQUARRY_SERVICE_TOKEN=%s\n' "$(hex 24)" "$(hex 32)" > .env.local)
printf 'QUARRY_IMAGE=%s\nQUARRY_FAKE_MODE=false\n' "${image:?is empty, name it again}" >> .env.local
printf 'QUARRY_OPENAI_CHAT_MODEL=qwen3:4b-instruct\nQUARRY_OPENAI_EMBEDDING_MODEL=qwen3-embedding:0.6b\nQUARRY_EMBEDDING_DIMENSIONS=1024\n' >> .env.local
export QUARRY_SERVICE_TOKEN="$(sed -n 's/^QUARRY_SERVICE_TOKEN=//p' .env.local)"
```

The last line sets the token for the `curl` commands. Run it before the start, because an exported value wins over `.env.local`.

### Start on Linux

The models run in a container, on the processor. The first line shortens the prompts, because reading the default of 4,000 excerpt tokens can take longer than the time limit of an answer without a graphics processor. The second starts the stack and waits until it is healthy:

```sh
printf 'QUARRY_OPENAI_BASE_URL=http://ollama:11434/v1\nQUARRY_SYNTHESIS_CONTEXT_TOKENS=2400\n' >> .env.local
docker compose -f docker-compose.local.yml --env-file .env.local --profile models up -d --wait
```

Compose prints each download, then one line for each container that ends with `Healthy`. The first start took 1 to 2 minutes on a hosted runner with a fast network (the images 34 to 46 seconds, the models 14 to 36, the start about 10), and a later start takes about 10 seconds. The models stay loaded, which takes about 5.4 GB of memory until you stop the stack.

### Start on macOS

A container on macOS cannot use the graphics processor, so Ollama runs on the host. Install Ollama 0.40.25 or later and quit its app if it runs. In a second terminal, start it with the window that the service needs, and leave it running:

```sh
OLLAMA_CONTEXT_LENGTH=8192 OLLAMA_KEEP_ALIVE=-1 ollama serve
```

In the first terminal, download the models and start the stack. Docker Desktop lets the stack reach Ollama on the host through its default address:

```sh
ollama pull qwen3-embedding:0.6b
ollama pull qwen3:4b-instruct
docker compose -f docker-compose.local.yml --env-file .env.local up -d --wait
```

On a Mac with an Intel processor Ollama uses no graphics processor. Run `printf 'QUARRY_SYNTHESIS_CONTEXT_TOKENS=2400\n' >> .env.local` before the start there, for the reason given for Linux.

### Check the setup

The service answers `/readyz` even when a model address is wrong, so ask every server one question. Each line says `ok`, `warning`, `FAILED` or `off`, and the command ends with `1` if one says `FAILED`:

```sh
docker compose -f docker-compose.local.yml --env-file .env.local exec app /app/server check
```

A healthy stack has no `FAILED` line. [Check the Setup](docs/deployment.md#check-the-setup) explains each line.

### Send a document and ask

The document stays `processing` while the service reads it; repeat the second command until `status` is `completed`. A working setup answers with a marker such as `[1]`, the chunk in `scored_chunks` and an entry in `citations`. On a runner with 4 processors the first answer came 22 seconds after the start returned, and a second one 6 to 11 seconds after that:

```sh
curl -X POST localhost:8081/ingest -H "X-Service-Token: $QUARRY_SERVICE_TOKEN" -H "Content-Type: application/json" -d '{"content": "The storage engine distributes records across replicated partitions for fault tolerance.", "doc_type": "technical_spec"}'
curl -s localhost:8081/documents -H "X-Service-Token: $QUARRY_SERVICE_TOKEN"
curl -X POST localhost:8081/query -H "X-Service-Token: $QUARRY_SERVICE_TOKEN" -H "Content-Type: application/json" -d '{"query": "How does the storage engine achieve fault tolerance?", "mode": "auto", "include_citations": true}'
```

### If something fails

- `up --wait` ends with `unhealthy` or `dependency failed to start`: run the same command with `logs app ollama-pull` in place of `up -d --wait` and read its end. Run the start command again after a failed download; a finished model is kept. [Troubleshooting](docs/deployment.md#troubleshooting) lists the causes.
- The line `chat` says `FAILED` with `does not know the model`: the model is not downloaded; see the same list.
- `port is already allocated` or `address already in use`: another container or program holds port 8081. Stop it, or add `QUARRY_SERVER_PORT=8082` to `.env.local` and use that port in the `curl` commands.
- `Cannot connect to the Docker daemon`: start Docker first. `permission denied` with the Docker socket: your user may not run `docker`.
- `logs app` shows `SQLSTATE 28P01`: the database is older than the password in `.env.local`. Run the Compose command with `down -v`, which deletes its documents, and start again.
- `curl` gets 401: the terminal holds another token. Run the `export` line of [Write the settings](#write-the-settings) again, then the start command.

### Later

After a restart of the computer the stack starts with Docker; on macOS also run `ollama serve` again as above. In a new terminal, go to the directory `quarry` and run the `export` line again before you use `curl`.

To stop the stack and keep the documents, run the start command with `down` in place of `up -d --wait`. With `down -v` it deletes every document and the models ([Stop and clean up](docs/deployment.md#stop-and-clean-up)). To upgrade, follow [Upgrade the local stack](docs/deployment.md#upgrade-the-local-stack); do not repeat the steps above, which make a new password. To try the API without a model server, see [Start in offline mode](docs/development.md#start-in-offline-mode).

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

- **Container image:** `docker pull ghcr.io/victoroide/quarry-rag:<version>`, where `<version>` is a release number such as `0.20.0`, for `linux/amd64` and `linux/arm64`. It also holds the files of the [local stack](#quick-start).
- **Release archives:** `quarry-server` for Linux and macOS, and `quarry-mcp` and `quarry-folder` for Linux, macOS and Windows, each for `amd64` and `arm64`. [Releases](docs/deployment.md#releases) describes checksum and provenance verification.
- **MCP server:** install `quarry-mcp` with `go install` or from a release archive; see [MCP Server](docs/mcp.md#build-and-install).
- **Folder program:** install `quarry-folder` with `go install` or from a release archive; see [Folder Synchronization](docs/folder.md#install).
- **From source:** `go build -o bin/server ./cmd/server` with the Go version in [go.mod](go.mod).

## Usage

The examples send the token of the Quick Start in `QUARRY_SERVICE_TOKEN`. [Send a document and ask](#send-a-document-and-ask) ingests a text and asks about it.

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

The question of the Quick Start sets `mode` to `auto`, which lets the service choose the search, and `include_citations` for the sources.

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
