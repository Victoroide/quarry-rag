# Deployment

## Logging

The service emits JSON logs to stderr at the minimum severity set by [`LOG_LEVEL`](configuration.md#environment-variables). Each access log includes `method`, `path` (without query string), `status`, `bytes` (response body bytes written), `duration_ms` (elapsed handling time in milliseconds), `remote_addr` (connecting peer including port) and `request_id`. A method longer than 32 bytes or a path longer than 512 bytes is cut and followed by its size, as in `...[600 bytes]`.

The `X-Request-ID` response header carries the correlation value. Logs written with a request context include `request_id`; startup and other context-free logs omit it. Fatal startup and server errors are logged as one JSON line at `ERROR` severity before exiting non-zero, including configuration failures; graceful shutdown logs the stop signal and completion. In `AUTHZ_MODE=grants`, access logs record route templates (such as `/documents/{doc_id}` or `unmatched`) instead of raw path UUIDs, and query and ingestion logs omit document IDs, S3 keys, signed URLs, prompts and text excerpts.

A caller that leaves is not a failure: a query it abandons, and a read of the document list, a status or a file address, is logged at `INFO` (`query canceled by the caller` for a query). A stop of the service, an expired query time limit and a failed provider stay at `ERROR`.

Recovered panics are logged at error severity with a stack trace. A panic before a response starts produces a JSON `500` and an access log with status `500`. If headers or a partial body were already sent, recovery preserves that response and records its original status. Aborted handlers propagate to the HTTP server without a recovered panic error.

## Metrics

Set [`METRICS_ADDR`](configuration.md#environment-variables) (for example `127.0.0.1:9090`) to serve `GET /metrics` separately from the API. Bind it to a private interface and never expose it publicly; container port publishing must preserve private access. Because the listener has no service-token authentication, restrict monitoring access with network policy or firewall rules. It uses bounded HTTP timeouts. See [Metrics](configuration.md#metrics) for series, labels and histogram buckets.

## Tracing

Select the OTLP exporter and set a collector's HTTP trace endpoint using the [tracing settings](configuration.md#tracing). For LangSmith, enable its destination, supply an API key and optionally set a project and the region's or self-hosted API address shown in LangSmith; direct export needs no collector. In an agent-based LangSmith workspace, set the project to the target agent environment's tracer session name because traces are addressed by project.

Content capture sends prompts, questions, document excerpts, embedding inputs and answers outside the process; enable it only for data allowed at every configured destination. Without it, query spans carry byte counts and a short digest instead of question text, while model spans keep model settings and token counts. Export failures log a warning without credentials or response bodies, and LangSmith HTTP failures log only the response status code.

Control export volume with the configured sampler: parent-based sampling follows incoming W3C trace context, and ratio sampling reduces new traces. Because LangSmith discards spans whose parent it never receives, a request continuing an incoming trace exports to LangSmith as a root span in the same trace; generic OTLP keeps the caller's parent. Spans carry request IDs as attributes. Ingestion acceptance and background processing create separate traces correlated by `document_id`. Health probes and unparented database polling create no traces. Pending spans flush at the end of [graceful shutdown](architecture.md#graceful-shutdown-sequence).

### Langfuse

Langfuse, self-hosted in version 4 or hosted, reads the generic OTLP/HTTP export, so the service needs no library of Langfuse. This setup was run against a self-hosted Langfuse 4.105.0. Create a project in Langfuse, then take its secret API key from the API key settings and its project ID from the general settings. In `.env.local` of the [local stack](#local-compose-stack):

```sh
QUARRY_OTEL_TRACES_EXPORTER=otlp
QUARRY_OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf
QUARRY_OTEL_EXPORTER_OTLP_ENDPOINT=<Langfuse address>/api/public/otel
QUARRY_OTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20<secret key>,langfuse-project-id=<project ID>,x-langfuse-ingestion-version=4
```

Outside the local stack, use the same settings without the `QUARRY_` prefix. The service appends the trace path to the address. The `%20` is the space of the header value, which these settings percent-encode.

The last header makes spans appear at once; without it Langfuse documents a delay of up to 10 minutes. A service in a container reaches a Langfuse on the same host through the host's name for containers, as it reaches [the model server](#local-model-server).

Each question is one trace named after its route, `POST /query`, with about 25 spans, most of them database statements. What appears:

| In Langfuse | What the service sends | Appears |
| --- | --- | --- |
| Steps of a question | One span per stage (`query.routing`, `query.retrieval`, `query.synthesis`) with its own start and end | Yes, as a tree under the route span |
| Model | `gen_ai.request.model` of each model call | Yes: `chat` spans are generations and `embeddings` spans are embeddings |
| Tokens | The input and output tokens the provider reports | Yes, with a total, when the provider reports them |
| Cost | Nothing: the service does not know prices | Only for a model name that Langfuse has a price for; add a model definition for any other |
| Times | Start and end of every span | Yes |
| Failure | Span status Error and the error text, on the failed call and its stage; on the route span for a status of 500 or higher | Yes, level `ERROR` |
| Uploads | A separate `ingest.job` trace per document, with a span for each stage | Yes, as its own trace |
| Question and answer | Only with content capture on | Not with the default settings |
| User and session | Nothing: the service has no end-user identifier | No |

Everything else the service records, such as the `quarry.*` attributes, shows under the metadata of each span and cannot be used as a filter. The route span has no input and output, so the trace list shows none; the text is on the spans that handle it. A streamed answer that fails after it began has status 200, so its route span shows no error. A request that continues a trace of its caller keeps the caller's span as its parent, and Langfuse then shows the route span without a root above it.

What leaves the process with the default settings: route names, model names, token counts, finish reasons, request IDs, document IDs, the statements of PostgreSQL queries without their values, the length and a short digest of each question, and the text of an error. No question, excerpt, prompt, embedding input or answer is sent. An error text can name a host or an uploaded file. It leaves out the message of an AWS service and the details of a file that cannot be read, because both can quote content.

[`OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT=true`](configuration.md#tracing) adds them. The model span then shows the prompt and the answer, `query.synthesis` the question and the answer, and the `embeddings` span its text. The excerpts are in the metadata of `query.retrieval`.

A model span carries the text in the older indexed attributes and in `gen_ai.input.messages`, `gen_ai.output.messages` and `gen_ai.system_instructions`, which is about twice its size; Langfuse shows the older form. The setting stays off in grants mode, which also leaves out identifiers and reduces errors to a fixed text.

## Container Image

The [Dockerfile](../Dockerfile) builds a minimal, non-root Alpine Linux runtime image.

### Build Stages

Every `FROM` line pins its base image by multi-platform index digest so scanners see each pin without resolving build arguments. The `base` and `build-base` stages repeat the same Go image reference; a unit test keeps them identical. Dependabot updates the tag and digest on each line together.

1. **`base`**: Uses the pinned Go image for the requested platform, installs `gcc`, `musl-dev` and `git`, and downloads Go modules for `test` and `lint`.
2. **`test`**: Runs `go vet ./... ./.github/scripts/testreport` and `go test -short ./... ./.github/scripts/testreport -count=1 -race`; Docker-backed tests run on the host or CI runner.
3. **`lint`**: Compiles and runs `golangci-lint` (v2.15.0) against `.golangci.yml`.
4. **`builder`**: Uses a native build-host stage with a cached module layer to cross-compile the statically linked binary for the target platform and collect Go standard library and linked module license and notice files.
5. **`runtime`**: Uses the pinned Alpine Linux image for the target platform, installs CA certificates and timezone data, creates system user and group `app` (UID/GID `10001:10001`), copies the server binary with embedded migrations, copies the three Compose files of the [local stack](#local-compose-stack) into `/usr/share/quarry-rag`, and sets the non-root user.

Multi-platform builds compile each architecture natively; only `runtime` runs on the target platform and needs emulation when it differs from the build host.

For host verification, run `make vet`, `make lint` and `make test` with the local Go toolchain; the full suite needs Docker. See [`make ci`](development.md#test-suites) for the combined checks.

Build the runtime image:

```sh
docker build --target runtime -t quarry-rag:local .
```

Run the container with an environment file:

```sh
docker run -d \
  --name quarry-rag \
  --user 10001:10001 \
  --env-file .env \
  --stop-timeout 75 \
  -p 8081:8081 \
  quarry-rag:local
```

Compose runs the application container alone against a database and services that you provide: copy `.env.example` to `.env` if you have no `.env` yet, set the required variables from the [prerequisite matrix](#required-external-services) and a [service token](configuration.md#environment-variables), and run `docker compose up --build -d`. The container publishes the port that `SERVER_PORT` names, 8081 when it is empty.

By default Docker kills a container ten seconds after `docker stop`, which can interrupt a job. `--stop-timeout 75` and the `stop_grace_period: 75s` of both Compose files give the [shutdown](#graceful-shutdown) its time with the default drain delay, plus 10 seconds of room. Raise them by the same amount when you raise `SHUTDOWN_DRAIN_DELAY`.

In a container, including one started from `docker-compose.yml`, leave [`SERVER_HOST`](configuration.md#environment-variables) empty. A set value stops Docker port publishing and the container health check from reaching the server.

`docker-compose.yml` publishes `SERVER_PORT` of the container on the same port of the host, 8081 when the setting is empty or missing. A `SERVER_PORT` exported in the shell wins over the one in `.env`, for the published port and for the server. With `docker run`, publish the port that `SERVER_PORT` names, for example `-p 9090:9090`.

Restrict host reachability with `-p 127.0.0.1:8081:8081`. `docker-compose.yml` publishes the port on every address of the host; write `127.0.0.1:` before the two ports under `ports` when only this machine needs it, as `docker-compose.local.yml` does. When you run the server directly on a host, set `SERVER_HOST=127.0.0.1` (or `::1`) to accept local connections only, especially in offline mode without service tokens.

An entry in `docker-compose.override.yml` is added to that list, and a second entry for the same port fails with `address already in use`; write `ports: !override` there to replace the list.

Releases before 0.5.0 ignore `SERVER_HOST` and listen on every interface. Before you go back to one, close the port in the host firewall, or run the release in a container with `-p 127.0.0.1:8081:8081`.

### Files that Settings Name

These settings name a file that the image does not hold: `AUTHZ_JWKS_FILE`, `ROUTING_PROFILE_FILE`, `EMBEDDING_INPUT_PROFILE`, `CITATION_SUPPORT_CALIBRATION_FILE` and `NO_EVIDENCE_CATALOG_FILE`. An embedding input profile also names a tokenizer artifact, which the server looks for next to the profile unless the path is absolute. `DATABASE_URL` can name `sslrootcert`, `sslcert`, `sslkey` and `passfile` files. When a setting is in use, a missing or unreadable file stops the start.

Put the files in one directory, mount it read-only, and write the path inside the container in the environment file. `docker compose up` merges `docker-compose.override.yml` with `docker-compose.yml`:

```yaml
services:
  app:
    volumes:
      - ./settings:/etc/quarry:ro
```

In `.env`, the path is the one inside the container:

```dotenv
ROUTING_PROFILE_FILE=/etc/quarry/routing-profile.json
```

With `docker run`, add `-v "$PWD/settings:/etc/quarry:ro"`. The local stack does not read the override file by itself: write `QUARRY_ROUTING_PROFILE_FILE` in `.env.local` and add `-f docker-compose.override.yml` after `-f docker-compose.local.yml` in every command.

Git and the image build ignore the directory `settings` and the override file. Keep private keys out of any other directory of the checkout, because the build copies it.

The image runs as user `10001`. On Linux a bind mount keeps the owner and mode of the host, so a file of mode `0600` or a directory of mode `0700` that belongs to your own login is unreadable there; Docker Desktop for macOS shows the files as owned by the user of the container. Give the directory the mode `0755` and a file without secrets the mode `0444`, and give a private key the owner `10001:10001` and the mode `0400`.

The server reads `AUTHZ_JWKS_FILE` again while it runs and refuses it when group or others can write it. The log then names the [failed check](grant-catalog.md#trust-key-file). Keep a copy of every file with the settings, as [What to Back Up](backup-restore.md#what-to-back-up) lists.

### Local Compose Stack

[docker-compose.local.yml](../docker-compose.local.yml) runs the service with a digest-pinned PostgreSQL and pgvector image. The [README](../README.md#quick-start) takes it from the image and starts it. The image of every release holds the file of its own version.

Settings come from `.env.local`, passed with `--env-file`. The stack passes every setting of [Configuration](configuration.md#environment-variables) under its name with the prefix `QUARRY_`: `QUARRY_QUERY_TIMEOUT` sets `QUERY_TIMEOUT`. `QUARRY_FAKE_MODE` is the one shorter name; it sets `GO_RAG_FAKE_MODE`. A name that does not match a setting, or has no prefix, is ignored. Variables exported in the shell for other tools therefore cannot change the stack, and `.env` is not read. A `QUARRY_` variable exported in the shell wins over `.env.local`.

The project name is `quarry-local` in every directory. The stack therefore shares no container, image or volume with `docker-compose.yml`, but two directories share one stack unless one has [a name of its own](#run-a-second-stack).

- `QUARRY_POSTGRES_PASSWORD` and `QUARRY_SERVICE_TOKEN` are required. The stack refuses to start when either is missing or empty.
- `QUARRY_FAKE_MODE` defaults to `true`, which is [offline mode](development.md#start-in-offline-mode). The README sets it to `false`. Keep that line in a stack with documents: offline mode finds none of them, and it completes waiting uploads without storing their vectors.
- `QUARRY_IMAGE` is empty by default, which builds the checkout; that is for developers. The README sets it to a published image, which compiles nothing; see [Run a published image](#run-a-published-image).
- `QUARRY_OPENAI_CHAT_MODEL` and `QUARRY_OPENAI_EMBEDDING_MODEL` are empty by default. A provider is `openai` when its model name is set, so offline mode needs neither. `QUARRY_LLM_PROVIDER` and `QUARRY_EMBEDDING_PROVIDER` name another provider.
- `QUARRY_OPENAI_BASE_URL` defaults to port 11434 on the host, and `QUARRY_OPENAI_API_KEY` is empty by default.
- `QUARRY_RERANK_BASE_URL`, `QUARRY_RERANK_MODEL` and `QUARRY_RERANK_API_KEY` are empty by default, which leaves [HTTP reranking](configuration.md#http-reranking) off. Set the address and the model together; the key is optional.
- `QUARRY_EMBEDDING_DIMENSIONS` defaults to `1024`.
- `QUARRY_SERVER_PORT` defaults to `8081`. The stack publishes that port on `127.0.0.1` and asks it for the health check. The database publishes no port.
- `QUARRY_VECTOR_STORE` and `QUARRY_DATABASE_URL` default to PostgreSQL and the `db` service of the stack.
- `QUARRY_OPENAI_EMBEDDING_BASE_URL` and `QUARRY_OPENAI_EMBEDDING_API_KEY` are empty by default, which sends embeddings to `QUARRY_OPENAI_BASE_URL`. An address needs `QUARRY_OPENAI_EMBEDDING_MODEL`, because the `openai` provider needs a model; without it the service does not start.

When the service does not become healthy, `up --wait` prints only that the container is unhealthy, and Docker keeps restarting it. Read the cause with `docker compose -f docker-compose.local.yml --env-file .env.local logs app`:

- `missing required environment variables: [AWS_REGION]` means offline mode is off and a model name is empty. Set both names.
- `SQLSTATE 28P01` means the password differs from the one in the database. The database keeps the password that was set last, at first the one the volume was created with. The documents are still there. Give the database the password of `.env.local` with the commands of the [README](../README.md#if-something-fails), or put the old value back. If the service then still does not start, see [Old documents and new settings](#old-documents-and-new-settings).
- `invalid connection URI` or `host name lookup failed` means the password has characters that a connection address does not allow. Use a hexadecimal password.
- `RERANK_MODEL requires RERANK_BASE_URL`, `RERANK_API_KEY requires RERANK_BASE_URL` or `RERANK_MODEL must name a model` means the rerank settings are incomplete. Set the address and the model together; the key needs both.

#### Run a published image

The [README](../README.md#get-the-files) prints the Compose file from the image and names the image in `.env.local` as `QUARRY_IMAGE`. Compose pulls an image that is not on the machine, so the first start downloads 36 MB and compiles nothing. Check the tag: where a checkout is present, Compose builds the source under that name when the pull fails, and in an empty directory the start fails because no `Dockerfile` is there.

The image holds three files under `/usr/share/quarry-rag`: `docker-compose.local.yml` and, for [Tika](#tika-in-the-local-stack), `docker-compose.tika.yml` and `docker-compose.tika.json`. The check of the image compares them with the repository. No file needs another one beside it except the Tika file, which reads the JSON file. Print the two for Tika the same way, with `image` as in the README. This replaces both files, so first keep a copy of your own [languages and limits](#limits-and-languages-of-tika). If the image cannot be read, they stay as they are:

```sh
for file in docker-compose.tika.yml docker-compose.tika.json; do docker run --rm --entrypoint cat "$image" "/usr/share/quarry-rag/$file" > "$file.new" && mv "$file.new" "$file"; done
```

Name a version, not `latest`. The `latest` tag moves to each new release, so the file that you took from it once would no longer fit a later pull. The image runs as user `10001:10001` and mounts nothing from a checkout. To upgrade, name the new version and take the files again ([Upgrade the local stack](#upgrade-the-local-stack)).

#### Change the database password

Change the password in the running database first. Use a hexadecimal value, for example from `openssl rand -hex 24`. The command asks for it twice and does not show it:

```sh
docker compose -f docker-compose.local.yml --env-file .env.local exec db psql -U rag -d rag -c '\password rag'
```

Then set `QUARRY_POSTGRES_PASSWORD` in `.env.local` to the same value and run `docker compose -f docker-compose.local.yml --env-file .env.local up -d --wait`. The documents stay in the volume. In offline mode, queries find nothing after this restart.

If `.env.local` already has the new password, the commands for `SQLSTATE 28P01` in the [README](../README.md#if-something-fails) take it from there. They need no old password, because the database trusts a login inside its container.

#### Old documents and new settings

A new `.env.local` can meet a database that an earlier stack left. The documents stay in every case below, also when the service does not start:

| The documents were stored with | What happens at the start | What to do |
|---|---|---|
| The same embedding model and size | An older database is migrated, as in an upgrade | Follow the [upgrade](#upgrade-the-local-stack), which begins with a backup |
| Another size | The service restarts, and the log says `embedding dimension mismatch` with the stored size | Configure the old model and size |
| Another embedding model of the same size | The service restarts, and the log says `the configured embedding model did not write the stored vectors` | Configure the old model |
| Offline mode | The service lists the documents, but no question finds them, because their vectors were never stored | Upload them to a [second stack](#run-a-second-stack) |

The settings are `QUARRY_OPENAI_EMBEDDING_MODEL` and `QUARRY_EMBEDDING_DIMENSIONS`. Another chat model needs no change. To move to a new embedding model, start a [second stack](#run-a-second-stack) with it and upload the documents there, or keep the stored texts with a [reindex](#reindex-procedure). A reindex needs the source code and a connection to the database, which the stack does not publish.

#### Run a second stack

A stack takes its name from `COMPOSE_PROJECT_NAME` in `.env.local`. The [README](../README.md#look-for-an-earlier-stack) has the line that adds a name and a port. With the name `quarry-demo` the documents are in the volume `quarry-demo_pgdata`, and the first stack keeps its own. Every command of this guide then works in the directory of the second stack without `-p`.

- **Order of the names:** `-p` wins over an exported `COMPOSE_PROJECT_NAME`, which wins over the one in `.env.local`, and that wins over `name:` in the Compose file. This was tried with Compose 5.7.0 and read in the source of 2.5.0. An exported value counts even when it is empty, and the name is then `quarry-local` again, so run `unset COMPOSE_PROJECT_NAME` first. `docker compose -f docker-compose.local.yml --env-file .env.local config` prints the name in its first line.
- **Terminal:** An exported `QUARRY_SERVICE_TOKEN` wins over `.env.local` too, so use one terminal for each stack.
- **Models:** On Linux the second stack downloads the models again (3.0 GB) into its own volume, and two running stacks need the memory for the models twice. To save the memory, stop the first stack with `down`, which keeps its documents and models. On macOS both stacks use the one Ollama on the host.

#### Upgrade the local stack

Run the commands in the directory that holds the `.env.local` of the stack. If that file is lost, take the files and write new settings as the [README](../README.md#get-the-files) does, and correct the [embedding model and size](#old-documents-and-new-settings) if the documents have others. Then give the database the new password with the commands for `SQLSTATE 28P01` in the [README](../README.md#if-something-fails).

1. Read the changelog entries between your version and the new one, as [Upgrade](#upgrade) says. Back up as [Back up the local stack](backup-restore.md#back-up-the-local-stack) describes.

2. Stop the app container, so that no old version runs against the database while the new one migrates it:

   ```sh
   docker compose -f docker-compose.local.yml --env-file .env.local stop app
   ```

3. Name the new version, take the Compose file of that image, and write the name into `.env.local`. If the image cannot be read, both files stay as they are:

   ```sh
   image=ghcr.io/victoroide/quarry-rag:0.25.0
   docker run --rm --entrypoint cat "$image" /usr/share/quarry-rag/docker-compose.local.yml > compose.new &&
     mv compose.new docker-compose.local.yml &&
     (umask 077; { grep -v '^QUARRY_IMAGE=' .env.local; printf 'QUARRY_IMAGE=%s\n' "$image"; } > .env.new && mv .env.new .env.local)
   ```

4. Start the release. On Linux with the [models in the stack](#models-in-the-stack-linux), add `--profile models`, or the old model server keeps running. The command exits with `0` when the app is healthy, which includes its migrations:

   ```sh
   docker compose -f docker-compose.local.yml --env-file .env.local up -d --wait
   ```

5. Run [`server check`](#check-the-setup). No line may say `FAILED`. After a restore, also [check the local stack](backup-restore.md#check-a-local-stack).

To go back, first check the points of [Going back](#going-back). Then name the previous version and repeat steps 3 and 4. The images up to 0.20.0 hold no Compose file: for those keep the newer file, change only `QUARRY_IMAGE` in `.env.local`, and repeat step 4. The database keeps the schema of the newer release, and an older release starts on it ([What stays the same](#what-stays-the-same)). If the changelog entry says that the older release cannot work with the new schema, [restore the backup into a new stack](backup-restore.md#restore-into-a-new-local-stack).

A stack that was started from a checkout can change to the image: do steps 1 and 2 in the checkout, copy `.env.local` into an empty directory and go on there with step 3. The volumes belong to the project `quarry-local`, so the documents stay.

Developers who run a checkout leave `QUARRY_IMAGE` empty and use `up --build` in step 4, which builds the checkout as it is. After `git pull` on `main` that is the unreleased branch, not a release; check out a tag first, with `git fetch --tags && git checkout v0.25.0`.

### Local Model Server

This example runs chat and embeddings on your own machine with Ollama, so documents and questions stay there. One Ollama address serves both `/v1/chat/completions` and `/v1/embeddings`, which matches the single `OPENAI_BASE_URL` the service uses. Any server with those two routes works the same way; [OpenAI-compatible providers](#openai-compatible-providers) lists what the service sends.

| Role | Model | Download | Licence |
|---|---|---|---|
| Chat | `qwen3:4b-instruct` | 2.5 GB | Apache-2.0 |
| Embeddings | `qwen3-embedding:0.6b` | 639 MB | Apache-2.0 |
| Reranking (optional) | `qwen3-reranker-0.6b-q8_0.gguf` | 639 MB | Apache-2.0 |

Use the `0.6b` tag for embeddings: it returns 1024 values, while the `latest` tag is a larger model. With an 8,192-token context window, the chat model takes about 4 GB of memory and the embedding model about 2 GB.

Choose where the models run:

- On Linux, the stack starts Ollama in a container: see [Models in the stack](#models-in-the-stack-linux).
- On Linux with Ollama already running on the machine: see [Ollama on the Linux host](#ollama-on-the-linux-host).
- On macOS, run Ollama on the host, because a container there cannot use the graphics processor: continue with [Before you start](#before-you-start).

#### Models in the stack (Linux)

The [README](../README.md#start-on-linux) has the commands. They need Docker Engine with the Compose plugin: `docker compose version` must print a version, and your user must be allowed to run `docker`. The machine needs no Docker Desktop, Go or Ollama. It needs 6 GB of free memory, 15 GB of disk, and port 8081 free. The commands use `curl`.

The model server in the stack does not use a graphics processor. To use one, run [Ollama on the host](#ollama-on-the-linux-host). These steps were tried on an x86 machine with Docker running as root. The images exist for ARM too, but ARM, rootless Docker and a network with a proxy were not tried.

`QUARRY_SYNTHESIS_CONTEXT_TOKENS=2400` keeps the prompts short. Without a graphics processor, reading the default of 4,000 [excerpt tokens](configuration.md#excerpt-tokens) can take longer than the time limit of an answer. The README writes this line on Linux and on a Mac with an Intel processor.

`--profile models` adds two services. `ollama-pull` downloads the two models into the volume `ollama` and ends; it skips a model that is already there. If a download fails, run the start command again. `ollama` starts after it. The model server publishes no port. The service reaches it as `ollama`, and programs on the machine itself can reach the address of its container. Give `--profile models` to every later command that should include it, such as `logs ollama` and `down`. `down` keeps the documents and the models; [Stop and clean up](#stop-and-clean-up) says how to delete them.

The stack sets a window of 8,192 tokens, because the default of Ollama is too small; see [Context length](#context-length). The Ollama image takes 8.6 GB of disk and the models 3.0 GB.

With both models loaded, the hosted job measured 5.4 GB for the model server and 7.0 GB for the whole machine, at the peak of its samples.

Its first start took 34 to 46 seconds for the images, 14 to 36 for the models and about 10 for the stack, on a fast network. With 4 processors the first answer came 22 seconds later, and a second one 6 to 11 seconds after that.

**The models stay loaded.** Ollama unloads a model after 5 minutes without a request. The next question then waits for the load and gets 2,400 excerpt tokens, because the window of an unloaded model is not known ([How the service learns the window](#how-the-service-learns-the-window)). The stack sets `OLLAMA_KEEP_ALIVE` to `-1`, unless `QUARRY_OLLAMA_KEEP_ALIVE` names another time.

The Ollama FAQ says that the variable takes the values of the `keep_alive` parameter of its API: a duration such as `10m`, a number of seconds, `0` to unload at once, and any negative number to keep the model loaded. `ollama ps` shows `Forever` under `UNTIL` for each model, and the memory stays in use until the stack stops.

When another model does not fit, Ollama unloads one that answers no request, also one with an unlimited time; this is read in the source of the pinned version and was not tried. It frees nothing for other programs. On a machine that needs the memory for other work, set `QUARRY_OLLAMA_KEEP_ALIVE=5m` in `.env.local`, the default of Ollama, and run the start command again. To free the memory once, run `docker compose -f docker-compose.local.yml --env-file .env.local --profile models exec ollama ollama stop qwen3:4b-instruct`; the next question loads the model again.

#### Before you start

These steps run Ollama on the host.

- Install Ollama 0.40.25 or later. `ollama --version` must print a version.
- Docker must be running, and ports 8081 and 11434 must be free.
- Open two terminals in the directory of the Compose file, one for Ollama and one for every other command. The commands use `curl` and `python3`.

#### Start the model server

Stop any Ollama server that is already running, such as the Ollama app, because a second server cannot use port 11434 and the first keeps the default context window. In the first terminal, start Ollama with an 8,192-token context window and models that stay loaded, and leave it running. It listens on `127.0.0.1:11434`:

```sh
OLLAMA_CONTEXT_LENGTH=8192 OLLAMA_KEEP_ALIVE=-1 ollama serve
```

In the second terminal, pull both models once. `ollama pull` needs the running server:

```sh
ollama pull qwen3-embedding:0.6b
ollama pull qwen3:4b-instruct
```

Check the embedding size, load the chat model and read the context window:

```sh
curl -s 127.0.0.1:11434/v1/embeddings -H 'Content-Type: application/json' -d '{"model":"qwen3-embedding:0.6b","input":"hello","encoding_format":"float"}' | python3 -c 'import json,sys; print(len(json.load(sys.stdin)["data"][0]["embedding"]))'
curl -s 127.0.0.1:11434/v1/chat/completions -H 'Content-Type: application/json' -d '{"model":"qwen3:4b-instruct","messages":[{"role":"user","content":"Reply with one word: ready"}],"max_tokens":16}' > /dev/null
ollama ps
```

The first command prints `1024`. `ollama ps` lists `qwen3:4b-instruct` with `8192` in the `CONTEXT` column.

#### Start the stack

Take the files and write `.env.local` as the [README](../README.md#get-the-files) does. For Ollama on the host, start the stack without `--profile models`; `QUARRY_OPENAI_API_KEY` stays empty because Ollama ignores keys. On Linux also take the lines `QUARRY_OPENAI_BASE_URL` and `QUARRY_SYNTHESIS_CONTEXT_TOKENS` out of `.env.local`, because the README writes them for the models in the stack. Then [check the setup](#check-the-setup) and [ask a question](#ask-a-question).

If a stack ran on this machine before, from any directory, its documents are still there. [Upgrade it](#upgrade-the-local-stack) or start a [second stack](#run-a-second-stack) beside it. After offline mode take the second stack, because a model server does not find the [documents of offline mode](#old-documents-and-new-settings).

#### Ask a question

The [README](../README.md#send-a-document-and-ask) sends a document, waits until it is `completed` and asks a question. A working setup returns an answer with a marker such as `[1]`, the ingested chunk in `scored_chunks`, and an entry in `citations` for that chunk. Changing the embedding model, or only its output size, needs new vectors; see [Changing Models or Vector Stores](#changing-models-or-vector-stores). If a step fails, see [Troubleshooting](#troubleshooting). When you are done, see [Stop and clean up](#stop-and-clean-up).

#### Ollama on the Linux host

Docker maps `host.docker.internal` to the bridge address of Docker, so Ollama has to listen there and nowhere else. Read the address, then start Ollama on it. With an empty address Ollama would listen everywhere; `:?` stops the command instead:

```sh
BRIDGE=$(docker network inspect bridge --format '{{(index .IPAM.Config 0).Gateway}}')
OLLAMA_HOST=${BRIDGE:?is empty}:11434 OLLAMA_CONTEXT_LENGTH=8192 ollama serve
```

Start Docker first, because the address exists only while it runs. If Ollama runs as a systemd service, change that service instead of starting a second server: put both variables, with the address as a number, in an override file (`sudo systemctl edit ollama`) and order the service after `docker.service`.

Every other `ollama` command needs the address too, or it asks a server on `127.0.0.1`. Run `export OLLAMA_HOST=172.17.0.1:11434` with your address in the second terminal, and use the address in the `curl` commands. Without the line `QUARRY_OPENAI_BASE_URL` in `.env.local`, the stack asks `host.docker.internal`. Pull the models and add the model settings as in [Start the model server](#start-the-model-server) and [Start the stack](#start-the-stack), then [ask a question](#ask-a-question).

Check what listens on the port:

```sh
ss -H -ltn 'sport = :11434'
```

One line must show the bridge address, as `172.17.0.1:11434`. A line with `0.0.0.0`, `*` or `[::]` means every address, the network outside included.

On a Linux runner, Ollama on the bridge address answered the container and refused a connection at the address of the machine. On `127.0.0.1` it refused the container, and on every address it answered at the machine's address too.

The bridge address is not a lock. Every container and every program on the machine can use Ollama there. A computer in the same network that sets a route to the address can reach it too, unless a firewall closes port 11434. A firewall that drops incoming connections also stops the calls of the service: allow port 11434 on the bridge address, only from the networks of Docker.

#### Context length

Ollama picks its default context window from the memory available to the GPU: 4,096 tokens below 24 GiB, 32k from 24 to 48 GiB and 256k above. The window must hold the prompt and the answer:

| Part | Tokens |
|---|---|
| Excerpts | `SYNTHESIS_CONTEXT_TOKENS`, by default 4,000, times 0.8 for English articles to 1.1 for Spanish, German and tables |
| Instructions, question and markers | About 600, and more for a long question |
| Answer | `SYNTHESIS_MAX_OUTPUT_TOKENS`, by default 1,024 |

With the defaults, prompts had up to 6,600 tokens in a measurement, so set at least 8,192. Text in [some other languages](configuration.md#strict-synthesis-budgets) needs up to four times the tokens of the excerpts with some models. The window must grow with both settings. The stack leaves them empty unless `.env.local` sets them with the prefix `QUARRY_`.

With a window of 4,096 tokens the service still answers, but with [fewer excerpts](configuration.md#excerpt-tokens), if it knows the window or the server refuses longer prompts. vLLM before 0.32.0 counts the output limit too, so there even these prompts can be refused. A prompt that is refused with HTTP 400 and not tried again returns `model_rejected`.

#### How the service learns the window

While `SYNTHESIS_CONTEXT_TOKENS` is empty, the service asks an OpenAI-compatible server for the window of the chat model before the first long prompt, and then once an hour. The request goes to the server of `OPENAI_BASE_URL` with its key, carries no question and no excerpt, and waits at most a second. A failure changes nothing.

| Server | What it reports |
|---|---|
| vLLM | `max_model_len` in `/v1/models` |
| llama.cpp server, releases since June 2026 | `n_ctx` in `/v1/models`, the window of one request |
| Ollama since 0.10 | `context_length` in `/api/ps`, if the address ends in `/v1`, `/v1/models` names the model with its tag, and the model is loaded |
| OpenAI (not asked), Bedrock, gateways | Nothing, so the window is not known |

If the window is smaller than one and a half times the estimated prompt plus `SYNTHESIS_MAX_OUTPUT_TOKENS`, the prompt gets 2,400 excerpt tokens. The log says once an hour `the context window of the model is too small` with both numbers and the most that the answer can take (`answer_tokens`). The shorter prompt needs that room as well. After you raise the window, restart the service, or wait an hour. If several servers stand behind one address, give them the same window, because the service sees only one of them.

**While Ollama has not loaded the model**, as before the first question after a start, a question gets 2,400 excerpt tokens, whatever the window is. The window is read after the answer, and the next question uses it. With `OLLAMA_KEEP_ALIVE=0` the model is never loaded at that time, so every question gets 2,400. The stack sets `OLLAMA_KEEP_ALIVE=-1`, so after its first question the model stays loaded. Set it the same way for your own Ollama. If the window is large enough, set `SYNTHESIS_CONTEXT_TOKENS=4000`.

If a window becomes known only after an answer, and the prompt and the answer had more tokens, Ollama has dropped the beginning of the prompt while it answered. A whole answer is then made once more if the first one took less than half of the time that is left. A stream keeps its text. If the prompt was already the shorter one, the log says once an hour `had no room for the whole answer`.

**With a value that is set**, the service does not ask for the window. The token counts of Ollama do not show this loss, so nothing reports it then. Set the value only if the window has room for the prompt and the longest answer.

If the window is not known, the service still notices an answer that ends for its length before the output limit, and treats it like a refusal. So it does with an answer that ends because the context window is full, as Bedrock can report. A server with a lower output limit of its own looks the same. There, set `SYNTHESIS_CONTEXT_TOKENS=4000` to keep the longer prompts.

#### Prompts that a server cuts

Ollama refuses a prompt that is too long when it uses the chat template inside the model file, as with `qwen3:4b-instruct`. For a model with a template of Ollama's own it can drop the beginning of the prompt instead, with the instructions, the question and the first excerpts, and reports no error. vLLM, llama.cpp, OpenAI and Bedrock refuse such a prompt.

**Raise the window:** set `OLLAMA_CONTEXT_LENGTH` to [at least 8,192](#context-length), then restart Ollama and the service. If the memory is too small for that, set `SYNTHESIS_CONTEXT_TOKENS=2400`, which mostly fits in 4,096 tokens.

If the service [knows the window](#how-the-service-learns-the-window), it hardly ever sends such a prompt. It also notices most cuts. It compares the input tokens that an OpenAI-compatible server reports with the fewest that the prompt can have, and takes the prompt for cut if the server reports less:

- **While `SYNTHESIS_CONTEXT_TOKENS` is empty**, the answer is made once more with 2,400, and the next queries use 2,400 for a day or until a restart. Both answers must fit in `SYNTHESIS_TIMEOUT`. A stream has already sent its text, so only the next queries change, and the first long prompt after that day is cut again. A single cut after ten accepted prompts is not remembered.
- **With a value that is set**, and when 2,400 is too much as well, the answer stays as it is.
- **The log** shows `the model server cut a prompt` with the reported `input_tokens`, the estimated `context_tokens` and what to change. The line is not repeated for every query.

The limit comes from ten tokenizers and 20 languages. In a calculation for a window of 4,096 tokens, with 250 measured prompts in each tokenizer, it found 1,758 of 1,773 cuts. It took no whole prompt for a cut one. These cuts are not noticed:

| Cut that is not noticed | Reason |
|---|---|
| Ollama before 0.30.11 | It keeps a whole window of the prompt instead of half of one |
| Most cuts with a window of 6,144 tokens or more | Half a window can be a whole prompt in another tokenizer |
| Thai, Lao, Khmer, Burmese and Tibetan excerpts with a window of 4,096 | Some models need only a third of a token for a character |
| A server or proxy that reports no input tokens | There is nothing to compare |

To look for them, search the Ollama log for `truncating input prompt`.

A server that leaves reused tokens out of `prompt_tokens` can look as if it cut the prompt, for example when a question is repeated. The answer is then made twice, and the excerpts stay shorter for a day. Set `SYNTHESIS_CONTEXT_TOKENS` to stop this; `4000` keeps the default limit.

#### What listens where

**Warning:** The Ollama documentation states that its local API needs no authentication, and the API includes routes that pull, copy and delete models. Setting `OLLAMA_HOST` to an address beyond loopback, such as `0.0.0.0`, lets anyone who can reach the port run your models and change the model store; `SERVICE_TOKEN` protects only the service routes. Bind to the one address you need and keep the port off shared networks.

- Ollama listens on `127.0.0.1:11434` unless `OLLAMA_HOST` says otherwise. The Compose stack reaches it through `host.docker.internal`, which the Compose file maps to the host; on Docker Desktop for macOS the stack also reaches a server that is bound to loopback only.
- On Docker Engine for Linux, the Docker documentation says `host-gateway` resolves by default to the IPv4 address of the default bridge. A server bound to loopback only does not listen there, so the stack cannot reach it until Ollama listens on an address the container can reach. [Ollama on the Linux host](#ollama-on-the-linux-host) shows how.
- A service started from source listens on every network interface of the machine on `SERVER_PORT` unless [`SERVER_HOST`](configuration.md#environment-variables) names one address. Set `SERVER_HOST=127.0.0.1` for local connections only; in a container leave it empty.

The stack always requires `QUARRY_SERVICE_TOKEN`. In a service started from source, an empty token list leaves the routes open in offline mode; see [Authorization and Tokens](configuration.md#authorization-and-tokens).

#### Reranking

Ollama documents no reranking endpoint. A llama.cpp server can rerank with a reranking model. Install llama.cpp release b13604 or later, which provides `llama-server`, and keep port 8083 free. Download `qwen3-reranker-0.6b-q8_0.gguf` into an empty directory from the `Qwen3-Reranker-0.6B-Q8_0-GGUF` repository of ggml-org on Hugging Face, a conversion of Qwen3-Reranker-0.6B. In a third terminal, start the server from that directory:

```sh
llama-server -m qwen3-reranker-0.6b-q8_0.gguf --rerank --host 127.0.0.1 --port 8083 -c 4096 -np 1
```

`-c 4096` is the context in tokens and `-np 1` gives the one slot all of it; a question and a chunk must fit. On Linux a server bound to `127.0.0.1` is not reachable from the container. It has no key unless you pass `--api-key`, so do not bind it to `0.0.0.0` on a shared network.

In the second terminal, pass the address and model name to the stack and recreate the service. `llama-server` ignores the model name, but the service requires one:

```sh
printf 'QUARRY_RERANK_BASE_URL=http://host.docker.internal:8083/v1\nQUARRY_RERANK_MODEL=qwen3-reranker-0.6b\n' >> .env.local
docker compose -f docker-compose.local.yml --env-file .env.local up -d --wait
```

In that terminal, ingest a second document and repeat the query:

```sh
curl -X POST localhost:8081/ingest -H "X-Service-Token: $TOKEN" -H "Content-Type: application/json" -d '{"content": "Each partition keeps copies on three nodes, so one failed node loses no data.", "doc_type": "technical_spec"}'
curl -s localhost:8081/documents -H "X-Service-Token: $TOKEN"
curl -X POST localhost:8081/query -H "X-Service-Token: $TOKEN" -H "Content-Type: application/json" -d '{"query": "How does the storage engine achieve fault tolerance?", "mode": "auto"}'
```

Every chunk in `scored_chunks` carries a `rerank_score`. If the rerank server fails, the query still answers in retrieval order without scores. A bidirectional-encoder reranker such as bge-reranker-v2-m3 must also fit the whole prompt within `--ubatch-size`; the llama.cpp server documentation says causal decoder rerankers, like this one, have no such limit.

#### Troubleshooting

With a wrong address of the embedding server, the service still starts, and `/readyz` returns 200. Uploads are accepted and stay `processing`, and the caller sees no reason. [`server check`](#check-the-setup) names the faulty server at once. Without it, the operator sees the fault in two places:

- **Log:** `ingestion waits for a server that is away` with `server` and the error, after the first attempt and then about every minute. In grants mode, `operation failed` or `operation timed out` stands for the error.
- **Alerts:** [`QuarryIngestionPaused` and `QuarryModelServerAway`](configuration.md#metrics), after about 5 minutes.

After a restart with the correct address, the documents continue without a new upload. Those older than [`INGEST_OUTAGE_LIMIT`](configuration.md#environment-variables), 24 hours by default, may have failed and must be sent again.

| Symptom | Cause | Fix |
|---|---|---|
| A document ends `failed` with `got 3 dimensions, want 1024` (the sizes differ); queries return HTTP 500; or the service restarts with `embedding dimension mismatch` | `QUARRY_EMBEDDING_DIMENSIONS` differs from the size the model returns, and the database keeps the size of its first start | Configure the model and the size that the [stored documents](#old-documents-and-new-settings) have, run `up -d --wait`, and upload the failed document again. For another model start a [second stack](#run-a-second-stack) |
| Chunks in `scored_chunks` have no `rerank_score` | The rerank server is stopped or unreachable, or `-c` is below the token count of the longest question and chunk pair | Run `logs app` and find `reranking failed; retaining vector order`; `http_status` is the server's refusal, none means no connection. Start the server or raise `-c` |
| On Linux, a document stays `processing`, the log repeats `openai: HTTP request failed: connection refused`, and Ollama runs on the host | Ollama listens on `127.0.0.1`, which a container cannot reach on Linux | Use the [models in the stack](#models-in-the-stack-linux), or listen on [the bridge address](#ollama-on-the-linux-host), never `0.0.0.0` |
| Query returns `model_failed` (HTTP 502); a document stays `processing`, and the log repeats `openai: HTTP request failed: connection refused` | The model server, or the proxy in front of it, is stopped, or the address or port of a model setting is wrong | Start Ollama as in [Start the model server](#start-the-model-server), then run `curl -s 127.0.0.1:11434/api/version` on the host |
| The same text ends with `host name lookup failed` | The host name in the base address does not resolve for the service | Correct the host name in `.env.local`, use `host.docker.internal` for Ollama on the host, then run `up -d --wait` |
| The same text ends with `TLS failure` | The certificate is not trusted, has expired or is for another name; the server refused the handshake; or it speaks `http` and the address says `https` | Use a certificate that a known authority issued for the name in the address, or an `http` address on a private network |
| The same text ends with `timed out` | No connection in 30 seconds or no TLS handshake in 10, for example behind a firewall. A shorter limit such as `EMBED_TIMEOUT` ends the call first, as `timeout` | From the host of the service, run `curl` against the address; open the port or start the host |
| The same text ends with `network error` | The service has no route to the address, for example an IPv6 address without IPv6, or the host is down | Start the host, correct the route, or use an address that the service can reach |
| The same text ends with `connection closed by the server` | The model server ended the connection before it answered, for example because it crashed or a proxy cut it | Read the log of the model server for a crash or an out-of-memory stop, restart it, and check any proxy between |
| The same text has no cause after it | The failure has no known kind, for example a proxy refused the connection or the answer is not HTTP | Check the port of the address and the settings of the proxy, and run `curl` with the same address from the host |
| The text is `openai: response read failed` or `openai: stream read failed` | The connection ended in the middle of the answer | Read the log of the model server for a crash or an out-of-memory stop, and check the time limit of any proxy between |
| Query returns `model_rejected`; the Ollama log shows `exceeds the available context size` | The prompt does not fit the context window, and `SYNTHESIS_CONTEXT_TOKENS` is set or the second try did not fit either | Raise `OLLAMA_CONTEXT_LENGTH` and restart Ollama |
| The log of the service shows `the model refused a prompt as too long` | The context window is too small for the default, so answers use fewer excerpts | Raise `OLLAMA_CONTEXT_LENGTH`, restart Ollama, then the service |
| The log shows `the context window of the model is too small` or `had no room for the whole answer` | The window [does not hold](#how-the-service-learns-the-window) the default prompt and the longest answer | Raise `OLLAMA_CONTEXT_LENGTH`, restart Ollama, then the service |
| The log of the service shows `the model server cut a prompt` | The context window is too small, and Ollama [cuts the prompt](#prompts-that-a-server-cuts) | Raise `OLLAMA_CONTEXT_LENGTH`, restart Ollama, then the service |
| Query returns `timeout` when many passages are found, often without a graphics processor | The model server reads the prompt too slowly | Set `QUARRY_SYNTHESIS_CONTEXT_TOKENS=2400` in `.env.local` and run `up -d --wait` |
| Query returns `model_rejected`; the Ollama log shows `404` for `/v1/chat/completions` | A model name in `.env.local` is mistyped or not pulled | Run `ollama list`, set both model names to match it and run `up -d --wait` |
| The first request after a pause is slow or times out | Ollama unloads idle models after 5 minutes and loads them again on the next request | The stack keeps its models loaded. For your own Ollama set `OLLAMA_KEEP_ALIVE=-1`, or raise `EMBED_TIMEOUT` and keep `SYNTHESIS_TIMEOUT` below `QUERY_TIMEOUT` |

#### Stop and clean up

To stop the stack and keep the documents and the models, run `docker compose -f docker-compose.local.yml --env-file .env.local --profile models down`. To keep a copy of documents that you delete, [make a backup](backup-restore.md#back-up-the-local-stack) first.

**Warning:** The first command below deletes the database volume, every document in it, the downloaded models and the image the stack built. It deletes them for the stack that `.env.local` names, also if it was started from another directory. For a stack that you started with `-p`, such as a [restored copy](backup-restore.md#restore-into-a-new-local-stack), add the same `-p` to every command here, and keep `.env.local` while another stack uses it.

The PostgreSQL image stays, because the tests of this repository use it. Docker keeps the Ollama image too, so the second command removes it and frees 8.6 GB. Skip that command if you did not use the models in the stack, or if you use this Ollama image for something else. It removes only the version that the Compose file names; `docker image ls ollama/ollama` shows older ones.

```sh
docker compose -f docker-compose.local.yml --env-file .env.local --profile models down -v --rmi local
docker image rm "$(docker compose -f docker-compose.local.yml --env-file .env.local --profile models config --images | grep '^ollama/' | sort -u)"
```

A published image of the service stays too: remove it with `docker image rm` and the name in `QUARRY_IMAGE`.

For Ollama on the host, remove its models next, while Ollama still runs; on Linux set `OLLAMA_HOST` as before. Then delete the settings file. It holds the password of the database, so keep it as long as the documents exist:

```sh
ollama rm qwen3-embedding:0.6b qwen3:4b-instruct
rm .env.local
```

Press Ctrl-C in the terminals of the rerank server and of Ollama, and quit the Ollama app if you use it. Delete the directory with the rerank model file by hand. This frees about 3 GB for the Ollama models and 639 MB for the rerank file.
---

## Check the Setup

`server check` asks every server that the settings name one small question and prints one line for each. Run it after the first start and after every upgrade. It needs the settings of the service and nothing else, and it runs beside a running service or alone.

```sh
docker compose -f docker-compose.local.yml --env-file .env.local exec app /app/server check
docker exec quarry-rag /app/server check
./server check
```

The first line is for the local stack, the second for a container started with `docker run`, and the third for a binary that you started with the same environment as the service. From the source code, use `go run ./cmd/server check`.

`exec` needs a container that runs. If the service does not start, use `run --rm app check` in place of `exec app /app/server check`. For the second line, repeat your `docker run` command with `--rm`, without `-d`, `--name` and `-p`, and with `check` after the name of the image.

```text
ok       settings
ok       database   schema 060
ok       embedding  1024 dimensions (0.4 s)
FAILED   chat       the server does not know the model qwen3:4b (HTTP status 404); check OPENAI_CHAT_MODEL and OPENAI_BASE_URL
ok       rerank     orders passages (0.2 s)
off      ocr        OCR_PROVIDER is none, so scans are not read
warning  words      120 of 4,000 chunks without words, run make words ARGS="-apply"
warning  documents  3 failed, 1 waits or runs
```

Each line starts with `ok`, `FAILED`, `warning` or `off`. `warning` means that the service works, but something needs your attention, and `off` that the setting turns the question off. The command ends with `1` if a line says `FAILED`, and with `0` otherwise. It reads the settings in the same way as the service, so a wrong setting ends the check with the sentence that the service would stop with. Nothing else runs then.

| Line | Question | A failure means |
|---|---|---|
| `database` | Connects and reads the number of the newest migration. It applies none | The address, the login or the schema is wrong, or the settings name another vector index than the served one. An older schema is a warning |
| `embedding` | Embeds one sentence and shows the number of dimensions | The server, the key or the model name is wrong, or the model returns another size than `EMBEDDING_DIMENSIONS` |
| `chat` | Asks for one short answer (up to 1,024 tokens) and shows the context window. With `SYNTHESIS_MODEL=hybrid`, both models | The server, the key or the model name is wrong, or the model answers with no text. A model that thinks for all 1,024 tokens is a warning |
| `rerank` | Has two passages put in order. Only with a rerank server or model | The server or its model does not work, or it does not put the right passage first |
| `ocr` | Asks Tika for its version. Textract is not asked | Nothing answers at `OCR_BASE_URL`. Another server than Tika is a warning |
| `bucket` | Asks for the head of the bucket. Only with `S3_BUCKET` | The bucket is missing, or the login may not read it |
| `vectors` | Embeds a few stored chunks again and compares them with the stored vectors, as every start does | Another model wrote the vectors, or `EMBEDDING_DIMENSIONS` differs from the stored size. Mixed vectors, or a comparison that did not end, are a warning |
| `words` | Counts the chunks without words. Only with `KEYWORD_SEARCH` | Never a failure. `make words ARGS="-apply"` stores the missing words |
| `documents` | Counts the failed documents and the jobs that wait or run | Never a failure. A failed document needs a new upload |

With offline mode on, the first line says that answers and search results mean nothing, and the model servers are not asked.

If `database` finds no tables, it names every other schema with documents that the login may read, because the start would make a new, [empty store](configuration.md#storage-vectors-and-visibility).

A login that may only read passes the `database` line, although the service must also write, and refuses to start with such a login. With [`EMBEDDING_CONTEXT=name`](configuration.md#names-in-vectors), the line also fails if the login may not store names. A local model server that has just started can need longer than `EMBED_TIMEOUT` to load a model, so the first run can say `FAILED`; run the check once more.

**It changes nothing.** It stores no document, applies no migration, writes no row, starts no worker and opens no port. It takes no lock that a running service waits for. The model servers get one short request each, and the comparison of vectors costs up to five more embeddings.

**What it prints.** One sentence for each failure, and the setting to look at. It prints no key, no password, no address and no text of a document, also not from the error of a library: the sentence is chosen by the kind of failure, and the text of the error is never copied.

**How long it takes.** The questions run side by side. Each has the time limit of its setting: `EMBED_TIMEOUT`, `SYNTHESIS_TIMEOUT` and `RERANK_TIMEOUT` for the models, 30 seconds for the database, 5 seconds for Tika, and 10 seconds for the bucket and each count or comparison that follows the database or the embedding server. A server that hangs ends its own question at its limit and delays no other.

The command ends after the longest chain of questions that wait for each other, plus 3 seconds in which a library that ignores its limit can still answer. With Pinecone, `PINECONE_TIMEOUT` is a part of the chain of the vectors. With the defaults it takes 48 seconds at most, and with offline mode on 43 seconds. A healthy setup answers in a few seconds.

An argument that the server does not know, such as `server serve`, ends it with `2` and a list of what it accepts. The service itself starts without arguments, and `server help` prints the list.

---

## Releases

Tagged releases publish an archive for every `main` package under `cmd/`. `cmd/server` produces `quarry-server`; other commands gain the `quarry-` prefix unless they already have it (for example, `cmd/quarry-mcp` produces `quarry-mcp`).

| Asset | Contents and targets |
|-------|----------------------|
| `<binary>_<version>_<os>_<arch>.tar.gz` | Linux and macOS (`linux`, `darwin`), each on `amd64` and `arm64` |
| `<binary>_<version>_windows_<arch>.zip` | Every command except `quarry-server`, on `amd64` and `arm64` |
| `quarry-rag_<version>.intoto.jsonl` | Sigstore bundle containing signed SLSA build provenance for the archives and checksum file |
| `quarry-rag_<version>_checksums.txt` | SHA-256 checksums for every archive |

Each archive unpacks into one top-level directory matching its filename without the archive extension. It contains the binary (`.exe` on Windows), `README.md`, `LICENSE` and Go standard library and linked module notices under `licenses/`. The runtime image stores these notices at `/usr/share/licenses/quarry-rag`. Provenance provides SLSA build level 2, and the runtime image digest is also attested in the container registry.

Download and verify a release by setting `tag`:

```sh
tag=v0.25.0
version=${tag#v}
dir=$(mktemp -d)
gh release download "$tag" --repo Victoroide/quarry-rag --dir "$dir"
cd "$dir"
sha256sum -c "quarry-rag_${version}_checksums.txt"
for f in *.tar.gz *.zip "quarry-rag_${version}_checksums.txt"; do
  test -f "$f" || continue
  gh attestation verify "$f" --repo Victoroide/quarry-rag \
    --bundle "quarry-rag_${version}.intoto.jsonl" \
    --signer-workflow Victoroide/quarry-rag/.github/workflows/release.yml \
    --source-ref "refs/tags/$tag" --deny-self-hosted-runners
done
gh attestation verify "quarry-server_${version}_linux_amd64.tar.gz" --repo Victoroide/quarry-rag
tar -tzf "quarry-server_${version}_linux_amd64.tar.gz" | grep -c '/licenses/'
docker buildx imagetools inspect "ghcr.io/victoroide/quarry-rag:$version"
gh attestation verify "oci://ghcr.io/victoroide/quarry-rag:$version" --repo Victoroide/quarry-rag
```

The license count must be greater than zero, and the image manifest must include `linux/amd64` and `linux/arm64`. On macOS, substitute `shasum -a 256 -c` for `sha256sum -c` if needed.

## Upgrades and Going Back

This section covers releases from 0.3.0 on. To come from 0.2.1 or older, follow the 0.3.0 entry of the changelog first.

### Upgrade

1. Read the changelog entries between your version and the new one. Look for a migration, a new setting and a stated order, such as "upgrade the servers first". Back up as [Backup and Restore](backup-restore.md) describes.
2. Start one replica of the new version next to the running ones. If it refuses a setting, it stops before it opens the database. Then it applies new migrations, which can make the running replicas wait: when an entry names one, read the [Migration Notes](configuration.md#migration-notes) first.
3. Check it: `GET /readyz` returns 200, [`server check`](#check-the-setup) shows no `FAILED` line, and a query sent to this replica returns an answer.
4. Replace the other replicas one after the other, and check `GET /readyz` on each.
5. Ingest a short text, wait for `completed` and query for it ([API Reference](api.md)). Any replica can take the job, so this checks the new version only when no old replica runs.

With only one replica, stop it before you start the new version. Requests fail in between. For the local stack, see [Upgrade the local stack](#upgrade-the-local-stack).

Old and new replicas can share the database and the job queue while you replace them, with these limits:

- **OCR**: first replace replicas up to 0.5.0 that run without OCR. While PDFs wait for OCR, they can stop ingesting and can fail scans ([Optional PDF OCR](#optional-pdf-ocr)).
- **From a release before 0.10.0 to 0.15.0**: upgrade to 0.16.0 or later instead, or to 0.14.0 first, or stop the old replicas. 0.15.0 applies all missing migrations in one transaction, so 057 can wait for a search or completion of an old replica that itself waits for 055 or 056. Such requests wait or end with `deadlock detected`, and the new server can stop with `apply migration 057`. Nothing is changed then, and the next start tries again.
- **Scans with Tika**: set `OCR_PROVIDER=tika` after the last old replica has stopped. An old replica with Textract can fail these scans.
- **New request options**: upgrade the servers before the clients that use them. An older server answers `400` to a JSON field it does not know, such as `include_file_name` (0.5.0). It ignores an unknown query parameter, such as `include_metadata` (0.5.0). With `outdated_extraction` (0.6.0) it therefore lists every document.
- **CSV and TSV files**: upload them after the last old replica has stopped. An old replica stores them as plain text, and cuts a table that a new replica accepted as such. Both are [listed as outdated](api.md#extraction-version).
- **PowerPoint files, Excel workbooks and OpenDocument files**: upload them after the last old replica has stopped. An old replica answers 422 to a `.pptx` file and 415 to an `.xlsx`, `.odt` or `.ods` file. If it takes the job of one that a new replica accepted, it cuts the text by the rules of plain text, and the document is [listed as outdated](api.md#extraction-version).
- **E-mail messages**: upload them after the last old replica has stopped too. An old replica stores an `.eml` file as plain text, with its coded files. If it takes the job of a message that a new replica accepted, it removes what looks like markup. Both are [listed as outdated](api.md#extraction-version).
- **Pictures of pages**: upload them after the last old replica has stopped. An old replica answers 415. If it takes the job of a picture that a new replica accepted, the document fails with Tika (`returned 0 of 1 pages`); upload the file again. With Textract it cuts the text by the rules of plain text, and the document is [listed as outdated](api.md#extraction-version).
- **`make reindex` into PostgreSQL**: run the command of the new release, after the last old replica has stopped. An older command or replica can leave [text of a deleted document](backup-restore.md#text-without-a-document) in the table that is being filled.
- **Switch of the index**: finish the upgrade first. With `HOSTED_VECTOR_MANIFEST=true`, a replica up to 0.5.1 that still runs on the old index can drop cleanup records of the new one, and the replaced vectors stay there.

### What stays the same

- **Migrations**: releases from 0.3.0 up to 0.5 have the same ones, 001 to 054. An upgrade between them applies nothing, and there is nothing to undo. Release 0.6.0 adds 055, 0.10.0 adds 056, 0.15.0 adds 057, 0.16.0 adds 058, 0.19.0 adds 059, and 0.25.0 adds 060 ([Migration Notes](configuration.md#migration-notes)).
- **Start that stops between two migrations**: from 0.16.0 on, each migration is applied alone, so an upgrade from 0.3.0 or later needs no release in between. If the new server stops at one of them, the earlier ones stay, and the database has the schema of the release that added the last one. The old replicas keep running on it, also after a restart, and the next start of the new server applies the rest.
- **Older release, newer schema**: it starts, because it applies and checks only the migrations it knows, and from 0.7.1 on each start writes one `WARN` line `database schema is newer than this server` with `newest_applied_migration` and `newest_known_migration`. Only a backup restores an older schema. When a release adds a migration, its changelog entry says what an older release cannot do after it.
- **Settings**: since 0.3.0 none was renamed or removed, and the same ones are required. Only one default changed: that of [`SYNTHESIS_CONTEXT_TOKENS`](configuration.md#excerpt-tokens), from 2,400 to 4,000 in 0.17.0. An older release ignores a setting it does not know, without a message. 0.5.0 added `SERVER_HOST`, `OPENAI_EMBEDDING_BASE_URL`, `OPENAI_EMBEDDING_API_KEY`, `RERANK_BASE_URL`, `RERANK_MODEL` and `RERANK_API_KEY`.
- **Port**: the server listens on 8081 unless `SERVER_PORT` is set.

Tested: 0.3.0 started on a database that a version after 0.5.1 had migrated, and completed a document. Two replicas of that later version started at the same time on one database. Not tested: replacing replicas while uploads arrive.

### Going back

Stop clients from sending options that the older release does not know. Then follow the order of an upgrade with the older release. Check these points before you start it:

- **Separate embedding server**: releases before 0.5.0 ignore `OPENAI_EMBEDDING_BASE_URL` and send the texts to embed to `OPENAI_BASE_URL`, with `OPENAI_API_KEY`. If that address is empty, they stop at start with `config: OPENAI_BASE_URL must be an absolute HTTP address without credentials, query or fragment`.
  - If chat does not use an OpenAI-compatible server, set `OPENAI_BASE_URL` and `OPENAI_API_KEY` to the values of the embedding server.
  - If chat uses another OpenAI-compatible server, stay on 0.5.0 or later, or [reindex](#changing-models-or-vector-stores) to a model that the chat server offers.
- **Other settings of 0.5.0**: without `SERVER_HOST` the server is open on every interface ([Container Image](#container-image)). Without `RERANK_BASE_URL` results keep the retrieval order.
- **PDFs that wait for OCR**: complete or delete them before you start a release up to 0.5.0 without OCR.
- **Scans that wait for Tika**: complete or delete them before you start an older release with Textract. An older release refuses `OCR_PROVIDER=tika`; with `none` it leaves these scans in the queue. It does not remove files that no document took, so wait until `waiting_scans` is empty.
- **Files of a newer type that wait**: let the queue run empty before you start a release that does not read them. It fails a picture of a page, and the service then deletes the waiting file, its only copy without `S3_BUCKET`. It cuts the text of workbooks, messages and OpenDocument files by the rules of plain text.
- **Activated checkpointed deletion**: it stays active. Every release since 0.3.0 respects it and answers a bare `DELETE` of a live document with `428`; see [Rollback after activation](#rollback-after-activation). Going back was not tested on an activated database.
- **Names in vectors**: searches go on, but the older release gives uploads no names, and its start can warn of another version of the embedding model. If you want to stay on it, first [turn names off](configuration.md#names-in-vectors) with this release.
- **`make recut` and `make reindex` of the older release**: do not run them on documents with names, because they make vectors without names. After such a reindex, or a recut before 0.19.0, the store still records the names, and only the check at the start can warn. To repair this, run `make recut` of this release with `EMBEDDING_CONTEXT=none` and `-context none`, then both with `name`. Each run embeds the documents again.
- **Workbooks with their sheets in the vectors**: searches go on, and the older release stores new [workbooks](api.md#excel-workbooks) without them. Do not run its `make recut` or `make reindex`: a recut with other chunk settings can take a vector with the sheet for one without, and a reindex to another model makes vectors without it. Nothing shows this afterwards. The rows are still found, but the sheet counts too much or not at all.
- **Repair of such workbooks**: with this release, [reindex](#changing-models-or-vector-stores) to a new generation with another `EMBEDDING_MODEL_REVISION`, which embeds every chunk again instead of copying its vector. Then run `make recut` with `-outdated`. A versioned Bedrock model ignores that setting. In this case reindex to another model or another number of dimensions first, and then back to yours in a new generation.
- **Word search in workbooks**: the older release searches the stored words as they are. If its `make words` stored any, they lack the sheets, and nothing counts them as missing. With this release again, turn the [word search](configuration.md#word-search) off as described there, remove the table, and turn it on again as for the first time.
- **Switched index**: the older release starts only with the `VECTOR_GENERATION`, embedding settings and, with Pinecone, `PINECONE_INDEX_NAME` of the index in use. The old index lacks everything written since the switch; to use it again, [reindex back](#changing-models-or-vector-stores).
- **Changed chunk, OCR or Word settings**: with a recorded vector profile, releases before 0.10.0 start only with the values that it names, also for `EMBEDDING_INPUT_PROFILE`. This query prints them in the [profile format](development.md#text-settings). Documents that were cut with other values stay usable.

  ```sql
  SELECT g.profile->>'extraction_chunk_version'
  FROM vector_generations g JOIN vector_state s ON s.active_generation = g.name;
  ```

### Documents stored before

An upgrade or a way back does not change stored text, chunks or vectors. Changelog entries, for example those of 0.4.0 and 0.5.1, say when newly ingested documents get a different text. From 0.6.0 on, [`outdated_extraction=true`](api.md#extraction-version) lists the documents that older rules produced, including all from before 0.6.0. Start that list when no older replica runs. Two ways bring a listed document up to date:

- **Cut it again**, if only the splitting has changed since its text was read. [`make recut ARGS="-outdated"`](development.md#new-cut-of-stored-documents-scriptsrecut) does this from the stored text. It needs no file, and the document keeps its ID and metadata. In Pinecone, this needs [vectors with tags](development.md#new-cut-with-pinecone).
- **Upload it again**, if a later release reads files of its type differently, if it is a text file with [damaged letters](api.md#variant-b-multipart-form-upload) or a [table](api.md#csv-and-tsv-files) or [message](api.md#e-mail-messages) that was stored as plain text, if it has no extraction version, or if its vectors in Pinecone have no tags.

Cut first. After a complete run, the list holds only the documents to upload again.

To replace a document, upload it under a new `document_id` and delete the old one when the new one has completed ([Document identity](api.md#document-identity)). The new upload brings its own metadata, so first read the [stored metadata](api.md#document-metadata) if it was [changed](api.md#patch-documentsdoc_id) after the upload.

#### Workbooks stored before 0.25.0

After the update to 0.25.0, `outdated_extraction=true` lists every `.xlsx` and `.ods` file. Nothing is wrong with them: they are found and answered as before. They only lack the [sheet and the titles in the vectors of their rows](api.md#excel-workbooks), which new uploads have. Searches find both kinds together.

To bring it in, run `make recut` once all servers have the new release:

```sh
make recut ARGS="-outdated"
make recut ARGS="-outdated -apply -size 512 -overlap 64"
```

- **Cost**: no embedding request for a workbook that keeps its chunk size, because both vectors that are combined are stored already. The command writes the vectors of these workbooks again.
- **Other outdated documents**: `-outdated` cuts them too, and they can need requests. The first command shows how many as `embedding_calls`. Pass at least that number as `-max-embed-calls`, or the second command ends at the first such document, and the workbooks after it stay as they are.
- **Stop**: each document is wholly old or new, so the run can stop at any time and go on later.
- **No gain**: a workbook whose tables have neither a sheet name nor titles only gets the current number.
- **Backup**: with vectors in PostgreSQL, a dump holds the vectors and the columns that describe them. With Pinecone it holds only the columns, as for all vectors there.

#### New chunk settings

A new `CHUNK_TOKEN_SIZE` or `CHUNK_OVERLAP` applies only to new uploads. Stored documents keep their chunks and are found as before, a reindex does not cut them again, and `outdated_extraction` does not list them. [`make recut`](development.md#new-cut-of-stored-documents-scriptsrecut) gives them the new size without a new upload. Replace those that it reports as `untagged`:

- **When**: after the last server with the old size stopped. Until then an old server can still cut a new upload.
- **How**: always send a new `document_id`. Without one, an upload of the same text returns the stored document and cuts nothing.

The settings can also change after a [vector profile](development.md#vector-reindex-scriptsreindex) was recorded, by a reindex or an attestation. The same holds for `OCR_PROVIDER`, `DOC_STORIES`, `DOCX_STORIES`, `EXTRACTION_CHUNK_VERSION` and `EMBEDDING_INPUT_PROFILE`. The server logs the recorded and its own values at the start. A database login with restricted rights needs the [grant for the profile](grant-catalog.md#pgvector-and-generation-privileges).

## Document Extraction Processes

Each concurrent multipart upload spawns at most one extraction child process. The runtime filesystem and process policy must allow the binary to execute itself and each child to lower its address space limit.

Size container memory to at least `base + EXTRACT_CONCURRENCY × (EXTRACT_MEMORY_LIMIT_MB + 320 MiB)`, where `base` covers the server, buffered uploads and background ingestion. Each child uses at most `EXTRACT_MEMORY_LIMIT_MB` plus 320 MiB (its Go memory limit, 128 MiB for the Go runtime and up to 192 MiB held or reserved at startup). Exceeding that limit returns HTTP 422 `unparseable`. See [Extraction Boundaries](architecture.md#extraction-boundaries) for sandboxing, stack limits, timeouts and termination. With `MCP_HTTP_ENABLED=true`, 600 MiB more are recommended, as room for large [MCP messages](mcp.md#limits).

## Content Deduplication Rollout

Deploy the release with migration 009 and keep `INGEST_CONTENT_DEDUP=collection` until every upload and queue-consumer replica is upgraded. Drain and stop earlier replicas before setting `INGEST_CONTENT_DEDUP=off` on all ingest replicas; any remaining `collection` replica still matches shared content. Switch back to `collection` on upgraded replicas to restore matching for new uploads.

Previously returned IDs and shared mappings stay valid. Treat an explicit-ID conflict as observable and enforce authorization at the trusted caller. With content matching off, repeated implicit uploads can each consume database, vector and original-file storage and incur separate processing charges.

### Downgrading

1. Switch all upgraded replicas to `collection`.
2. Pause ingestion traffic or block explicit retries for retained private UUIDs at the trusted caller.
3. Let in-flight acceptances finish, then keep upgraded workers running to drain pending and leased private jobs.
4. Check the shared database before starting earlier workers:

```sql
SELECT NOT EXISTS (
    SELECT 1
    FROM ingest_jobs AS j
    JOIN documents AS d ON d.id = j.document_id
    WHERE d.content_dedup = 'off'
) AS private_queue_drained;
```

Start earlier workers only when the check returns `true`, and keep the pause or retry block active during mixed-version queue consumption. Even in `collection` mode, an upgraded replica can requeue a failed private UUID; earlier workers then fail because the database rejects shared fingerprint registration for private documents. Retained private IDs require upgraded replicas for explicit retries.

## Concurrency Limits

Query, embedding and extraction limits are process-local, so cluster-wide maxima equal the per-replica setting times the replica count. `QUERY_CONCURRENCY` bounds concurrent queries and synthesis calls. `EMBED_CONCURRENCY` bounds ingestion and query embedding calls together. `EXTRACT_CONCURRENCY` bounds concurrent multipart uploads, using local CPU and memory without model quota.

Over HTTP/1.1, the clients of the OpenAI-compatible providers and of the citation verifier keep one idle connection for each call that these limits let run at once. The Pinecone HTTP data plane of `INDEX_VISIBILITY_MODE=lsn` keeps `QUERY_CONCURRENCY` + `INGEST_WORKERS` + `LEGACY_DELETION_CONCURRENCY`. Unused connections close after 90 seconds, those of the citation verifier after 30. The citation verifier connects directly, without the proxy settings of the environment.

One upload slot covers one multipart request from before its body is read until its answer: reading, extraction, storing the source file and acceptance. JSON ingestion uses no slot. Let the reverse proxy receive the whole body before it forwards an upload: each slot is then in use for a shorter time and serves more uploads. Before you raise `EXTRACT_CONCURRENCY`, check the [container memory](#document-extraction-processes).

In grants mode, a principal that uploads alone can use every slot. As soon as a second principal has asked a replica for a slot, and until that replica restarts, one principal can hold one slot less than `EXTRACT_CONCURRENCY`, and at least one:

- With the default of 2, each principal uploads one file at a time on that replica. With 1, all principals share the only slot.
- Uploads that already run keep their slots. Further uploads wait up to `EXTRACT_QUEUE_TIMEOUT` and then receive `busy`.

JSON ingestion and metadata changes share a fixed limit in each replica: [64 MiB for complete requests](api.md#post-ingest). Requests that are still arriving or waiting for that room come on top, with up to 3 MB each. Limit the connections to a replica in your reverse proxy, and add both amounts to `base` in the [container memory](#document-extraction-processes).

For a shared concurrent-request quota, the largest per-replica cap is:

`per-replica limit = floor(account quota / replicas)`

Apply this formula to `QUERY_CONCURRENCY` and `EMBED_CONCURRENCY` using their model quotas, and to `EXTRACT_CONCURRENCY` for cluster-wide upload caps. Stay within each variable's [bounds](configuration.md#environment-variables); a result below 1 means the quota cannot support that many replicas. Retries run inside these limits and add requests, not concurrency.

Within a replica, up to one of eight pooled connections, and at least one, accepts documents for ingestion. PostgreSQL accepts one document at a time for all replicas, so more connections would only wait. Up to a quarter, and at least one, changes the metadata of stored documents. In grants mode with PostgreSQL vectors, up to half runs searches. Further searches wait within `QUERY_TIMEOUT`.

PostgreSQL connections also add up across processes. Each process opens one pool of at most `pool_max_conns` connections in [`DATABASE_URL`](configuration.md#environment-variables), which startup migrations share. Several operations also hold dedicated sessions outside the pool so locks never wait on pooled connections:

- **Admitted document deletions**: 1 dedicated session each until the request finishes, up to `pool_max_conns` per replica.
- **Held deletion releases (`held releases`)**: when the [durable writer barrier](#durable-maintenance-writer-barrier) is disabled, +1 session for receipt updates and briefly a third to clear the claim on failure. These count on the offline service owning an in-memory index (0 on other replicas) and under `maintenance sessions` for `make cleanup`.
- **Guarded ID-only deletions (`guarded deletions`)**: 1 session each for the whole cleanup under [legacy deletion reservations](#legacy-deletion-reservations), up to `LEGACY_DELETION_CONCURRENCY` per replica.
- **Maintenance commands (`maintenance sessions`)**: `make cleanup`, an applied `make reconcile`, and `make reindex` while holding its generation lock each add 1 session to their pool; an applied `make reconcile` adds a second during each delete request for vectors, and `make cleanup` adds a second and briefly a third while clearing a held-release claim.
- **Administrative sessions**: operator or DBA connections.

Total sessions must fit within `max_connections` minus reserved slots (`superuser_reserved_connections` and `reserved_connections`) and any per-role or per-database limit:

`replicas × (2 × pool_max_conns + guarded deletions + held releases) + Σ (maintenance pool_max_conns + maintenance sessions) + administrative sessions ≤ max_connections − reserved slots`

For example, three replicas with `pool_max_conns=16`, four guarded deletions each and no held releases use up to 108 connections. Adding one `make reindex` (`pool_max_conns=4`) and one administrative session raises the total to 114, exceeding PostgreSQL's default 100 minus 3 reserved superuser slots. Lower `pool_max_conns` or raise `max_connections`.

With hosted manifests disabled, admission to a hosted or offline backend supporting incarnation-tagged vectors holds a shared lock on the activation row until the admission transaction ends.

## Query and Proxy Timeouts

Admitted queries follow the [query time budget](architecture.md#query-time-budget). Proxy and load balancer timeouts must cover the request body, the work before the response, and [`HTTP_WRITE_TIMEOUT`](configuration.md#environment-variables), which starts with the response.

A [streamed answer](api.md#streamed-query-answers) sends nothing between `context` and the first `delta`, or before `context` [while the window is not known](configuration.md#excerpt-tokens), also while a model reasons. The time limit of a proxy for a connection without data must therefore be longer than [`SYNTHESIS_TIMEOUT`](configuration.md#environment-variables).

## MCP Endpoint behind a Proxy

The [MCP endpoint](mcp.md#http-endpoint) has no TLS. Keep it on its loopback address and let a proxy on the same host accept the connections. This configuration of Caddy 2 is complete; Caddy obtains the certificate for a public host name itself:

```caddyfile
{
	log {
		format filter {
			request>headers>X-Service-Token delete
		}
	}
}

mcp.example.com {
	reverse_proxy 127.0.0.1:8082 {
		header_up Host {upstream_hostport}
		response_buffers 8MiB
	}
}
```

These rules hold for every proxy:

- Send a loopback name in the `Host` header, as the `header_up` line does. On a loopback address the endpoint answers any other name with `403`, which stops web pages that point their own name at your machine.
- Pass `X-Service-Token` and `Authorization` on unchanged, and keep both out of the logs of the proxy. Caddy logs the headers of every request that it cannot deliver, for example while the service restarts. It hides `Authorization` itself; the filter above removes the service token. A `log` block inside the site needs the same filter.
- Buffer answers in the proxy, so that a slow reader does not hold a place in the service. Pass requests on as they arrive, so that the service checks the credentials first. Allow bodies of 8 MiB, and set the time limits as for [the API](#query-and-proxy-timeouts).
- Add `X-Service-Token` in the proxy only in grants mode, where the subject token still decides. In service mode this would give everyone who reaches the proxy full access.
- In grants mode, every refused request with a service token adds a row to the [audit table](grant-catalog.md#corpus-cutover-and-security-audit). If the proxy adds the token, this includes requests of callers who have none, so let the clients send it where they can. Otherwise limit the requests of each address in front of the service and plan how long you keep the rows.

In a container, a loopback address is not reachable from outside. Set `MCP_HTTP_ADDR=0.0.0.0:8082`. When the proxy runs in a container too, put both in one Docker network, write `app:8082`, the name of the service in the Compose file, in place of `127.0.0.1:8082` in the configuration above, and publish only the ports of the proxy. For a proxy or a client on the host, publish the port only on the loopback address of the host, in `docker-compose.override.yml`:

```yaml
services:
  app:
    ports:
      - "127.0.0.1:8082:8082"
```

The start then logs its warning, because the service cannot see how the port is published. The local stack reads the settings with the prefix `QUARRY_`, such as `QUARRY_MCP_HTTP_ENABLED`, and needs the [additional file](#files-that-settings-name) in every command.

## Required External Services

Every deployment needs [PostgreSQL for metadata and chunks](#postgresql-metadata-and-chunk-store). Outside offline fake mode, select a vector store, embedding provider and chat provider independently, provision dependencies from the matrix, and configure the [environment variables](configuration.md#environment-variables).

| `VECTOR_STORE` | `EMBEDDING_PROVIDER` | `LLM_PROVIDER` | Additional prerequisites |
|---|---|---|---|
| `pinecone` | `bedrock` | `bedrock` | Pinecone index and key, AWS access for Bedrock embeddings and chat |
| `pinecone` | `bedrock` | `openai` | Pinecone index and key, AWS access for Bedrock embeddings, compatible chat endpoint |
| `pinecone` | `openai` | `bedrock` | Pinecone index and key, compatible embeddings endpoint, AWS access for Bedrock chat |
| `pinecone` | `openai` | `openai` | Pinecone index and key, compatible embeddings and chat endpoints |
| `postgres` | `bedrock` | `bedrock` | pgvector, AWS access for Bedrock embeddings and chat |
| `postgres` | `bedrock` | `openai` | pgvector, AWS access for Bedrock embeddings, compatible chat endpoint |
| `postgres` | `openai` | `bedrock` | pgvector, compatible embeddings endpoint, AWS access for Bedrock chat |
| `postgres` | `openai` | `openai` | pgvector, compatible embeddings and chat endpoints |

With `VECTOR_STORE=postgres`, both providers set to `openai` and the optional features below disabled, leave AWS and Pinecone settings unset. See [OpenAI-compatible providers](#openai-compatible-providers) for protocol requirements, and [AWS credentials](#aws-credentials) and [AWS Bedrock models](#aws-bedrock-models) for Bedrock access.

Optional features add these prerequisites:

- **Stored originals**: private [S3 bucket](#aws-s3-original-file-storage) and [AWS access](#aws-credentials).
- **Image-only PDF OCR**: [Textract](#optional-pdf-ocr) and the S3 source bucket, or an [Apache Tika 4 server](#scans-with-tika), which needs neither AWS nor S3.
- **Reranking**: [AWS access to the reranking model](#bedrock-reranking), even when chat and embeddings use compatible providers, or a [compatible rerank server](#http-reranking), which needs no AWS access.
- **Guardrails**: [Bedrock chat and guardrail permissions](#bedrock-guardrails); pairing a guardrail with `LLM_PROVIDER=openai` fails configuration validation even if embeddings use Bedrock.

For `GO_RAG_FAKE_MODE=true`, provision only PostgreSQL; see the [offline setup](development.md#start-in-offline-mode).

### PostgreSQL Metadata and Chunk Store

Set `DATABASE_URL` to a PostgreSQL 14 or later database. It stores document records, ingestion status, chunk text and token counts, and SHA-256 content fingerprints. [Startup migrations](configuration.md#schema-migrations) create the schema and enable `pgcrypto`. [Backup and Restore](backup-restore.md) describes what to save and how to restore it.

#### PostgreSQL metadata schema

Metadata statements, the writer gate and vector state resolve through the login's `search_path`. A login that can create objects ahead of the metadata schema could place a counterfeit gate, state table and document view there, letting writer admission follow that schema while a freeze runs against the real corpus.

Set [`DATABASE_SCHEMA`](configuration.md#environment-variables) to the metadata schema name so every pooled and dedicated connection puts it first while keeping the rest of the login's search path. Connections are refused if the schema is missing or the login lacks `USAGE`. A server start [creates an empty store](configuration.md#storage-vectors-and-visibility) in a schema that has none.

With `DATABASE_SCHEMA` set, the gate, vector state, writer journal, corpus mode, drain, freeze, thaw, verification and activation statements are schema-qualified. Admission, freeze, thaw and reindex generation operations refuse if `vector_writer_state()` or `vector_state` resolves elsewhere. Create the schema beforehand and grant `USAGE` and `CREATE` to the migrating login used by server startup, cleanup or `grant-catalog -migrate`. One database can host multiple migrated corpora via distinct `DATABASE_SCHEMA` values.

Without `DATABASE_SCHEMA`, keep the metadata schema first in `search_path`, ahead of any schema the runtime can write to. Admission, freeze, thaw and each reindex generation operation bind to the resolved gate's schema and refuse if the gate and vector state resolve to different schemas. A generation operation binds on taking the generation lock, keeping vector state, generation registry statements (staging writes, verification, cleanup, activation) and activation job/deletion counts on that schema; staging ledger checkpoints, quiesce/readiness reports and other metadata statements still use `search_path`.

- **Extensions and migrations**: Extension types and operators resolve through the rest of the path. Each migration holds a database-wide advisory lock, so corpora that share a database take turns, one migration at a time.
- **Startup parameter and poolers**: The client reads the login's own path once over a short-lived connection before opening its pool and passes the schema as a startup parameter. Behind a pooler that ignores startup parameters, the server-side default path must already put the schema first, or connections are refused.
- **Pooled connection rechecks**: With `DATABASE_SCHEMA` set, each acquisition rechecks that the schema resolves first (1 round trip). This replaces the driver's liveness ping for connections idle over 1 second unless `pool_ping_timeout` is set in `DATABASE_URL`. A canceled check closes the connection so the pool opens another; a failed schema check closes the connection and refuses the call; a broken connection is replaced while new connections remain subject to the check.
- **Without rechecks and schema changes**: Without `DATABASE_SCHEMA`, pooled connections are not rechecked. In-use connections and open dedicated sessions keep their path until they finish. Stop the server and maintenance commands before renaming the schema or revoking `USAGE`, then update `DATABASE_SCHEMA` (or `search_path`) and restart.

#### PostgreSQL writer journal durability

Quarry commits deletion receipts, upload intents, worker claims, hosted manifests, staging write reservations and exact cleanup batches before provider work. Losing an acknowledged commit on crash because PostgreSQL did not flush WAL can make retries unsafe even if the provider completed the request.

Set the [durability DSN option](configuration.md#postgresql-connection-settings) on every server, worker and journal-writing maintenance process (cleanup, reconciliation, reindex). Enable `fsync` and `full_page_writes` on the primary and every eligible standby on storage that honors flushes. The setting applies to future commits, including standalone statements. Keep the same DSN settings and provider shutdown procedure across mixed-version rollouts and supported rollbacks; prior commits retain the guarantees under which they completed.

- **Primary-only durability**: Accepts `on`, `remote_apply`, `remote_write` and `local`; each waits for local WAL flush and leaves standby durability unverified.
- **Synchronous standby durability**: Uses `on` (remote WAL flush) or `remote_apply` (standby replay and query visibility) over direct PostgreSQL connections with `statement_timeout=0` in every writer DSN while keeping application deadlines. Query cancellation can end a synchronous wait after local commit (returning success with a warning), and client deadlines can leave outcomes ambiguous; avoid canceling journal writes and treat interrupted waits as recovery events.

For synchronous preflight, designate one directly connected physical standby with a permanent replication slot and unique `application_name` (1–63 ASCII letters, digits or underscores starting with a letter or underscore; excluding `first` and `any`), matching the failover controller. Set `synchronous_standby_names` to that name alone, as `FIRST 1 (name)` or as `1 (name)`. Multiple candidates, cascading replicas, wildcards and managed failover topologies need equivalent evidence.

With `DATABASE_URL` set to each deployed writer's exact role, database and connection settings, run the check that matches its durability profile:

```sh
go run ./scripts/postgres-durability -mode local
go run ./scripts/postgres-durability -mode ha-session
```

For the topology check, set `DATABASE_URL` to a separate primary monitoring login with effective `pg_read_all_stats` access and pass the promotion candidate (`-standby`) to check the stream and active physical slot (verify candidate WAL and storage separately):

```sh
go run ./scripts/postgres-durability -mode ha-topology -standby quarry_standby
```

Each check uses a 10-second deadline and at most one connection, prints one JSON object (`mode`, `status`, `reason`), and exits `0` (pass), `1` (failed or unavailable observation) or `2` (invalid invocation); build the binary when automation needs exact exit codes. Repeat after topology or connection changes. A pass describes only the sampled moment: confirm cluster, timeline and candidate with the failover controller, because pings or rows on the old primary prove nothing about the candidate.

#### Writer journal failover and recovery

Remote flush adds storage and network wait, and replay acknowledgment can wait for standby apply; without the eligible standby, synchronous commits block until it returns. Fence all senders before disabling synchronous replication, replacing the standby, canceling a wait or rerouting writes during an outage.

1. **Controlled failover**: Stop writers and capture the primary WAL flush position. Fence the former primary and verify the named candidate replayed through that position on the same timeline before promotion.
2. **Primary loss**: Fence the former primary before permitting reconnection. Promote only the designated standby whose policy preserved acknowledged commits, and verify where available that its WAL covers the last acknowledged journal watermark on the same lineage.
3. **Restore and reconcile**: Restore and verify synchronous topology before allowing provider writes. If a canceled wait, failed drill, stale replica, restore or uncertain WAL history could have lost a commit, stop all dispatchers, inventory the original provider targets and outstanding sends, verify provider and SQL outcomes, and reconcile exact receipts using the relevant journal recovery commands before resuming writers, freeze or cutover. Preserve journal state until outcomes are known.

In staging, rehearse provider-free mixed-version rollout and primary loss before rolling out the new DSNs. Measure p50 and p95 latency for the same provider-free journal write before and after enabling verified standby flush, and record topology, settings and latency with release evidence.

### Pinecone Vector Index

- **Configuration**: Set `PINECONE_API_KEY` and `PINECONE_INDEX_NAME`. Chunks are upserted only into the default namespace (`""`, mapped and displayed as `__default__`) with `doc_id` metadata; legacy per-document namespaces are removed on document deletion. SDK namespace operations share one connection closed only at client shutdown.
- **API versions**: The v5 Go SDK uses `2025-10`. With `INDEX_VISIBILITY_MODE=lsn`, ingestion upserts, visibility probes, guarded deletes ([Attempt evidence](#attempt-evidence)) and watermark queries ([settlement](#settle-released-operations)) use the `2026-07` HTTP data plane. Both pin the unique index host and ingest into `__default__`.
- **One index for each database**: Give every installation, and every `DATABASE_SCHEMA`, an index of its own. `make reconcile` with `-apply` deletes all vectors that its database does not know, so in a shared index it deletes those of the other installation.
- **Startup requirements**: Startup fails unless the index is ready, uses metric `cosine` and matches [`EMBEDDING_DIMENSIONS`](configuration.md#environment-variables).
- **Request limits**: Upserts send at most [`PINECONE_UPSERT_BATCH_SIZE`](configuration.md#environment-variables) records per batch and 1.5 MiB (estimated for SDK, serialized size for HTTP). [`PINECONE_TIMEOUT`](configuration.md#environment-variables) bounds each attempt; each tracked worker mutation shares one RPC deadline for its durable claim and transport attempt. Explicit auth/permission rejections are definite outcomes.
- **Retries**: Untracked writes and deletes try up to [`PINECONE_MAX_ATTEMPTS`](configuration.md#environment-variables) times, and queries up to three, with full-jitter exponential backoff from 200 ms to 5 seconds, stopping on parent cancellation.
- **Deletion**: Cleanup first discovers the indexed ownership fields in `__default__` (see [Metadata Indexing](#metadata-indexing)); if discovery fails, the next cleanup retries it within `PINECONE_TIMEOUT`. On a selective index it queries indexed `doc_id` and usable ownership predicates in bounded metadata pages, then deletes verified physical IDs; tagged cleanup can verify exact prefixes via listing. An unverified document predicate without prefix listing, remaining matches or an obscured full page leaves cleanup pending for retry.
- **Deletion before an ingestion attempt**: Cleanup of tagged vectors lists the document's ID prefix and deletes by ID. An index without prefix listing is queried by `doc_id` instead. Vectors that stay visible after their deletion do not end the attempt.

#### Metadata Indexing

Keep Pinecone's all-metadata indexing default for new deployments. With selective indexing, make every field below filterable in `__default__` for each mode you use. Pinecone cannot change this after the index or namespace exists. Quarry checks only `doc_id`, `document_revision` and `vector_attempt`, and only for a cleanup or a [new cut](development.md#new-cut-with-pinecone).

Pinecone documents the effect of an unindexed field only for pod-based indexes, where a filter on it behaves as though the field did not exist. For serverless it documents none, so the last column says what Quarry does with the answer. Quarry drops hits that contradict the scope, so a missing field loses results and never widens access.

| Field | Needed by | Without it |
| --- | --- | --- |
| `doc_id` | Searches within listed documents, document sets or metadata conditions; document cleanup; new cuts; ID and collection backfills; `-verify` | Cleanup without prefix listing stays pending and is retried. Searches and backfills get the provider's answer for an unindexed field |
| `doc_type` | Searches that name a document type | Quarry drops hits of another type after the search, so results can be fewer |
| `collection` | Searches that name a collection; `-verify` | Quarry drops hits of another collection after the search, so results can be fewer |
| `tenant_id` | Grants searches; the grants check of `-verify` | Quarry drops hits of another tenant after the search, so results can be fewer |
| `document_revision` | Grants searches; cleanup of tagged revisions and of earlier attempts | Grants searches can miss tagged records. Cleanup skips the filter delete and deletes IDs that it verified, by listing or by query |
| `vector_attempt` | Cleanup of one attempt of a revision; new cuts | Cleanup as for `document_revision`. A new cut needs the earlier and the new chunks to be 10,000 at most |
| `revision_id` | Grants searches; new cuts with manifests; manifest revision cleanup by metadata, also with new manifest writes off | Grants searches can miss manifest records. Cleanup can match nothing, and listing is tried only if the provider rejects the filter |
| `document_incarnation` | Grants searches, also with new manifest writes off: the filter checks the stamp and its absence on older records | Grants searches can miss stamped or older records. PostgreSQL still decides which are current |

On compatible serverless indexes, a namespace schema overrides the index schema and inherits it when omitted; explicitly indexed fields have `filterable: true`. Inspect serverless targets via the `2026-07` provisioning API (retrieval queries remain on SDK `2025-10`, and LSN uses its `2026-07` data plane). With `PINECONE_INDEX_NAME` and `PINECONE_API_KEY` set for the target, run:

```sh
index=$(curl -fsS --proto '=https' --proto-default https \
  -H "Api-Key: ${PINECONE_API_KEY:?}" -H 'X-Pinecone-Api-Version: 2026-07' \
  "api.pinecone.io/indexes/${PINECONE_INDEX_NAME:?}") &&
host=$(printf '%s\n' "$index" | jq -er '.host') &&
printf '%s\n' "$index" | jq '.schema' &&
namespace=$(curl -fsS --proto '=https' --proto-default https \
  -H "Api-Key: ${PINECONE_API_KEY:?}" -H 'X-Pinecone-Api-Version: 2026-07' \
  "${host:?}/namespaces/__default__") &&
printf '%s\n' "$namespace" | jq '.schema'
```

For legacy pod targets, inspect `spec.pod.metadata_config.indexed` (omitted means all-metadata default):

```sh
index=$(curl -fsS --proto '=https' --proto-default https \
  -H "Api-Key: ${PINECONE_API_KEY:?}" -H 'X-Pinecone-Api-Version: 2025-10' \
  "api.pinecone.io/indexes/${PINECONE_INDEX_NAME:?}") &&
printf '%s\n' "$index" | jq '.spec.pod.metadata_config.indexed'
```

If discovery is denied, unsupported or ambiguous, confirm the configuration with its owner and complete the staging check before promotion; an empty query result never proves compatibility. If a required field is missing, provision a fresh index with all required fields or the all-metadata default. Replace the target with the writer freeze, reindex, verification and cutover commands in [Changing Models or Vector Stores](#changing-models-or-vector-stores), which preserve publication and authorization checks.

For the staging check, use a staging `PINECONE_API_KEY` and two disposable serverless dense cosine indexes. Provision both through the same path with matching dimension, cloud, region, read capacity mode and configuration, and embedding model and settings where applicable. Selective indexing must be available on a provisioning path that supports the Vectors API.

- `QUARRY_PINECONE_SELECTIVE_EXCLUDED_INDEX`: the index that omits only `document_incarnation`.
- `QUARRY_PINECONE_SELECTIVE_INCLUDED_INDEX`: the index with all fields above.

Confirm the resulting schemas in `__default__`.

Both the SDK description and provisioning fallback use HTTPS on `api.pinecone.io` (`PINECONE_CONTROLLER_HOST` does not apply). The SDK `2025-10` description must report an explicit, complete read capacity configuration for each target; with Dedicated capacity, both indexes must be `Ready` with matching node type, scaling strategy, and shard and replica counts. Retry after both targets are ready. Run:

```sh
GOMAXPROCS=4 go test -p 2 -count=2 -v ./internal/store/pinecone -run '^TestStagingSelectiveMetadataIndexing$'
```

Each run verifies both schemas before writing fresh synthetic IDs and checks inclusion, absence and complete grants filters. Keep the provider status and sorted synthetic match IDs; the included index must return exactly the expected controls, while transport, permission, throttling or freshness errors make the run inconclusive. Each run deletes written IDs and confirms cleanup (acknowledged visible write, acknowledged delete, empty fetch). Tear down affected disposable indexes if cleanup is inconclusive, tear down the rest afterward, and manage the staging key normally. Omitting `document_incarnation` is unverified on serverless and unmeasured on legacy pods.

#### Index Visibility Rollout

Deploy readers and migration 012 before enabling `INDEX_VISIBILITY_MODE=lsn` on all replicas sharing the queue. Earlier workers still complete jobs with null observations; drain or pause the queue during switching if every new job must record an LSN. Startup rejects `lsn` on non-serverless Pinecone indexes. To roll back, disable `lsn` and let active waits finish; both modes share job states and stored documents.

Before enabling `lsn`, verify write receipts and query watermarks in an isolated namespace on a serverless staging index (`QUARRY_PINECONE_STAGING_INDEX` and `PINECONE_API_KEY`); the check deletes its test vectors:

```sh
GOMAXPROCS=4 go test -p 2 -count=1 -v ./internal/store/pinecone -run '^TestStagingServerlessVisibilityHeaders$'
```

#### Hosted Vector Manifest Rollout

Review [writer journal durability](#postgresql-writer-journal-durability) before enabling synchronous failover for hosted manifests.

Apply migration 025 and grant `hosted_vector_revision_visible` before starting upgraded processes regardless of `HOSTED_VECTOR_MANIFEST`: every query checks active revisions through it. Serving logins with the flag off need no privilege on the three manifest tables because triggers retire revisions on deletion or job failure; only replicas with `HOSTED_VECTOR_MANIFEST=true` need the [manifest table grants](grant-catalog.md#database-roles) and run the sweeper.

- **Reader validation**: For documents with an active hosted revision (including scoped vectors), readers require matching hits carrying only the hosted revision ID and reject hits with tagged revision or attempt fields. For documents without an active revision, evidence reads validate unrevisioned hits against the persisted vector format.
- **Pre-ranking incarnation filter**: With explicit grants membership, Pinecone excludes stamped vectors from obsolete incarnations before ranking (up to 10,000 incarnation values per partition; see [Metadata Indexing](#metadata-indexing)). Same-incarnation revisions and unstamped historical vectors still consume candidate slots until SQL checks; service queries without explicit grants membership check incarnation and revision in SQL. The incarnation field counts toward Pinecone's 40 KiB per-vector metadata limit.
- **Rollout**: Upgrade every replica to revision-aware readers first, then enable `HOSTED_VECTOR_MANIFEST=true` on one replica and confirm `quarry_hosted_vector_cleanups_total` reports completions. To verify the pre-ranking filter on a disposable index (`QUARRY_PINECONE_STAGING_INDEX`, `PINECONE_API_KEY`), run `go test ./internal/store/pinecone -run '^TestStagingManifestIncarnationFilter$'` (writes and deletes two synthetic records and checks a full partition at top-K 1).
- **Mixed versions**: Revision-aware readers accept stamped hits, and historical unstamped hits only if their active publication did not require a stamp. Existing vectors need no rewrite; reindex or publish a new revision to stamp them. Rolling back to an older revision-aware reader keeps SQL validation and drops the pre-ranking filter.
- **Legacy retry recovery**: On serverless and pod indexes, upgraded workers can publish a manifested retry of an unscoped ingestion after an unacknowledged legacy upsert or expired abandoned claim (separate vector IDs; readers exclude legacy hits), while live claims or uncertain legacy deletes still block publication. Acknowledged legacy cleanup keeps earlier uncertainty intact for deletion safeguards and reconciliation. Legacy workers keep their original guard; upgrade workers before relying on this recovery (no schema change needed, and rollback keeps manifest reader checks).
- **Tagged documents**: A manifested retry can be published after any abandoned claim that has expired, also that of a delete, because the requests of a tagged attempt reach only tagged vectors, never those of a manifest. A live claim still blocks publication.
- **Rollback**: Set `HOSTED_VECTOR_MANIFEST=false` and keep at least one replica with the flag enabled and its grants until `scripts/reconcile` reports no `retired_revisions`, because only such a replica sweeps them. Without one, run `make reconcile ARGS="-apply"` against the same configuration. Before switching to PostgreSQL, follow [Drain hosted manifests before PostgreSQL](#drain-hosted-manifests-before-postgresql).
- **Attempts completed after a rollback**: An attempt that was interrupted before the rollback and then completed without manifests leaves its vectors in the index. Readers never return them, and they are removed when the document is deleted or fails.

#### SDK Deployment Verification

Verify SDK upgrades on staging via the [staging procedure](#smoke-testing-a-staging-deployment), recording a preexisting document before upgrading. Pinecone itself determines whether empty namespace `""` and `__default__` refer to the same data; SDK mapping alone does not.

Confirm `TestSmoke_PreexistingDocumentRemainsRetrievable` passes without skipping: the direct index check must find the preexisting document's vectors and a restricted service query must return at least one chunk. If the direct check succeeds but the service returns `no_evidence`, check `MIN_RELEVANCE_SCORE` and the query before retrying. This test only reads the document; the other smoke tests create and delete their own. Promote only after the suite passes. To roll back, revert the SDK inside a deletion-aware build per [rollback after activation](#rollback-after-activation); stored documents and vectors are unaffected.

### PostgreSQL Vectors

Install pgvector 0.8 or later (for example `pgvector/pgvector:1.0.0-pg16-bookworm` or your PostgreSQL major version's package); the offline quick start's stock PostgreSQL image lacks pgvector. Quarry is tested with pgvector 0.8.7 and 1.0.0 on PostgreSQL 16, and with 1.0.0 on PostgreSQL 18. pgvector 1.0 no longer supports PostgreSQL 14, so on PostgreSQL 14 stay on 0.8.7. See [Choose the pgvector image](#choose-the-pgvector-image) before you replace the image of an existing volume. Follow [database roles](grant-catalog.md#database-roles) for data-only serving logins, or [vector schema initialization](architecture.md#postgresql-vector-schema) if startup initializes pgvector.

**Memory for the vector index**: Give the database enough memory to hold it. With 1,024 dimensions it takes about 8 KB for each chunk, so 100,000 chunks need about 800 MB. A search without a filter looks at 1,000 chunks in the index, and in a store of that size it read about 80 MB of it. If the index does not fit into memory, the disk decides the time: with 3,000 reads per second, that is about three seconds.

When the index has missed a [group of chunks](architecture.md#postgresql-vector-schema), a search reads every vector, about 4 KB each with 1,024 dimensions. In a store of 100,000 chunks that took 0.15 to 0.5 s. A lower number of chunks, as below, also turns this off.

In memory, the processor decides: on ten cores, eight searches at once reached about 240 per second with 9,900 chunks, where each one is compared, 400 with 29,869 and 170 to 370 with 100,000.

As the owner of the database you can lower the number for all new connections. The first statement loads pgvector. Without it, PostgreSQL lets only a superuser set the number and does not check it:

```sql
SELECT '[1]'::vector;
ALTER DATABASE rag SET hnsw.ef_search = 100;
```

Restart the service afterwards. Every value from 1 to 1,000 is used, except 40, the default of pgvector, which counts as not set. A lower number misses more chunks. In a store of 100,000 chunks, 1,000 found 99 percent of the ten nearest, 400 found 94, 100 found 87 and 40 found 80. `ALTER DATABASE rag RESET hnsw.ef_search` goes back to 1,000.

In `AUTHZ_MODE=grants`, leave the number unset. Every search there has grants, and the default of 1,000 chunks does not apply to it. A search with metadata conditions never uses the number. For any other search above `PGVECTOR_EXACT_SCOPE_MAX`, PostgreSQL chooses the plan, and if it takes the index, the search starts with 40 chunks or with the number set here.

**An index from an earlier version**: New vector tables get an index with `ef_construction = 128`, which links the chunks more carefully than 64, the default of pgvector. An existing index keeps its number. In a generated store with four separate subjects, about one of six indexes with 64 left out a group of 6 to 168 chunks. In 13 indexes over real text from three sources this did not happen.

As the owner of the index you can build it again while searches go on. That needs free disk space of the size of the index. Run each statement separately, outside a transaction block:

```sql
SET statement_timeout = 0;
ALTER INDEX idx_chunk_vectors_embedding SET (ef_construction = 128);
REINDEX INDEX CONCURRENTLY idx_chunk_vectors_embedding;
```

- **Vector generation**: The index of a [generation](architecture.md#vector-generations) is named `idx_chunk_vectors_<generation>_embedding`.
- **Interrupted build**: The old index stays in use, but an invalid one with the suffix `_ccnew` remains. It can take as much space as the old one, and every new chunk can then take longer to store. Remove it with `DROP INDEX CONCURRENTLY idx_chunk_vectors_embedding_ccnew` before you try again. After several attempts the suffix also has a number.
- **Time**: With 29,869 chunks and the default of 64 MB for `maintenance_work_mem`, the build took 35 s. If you raise it in a container with the default 64 MB of shared memory, run `SET max_parallel_maintenance_workers = 0` first. The build otherwise stops with `could not resize shared memory segment`.

When [`PGVECTOR_EXACT_SCOPE_MAX`](configuration.md#environment-variables) is `0`, startup skips the exact-scope composite indexes; when enabled, startup validates both and builds missing ones concurrently. On a populated database, prebuild them before enabling exact search so the builds can finish outside the 30-second startup deadline. Check both names in the schema owning `chunk_vectors` using the application's search path and a superuser or role with effective `pg_read_all_stats`:

```sql
SELECT n.nspname AS vector_schema, expected.name, object.relkind,
       i.indrelid = v.oid AS on_vector_table,
       i.indisvalid AS valid, i.indisready AS ready, i.indislive AS live,
       CASE WHEN pg_has_role('pg_read_all_stats', 'USAGE') THEN
           EXISTS (SELECT FROM pg_stat_progress_create_index p
                   WHERE p.index_relid = object.oid)
       END AS building,
       pg_get_indexdef(i.indexrelid) AS definition
FROM pg_class v
JOIN pg_namespace n ON n.oid = v.relnamespace
CROSS JOIN (VALUES ('idx_chunk_vectors_collection_doc_type'),
                   ('idx_chunk_vectors_doc_type_document_id')) AS expected(name)
LEFT JOIN pg_class object ON object.relnamespace = v.relnamespace
                         AND object.relname = expected.name
LEFT JOIN pg_index i ON i.indexrelid = object.oid
WHERE v.oid = 'chunk_vectors'::regclass;
```

Verify `relkind = 'i'`, `on_vector_table = true`, `valid`, `ready` and `live` for each existing object, matching the nonunique B-tree definitions and key order below (default operator classes, collations and sort order; no expressions, included columns or predicates).

For each missing index, run its statement separately outside a transaction block (replacing `public` with the reported vector schema if needed), then rerun the catalog check:

```sql
SET statement_timeout = 0;
CREATE INDEX CONCURRENTLY idx_chunk_vectors_collection_doc_type ON public.chunk_vectors USING btree (collection, doc_type, document_id);
CREATE INDEX CONCURRENTLY idx_chunk_vectors_doc_type_document_id ON public.chunk_vectors USING btree (doc_type, document_id);
```

Resolve any name conflict or incompatible definition before enabling exact search. Wait if `building` is true; if null, have a privileged operator repeat the check. Before recovering an interrupted build, confirm it belongs to `chunk_vectors`, matches the intended definition and has `valid = false`, `live = true` and `building = false`; the table owner then runs `DROP INDEX CONCURRENTLY` on the schema-qualified index, runs the create statement separately, and repeats the catalog check before enabling exact search.

#### Choose the pgvector image

The `pgvector/pgvector` images of 0.8 and the images of 1.0 whose tag ends in `-bookworm` are built on Debian 12. The other 1.0 images, such as `1.0.0-pg16`, are built on Debian 13, which has a newer C library. PostgreSQL sorts text with that library. A new volume can use either.

An existing volume should keep a `-bookworm` image. It then needs no step by hand: the extension in the database stays at its old version, which works with the new image. `ALTER EXTENSION vector UPDATE` is optional.

With an image on Debian 13 PostgreSQL cannot tell whether text still sorts as it did when the indexes of an existing volume were built. If the order has changed, an index on text can miss rows, and a unique index can accept the same key twice. PostgreSQL warns until you have rebuilt these indexes and recorded the new version. `psql` prints the warning:

```text
WARNING:  database "rag" has a collation version mismatch
DETAIL:  The database was created using collation version 2.36, but the operating system provides version 2.41.
```

Without `psql`, compare the two versions of each database; they differ while the warning lasts:

```sql
SELECT datname, datcollversion, pg_database_collation_actual_version(oid) FROM pg_database;
```

Stop every Quarry process before you change the image, and start them after these steps. Connect with `psql` as the owner of the database, and rebuild the indexes on text:

```sql
SELECT format('REINDEX INDEX %s', indexrelid::regclass) FROM pg_index
WHERE 'pg_catalog."default"'::regcollation = ANY(indcollation) \gexec
```

This leaves out the vector indexes, which do not sort text. `REINDEX DATABASE` would rebuild them too, which can take minutes for 100,000 chunks and needs room for a second copy of each index.

If every statement succeeded, record the new version. Replace `rag` with the name of your database:

```sql
ALTER DATABASE rag REFRESH COLLATION VERSION;
```

The warning is gone for the next connection. Each other database of the server, `postgres` among them, keeps its own warning until it is refreshed too. To go back to an image on Debian 12, repeat these steps with that image.

pgvector 1.0 turns on iterative index scans for HNSW by default. Quarry sets the scan mode in every statement that uses the index, so the new default does not change its results.

### Changing Models or Vector Stores

Changing only the chat model reuses existing vectors when the embedding model and dimensions stay the same. Changing the embedding model, its revision or dimensions, or the vector store moves the corpus to a new vector generation staged beside the live target while keeping every document and chunk identity, allowlist, citation and fingerprint valid. Configuration changes alone never copy completed documents; replicas sharing an ingestion queue must use the same vector store and embedding model. Use [`make reindex`](development.md#vector-reindex-scriptsreindex) in the order below.

#### Check at the start

Vectors of two embedding models cannot be compared, even if they have the same length. Before a server opens its port or processes a document, it embeds up to five stored chunks again and compares the results with the stored vectors. The text of these chunks goes to the configured embedding provider at each start. The name and address of the model do not matter.

| Similarity of the samples | Reaction |
|---|---|
| All at least 0.9 | One info line |
| All below 0.5 | The server does not start and exits with status 1: another model wrote the vectors |
| Some below 0.5 | Start with a warning: vectors of two models are mixed |
| Otherwise | Start with a warning: another version of the model, or a strong quantization |
| No result within 10 seconds | Start with a warning, then a new attempt every 30 seconds until there is one |

- **After a refusal**: Configure the model that wrote the vectors, or follow the [reindex procedure](#reindex-procedure). In a rolling change the new servers stop and the old ones keep answering. A restart policy repeats the start, and each one sends up to five chunks to the provider again.
- **To start at once**: Set `EMBEDDING_MODEL_CHECK=false`, for example when the old model no longer exists. Search then does not find the old documents reliably, and new documents get vectors of the configured model next to the old ones. Reindex soon, then remove the setting, because without the check no later change of the model is noticed.
- **Stored names that the login may not read**: After an update, a database login with rights on single columns lacks one [for names](grant-catalog.md#pgvector-and-generation-privileges). The check then compares the text alone. If all samples are below 0.5, the server does not start, as without names. The error and both warnings name the grant.
- **No result**: The model server gave no vector, or the samples that it answered all differ and the others got no answer, for example at a rate limit.
- **Late result**: If a later attempt finds another model, the running server finishes its open requests and stops with the same message and status 1. Documents uploaded before that attempt can hold vectors of the wrong model. Upload them again after the correction.
- **Not checked**: An empty vector store, offline mode, and a Pinecone index that cannot list its keys, which logs one warning. A model that is exchanged while the server runs is noticed at the next start. Restart the server right after such an exchange: a document that waits for its next attempt can otherwise get vectors of both models.

#### Preconditions

- **Migration 016 and live binding**: Run a release with migration 016 on every replica and worker first; earlier releases ignore the writer freeze and active-generation pin. Start a replica with the live configuration to bind the physical legacy target before running reindex.
- **Target provisioning**: For Pinecone, provision a ready cosine index of the new dimension. For PostgreSQL, pre-create `chunk_vectors_<generation>` and its indexes as the metadata owner, or grant a maintenance login schema creation and `documents` reference privileges (see [vector reindex database privileges](#vector-reindex-database-privileges)).
- **Migration 041 and pending staging writes**: Before applying migration 041, stop pre-upgrade staging executables and all processes that can dispatch mutations to the staging target, then apply it before running updated maintenance commands. On rollback, keep migration 041 installed and use the updated maintenance executable or leave staging and recovery disabled.
- **Unacknowledged staging writes**: A write stays pending if the target may still apply it: after a timeout, a lost connection or an error that does not rule it out, such as an internal error. A certain refusal leaves nothing pending; fix the cause and restage.
- **Confirming an unacknowledged write**: First stop all dispatch-capable senders for the bound target and obtain provider-side evidence that the exact mutation can no longer change the target. A database disconnect, context error or empty read is insufficient; migration 041 assigns an identity to legacy pending rows without settling them. Keep the journal held when evidence is unavailable.
- **Tagged corpora moving to PostgreSQL**: Upgrade every serving, worker and cleanup binary to a release supporting tagged pgvector documents and apply the pgvector deletion grant to restricted serving and cleanup logins ([database roles](grant-catalog.md#database-roles)).

#### Reindex procedure

1. **Write the profile and run inventory.** Declare provider, model, exact revision, dimensions, `cosine` and the configured [text settings](development.md#text-settings), then resolve every blocker. Advisory `documents.deleting_or_held` counts each existing document once if `deleting` or backed by a held/unfinalized receipt (and can overlap status totals); `open_deletions` counts all unfinalized receipts including absent documents, and the `open_deletion_ids` cap limits only the list. Document and receipt counts run in separate read-committed queries, so concurrent cleanup can commit between them.
2. **Attest the source or prepare re-embedding.** The choice depends on whether you know what produced the legacy vectors:
   - **Known profile**: Configure every legacy replica with it and run `-attest-source -apply`. Attestation waits for admitted transactions and rejects while running job attempts exist. Afterwards a running replica with other settings can no longer admit or claim work. If only its text settings differ, a restart is enough.
   - **Unknown profile**: Skip attestation. Staging embeds every stored chunk again, so pass `-max-embed-calls`.
   - **Another embedding model**: Configure the new model for the commands from here on and leave the live servers and the names of the live index as they are ([settings per command](development.md#settings-per-command)). Pass `-max-embed-calls` whenever staging needs to compute vectors.
3. **Stage vectors.** Run staging with `-apply` while serving continues, resuming bounded runs with the reported cursor until a run reports no `stopped`. Documents that arrive during a run are counted in `missing_documents`; the catch-up in step 5 stages them.
   - **Deleted documents**: A deletion also removes the staged vectors of a PostgreSQL target. It does not reach a staged Pinecone index: the text of the document stays there until the next staging run that reaches its end removes it. Delete an index that you no longer continue.
4. **Freeze writers.** Freeze for the target generation and wait for the settling time; reads continue while [writes pause](api.md#writer-pause).
   - **Open receipts**: Freeze waits for unfinalized deletion receipts to clear from `document_deletions`, and activation refuses to switch while any remain. Both report up to 20 document IDs in `open_deletion_ids`; inventory reports them without blocking staging. Clear them via [Recover open deletion receipts](#recover-open-deletion-receipts).
   - **Evaluation fixtures**: Freeze and activation refuse a target in a different vector store than an active [evaluation fixture](development.md#evidence-evaluation), because only workers attached to the fixture's store can lease its job or delete it by receipt. Delete each such fixture by its original receipt first, or thaw, delete and freeze again. A receipt with an unknown binding blocks as well; resolve it as that section describes.
5. **Catch up, verify and activate.** Work through these steps under the freeze:
   1. **Catch up**: Start staging again from the beginning and resume bounded runs until `complete: true`.
   2. **Verify**: Verify with declared thresholds and `-apply` to record the result. For another embedding model or an unknown profile, add `-max-embed-calls`, at least as high as `-sample-size` ([why](development.md#verification)). If records are missing, invalid or different, `-apply` opens their documents for staging again (`reopened_documents`): stage from the beginning without `-after`, then verify again. Vectors that cannot be reused are embedded again. New Pinecone records become visible late, so verify without `-apply` first, which changes nothing.
   3. **Preview**: Run `make reindex ARGS="-activate -generation <name>"`. `ready: true` with `applied: false` means the advisory checks passed. Preview and apply report readiness blockers before scanning the corpus. Activation then proves the full corpus digest within `-max-documents` and confirms that the freeze and active generation still match.
   4. **Switch**: Rerun with `-apply`; the database checks again under lock. A confirmed switch reports `ready: true` and `applied: true` and leaves the freeze in force. Otherwise see [Activation blockers and lost responses](#activation-blockers-and-lost-responses).
6. **Deploy replicas on the new generation.** Apply [serving grants](grant-catalog.md#database-roles) for the promoted table and, with `KEYWORD_SEARCH=on`, for its [table of words](development.md#words-of-stored-chunks-scriptswords), then deploy every queue-sharing replica with `VECTOR_GENERATION` set to the new generation, the embedding model, revision and dimensions of its profile, and `PINECONE_INDEX_NAME` for Pinecone. Replicas on another generation or with another model cannot start or write.
7. **Thaw writers.** Resume writes with `-thaw -apply`.

**Corpora already moved from PostgreSQL to Pinecone in grants mode**: Earlier releases answered queries over the moved documents without evidence, although verification had passed. Do not move them again. Deploy the current release on every replica and repeat a query as an owner: it finds the documents at once, with the same index and generation and without a command to run. A replica on the earlier release still finds nothing, so answers can differ until the rollout ends.

Keep the old target for rollback. Post-thaw writes exist only in the new target, so catch the old target up before switching back: freeze for the old generation, stage (frozen catch-up prunes stale retired-target keys against PostgreSQL), verify, activate and redeploy the old settings. For tagged corpora, keep upgraded binaries and current metadata during rollback so readers verify the published attempt and cleanup resumes receipts. For an unattested legacy source, keep the original target intact and prepare a separate rollback generation with a known profile if you need to return to the previous serving encoder.

**Cost of switching back**: Staging reuses the vectors that the old target still holds for unchanged chunks. It embeds all others while writes are paused, mainly documents added or changed since the switch, so set `-max-embed-calls` for them. The upper bound in inventory also counts the chunks that are reused.

#### Recover open deletion receipts

Clear open receipts blocking freeze or activation without bypassing the freeze:

1. Thaw writers: `make reindex ARGS="-thaw -apply"`.
2. Inspect receipts with `make cleanup IDS="--list-held"`. Match each reported `document_id` and `incarnation` against any saved value, and branch on `document_present` (the status endpoint returns `404` for both hidden `deleting` rows and absent rows):
   - `document_present=true`: repeat deletion with the saved incarnation via `X-Document-Incarnation`, `Client.DeleteDocumentIncarnation`, or `make cleanup IDS="<document-uuid>@<incarnation-uuid>"`. Before checkpointed deletion is active these return `412`; repeat the delete by ID without an incarnation.
   - `document_present=false` with an unfinished `legacy_reservation`: a qualified retry returns `404` when checkpointed deletion is active. Follow [Quarantine and Hold Release](#quarantine-and-hold-release) to pause mutators (including pre-upgrade processes) and verify settlement in the original backend.
   - For that reservation, confirm that no claim is active and that the configured backend and source match the receipt. Then run `make cleanup IDS="--release-held <document-uuid> <incarnation-uuid>"` with the permissions and credentials for that backend and source. The existing receipt already reserves the UUID; use `--quarantine` only for an absent UUID needing quarantine.
   - Mismatched identity, missing receipt, or unsupported open receipt on an absent row: stop and investigate before acting.
3. After you finish the reported receipts, freeze writers again with `make reindex ARGS="-freeze -apply -generation <name>"`. If the report lists more open receipts, repeat this recovery; otherwise continue with step 5 of the [reindex procedure](#reindex-procedure).

A finalized quarantine hold can continue preventing UUID reuse while allowing reindex to proceed.

#### Activation blockers and lost responses

If activation reports `ready: false`, resolve each reported reason before retrying:

- **Missing or wrong freeze**: Freeze for the target generation; if another generation is frozen, thaw first.
- **Freeze settling**: Wait until `-quiesce` has elapsed since freezing.
- **Active work**: Let live ingestion leases finish. A lease that expires counts until `-quiesce` has passed after it. `uncommitted_jobs` counts open transactions that have changed the job queue; each one blocks until it ends. `pg_locks` shows its `pid` (`RowExclusiveLock` on `ingest_jobs`); a row without a `pid` is a prepared transaction, listed in `pg_prepared_xacts`. Then [recover open deletion receipts](#recover-open-deletion-receipts).
- **Missing verification or corpus drift**: Finish catch-up and verify again.
- **Already active**: Continue with step 6 of the [reindex procedure](#reindex-procedure).
- **Unconfirmed outcome**: Check the active generation before retrying.

After an activation refusal, rollback has a three-second deadline. If any database response is lost while holding the generation lock (activation begin, rollback or commit, or any staging or verification checkpoint), the command closes its dedicated connection before reporting so PostgreSQL releases the advisory lock when the session ends.

#### Drain hosted manifests before PostgreSQL

Apply migration 047 before inventory or activation of any PostgreSQL generation (including rollback to PostgreSQL), and migration 048 before an unbound legacy generation first routes to PostgreSQL. See [Active vector binding and switch guards](#active-vector-binding-and-switch-guards) for migrations 049 and 051.

- **Migration 047 counts**: Inventory reports `hosted_manifest_cutover` with `writing`, `active` and `retired` counts plus a separate cleanup queue count (which can overlap `retired`). Counts are advisory for staging (active hosted revisions must still pass PostgreSQL compatibility checks), and activation requires all four to be zero.
- **Refusal reporting**: If writing the activation report fails during refusal, stderr includes the drain reason, write error and collected counts; if the DB guard blocks activation and count refresh fails or returns zero, check the original source before retrying (retrying preview with a working output gives a fresh JSON snapshot).
- **Migration 048 legacy binding**: Enforces the drain on serving startup, cleanup startup, and registry inserts/updates routing active `legacy` to PostgreSQL. Use `READ COMMITTED` for the first binding and keep the guard installed on binary rollback.
- **Migration 048 deadlock/lock recovery**: Replacing the `vector_state` trigger and adding `vector_generations` triggers can deadlock (`40P01`) with an open registry write or hit the 15-second lock timeout (`55P03`), rolling back SQL and history ([migration runner](configuration.md#schema-migrations)). See [Recover from a migration 048 lock failure](#recover-from-a-migration-048-lock-failure).

Keep the original Pinecone index, host, namespace and credentials available until drain is verified. Resume or settle writing attempts on that index, delete abandoned documents through the authorized incarnation-qualified path against the original source, and drain retired work there with the manifest sweeper or applied reconciliation. Let leases, drain windows and retries finish, confirm old writers cannot send and their requests settled, and if frozen, thaw then refreeze, catch up and verify after cleanup.

Keep the switch blocked during outages or unresolved settlement/cleanup. For uncertain ownership from earlier switches, establish the proven original target before sweeping and never delete journal rows directly (use registered-generation cutover after draining a recovered legacy Pinecone binding; pre-upgrade stranded work needs incident recovery on the original hosted target). Migration leaves existing bindings and journal rows intact; zero counts cover only the current journal, so lost or previously declared-converged records need separate verification.

#### Recover from a migration 048 lock failure

Work in a maintenance window:

1. Pause new reindex/attestation runs, serving and maintenance processes, and scheduled work using the metadata schema.
2. Finish or roll back open transactions holding locks on its tables.
3. Confirm no other migration invocation is active.
4. Run the [owner migration command](grant-catalog.md#database-roles) as schema owner from the upgraded release per the [metadata schema rule](#postgresql-metadata-schema).
5. Verify version 48 in `schema_migrations` and all seven triggers (six from 048: `hosted_manifest_cutover_guard` on `vector_state`, four `hosted_manifest_legacy_registration_*` on `vector_generations`, `hosted_manifest_insert_recheck` on `hosted_vector_manifests`; plus `hosted_manifest_insert_guard` from 047), then resume traffic (rerunning verifies checksums without changes):

```sql
SELECT version, name FROM schema_migrations WHERE version = 48;
SELECT c.relname, t.tgname FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid
WHERE c.relnamespace = 'public'::regnamespace AND t.tgname LIKE 'hosted_manifest%'
  AND NOT t.tgisinternal ORDER BY 1, 2;
```

Substitute your schema for `public`. If a registration aborted, inspect `vector_generations` and retry the whole registration after migration 048 commits. After cancellation or connection loss during commit, check `schema_migrations` in a new session before retrying. Never rerun part of the script, edit history manually or reverse it.

#### Active vector binding and switch guards

Apply migration 049 to make the active vector route immutable in place. Without it, direct SQL with the reindex grants can change the effective store under the same generation name while the hosted journal still belongs to the original route. The guard compares identities and does not call the provider, so it also holds during provider outages; only the first binding to PostgreSQL reads the hosted journal.

Apply migration 051 to guard changes of the active generation. Direct edits behave as follows:

| Direct edit | Result |
|---|---|
| Bind or register `legacy` to Pinecone for the first time | Allowed |
| Bind or register `legacy` to PostgreSQL for the first time | Requires READ COMMITTED and a zero hosted journal |
| Change or clear a recorded physical `legacy_store`, `legacy_target` or `legacy_host` | Refused |
| Change the active generation outside READ COMMITTED | Refused |
| Change the active generation to a name other than `legacy` that has no registry row | Refused |
| Change the name, store, target or host of the active generation's registry row, or delete the row | Refused |
| Insert the active name, or rename another row into it, when it is not `legacy`, or when it differs from the recorded physical binding or profile | Refused |
| Record a physical binding that differs from a registered `legacy` row | Refused |
| Record the exact physical identity, retry a registration or assign unchanged values | Allowed |

Migration 049 refusals return SQLSTATE `55000`, constraint `active_vector_binding_guard`, message `active vector binding cannot change in place`. Registry edits lock `vector_state` first; opposite lock order causes a retryable deadlock, and stale `REPEATABLE READ` or `SERIALIZABLE` transactions get `40001` or the refusal — roll back and retry in a fresh transaction. To replace or roll back a route (even with zero journal counts), stage a separate generation and activate it through the freeze, catch-up, verification and activation steps of the [reindex procedure](#reindex-procedure). The migration repairs no existing mismatch; recover it as described in [Drain hosted manifests before PostgreSQL](#drain-hosted-manifests-before-postgresql).

Migration 049 locks `vector_state` and `vector_generations` without waiting. If serving, reindex or maintenance sessions hold either table, it fails with `55P03` and applies nothing. An earlier migration that alters one of these tables waits up to the 15-second lock timeout before it fails in the same way. The column preparation for migrations 003 and 004 on `documents`, which runs on databases whose history predates them, does the same. The migrations before the failed one stay applied. Retry in an owner maintenance window after those sessions finish.

Replicas, `make cleanup` and `scripts/grant-catalog -migrate` apply migrations when they start, and a replica whose startup migration fails with `55P03` exits. Under steady write load a rolling deploy can therefore restart repeatedly until the old replicas stop, so start the new release with writers stopped or in the maintenance window. Keep migration 049 installed on binary rollback; the binder and attestation routines of older binaries keep working.

Migration 051 refuses active-generation switches outside `READ COMMITTED` (`generation activation requires READ COMMITTED`) or to an unregistered name other than `legacy` (`generation activation requires a registered generation`), both with SQLSTATE `55000` and constraint `hosted_manifest_cutover_guard`. A `REPEATABLE READ` or `SERIALIZABLE` transaction can read a registry row that another session has since moved, deleted, inserted or renamed, and an unregistered name resolves through the recorded legacy binding without the drain check. Either could make PostgreSQL the effective store while hosted manifest work remains.

Switching to unregistered `legacy` still resolves through the legacy binding, and `make reindex` activation and rollback already use `READ COMMITTED` and a registered target. Migration 051 itself takes a short lock on `vector_state` and fails with `55P03` while a session holds a write or maintenance lock on that table, such as an open transaction that changed it or a running `ANALYZE`, `VACUUM` or index build. Retry the migration after that session finishes.

#### Vector reindex database privileges

Run `make reindex` as the metadata schema owner, or provision a dedicated maintenance login (`quarry_reindex`) with `CONNECT` on the metadata database following the [metadata schema rule](#postgresql-metadata-schema). Substitute your schema for `public` and your login for `quarry_reindex`.

Every `make reindex` mode (inventory, staging, freeze, verification, activation, thaw, source attestation, check of the active index) requires these grants:

```sql
GRANT USAGE ON SCHEMA public TO quarry_reindex;
GRANT SELECT ON public.documents, public.chunks, public.document_deletions,
  public.ingest_jobs, public.evaluation_fixtures, public.document_pdf_extractions,
  public.hosted_vector_revisions TO quarry_reindex;
GRANT SELECT, INSERT, UPDATE ON public.vector_generations TO quarry_reindex;
GRANT SELECT, INSERT, UPDATE, DELETE ON public.vector_generation_documents TO quarry_reindex;
GRANT SELECT, UPDATE ON public.vector_state TO quarry_reindex;
GRANT EXECUTE ON FUNCTION public.grant_catalog_document_tenant(uuid, uuid) TO quarry_reindex;
GRANT EXECUTE ON FUNCTION public.hosted_manifest_cutover_counts() TO quarry_reindex;
```

PostgreSQL checks `EXECUTE` on `grant_catalog_document_tenant(uuid, uuid)` when initializing revision queries in inventory, staging, verification and activation, even when `documents` is empty or no document is assigned in the grant catalog.

When `VECTOR_STORE=postgres` is the source or target, also grant vector table access:

- **Legacy source or rollback target (`chunk_vectors`)**: Grant `SELECT` for reads/verification, or `SELECT, INSERT, UPDATE, DELETE` when staging rollback into `legacy` (omit `INSERT, UPDATE, DELETE` if never rolling back to `legacy`). Before rollback, the table owner must prepare base indexes and (when exact search is enabled) [exact-scope indexes](#postgresql-vectors), because staging validates them and creates missing ones:

```sql
GRANT SELECT, INSERT, UPDATE, DELETE ON public.chunk_vectors TO quarry_reindex;
```

- **Generation tables (`chunk_vectors_<generation>`)**: Retain or re-grant `SELECT` on a promoted generation used as a future reindex source; grant `SELECT, INSERT, UPDATE, DELETE` for staging or rollback targets. Pre-install pgvector 0.8+ if the maintenance login cannot create extensions. Choose one provisioning pattern:
  - **Pre-created by metadata owner (required under [grant catalog database roles](grant-catalog.md#database-roles) where non-owners lack schema `CREATE`)**: Create `chunk_vectors_<generation>` with the [vector schema](architecture.md#postgresql-vector-schema) columns, HNSW (`vector_cosine_ops`), `document_id` and `collection` indexes (plus [exact-scope indexes](#postgresql-vectors) when `PGVECTOR_EXACT_SCOPE_MAX` is positive), then grant table access to `quarry_reindex` (and `quarry_service` before cutover). `make reindex` verifies and skips creation, so `quarry_reindex` needs no schema `CREATE` or `REFERENCES` on `documents`:

```sql
CREATE TABLE public.chunk_vectors_<generation> (
  chunk_id TEXT PRIMARY KEY,
  document_id UUID NOT NULL REFERENCES public.documents(id) ON DELETE CASCADE,
  chunk_index INTEGER NOT NULL,
  doc_type TEXT NOT NULL,
  collection TEXT NOT NULL DEFAULT '',
  text TEXT NOT NULL,
  kind TEXT,
  quality TEXT,
  token_count INTEGER NOT NULL,
  embedding vector(<dimensions>) NOT NULL,
  pages INTEGER[] CONSTRAINT quarry_layout_pages_check
    CHECK (pages IS NULL OR (cardinality(pages) BETWEEN 1 AND 1000 AND array_ndims(pages) = 1 AND array_lower(pages, 1) = 1)),
  table_ids TEXT[] CONSTRAINT quarry_layout_table_ids_check
    CHECK (table_ids IS NULL OR (cardinality(table_ids) BETWEEN 1 AND 250000 AND array_ndims(table_ids) = 1 AND array_lower(table_ids, 1) = 1)),
  row_ids TEXT[] CONSTRAINT quarry_layout_row_ids_check
    CHECK (row_ids IS NULL OR (cardinality(row_ids) BETWEEN 1 AND 250000 AND array_ndims(row_ids) = 1 AND array_lower(row_ids, 1) = 1))
);
CREATE INDEX idx_chunk_vectors_<generation>_embedding ON public.chunk_vectors_<generation> USING hnsw (embedding vector_cosine_ops) WITH (ef_construction = 128);
CREATE INDEX idx_chunk_vectors_<generation>_document_id ON public.chunk_vectors_<generation> (document_id);
CREATE INDEX idx_chunk_vectors_<generation>_collection ON public.chunk_vectors_<generation> (collection);
CREATE INDEX idx_chunk_vectors_<generation>_collection_doc_type ON public.chunk_vectors_<generation> (collection, doc_type, document_id);
CREATE INDEX idx_chunk_vectors_<generation>_doc_type_document_id ON public.chunk_vectors_<generation> (doc_type, document_id);
```

Use a standalone table and retain the three named layout checks exactly as shown, validated and enforced. Opening a generation checks this schema through the PostgreSQL catalogs, and initialization checks it before preparing indexes.

```sql
GRANT SELECT, INSERT, UPDATE, DELETE ON public.chunk_vectors_<generation> TO quarry_reindex;
```

  - **Created by the maintenance login** (forbidden under grant catalog role provisioning because it grants non-owner schema `CREATE`): Grant schema `CREATE` and `REFERENCES` on `documents`:

```sql
GRANT CREATE ON SCHEMA public TO quarry_reindex;
GRANT REFERENCES ON public.documents TO quarry_reindex;
```

The maintenance login owns self-created tables/indexes and must build exact-scope indexes and grant serving access before cutover:

```sql
GRANT SELECT, INSERT, UPDATE, DELETE ON public.chunk_vectors_<generation> TO quarry_service;
```

#### Superseded vector cleanup

Apply migration 042 before running `make reconcile ARGS="-superseded-unrevisioned -apply"`. Run as metadata schema owner or add these grants to the [vector reindex database privileges](#vector-reindex-database-privileges) (reads documents, jobs, deletion receipts, active revision pointers and manifests; serving roles need no new grants):

```sql
GRANT SELECT ON public.hosted_vector_manifests TO quarry_reindex;
GRANT EXECUTE ON FUNCTION public.vector_writer_state(), public.document_deletion_reserved(uuid) TO quarry_reindex;
```

1. **Stop external writers.** Stop legacy and external writers bypassing the database writer gate, including direct upsert or delete jobs on the index.
2. **Freeze the active generation.** Run `make reindex ARGS="-freeze -apply -generation <active-generation>"` (for example `legacy`) and wait at least 60 seconds with no running job leases or open deletion receipts.
3. **Preview and apply exact-ID deletion.** Preview with `make reconcile ARGS="-superseded-unrevisioned"`, then apply with `make reconcile ARGS="-superseded-unrevisioned -apply"`. Cleanup holds the generation lock and leaves the freeze unchanged; `-page` bounds listed and selected IDs per page.
4. **If deletion or checkpointing fails, verify sender shutdown.** Keep writers frozen and disable old maintenance dispatch and restart paths. Run apply again to list any pending batch (`generation`, reservation UUID, sender UUID, exact IDs). Correlate the sender UUID in the invocation logs with its supervisor, and prove that the process exited or that network egress or provider credentials permanently prevent it from sending to the target:
   - Credential revocation is sufficient only if it covers every route the sender can use, including shared credentials.
   - A stop signal, disconnected database session, paused container, expired deadline, absence of in-flight requests or PID alone cannot establish exit.
   - If a migration assigned the sender UUID or the invocation logs are missing, stop and verify every process that could dispatch cleanup against the bound target, including older maintenance executables.
5. **Confirm Pinecone settlement and clear the batch.** After you establish the shutdown, confirm with Pinecone that every request already submitted for the recorded IDs on the pinned index and default namespace settled:
   - A timeout or a fetch that omits the IDs does not prove settlement.
   - If either confirmation is unavailable, keep the freeze and the reservation.
   - With both confirmations, run `make reconcile ARGS="-superseded-unrevisioned -apply -confirm-sender-stopped=<sender-uuid> -confirm-target-drained=<reservation-uuid>"` without `-page-token`. This clears only that batch and restarts scanning from the beginning; confirm each later batch separately even with identical IDs.
6. **Thaw writers.** After the final pass and provider convergence, run `make reindex ARGS="-thaw -apply"` and resume external writers. Thaw and activation block while a batch is pending; on binary rollback, keep migration 042 and an updated reconciliation binary available.

Paging notes: a response exceeding the receive limit falls back to smaller exact-ID fetches (adding billed requests), and a smaller `-page` reduces response size and per-page work. Failed listing, fetching (oversized single record, quota or provider error) or ownership lookup stops the scan and keeps the cursor of the failed page in `next_page_token`, so the next run can repeat that page.

Each reservation and each invocation gets a fresh UUID, and a stale confirmation pair stops the command before it scans.

### AWS Credentials

Set `AWS_REGION` for any selected AWS service and grant resource access. Clients use the default credential chain (shared config, web identity, IAM roles). When using static credentials, set `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` together, plus `AWS_SESSION_TOKEN` if temporary.

### AWS Retries and Deadlines

Bedrock and S3 use SDK standard retries up to [`AWS_MAX_ATTEMPTS`](configuration.md#environment-variables), with a 10-second maximum calculated backoff and no client-side retry quota. `ModelTimeoutException` and `ModelNotReadyException` are added as retryable errors, and a valid `x-amz-retry-after` header can extend backoff by up to five seconds within the request deadline. Each embedding call uses [`EMBED_TIMEOUT`](configuration.md#environment-variables); see [query time budget](architecture.md#query-time-budget) for transport retries.

When Bedrock limits an embedding call, its next request waits at least for `Retry-After`, in seconds or as a date. An embedding call does not start a retry whose wait does not fit or that has too little time left, up to one second, and ends with the error of Bedrock instead. Its first retry starts earlier when that leaves enough time.

When attempts are exhausted, throttled, unavailable or unready models return `upstream_throttled`, model timeouts return `timeout`, and other failures return `model_failed` (see [POST /query](api.md#post-query)). A synthesis or query embedding request that Bedrock refuses, for example with `ValidationException`, `AccessDeniedException` or `ResourceNotFoundException`, is not retried and returns [`model_rejected`](api.md#post-query), except for [one more try with fewer excerpts](configuration.md#excerpt-tokens) when the prompt is too long; a refused synthesis request is not sent to the other synthesis model. Ingestion waits for throttled, unavailable or unready embedding models as described in [ingestion rate limits](#openai-compatible-providers).

### AWS Bedrock Models

- **Embeddings**: Grant `bedrock:InvokeModel` for `BEDROCK_EMBED_MODEL`.
- **Chat**: Grant `bedrock:InvokeModel` for models selected from `BEDROCK_PRIMARY_MODEL` and `BEDROCK_FALLBACK_MODEL`, plus `bedrock:InvokeModelWithResponseStream` for streamed answers and `bedrock:CountTokens` on foundation models when [`SYNTHESIS_INPUT_PROFILE`](configuration.md#environment-variables)`=strict` ([strict synthesis budgets](configuration.md#strict-synthesis-budgets)). For geographic inference profiles (including the default fallback), grant invoke actions on the profile ARN in the source Region and on the foundation model ARN in the source Region and every destination Region.

#### Bedrock Sampling Parameters

Synthesis requests temperature `0.2` and `top_p` `0.9` when accepted. [`BEDROCK_PRIMARY_SAMPLING`](configuration.md#environment-variables) and [`BEDROCK_FALLBACK_SAMPLING`](configuration.md#environment-variables) control what each model receives:

| Value | Sent |
|---|---|
| `auto` | Chosen from the model identifier, as described below |
| `none` | Neither; the model uses its own defaults |
| `temperature` | `temperature` only |
| `temperature_top_p` | `temperature` and `topP` |

With `auto`, identifiers naming Anthropic Claude (`anthropic.claude-` in model IDs, inference profile IDs or ARNs) send `temperature` only before Claude 4.7, and neither parameter from Claude 4.7 on or when no version is present. All other identifiers (including default Nova and Llama models, plus application inference profile and Provisioned Throughput ARNs that do not name a model) send both; set the variable explicitly when the underlying model accepts fewer.

Startup logs chosen parameters for each reachable synthesis model and warns when `auto` sends both to an ARN. Startup and readiness do not call the model, so rejected parameters fail each query with [`model_rejected`](api.md#post-query).

#### Bedrock Guardrails

Create the guardrail with prompt-attack and contextual grounding policies before enabling it, and grant `bedrock:ApplyGuardrail` on `arn:aws:bedrock:{region}:{account-id}:guardrail/{guardrail-id}` in addition to chat model invoke permissions.

#### Bedrock Reranking

Optional [reranking](api.md#post-query) requires `bedrock:Rerank` on `Resource: "*"` and `bedrock:InvokeModel` on `RERANK_MODEL_ARN`. Enable model access in the configured AWS region.

### OpenAI-compatible providers

Both clients share `OPENAI_BASE_URL` (including any required API version prefix) and optional `OPENAI_API_KEY` unless embeddings have their own [address and key](configuration.md#providers-embeddings-and-synthesis); set the model name per provider. Chat posts JSON to `/chat/completions` (see [OpenAI chat request parameters](#openai-chat-request-parameters) and [strict synthesis budgets](configuration.md#strict-synthesis-budgets)). Embeddings post JSON to `/embeddings` requesting float encoding; set `EMBEDDING_DIMENSIONS` to the model's output size.

- **Queries and streaming**: Synchronous queries send one chat completion request for each try. Streamed queries request usage, send text as [streamed query answers](api.md#streamed-query-answers) describe, and require a finish reason followed by `[DONE]`; omitted usage leaves query token counts at zero. Malformed events, premature EOF, upstream error events, more than 4 MiB of answer text or callback failures end the stream without a successful final response; caller cancellation closes the upstream body.
- **HTTP status mapping**: HTTP `429` and `503` map to `upstream_throttled`; `408` and `504` map to `timeout`; every other 4xx except `409` and `424` maps to [`model_rejected`](api.md#post-query); other errors, failed connections and unusable responses/streams map to `model_failed`. Clients do not retry or follow redirects and discard the text of upstream errors. Caller deadlines bound requests; embedding concurrency and call deadlines match Bedrock.
- **Prompts that are too long**: In a `400` of a chat request the service recognizes the reports of OpenAI, vLLM, llama.cpp and Ollama, and can [try once more with fewer excerpts](configuration.md#excerpt-tokens). A server or gateway with other texts gets no second try.
- **Errors inside a `200` answer**: An error object in a chat answer or stream maps to `upstream_throttled` when its code, or its type if it has no code, names a rate limit or overload, and to `model_failed` otherwise.
- **Ingestion refusals**: HTTP `400`, `413` or `422` fails the document on the first attempt (like Bedrock `ValidationException`) unless `Retry-After` is present. Some servers return `400` for a bad model name or key; resend failed documents after fixing it. Other provider errors retry up to [`INGEST_MAX_ATTEMPTS`](configuration.md#environment-variables); attempts that found the server away [normally do not count](architecture.md#documents-that-wait-for-a-server).
- **Ingestion rate limits (429/503)**: With both embedding providers, the document keeps its embeddings and waits for the longer of `Retry-After` or backoff starting at 1 second and doubling up to 32 seconds per consecutive wait, plus up to 1 second jitter; one probe request tests the limit before others resume. The attempt ends for retry if the server asks for over 2 minutes, accepts nothing after 6 consecutive waits, or waiting would exceed [`INGEST_JOB_TIMEOUT`](configuration.md#environment-variables).
- **Retry spacing**: The next attempt waits at least the server's requested delay, capped at 1 hour (four retry waits cover about four hours at the default [`INGEST_MAX_ATTEMPTS`](configuration.md#environment-variables); raise it for longer outages), and a document waiting for its next attempt holds no worker.
- **Sizing**: Documents embedded at the same time share the limit, up to `INGEST_WORKERS` per replica, so each needs roughly `chunks × documents at the same time / per-minute limit` minutes. Lower `EMBED_CONCURRENCY` to send fewer refused requests. While the provider accepts nothing, an attempt holds its worker for one to three minutes. Queries never wait, and a bulk load can use up the limit that they need.
- **Documents longer than one attempt**: With both embedding providers, when an attempt ends early, the server keeps the finished embeddings in memory, and the next attempt sends only the missing chunks. After a restart, or when another replica takes the next attempt, the document starts at chunk 1. If documents still use up their attempts, raise `INGEST_JOB_TIMEOUT` or lower `INGEST_WORKERS`.
- **Memory for finished embeddings**: At most 64 MiB for each server; the document kept first makes room. Each attempt of a larger document sends the rest again. 1,000 chunks with 1,024 numbers each need about 4 MiB. They are dropped when the document completes or fails for good, after its deletion as soon as a worker is free, and after [`INGEST_OUTAGE_LIMIT`](configuration.md#environment-variables), so `0` keeps none. The log line of an attempt that is tried again has `embeddings_kept` and `embeddings_reused`.

Tracing sets `gen_ai.system` and `gen_ai.provider.name` to `openai` and records model, finish reason and reported token counts.

#### OpenAI Chat Request Parameters

Synthesis requests the temperature in [Bedrock sampling parameters](#bedrock-sampling-parameters) and up to [`SYNTHESIS_MAX_OUTPUT_TOKENS`](#synthesis-output-limit) output tokens. [`OPENAI_CHAT_SAMPLING`](configuration.md#environment-variables) and [`OPENAI_CHAT_TOKEN_LIMIT_FIELD`](configuration.md#environment-variables) select the request fields (see configuration for defaults):

| Variable | Value | Sent |
|---|---|---|
| `OPENAI_CHAT_SAMPLING` | `none` | No `temperature`; the model uses its own default |
| `OPENAI_CHAT_SAMPLING` | `temperature` | `temperature` |
| `OPENAI_CHAT_TOKEN_LIMIT_FIELD` | `max_completion_tokens` | The limit in `max_completion_tokens` |
| `OPENAI_CHAT_TOKEN_LIMIT_FIELD` | `max_tokens` | The limit in `max_tokens` |

Requests never send `top_p` or reasoning effort, so reasoning models use their default effort. Which parameters a model accepts depends on the model and, for reasoning models, on that effort. A compatible server may accept only one of the two limit fields. Set both variables to match what the server and model accept (`max_completion_tokens` includes reasoning tokens; see [synthesis output limit](#synthesis-output-limit)). Startup and readiness do not call the model, so rejected parameters fail each query with [`model_rejected`](api.md#post-query).

Some servers send the reasoning of a model inside the answer text, between `<think>` and `</think>`: vLLM without `--reasoning-parser` and llama.cpp with `--reasoning-format none`. Turn on the reasoning parser of the server, so that the reasoning arrives in a field of its own, which Quarry ignores. Without the parser:

- **Left out**: A block that begins the answer, up to the first `</think>`, and the white space before and behind it. A second block at that place goes too. The first `delta` of a stream is the text behind the block, and a number in the reasoning names no source.
- **Kept**: A tag anywhere else, for example in code.
- **Not recognized**: A chat template that puts `<think>` into the prompt. The answer then has only the end tag, and Quarry returns all of it, reasoning included.
- **Limits**: The 4 MiB limit of an answer and `token_usage` count the reasoning. Without an end tag, for example at the output limit, the answer has no text, and the query fails as [the output limit](#synthesis-output-limit) describes.
- **Streams**: While the model reasons, the stream is [silent](#query-and-proxy-timeouts).

#### HTTP Reranking

Run a compatible rerank server and set `RERANK_BASE_URL` and `RERANK_MODEL`. It can be a different server from `OPENAI_BASE_URL`, with its own key. [HTTP reranking](configuration.md#http-reranking) describes the request, the text the server receives and when to use HTTPS. [Upstream provider retention](#identity-keys-retention-and-storage-boundaries) applies to this server too.

### Synthesis Output Limit

`SYNTHESIS_MAX_OUTPUT_TOKENS` caps output tokens per answer on Bedrock and OpenAI-compatible servers. Reasoning models spend part — or all — of this budget on reasoning; if no text is emitted, the query fails (outside grants mode, the log names the limit, or the refusal or content filter of the provider that ended the answer). Answers truncated by the limit end with `finish_reason` `max_tokens` (see [POST /query](api.md#post-query)). Raise the limit for reasoning models after checking:

- **Model maximums**: Every model [`SYNTHESIS_MODEL`](configuration.md#environment-variables) can route to must accept the value. A provider can refuse a limit above the model's maximum, or an input and limit that together exceed its context window. The query then returns [`model_rejected`](api.md#post-query), if [one more try with fewer excerpts](configuration.md#excerpt-tokens) does not help. [Strict synthesis budgets](configuration.md#strict-synthesis-budgets) validate the maximum at startup.
- **Timeouts**: Raise `SYNTHESIS_TIMEOUT` and `QUERY_TIMEOUT` for longer generations or queries fail with `timeout`. The Go client and `quarry-mcp` stop after 90 seconds by default, so [raise their limit](configuration.md#mcp-server-environment) as well.
- **Cost and quota**: Providers bill generated tokens including reasoning; Bedrock reserves the whole limit against token quota at request start, reducing parallel query capacity.

### AWS S3 Original File Storage

- **Configuration**: Set `S3_BUCKET` to a bucket you control and optionally `S3_EXPECTED_BUCKET_OWNER` to verify ownership.
- **Startup check**: Client initialization and `HeadBucket` share a 10-second deadline. A failed client initialization (such as a missing `AWS_PROFILE` or broken AWS configuration), S3 `403`, `404` or wrong bucket owner stops startup; transient verification errors or unavailable credentials (STS, SSO, IMDS or container endpoint) log a warning and allow startup to continue while keeping an initialized client usable.
- **Originals and downloads**: Stores originals for [multipart uploads](api.md#variant-b-multipart-form-upload) (including recognized plain text and binary files) and serves [presigned GET URLs](api.md#get-documentsdoc_idfile) (downloaders need no expected-owner header). Temporary signing credentials cap new downloads at session end; revoking read permission, deleting/deactivating the signing key or tightening IAM/bucket policies can end access early.
- **IAM permissions**: `s3:PutObject`, `s3:GetObject` and `s3:DeleteObject` on `arn:aws:s3:::{bucket}/documents/*`; `s3:ListBucket` on `arn:aws:s3:::{bucket}` (for startup and health `HeadBucket`).

#### Move the files to another bucket

The documents record the key of each file, not its bucket, so a move needs a copy of the files and a new `S3_BUCKET`. Uploads and deletions pause for a few minutes. Questions and downloads continue. Do not combine the move with a reindex. Set `OLD_BUCKET` and `NEW_BUCKET` to the two names, and create a directory for the comparison and set `BACKUP_DIR` to it.

1. Create the new bucket with the same permissions and settings as the old one. Check that `make cleanup IDS="--list-held"` prints `{"held":[]}`. If it lists deletions, finish them as in step 2 of [Recover open deletion receipts](#recover-open-deletion-receipts), because a receipt names the old bucket.
2. With `SOURCE_UPLOAD_JOURNAL=true`, run `make reconcile ARGS="-source-uploads -apply"`, because the command sees only the configured bucket. Then copy the files while the service runs. This takes the longest.

   ```sh
   aws s3 sync "s3://${OLD_BUCKET:?}/documents/" "s3://${NEW_BUCKET:?}/documents/"
   ```

3. Pause uploads and deletions. They get `503` with `Retry-After` until step 7. The name `files` only labels the pause. The command takes at least one minute and reports `"Settled":true`.

   ```sh
   make reindex ARGS="-freeze -apply -generation files"
   ```

4. Copy what has changed since. **Warning:** `--delete` removes every file from the new bucket that the old one does not have. Check both names first.

   ```sh
   aws s3 sync --delete "s3://${OLD_BUCKET:?}/documents/" "s3://${NEW_BUCKET:?}/documents/"
   ```

5. [Compare the files](backup-restore.md#compare-the-files) with `S3_BUCKET` set to the new bucket. No file may be missing; if one is, repeat step 4. A file without a document was in the old bucket too.
6. Start every server with the new `S3_BUCKET`, and with the `S3_EXPECTED_BUCKET_OWNER` of the new bucket if you use it. Stop all old servers and download one file.
7. Resume with `make reindex ARGS="-thaw -apply"`. The report shows `"frozen":false`.

Until step 7 you can go back by starting the old settings again. Afterwards new files exist only in the new bucket. Keep the old bucket for at least 15 minutes, because download links that were given out still point to it. Then delete it, or the files of documents that users delete later stay there.

### Source Upload Journal

Verify [writer journal durability](#postgresql-writer-journal-durability) if upload intents must survive primary loss.

With [`SOURCE_UPLOAD_JOURNAL`](configuration.md#environment-variables) off, an original is uploaded to S3 before PostgreSQL accepts the document; a crash between steps or a failed compensating delete leaves an unreferenced object, and the service never deletes by age or prefix because it cannot distinguish orphans from delayed jobs.

With `SOURCE_UPLOAD_JOURNAL=true`, each multipart upload stages a PostgreSQL row (bucket, generated object key, collection, upload ID) before S3 PUT; staging and PUT attempts share a 5-minute deadline with a 15-minute row lease. Acceptance adopts the row in the document-insert transaction (returning `503` for caller retry if reclamation already claimed it). The version ID that S3 returns is recorded after the PUT. Unadopted uploads remain reclaimable after acceptance failures (including unknown commit outcomes); reclamation considers only journaled objects.

- **Rollout**: Deploy a release with migration 014 to every replica with the journal off, apply the grants below, upgrade `scripts/reconcile` (for journaled owned uploads), then enable the journal on every replica. Earlier replicas write unjournaled originals that reclamation ignores.
- **Rollback**: Before rolling back to a release without the journal, run reclamation until its inventory shows no `staged` rows and no `claimed` rows other than protected, document-referenced or `unacknowledged_write` rows. Older releases ignore `source_uploads` rows and later journaled releases resume rechecks ([reclamation reference](development.md#source-upload-reclamation-scriptsreconcile)); keep the upgraded reconciliation command during rollback to reclaim incarnation-scoped keys.
- **Versioning and Object Lock**: Deleting a key in a versioned bucket only adds a delete marker, so a delete is not erasure; reclamation lists the exact recorded key and deletes every version and marker by version ID (noncurrent lifecycle rules do not replace reclamation). Any version under retention or legal hold prevents deleting any version of that key, leaving it `claimed` with its reason until protection ends.
- **IAM**: Grant the reclamation role `s3:ListBucketVersions` on `arn:aws:s3:::{bucket}`, and `s3:GetObjectVersion`, `s3:GetObjectRetention`, `s3:GetObjectLegalHold` and `s3:DeleteObjectVersion` on `arn:aws:s3:::{bucket}/documents/*`. Do not grant bucket-wide deletion or `s3:BypassGovernanceRetention`.

#### Source upload journal database grants

After migration 014, have the metadata owner grant the serving login journal access (substitute your schema for `public` and your login names):

```sql
GRANT SELECT, INSERT, UPDATE ON public.source_uploads TO quarry_service;
```

Provision a separate maintenance login for reclamation; both logins need `CONNECT` on the metadata database and must follow the [metadata schema rule](#postgresql-metadata-schema). Set `DATABASE_URL` to the maintenance login and grant inventory privileges:

```sql
GRANT USAGE ON SCHEMA public TO quarry_source_maintenance;
GRANT SELECT ON public.source_uploads TO quarry_source_maintenance;
GRANT SELECT (s3_key) ON public.documents TO quarry_source_maintenance;
GRANT SELECT (source_key) ON public.document_deletions TO quarry_source_maintenance;
```

Add these privileges for `-apply`:

```sql
GRANT UPDATE, DELETE ON public.source_uploads TO quarry_source_maintenance;
```

Reclamation runs alongside ingestion; inspect inventory before applying (see [reclamation reference](development.md#source-upload-reclamation-scriptsreconcile) for bounds, report and pending reasons):

```sh
make reconcile ARGS="-source-uploads"
make reconcile ARGS="-source-uploads -apply"
```

---

## Optional PDF OCR

Enable the [OCR configuration](configuration.md#environment-variables) to accept [image-only PDFs](api.md#image-only-pdf-ocr) and [pictures of pages](api.md#pictures-of-pages), with Amazon Textract as described here or with an [Apache Tika server](#scans-with-tika).

The S3 bucket and Textract endpoint must be in the same AWS Region, using the shared AWS credential chain and retry policy. Polling needs no SNS topic or notification role.

Grant `textract:StartDocumentTextDetection` and `textract:GetDocumentTextDetection` on `*` for `image_only` and `mixed` OCR, and `textract:StartDocumentAnalysis` and `textract:GetDocumentAnalysis` on `*` for [`PDF_LAYOUT_MODE=textract`](configuration.md#environment-variables). Textract reads originals via the caller's existing `s3:GetObject` permission; SSE-KMS objects also require `kms:Decrypt` on the object key. Enable OCR only after every replica runs an OCR-capable release, and drain pending OCR documents before rolling back (older replicas fail them with `no chunks produced`).

Textract asynchronous PDF detection supports at most 3,000 pages and 500 MB per document. The service's [upload and decoded-text limits](api.md#post-ingest) still apply and can be lower. Detection adds latency and is billed per page; Amazon's US West (Oregon) example charges $0.0015 per page for the first million pages in a month. Rates vary by region and volume; check current Amazon Textract pricing before enabling it. S3 and other ingestion charges also apply. Detection can continue in AWS after a local timeout or deletion, and incurred charges are not canceled by stopping ingestion.

Canceled mixed and layout PDF OCR transactions have three seconds to roll back in PostgreSQL; after a pre-commit rollback, the worker can retry with the same lease while valid.

You can switch OCR off while PDFs wait for it: set `OCR_PROVIDER=none`, `OCR_PDF_MODE=image_only` and `PDF_LAYOUT_MODE=plain` together. A server without OCR skips image-only scans and mixed PDFs whose text is not detected yet, and all layout PDFs, and ingests everything else. The skipped PDFs stay `processing` and count toward [`WORKER_QUEUE_SIZE`](configuration.md#environment-variables). The server logs the warning `ingestion jobs wait for a worker with OCR` with their number at the start and every 10 minutes. Start a server with OCR to complete them, or delete the documents.

Without OCR, a repeated upload of a PDF whose detection failed leaves the stored document unchanged. With its `document_id`, the answer is `503` for a mixed PDF, `409` for a layout PDF and `422` for an image-only scan. With `AUTHZ_MODE=grants`, it is `422` if the PDF has no embedded text and `409` otherwise. Without the `document_id`, a PDF with embedded text is ingested as a separate document from that text only.

Upgrade servers up to 0.5.0 before you switch OCR off. Without OCR they claim nothing while a mixed or layout PDF waits, their running jobs refuse new mixed and layout uploads, and they fail image-only scans.

### Scans with Tika

`OCR_PROVIDER=tika` sends image-only PDFs and [pictures of pages](#pictures-of-pages) to the Apache Tika 4 server at `OCR_BASE_URL` ([behavior](api.md#scans-with-tika)). Quarry uses `PUT /tika/json/xml` and `GET /version`. The files wait in PostgreSQL, so [backups, archives of the write-ahead log and replicas](backup-restore.md#scans-that-wait-for-tika) can contain them.

- **Rights**: a serving login that does not own the schema needs the [grant for the files](grant-catalog.md#database-roles). Without it the server does not start.
- **Start**: if Tika does not answer, the server starts with a warning, and scans [wait for it](architecture.md#documents-that-wait-for-a-server).
- **Change of the provider**: a replica with Textract reads only scans in S3, and one with Tika only those in PostgreSQL. Keep one with the old provider until its scans are done.
- **Switch off**: as above, and leave `OCR_BASE_URL` empty.

#### Tika in the local stack

[docker-compose.tika.yml](../docker-compose.tika.yml) adds a Tika server to the [local stack](#local-compose-stack) and sets `OCR_PROVIDER` and `OCR_BASE_URL`. The stack needs [models](#local-model-server), because offline mode reads no scans. The image takes 2.1 GB of disk, and the server up to 2 GB of memory and 2 processors. Without a checkout, take both files from the image as [Run a published image](#run-a-published-image) shows, and leave `--build` out of step 1.

1. Name both files, here and in every later command. With the [models in the stack](#models-in-the-stack-linux), also keep `--profile models`:

   ```sh
   docker compose -f docker-compose.local.yml -f docker-compose.tika.yml --env-file .env.local up --build -d --wait
   ```

2. Ask Tika for its version from the service. This must print `Apache Tika 4.3.0`. `--wait` does not wait for Tika, which needs about 6 seconds to start:

   ```sh
   docker compose -f docker-compose.local.yml -f docker-compose.tika.yml --env-file .env.local exec app wget -q -O - http://tika:9998/version
   ```

3. Upload a scan and wait for `completed` ([API Reference](api.md#post-ingest)).

The file limits what the server can reach and use:

- **Network**: `app` and `tika` share a network without a way to the internet. The database is not in it, and Tika publishes no port. On Linux, Tika can still reach programs of the machine that listen on every address (`0.0.0.0`).
- **Container**: a read-only file system, a temporary folder of 512 MB, no capabilities, at most 300 processes and three log files of 10 MB. Docker starts it again after an end.
- **Endpoints**: only `tika` and `version`. A request cannot change the configuration.

#### Limits and languages of Tika

[docker-compose.tika.json](../docker-compose.tika.json) is the configuration of the server. Some values belong to settings of Quarry, so change both:

| Setting of Quarry | Default | In the file |
|---|---|---|
| `MAX_UPLOAD_BYTES` | 20 MiB | `maxRequestSizeBytes`, the same number |
| `OCR_MAX_PAGES` | 100 | `maxPages` of the parser and of `ocr`, the same number |
| `OCR_TIMEOUT` | 10 minutes | `totalTaskTimeoutMillis`, a shorter time: 9 minutes |
| `OCR_CONCURRENCY` | 1 | `numClients`, at least the sum over all replicas. Each one is a process with up to 1 GB of its own (`-Xmx1g`) |

- **Time**: 20 pages took 52 seconds with two processors, and no file of the trial needed more than 1.27 GB of memory. A single page has 2 minutes. For longer scans raise `INGEST_JOB_TIMEOUT` too.
- **Languages**: `language` names English, German and Spanish. The image also has French (`fra`), Italian (`ita`) and Japanese (`jpn`). Each document is read with all named languages.
- **After a change**: run the command of step 1 with `up -d --force-recreate tika`. A stored document keeps its text. To read it again, upload the file with a new `document_id`, and delete the old document when the new one is `completed`.
- **Updates**: keep Tika up to date, because it reads files from others. Two critical faults in its PDF reader became known in 2025. Replace the tag and the digest of the image, and repeat steps 1 to 3. Quarry was tried with Tika 4.3.0 only.

#### Pictures of pages

PNG, JPEG and TIFF files go the way of a scanned PDF, with Tika and with Textract ([behavior and limits](api.md#pictures-of-pages)). No setting, permission or migration is new: Textract reads them with the same asynchronous call as a PDF, and a PNG or JPEG file has at most 10 MB, which is its own limit.

Measured with Tika 4.3.0, 2 GB, 2 processors and `eng+deu+spa`. The pages are 60 printed ones, 20 each in English, German and Spanish, half clean (200 dots per inch) and half worn (150 dots, tilted, blurred, with noise). They went through the service as scanned PDFs, and straight to Tika as PNG (lossless), JPEG, TIFF (one page, LZW) and as JPEG turned by 90 degrees with an orientation note, as telephones write it.

| Form | Words found | Numbers found | Time |
|---|---|---|---|
| Scanned PDF, English, 20 pages | 99.1% | 96.3% | 29.2 s until stored |
| Scanned PDF, German, 20 pages | 98.9% | 99.0% | 34.1 s until stored |
| Scanned PDF, Spanish, 20 pages | 97.4% | 97.9% | 32.7 s until stored |
| Scanned PDF, all 60 pages | 98.4% | 97.8% | 1.6 s a page |
| PNG, 60 pages | 99.2% | 98.9% | 1.1 s a page |
| JPEG, 60 pages | 99.2% | 99.1% | 1.1 s a page |
| TIFF, 60 pages | 99.2% | 98.9% | 1.1 s a page |
| JPEG turned by 90 degrees, 60 pages | 99.0% | 98.6% | 1.1 s a page |

- **Questions**: For 50 questions about the 60 pages, the right page was among the first five hits for 46 with the text that Tika read, and for 46 with the text that the pages were made from.
- **Memory**: Tika used at most 1220 MiB for the scanned PDFs. A picture of 50,000,000 pixels needs up to 1.5 GB in Tika, measured with seven pictures, so do not give the container less than the 2 GB of the example.
- **Not measured**: pictures with Textract, also turned ones, photographs with shadows and folds, handwriting, tables, pages with several columns, languages other than the three, and TIFF files that are not LZW. The numbers are those of printed pages.
- **Limits**: 50,000,000 pixels cover an A4 page of 600 dots per inch (about 35 million) and a telephone with 48 million pixels. 10,000 is the longest side.

#### Tika on another machine

Tika has no login, and it receives the whole file of each scan. Set `OCR_BASE_URL` to an `https` address, for example of a reverse proxy in front of Tika, and let only the replicas of Quarry reach it. The proxy must accept files of `MAX_UPLOAD_BYTES` and wait for an answer as long as `OCR_TIMEOUT`. Take over the configuration file and the limits of the container.

Tika can hold a file until its answer or its time limit, also when the document was deleted in between.

### Mixed PDF OCR Rollout

Deploy migration 015 with `OCR_PDF_MODE=image_only`. If serving and metadata-owner logins are separate, have the metadata owner apply the `document_pdf_extractions` grant from [role provisioning](grant-catalog.md#database-roles) before starting the upgraded binary (required even under `image_only` because listing and job claims read that table).

Upgrade every upload and queue-consumer replica and stop earlier consumers before enabling `OCR_PDF_MODE=mixed`, keeping Textract configured on processing replicas. The database refuses new mixed work while an incompatible consumer holds a live lease, and only compatible consumers can start new leases while mixed work is queued. Binaries from before migration 015 and servers up to 0.5.0 without OCR are incompatible. Each claim gets a distinct lease identifier, including reclaims by the same replica after release or terminal retry.

Mixed mode keeps the parser's 1,000-page cap on originals, and Textract bills every submitted page including pages whose text Quarry already extracted.

To roll back, return upload replicas to `image_only`, let in-flight uploads finish, keep compatible Textract workers running until `SELECT count(*) FROM ingest_jobs WHERE pdf_required` returns `0`, then start older binaries. Retain migration 015 and its data, and keep UUID retries for mixed-mode documents on migration-015 binaries to preserve original-byte identity matching.

### PDF Layout Analysis Rollout

Apply migration `040_layout_pdf_claim_capability.sql` before any upload replica sets `PDF_LAYOUT_MODE=textract`, and ensure the serving login holds `SELECT` on `document_pdf_extractions` ([role provisioning](grant-catalog.md#database-roles)). Before applying migration `040`, set `PDF_LAYOUT_MODE=plain` and drain or release all running unexpired layout leases:

```sql
SELECT count(*) FROM ingest_jobs j
JOIN document_pdf_extractions p ON p.document_id = j.document_id
WHERE j.state = 'running' AND j.lease_until > clock_timestamp()
  AND p.profile = 'quarry.pdf.layout.v1';
```

The migration locks `ingest_jobs` for `ALTER TABLE` and aborts without changing the schema or invalidating live attempts if any unexpired layout lease runs; pending, failed and expired rows do not block it.

- **Claim routing and permissions**: `PDF_LAYOUT_MODE` controls only new admissions (failing closed without migration `040`); worker claim filtering uses each worker's OCR interfaces. Text-detection workers skip queued layout jobs and keep claiming mixed or ordinary jobs, workers without OCR skip every job that needs it and keep claiming ordinary jobs, and pending layout jobs wait for a layout-capable worker with `textract:StartDocumentAnalysis` and `textract:GetDocumentAnalysis`.
- **Mixed versions and billing**: Pre-`040` binaries cannot lease layout jobs (including checkpointed retries) and stall without consuming attempts or tokens whenever a layout job sits at the head of their queue, so keep at least one layout-capable worker running. Layout mode sends eligible new PDFs (including born-digital pages) to Textract `StartDocumentAnalysis` (`LAYOUT` and `TABLES`) at document analysis per-page pricing. `GO_RAG_FAKE_MODE=true` invokes neither S3 nor Textract.
- **Rollback**: Set `PDF_LAYOUT_MODE=plain` on all upload replicas, retain migration `040` (`layout_claim_attempt` and its trigger), and keep a layout-capable worker running until `SELECT count(*) FROM ingest_jobs j JOIN document_pdf_extractions p ON p.document_id = j.document_id WHERE p.profile = 'quarry.pdf.layout.v1'` returns `0` before rolling back worker binaries.

#### PostgreSQL vector layout cutover

For PostgreSQL vector storage, coordinate a writer cutover for migration 039:

1. Pause ingestion, vector maintenance and reindex, and drain in-flight jobs and database sessions.
2. Stop older vector writers and generation creators, including their scheduled runs.
3. Apply the migration as the schema owner.
4. Before resuming with upgraded writers, disable the database logins of the older processes and terminate their remaining sessions. If a login was shared, issue fresh credentials to the upgraded processes and retire the old ones.

Keep schema ownership and creation privileges with the upgraded owner path. Otherwise an older upsert can retain layout arrays from the previous contents of a row, and older generation DDL can create tables without the provenance columns.

Existing rows gain nullable columns without backfill; older readers and explicit-column append-only inserts remain compatible. Use upgraded writers to replace existing keys (including during application rollback), or keep vector write and generation-creation paths paused if rolling back to older writers. Stage a fresh target generation or re-ingest documents to populate provenance (completed reindex checkpoints skip unchanged documents).

If an older creator produced a table after migration 039 was recorded, or a custom table has missing or incompatible layout checks, repair it in a maintenance window:

1. Pause generation creation and table changes, and retire any old writer credentials as above.
2. As table owner, correct malformed arrays, restore the named checks from the generation DDL, and move inherited or partitioned targets to standalone tables.
3. Connect as schema owner from the release tree, set `search_path` to the affected metadata schema followed by the extension schema if they differ, and run the following in one session. It reapplies the repair of migration 039 under the migration lock, preserves compatible data and leaves the migration history intact:

```sql
\set ON_ERROR_STOP on
BEGIN;
SELECT pg_advisory_xact_lock(8175547842735702017);
\i internal/store/postgres/migrations/039_vector_layout_provenance.sql
COMMIT;
```

If validation fails, roll back the transaction and repair the reported definition or data before retrying. Open the repaired generation with the upgraded binary before resuming writes, because the catalog check runs when the generation opens. Apply later owner DDL in a maintenance window and reopen the generation before resuming service. If an older upsert may have retained stale provenance, reindex from a fresh checkpoint or re-ingest the affected documents.

## Durable Maintenance Writer Barrier

Apply migrations `045_vector_writer_operations.sql` and `050_vector_writer_attempts.sql` and the [writer operation grants](grant-catalog.md#writer-operation-grants). The barrier covers document deletion, held deletion release and applied hosted reconciliation; deploy compatible binaries before enabling it. Per the [metadata schema rule](#postgresql-metadata-schema), admission and freeze bind the journal, mode getter, dispatch mark, attempt, attempt reply, release, finish, drain and corpus-mode calls to the metadata schema.

### Enable the barrier

Stop and drain all pre-barrier serving and maintenance processes (including scheduled jobs), revoke their database credentials if they could reconnect, and confirm prior provider requests settled. As metadata schema owner (substituting your schema for `public`), run:

```sql
BEGIN ISOLATION LEVEL READ COMMITTED;
SELECT singleton FROM public.vector_state WHERE singleton FOR UPDATE;
SELECT operation_id, sender_id, writer_role, generation, kind, target_reference,
       pending_provider, released_at, sql_unconfirmed, process_host, process_id,
       process_started_at, vector_store, vector_target, vector_host
FROM public.vector_writer_operations ORDER BY started_at, operation_id;
-- Proceed after confirming there are no outstanding operations.
UPDATE public.vector_state SET writer_operations_enabled=TRUE WHERE singleton;
COMMIT;
```

### Attempt evidence

Before each physical provider request (including every transport retry and batch fragment), the sender commits an attempt row with provider, Pinecone namespace (`""` recorded as `__default__`) and increasing sequence number, then records the outcome in a second commit (adding two short commits per request while enabled; nothing is recorded while disabled):

| Outcome | Meaning |
|---|---|
| `acknowledged` | Provider accepted the request; see below for S3 and Pinecone evidence headers. |
| `rejected` | Provider refused the request, or no connection carried it. |
| `unconfirmed` | Reply was lost or ambiguous, so the request may have been applied. |

An attempt whose reply cannot be recorded stays `pending`. For `acknowledged` outcomes, an S3 acknowledgement records the `x-amz-request-id` header when it has 1 to 64 ASCII letters and digits. With `INDEX_VISIBILITY_MODE=lsn`, guarded Pinecone deletes (including from `make reconcile`) use the HTTP data plane and record `x-pinecone-request-lsn` in `request_lsn` when the reply has exactly one positive decimal value; other Pinecone mutations and deletes without `lsn` leave `request_lsn` empty.

Operations whose attempts are all `rejected` or S3-`acknowledged`, with confirmed SQL replies, delete their row and attempts. All other operations release their row (`released_at` declares no further sends; `sql_unconfirmed` marks lost SQL replies) and keep blocking freeze and grants activation until [settlement](#settle-released-operations) or [manual resolution](#resolve-an-abandoned-operation).

Failed finish writes also release the row (if the finish committed, nothing remains). If committing an attempt row fails, the sender stops sending, releases the row (waiting for any in-progress registration commit) and records that attempt as `rejected`; if releasing fails, the row stays unreleased for manual resolution. Binaries from before migration 050 use the dispatch mark, delete their row on completion, and leave rows with `pending_provider` set and no attempts; on rollback, resolve those by checking the whole pinned target.

### Settle released operations

A settlement pass removes a released row only when all of these hold (rechecked by PostgreSQL under the row lock):

- No SQL reply of the operation was lost.
- Every attempt is `rejected`, an S3-`acknowledged` delete, or an `acknowledged` Pinecone mutation with a `request_lsn`.
- The row belongs to the active generation.
- For Pinecone LSN rows, the pinned index host matches the active generation and `DescribeIndex`.
- For each acknowledged Pinecone mutation, a query in the same namespace on that host returns `x-pinecone-max-indexed-lsn` at least as high (which Pinecone documents reflects all writes at or below that LSN in that namespace).

Run as the metadata owner (without `-apply`, lists only):

```sh
make reindex ARGS="-settle-writers"
make reindex ARGS="-settle-writers -apply"
```

`-freeze -apply` runs one applied pass before freezing; a failed pass adds `writer settlement skipped` without failing the freeze itself, though freeze still refuses while rows remain (run `-settle-writers` to inspect).

Each pass scans in start order in pages of 1,000 rows up to 10,000 rows, settling each page before listing the next, and reports `more` and `next_settle_after` when the last page is full (so fewer than 10,000 kept rows at the head never hide newer settleable rows). Continue past kept rows with:

```sh
make reindex ARGS="-settle-writers -apply -settle-after <next_settle_after>"
```

Repeat until `more` is false. Because continued passes skip earlier rows (including newly settleable kept rows and earlier-started rows that committed later), finish by running again from the start without `-settle-after` and paging until `more` is false.

The report lists each row by operation ID, sender ID, kind and result, and counts kept rows by result:

| Result | Meaning |
|---|---|
| `attempt_pending` | An attempt has no recorded reply. |
| `attempt_unconfirmed` | An attempt's reply was lost or ambiguous. |
| `attempts_unrecorded` | Dispatched by a pre-050 binary with no attempts. |
| `eligible` | Without `-apply`: evidence is complete and an applied pass would try to settle. |
| `generation_changed` | Row belongs to a generation that is no longer active. |
| `host_mismatch` | Row's store, index or host does not match the active pinned Pinecone target, or the host changed. |
| `lsn_missing` | A Pinecone acknowledgement has no request sequence number. |
| `not_released` | The sender may still send requests for the operation. |
| `settle_refused` | Under the row lock, a condition no longer held (for example, the active generation changed). |
| `settled` | The row and its attempts were removed. |
| `sql_unconfirmed` | An SQL reply of the operation was lost. |
| `watermark_behind` | The host has not yet indexed a recorded LSN; rerun later. |
| `watermark_unavailable` | LSN mode unset in the reindex environment, index failed to open, or query failed, throttled, or lacked a single decimal watermark. |

Rows without Pinecone LSNs settle without opening the index. Rows with LSNs need `INDEX_VISIBILITY_MODE=lsn` and the Pinecone credentials in the environment of `make reindex`, and an unchanged pinned host; the pass opens the index once, sends one `topK` 1 query per needed namespace (consuming Pinecone read units), and stops querying that index after a throttle. Kept rows stay for a later pass or manual resolution.

Settlement requires migration 054 and owner-only functions. A login without `EXECUTE` receives `writer settlement is unavailable` naming the function rather than a permission error; run as metadata owner because granting `EXECUTE` on `vector_writer_operation_settle` trusts the caller with supplied watermarks.

### Resolve an abandoned operation

A refused freeze reports the pending count and up to 20 operation IDs; grants activation also refuses while operations remain. As metadata owner, complete every step in order:

1. **Inspect the journal row and attempts.** Use the query in [Enable the barrier](#enable-the-barrier) to read sender, writer role, `process_host`, `process_id`, `process_started_at`, and pinned vector store, target and host (empty if the corpus was unbound at admission). Read its attempts:

   ```sql
   SELECT attempt_seq, provider, namespace, outcome, request_lsn, request_id,
          started_at, replied_at
   FROM public.vector_writer_operation_attempts
   WHERE operation_id=$1 ORDER BY attempt_seq;
   ```

2. **Confirm process exit and release unreleased rows.** Verify via process or pod records that the process started at `process_started_at` (recorded milliseconds after startup) on `process_host` (empty if unavailable or non-printable) with `process_id` has stopped and cannot resume. Once its database sessions end, run `SELECT public.vector_writer_operation_release_sender($1)` with the sender UUID to release its unreleased rows (returning the count) so settlement can examine them.
3. **Confirm target visibility.** Keep the row and recheck later until the operation's effect is visible on the pinned target:
   - `delete`, `held_release` and `legacy_hosted_release`: the `target_reference` document's vectors and stored objects are absent.
   - `reconcile`: a no-send reconcile dry run against the pinned target shows no remaining difference for the recorded action.
   - Scope to check: if the row has attempts, check only their recorded Pinecone namespaces and the document's S3 keys; if `pending_provider` is set with no attempts (pre-attempt-evidence), check the whole pinned target; if neither is set, no provider request was sent.
4. **Confirm database outcomes.** Independently confirm the outcome or termination of any database mutation whose reply was lost.
5. **Delete the journal row.** Run this parameterized transaction with the reported operation and sender UUIDs and confirm it returns exactly one row:

```sql
BEGIN ISOLATION LEVEL READ COMMITTED;
SELECT singleton FROM public.vector_state WHERE singleton FOR UPDATE;
DELETE FROM public.vector_writer_operations
WHERE operation_id=$1 AND sender_id=$2 RETURNING operation_id;
COMMIT;
```

### Roll back or recover a database

Stop all barrier-aware writers. Under the singleton lock, confirm the journal is empty and provider work has settled, then set `writer_operations_enabled=FALSE` in the locked transaction before starting earlier binaries (disabling with outstanding operations is refused).

Use synchronous replication and fence the former primary so failover preserves acknowledged commits. After a restore or commit loss, treat the journal as incomplete: stop all senders and settle their provider requests before allowing writers or freeze operations.

## Vector Index Maintenance

For PostgreSQL, [scoped metadata backfill](development.md#scoped-metadata-backfill) can finish verification during a freeze; resume after thaw to publish quarantined documents.

For Pinecone, run `make reconcile` during a maintenance window to inspect orphaned vectors and legacy document namespaces. Configure the same PostgreSQL database and Pinecone index as the deployment, apply the ingestion job migrations, and pause ingestion and other index writers until reconciliation finishes. Always inspect a dry run before applying deletions.

**Warning:** `-apply` deletes every vector whose document this database does not have. If the dry run prints a `warning`, stop: `DATABASE_URL` or `DATABASE_SCHEMA` names the wrong database, or another installation uses the same index. `-apply` then [refuses to delete](development.md#orphan-reconciliation-scriptsreconcile), but it cannot recognize a small foreign part of an index.

```sh
make reconcile ARGS="-limit=10000 -page=100"
make reconcile ARGS="-apply -limit=10000 -page=100"
```

Without `-apply`, the command only reads; counts are eventually consistent, so run against a quiet index. See [orphan reconciliation](development.md#orphan-reconciliation-scriptsreconcile) for selection rules, defaults, limits, output fields, partial failures and verification. If documents already have collection labels, run [collection metadata backfill](development.md#collection-metadata-backfill) once after upgrading.

## Activating Checkpointed Deletion

New databases start with [checkpointed deletion](api.md#checkpointed-deletion) inactive: in service mode, bare `DELETE`, `make cleanup <uuid>` and the MCP tool address the live document by UUID until activation. Activation is a separate, one-way, database-wide step performed once every mutating binary honors it and outstanding provider work is settled or quarantined.

### Upgrade order

**Warning:** Pre-upgrade APIs, workers, `make cleanup`, `make reconcile` and clients ignore the activation marker, SQL holds and receipts, and can delete live documents by UUID; stop and fence all of them in step 2 and keep them fenced from then on.

1. **Apply schema and prepare callers.** Run pending migrations as schema owner and apply [serving-role upgrade grants](grant-catalog.md#upgrade-an-existing-serving-role) (including the migration 030 grant in every authorization mode for hosted and offline vectors) before starting upgraded processes. Prepare clients to read each document's incarnation via `include_incarnation=true` (the MCP read tools take the same argument); service-mode callers keep using bare deletion until step 4.
2. **Pause writers and deploy upgraded binaries.** Pause ingestion, deletion and index maintenance at every entry point, stop and drain every pre-upgrade API, worker, maintenance command, scheduled job and client, and deploy this release with the marker still unset. Reads can stay available where safe.
3. **Settle or quarantine outstanding provider work.** Inventory every hosted upsert and delete issued by pre-upgrade processes (including retries by exited processes) and the bare deletions that this release issues before activation (a held reservation needs the same settlement), recording each UUID, original index and namespace. Verify the configured bucket and vector index match the receipts and stay available through recovery:
   - **Settlement evidence**: On Pinecone serverless with a recorded `x-pinecone-request-lsn`, query the same namespace until `x-pinecone-max-indexed-lsn` reaches that value. Without a sequence number, obtain independent provider confirmation or keep the UUID fenced; an empty read, elapsed drain interval, later request success or released database lock never settles an earlier attempt.
   - **Quarantine and postponing**: While writers are paused, [quarantine](#quarantine-and-hold-release) every known absent UUID with unresolved effects (even without a receipt) and keep writes and deletions paused for live UUIDs with unresolved effects. Postpone activation and UUID reuse if affected UUIDs cannot be enumerated, the pause cannot be enforced, any live pre-upgrade binary remains, or the target index lacks both usable scoped metadata filtering and prefix listing.
4. **Activate and switch callers.** Run the [activation command](#activate-checkpointed-deletion) and check `GET /deletion-mode` through every replica, including one that ran before activation and one started afterwards. Switch callers to the incarnation they saved earlier, then resume the writes you paused. Held identities stay fenced until verified release.
5. **Maintain the boundary.** Follow [Rollback after activation](#rollback-after-activation): keep pre-upgrade binaries retired and never clear the marker.

### Activate checkpointed deletion

```sh
make cleanup IDS="--activate-deletion"
```

This exclusive command takes no document, other flag or value. It must run as the schema owner. The restricted serving login has no privilege on the marker table and fails with a permission error; do not grant it that privilege.

The command checks the settings of the server, although it uses only the database. Run it in the environment of the deployment it activates and change only `DATABASE_URL`, to the login of the schema owner. A missing setting ends it with `activate checkpointed deletion` and the name of the setting. Without that environment, set at least:

- **Database**: `DATABASE_URL`, and `DATABASE_SCHEMA` if the server sets it.
- **Service**: `SERVICE_TOKEN` or `SERVICE_TOKENS`.
- **Vectors**: `VECTOR_STORE=postgres`, or `PINECONE_API_KEY` and `PINECONE_INDEX_NAME`.
- **Models**: `AWS_REGION` for Bedrock, which is the default. For other models: `LLM_PROVIDER=openai`, `EMBEDDING_PROVIDER=openai`, `OPENAI_BASE_URL`, `OPENAI_CHAT_MODEL` and `OPENAI_EMBEDDING_MODEL`.

Activation takes the activation lock exclusively, waiting up to two minutes for every healthy ID-only cleanup to return from its last external call while new cleanups queue and run afterwards as activated requests (if a cleanup exceeds two minutes, activation exits with an error and leaves the marker unset, so pause deletion first). Rollback on post-lock failure has five seconds; an unconfirmed rollback closes the connection so PostgreSQL releases the lock.

Under the lock, the command sets the marker once from the database clock and prints:

```json
{"activated_at":"2026-11-26T18:30:00.123456Z","already_active":false}
```

Repeating the command from any host changes nothing and prints the recorded instant with `"already_active":true`; repeat after a lost reply or crash to learn the outcome. An ID-only cleanup that loses its database session closes it before continuing, letting activation commit while the last provider call is in flight; its durable reservation blocks UUID admission with `409` until the original request completes on a new connection.

Nothing else writes the marker: startup, HTTP handlers, `make cleanup` deletions, the MCP tool and smoke tests only read it from PostgreSQL for each decision, regardless of local environment settings, and fail closed instead of falling back to ID-only deletion on lookup errors. Once active, newly admitted documents use incarnation-tagged vectors on hosted or in-process backends that support per-incarnation deletion, bare `DELETE` on a live UUID returns `428`, PostgreSQL vectors need no tag (removed in the document transaction), and `HOSTED_VECTOR_MANIFEST` deployments keep manifested revisions (already fenced by exact IDs).

### Smoke testing a staging deployment

Run the opt-in smoke suite against a staging deployment whose database is separate from production, after recording the UUID of a completed, searchable pre-upgrade document:

1. Expose the staging server at `localhost:8081` and configure the test environment with the staging service token and the same external service settings as the staging server.
2. While inactive, run only read-only checks:

   ```sh
   RUN_SMOKE=1 SMOKE_EXISTING_DOCUMENT_ID="<pre-upgrade-document-uuid>" \
     go test ./test/smoke/... -count=1 -v -timeout 600s \
     -run 'TestSmoke_(HealthIncludesS3|UnsupportedFileType|PreexistingDocumentRemainsRetrievable)$'
   ```

3. Activate staging via the [activation command](#activate-checkpointed-deletion) and confirm `GET /deletion-mode` returns `active`.
4. Run the full suite with the same variables and without `-run`.

Write tests query `GET /deletion-mode` before their first ingest, fail before mutating if `inactive` or unreachable, and never activate the database. Each test uses a unique UUID, registers cleanup only after acceptance, reads the incarnation once from the accepted document, and cleans up via authenticated qualified `DELETE`.

If creation is ambiguous or the incarnation cannot be read, the test never looks up the current document and instead names the UUID for deliberate operator cleanup. Replacements reusing a UUID are untouched, and the preexisting document is read-only.

### Rollback after activation

- **Before activation, holds and tagged data**: With the marker unset and no reservations, holds or tagged documents, the binary can be reverted while keeping additive migrations and checksums in place.
- **With holds**: Once reservations, quarantines or held receipts exist, keep a build that enforces them at admission and the cleanup command that releases them.
- **With tagged data**: Once tagged documents exist, keep workers and readers that support the tagged format.
- **After activation**: Keep the marker and deploy only builds that enforce the incarnation contract across every path, or pause writes and repair forward. Never redeploy a pre-upgrade API, worker, `make cleanup`, `make reconcile` or client: it ignores the marker and every receipt and lets a bare request delete a live document by UUID.
- **SDK rollback**: Revert the Pinecone SDK only inside a deletion-aware build so bare `DELETE` on a live UUID still returns `428` and leaves row, source object and vectors intact.

## Legacy Deletion Reservations

The [writer journal durability policy](#postgresql-writer-journal-durability) applies to dedicated legacy cleanup sessions.

Before activation, ID-only deletion uses [legacy deletion reservations](api.md#id-only-deletion-across-activation) (enabled in the server and `make cleanup`) so activation or a lost session cannot let a replacement UUID overtake an in-flight external call. See [Activate checkpointed deletion](#activate-checkpointed-deletion) for the shared activation lock and session-loss behavior, and [Quarantine and Hold Release](#quarantine-and-hold-release) for releasing hosted holds.

- **Live row with reservation**: A live document with a reservation (for example after a failed hosted call) still serves status, signed file URLs and same-content duplicates until an activated request qualifies the original incarnation, converting the reservation and fencing the document. With the PostgreSQL vector store, the next delete or server start [finishes the deletion](api.md#id-only-deletion-across-activation), and until then an upload of the same content returns `409`.
- **Older servers with the PostgreSQL vector store**: Releases before 0.7.1 do not reserve the document in this mode, but refuse a delete while a newer server runs one. If such a server finishes a deletion that a newer server left open, the UUID stays reserved until a newer server starts or receives a delete for it. After going back to an older release, use [hold release](#quarantine-and-hold-release).
- **Before you change `S3_BUCKET`**: A receipt names its bucket. Finish open deletions first (`make cleanup IDS="--list-held"` lists them), because with another bucket the delete returns `500` and the document stays, and hold release refuses a live document. To move the files, follow [Move the files to another bucket](#move-the-files-to-another-bucket).
- **Deletion open and its bucket gone**: Every delete of the document returns `500`, or `503` if `S3_BUCKET` is unset, and uploads under its UUID return `409`. Set `S3_BUCKET` to the `source_bucket` that `make cleanup IDS="--list-held"` shows. If that bucket no longer exists, create an empty one with its name and region. Then start the server or repeat the delete. No other command frees the UUID.
- **Dedicated sessions and concurrency**: [`LEGACY_DELETION_CONCURRENCY`](configuration.md#environment-variables) bounds the guarded ID-only cleanups per replica, each on its own session ([Concurrency Limits](#concurrency-limits)); qualified requests are not counted, and standalone `make cleanup` runs one at a time. A server start finishes open deletions one after another and uses one of these places. Excess requests return `503` [`busy`](api.md#delete-documentsdoc_id) before taking a lock or connection.
- **Qualified rollout**: Older endpoints can treat a qualified request as ID-only; send qualified deletions only after every endpoint enforces `X-Document-Incarnation`.

### Quarantine and Hold Release

Operators can inspect, quarantine and release held identities in either activation mode without setting the activation marker.

**Warning:** Before quarantining, stop all writers, deletion callers and pre-upgrade processes that could issue unreceipted requests, because a hold stops neither a request that was already sent nor a pre-upgrade process that ignores holds.

1. **Inspect held and unfinished receipts.** Run `make cleanup IDS="--list-held"` to view `document_id`, `incarnation`, `kind`, backend (`vector_mode`, `vector_index`, `memory_owner`), `source_key`, `source_bucket`, `phase`, `document_present` and active `claim`.
2. **Quarantine absent UUIDs.** Run `make cleanup IDS="--quarantine <document-uuid>"` (accepts one or more bare UUIDs; rejects live documents). Keep affected live documents paused until external operations settle.
   - Quarantine takes the admission lock and creates a fresh recovery `incarnation` only when no receipt exists or the prior one was released.
   - Existing held or unfinished receipts (including an unfinished legacy reservation whose row an older binary deleted) keep their recorded incarnation, source, backend, progress and claim, and the command returns the effective pair.
   - If quarantine fails after it takes the lock, its rollback is bounded to five seconds and the command returns the original error.
3. **Verify provider settlement.** Stop all processes that can write or clean up that UUID, confirm [settlement evidence](#upgrade-order) on the original index and namespace, and reconcile any residual vectors while the UUID remains held.
4. **Release the verified identity.** Run `make cleanup IDS="--release-held <document-uuid> <incarnation-uuid>"`. Release checks for no live document, no live claim, and matching configured source bucket, vector index and backend; any mismatch, live row, active claim or source failure leaves the hold intact. If the command fails, see [Recover from a failed release](#recover-from-a-failed-release). It does not take the admission lock (with the durable writer barrier disabled, it updates the receipt on its own session so a writer freeze waits for it).

Backend-specific behavior for `--release-held`:

- **Pinecone (`vector_mode=legacy`, or a finished `revision` or `manifest` receipt whose recorded index is no longer active)**: Set `PINECONE_INDEX_NAME` to the recorded `vector_index` and configure the active `VECTOR_GENERATION`. Holds the writer barrier and releases without contacting Pinecone (configuration still requires a nonempty unused `PINECONE_API_KEY`).
- **Pinecone (`revision` or `manifest` receipt whose recorded index is active)**: Connects to the verified provider. A `revision` receipt replays the deletion of its revision.
- **Offline (`GO_RAG_FAKE_MODE=true`)**: Routes `DELETE /documents/{doc_id}?release_held=true` (`client.ReleaseHeldOfflineDeletion`) to the owning offline server (which records its owner on qualified and ID-only offline deletions). If that server terminated and its local index is destroyed, pass `--offline-owner-terminated=<owner-uuid>` (or `--offline-owner-terminated=unknown` if unrecorded — including `--quarantine` holds and pre-owner receipts, after the owning service stops) to recover administratively against PostgreSQL and S3.
- **Pending `source_key` (every backend)**: An unfinished legacy reservation needs the recorded S3 bucket and credentials, because the release deletes that exact object before it clears the hold.

#### Recover from a failed release

If finalization fails after its transaction starts, release rolls back within three seconds and attempts best-effort claim cleanup before returning the original error. An uncertain claim commit also attempts claim cleanup while leaving the hold and pending source cleanup intact; retry with the same UUID and incarnation. An unconfirmed claim cleanup stays busy until the claim expires.

## Health Probes and Readiness

Three unauthenticated probe endpoints are exposed (see [Endpoints](api.md#endpoints) for responses and status codes):

- `GET /livez`: startup and liveness checks.
- `GET /readyz`: readiness checks.
- `GET /health`: diagnostics.

---

## Graceful Shutdown

Set the termination grace period to at least `SHUTDOWN_DRAIN_DELAY + 60s`, which is 65 seconds with the default delay, so traffic removal, HTTP requests, the vector sweeper, worker completion, lease release and trace export settle before `SIGKILL`; no preStop hook is needed. Without the vector sweeper, which needs `VECTOR_STORE=pinecone`, `HOSTED_VECTOR_MANIFEST=true` and a nonzero `HOSTED_VECTOR_SWEEP_INTERVAL`, `SHUTDOWN_DRAIN_DELAY + 40s` is enough. See [Graceful Shutdown Sequence](architecture.md#graceful-shutdown-sequence).

Two kinds of work can need longer: a document deletion, which may run for 60 seconds, and the removal of vectors when a document was deleted during its ingestion. Repeat a deletion that got no answer; the sweeper removes the vectors that are left.

A server that is killed instead of stopped cannot release its lease. Its document stays `processing` until the lease ends, up to [`INGEST_LEASE`](configuration.md#environment-variables) (two minutes by default). Then a server claims the job again and the claim counts as one of `INGEST_MAX_ATTEMPTS`. A stop within the grace period finishes the job or releases its lease, and uses no attempt.

---

## Kubernetes

Quarry has no Helm chart or example manifest. A manifest has to respect these facts:

- **Probes:** `/livez` for liveness and `/readyz` for readiness ([Health Probes and Readiness](#health-probes-and-readiness)).
- **Time to stop:** a termination grace period of at least `SHUTDOWN_DRAIN_DELAY` plus 60 seconds ([Graceful Shutdown](#graceful-shutdown)).
- **Memory:** it grows with `EXTRACT_CONCURRENCY`, and the binary must be able to run itself for each extraction ([Document Extraction Processes](#document-extraction-processes)).
- **User and files:** user `10001:10001`, an empty `SERVER_HOST`, and mounted files that this user can read ([Container Image](#container-image), [Files that Settings Name](#files-that-settings-name)).
- **File system:** uploads above 32 MiB, which need a higher `MAX_UPLOAD_BYTES`, go through `/tmp`. Otherwise a read-only root should work (not tried).

Run [`server check`](#check-the-setup) in a pod to test the settings.

---

## Service Token Rotation

The service accepts any token in [`SERVICE_TOKENS` or `SERVICE_TOKEN`](configuration.md#environment-variables). Rotate without downtime:

1. Add the new token to `SERVICE_TOKENS`, keep the old token configured, and roll the deployment until every replica accepts both.
2. Switch callers to the new token and verify authenticated requests succeed.
3. Remove the old token from `SERVICE_TOKENS` and `SERVICE_TOKEN` and roll again; afterwards the old token receives `401 Unauthorized`.

---

## Grants Mode Operations and Benchmarks

In `AUTHZ_MODE=grants`, Quarry enforces delegated subject credentials and tenant/document grants inside the service in addition to the service token; a supplied `allowed_document_ids` can only narrow what the grants allow. See [Authentication](api.md#authentication) for the required headers. In `AUTHZ_MODE=service`, the caller remains responsible for choosing `allowed_document_ids`.

### Grants cutover

**Warning:** A mixed rollout is unsafe while any older build (including builds that only read the migration 029 marker) can write; close mutating ingress and fence every older executable via network policy and separate PostgreSQL logins before cutover.

**Warning:** After the switch, nobody finds or sees a stored document until it is [assigned to an owner and verified](grant-catalog.md#assign-historical-documents). The preview does not count these documents, and no command switches back to service mode. Make a [backup](backup-restore.md) and prepare the assignments first.

Before enabling grants, apply metadata migrations, complete the [serving-role upgrade](grant-catalog.md#upgrade-an-existing-serving-role), and deploy receipt-capable replicas taking the corpus writer lock. Drain in-flight requests, workers and provider work (which may already be in flight when publication is fenced) per the [checkpointed deletion upgrade order](#upgrade-order), and complete any required reindex under [Changing Models or Vector Stores](#changing-models-or-vector-stores) before you permit the new replicas to write. A PostgreSQL reindex target for a corpus with incarnation-tagged vectors needs a build that can stage and delete those records.

As schema owner, [activate checkpointed deletion](#activate-checkpointed-deletion) and verify `/deletion-mode` reports `active`. With ingress still closed, run the [operator preview and activation](grant-catalog.md#corpus-cutover-and-security-audit) to switch the corpus to grants, then start `AUTHZ_MODE=grants` replicas and check readiness before reopening ingress.

On an already-grants corpus upgraded with the deletion marker unset, reads and queries stay available while live scoped deletion returns `412`. Follow the same fencing, drain and checkpointed-deletion activation procedure to restore scoped deletion; the corpus stays in grants throughout.

### Identity, Keys, Retention and Storage Boundaries

- **Trusted issuance and key rotation**: Provision principals in the grant catalog before issuing tokens, and distribute issuer public keys in `AUTHZ_JWKS_FILE` (`0600`) with bounded expiry. Rotate with overlap via atomic rename (`temp` then `rename`); removing a key invalidates its tokens on the next `/readyz` or data-route check, and missing or expired trust files fail `/readyz` and all data routes with `503` (see [Subject identity](grant-catalog.md#subject-identity)).
- **Cross-replica revocation**: Replicas recheck policy before inventory batches, status responses, file signing, deletion and each SSE query disclosure frame. Follow [serving-role upgrade](grant-catalog.md#upgrade-an-existing-serving-role) for scoped inventory revisions; during mixed rollouts or rollback, older replicas use the catalog-wide revision and may retry on unrelated imports (measure retry rates after full upgrade).
- **Telemetry, audit and S3 storage**: In `grants` mode, telemetry disables content capture and omits document IDs, object keys, presigned URLs, raw `sub`, prompts, excerpts and membership lists; audit rows record internal document and incarnation UUIDs without credentials, raw subjects, signed URLs or text. Originals stay private in `S3_BUCKET`, and `GET /documents/{doc_id}/file` presigned URLs are bounded to the lesser of `900s` or the remaining bearer token lifetime.
- **Upstream provider retention**: Vector indexes (`pinecone`), embedding providers, rerankers and LLM endpoints still process submitted text outside Quarry; configure provider retention or zero-retention agreements for tenant sensitivity, and use `answer_mode=evidence` to omit synthesis.

### Benchmarks: `service` vs `grants`

No backend comparison figures or Pinecone figures are published yet.

Measure PostgreSQL pgvector query paths (`service` vs `grants` across 0, 1, 10,000 and 25,000 documents) with Docker:

```sh
go test -run=^$ -bench=BenchmarkPGVectorAuthzModes -benchmem ./internal/store/postgres
```

Compare live Pinecone vector queries (`service` allowlists vs `grants` tenant+incarnation filters) with live credentials:

```sh
QUARRY_BENCHMARK_LIVE=1 PINECONE_API_KEY=<key> PINECONE_INDEX_NAME=<index> go test -run=^$ -bench=BenchmarkPineconeAuthzModes -benchmem ./internal/store/pinecone
```
