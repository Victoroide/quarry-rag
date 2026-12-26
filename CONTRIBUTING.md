# Contributing

## Prerequisites

- The Go version declared in [go.mod](go.mod).
- Docker with a running daemon for integration tests and image builds.
- `golangci-lint` v2.15.0, matching the CI configuration.
- make, for the checks below.

Read [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md) before participating. Report security findings privately as described in [SECURITY.md](SECURITY.md), not in an issue or pull request.

## Local setup

Work from a local checkout and download dependencies:

```sh
go mod download
[ -e .env ] || cp .env.example .env
```

The server reads process environment variables and does not load `.env` itself. Offline mode still needs a metadata database, so start a disposable local one:

```sh
docker run --detach --name rag-dev-db \
  --env POSTGRES_DB=rag --env POSTGRES_USER=rag --env POSTGRES_PASSWORD=rag \
  --publish 127.0.0.1:5432:5432 postgres:16.13-alpine3.23
docker logs rag-dev-db
```

**Warning:** Never enable `GO_RAG_FAKE_MODE` in a deployed service: it replaces the vector store, embedder and answer generator with local implementations, so vectors live only in memory and no hosted credentials or file storage are used.

Wait until the logs report that the database accepts connections, then start the server from the repository root:

```sh
export GO_RAG_FAKE_MODE=true
export DATABASE_URL='host=127.0.0.1 port=5432 user=rag password=rag dbname=rag sslmode=disable'
export SERVICE_TOKEN=local-development-only
export SERVER_HOST=127.0.0.1
go run ./cmd/server
```

