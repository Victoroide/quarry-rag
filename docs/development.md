# Development

See [CONTRIBUTING.md](../CONTRIBUTING.md) for environment setup, commits and pull requests, and [SECURITY.md](../SECURITY.md) for vulnerability reporting.

---

## Repository Layout

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="diagrams/repository-layout-dark.svg">
  <img alt="Repository layout, from the directory listing to depth three. client/ Go client for the HTTP API. cmd/ Executable entry points. cmd/quarry-folder/ Folder synchronization. cmd/quarry-mcp/ Local MCP server over stdio. cmd/server/ Wiring, shutdown and the setup check. docs/ Service documentation. docs/diagrams/ Architecture, schema and layout. docs/diagrams/src/ Diagram placement sources. internal/ Private service packages. internal/api/ HTTP router. internal/api/handler/ Request handlers. internal/api/middleware/ Authentication, logs and metrics. internal/awsconf/ AWS credentials and retry policy. internal/chunker/ Text windows and fingerprints. internal/citationsupport/ Citation verifier. internal/cleanup/ Document deletion across stores. internal/config/ Configuration and validation. internal/credential/ Token files and JWT parsing. internal/domain/ Shared types and interfaces. internal/embedder/ Titan V2 and offline embeddings. internal/embeddinginput/ Model input profiles. internal/evaluation/ Versioned corpus and evidence labels. internal/extractor/ File parsing and process isolation. internal/httppool/ Reuse of outgoing connections. internal/llm/ Answer routing and Converse. internal/logctx/ Request log attributes. internal/mcphttp/ MCP tools over HTTP. internal/mcptools/ Shared MCP tool definitions. internal/metrics/ Prometheus text metrics. internal/ocr/ Asynchronous PDF text detection. internal/outage/ Errors of a server that is away. internal/pipeline/ Ingestion and query stages. internal/retriever/ LOCAL and GLOBAL retrieval. internal/store/ Storage adapters. internal/store/memory/ Offline vector index. internal/store/pinecone/ Hosted vector index. internal/store/postgres/ Documents, chunks and durable jobs. internal/store/s3/ Original files and signed downloads. internal/subjectauth/ Delegated access token verification. internal/testutil/ Test support. internal/testutil/conncount/ Connection-counting server. internal/testutil/docxtest/ Word package fixtures. internal/testutil/grantse2e/ Grants integration fixtures. internal/testutil/pgtest/ Disposable test databases. internal/testutil/pineconetest/ Pinecone test transport. internal/testutil/rulestest/ Extraction rule digests. internal/textutil/ Unicode normalization. internal/tracing/ OpenTelemetry export and span helpers. internal/wordprocessingml/ Word schema identifiers. internal/worker/ Leased ingestion and retry handling. scripts/ Operational commands. scripts/citationsupport/ Calibration. scripts/cleanup/ Delete selected documents. scripts/document-sets/ Create subject-bound sets. scripts/evidenceeval/ Scoped evidence and visibility checks. scripts/fuzz/ Discover and exercise Go fuzz targets. scripts/grant-catalog/ Import tenant grants. scripts/langeval/ Answer language and latency checks. scripts/postgres-durability/ Writer journal checks. scripts/reconcile/ Find and remove orphan vectors. scripts/recut/ Cut stored documents again. scripts/reindex/ Stage and verify vector generations. scripts/simulate/ Exercise the service API. scripts/words/ Store the words of chunks. test/ Service test suites. test/integration/ Database and API integration. test/smoke/ Opt-in live service checks. test/unit/ Package behavior checks. tools/ Repository tools. tools/diagrams/ Vector image sources and checks. tools/diagrams/fonts/ Bundled typefaces and license. tools/imagecheck/ Runtime image and license verification. The highlight follows cmd/server, internal/api, internal/pipeline, internal/retriever, internal/llm and internal/store." src="diagrams/repository-layout-light.svg">
</picture>

The tree lists directories with tracked files through depth three and omits `.git`, `.github`, `vendor` and `testdata`. The highlight traces the request path through the entry point, API, pipeline, retrieval, synthesis and storage packages.

Regenerate and check the diagrams after changing routes, schema or tracked directories:

```sh
make diagrams
make diagrams-check
```

Placement files live under `docs/diagrams/src/`, with content and validation in `tools/diagrams/`. Each placement file holds one JSON object with unique member names at every level, and the generator rejects unknown fields. Checks verify source drift, geometry, text, contrast and reproducible output. Outlined images respect the reader's reduced-motion preference.

---

## Test Suites

Host targets mirror the full validation path:

```sh
make vet
make lint
make test
make ci
```

`make ci` runs vet, lint, the full race suite and the diagram check in order, then builds the runtime image. `docker build --target test .` runs the root module's short suite with race detection as root on Alpine, without a nested Docker daemon, and `docker build --target lint .` runs vet and lint there.

### Command Guard Rules

Every vet, lint, race-suite and vulnerability-scan command in the Makefile, the CI workflow and the Dockerfile, and the package builds in the CI and CodeQL workflows, name each root-module package that `./...` skips (directories beginning with `.` or `_`), such as `.github/scripts/testreport`, and a unit test fails when one is missing.

The same rule covers every command block and checklist item in the checks of `CONTRIBUTING.md`, the pull request template, and every module-wide command quoted under Test Suites in this guide:

- Accepted forms include `shell` and `zsh` blocks and plain items nested under a checklist item. Refused forms are `console` blocks, indented code blocks, HTML `pre` blocks, code blocks inside block quotes, unclosed HTML comments (missing `-->`) and unclosed HTML tags.
- The guard follows `make` targets through their recipes, requires `-race -count=1` on quoted `go test`, and sees through `time`, `env`, `nice`, `command`, `exec` and subshells.
- It refuses any gate command or `make` call backgrounded with `&`, including inside a brace group, subshell, `if`, loop or `case` that `&` backgrounds.
- It refuses `make` calls that run no recipe (such as `make -n`), mark a file old or new (`-o`, `-W` or their long forms), request over 1,024 jobs, read makefile text (`--eval`, `-E`, `--temp-stdin`), or pass options or values GNU make rejects (such as `make --q` or `make -j0`).
- It refuses `make` calls that set a make control variable (for options, makefiles, shell or recursive `make`, such as `MAKEFLAGS=-n make vet` or `make SHELL=/bin/true vet`) on its own command line or environment, or through the Makefile, a recipe, a workflow step, `read`, `printf -v`, `getopts`, `for`, `${NAME:=value}` or `${!NAME:=value}`. A `SHELL`, `.SHELLFLAGS` or shell input assigned by the Makefile counts as a shell setting instead (the shell inputs are listed under [Module resolution and exclusions](#module-resolution-and-exclusions)).
- It refuses commands that run unread code beforehand: `eval`, `source`, `.`, a nameref, an `alias`, a `mapfile` callback or a `trap` on any condition other than `EXIT`.

#### Module resolution and exclusions

Nested modules (such as `tools/diagrams`) follow the same rule for CodeQL builds and CI vet, lint, test and vulnerability-scan commands, resolved through a step's working directory, `cd` or `go -C`. Root-module commands in the Makefile and Dockerfile resolve from the repository root per recipe line and from the stage's `WORKDIR` per `RUN`, after any `ONBUILD` instructions from the stage's `FROM`.

A command counts for no module when any of these apply:

- It runs in a workflow step without a `shell` on a runner other than Ubuntu or macOS, or runs in the background with `&`.
- It follows a command in the same run step that writes `$GITHUB_ENV` other than with `echo` and a literal name.
- Its job container `options` contain an expression, name an env file, or quote part of an option or variable name, because resulting variables are unknown.
- Its shell may run other code first, run nothing, or alter relative `cd`. This holds when `BASH_ENV`, `SHELLOPTS`, `BASHOPTS`, `CDPATH` or a `BASH_FUNC_` function is set. It also holds when its workflow `shell`, Dockerfile `SHELL` or make `.SHELLFLAGS` passes options before its script other than `-e`, `-u`, `-x`, `-v`, `-o` with `errexit`, `nounset`, `xtrace`, `verbose` or `pipefail` (alone or combined, after `-` or `+`), `--noprofile` and `--norc`.

The host suite checks that the Docker build context includes Go test files and repository files referenced by literal paths. Add a `.dockerignore` exception when a test needs another file from `docs/`.

### 1. Unit Tests

Unit tests cover domain logic, parsing, HTTP behavior and pipeline stages using local implementations. They live beside the packages under `internal/` as well as in `test/unit/`. The short suite runs them:

```sh
go test -short -race -count=1 ./... ./.github/scripts/testreport
```

- `internal/api/handler` tests use `awaitSignal` to wait for asynchronous events up to the test deadline; the stream disconnect fixture waits for provider readiness before canceling the client.
- Queue and health probe concurrency checks and the Pinecone attempt-deadline visibility check use `testing/synctest` so timers do not depend on runner speed; the visibility check uses an in-memory transport.
- The queue query among a million finished jobs is judged by its plan in PostgreSQL, not by its time, which depends on the runner.
- Tests replacing the default logger must use `testutil.SetDefaultLogger` or `testutil.RestoreDefaultLogger` (which also restore `log`'s writer and flags) and must not run in parallel with logging tests.
- A unit test rejects direct swaps, including through a `log.Default()` value stored in a variable, struct field or function result anywhere in the same package, in test files and in the non-test files of test helper packages (the subpackages of `internal/testutil`, `test/`, and any file that imports `testing`).
- Packages that call `config.Load` or read or set `OTEL_` or `LANGSMITH_` variables must call `testutil.ClearTelemetryEnv` from `TestMain`, enforced by a unit test. It removes inherited `OTEL_` and `LANGSMITH_` variables, because configuration loading validates them and a container image build exports some of them to every step. Tests that exercise the variables set them with `t.Setenv`.

Scope of unit tests:

- **Chat token counting (`internal/llm/chat_pretokenization_test.go`)**: Compares `cl100k_base` and `o200k_base` split boundaries and per-piece counts against a corpus recorded from tiktoken 0.14.0 (`internal/llm/testdata/chat_pretokenization.json`, regenerated with `internal/llm/testdata/chat_pretokenization.py` when the reference version changes).
- **Chunker**: Checks word window boundaries, token estimates, HTML sanitization and SHA-256 fingerprints; `bounds_test.go` verifies clamping per raw window and aggregate bytes and chunk counts per effective window and text family.
- **Extractor (`test/unit/extractor_test.go`, `internal/extractor/*_test.go`, `internal/api/handler/ingest_detect_test.go`)**: Covers synthetic PDF, DOCX, PPTX, XLSX, EML, ODT, ODS and plain text, content detection, extension mismatches, stable extraction error codes, decoded-text and XML limits, parser isolation and cancellation.
- **DOC (`internal/extractor/doc*_test.go`, `internal/extractor/word_*_test.go`)**: Covers Word 97–2003 piece tables, Windows-1252 and UTF-16 text, nested field codes, content controls, symbols, superscripts, subscripts, tracked deletions, hidden text, corrupt structures, encrypted and older files, and decoded-text limits.
- **Fake Mode (`fakemode_test.go`)**: Checks deterministic in-memory vector storage, mock embeddings and fake converser outputs.
- **Named Entities (`named_entity_test.go`)**: Tests proper noun phrase extraction, stop-word filtering and Unicode capitalization.
- **Retriever (`test/unit/retriever_test.go`, `internal/retriever/retriever_test.go`, `internal/pipeline/local_test.go`)**: Covers scoped retrieval, document selection, similarity thresholds, the LOCAL top-up rule and result order at small and default limits.
- **Router (`router_test.go`)**: Checks model selection across task types, context token thresholds and synthesis modes.

### 2. Integration Tests

Integration tests verify database persistence, transactional rollbacks, schema migrations and pipeline execution using empty databases from `internal/testutil/pgtest`:

```sh
go test -race -count=1 ./test/integration/...
go test -race -count=1 ./internal/store/postgres/...
```

Database-backed tests skip under `go test -short` even with shared services configured. `pgtest.Start` and `pgtest.StartVector` enforce this skip, so tests request their database before other setup instead of checking `testing.Short()`. CI runs the full suite.

By default, each fixture starts a disposable Testcontainers container and requires Docker. By default, Testcontainers' cleanup container exits after a test process has had no database container for ten seconds. `internal/testutil/pgtest` assigns each test process its own cleanup container unless `TESTCONTAINERS_SESSION_ID` is set, so concurrent packages cannot end each other's. It also waits up to one minute for Docker to finish removing an exited cleanup container and starts the database again, so a test that begins during the removal does not fail.

The offline query test ingests through HTTP, polls status until completion, and verifies cited evidence and document restrictions through the router.

#### Shared test databases

To reuse running services instead of Testcontainers, set both `QUARRY_TEST_POSTGRES_ADMIN_DSN` (ordinary PostgreSQL 16) and `QUARRY_TEST_PGVECTOR_ADMIN_DSN` (PostgreSQL with the `vector` extension and `es_ES.utf8` locale) to superuser PostgreSQL URLs:

- Each URL must give a host and administrator (in user info or the `user` query parameter). Maintenance database defaults to `postgres` (override via path, `dbname` or `database`), and a single host defaults to port `5432`.
- Setting only one variable, an invalid URL or an unreachable service fails the test; only these two settings supply administrator addresses.
- Each test receives a fresh empty database cloned from `template0` with a random name, dropped on test exit even after setup failure along with any `pgtest.Sibling`, `pgtest.SiblingLatin1` and `pgtest.Role` objects. Surviving connections are closed by the drop.
- Tests touching cluster-wide state take role names from `pgtest.Role` and scope lock observations to their own database; the advisory-lock count probe counts a fixture-local holder and excludes sibling databases holding the same key.

#### Parallel runs and sharding

Selected PostgreSQL store tests call `parallelDatabaseTest` before creating fixtures, enabling parallel scheduling when both shared addresses are set and `QUARRY_TEST_SHARED_DB_PARALLEL=1`. Use it only for tests with fixture-scoped databases, roles and lock or activity observations.

Locally, pick an explicit `-parallel` that fits the smaller server's capacity after budgeting for concurrent packages, fixture setup/cleanup, connection pools and extra sessions (combining both addresses if they share one server). For two concurrent tests with both addresses set:

```sh
QUARRY_TEST_SHARED_DB_PARALLEL=1 go test -race -count=1 -parallel=2 ./internal/store/postgres/...
```

`QUARRY_TEST_POSTGRES_STORE_SHARD=<index>/<count>` runs one of `count` disjoint shards chosen by hashing top-level test names, matching CI race jobs. Runs specifying `-run`, `-skip`, `-list`, `-bench` or `-fuzz` keep their own selection so subprocess `-run` invocations reach their target. Values outside `1/1` to `999/999` or with `<index>` above `<count>` exit with status `2` before any test runs. To reproduce the second CI shard of the store tests:

```sh
QUARRY_TEST_SHARED_DB_PARALLEL=1 QUARRY_TEST_POSTGRES_STORE_SHARD=2/4 go test -race -count=1 -parallel=2 ./internal/store/postgres/...
```

#### Grants-mode router and MCP integration

Router tests exercise real PostgreSQL roles, grant imports, token verification, ingestion workers and two connection pools, with pgvector for local embeddings, a local Pinecone data plane applying metadata filters before ranking, and deterministic local model and S3 fixtures. MCP tests start the stdio server in a subprocess against the same fixture:

```sh
go test -race -count=1 ./internal/api -run "^TestGrants(Postgres|Pinecone)"
go test -race -count=1 ./cmd/quarry-mcp -run "^TestMCPStdioGrantsThroughPostgres$"
```

### pgvector document-set recall

This opt-in evaluation uses precomputed embeddings on an empty, isolated pgvector test database with no external provider calls. Allow up to three hours, several gigabytes of scratch storage, and database memory for a serial index build with a 1 GiB maintenance budget. Use a disposable fixture or the shared test services; the fixture owner loads data and builds indexes while a restricted serving role runs comparisons.

#### Prepare the reference inputs

1. Resolve the reference rows of Qdrant-FineWeb-10B v1.1 (catalog ID `Qdrant/FineWeb-10B`, ODC-BY-1.0, published by Qdrant) at revision `3aea0b8d5f98741e343d07f067ce0f49dca1ccd2`:
   - Fetch the dataset at that revision and resolve the Parquet files under `data/`.
   - Sort the paths lexicographically, starting with `data/00/train-part0__0047.parquet`.
   - Read the rows in physical row order and project only `id` and `dense_embedding`.
   - Keep the first occurrence of each ID.
2. Take the first 200,000 distinct rows as the corpus and the next 32 as the held-out query file, preserving component values and order. Use the first held-out row to select correlated document sets and the remaining 31 document-shaped queries to measure them.
3. Write both files as UTF-8 JSON Lines using one LF or CRLF between objects, lines at most 128 KiB, and (for byte-for-byte repetition) the stated field order, compact JSON with Unicode preserved and a final LF:
   - Header object (same in both files): `version` (`1`), `source` (`Qdrant-FineWeb-10B`), `source_revision` (the full revision above), `encoder` (`Alibaba-NLP/gte-multilingual-base`) and `dimensions` (`768`).
   - Subsequent objects: only `key` (1–256 UTF-8 bytes) and `embedding` (768 finite float32 numbers). Each squared norm must be between 768 times the smallest normal float32 and one quarter of the largest float32, inclusive, keeping pgvector's float32 cosine accumulators in range without altering components.
4. Store both JSONL files in trusted local directories outside the checkout as readable regular files, and record dataset attribution, revision, source shard paths, export settings and each JSONL file's SHA-256 digest alongside the report.
   - Where supported, the loader pins the parent directory and follows only relative symlinks staying within it.
   - On Unix, it rejects a substituted named pipe (FIFO) without waiting for a writer; filesystem calls and regular-file reads remain subject to ordinary OS I/O.

#### Run the evaluation

```sh
QUARRY_DOCUMENT_SET_RECALL=1 \
QUARRY_DOCUMENT_SET_RECALL_CORPUS=/absolute/path/corpus.jsonl \
QUARRY_DOCUMENT_SET_RECALL_QUERIES=/absolute/path/queries.jsonl \
QUARRY_DOCUMENT_SET_RECALL_REPORT=/absolute/path/recall-report.json \
go test ./internal/store/postgres -run '^TestDocumentSetRecallReport$' -count=1 -timeout=195m -v
```

The evaluation refuses to start without `-timeout` and stops 15 minutes before the deadline to clean up and publish. Reference results live under [Tune pgvector exact search](grant-catalog.md#tune-pgvector-exact-search).

Use a new report path on a local filesystem supporting exclusive rename (Linux, macOS) or hard links (other platforms), or omit `QUARRY_DOCUMENT_SET_RECALL_REPORT` for a test-log summary. The JSON publishes only on completion and preserves existing files. Repeat with a new destination to compare input digests and layout, index, sample, set size, k and setting labels; builds, timings and approximate recall can vary. The report records database build, extension version and effective SQL settings; record a separate database host's CPU and memory alongside it.

#### Evaluation matrix

- **Layouts**: Reference has one chunk per document; the second layout adds a second chunk to the first document of each block of ten using the next document's embedding.
- **Ownership**: Zero-based ordinal groups `0` and `1` modulo 4 belong to the evaluated owner, `2` to another owner in the same tenant, and `3` to another tenant.
- **Set sizes**: Empty set and 1, 100, 200, 2,000, 10,000, 20,000 and 100,000 members.
- **Sampling and ratios**: Each nonempty size uses a SHA-256 sample of source keys and a cosine-correlated sample ordered by distance to the first held-out query then ordinal. Member ratios use document count; eligible-chunk ratios use indexed live chunk count.

#### Report metrics and plan classes

Recall compares results at k = 5, 10 and 50 against exhaustive cosine order over the same scope, using `min(k, eligible chunks)` as denominator (empty scopes report null recall):

- **Strict recall**: Breaks exact distance ties by chunk ID; configured exact search must achieve strict recall `1`.
- **Tie-aware recall**: Credits interchangeable chunks only in slots at the raw cutoff distance; a plan without the index must achieve tie-aware recall `1` because production breaks rank-k ties arbitrarily.
- **Recall failures**: Any violation fails the evaluation with the held-out query, k, ANN settings or configured threshold, observed path and recall values.
- **Per-cell fields**: Returned counts, fill rates, query status, timeouts and observed access path. An unavailable forced path or timed-out sample records no metric.

Each cell receives a plan class from its completed samples (timed-out samples have no plan and do not change the class, so read class alongside timeout count):

- `ann`: Every completed sample used the index under evaluation. Quote ANN recall only from the index path with its verified sample count.
- `exact`: Every completed sample ran exact search (via configured exact strategy or a plan without the index); its recall describes exact search, not the index.
- `unavailable`: No forced sample had an index plan.
- `mixed`: Any two of the above occurred.
- `unmeasured`: Every sample timed out.

Before measuring an index's sets, the evaluation runs `EXPLAIN` on the production search statement without scope predicates (with sequential scans and sorts disabled) and fails unless the plan uses that index. Each index then reports `verified_ann_samples` (index-path samples with recall) and a non-failing `ann_plan_status`:

- `verified`: At least one verified ANN sample.
- `not_chosen`: Zero verified samples and no timed-out sample outside configured exact search (no set-scoped eligible sample used a working index; does not explain why).
- `undetermined`: Otherwise.

Snapshot and timing rules:

- Each held-out query has five minutes cumulative to prepare or reopen its shared exhaustive snapshot (one retry per preparation); a timeout records remaining comparisons for that query as timeouts.
- Configured strategy timings include the probe when used, omit one warm-up, and report nearest-rank p50 and p95 across held-out queries.
- Fresh bound plans are used for timed SQL and matching `EXPLAIN`, and all thresholds share a fixture with exact-scope support indexes installed.

### 3. Smoke Tests

Smoke tests run against live deployments and cloud services (AWS Bedrock, Pinecone, PostgreSQL and S3) and are excluded by default to avoid cloud cost or data mutation. Write checks require a target with checkpointed deletion activated and clean up through the service. See the [staging procedure](deployment.md#smoke-testing-a-staging-deployment) for prerequisites and read-only pre-activation checks:

```sh
RUN_SMOKE=1 go test ./test/smoke/... -count=1 -v -timeout 120s
```

The versioned-bucket check writes and deletes under `documents/smoke/` in `S3_BUCKET`, requiring `SMOKE_S3_VERSIONED=1` and a disposable versioned bucket. It verifies that writes report a version, plain deletes leave the version behind a marker, and version-ID deletes remove both, as required by [source upload reclamation](#source-upload-reclamation-scriptsreconcile).

### 4. Fuzz Tests

The full race suite executes each fuzz target's seed corpus on pull requests and pushes to `main`. Targets cover chat token counting, Unicode entity matching, calibration profile parsing, Pinecone write receipt header parsing, Markdown link extraction, PDF page content and the object keys accepted by reclamation in source-upload reconciliation.

Run generated inputs locally with `make fuzz`, which discovers targets in active root-module test files including `.github/scripts/testreport` and applies `FUZZTIME` (default 30 seconds per target):

```sh
make fuzz FUZZTIME=2m
```

Failing inputs save under the package's `testdata/fuzz/<Target>/` directory. `make fuzz` sets `FUZZMINIMIZETIME=10x` to minimize each new interesting input, including a failing one, for at most ten executions so budget goes to new inputs; pass `FUZZMINIMIZETIME=60s` on a failure-finding run for Go's default minimization, because Go does not minimize inputs already saved under `testdata/fuzz`. Keep each reproducer with its fix as a regression test.

---

## Continuous Integration

| Workflow | Trigger | Checks |
|---|---|---|
| [CI](../.github/workflows/ci.yml) | Pushes to `main` and `release/*`, and pull requests | Lint and extraction sandbox; race jobs (module and store shards); service and runtime image; Docker stages; reachable vulnerabilities; vector diagrams. |
| [CodeQL](../.github/workflows/codeql.yml) | Pushes to `main` and `release/*`, pull requests targeting them, daily at 04:31 UTC | Analyze Go in root and nested modules (for example `tools/diagrams`); a unit test fails if a nested module lacks a build step. |
| [Database fixtures](../.github/workflows/fixtures.yml) | Weekly and manual dispatch | Run representative PostgreSQL and pgvector tests with disposable containers, shuffled, in separate invocations. |
| [Dependency review](../.github/workflows/dependency-review.yml) | Pull requests | Review dependency changes; reject vulnerabilities of high severity or above. |
| [Fuzz](../.github/workflows/fuzz.yml) | Daily and manual dispatch | Run each target 5s on other days and 2m on Mondays; manual dispatch defaults to 2m and accepts up to 5h56m per target; keep failing inputs 14 days. |
| [Local stack](../.github/workflows/local-stack.yml) | Pull requests that change the Compose files of the local stack, a check or its commands in the guide, and manual dispatch | Run the guide's commands on Linux to an answer that cites the text; check network exposure, Ollama on the host, a published image and the Tika server |
| [Release](../.github/workflows/release.yml) | Version tags matching `v*.*.*` | [Check the tagged commit](#releases), build archives and runtime image, sign provenance, and publish only after everything succeeds. |
| [Release check](../.github/workflows/release-check.yml) | Pull requests | Check [release packaging](#releases) and the release scripts when release inputs may have changed; cancel superseded checks for the same pull request. |
| [Scorecard](../.github/workflows/scorecard.yml) | Pushes to `main`, weekly, branch protection changes, manual dispatch | Publish Scorecard results, retain the SARIF artifact for five days and upload it to code scanning. |

The `Local stack` check takes its commands from the Quick Start of the [README](../README.md#quick-start) and from the sections "Models in the stack (Linux)", "Ask a question", "Ollama on the Linux host", "Run a published image" and "Stop and clean up" of the [deployment guide](deployment.md), and its second job from "Tika in the local stack". A pull request that changes other parts of the guide starts the workflow, but it ends after comparing the commands. Start the check by hand with `gh workflow run local-stack.yml --ref <branch>`.

In `CI`, the lint job also tests the extraction sandbox without race detection, the only build in which Linux sets each child's hard memory limit. The image job builds the service and the `runtime` image for both published platforms and checks them, as described under [Runtime Image Job](#runtime-image-job), and the `Test Windows fixture ledger` job tests the fixture ledger on Windows and fails if one of its two tests did not run.

The `Test the vector store on pgvector 0.8` job runs the tests of the vector searches, the layout and the words of chunks, without race detection, against 0.8.7, the last release of the oldest supported series. It reads the names of the tests from the files that the workflow lists, so only a new file of vector search tests has to be added there. It runs next to the race jobs and is not part of the required race check.

The `Test programs` jobs run the tests of the Go client, `quarry-folder` and `quarry-mcp` on macOS and Windows. In `Fuzz`, longer campaigns group targets by package and split jobs at the runner time limit.

### Race Jobs

The race jobs share one service definition and setup steps, and run `go test -race -count=1 -parallel=4 -timeout=10m -json` on one shard each. The module shards set `MODULE_SHARD` and run every package but `./internal/store/postgres`, whose tests the store shards divide by `QUARRY_TEST_POSTGRES_STORE_SHARD`.

- **Packages of a shard**: `.github/scripts/test-shard.sh` gives each package to the shard with the least work, by the seconds in `.github/scripts/test-seconds.txt`. A package without a row counts as short, so a new one has a shard without any change. A unit test runs the script for every shard and fails if a package is in none or in two. When one shard takes much longer than the others, update the seconds from the job logs.
- **Required gate**: `Test with race detection` waits for all race jobs and runs even if one fails or is canceled. It passes only when all succeed.
- **Database services**: Each job enables shared-service parallelism against its own PostgreSQL and pgvector services pinned to `pgtest`'s images. Because databases are discarded, servers run with `fsync`, `synchronous_commit` and `full_page_writes` off (verified before tests run). `pgtest` default containers already disable `fsync`; crash-durability tests start explicit servers via `pgtest.StartReplication` or `pgtest.StartIsolated`.
- **Time limits and CPU**: The `-timeout` above limits each test binary, including each store shard; the workflow limits each race job to 20 minutes including setup, compilation, tests and reporting. Measure headroom against the per-binary limit from the `internal/store/postgres` elapsed time in each job's race summary. Each job's first step, `Name the runner CPU`, prints a `cpu:` line (`cpu: unknown` if unnamed) to match timings to runner class.
- **Adding a shard**: Add a job reusing the services and steps of the module or store shards, update the total in the variable of each of them, and add it to the required check's `needs` and result checks. Workflow tests fail until all agree.
- **Caches**: Module cache and race build objects restore under separate keys; only pushes to `main` save them, so pull requests build cold on a miss. All race jobs restore the same two entries. The first module shard saves them after it has compiled the dependencies of every package.

### Docker Stage Jobs

The jobs `Build Docker test stage 1/2`, `Build Docker test stage 2/2` and `Build Docker lint stage 1/1` build these Dockerfile stages on the runner's platform, so a change to their commands runs before merge. They are not required checks. Each uses a fresh builder without a cache, because the layers follow `COPY . .` and would never be reused.

The `test` stage runs the short suite as no other job does: as root on Alpine with musl, without a database, and with the variables that an image build sets. `go vet` runs in the `lint` stage, so `docker build --target test .` does not vet. The build argument `TEST_SHARD` names the part, chosen by the same script as in the race jobs with the seconds of the image. Without it the stage runs the whole suite.

### Test Reporter

A separate step tests `.github/scripts/testreport` with race detection before the first module shard builds it, and runs `BenchmarkDiagnosticSpillPeakRSS` once:

- **Memory benchmark**: Fails if peak RSS (`KiB_RSS_*`, read from the reporter's `/proc/self/status` `VmHWM` excluding the benchmark parent) for a 128 MiB stream exceeds a 16 MiB stream by more than 32 MiB. Also reports GC-off allocations taken in a separate reporter process (`KiB_alloc_16MiB`, `KiB_alloc_128MiB`, `KiB_alloc_delta`), which vary by tens of kilobytes and serve as the comparison metric for memory changes.
- **Job failures and cache detection**: Fails when any package does not build, fails, has no result or reuses a cached result. Cached results are detected only when a passing package's immediately preceding untyped output ends with a complete Go cache summary line naming that package (which may span output events).
- **Missing and build failures**: Checks command-line packages for missing results even when another package accounts for a compiler failure with the same display name. An observed package without a terminal event keeps its incomplete diagnostics and `no result` row even alongside a same-name compiler failure; a standalone build failure gets its own `did not build` row. Compiler diagnostic fragments print once per full build ID and label deferred diagnostics with that ID.
- **Summary and `-slowest`**: Lists package results, slowest tests and subtests separately, skips, packages without test files, fixture setup and cleanup times, and cache states. `-slowest` sets a nonnegative count per ranking (default `10`; `0` omits both tables; negative exits with status `2` before reading input).
- **Packages without test files**: Listed only when an untyped `[no test files]` line (which may span consecutive untyped output events) names the package, a package-level skip follows, and no event for the package names a test, example or benchmark.
- **Unfinished diagnostics**: On package failure or premature stream end, writes diagnostics for up to 128 unfinished or `UNRESOLVED` (ambiguous nested benchmark with a later shared-prefix run) tests and benchmarks per package in first-seen order to stderr. A 512 KiB per-package limit covers headings, recent output fragments and omission markers.

#### Diagnostic Spooling

Hosted race jobs enable `-diagnostic-spill` (default `false`; legacy mode decodes a stream of JSON values). For direct use:

```bash
set -o pipefail
go test -race -count=1 -json ./... |
  go run ./.github/scripts/testreport -diagnostic-spill
```

- **Input limits**: One JSON object per nonblank LF or CRLF line (final newline optional); at most 4 MiB per record (including line ending), 8 KiB per name, 8,192 combined package and build identities, 65,536 test occurrences and 16 MiB of distinct retained name bytes.
- **Temp file and 512 MiB budget**: Opens one temp file (owner-only permissions on Unix) on first need, budgeted at 512 MiB across payloads, record headers and unused bytes in 512-byte pages. Passed/skipped tests and packages, completed successful benchmarks, and reported failed packages release storage for reuse; compiler diagnostics stay until run end. The file may remain at peak size until cleanup within the 512 MiB limit, and in-progress/unreported output plus compiler diagnostics can fill it.
- **Late events**: In both modes, released package output and a failed package's released test output start fresh if later events arrive; later output for passed or skipped tests is dropped.
- **Error handling and cleanup**: On storage failure, preserves readable output and up to 512 KiB of recent unreleased output across all diagnostics, reports omissions and a storage error, and exits with status `1` after attempting the summary. Report write failure also exits `1` after attempting the other stream. Invalid input stops decoding and emits available evidence without a summary. The temp file closes and removes on return; abrupt termination can leave it in the runner's temp directory.

### Runtime Image Job

The image job builds the `runtime` target for both published platforms (`linux/amd64` and `linux/arm64`) without publishing and verifies each image's effective filesystem: sole entry point is the server matching the target architecture and executable by UID/GID `10001:10001`, CA certificates and timezone data exist, and every installed license and notice matches the project license and the files collected for that target from the pinned build environment.

It compiles all root-module packages, including those `./...` skips, except on pushes to `main` and pull requests targeting `main`, where the CodeQL build compiles the same packages.

The job stores no layers in the hosted cache. The compiled layers follow `COPY . .`, so no later commit could reuse them, and storing them took longer than the module download that a cache saves. The space is left to the Go build objects.

Run locally with a builder supporting multi-platform OCI exports:

```sh
make image-check
```

## Releases

Before publishing `vX.Y.Z` (semantic version), move `## [Unreleased]` entries in `CHANGELOG.md` to `## [X.Y.Z] - YYYY-MM-DD` (release date) and leave a new empty `Unreleased` section above it. Merge that change, then create and push an annotated tag:

```sh
git tag -a vX.Y.Z -m "vX.Y.Z"
git push origin vX.Y.Z
```

Before it builds anything, the release workflow checks the tagged commit:

- The commit must be on `main`, or on `release/X.Y` for a tag `vX.Y.Z`. Use a release branch to fix an older minor version.
- Every check that the rules of `main` require must have succeeded on that commit, also on a release branch. A skipped or cancelled check does not count. If a check ran in several workflow runs, the latest attempt of each must have succeeded.
- **Review dependency changes** and **Check release archives** run only on pull requests, so they are read from the pull request that was merged as that commit.
- Unfinished and missing checks are waited for, for up to 45 minutes, so a tag can follow the merge directly. An API error stops the release.

After a refusal, read the job log. A failed or cancelled check, or a missing one whose workflow run was cancelled, can be run again for 30 days. Then run the failed release job again. A check that never started cannot be added later, for example when the commit message contains `[skip ci]`, or when `main` requires a check that the commit does not have. Then publish a new version.

GitHub takes the release workflow from the tagged commit. A release branch needs these workflow files before its next tag, and a tag on a commit older than them is published without the check. The check prevents mistakes. It does not stop a person with write access.

The image tag `latest` and the latest release change only if the version is higher than every published stable version.

The workflow also publishes neither image nor release if the tag's changelog section is missing or empty. Tags with a hyphen publish a prerelease. Asset names and verification commands are in [Deployment](deployment.md#releases).

Pull request preflight checks packaging fixtures once and verifies real archives in two parallel target groups (archives, checksums, executables, README and target-specific licenses). It also starts `quarry-folder` from its archive for Linux on `amd64`. **Check release archives** verifies that both manifests cover every command and target exactly once, covering additions, renames, deletions and uncertain changes to packaged inputs such as migrations and license notices.

Check packaging locally without publishing (append matching `os/arch` arguments to both archive commands for a subset; a version tag uses the full target set):

```sh
bash .github/scripts/release-test.sh
dist=$(mktemp -d)
.github/scripts/build-release.sh v0.0.0-check "$dist"
.github/scripts/check-release.sh archives v0.0.0-check "$dist"
actionlint .github/workflows/release.yml .github/workflows/release-check.yml
```

---

## Operational Scripts

### Document Cleanup (`scripts/cleanup`)

Removes records from the configured vector backend, S3 and PostgreSQL by document UUID, or inspects, quarantines and releases held identities with one shared client set:

```sh
make cleanup IDS="<document-uuid-1> <document-uuid-2>"
make cleanup IDS="--list-held"
make cleanup IDS="--quarantine <document-uuid>"
make cleanup IDS="--release-held <document-uuid> <incarnation-uuid>"
make cleanup IDS="--activate-deletion"
```

- `--activate-deletion`: Exclusive; activates [checkpointed deletion](deployment.md#activate-checkpointed-deletion) for the configured database once. No other command, test or startup path sets this marker.
- Bare UUID: Addresses the live document, the only form that works before activating [checkpointed deletion](api.md#checkpointed-deletion).
- `UUID@incarnation`: Addresses only the lifetime read earlier with `include_incarnation=true`. The incarnation must be one canonical UUID; an empty, repeated or malformed value stops before deletion and is never treated as a bare UUID.
- Several documents: Each one is tried in the order given, and standard output gets one line for each, with tab-separated fields: the result, the argument and, for `not_found`, `refused` and `failed`, the reason. Logs go to standard error. In a script, use `make -s cleanup`, because `make` otherwise prints its own command line on standard output first.
- Results: `deleted`; `not_found` (no such document, for example because an earlier run removed it); `refused` (the store refuses this document for a reason of its own, such as another incarnation, a held receipt, a document in work or a bare UUID after activation); `failed`; `not_tried`.
- Stopping: `not_found` and `refused` do not stop the others. `failed` is a fault that other documents would meet too, such as a lost database or vector store, a recorded index or bucket that differs from the configured one, or the end of the two minutes that each document has. The run stops there and prints `not_tried` for every document after it.
- Incomplete deletion: A `failed` document, or a `refused` one that changed during the run, can have lost its vectors or its file already. Repeat the command for it. If the answer is then `not_found`, look for an unfinished receipt with `--list-held`.
- Ctrl-C: Finishes the document under way, then prints `not_tried` for the rest. A second Ctrl-C ends the command at once. A `SIGTERM` sent only to `make` does not reach the command, which then works through the whole list.
- Exit status: 0 only when every line says `deleted`. A document that is already gone counts as an error, as a repeated `DELETE` returns `404`, and a mistyped UUID does not pass as done. A `UUID@incarnation` repeat after the deletion finished says `deleted`, because its receipt proves the deletion.
- `GO_RAG_FAKE_MODE`: Vectors live in the running service, so deletion and `--release-held` forward each request once to that service on `SERVER_HOST` and `SERVER_PORT` (mapping empty and `0.0.0.0` to `127.0.0.1`, and the unspecified IPv6 address to `::1`) with the configured service token.
- Quarantine and hold release: See [quarantine and hold release](deployment.md#quarantine-and-hold-release) for inspecting held receipts, quarantining absent UUIDs and releasing verified holds.
- Store bindings: PostgreSQL cleanup binds an existing `chunk_vectors` table on first use and refuses if missing; Pinecone cleanup and applied reconciliation require the binding recorded by a serving replica.

### Orphan Reconciliation (`scripts/reconcile`)

Configure hosted mode with `DATABASE_URL`, `PINECONE_API_KEY` and `PINECONE_INDEX_NAME` on a database with ingestion job migrations applied. Pause ingestion and other index writers so document checks and namespace counts stay valid through deletion. Always run a dry run first:

```sh
make reconcile
make reconcile ARGS="-limit=10000 -page=100"
```

Output JSON reports `orphan_vectors`, `orphan_namespaces`, the `deleted_vectors` and `deleted_namespaces` whose delete request Pinecone acknowledged, and up to 20 sample IDs prefixed with `vector:`, `namespace:` or `retired:`. Vector counts cover the default namespace:

- **Selected**: Vectors with missing/invalid `doc_id`, missing document row, or `failed` document with no `ingest_jobs` row; for a completed document without an `ingest_jobs` row or a running vector change, vectors of an attempt that is not the published one (`vector_attempt` tag) and of a deleted document that had the same ID (`document_revision` tag); and UUID-named legacy namespaces with no document row (other namespace names are ignored).
- **Preserved**: Retryable failures, processing documents, and vectors tagged with an active, writing or cleanup-tracked `revision_id` are preserved until revision cleanup finishes. This holds even if the document row was deleted or reused. When an ID is used again, vectors with neither a valid `document_revision` nor a `revision_id` tag stay, even if their `document_incarnation` tag names the deleted document.
- **Interrupted changes**: A vector change runs until its claim in the document row ends. After that, vectors that it wrote and did not publish are selected. With `-apply`, the command first waits for a change that is being published. A revision of a completed document without an `ingest_jobs` row that is still `writing` after one hour is retired first with `-apply`, and then removed like every retired one.
- **Retired revisions**: Reported as `retired_revisions` and `retired_vectors` (`retired:` samples). Revisions with post-delete verification residue count in `unresolved_revisions` and `unresolved_vectors` (recorded IDs). With `-apply`, `swept_revisions` and `swept_vectors` report completed cleanups and `sweep_error` carries the last deferred residue or provider failure without stopping the orphan scan or hiding the report; claim or database failures exit nonzero.

**Index of another installation:** `scanned_vectors` counts the vectors that the run read and those in UUID-named namespaces, and `vectors_without_document` those that this database does not know. If these are more than half of at least 100 scanned vectors, the report has a `warning`, and `-apply` stops with an error before it deletes anything: another installation uses the same index, or `DATABASE_URL` or `DATABASE_SCHEMA` names the wrong database. Add `-confirm-index-owned` only if the index belongs to this database alone, for example after the [restore of an old backup](backup-restore.md#check-a-pinecone-index).

Bounds and fetch behavior:

- `-limit` (default `100000`) bounds selected default-namespace vectors, drained retired vectors under `-apply`, and vector counts of selected namespaces (namespaces exceeding remaining budget are skipped; an empty namespace consumes one entry).
- `-page` (default `100`, range `1–1000`) sets listing page size. Listing stops at namespace end or full budget, but reads at least 100 vectors to recognize the index of another installation; healthy vectors do not consume budget. Pod-based indexes unable to list vectors report the limitation on stderr and reconcile namespaces only.
- Oversized metadata or presence fetch replies split into smaller exact-ID fetches (which can add billed requests). A single scanned record exceeding the receive limit, or any other scan read error, stops before deleting anything; a retired vector exceeding the limit defers its revision into `sweep_error`.

After reviewing the dry run, apply deletions with the same bounds:

```sh
make reconcile ARGS="-apply -limit=10000 -page=100"
```

Default-namespace IDs delete in batches of at most 1000, and legacy namespaces delete whole. PostgreSQL rows and source objects stay untouched. Directly before each delete request, the command reads the vectors and their documents again and keeps what is no longer orphaned: `skipped_vectors` (including vectors that are already gone) and `skipped_namespaces` count these entries, which stay in the `orphan_` counts.

From the check of the documents to the answer of Pinecone, uploads wait, because they can write the same vector IDs again. They wait at most 6 seconds for each delete request of vectors, and then continue. Uploads that already wait go before the next delete request, so the number of vectors in a run does not make one wait longer. Waiting uploads keep their upload slot and a PostgreSQL connection, so other requests can wait or get `503` meanwhile.

The command does not queue for its turn: when a [writer freeze](deployment.md#changing-models-or-vector-stores), another applied run or many uploads leave none for 5 seconds, it stops. Run it again after the freeze or with fewer uploads; it selects the vectors that remain. A delete request without an answer after 5 seconds also stops it. Pinecone can still carry out such a request later, so keep ingestion paused until a new dry run no longer selects these vectors.

A read or delete error stops further deletions and exits nonzero while keeping earlier deletions. A run that stops this way prints the report of what it did until then, so after an error `"orphan_vectors":0` does not mean that the index has none. Selected entries that are neither deleted nor skipped were not reached, or Pinecone did not acknowledge their request, which it can still carry out. Rerun the dry run after convergence to verify remaining selections.

### Superseded Bare Vectors (`scripts/reconcile`)

Run `make reconcile ARGS="-superseded-unrevisioned"` to preview bare vectors superseded by an active hosted manifest in the configured active Pinecone serverless index's default namespace:

- **Candidate criteria**: Bare chunk ID, valid document ownership metadata, and no revision or attempt identity; its document must be completed with an active manifest for the current incarnation and have no ingest job, pending vector mutation or deletion reservation. A bare vector may belong to a previous incarnation of that UUID.
- **Apply and recovery**: Follow [superseded vector cleanup](deployment.md#superseded-vector-cleanup) before applying or passing `-confirm-sender-stopped` and `-confirm-target-drained`.
- **Bounds and pagination**: `-scan-limit` (default `100000`) bounds listed entries (including duplicates, ineligible records and empty-page continuation loops). `-limit` caps selections and `-page` bounds list, fetch and deletion batches. Resume on the same bound index and namespace with `-page-token` set to `next_page_token` (empty means no continuation). Because Pinecone is eventually consistent and dry-run metadata can change mid-pass, rerun without a token after convergence to catch missed records or recover from an invalidated token.
- **Report**: Prints `superseded_unrevisioned_vectors`, `scanned_vectors`, `deleted_vectors` acknowledged by Pinecone and up to 20 sample IDs. Failures exit nonzero and return pass progress. Other reconciliation modes keep their own scopes and reports.

### Source Upload Reclamation (`scripts/reconcile`)

Use `-source-uploads` to reclaim unadopted original files recorded by [`SOURCE_UPLOAD_JOURNAL`](configuration.md#environment-variables). Configure `DATABASE_URL`, `S3_BUCKET`, `AWS_REGION` and AWS credentials. Set `S3_EXPECTED_BUCKET_OWNER` to enforce the expected account. It runs independently of serving and vector settings and can run during ingestion, matching full recorded keys per version listing. See [Source Upload Journal](deployment.md#source-upload-journal) for prerequisites and rollout:

```sh
make reconcile ARGS="-source-uploads"
make reconcile ARGS="-source-uploads -apply"
```

Without `-apply`, the command only reads: it changes no database row and writes or deletes no object. It reads the journal and the recorded keys' versions and retention state, then prints what `-apply` would do. With `-apply`, it claims unadopted uploads past their lease and `-min-age`, rechecks that no document or deletion receipt names the key, and deletes every version and delete marker by version ID. A claimed row fences acceptance: a stalled upload reaching acceptance afterward fails with `503` for caller retry.

Writer PUT accounting and settlement:

- Before dispatching a PUT, the writer marks the journal row uncertain and accounts for each SDK attempt on return: accounted for if S3 acknowledged it, refused it with a redirect or client error carrying `x-amz-request-id`, or failed before connecting. Credential or signing failures send no attempt.
- Timeouts, lost responses, server errors, refusals without `x-amz-request-id` or other outcomes can still create a version. The writer marks the row settled only when every attempt is accounted for.
- While a key is empty, reconciliation rechecks it per the pending schedule below and drops the row after a clean recheck at least `-settle` after claim only if no PUT was dispatched or the writer marked it settled.
- A row pending with `unacknowledged_write` never settles automatically; it keeps exact-key rechecks active so any late version is found and removed.

| Flag | Default | Meaning |
|---|---|---|
| `-apply` | off | Performs removals; without it nothing is written. |
| `-batch` | 100 | Uploads claimed per round, `1` to `1000`. |
| `-limit` | 1000 | Maximum uploads examined per run; `limited` is true when more are due. |
| `-max-bytes` | 1 GiB | Maximum object bytes deleted per run; a version exceeding it stays pending. |
| `-min-age` | `1h` | Uploads younger than this stay untouched even after their lease. |
| `-settle` | `30m` | Minimum time between claim and settlement for accounted-for writes (at least `1m`). |
| `-source-uploads` | off | Selects this mode; cannot combine with `-backfill-collections`, `-backfill-scoped`, `-canonical-document-ids`, `-superseded-unrevisioned`, `-after` or `-page`. |

Output JSON and budget rules:

- **Top-level fields**: `mode` (`inventory` or `apply`), `examined`, `limited`, `deleted_versions`, `deleted_bytes`, `settled`, `pending`, `uploads` and `journal`.
- **`uploads`**: First 100 examined uploads with `upload_id`, `key`, `acknowledged`, `write_pending` (a PUT with a possible outstanding delivery even when `acknowledged` is true), `action` (`delete`, `settle` or `pending`), `reason`, `versions`, `removals` and `bytes` (selected in inventory or confirmed deleted in apply).
- **`journal`**: Bucket rows counted by `state`, `reason`, `acknowledged` and `write_pending`, with oldest creation time.
- **Ordering and budget**: Both modes walk rows in due-time order sharing one byte budget. Apply reserves bytes before each delete and keeps the reservation on failure; partial removals report confirmed counts and stay pending with the reason. Inventory leaves aggregate deletion counters at zero.

An upload stays `pending` until uncertainty ends: `awaiting_settlement` rechecks every `-settle`/3; every other reason retries after `-settle`/3 doubled for up to six steps, at most one day (about 10.7 hours with the default `-settle`).

| Reason | Meaning |
|---|---|
| `awaiting_settlement` | Object removed or absent; a clean recheck drops the row once writes are accounted for. |
| `byte_limit` | Next version would exceed `-max-bytes`. |
| `delete_failed`, `delete_failed:<code>` | Delete returned an error; a later check reinspects the key. |
| `legal_hold`, `retention_until=<time>` | A version is protected; no version of the key is deleted. |
| `lock_unknown` | Version protection could not be read; nothing is deleted. |
| `referenced_by_document` | A document or deletion receipt names the key; never deleted. |
| `unacknowledged_write` | Object is absent and at least one PUT could still land. |
| `unrecognized_key` | Key does not match either supported format for its row; see below. |
| `version_id_missing` | A version or delete marker lacks an ID; the entire key stays pending. |
| `version_size_invalid` | A data version has a missing or negative size; the entire key stays pending. |
| `versions_unlisted`, `versions_truncated` | Version history could not be read, listing was indeterminate, or it exceeded 100 entries. |

Supported key formats for `unrecognized_key` are `documents/{type}/{document}/{upload}/{file}` and `documents/{type}/{document}/{incarnation}/{upload}/{file}` with canonical UUID incarnation spelling.

Database errors exit nonzero and make the claimed uploads due again; S3 errors leave the upload pending. Rerun inventory until `journal` shows no `staged` or `claimed` rows outside uploads legitimately in flight, protected or pending with `unacknowledged_write`.

### Collection Metadata Backfill

For documents ingested with a collection before collection filtering was available, label existing default-namespace vectors once after upgrading. Until then, collection-filtered queries omit them without error, while collection-filtered listings (which read PostgreSQL) include them. The backfill needs `doc_id` filterable on an index with selective metadata indexing ([Metadata Indexing](deployment.md#metadata-indexing)). Pause ingestion and other index writers, then inspect the selected documents with a dry run before applying:

```sh
make reconcile ARGS="-backfill-collections"
make reconcile ARGS="-backfill-collections -apply"
```

This mode skips orphan cleanup and walks documents with non-empty collections in ascending UUID order, printing `documents` (`document_id`, `collection`) and `updated_documents`. Dry run reads only PostgreSQL with no index calls; `-apply` updates vectors whose `doc_id` exactly matches each document's ID, setting only `collection` (idempotent).

`-limit` defaults to `100000` documents, `-page` has no effect, and each run stops after 30 minutes. Pass `-after` with the last printed `document_id` or error cursor to continue; omitting it starts from the first identifier.

### Document Key Canonicalization

External tools can write hosted vectors with non-canonical `doc_id` UUID spellings. Until rewritten, allowlisted queries, `DeleteByDocID`, `-backfill-collections` and `-backfill-scoped` miss them while collection-only queries still see them. Run this mode before `-backfill-collections` and `-backfill-scoped`. It needs `doc_id` filterable on an index with selective metadata indexing ([Metadata Indexing](deployment.md#metadata-indexing)):

```sh
make reconcile ARGS="-canonical-document-ids"
make reconcile ARGS="-canonical-document-ids -apply"
```

This mode skips orphan cleanup and requires a configured Pinecone index in both dry run and apply. An index that does not index `doc_id` for filtering rejects the first request and stops the run. Dry run sends provider `DryRun: true` requests to count matches without changes. `-apply` pins the active vector generation, holds the writer barrier, and rewrites only `doc_id` to canonical lowercase UUID, preserving `collection`, `doc_type`, text and ownership fields.

Walking every PostgreSQL document in ascending UUID order regardless of status, it matches the nine uniform-case non-canonical spellings accepted by UUID parsers: uppercase hyphenated, braced lower/upper case, `urn:uuid:` and `URN:UUID:` prefixes with lower/upper digits, and 32-digit lower/upper hex without hyphens. Mixed-case hex digits are not enumerated and stay unchanged, though orphan reconciliation still maps them.

- **Report**: JSON with `mode` (`inventory` or `apply`), `examined_documents`, `matched_vectors`, `updated_documents`, `documents` (first 100 matching documents with `document_id`, `matched_vectors`, and `capped` at the provider's 100,000-record per-request limit) and `resume_after`.
- **Bounds and continuation**: `-limit` defaults to `100000` examined documents, `-page` is rejected, and each run stops after 30 minutes. Pass `-after` with `resume_after` or the error cursor to resume.
- **Errors and verification**: Any provider error stops further updates and exits nonzero while keeping earlier updates. Because metadata updates are eventually consistent, rerun dry run until `matched_vectors` is zero. To verify against an isolated namespace on a serverless staging index, run `QUARRY_PINECONE_STAGING_INDEX=<index> PINECONE_API_KEY=<key> go test -v -run TestStagingCanonicalDocumentKeys ./scripts/reconcile`.

### Scoped Metadata Backfill

Documents assigned through the [grant catalog](grant-catalog.md#assign-historical-documents) stay unreadable until verified. Pause ingestion and other index writers, then run with the operator login and backfill grants for the configured store:

```sh
make reconcile ARGS="-backfill-scoped"
make reconcile ARGS="-backfill-scoped -apply"
```

This mode skips orphan cleanup and walks completed, assigned, unreadable documents in ascending UUID order, printing counts (`examined`, `verified`, `quarantined`, `changed`) and `resume_after`. Documents with unresolved vector mutations are skipped until settled. Dry run reads only PostgreSQL.

- **Apply pinning**: Both stores pin `VECTOR_GENERATION` and target profile against PostgreSQL's active binding. Hosted keeps its writer barrier for the pass; PostgreSQL takes it per publication transaction, checking freeze and active generation before publishing.
- **Store verification**: On `VECTOR_STORE=postgres`, the pinned vector table must hold exactly the current chunks. Pinecone uses only the default namespace, reading exact vector IDs and ordered chunk bindings from the active PostgreSQL manifest even if `HOSTED_VECTOR_MANIFEST` is off (falling back to historical bare or attempt-tagged IDs with no active manifest intent; invalid manifests quarantine the document).
- **Pinecone labeling**: Requires a fresh catalog assignment and verifies all current records before labeling any. Writes `tenant_id` and `document_incarnation` on manifested and bare records, and `tenant_id` on attempt-tagged records; reads back records and labels, publishing readiness only if assignment, current chunks and manifest binding still match. A concurrent replacement can leave labels on a retired revision; scoped reads still require active revision and incarnation.
- **Unreadable outcomes**: Verification failures count as `quarantined`; stale assignments or pre-publication snapshot changes count as `changed`. Refresh stale assignments from the catalog source. Rerun from before quarantined documents if readback had not converged. Re-ingest and refresh if records are incomplete or inconsistent.
- **Bounds and retries**: `-limit` defaults to `100000` documents and `-page` has no effect. Provider or database errors exit nonzero and report the previous completed UUID; pass it to `-after` to retry safely while earlier labels stay applied.

### Citation Verifier Calibration

Quarry ships with zero enabled language pairs. Before enabling a production profile, publish a digest-pinned evaluation with blinded native-speaker labels:

- Split development and held-out data by document before fitting thresholds, and freeze the verifier protocol, language identification, thresholds and evidence selection (including body truncation) before collecting held-out predictions.
- Include equal counts of `supported`, `contradicted` and `insufficient` labels per candidate reference pair, plus closely matched factual contrasts (for example different numbers or negations) and bilingual paraphrases for cross-language profiles.
- **Calibration file**: Contains `model`, `blinded_native_labels`, `development_documents` and `pairs`. Group eligible held-out examples by reference `claim_language`, `source_language` and `evidence_mode` (`single` or `set`). Include reference pairs without candidate `thresholds` so their misroutes count against issuing profiles. Use opaque IDs per underlying document (including translated or duplicate copies), disjoint across replay samples and from development.
- **`held_out` entries**: Include `documents`, actual request `evidence_count`, optional `label` and optional `category` (`benign_contrast`, `bilingual_paraphrase`). Preserve raw verifier results in `prediction` (`claim_language`, `evidence_languages`, `scores`), including wrong language IDs; omit `prediction` when no usable result returned. Unlabeled examples may still have a prediction.

Run `go run ./scripts/citationsupport -input /path/to/calibration.json` and publish the output with the frozen evaluation:

- The gate requires labels and in-profile assessments for at least half the eligible examples in each reference group.
- `confirmed_supported_precision` counts all supported predictions issued by a candidate profile (including incoming language misroutes); `reference_confirmed_supported_precision` counts only those issued on matching reference languages and evidence mode. Both treat every supported prediction (including unlabeled examples) as a trial and only confirmed supports as successes; each one-sided 95% exact lower bound must reach `0.90`.
- The report also publishes the issuer's labeled supported count, assessed coverage and per-class recall for the qualified live policy per reference pair. Keep profiles disabled when evidence is missing or fails qualification.

### Vector Reindex (`scripts/reindex`)

Moves completed documents to a new vector generation without changing document or chunk identities. PostgreSQL remains the source of truth: the command reads documents, chunks, document types and collections and never writes `documents`, `chunks`, `document_fingerprints` or `ingest_jobs`. Follow [Changing Models or Vector Stores](deployment.md#changing-models-or-vector-stores) for the rollout procedure and [vector reindex database privileges](deployment.md#vector-reindex-database-privileges) for non-owner maintenance logins.

One environment is enough for a change of the embedding model: `VECTOR_STORE`, `VECTOR_GENERATION` and `PINECONE_INDEX_NAME` name the live index until the servers switch, and the embedding settings name the new model. [Settings per command](#settings-per-command) lists the exceptions. The database must already have migration 016 and an active target binding. Without `-apply`, every mode only reads. Output is JSON on stdout with nonzero exit on error; on Unix, a closed output pipe logs a write error to stderr and exits `1` instead of dying on SIGPIPE.

If a later step fails after `-freeze -apply`, `-thaw -apply` or `-verify -apply` changed state, stderr gives the error and names the freeze, thaw, or revoked/recorded approval. When the report cannot be written, stderr also names staging progress (`next_after`, `next_prune_after`), an attestation or an activation.

```sh
make reindex ARGS="-generation g2 -profile profile.json"
make reindex ARGS="-generation g2 -profile profile.json -apply -max-embed-calls 50000"
make reindex ARGS="-generation g2 -verify -sample-size 50 -max-embed-calls 100 -min-recall 0.5 -max-p95 2s"
```

#### Settings per command

| Command | Reads the vector length from | Embedding settings to configure |
|---|---|---|
| Inventory | `-profile` | Either; for a new generation, the [text settings](#text-settings) of the profile |
| Staging with `-apply` | `-profile` | New model if it may call one; for a new generation, the text settings of the profile |
| `-verify` | Recorded profile and the live index | New model; live model only without `-max-embed-calls` for an unknown source |
| `-activate`, `-thaw` | Nothing | Either |
| `-attest-source` | `-profile`, which must equal the settings | Live model |
| `-check-active` | Recorded profile, otherwise `EMBEDDING_DIMENSIONS` | Live model if no profile is recorded |
| `-settle-writers`, `-freeze` | `EMBEDDING_DIMENSIONS`, only with Pinecone and no recorded profile | Live model in that case |

`-freeze` first settles the writer journal. If the settings do not fit there, the freeze still succeeds.

#### Target

A PostgreSQL target uses `chunk_vectors_<generation>`. Pinecone needs `-target-store pinecone` and `-target-index`. The command protects the live target recorded in PostgreSQL (even when the legacy profile is unknown) and requires the configured source to match it. Each generation keeps the store, target and profile of its registration.

With `KEYWORD_SEARCH=on`, a new PostgreSQL index also gets its table of [words](#words-of-stored-chunks-scriptswords), and staging fills it. Documents that were staged without that setting have no words, and staging does not add them. `-verify` then ends with an error: run `make words ARGS="-generation g2 -apply"` and verify again. The same holds for an earlier index to which you go back.

#### Profile

`-profile` names a JSON object; unknown, duplicate and missing fields are rejected.

| Field | Meaning |
|---|---|
| `dimensions` | `256`, `512` or `1024` for Bedrock; `1` to `4096` for OpenAI-compatible; at most `2000` for PostgreSQL. |
| `extraction_chunk_version` | [Text settings](#text-settings) at the registration of the generation. |
| `metric` | `cosine`. |
| `model` | Model identifier as sent to the provider. |
| `model_revision` | Full versioned Bedrock foundation model ID, or the immutable assertion in `EMBEDDING_MODEL_REVISION`. |
| `provider` | `bedrock` or `openai`. |

#### Text settings

`extraction_chunk_version` has the form `<EXTRACTION_CHUNK_VERSION>/size=<CHUNK_TOKEN_SIZE>/overlap=<CHUNK_OVERLAP>/ocr=<OCR_PROVIDER>/doc=<mask>/docx=<mask>`, appending an `/input=` fingerprint of limits and tokenizer when an embedding input profile is configured.

Story masks sum the selected values: for DOC, footnotes = 1, endnotes = 2, headers = 4, footers = 8 and comments = 16 (body is always included and adds 0; default mask `0`); for DOCX, body = 1, footnotes = 2, endnotes = 4, headers = 8, footers = 16 and comments = 32 (default mask `7`).

The text settings are a note, because a vector depends only on the model and on the text of its chunk:

- **New generation**: the profile must name the configured settings. Inventory prints the expected value if it does not.
- **Registered generation**: it keeps the note of its registration. Settings that change while it is staged stop nothing, and the profile file can stay as it is. Inventory shows the recorded profile.
- **Source with other settings**: its vectors are copied as usual.

A reindex keeps the stored chunks and does not cut documents again, whatever size the profile declares; [`make recut`](#new-cut-of-stored-documents-scriptsrecut) does that. In inventory, `chunk_sizes` shows the declared size, the largest stored chunk and, as `above_declared`, the number of chunks above the declared size, which another `CHUNK_TOKEN_SIZE` must have cut. This blocks nothing, because a corpus can hold chunks of several sizes. A declared size that is too large cannot be noticed.

#### Modes

At most one mode flag may be passed, and every write requires `-apply`.

| Invocation | Effect |
|---|---|
| `-activate` | Make a verified generation the one every replica must serve. |
| `-apply` | Stage: register the generation, create the target table on PostgreSQL, and write vectors. |
| `-attest-source` | Record the profile the operator states for the legacy target. |
| `-check-active` | Name completed documents whose vectors are missing in the active index. See [Check of the active index](#check-of-the-active-index). |
| `-freeze` | Pause admission, job claims, deletions and maintenance. With `-apply`, wait until settled. |
| `-settle-writers` | Settle released writer journal rows proved settled; lists unless `-apply`. See [Settle released operations](deployment.md#settle-released-operations). |
| `-thaw` | Resume writers. |
| `-verify` | Compare target with PostgreSQL and current target; with `-apply` under freeze, record passing approval. |
| `none` | Inventory: counts documents, chunks and checkpoints, reports blockers and needed embed calls; opens no vector store or embedder. |

#### Flags

Mode flags default to off; see [Modes](#modes). Verification threshold flags (`-sample-size`, `-min-recall`, `-max-p95`) have no defaults and must be declared for `-verify`.

| Flag | Default | Meaning and bounds |
|---|---|---|
| `-accept-unproven-recall` | off | Let `-verify` pass although no matched query can show a wrong index. See [Verification](#verification). |
| `-after` | none | Continue staging or `-check-active` after this canonical document UUID. |
| `-batch` | `100` | Vectors per target write, `1` to `1000`. |
| `-confirm-target-drained` | none | Canonical lowercase nonzero UUID of a settled pending target write; staging with `-apply` only, supplied once. |
| `-generation` | none | Target generation name: 1 to 24 lowercase letters, digits or underscores starting with a letter. |
| `-max-bytes` | `128 MiB` | Positive maximum stored chunk text bytes loaded into the command. |
| `-max-chunks` | `100000` | Positive maximum chunks loaded, written or key-scanned per run. |
| `-max-documents` | `1000` | Positive maximum documents scanned per run (including current checkpoints) and orphan cleanup limit. |
| `-max-embed-calls` | `0` | Maximum embedding provider calls of staging or `-verify`; `0` forbids them. With `-verify`, at least `-sample-size`. |
| `-max-p95` | none | Positive maximum 95th-percentile target query latency; required for `-verify`. |
| `-min-recall` | none | Minimum mean overlap with the current target's results (above `0`, at most `1`); required for `-verify`. |
| `-page` | `100` | Documents per source page, `1` to `1000`. |
| `-profile` | none | Path to JSON embedding profile of target (or source with `-attest-source`). |
| `-prune-after` | none | Continue frozen rollback target-key scan from `next_prune_after`; staging with `-apply` only. |
| `-query-fixtures` | none | Path to JSON query vectors from an independent source; `-verify` only and not together with `-max-embed-calls`. |
| `-quiesce` | `60s` | Settling wait after freeze before activation; at least 60 seconds. |
| `-sample-size` | none | Deterministic matched-query sample count, `1` to `100000`; required for `-verify`. |
| `-scope-documents` | `5` | Positive total documents per matched query's allowed scope (chunk's document plus others of its collection). |
| `-settle-after` | none | Continue `-settle-writers` after reported `next_settle_after` position; supplied once. |
| `-target-index` | none | Existing, ready cosine Pinecone index of the profile's dimension; required for `-target-store pinecone`. |
| `-target-store` | `VECTOR_STORE` | Target store: `postgres` or `pinecone`. |
| `-timeout` | `30m` | Positive maximum duration of the run. |
| `-top-k` | `10` | Results compared per matched query, `1` to `100`. |

#### Check of the active index

`-check-active` compares the expected keys of every completed document with the index that serves queries. It never writes, needs no freeze, and refuses `-apply` and every flag except `-after`, `-max-bytes`, `-max-chunks`, `-max-documents`, `-page` and `-timeout`.

- **Missing or unusable**: A vector is missing if its key has no record. It is unusable if its record belongs to another document, incarnation or text, or holds no valid vector. `affected_document_ids` names up to 20 of these documents, and `affected_documents` counts all of them.
- **Tenant label**: A missing label is reported only for tagged vectors. A document that was assigned to a tenant after its upload can therefore pass, although queries in grants mode do not find it.
- **Not checked**: `unchecked_document_ids` names up to 20 documents that changed during the check, declare a wrong chunk count, or have no determinable published vector attempt.
- **Not covered**: Documents with an open or held deletion, and with `-after` all documents up to that ID. The report repeats that cursor as `after`.
- **Exit status**: `0` only if all documents after the cursor were scanned, none is affected and none is unchecked. A run that stops at a bound exits with `1` and prints `next_after` for `-after`. A failed read ends the run and is never counted as a missing vector.

#### Copy or compute

- **Reuse**: Requires a recorded or attested source profile in the same embedding space and a retrievable, finite, nonzero vector of the declared dimension for the same document, position and text. A target that was active before with the same provider, model, revision and dimensions also reuses its own vectors on these terms; if anything other than Quarry wrote to it, stage a new target instead. Otherwise staging recomputes from stored chunks within `-max-embed-calls`.
- **Fetches and calls**: Oversized source fetch replies split rather than counting as unavailable; a single record exceeding the receive limit stops staging without using budget. Each charged Bedrock call uses one transport attempt. Model calls require the provider, model, revision and dimensions of the profile to match the configured deployment, and an attestation also its text settings. Document type and collection come from PostgreSQL.
- **Pinecone identity**: Pinecone generations record the resolved physical host alongside the index name (displayed by inventory without opening the index). Credential rotation may keep the same host; reusing or replacing an index name at another host fails identity checks.
- **Pinecone positions**: Records qualify for copy and coverage only when `chunk_index` is an explicit integer from `0` through `2147483647` matching PostgreSQL; invalid positions may need embedding budget. Rerun applied verification with the corrected command before activating a target staged with an older version.
- **Sheets of workbooks**: Computed vectors of rows get the [sheet and the titles](api.md#excel-workbooks) again, from the vector of the chunk in front of the table. This works in both directions with Pinecone and needs no further calls, also in the verification.
- **Names in vectors**: A document whose vectors hold [its name](configuration.md#names-in-vectors) keeps this name, whatever `EMBEDDING_CONTEXT` says. Computed vectors and the queries of the verification get it too. If the new model refuses a chunk with its name as too long, first turn names off or cut smaller chunks. Pinecone does not take such documents: inventory shows this under `blockers`, and staging refuses to start before it asks the model. To move there, first turn names off.

#### Bounds and cost

- **Embedding budget and rate limits**: Staging stops before writing a document exceeding `-max-embed-calls`. When Bedrock or an OpenAI-compatible server limits the rate, staging waits as in [ingestion rate limits](deployment.md#openai-compatible-providers) and logs waits to stderr. Each refused request consumes `-max-embed-calls` (leave about one call per wait with `Retry-After`, or up to six per wait minute without it; running out stops with `embedding call budget`). Waits count against `-timeout` (roughly missing chunks divided by per-minute limit). Ending mid-document restages from chunk one.
- **Oversized records**: A document with a record that the Pinecone write refuses, such as metadata above 40,960 bytes, is found before it is embedded and costs no call. Staging skips it, lists it in `oversized_documents`, logs the chunk to stderr and ends with an error, with `complete` false. A run continued with `-after` does not list it again, but `missing_documents` counts it until it is split or deleted. A document whose vectors are all copied still stops at the write.
- **Inventory truncation**: Inventory reports `truncated` when eligible documents remain past `-max-documents`. `chunks`, `plan`, inconsistent, tagged and manifested document counts, and current/stale/missing checkpoint counts cover scanned documents; other document counts, `text_bytes` and orphaned-checkpoint count cover the whole corpus.
- **Cursors and verification**: Continue staging with `-after` set to `next_after`, and pass `next_prune_after` to `-prune-after` during the same freeze if the frozen rollback key scan stopped. Verification must fit within one invocation.
- **Complete staging**: `complete` is true only when the run reached the end of the corpus, lists no document, and every eligible document has a complete checkpoint of its present incarnation, whichever run staged it. A run that stopped at a bound, named in `stopped`, does not count. A document edited in place after it was staged keeps its incarnation, so only a run from the start or verification finds it.
- **Missing documents**: `missing_documents` counts the eligible documents without a current checkpoint at the end of the corpus, also those before the `-after` cursor and those added or recreated during the run. `next_step` says what to do. While the service accepts documents this is expected and the exit status is `0`. Under the freeze for the generation the run ends with an error.

#### Checkpoints

- **Ledger**: Each staged document has a ledger row keyed to the generation and a source revision hashing incarnation, type, collection, assigned owning tenant, active manifested hosted vector revision, and chunk keys, positions, token counts and text. Intent records before the first write so interruptions never strand keys; stale keys of changed documents are removed; completion records last.
- **Target keys**: Vectors upsert under the chunk key. On Pinecone, manifested documents use `<docID>#<revisionID>#<index>` with `revision_id` and `chunk_id` metadata, and tagged documents use revision- and attempt-qualified keys with ownership tags.
- **Lifecycle and inconsistency**: Deleted, failed, deleting or held documents are pruned; recreated UUIDs get a new incarnation and restage. A document whose `chunk_count` differs from stored chunks is reported inconsistent and blocks completion. Documents lacking stored original files are counted in inventory; reindex never reads them.
- **Pinecone tags and manifests**: Staged Pinecone records carry document incarnation (required by retrieval) and `tenant_id` when assigned; mismatched source records recompute. Tagged documents include the published PostgreSQL attempt in source revision, so a re-published document is staged again, and block staging/verification if undeterminable (such as during an active vector mutation). Manifested documents keep manifest keys even when tagged.
- **Copying hosted tagged vectors**: Requires a matching qualified key, published revision, attempt and tenant. A supplied incarnation tag must match the document, and a document that requires the tag cannot reuse a vector without it. Otherwise staging recomputes within budget.
- **PostgreSQL targets**: Store tagged documents under bare chunk keys. An active hosted revision blocks staging and verification on PostgreSQL.
- **Exclusive ownership and recovery**: Staging, applied verification and activation require a session-preserving PostgreSQL connection for exclusive target ownership. If a mutation stays pending, staging and verification print its UUID and generation: follow the deployment guide's settlement procedure, then resume with `-apply -confirm-target-drained=<uuid>` matching the pending write and the last successful `-after` or `-prune-after` cursor to replay from the start of the incomplete document or key page. If settlement evidence is unavailable, stage a fresh isolated target.

#### Verification

`-verify` walks every eligible document and requires every expected target key to exist with the profile's dimension and PostgreSQL's document, chunk, position, text, token count, type and collection, with no unexpected records. On Pinecone, records must also carry document incarnation, active hosted revision for manifested documents, published revision and attempt in key and tags for tagged documents, and owning tenant for assigned documents.

It then runs matched queries for a deterministic sample of `-sample-size` stored chunks using vectors independent of the staged records, scoped to the chunk's document plus up to `-scope-documents` minus one others of its collection (`-scope-documents` total), comparing the top `-top-k` results without ever sending an unscoped query. Passing requires 100% key and profile coverage, zero out-of-scope records or query results, declared `-min-recall` and `-max-p95`, and a full sample. Targets that cannot list keys (such as pod-based Pinecone indexes) cannot pass. Wait for hosted write convergence before verifying; the report lists every failure.

- **Queries as the owner**: On Pinecone, each sampled chunk of an assigned document is also queried as its owner would in grants mode, with the tenant, the document and its current incarnation. Verification fails if one of these queries finds nothing. `sample.owner_queries` counts them and `sample.owner_queries_without_hits` the ones without a result.
- **Origin of the queries**: `sample.query_vectors` is `stored`, `computed` or `fixtures`, and `sample.embedding_calls` counts the calls to the model. The query for the current target is always the stored vector of the chunk there, except with fixtures.
- **Same embedding space** (`stored`): Uses a current-target vector on both stores with the same source identity checks as staging: fetched records must match canonical document, logical chunk, position, text, active revision, supplied incarnation (and separate hosted incarnation stamp when required), nonempty tenant and hosted tagged revision/attempt/tenant. Malformed tenant labels are rejected. Bare and manifested records may keep historical empty labels. Rejected seeds skip without querying, leaving an incomplete sample that fails.
- **Chunks without a baseline**: `sample.skipped_chunks` names up to 20 sampled chunks that could not be compared, with their documents.
- **Another or an unknown model** (`computed`): Pass `-max-embed-calls`. The command sends the text of the sampled chunks to the configured model, which must match the recorded target profile, and queries the target with these new vectors. It never queries the target with its own vectors, because that would compare it with itself. For an unknown source, `sample.source_profile_query_only` is `true` and checkpoints must show all vectors recomputed.
- **Rate limits**: Verification waits as staging does. Each refused request counts as a call, so allow more calls than `-sample-size` for a provider with a limit.
- **Wrong model in the target**: With computed queries, verification also compares each new vector with the staged one. If their similarity is below 0.9, another model wrote the staged vector, and verification fails whatever `-min-recall` says.
- **Model changed under its name**: With one recorded model on both sides (`stored`), verification compares the staged with the live vector of each sampled chunk, without a call. It fails below the same similarity of 0.9. Staging copies all vectors that it finds, so a reindex under the same profile does not replace the old model. Give the changed model another `EMBEDDING_MODEL_REVISION` and stage a new generation with it.
- **What the sample cannot show**: It can miss a few vectors of another model. A sample of 50 chunks finds a share of 6% in 95 of 100 cases, a sample of 300 a share of 1%. If a wrong model answers during staging and verification alike, only a fixture file with vectors from another source can show it. Two models rank differently, so choose `-min-recall` lower than for the same model.
- **Queries that prove nothing**: If the documents of a query hold no more chunks than `-top-k`, every index returns all of them, and the recall is 1. `sample.conclusive_queries` counts the other queries. If there are none, verification fails and names a value of `-scope-documents` or `-top-k` that helps. `-accept-unproven-recall` lets it pass, for example for a store with a single chunk, and the report then holds `sample.unproven_recall_accepted`.
- **Few conclusive queries**: `sample.lowest_possible_recall` is the mean recall that every index reaches with these queries, as long as it returns `-top-k` results. If it is not below `-min-recall`, the recall proves nothing either. Verification does not fail for this reason, but a warning on stderr says so and names better values.
- **Preview for a fixture file**: `-verify` with neither `-max-embed-calls` nor `-query-fixtures` fails, but without `-apply` it reports the `sample.chunk_ids`, `sample.source_profile_hash` and `profile_hash` that such a file needs. For an unknown source, run it and the verification with the file under the exact embedding and text settings of the live servers.
- **Query fixtures** (`fixtures`): Embed each selected chunk's stored text independently with source query and target encoders into a JSON file passed to `-query-fixtures` (bounded by `-max-bytes`, no provider calls) containing `source_profile_hash`, `target_profile_hash` and `queries` keyed by chunk ID (`text_sha256` lowercase hex SHA-256 of stored text, numeric `source` and `target` embeddings). Regenerate fixtures if catch-up changes the sample. With a file, only the recall checks the model, so `-accept-unproven-recall` then accepts an index of any model. Pass `-max-embed-calls` instead.

#### Freeze and activation

- **`-freeze -apply -generation g2`**: Drains admitted work at admission, claim, deletion and maintenance barriers before recording the freeze, then waits until `-quiesce` has passed since the freeze and since the end of every job lease, and no uncommitted job change or open deletion receipt remains.
- **Open deletion receipts**: Inventory, `-freeze -apply` timeouts, `-activate` previews and activation errors list up to 20 document IDs (`open_deletion_ids`, with `+<N> more` if truncated; inventory does not block live staging). See [Changing Models or Vector Stores](deployment.md#changing-models-or-vector-stores) for open deletion recovery.
- **Applied verification**: Runs read-only checks, opens both targets and compares the configured model with the target profile first. It also refuses values of `-scope-documents` and `-top-k` with which no sample of this store can prove anything. A failure there preserves prior approval, which is revoked before the scan. The model is called after that, so a refused key or a limit costs the approval. Run `-verify` without `-apply` first, which sends the sample once more.
- **Lost replies and approval**: If a revoke or approval commit reply is lost, the command warns the change may have taken effect. Check `target.state` via inventory. Approval needs usable scoped baseline results per sampled query and a complete scan and sample under the same freeze. Rerun `-verify -apply` with the updated CLI under the same freeze if an earlier CLI recorded same-space approval.
- **Activation**: `-activate -apply` requires current approval and an unchanged digest of eligible documents and revisions. Traffic switches when replicas start with `VECTOR_GENERATION` set to the new generation.

### New Cut of Stored Documents (`scripts/recut`)

Cuts completed documents again from the text in PostgreSQL, with the chunk settings and rules of this release. It reads no original file and repeats no OCR. The vectors can be in PostgreSQL or in [Pinecone](#new-cut-with-pinecone).

```sh
make recut ARGS="-collection manuals"
make recut ARGS="-outdated"
make recut ARGS="-collection manuals -apply -size 256 -overlap 32 -max-embed-calls 20000"
make recut ARGS="-apply -size 512 -overlap 64 -context name -max-embed-calls 20000"
```

First give every replica the new settings or release, because an older one still cuts new uploads in its own way. Run the command from the same release with the environment of the servers. Without `-apply` it writes nothing, asks no embedding provider, and reports what a run would need. Try one collection first.

The command takes one document after the other:

1. It cuts the stored text, or the stored sections of a layout PDF. If this gives the stored chunks and the same [name](configuration.md#names-in-vectors), it goes on to the next document. One that is [outdated](api.md#extraction-version) only because of the splitting gets the current extraction version first, without a request.
2. It keeps the vectors of the chunk texts that the document already has, unless the name changes, and embeds the others. Rows of a [workbook](api.md#excel-workbooks) also need the same sheet and titles, or a vector that has none yet. Before the first request of a run it embeds one stored chunk again. If the result does not fit the stored vector, another model wrote the store, and the run ends without a change. `EMBEDDING_MODEL_CHECK=false` turns this off.
3. It exchanges the chunks and vectors. With PostgreSQL vectors this is one transaction. The document stays completed and in the answers. Only `chunk_count`, `updated_at`, the extraction version and the state of its vectors change.

| Option | Effect |
|---|---|
| `-after` | Continue after this document UUID, the `next_after` of the last report. |
| `-allow-staged` | With `-apply`, go on although another vector index is staged. The changed documents then have to be staged again. |
| `-apply` | Exchange the chunks. |
| `-collection` | Cut only this collection. An empty value names the default collection. |
| `-context` | The expected `EMBEDDING_CONTEXT`, `none` or `name`. Without it, `-apply` stops before it changes a name. |
| `-max-documents` | Documents read in one run, `1000` by default. |
| `-max-embed-calls` | Requests to the embedding provider. The default `0` forbids them. |
| `-outdated` | Cut only the documents that `outdated_extraction=true` lists. |
| `-size`, `-overlap` | Required with `-apply`. They must equal `CHUNK_TOKEN_SIZE` and `CHUNK_OVERLAP`, so that a shell without these variables cuts nothing. |
| `-timeout` | Duration of the run, `30m` by default. |

The report is one JSON object:

| Field | Meaning |
|---|---|
| `busy` | With Pinecone: documents that another command exchanges, or one that was killed less than `PINECONE_TIMEOUT` and 30 seconds ago. They cost nothing. |
| `changed_meanwhile` | Documents that were deleted or cut by another command during the run. |
| `complete` | The run saw all selected documents, and nothing is left. A run with `-after` never sets it: check with a run without `-after` and `-apply`. |
| `cut`, `equal` | Exchanged documents and those that already had the right chunks. Without `-apply`, `cut` counts what a run would exchange. |
| `embedding_calls`, `estimated_tokens` | Requests sent and the text in them. Without `-apply`, the least that a run needs, with the one that compares the model. |
| `failed` | Documents that keep their chunks, each with the reason, such as a text that the provider refuses, a missing right or a file type of a later release. |
| `finished`, `unfinished` | With Pinecone: documents of a killed run whose unused vectors were removed, and documents of this run that still have some. The next run removes them. |
| `names_changed` | Documents in `cut` whose vectors got another name or lost it. Without `-apply`, those that would. |
| `next_after`, `next_step`, `stopped` | The limit that ended the run, and how to go on. |
| `not_completed` | Selected documents that are in work or failed. They are not cut here. |
| `renumbered` | Documents in `equal` that got the current extraction version. Without `-apply`, those that would get it. |
| `replaced_vectors`, `live_vectors` | Replaced rows that still take room in the vector table and its index, and current ones, as PostgreSQL estimates them. |
| `retired_generations`, `staged_generations` | Other vector indexes. |
| `settings` | All settings that decide the chunks. `-size`, `-overlap` and `-context` guard only three, so compare the others with the servers. |
| `text_outdated` | Documents in `cut` and `equal` that stay outdated, because the text itself is old. They have to be [uploaded again](deployment.md#documents-stored-before). |
| `untagged`, `untagged_documents` | With Pinecone: documents that need a new cut and cannot get one, so the run is not `complete`. See [below](#new-cut-with-pinecone). |

- **Interruption**: A limit, a freeze, a signal or a crash leaves each document whole, with its earlier or its new chunks. With PostgreSQL vectors, at most the requests for one document are lost. A limit ends the command with status `0`, an error or a signal with `1`.
- **Names stay without `-context`**: With `-apply`, the run stops with status `1` at the first document whose name would change, before it costs a request. So a shell without `EMBEDDING_CONTEXT` takes no names out. The report says which value of `-context` goes on.
- **One document with an error**: The error names the document. If it comes again, continue with `-after` and the ID of this document, which then keeps its chunks.
- **Outdated texts**: A text is recent enough for a new cut to count as current when no later release changed how files of its type are read, for a PDF with OCR and layout. A text sent as JSON always is. A document without an extraction version never is, nor a text file with [damaged letters](api.md#variant-b-multipart-form-upload) (`�`). Documents in `text_outdated` stay listed. The run still counts as `complete`, because no new cut helps them.
- **Two commands at once**: They leave each document whole, but both pay for the same documents. Run one at a time, or give each its own collection.
- **Queries**: A query that found or used a document at the moment of its exchange can end with [`evidence_changed`](api.md#query-status-codes), in grants mode also with [`forbidden`](grant-catalog.md#disclosure-checks), and can be sent again.
- **Other changes**: A `PATCH` and an upload do not wait for the vectors of an exchange. A deletion and a freeze wait for the document in work, which takes seconds with some thousand chunks.
- **Line boundaries**: No cut records them. A document that is `equal` keeps the line boundaries it has, and one that is cut loses them.
- **Way back**: Nothing keeps the earlier chunks. A run with the earlier settings makes them again and costs their requests again.
- **Other releases**: Each command records the number of its own release. An older server shows a document with a higher number as current, also after a way back. An upload that an older replica completes keeps the lower number, and the next run finds it.
- **Earlier vector index**: A retired index no longer fits the documents that were cut again. Before you go back to it, its catch-up has to stage them. A new embedding model and a new chunk size together cost two passes, one of `make reindex` and one of this command.
- **Database login**: Use the owner of the metadata schema, or the serving login with [one more grant](grant-catalog.md#pgvector-and-generation-privileges).
- **Connections**: The command uses up to two at the same time. With `-apply` it refuses a `DATABASE_URL` with `pool_max_conns=1`.

In PostgreSQL, replaced rows stay in the vector table and in its HNSW index until a vacuum. A new chunk size replaces every row, so have room for the table and the index once more before the run. Measured with 60,000 chunks that fit in memory:

| Replaced chunks | Growth of table and index | Pages read by a search | Recall at 10 |
|---|---|---|---|
| None | None | 701 | 1.000 |
| 30% | 30% | 794 | 0.998 |
| All | 100% | 968 | 0.963 |
| All, then a new index | Table 100%, index none | 714 | 0.982 |

The median time of a search stayed at about 1 ms. A store that does not fit in memory has to read more pages from the disk. When more than a tenth is replaced, `next_step` names two statements for the owner of the table. The first one needs room for another index:

```sql
REINDEX INDEX CONCURRENTLY idx_chunk_vectors_embedding;
VACUUM chunk_vectors;
```

#### New Cut with Pinecone

Pinecone cannot change vectors in one transaction with the chunks. So the command takes up to 8 documents that have their embeddings, or fewer when they have 4,000 new chunks together, and does this for each of them at the same time:

1. It records the change in PostgreSQL and writes the new vectors next to the current ones.
2. It waits until the index shows all of them, up to `INDEX_VISIBILITY_TIMEOUT`. Otherwise it removes them again, and the document keeps its chunks and is listed in `failed`.
3. It exchanges the chunks in one PostgreSQL transaction, which also makes the new vectors the current ones. A search uses only current vectors, so it finds the earlier cut or the new one, never both.
4. It deletes the earlier vectors by their IDs.

The [vector settings](configuration.md#storage-vectors-and-visibility) have to be those of the servers, also `INDEX_VISIBILITY_MODE` and `HOSTED_VECTOR_MANIFEST`. With `-apply`, `INDEX_VISIBILITY_TIMEOUT` must not be `0`.

| Requests to the index | Number for one document |
|---|---|
| Fetches | One for 100 chunks whose text stays the same, and one for each run that compares the model |
| Upserts | At least one for `PINECONE_UPSERT_BATCH_SIZE` new chunks, `100` by default |
| Queries | At least one |
| Deletes | One for 1,000 earlier chunks |

For a short time the index has both cuts of the documents in work, so at most 8 documents twice. With `HOSTED_VECTOR_MANIFEST=true`, the sweeper of the servers later deletes the earlier IDs once more and checks them, with one delete and at least one fetch for 100 of them by default.

With Pinecone, these points add to those above or replace them:

- **Cost of the wait**: In `sample` mode, one query returns the IDs of all new vectors. Pinecone bills a query by the size of the namespace, not by the number of IDs. For a document of 10,000 chunks each answer has about 1.5 MB. The command asks again after 0.2 to 2 seconds until all are there, at most 18 times with the default timeout. In `lsn` mode an answer is small.
- **Large documents**: One query shows at most 10,000 vectors. In `sample` mode the command refuses a document with more chunks and lists it in `failed`, because it cannot see whether all are there.
- **Fewer passages**: Until the exchange, new vectors take places among the hits of a search and are dropped after it. So an answer can have fewer passages for some seconds.
- **Throttling**: After the first answer that the rate is too high, the command sends 4 requests at once instead of 8 for the rest of the run. It repeats a request up to `PINECONE_MAX_ATTEMPTS` times.
- **Interrupt**: After Ctrl-C, `SIGTERM` or `-timeout`, the command stops the embedding, so that it loses the requests for one document, and finishes those that have their embeddings, for 5 minutes at most. A second signal ends it at once.
- **Connections**: While it exchanges vectors, the command holds one connection to PostgreSQL beside those of its pool. A pool with one connection is enough.
- **Kill**: A killed run loses the embeddings of 8 documents at most. No search uses the vectors that it leaves. The next run finds these documents, also with `-outdated`, and removes the vectors. With tagged vectors it can do so after `PINECONE_TIMEOUT` and 30 seconds, and counts them as `busy` before. [`make reconcile`](#orphan-reconciliation-scriptsreconcile) removes the vectors too, but only this command closes the record, and `make reindex` refuses to start before that.
- **Deletion**: A deletion takes a document out of the answers at once, and the command stops its work on it. With tagged vectors, the request can end with `503` `busy` while the command still waits for the index, so send it again. After a kill this lasts for `PINECONE_TIMEOUT` and 30 seconds at most.
- **Freeze**: A freeze waits for the exchange in work, and the run then stops. One that comes between two exchanges costs the embeddings of 8 documents at most.
- **Durable writer barrier**: Each exchange leaves a row in the [journal](deployment.md#attempt-evidence), which refuses a freeze also after the run. In `lsn` mode, [`make reindex ARGS="-settle-writers -apply"`](deployment.md#settle-released-operations) removes the rows. In `sample` mode every row needs the [manual procedure](deployment.md#resolve-an-abandoned-operation), one for up to 8 documents, so use `lsn` mode with this barrier.
- **Documents without tags**: A document stored before the activation of checkpointed deletion has vectors without the ID of an attempt. After an exchange, a deletion could miss a part of them, so the command only counts it in `untagged` and lists it. First [activate checkpointed deletion](deployment.md#activating-checkpointed-deletion), then [replace](deployment.md#documents-stored-before) these documents with new uploads.
- **Held IDs**: Without `lsn` mode, an answer that the rate is too high does not prove that nothing was written. A later deletion then removes the document and [keeps its ID reserved](api.md#checkpointed-deletion).

The tests of this command use an index in memory. They do not show how long a real index needs, what it bills, at which rate it refuses requests, whether it shows all vectors to every later search once it has shown them to one, or whether a fetch returns exactly the written values. So cut one small collection first, and compare some answers. With a disposable staging index, `QUARRY_PINECONE_STAGING_INDEX=<index> PINECONE_API_KEY=<key> go test -v -run TestStagingReplacesTheVectorsOfADocument ./internal/store/pinecone` measures the time and checks the last two points.

### Words of Stored Chunks (`scripts/words`)

Stores the words of every chunk in a table next to the vectors, `chunk_words`, or `chunk_words_<generation>` for a named vector index. The [word search](configuration.md#word-search) reads it. Run the command after turning that search on, for the chunks that were stored before. It needs `VECTOR_STORE=postgres`.

```sh
make words
make words ARGS="-apply"
make words ARGS="-drop -apply"
```

Without `-apply` the command changes nothing and counts the chunks without words. With it, it makes the table if there is none, and adds the missing words in batches of 500 chunks. It asks no model. Searches and uploads go on; an upload that changes one of the 500 chunks waits for that batch.

| Option | Effect |
|---|---|
| `-apply` | Change the database. |
| `-drop` | Remove the table with its indexes and its trigger. The vector table is then as before. |
| `-generation` | Another vector index than the served one. Without it, the command ends with an error if `VECTOR_GENERATION` does not name the index that the database serves. |
| `-timeout` | Duration of the run, `30m` by default. |

The report is one JSON object:

| Field | Meaning |
|---|---|
| `added` | Chunks whose words this run stored. |
| `bytes` | Size of the table with its indexes. |
| `chunks`, `chunks_without_words` | All chunks of the vector index, and those without words, at the end of the run. |
| `complete`, `next_step`, `stopped` | Whether nothing is left to do, how to go on, and what ended the run early. |
| `exists`, `table` | Whether the table exists, and its name. |

- **What counts as a word**: A run of letters and digits, in lower case and with its accents. A number such as `1,234.5` is one word, and `KX-200` is two. No word is shortened or left out. Text in a script without spaces between words, such as Chinese, Japanese or Thai, has no words here.
- **Changes**: The words of a deleted chunk go with it, and a changed text removes its words at once. With `KEYWORD_SEARCH=on`, uploads, a new cut and a reindex store the words themselves. Without it they leave chunks without words until the next run.
- **Time and room**: 34,664 chunks of about 300 words took 34 seconds beside uploads and other work, on a computer with ten cores. The table needs about 2.3 KB for each such chunk.
- **Interruption**: Run the command again. It goes on with the chunks that have no words. The time limit ends it with status `0`, an error or a signal with `1`.
- **Locks**: Making the table waits up to 15 seconds for the uploads in progress, and other uploads wait with it. Removing it also needs a moment without searches. New searches wait with it, and it gives up after 3 seconds for each of the two tables.
- **Database login**: Use the owner of the vector table. A login that is not the owner cannot make the table of words. With `KEYWORD_SEARCH=on`, such logins of the servers, of `make recut` and of `make reindex` need `SELECT`, `INSERT` and `UPDATE` on it, for each vector index that they serve or write. Without the setting they need no new rights.
- **Backup**: A dump of the database holds the table.
- **Dropping a vector table**: PostgreSQL refuses to drop a vector table that has words. Remove them first, with `-generation` for the table of a retired index.

### Language Evaluation (`scripts/langeval`)

Measures whether generated answers match the input question's language (for example, English or Spanish) across a fixed query set, recording token usage and latency:

```sh
go run ./scripts/langeval
go run ./scripts/langeval -tag baseline
go run ./scripts/langeval -tag after
go run ./scripts/langeval -compare baseline,after
```

- **Address and subset**: `-base` sets the service address (default `localhost` port `8081`). `-set` takes `slow` or query IDs such as `Q11,Q13`, and an ID that no query has is refused with exit code `2` before any request.
- **Exit codes**: `0` when the service answered every query. `1` when a query failed (no connection, a status other than 200 or an answer that does not decode) or none was answered; each failure prints its status and message on standard error. `2` for a mistake in the arguments or a report that cannot be read or written. A run that answered nothing writes no report, so it cannot replace a stored one.
- **Exit code of `go run`**: `go run` turns every failure into `1`. Build the command to tell `1` and `2` apart.
- **Counts**: `Grounded` counts answers that contain every required text of a question, over the questions that name one, and reads `not measured` when none does (the built-in set names none). Latencies cover only the queries that the service answered. The 95th percentile is the nearest rank, as in the evidence evaluation, so for 15 queries it is the slowest.
- **Stored reports**: A run replaces the earlier report with the same `-tag`, so give a baseline a name that you do not use again. `-compare` and `-rescore` read the reports of `-out` and refuse a missing tag with exit code `2`. A report of an earlier version is read again from its stored results with the rules above, and its grounded count reads `not measured`, because it also counted questions that name no required text. `-rescore` writes these values back.

### Evidence Evaluation

`go run ./scripts/evidenceeval` replays the frozen fixture in `internal/evaluation` without deployment or credentials, printing JSON. Version 1 has four documents and six queries (including two English–Spanish pairs, two no-answer queries, one document duplicating another's title and text in a separate collection, and one empty-scope query granting zero documents).

#### Hosted targets

Select staging deployments with real model providers and matching retrieval settings where possible, freezing model revisions, embedding dimensions, chunking, relevance and context limits, reranking, output limit and seed where configurable, and recording each target's configuration revision. Supply a JSON array of target objects:

| Field | Value |
| --- | --- |
| `answer_provider`, `answer_models` | Synthesis provider and all routed model identifiers or revisions. |
| `backend` | `postgres` or `pinecone`. |
| `embedding_provider`, `embedding_model`, `dimensions` | Embedding provider, exact model identifier or revision, and output dimensions. |
| `name`, `base_url` | Unique lowercase target name and absolute API base address. |
| `reranker`, `settings_revision` | Reranking model identifier or `off`, and a reference to frozen deployment settings. |
| `token_env` | Environment variable holding the service token; empty for unauthenticated staging. |

```sh
RUN_SMOKE=1 go run ./scripts/evidenceeval --live --create --delete \
  --targets staging-targets.json --baseline current --collection evidence-qa \
  --ledger-dir ./evaluation-ledgers --max-requests 120 --instrument
```

`--k` sets ranked results requested and scored per query, from `1` to `100` (`max_chunks`); deployments return at most their `MAX_CHUNKS_PER_QUERY`, and offline replays use `3`.

Set `EVALUATION_COLLECTION_PREFIX` to the chosen prefix on staging. The evaluator derives fixture IDs from a fresh namespace per target and scopes every query by collection and document allowlist. Keep the ledger directory private; each ledger holds an exclusive process lock and records an invocation receipt and pending identity before submission.

#### Fixture routes and lifecycle

Authenticated `/evaluation/fixtures` routes require `X-Quarry-Evaluation-Fixture` and `X-Quarry-Evaluation-Receipt` (older servers return an ordinary route error) and accept only built-in JSON fixtures. PostgreSQL creates the reservation and receipt with the admitted document in one transaction, and fixture UUIDs stay reserved after deletion so delayed operations cannot hit a replacement.

**Warning:** Before enabling fixture admission, upgrade every API replica, ingest worker and operator cleanup binary sharing the stores, because older binaries can bypass fixture guards. Clean up active fixtures before rolling back an upgraded writer.

Apply the [serving-role upgrade](grant-catalog.md#upgrade-an-existing-serving-role) after migration 019, and grant the staging deployment's serving login receipt access only in the database that sets `EVALUATION_COLLECTION_PREFIX`:

```sql
GRANT SELECT, INSERT, UPDATE ON public.evaluation_fixtures TO quarry_service;
```

- **Status and deletion**: `X-Quarry-Evaluation-State` distinguishes missing, borrowed, owned, retired and durably deleted fixtures. Owned or deleted responses include `X-Document-Incarnation`, which the evaluator pins and sends with the receipt on `DELETE`. Running ingestion defers cleanup.
- **Bound vector store**: Workers and cleanup use the store bound at fixture admission (including the resolved Pinecone index and its default namespace), deleting only that namespace's entries for the fixture ID and never sweeping a namespace named after the document. On `store_mismatch`, restore the original vector configuration and retry. Offline fake mode refuses fixture admission because memory vectors cannot outlive the process; use PostgreSQL vectors or Pinecone.
- **Recovery**: Lost or failed replies retain the ID until receipt-qualified recovery confirms the outcome. For an absent or borrowed pending submission, the evaluator sends `X-Quarry-Evaluation-Reconcile: absent` without an incarnation, retiring admission atomically without affecting an ordinary document at that ID and blocking delayed admission. If admission already won, recovery records the owned incarnation for later deletion.

`--delete` uses the remaining shared cap, and the report lists the ledger path and IDs still pending or accepted. For later cleanup, pass a target file containing only the matching deployment and its own explicit cap (`<ledger-file>` is the recorded ledger path):

```sh
RUN_SMOKE=1 go run ./scripts/evidenceeval --delete \
  --targets cleanup-target.json --cleanup <ledger-file> --max-requests 16
```

#### Request budget and diagnostics

Each preflight, ingest, status check, query and delete consumes one operation before dispatch over fresh HTTP/1 connections with no automatic retries. Polling uses `--poll-deadline` (default `30s`) per accepted document within the absolute cap. Deployment-side provider calls, retries and prices are unmeasured (response synthesis usage is reported separately when available); positive `--max-tokens` or `--max-spend` stops before dispatch because full provider cost cannot be bounded through the API.

With [`EVALUATION_COLLECTION_PREFIX`](configuration.md#environment-variables) set, the staging diagnostic is available on generated JSON responses. `--instrument` requests excerpt matches by supplying the fixture namespace and invocation receipt. For a nonempty explicit fixture allowlist, the service verifies active reservation, receipt and current incarnation for every ID, checks retained chunks in the same snapshot, and returns `X-Quarry-Evaluation-Evidence` (never including snippet text); an empty allowlist discloses no matches.

`X-Quarry-Evaluation-Evidence` is unpadded base64url JSON with span IDs, 1-based excerpt numbers and retained excerpt lengths in runes. An empty array indicates an observed response with no matching span; an absent or invalid observation leaves coverage unmeasured.

Hosted results require a successful scoped answer and matching `X-Quarry-Evaluation-Execution` and `X-Quarry-Evaluation-Upstreams` (authenticated TLS origins for embedding and synthesis) over certificate-verified TLS. Public OpenAI and standard regional Bedrock Runtime origins are recognized; compatible endpoints without recognized provenance are labeled `live_unverified`, and fake deployments `offline`.

#### Report metrics and annotation

Per target and query slice, the report includes:

- **Retrieval and coverage**: Gold-document recall at K (unique relevant documents in the first K returned chunks in service order), preview span recall (verbatim labeled spans in public previews) and post-trim coverage (staging observation only, including matches beyond the public preview).
- **Latency and visibility**: p50 and p95 from completed requests; visibility requires a current scoped chunk matching the fixture body (failed or censored visibility still leaves completed fixtures eligible for quality queries). Client-observed delay starts at the first completed status response; completion-event bounds add PostgreSQL completion age bounded by status round trip, with separate censor bounds and unmeasured event timing when clock observation is unavailable.
- **Rates and comparisons**: Numerators, denominators, descriptive Wilson intervals, and error/result counts showing denominator membership. Publish planned sample size, per-target result counts and matched-query baseline before drawing conclusions (paired queries and the small corpus limit generalization). Paired coverage and human-judgment rates use shared measured queries with a separate sample count.

To label generated claims, opt in with `--include-snippets` (required on output commands for raw answers and previews). Review each answer against authorized passages and frozen accepted answers, counting atomic factual claims, marking unsupported claims, independently recording gold-answer or abstention match in the requested language, and omitting observations lacking sufficient evidence. Save a JSON array with `target`, `query`, `response_sha256`, `claims`, `unsupported` and `accepted` for each reviewed observation, then update the reported human-label rates without contacting the deployment:

```sh
go run ./scripts/evidenceeval --annotate-report results.json --reviews labels.json
```

### End-to-End Simulation (`scripts/simulate`)

Exercises sequential client interactions against a running instance (health checks, JSON ingestion, upload identity, query modes and deletion), expecting the [`INGEST_CONTENT_DEDUP`](configuration.md#environment-variables) `collection` policy. Scenarios fail if a request cannot be sent, returns an unexpected status or returns an undecodable body:

```sh
go run ./scripts/simulate/main.go
```

When the service uses `off`, pass `INGEST_CONTENT_DEDUP=off` so the simulation verifies the additional upload gets its own ID and deletes it:

```sh
INGEST_CONTENT_DEDUP=off go run ./scripts/simulate/main.go
```

- **Address**: The instance is at the address that local clients use for the listener that `SERVER_HOST` and `SERVER_PORT` configure (an empty or unspecified host means the loopback address), and at `localhost` port `8081` when neither is set. `-base <address>` names another instance and takes precedence. A redirect is not followed, so the service token reaches only this address.
- **Cleanup**: The run deletes the guide, the incident report and the private repeat under `off`, also when a scenario fails or an interrupt or termination signal stops it.
- **Cleanup failures**: `[CLEANUP]` lists each deletion and `NOT DELETED <id>` names each document that could not be deleted. The run then exits with `1`, even if every scenario passed.
- **Other documents**: The run deletes only what it created. Its texts carry a mark of their own, so the service never matches them with a document of another client or of a second run. Before the first ingest it also lists the existing documents (up to 100,000, otherwise it stops) and never deletes one of them.
- **Lost answers**: When an upload gets no answer, the run prints the mark, because the service may have kept the document.

When `.env` in the working directory defines `DATABASE_URL`, the simulation also verifies stored status and `doc_type` via PostgreSQL (without `DATABASE_URL`, the check is skipped):

- **Schema and query errors**: If `.env` also defines `DATABASE_SCHEMA`, the check binds to that schema like maintenance commands and reads its `documents` table (invalid or unmigrated schemas fail; process env `DATABASE_SCHEMA` is ignored). Invalid connection settings (for example zero or negative `pool_health_check_period`) or unreachable databases fail.
- **Document check retries and errors**: A status other than `completed` is re-read once after a wait; a still-missing document fails as `document not found in DB`, and a failed read fails as `document query failed` with failure class and SQLSTATE (or scan failure), never server message or connection settings.
- **`.env` parsing**: Follows Compose rules, skipping other keys' values (including multi-line quoted values), stripping one pair of matching single/double quotes and `\'` inside single quotes, and ignoring a leading UTF-8 byte order mark.
- **Rejected `.env` syntax**: Unclosed quotes anywhere; trailing `export` followed only by non-newline whitespace at EOF; invalid key characters outside letters, digits, `_`, `.`, `-`, `[` or `]` (such as a leftover quote or space); multi-line or trailing-text `DATABASE_URL` or `DATABASE_SCHEMA`; repeated keys; keys followed by `:` or without `=`; spaces around `=` (including tab, vertical tab or no-break space); inline comments; and `$` or `\` outside single quotes.

---

## Offline Fake Mode Internals

### Start in offline mode

Offline mode tries the API without a model server. The embedder and the answer generator are deterministic stand-ins, and the vectors are a hash of the text, so the order of the results means nothing unless a query repeats a passage exactly. The vectors stay in memory: after a restart documents still show as completed while queries find nothing. Only PostgreSQL has to exist; see the offline entry of the [deployment prerequisites](deployment.md#required-external-services).

From the source code, start PostgreSQL, then the service:

```sh
docker run --detach --name rag-dev-db \
  --env POSTGRES_DB=rag \
  --env POSTGRES_USER=rag \
  --env POSTGRES_PASSWORD=rag \
  --publish 127.0.0.1:5432:5432 \
  postgres:16.13-alpine3.23
export GO_RAG_FAKE_MODE=true
export DATABASE_URL="host=127.0.0.1 port=5432 user=rag password=rag dbname=rag sslmode=disable"
export SERVICE_TOKEN="dev-token"
export SERVER_HOST=127.0.0.1
go run ./cmd/server
```

Without the source code, replace the last line with `GOBIN="$PWD" go install github.com/Victoroide/quarry-rag/cmd/server@latest` and `./server`. In another terminal, set `QUARRY_SERVICE_TOKEN=dev-token` for the examples of the [README](../README.md#usage), and run `curl localhost:8081/readyz`, which answers `{"status":"ready"}`.

With the local stack, take the files as the [README](../README.md#get-the-files) does and write `.env.local` with the image and the two secrets only. If the file exists, the commands leave it as it is and start its stack. If [an earlier stack](../README.md#look-for-an-earlier-stack) ran on this computer, start a [second one](deployment.md#run-a-second-stack) beside it. Offline mode is the default of the stack when no model name is set. The first line of [`server check`](deployment.md#check-the-setup) then says that answers and search results mean nothing:

```sh
hex() { head -c "$1" /dev/urandom | od -An -vtx1 | tr -d ' \n'; }
if [ -e .env.local ]; then echo '.env.local exists and stays as it is.'; else (umask 077; printf 'QUARRY_IMAGE=%s\nQUARRY_POSTGRES_PASSWORD=%s\nQUARRY_SERVICE_TOKEN=%s\n' "${image:?is empty, name it again}" "$(hex 24)" "$(hex 32)" > .env.local); fi
docker compose -f docker-compose.local.yml --env-file .env.local up -d --wait
```

To use a model server after offline mode, start a [second stack](deployment.md#run-a-second-stack) and upload the documents there. The stack of offline mode keeps its documents, but it never stored their vectors, so [a model server does not find them](deployment.md#old-documents-and-new-settings).

### Implementation Architecture

- `memory.FakeVectorStore` keeps vectors in a thread-safe Go map and computes cosine similarity in memory.
- `embedder.FakeEmbedder` hashes input text to produce deterministic embeddings at the configured `EMBEDDING_DIMENSIONS` (constructor falls back to 1,024 for nonpositive arguments; server startup validates the dimension first).
- `llm.FakeConverser` returns local responses.
- Multipart ingestion decodes recognized plain text in process; PDF, DOCX, DOC, PPTX, XLSX, EML, ODT and ODS use the [isolated parser](architecture.md#extraction-boundaries) by default. Offline ingestion skips OCR and retains no original files.
- The service applies its normal migrations to the [metadata database](deployment.md#postgresql-metadata-and-chunk-store).

Durable ingestion tests use disposable PostgreSQL databases and the offline vector store to cover restart recovery, terminal failures, deletion during processing, NUL handling and source upload failures; lease and atomic acceptance tests live in `internal/store/postgres/jobs_test.go`.

The offline vector store enforces hosted per-record limits: flat metadata values must be strings, numbers, booleans or string lists; serialized metadata (including chunk text and required hosted fields) must fit within 40,960 bytes; and vector IDs must fit within 512 bytes. The first stored embedding fixes the index dimension across all namespaces, filtered queries accept at most 10,000 results, and upserts have no per-call batch limit because the hosted adapter batches requests. Offline writes are immediately consistent; the hosted index is eventually consistent.