See [Offline Fake Mode Internals](docs/development.md#offline-fake-mode-internals) for local component details. Keep development documents synthetic and keep `.env` out of commits.

The server listens on 127.0.0.1 and [`SERVER_PORT`](docs/configuration.md#environment-variables). Stop it before removing the disposable database with `docker rm --force rag-dev-db`.

## Checks

Run these from the repository root before submitting a change:

```sh
go build ./... ./.github/scripts/testreport
make vet
make lint
make test
docker build --target runtime --tag quarry-rag:local .
```

Format changed source files with `gofmt`. The `make` targets also check packages that Go's `./...` pattern skips; see [Test Suites](docs/development.md#test-suites). `make test` includes integration tests that start temporary database containers. Live smoke tests are opt-in; do not enable `RUN_SMOKE` against shared or deployed data.

Place HTTP handlers and middleware under `internal/api`, pipeline stages under `internal/pipeline`, storage adapters under `internal/store`, wiring under `cmd/server` and operational commands under `scripts`.

## Database changes

Add a new numbered SQL file under `internal/store/postgres/migrations` using the next unused three-digit number and a descriptive suffix. Never edit an applied migration; add a new numbered file instead. Add its digest to `test/unit/testdata/migrations.sha256`, and name it under [Upgrades and Going Back](docs/deployment.md#upgrades-and-going-back). Test both a fresh database and an upgrade from the previous schema with existing documents. See [Schema Migrations](docs/configuration.md#schema-migrations) for how migrations are embedded, locked and recorded.

## Extracted text

When a change alters the text or the chunks of a file type, raise its `Version` in `internal/extractor/rules.go` and name the type in the changelog. If the extracted text itself changes, even if only for some files, set `Text` to the same number, so that stored documents ask for a new upload and not only for a new cut. The cleaning in `internal/chunker` and `internal/textutil` applies to every type.

Tests compare fixtures with the digests in `testdata/rules.sha256` (text and chunks) and `testdata/text.sha256` (text alone), print the lines to add for the new `Version`, and refuse a `Text` that does not fit them. Keep the lines of earlier numbers. Add a fixture when none shows the change.

## Documentation

- Update [docs/openapi.yaml](docs/openapi.yaml) together with route, method or payload changes; `internal/api/openapi_test.go` fails while the description and the code differ.
- Document environment variables only in [docs/configuration.md](docs/configuration.md), in alphabetical order.
- Add one [CHANGELOG.md](CHANGELOG.md) bullet under `Unreleased` for each caller-visible change, in the existing subsection for its type. Subsections follow this order: `Documentation`, `Added`, `Changed`, `Deprecated`, `Removed`, `Fixed`, `Security`.
- Write each `Unreleased` bullet as one change in at most 80 words, starting with what the user sees. Put operator steps under `Upgrade from <version>` and link to a guide for details. Do not edit a released section except to join lines or repair a link target.
- Update an existing `Unreleased` entry instead of adding another when a change corrects unreleased behavior. After a rebase, check that the `CHANGELOG.md` diff holds only the entries the branch changes, because a rebase can merge an edited entry next to its older form without a conflict.
- A unit test rejects repeated, unknown or misordered changelog subsections, an entry repeated within a release, and an entry whose first eight words match an earlier entry of its subsection.
- Changes that add behavior must include tests that fail without the change.
- From a full checkout, run `QUARRY_REQUIRE_MARKDOWN_LINKS=1 go test -count=1 ./test/unit -run '^TestRelativeMarkdownLinks$'` to verify relative file links and anchors in Markdown links, HTML `a` elements (`href`) and the Markdown descriptions of `docs/openapi.yaml`. GitHub Actions requires this check; ordinary unit tests skip it when Git or checkout metadata is unavailable.

### Writing rules

`TestMarkdownShape` in `./test/unit` checks line breaks, the length of paragraphs, list items and table cells, the number of table columns and empty table cells; it does not check list nesting. From a full checkout, run it with `QUARRY_REQUIRE_MARKDOWN_LINKS=1 go test -count=1 ./test/unit -run '^TestMarkdownShape$'`; ordinary unit tests skip it when Git or checkout metadata is unavailable.

Word and character limits measure visible text: link targets are excluded, code spans count by their words, and fenced code blocks and raw HTML are ignored. A paragraph made only of images, such as the badge lines of [README.md](README.md), may use one line per image. Released sections of [CHANGELOG.md](CHANGELOG.md) are checked for line breaks only. A length limit is never a reason to drop a fact: split the text into shorter paragraphs, list items or sections.

#### Structure and length

- Write each paragraph, list item or table row on one source line with no internal line break: no newline, trailing double space, trailing backslash or `<br>`.
- Limit each paragraph to one topic and at most 100 words, with its main fact in the first sentence.
- Keep one requirement per sentence. Split a sentence that holds more than one "if", "unless", "when" or "until".
- Use a list for three or more parallel items, conditions or outcomes. Limit each list item to 80 words and nest lists at most two levels.
- Use a numbered list only when order matters. Give each step one action, start it with a verb, and state its command and expected result. State preconditions before step 1, and place recovery from a failed step under its own heading linked from the step.

#### Tables and headings

- Use a table only for entries looked up by a key that have two or more attributes. Keep tables to at most four columns and 160 visible characters per cell, with no empty cell (write `none`).
- Sort tables by key: names alphabetically and status codes by number. Move behavior that does not fit a cell below the table or to a section linked from the row.
- Write headings of one to eight words that name a task or thing. Do not skip heading levels, go deeper than `####`, or use a bold line as a heading.
- Add subheadings to any section with more than 500 words of its own, excluding tables and code.
- Keep the slug of every linked heading. If a heading is renamed or moved within a file, place `<a id="old-slug"></a>` on the line before the new heading.

#### Warnings, facts and wording

- Start a warning paragraph with `**Warning:**` and place it before the step it concerns. Name the condition, consequence and action in at most three sentences, and use warnings only for data loss, an outage, data exposure or an irreversible state.
- State every limit with its value, unit, inclusivity ("at most", "less than"), consequence beyond the limit, and the setting that changes it, if any.
- Give each fact, including each default, one home. Elsewhere, name the setting or topic and link to it. Exception: a step that loses data or access when a condition is missed may repeat that condition in one sentence.
- Delete padding: remove any sentence that would not change what a reader sets, does, expects or diagnoses (such as announcing a section's contents, repeating the same point or praising a design).
- Omit history ("now", "previously", "no longer") unless the reader's version changes what they must do. In that case, name the version or migration.
- State each measurement once at the home of the setting it supports, giving the result, data size and setting.

#### Code blocks, names and links

- Give every fenced code block a language tag, one task and no `$` or `#` prompt. Explain each `<placeholder>` next to the block.
- Copy settings, commands, fields, codes and error texts exactly in code style, and use one name for each concept across all files.
- Address the reader in the present tense ("must", "can", "do not") and omit filler words ("please", "simply", "just", "easily", "note that"). Use relative links whose text names the target; the only URLs allowed in documentation are the [README.md](README.md) badge lines and the private reporting link in [SECURITY.md](SECURITY.md).

## Commits and pull requests

Use Conventional Commits subjects in this form:

```text
<type>(<scope>): <title>
```

Keep the entire subject under 72 characters. Use a lowercase package or component `<scope>` and an imperative `<title>`, for example `fix(api): reject empty uploads`. Choose `feat`, `fix`, `refactor`, `perf`, `test`, `docs`, `build`, `ci` or `chore` as `<type>`.

Keep each pull request focused on one behavior. For a new API or schema change, describe the use case in an issue first. Fill in the What, Why and How sections, include the checks you ran, and explain compatibility or migration effects. Add regression tests for fixes and update the relevant documentation when caller-visible behavior changes. Wait for CI and maintainer review, then address feedback before the change is merged.
