# Changelog

Notable changes are grouped by release.

## [Unreleased]

## [0.25.0] - 2026-12-26

### Added

- Searches find rows of `.xlsx` and `.ods` files by the name of their sheet and the titles above their table. In a test with 380 workbooks, questions that name the table found the right row among the first five hits in 53.5% instead of 36.3%, and in 79.4% instead of 54.2% with the word search (mean of two models). With `bge-m3`, other questions lost 2.1 and 0.9 points. New uploads need no setting and no more embedding requests.
- Hits and citations name the sheet and the titles of their table in `table_heading`, in the API, the Go client and the MCP tools.
- After the update, `outdated_extraction=true` lists all stored `.xlsx` and `.ods` files. Nothing is wrong with them, and they are found as before. `make recut` with `-outdated` brings the sheet into their vectors without embedding requests, if the chunk size stays the same.
- Migration 060 adds two columns to `chunks`. An older release can run beside this one, but do not run its `make recut` or `make reindex` on workbooks. A database login with rights on single columns needs a new grant. Until then it stores workbooks as before, and the server logs a warning.

### Fixed

- In both diagrams of the database schema, the line below the name of a table crossed its first column.

## [0.24.0] - 2026-12-26

### Added

- `EMBEDDING_CONTEXT=name` embeds each chunk with the [name of its document](docs/configuration.md#names-in-vectors): the file name and the first line. For 748 questions about annual reports, the needed passage was among the first five hits in 86% instead of 68% and 71% with two models. Questions that need several news articles lost about one point. It needs `KEYWORD_SEARCH=on`. The default `none` changes nothing.
- `make recut` with `-context name` gives stored documents names without a new upload, and `-context none` takes them out. It embeds every chunk again. The report has `names_changed` and `settings.embedding_context`. Without `-context`, `-apply` stops before it changes a name. Do not run `make recut` or `make reindex` of an older release on documents with names.
- `make reindex` and the check of the embedding model at the start use the stored name of each document. `make reindex` refuses Pinecone as target while documents have names. A database login with rights on single columns needs [a grant](docs/grant-catalog.md#pgvector-and-generation-privileges) for names.

## [0.23.1] - 2026-12-26

### Fixed

- `quarry-folder export` stops with exit status 2 and changes nothing when none of the documents in the collection is stored as the copy has it. Then the address is probably that of another installation. Before, the run replaced the list of the copy and ended with 0. After all documents were stored again, `--new-source` goes on.
- When a new list of `quarry-folder export` lacks a document of the last one, or the file of one, the last list stays as `quarry-export.jsonl.old`. It has the true names, the types and the metadata. The output advises to delete a file only when neither list names it.
- The server logs a warning before it makes a new, empty store while another schema of the same database holds documents, for example after a change of `DATABASE_SCHEMA`. The warning names that schema, and `server check` says it before the first start. `make cleanup` and `scripts/grant-catalog -migrate` log the same warning.
- `make reconcile ARGS="-apply"` deletes nothing when more than half of at least 100 scanned vectors have no document in this database. Then another installation uses the same Pinecone index, or `DATABASE_URL` or `DATABASE_SCHEMA` names the wrong database. If the index belongs to this database alone, for example after the restore of an old backup, `-confirm-index-owned` goes on. The report of a dry run has the same warning.

## [0.23.0] - 2026-12-26

### Documentation

- The guides say before each step what it deletes, replaces or hides. The restore of a local stack shows how to keep or remove the copy without touching the original. The clean-up commands need the same `-p` as the stack. To replace a document, upload it with a new ID first and delete the old one when the new one has completed; five places had the other order.
- In the example that copies a collection, the address of the other installation now belongs to the import only. Before, an export repeated in the same terminal read the other installation and replaced the list of names, types and metadata.
- Corrected: a server that starts with another `DATABASE_SCHEMA` creates an empty store there and is not refused. The documents stay in the earlier schema. The guides also say that offline mode completes waiting uploads without vectors, that each installation needs a Pinecone index of its own, and that the switch to grants mode hides documents until they are assigned.

### Added

- An answer now says when it saw only a part of a table, for example "The excerpts show only 47 of the 137 rows of this file". This holds for CSV, TSV, Excel and OpenDocument tables. The prompt asks for this sentence, so a model can leave it out, and it can also stand in front of a single value. With a small model, 1 of 100 totals came without it, instead of 78. Use a spreadsheet for totals.
- `unmatched_numbers` does not list the two numbers of such a sentence.

### Fixed

- The Quick Start keeps the documents of an earlier local stack. It looks for one first, leaves an existing `.env.local` as it is, and shows how to upgrade or to start a second stack with its own name and port. After `SQLSTATE 28P01`, two commands give the database the password of `.env.local`; before, the README named only `down -v`, which deletes every document.
- The deployment guide says what happens when stored documents meet another embedding model or size, and how to keep them.

## [0.22.0] - 2026-12-26

### Added

- Pictures of pages: with `OCR_PROVIDER=tika` or `textract`, PNG, JPEG and TIFF files (`.png`, `.jpg`, `.jpeg`, `.tif`, `.tiff`) are accepted and read like a scanned PDF. Only the header is read. More than 50 million pixels or 10,000 on one side, and with Textract a PNG or JPEG above 10 MB, return 422 `too_large`. A TIFF with several pages returns 422 `ocr_page_limit`. Without a provider the answer stays 415 and names `OCR_PROVIDER`.

### Changed

- A PDF, text or other document whose name ends in `.png`, `.jpg`, `.jpeg`, `.tif` or `.tiff` now returns 415 `type_mismatch`, also without text recognition. Before, such an ending was unknown and the content decided. Give the file the ending of its content.

## [0.21.0] - 2026-12-26

### Added

- The image holds `docker-compose.local.yml` and the two files for Tika under `/usr/share/quarry-rag`, equal to the repository, so a person with Docker starts the local stack from an empty directory, without Git, Go or a build. The README begins with this start: files, two random secrets, models, `server check` and a first question. `docker run --rm --entrypoint cat <image> /usr/share/quarry-rag/docker-compose.local.yml` prints the file.

### Changed

- The model server of the local stack keeps its models loaded, about 5.4 GB until the stack stops. A question after a pause no longer waits for a load or gets 2,400 excerpt tokens. `QUARRY_OLLAMA_KEEP_ALIVE=5m` in `.env.local` brings back the default of Ollama.
- Offline mode moves from the README to the development guide.

### Removed

- `SYNTHESIS_CONTEXT_POLICY` and `PRESERVE_SOURCE_LINE_BOUNDARIES`. Excerpts always follow their rank, which was the default, so prompts stay as they were. A server that still sets either one starts and logs one warning that names the setting; delete the line to end it. A value that was refused before is still refused. `docker-compose.local.yml` no longer passes them, so a local stack with `QUARRY_SYNTHESIS_CONTEXT_POLICY=diverse` changes to rank order without a warning.
- New chunks no longer record source line boundaries. The column `chunks.source_line_boundaries` and the values in it stay, and there is no migration. A document that a new cut leaves equal keeps its values, and one that is cut or processed again loses them.
- The key `source_line_boundaries` in the `settings` of the `make recut` report.
- `PINECONE_ENVIRONMENT` in the table of settings and in `docker-compose.local.yml`. A server that sets it still logs the warning that it is ignored.

## [0.20.0] - 2026-12-26

### Added

- `quarry-folder` can leave files and folders out: the settings field `leave_out` takes up to 100 patterns. A name without `/` fits at every level, a path with `/` fits from the top, and `a/**` leaves out what is in `a`. A folder that fits is not entered. `plan` and `apply` list what is left out and name patterns that fit nothing. A malformed pattern ends the command with 2. Documents of left-out files are deleted only within `--delete-up-to`.
- `server check` asks every server that the settings name one small question and prints one line for each: database with its schema and vector index, embedding, chat, rerank, Tika, bucket, stored vectors, words and failed documents. It reads the settings as the service does, changes nothing and ends with `1` if a line says `FAILED`. Each question has the time limit of its setting, and no line shows a key, a password, an address or a text.

### Removed

- `scripts/validate` and `make validate` are removed. `server check` asks the servers of a new setup, and `scripts/simulate` still sends documents and questions through a running service. An argument that the server does not know, such as `server serve`, now ends it with status `2` and a list. Before, it was ignored and the service started.

### Fixed

- With a small context window, the log now also says when an answer had no room beside the shorter prompt. Ollama then drops the beginning of the prompt, with the instructions. Before, the warning that the window is too small hid this for good. With a value for `SYNTHESIS_CONTEXT_TOKENS` the loss [cannot be noticed](docs/deployment.md#how-the-service-learns-the-window).
- An answer that Bedrock ends because the context window is full is made once more with 2,400 excerpt tokens while `SYNTHESIS_CONTEXT_TOKENS` is empty. A stream keeps its text, and the next queries mostly use the shorter prompt for an hour.
- An answer that arrived in the last second of `SYNTHESIS_TIMEOUT` no longer fails with `timeout` because the service then asks Ollama for its window.
- A right answer is no longer `verified: false` only because it writes `1,234,567` or `March 1, 2024` where the excerpt has `1234567` or `2024-03-01`, as text from workbooks does. `overlap` counts [both forms](docs/api.md#citations-and-code-preservation) of a number with groups of three digits, and of a day with one meaning, as the same. A citation with `unmatched_numbers` keeps the values that it had.
- The [word search](docs/configuration.md#word-search) finds the number or day of a workbook when the question writes it as the sheet shows it: `1,234,567` for the stored `1234567`, `16.50` for `16.5`, and `March 1, 2024` or `01.03.2024` for `2024-03-01`. A day with two readings, such as `01/03/2024`, is searched as written. Stored words stay as they are, so nothing has to be built again.
- A caller that leaves while an answer is streamed is always logged as `query canceled by the caller` with the level `INFO`. In a rare moment the line was `query processing failed` with the level `ERROR`.

## [0.19.1] - 2026-12-26

### Fixed

- `quarry-folder` sends a table, workbook or message again when a copy that was imported without original files holds it only as text. The next `apply` replaces the document and embeds the file once more, and the run after it finds no difference. Text files and documents that were uploaded by hand stay.
- The download of an original file has the content type of its format also on a system whose tables lack `.odt`, `.ods`, `.docx`, `.xlsx`, `.eml` or `.tsv`. Before, the answer was `application/octet-stream` there.

## [0.19.0] - 2026-12-26

### Documentation

- The README now shows how to upload a file, an Excel workbook, an e-mail message and a whole folder, and says that a refused file returns 413, 415 or 422 and is not stored. The upgrade guide names the one default that changed since 0.3.0, `SYNTHESIS_CONTEXT_TOKENS`, which went from 2,400 to 4,000 in 0.17.0.

### Added

- OpenDocument texts (`.odt`) and workbooks (`.ods`) are accepted over HTTP, in the Go client, by the MCP tool and by `quarry-folder`, with `file_type` `odt` or `ods`. A text keeps its paragraphs, numbered headings and lists, tables, footnotes and text in frames, without tracked deletions and comments. A workbook gives its tables, merged cells and values in the form of an Excel file. A file with a password returns 422 `encrypted`. Files named `.fodt` or `.fods` return 415.

### Changed

- Migration 059 adds one empty column to `documents`. It locks the table for a moment. If a transaction holds the table, it tries for up to 15 seconds, and requests wait at most 0.2 seconds each time ([Migration Notes](docs/configuration.md#migration-notes)). An older release can run beside this one. A database login with rights on single columns needs [a new grant](docs/grant-catalog.md#pgvector-and-generation-privileges) for `make recut` and `make reindex`.

## [0.18.0] - 2026-12-26

### Added

- E-mail messages (`.eml`) are read over HTTP, by the Go client, the MCP tool and `quarry-folder`. The stored text has the subject, sender, recipients, date and text, so names and addresses can be found. Technical headers and Bcc are left out. An encrypted message returns 422 `encrypted`.
- The upload response names the attached files of a message in `attachments`, with name, type and size. They are not read. The guide has a script that uploads them as documents of their own.

### Changed

- An `.eml` file that an earlier release stored as plain text is listed by `outdated_extraction=true`. Upload it again and delete the old document. Upload messages only after the last old replica has stopped, because it stores them as plain text.
- An `.eml` file whose content is no message returns 422 `unparseable`, and with the form field `encoding` it returns 400. Earlier releases stored both as plain text.

## [0.17.1] - 2026-12-26

### Changed

- An upload of an RTF or PostScript file, recognized by its first bytes under any name, now returns 415 `unsupported_type` and stores nothing. So does a file named `.mht`, `.mhtml`, `.mbox`, `.xls` or `.ods`, unless it is really a PDF or Office file. The message names the format and what to do. Before, their control codes or coded pictures were stored as text. The guide has a SQL statement that lists the RTF and PostScript files stored before.

### Fixed

- A citation no longer loses the first half of its sentence at the Burmese comma `၊`, at the commas of Balinese and Javanese, or at the leader dot `․`. These marks end no sentence in the chunker, and now none in the citation check, `overlap`, `verified`, `unmatched_numbers` and `citation_coverage`. An excerpt that passes the context budget is not cut at them either, so it can be shorter.

## [0.17.0] - 2026-12-26

### Added

- Excel workbooks (`.xlsx`) are read as [tables](docs/api.md#excel-workbooks), over HTTP, with `quarry-folder` and with `quarry_ingest_file`. Rows are cut as in CSV files, behind a chunk with the sheet name and the title. Charts, pictures, comments and hidden sheets are not read, but hidden rows and columns are. `hidden` in the answer counts hidden sheets, rows and columns. A formula counts with its stored result; a file where one is missing or out of date is refused, with sheet and row.
- `quarry-folder export` writes an Excel workbook without its original file as an `.xlsx` file again, under its true name, and `import` stores it with the same tables. A workbook that would not be read as the same tables is copied as text, and a line says why.

### Changed

- The model now reads up to 4,000 tokens of excerpts instead of 2,400. In a measurement, right answers about annual reports rose from 52 to 58 percent. An answer reads about 1,900 more input tokens, and took about 3 seconds longer on a laptop. Evidence-only queries return up to 4,000 too. `SYNTHESIS_CONTEXT_TOKENS=2400` keeps the earlier limit ([numbers](docs/configuration.md#excerpt-tokens)). A `.env` copied from an earlier `.env.example` has this line; remove it to get the new default.
- **Check the context window of a local model before the upgrade.** The new default needs [at least 8,192 tokens](docs/deployment.md#context-length). The service [asks vLLM, the llama.cpp server and Ollama for the window](docs/deployment.md#how-the-service-learns-the-window) and stays at 2,400 if it is too small, so you lose the gain but nothing else. Other servers, such as gateways, can refuse or cut a prompt. There, raise the window or set 2,400.
- If a prompt or its answer does not fit into a window that is not known, the service mostly notices it. It answers once more with 2,400 and keeps this limit for an hour, or for a day after [a cut prompt](docs/deployment.md#prompts-that-a-server-cuts). A stream keeps the text that it has sent, so only the next queries change. With a value that is set, nothing is repeated.
- **Local stack with `--profile models`:** Add `QUARRY_SYNTHESIS_CONTEXT_TOKENS=2400` to `.env.local`. Its model server uses no graphics processor, and longer prompts can exceed the time limit of an answer. The command of the guide now writes this line.
- The `context` event of a streamed answer waits for the first text until the model has taken ten long prompts in a row. After that, with 2,400, and with a value that is set, it comes first as before.

### Fixed

- A document whose embeddings need more than 64 MiB and that stops the embedding server fails after `INGEST_MAX_ATTEMPTS` again. Since 0.16.2 it was tried until `INGEST_OUTAGE_LIMIT`, 24 hours by default, and stopped the server each time. A healthy document of this size can now fail when the server refuses a part of the requests for a long time; upload it again then. Smaller documents are not affected.

## [0.16.3] - 2026-12-26

### Changed

- A CSV or TSV table may become up to 25,000 chunks. Above that its ingestion fails, and the reason names the limit. Before, the limit was 10,000 with `EMBEDDING_INPUT_PROFILE`, and there was none without it. At a `CHUNK_TOKEN_SIZE` of 128 or less, a table near the text limit can exceed it: divide the file or raise the setting. Stored tables keep their chunks, also with `make recut`.
- The log keeps at most 1,024 bytes of an extraction error, its start and its end. So does a trace with content capture.

## [0.16.2] - 2026-12-26

### Fixed

- A server that sends the reasoning of a model inside the answer, between `<think>` and `</think>`, no longer puts it into the answer, the stream or the citations. The block that begins the answer, and the white space behind it, are left out; a tag anywhere else stays. If the end tag is missing, the query fails like any empty answer. `token_usage` still counts the reasoning. The deployment guide recommends the reasoning parser of the server.
- Healthy documents almost never fail any more when the vector store, the embedding server, Tika or Textract refuses a part of the requests for a longer time. They wait and are tried again until `INGEST_OUTAGE_LIMIT`. In a simulated hour in which the vector store refused 70%, 11% of 200 documents failed before and none now.
- A long document completes although the embedding server refuses some requests. An attempt that embedded further chunks does not count toward `INGEST_MAX_ATTEMPTS`, and a refused request no longer cancels the ones beside it.
- A document that itself stops a server still fails after `INGEST_MAX_ATTEMPTS`. At the vector store this can take about half as long again as before, and longer when many such documents arrive together.
- `quarry-folder apply` now names the reason when the service accepted a file, the processing failed, and the file was removed from the folder before the end of the run. The line was `upload` and the reason was missing. It is an `error` line with the reason, as when the file is still there, and the counts, the exit code and the JSON follow it. A file whose document is completed keeps its `upload` line.

## [0.16.1] - 2026-12-26

### Changed

- A document that needs more time than a single attempt can now complete instead of failing after `INGEST_MAX_ATTEMPTS`. When an attempt ends early, the server keeps its finished embeddings in memory, at most 64 MiB for all documents, and the next attempt on the same server sends only the missing chunks. After a restart or on another replica the document starts at its first chunk, as before ([limits](docs/deployment.md#openai-compatible-providers)).

### Fixed

- A `.csv` or `.tsv` file with a NUL character in its first 8 KiB, such as UTF-16 without a byte order mark, returns `422` `invalid_table` with the line. Before, it returned `415` `unsupported_type`, although CSV is accepted.
- `next_step` of `make recut` agrees with the reasons in `failed`. Before, it advised to upload the documents again, also when a right was missing or only a later release knows the file type.
- `make cleanup` clears its claim on a held deletion also when the connection is lost while PostgreSQL still commits the claim. Before, the claim could stay until its time limit, and a repeated command for this document was refused as busy. A claim can still stay when it cannot be cleared within 3 seconds.
- `quarry-folder apply` no longer reports a file that the service refused as uploaded when the file is removed from the folder before the end of the run. The report names the file with the reason of the refusal as an error, the counts agree, and the exit code is not 0. A file whose answer was lost and whose document is stored is still reported as uploaded. `import` already reported such a document as an error.

## [0.16.0] - 2026-12-26

### Documentation

- The guides for the [word search](docs/configuration.md#word-search) and for [tables](docs/api.md#csv-and-tsv-files) name a limit: with automatic routing a question can be answered from one document, and the words are then searched only there. `"mode": "global"` searches all documents.

### Added

- Scanned PDFs can be read with an Apache Tika 4 server, without AWS and without S3: set `OCR_PROVIDER=tika` and `OCR_BASE_URL` ([behavior](docs/api.md#scans-with-tika), [setup](docs/deployment.md#scans-with-tika)). Each hit names its pages. The files wait in PostgreSQL until their text is stored, so [backups, archives of the write-ahead log and replicas](docs/backup-restore.md#scans-that-wait-for-tika) can contain them. `OCR_MAX_PAGES`, `OCR_CONCURRENCY` and `OCR_QUEUE_MAX_BYTES` set the limits. A scan with too many pages returns 422 with the new code `ocr_page_limit`.
- `docker-compose.tika.yml` adds an Apache Tika server to the local stack, on a network that only the service shares and with fixed limits. The guide describes its [start](docs/deployment.md#tika-in-the-local-stack), [limits and languages](docs/deployment.md#limits-and-languages-of-tika), and the use of a server [on another machine](docs/deployment.md#tika-on-another-machine).

### Changed

- Migration 058 adds two tables and a trigger on `documents`, and writes to `documents` wait for a moment ([Migration Notes](docs/configuration.md#migration-notes)). An older release does not read these scans. Set `OCR_PROVIDER=tika` only after the last old replica has stopped. A database login with restricted rights then needs [new grants](docs/grant-catalog.md#database-roles).
- With `AUTHZ_MODE=grants`, a permanent error of the text detection with Textract shows `ocr_failed` instead of `processing_failed` in `last_error`.
- `quarry-folder` sends the other files when one gets 503 with the category `queue`, because with Tika a single scan can lack room. It waits when every file that is left, or 20 files in a row, were refused ([behavior](docs/folder.md#what-apply-does)). An older `quarry-folder` stops at such a scan until `--time-limit`, so install the new one before you set `OCR_PROVIDER=tika`.

### Fixed

- A claim whose answer is lost is cleared at once instead of at its time limit. Before, a document, a deletion, the cleanup of replaced vectors or the uploads of `make reconcile` could wait for up to 45 minutes. A claim can still stay when it cannot be cleared within 3 seconds or, except for vector requests and deletions without a receipt, when PostgreSQL is still running it at that moment.
- A vector request that was never sent no longer counts as a write without a known result when its claim is cleared. Before, a document whose vectors have no tags could fail with "an earlier vector write has no known result".
- `make reconcile` with `-apply` releases the uploads that it claimed when it ends with an error.
- An upgrade over several migrations no longer stops with `apply migration 057` while old replicas search or process documents. Each migration of an upgrade now runs in a transaction of its own, so none keeps a table locked while the next one waits. An upgrade that fails keeps the migrations that finished, and the next start continues with the one that failed. An upgrade from 0.3.0 or later needs no release in between ([Upgrade](docs/deployment.md#upgrade)).
- The 415 for an HTML page that is not UTF-8 and declares no encoding advises a `meta` element that names windows-1252, which the service reads. Before, it advised the form field `encoding`, which the service refuses for pages. The advice for text and tables is unchanged.

## [0.15.0] - 2026-12-24

### Added

- Each chunk of a [table](docs/api.md#csv-and-tsv-files) names its rows in `table_rows`, with the first and last row and the total of the table, and each document the number of its rows. A program can tell that rows are missing, but not that all are there, because the `text` of an answer can be shorter than the chunk. The Go client and the MCP tools return them too. A table that was stored without them gets them with `make recut`.

### Changed

- Migration 057 adds three columns. It locks `documents` and `chunks` for a moment and gives way to running requests, for up to 15 seconds ([Migration Notes](docs/configuration.md#migration-notes)). An older release runs on the new schema, but its tables get no row numbers. A database login with rights on single columns needs [new grants](docs/grant-catalog.md#pgvector-and-generation-privileges) to store tables and to read the row numbers. Everything else works without them. Before 0.6.0, first upgrade to 0.14.0 or stop the old servers.
- In grants mode, a tenant gets a new place in the ingestion queue only while it holds fewer places than are free, so one tenant alone can fill half of `WORKER_QUEUE_SIZE`. Above that, an upload or a retry gets `503` `queue`. With a single tenant, double the setting to queue as many documents as before. Workers take the next document from the tenant with the fewest running documents. Service mode is unchanged.

### Fixed

- A server that is stopped during a claim gives the document back if PostgreSQL answers within 5 seconds. Before, its lease could stay in the database: the document then waited up to `INGEST_LEASE` and lost one of its attempts. In grants mode, a stop while the tenant is read no longer leaves a lease either.

## [0.14.0] - 2026-12-24

### Added

- The local Compose stack can start its own model server on Linux: `--profile models` adds Ollama 0.40.25, which downloads the two models of the guide once into a volume and publishes no port. `QUARRY_IMAGE` runs a published image without compiling. The deployment guide describes the path from the checkout to a cited answer, and Ollama on the same Linux host listening only on the Docker bridge address. Without the new settings the stack is unchanged.
- `.csv` and `.tsv` files are read as [tables](docs/api.md#csv-and-tsv-files), also by the MCP tool and `quarry-folder`. Every chunk holds whole rows with the name of its column in front of every cell, so a question about a value in a row finds both. A table needs about twice as many chunks and embedding calls as before. Until now the lines were joined into one text and cut between words, and only the first chunk had the names.
- A table that cannot be read without a guess is refused with the new code `invalid_table`, also one with a row of another length than the names, because its cells would stand under wrong names. The message names the line or says what to change. A first line such as `sep=;` names the separator.
- `quarry-folder export` copies a table without its original file as a file, and `import` stores it as a table again.
- Text files in Windows-1252 can be uploaded without a conversion: `encoding=windows-1252` [names their encoding](docs/api.md#text-encoding) for plain text, Markdown, CSV and TSV files. The Go client has it as `FileUpload.Encoding` and the tool `quarry_ingest_file` as `encoding`. The service never guesses an encoding, and without the name nothing changes.
- `text_encoding` in the settings file of `quarry-folder` names the encoding of all text files that are not valid UTF-8. `plan` and `apply` count these files. Update the program on every machine before you add the setting, because an older one refuses the file.
- `quarry-folder export` records the encoding of original files in Windows-1252, and `import` names it to the other service.

### Changed

- The next `quarry-folder apply` also uploads the `.csv` and `.tsv` files of a folder. The program skipped them before. Update the service first: an older one stores them as plain text until the first `apply` after its update. A file that the service refuses is an error of every run, which then ends with 1.
- Stored files of these types stay as they are and are [listed as outdated](docs/api.md#extraction-version). A new cut does not help them: upload them again under a new ID and delete the old document. `file_type` is then `csv`.
- Some `.csv` files that were accepted as plain text are now refused, for example one with an open quote, a row of another length, or names and no row.
- A query parameter named `encoding` on an upload returns 400, like those of the other form fields.

### Fixed

- A deleted document no longer leaves text in a PostgreSQL table that `make reindex` is filling. This could happen when the document was changed or its ID used again at the same time. No search found the text, but a dump that contains it does not restore. When all servers are upgraded and no `make reindex` runs, count and delete such rows with the statements in the backup guide.

## [0.13.0] - 2026-12-24

### Added

- `make recut` now also cuts documents again whose vectors are in Pinecone, with tags or with hosted manifests. They stay in the answers. The new vectors are written next to the current ones, PostgreSQL changes over once the index shows all of them, and the earlier ones are deleted. The guide names the requests, the storage and the limits.
- The report of `make recut` counts documents in Pinecone from before checkpointed deletion as `untagged` and lists them. They cannot be cut again: activate checkpointed deletion, then replace them with new uploads.
- With Pinecone, `make recut` with `-apply` needs `INDEX_VISIBILITY_TIMEOUT` above `0`, and in `sample` mode it refuses documents of more than 10,000 chunks. Documents that another run exchanges, or one that was killed less than `PINECONE_TIMEOUT` and 30 seconds ago, are counted as `busy` and cost nothing.
- `make reindex` says when an interrupted new cut blocks it, and that `make recut` with `-apply` finishes it.
- `INGEST_OUTAGE_LIMIT` (default `24h`, 0s to 168h) sets how long after its acceptance a document waits for a server that is away without using up its attempts. `0` counts every attempt, as before.
- The gauge `quarry_ingest_paused_servers` and the alert `QuarryIngestionPaused` in the guide show that documents wait for a server. `quarry_ingest_jobs_total` counts attempts that found a server away with the result `postponed`.

### Changed

- `INGEST_MAX_ATTEMPTS` no longer counts attempts that ended because a server was away, so documents can stay `processing` for up to 24 hours. This includes a wrong address of the embedding server: the log names the error at once, but the document does not fail after 80 seconds any more. An attempt still counts when the server answers other requests. Set `INGEST_OUTAGE_LIMIT=0` to keep the old meaning.
- While documents wait for a server, the log has one line for the whole queue every 10 seconds at most, instead of one line for each attempt. After an answer 503, the line `embedding provider limits the rate` appears every 10 seconds at most.

### Fixed

- `make reconcile` no longer skips a completed document for ever when a change of its vectors in Pinecone was interrupted. Once the claim of that change has ended, it selects vectors that were written and never published. With `-apply` it also retires revisions that are still `writing` one hour after they were recorded, and removes their vectors.
- Accepted documents wait while the embedding server, the vector store or Textract is away, and continue when it is back. Before, all documents in the queue failed after about 80 seconds and had to be sent again.
- A Pinecone write or delete that ended at its time limit without having found a connection counts as not sent. Before, its result was stored as unknown, and a document without tagged vectors could then no longer be published under its ID.

## [0.12.1] - 2026-12-24

### Added

- Traces can be sent to Langfuse with the existing OTLP settings, and the deployment guide describes the setup, what appears in Langfuse and what the service sends. Model spans also carry the current OpenTelemetry names: `gen_ai.request.stream`, and with content capture on `gen_ai.input.messages`, `gen_ai.output.messages` and `gen_ai.system_instructions`, next to the older names. With capture off, no text of a question, excerpt or answer is sent.

### Fixed

- With `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT` off, the error text of a failed span no longer contains the message of an AWS service, which can quote the request, or text of a document that could not be read. Only installations that export traces were affected.
- A deletion during `make recut` can no longer end in a deadlock. With PostgreSQL vectors, a change of the document at the moment when its new cut began could cost the command its lock. PostgreSQL then ended the command with an error, or the deletion answered `500` and the document stayed. The command now needs two connections, and with `-apply` it refuses `pool_max_conns=1`.
- A query no longer answers as if a document did not exist when `make recut` exchanged its chunks, or a new upload replaced it, between a search and the check of its hits. It ends with `503` `evidence_changed` and can be sent again, also in grants mode and with `KEYWORD_SEARCH=on`. Until now the query noticed the change only if it had already used the document.
- With `KEYWORD_SEARCH=on`, a database login with rights on single columns of `documents` got no hits from the search for words, because the search asked for every column. It now asks only for those that it needs.
- With `KEYWORD_SEARCH=on` and `ROUTING_POLICY=evidence`, a query in automatic mode listed a passage twice when both its vector and its words matched. The passage took two of the `max_chunks` places and did not get the better rank that both matches earn. It is now listed once, with `"matched_by": ["vector", "words"]`.

## [0.12.0] - 2026-12-24

### Added

- `KEYWORD_SEARCH=on` lets a query also search for the words of the question, so that codes, names and numbers are found that a vector does not tell apart. Both lists of hits are joined, and `matched_by` in each chunk names the searches that found it. It is `off` by default, needs PostgreSQL vectors and does not work in grants mode. After turning it on, run `make words ARGS="-apply"` once for the stored chunks; until then the vectors answer alone.
- `make words` stores the words of all chunks with their weights in a table next to the vectors, checks that none is missing, and removes the table again. It works while the service runs. With `KEYWORD_SEARCH=on`, new documents and `make reindex` store their words themselves.
- `quarry_word_search_total{status}` counts searches for the words of chunks by their outcome.
- `GET /documents/{doc_id}/text` returns the whole stored text of a completed document, and the Go client reads it with `DocumentText`. The route is off unless `DOCUMENT_TEXT_DOWNLOAD=true` is set, because with it a service token can read all text, also where no original files are kept. Grants mode always refuses it, and no MCP tool uses it.
- `quarry-folder export` copies a collection into a folder: the original files, or the stored text of documents without one, and a list with their IDs, true names, types, metadata and digests. `quarry-folder import` stores such a folder in another installation under the same IDs. Both continue after a stop and send nothing twice. Documents without an original file need `DOCUMENT_TEXT_DOWNLOAD=true` at the source. The target embeds the documents again. Vectors, grants and grants mode are not covered.

### Fixed

- The Go client keeps a line break in the name of an uploaded file, which arrived as `%0A` before, and can send names with other control characters.

## [0.11.1] - 2026-12-24

### Documentation

- The configuration guide says when `SYNTHESIS_CONTEXT_TOKENS=4000` helps, what it costs in tokens and time, and that the model then needs a context window of 8,192 tokens. The default stays at 2,400.
- The deployment guide gives larger prompt sizes for the default limit: 2,500 to 3,700 input tokens, with dense tables up to 4,400. A window of 4,096 tokens, which Ollama takes below 24 GiB of GPU memory, has little to spare.

### Fixed

- `quarry-folder` now uploads HTML pages (`.html` and `.htm`, in any case), which the service has taken since 0.10.0 but the program skipped as an unsupported type. The next `apply` sends all pages of a folder, also a scheduled one; `plan` lists them first. Pages that you uploaded by hand stay beside them, so delete those. The program, `quarry-mcp` and the service read their extensions from one list.
- Before it deletes the stored copy of a file, `quarry-folder` now also compares the content of the file, so a replacement with the same size and time (a copy that keeps the time, a sync tool, a restore) is no longer taken for the old file.

## [0.11.0] - 2026-12-24

### Documentation

- The deployment guide now says which searches use a number set with `ALTER DATABASE <name> SET hnsw.ef_search`. In `AUTHZ_MODE=grants`, leave it unset: the default of 1,000 chunks does not apply there. If PostgreSQL takes the vector index for such a search, it starts with 40 chunks or with the number set in the database. Searches with metadata conditions never use that number.

### Added

- `make recut` cuts stored documents again with the current chunk settings, from the text in PostgreSQL. No original file, new upload or OCR is needed. Documents stay in the answers and keep their IDs and metadata. Without `-apply` it reports the documents and embedding calls that a run would need.
- The command needs PostgreSQL vectors and refuses Pinecone. A restricted database login needs one more grant for it: `SELECT` on the column `state` of `vector_generations`. The grants guide contains it.
- `make recut` takes a document off the `outdated_extraction` list when only the splitting of its type has changed since its text was read. If its chunks stay the same, this needs no embedding call. Text files stored since 0.6.0 no longer need a new upload for this, unless their text has damaged letters (`�`). The report counts documents that still have to be uploaded again as `text_outdated`.
- `make recut ARGS="-outdated"` cuts only the documents that `outdated_extraction=true` lists. The deployment guide says when to cut a document again and when to upload it again.
- PowerPoint files (`.pptx`) can be uploaded over HTTP, with the Go client, through MCP and with `quarry-folder`. Quarry reads titles, text, tables, list numbers, equations and **speaker notes, which become searchable**. Hidden slides, footers, comments and pictures are left out. The new file type `pptx` has its own extraction version. Upload presentations only after the last old replica has stopped.
- Hits in PowerPoint files name their slides in `pages`, also after the vectors are rebuilt. A hidden slide keeps its number. Whole slides share a chunk up to about 200 tokens, without overlap, and only a slide above the chunk size is cut. In 37 published presentations this gave 2.3 times as many vectors as the usual cutting.
- Charts in PowerPoint files are read as titles, series and one row for each category, and SmartArt as the text of its shapes. The chart types of Office 2016 are not read.

### Changed

- `updated_at` of a document also changes when it is cut again. `chunk_index` in a saved answer can then name another passage.
- Text files that a release up to 0.9.2 stored with damaged letters (`�`) are now in the list of outdated documents, also those of 0.7.0 to 0.9.2, which were not. Cutting them again does not help: convert the file to UTF-8, upload it as a new document and delete the damaged one.
- The rules of all file types have a new number: `text` (with HTML, Markdown and text sent as JSON), `pdf`, `docx` and `doc`. After the update `outdated_extraction=true` therefore lists every completed document. Only the splitting changed, and answers go on as before. A document without the marks and the markup named under "Fixed" gains nothing from a new cut, except that it leaves the list.
- With PostgreSQL vectors, `make recut ARGS="-outdated"` reports what a new cut needs, and makes it with `-apply` and the options that this requires. A document whose chunks stay the same needs no embedding call. An HTML page usually needs one, and text with the marks below needs most of its chunks embedded again. With Pinecone, a document needs a new upload. The deployment guide says which documents need one with PostgreSQL too.
- An Office file that is neither Word nor PowerPoint, such as an `.xlsx` workbook, now returns 415 `unsupported_type` instead of 422 `unparseable`.

### Fixed

- The doctype line and the XML declaration of an HTML page are no longer part of the text of its first chunk, and neither are the marks `<![if ...]>` and `<![endif]>` of pages saved by Word.
- The last option of a list and the text field behind it no longer become one word in the text of an HTML page.
- Chunks end with a sentence also in text whose sentences end with `।`, `؟`, `۔`, `።`, `။`, `។` and the other marks that Unicode counts as sentence ends, and with `？` and `！` between Chinese or Japanese characters. Numbers of lists and verses and Urdu initials stay with their text. Text without these marks keeps its chunks.
- A chunk of Chinese or Japanese text no longer starts with the bracket or quotation mark that closes the sentence before it, and no longer ends between such a mark and the particle behind it.
- An excerpt that has to be cut without a sentence or space no longer ends inside a Thai, Tibetan or Hindi syllable.

## [0.10.1] - 2026-12-24

### Documentation

- The deployment guide lists the eight metadata fields that Quarry filters by in Pinecone, `doc_id`, `doc_type`, `collection`, `tenant_id`, `document_revision`, `vector_attempt`, `revision_id` and `document_incarnation`. For each it says which searches, cleanups and checks need it as filterable on an index with selective metadata indexing, and what happens without it. A test holds the table to the fields that requests send.

### Changed

- A search without a filter now takes more processor time and, with more than 10,000 chunks, reads up to ten times more of the vector index. With 100,000 chunks and eight at once, 170 to 370 per second were possible instead of about 1,000. The index takes about 800 MB for 100,000 chunks with 1,024 dimensions. If it does not fit into the memory of the database and the disk is slow, such a search can take seconds.
- `ALTER DATABASE <name> SET hnsw.ef_search = 100` lowers the number, before or after the update. As the owner of the database, run `SELECT '[1]'::vector` first in the same session. Then restart the service. Every value except 40 counts, and a lower one misses more chunks.
- New vector tables get a vector index with `ef_construction = 128` instead of 64, so that searches miss fewer near chunks. Storing a chunk with 1,024 dimensions takes 0.6 to 1 ms longer, and searches take as long as before. An existing index stays valid and keeps its number. The deployment guide shows how to build it again.
- Quarry is tested with pgvector 1.0.0 and 0.8.7, with the same hits. The local Compose file and the test databases use `1.0.0-pg16-bookworm`. An existing volume works with it without a step by hand. The other 1.0 images are built on Debian 13: with an existing volume PostgreSQL then warns until the indexes on text are rebuilt, as the deployment guide describes. pgvector 1.0 does not support PostgreSQL 14.
- The list of parts in a Word package is read up to 1 MiB, enough for about 14,000 parts. A `.docx` file with a longer list returns 415 `unsupported_type`.

### Fixed

- With PostgreSQL vectors, a search without a filter now compares the question with every chunk in a store of up to 10,000 and misses none. With 10,000 chunks that takes about 20 ms, and eight at once reach about 240 searches per second.
- In a larger store, such a search now looks at 1,000 chunks in the vector index instead of 40, and PostgreSQL can no longer leave the index for it. In a store of 100,000 chunks it finds about 99 instead of 80 to 85 percent of the ten nearest. The same holds for a collection or type that covers almost the whole store. No migration is needed, and searches in grants mode do not change.
- In a store with separate subjects, a question that fits none of them could miss all near chunks of one, because the vector index has few links between them. The search now notices most such gaps with a sample of 600 chunks and then compares every chunk. In a generated store with four subjects it finds 99 instead of 85 percent of the ten nearest for such questions. Single chunks, and rarely a small group, can still be missing.

## [0.10.0] - 2026-12-24

### Added

- New program `quarry-folder` for a folder whose files are documents in Quarry. `quarry-folder init` prepares a folder for a collection of its own, and `quarry-folder plan` shows which files are new, changed, moved or removed. Neither changes a document. It does not work with `AUTHZ_MODE=grants`.
- `quarry-folder apply` uploads the new, changed and moved files of a folder, waits until they are processed and then deletes the versions that they replace. An old version stays while the new one is not completed. Documents of removed files stay and are listed. It can be repeated after a stop and run by a scheduler. The new guide "Folder Synchronization" describes the program.
- `quarry-folder apply --delete-up-to N` deletes the documents of files that were removed from the folder. If more than N documents would be deleted, if a part of the folder cannot be read, or if files disappear during the run, none is deleted. Without the option they stay and are listed.
- `quarry-folder` keeps the metadata of a folder in step. After a change in the settings file, `apply` changes the stored documents without uploading the files again. It removes only fields that it wrote itself. This needs version 0.9.0 of the service or later.
- Every release has archives of `quarry-folder` for Linux, macOS and Windows, each for `amd64` and `arm64`, with checksums and provenance like those of `quarry-mcp`.
- `POST /documents/search` finds the completed documents whose metadata satisfies the conditions of `filter_metadata`, and counts them exactly, without a model. The answer also says how many documents do not have the field, and how many matching ones are not completed. The Go client has `FindDocuments`, and the MCP tool `quarry_list_documents` accepts `filter_metadata`. Grants mode refuses the search.
- HTML pages are a named upload format. Upload `.html` and `.htm` files over HTTP, with the Go client and with `quarry_ingest_file`, which now accepts both endings. The file type of a page stays `text`, so no stored document counts as outdated. A PDF or Word file with one of these endings now gets 415 `type_mismatch`; before, it was read by its content. The API reference says what a page keeps and leaves out.
- A page that declares windows-1252 or ISO 8859-1 in its first 1,024 bytes is decoded with it, and keeps its accented letters. A page that declares another encoding and is not UTF-8 gets 415 with the name of that encoding.
- The chunk size, the overlap, the OCR provider, the Word settings, `EXTRACTION_CHUNK_VERSION` and `EMBEDDING_INPUT_PROFILE` can change after a reindex or an attestation. They act on new uploads, and stored documents keep their chunks. The server logs the recorded and its own values once at each start.
- The report of `make reindex ARGS="-verify"` shows how many matched queries could have shown a wrong index (`conclusive_queries`) and the recall that every index reaches with them (`lowest_possible_recall`). A warning on stderr says when that recall already meets `-min-recall`.

### Changed

- When another provider, model, revision or vector length than the recorded one stops the start, the message names exactly the settings that differ, with both values. In grants mode it names only the settings.
- A restricted database login needs one new grant before a server can run with other text settings than the recorded ones: `SELECT` on the columns `name` and `profile` of `vector_generations`. The grants guide contains it. Without it, the recorded settings work as before.
- Servers of earlier releases still start only with the recorded text settings. Upgrade all servers before you change one of these settings.
- `make reindex` accepts other text settings than those of the live index, for example another chunk size. It copies or computes the vectors of the stored chunks as before. Until now it refused with `re-extraction needs the original files`.
- A chunk, OCR or Word setting can change while a new index is being staged. The index keeps the text settings that were configured when it was registered, and the profile file can stay as it is.
- After a way back to the old index, its own vectors are reused even if it was recorded with other text settings.
- For an index that is already registered, inventory shows its recorded profile instead of the one in the file.
- Migration 056 builds an index on `documents`. Writes to documents wait meanwhile, and reads do not: 4 seconds with 300,000 documents. For a large table, build the index before the upgrade; the Migration Notes have the statement. An older release can run beside this one and still starts on the migrated database, but it does not search for other copies. The published database roles need no new privilege.

### Fixed

- `-verify` no longer passes when the documents of every matched query hold at most `-top-k` chunks, because every index reaches a recall of 1 then. The error names a value of `-scope-documents` or `-top-k` that helps. `-accept-unproven-recall` accepts the result as it is, for example for a store with a single chunk.
- `-verify` fails if the new and the live index record the same embedding model but hold different vectors for a sampled chunk. This shows a provider that changed the model under its name.
- After the deletion of a matched document, an upload of the same content without an ID returns another stored copy. Before, a document that was replaced by a copy with a new `document_id` was no longer found, and the next upload stored the content a second time. Copies that are still processing, other OCR readings of the same PDF and copies from earlier releases are found as well.
- A text or Markdown file with a byte that is not valid UTF-8 is refused with 415 at any position, before anything is stored. Before, only the first 8 KiB were checked, and each wrong letter after that was stored and cited as `�`. The message names the position of the first wrong byte. Convert the file, for example with `iconv`, and upload it again. The API reference shows a query that lists documents stored with such letters.
- Sending a file again that was stored with damaged letters now gets 415, and the stored document stays. Upload the converted file as a new document, then delete the damaged one.

## [0.9.2] - 2026-12-24

### Fixed

- Over HTTP/1.1, clients keep one idle connection for each call that runs at once, where most kept two. This covers the Go client (up to 32), the OpenAI-compatible providers, the citation verifier and the Pinecone HTTP data plane. The Go client with 32 callers opens 32 to 52 connections for 1,000 requests, where it opened about 450. It closes idle connections after 50 seconds, and its new method `CloseIdleConnections` closes them at once.

## [0.9.1] - 2026-12-23

### Changed

- Reading a document stays quick on a busy service in grants mode too. With PostgreSQL vectors, searches with grants now share the half of the pooled connections that long searches have, and further ones wait without a connection.

### Fixed

- With PostgreSQL vectors and without grants mode, a search limited by `collection` or `filter_doc_type` now compares the question with every matching chunk, up to 250,000, and misses none. Before, it could miss most of the nearest chunks when the question was about another subject than the collection, without a sign in the answer.
- These searches take longer the more chunks match. With 1,024 dimensions on ten cores, one search over 15,000 chunks took about 50 ms, and one over 100,000 about 270 ms. With eight at once, 15 searches per second over 100,000 chunks were possible, where the vector index had reached about 1,400. The default route searches twice for a question.
- If a collection or type holds at least 95 percent of all chunks, and at most 50,000 lie outside it, the search uses the vector index as before and can miss hits like a search without a filter.
- A search by `filter_doc_type` alone costs more than one by collection, because no index covers the type. In a store of 260,000 chunks, a type of 20,000 chunks took 197 ms and a collection of that size 36 ms. A positive `PGVECTOR_EXACT_SCOPE_MAX` adds an index for it: 32 ms.
- The limit of `PGVECTOR_EXACT_SCOPE_MAX` now applies only in grants mode. Without grants, the rules above decide.
- With PostgreSQL vectors, a search no longer gets slower after the first five on a database connection. PostgreSQL could then reuse a plan that converted the question again for every chunk. In grants mode this happened at the default settings: with 14,454 readable chunks, a search took about 650 instead of 50 ms. The hits were right. The slowdown was measured with 0.8.0, and for a collection also with 0.6.3.
- Without grants mode, it affected collections and types only with `PGVECTOR_EXACT_SCOPE_MAX` above 0.
- Without grants mode, a search by a collection or type on nearly the whole store first counts chunks. In a store of 1,000,000 chunks this took about 1 s for a type. Such searches use the half of the pooled connections that long searches share.

## [0.9.0] - 2026-12-23

### Added

- `EMBEDDING_MODEL_CHECK` (default `true`) compares the embedding model with the stored vectors when the server starts. It embeds up to five stored chunks again, so their text goes to your embedding provider at each start. An empty store and offline mode need no request. `false` turns the check off.
- The server warns at the start when the store holds vectors of two embedding models, when another version of the model wrote them, or when the check has no result within ten seconds. In the last case it starts and tries again every 30 seconds.
- **Change metadata of stored documents**: `PATCH /documents/{doc_id}` sets and removes metadata fields without a new upload. Other fields, the text and the vectors stay as they are, and filtered queries use the new values at once. Changes to different fields at the same time do not lose each other. `doc_type` and `source_file` cannot be changed, and `AUTHZ_MODE=grants` refuses the request.
- `make reindex ARGS="-verify"` can check a new embedding model without a file of prepared vectors. Pass `-max-embed-calls` with at least the value of `-sample-size`. The text of the sampled chunks then goes to your embedding provider, and one configuration is enough for the whole change of the model.
- The reindex inventory shows the declared chunk size, the largest stored chunk and how many chunks are larger than declared (`chunk_sizes`). A line on stderr reminds you that a reindex does not cut documents again.
- The Go client has `UpdateDocument`, which changes the metadata of a stored document: fields to set, names to remove and an optional incarnation. It returns the stored metadata and never repeats a request. A `json.Number` keeps every digit, and `WithExactMetadataNumbers` does the same for the answer. A service from before the route answers `405`.
- The MCP server has a `quarry_update_document` tool with the same inputs, over standard input and over HTTP. Read-only mode leaves it out. Its description tells a model to use it only when the user asks for the change, that it overwrites the fields it names without keeping old values, and that `doc_type` and `source_file` cannot be changed.

### Changed

- The server no longer starts when another embedding model wrote the stored vectors, even with the same vector length. If the start is refused after the upgrade, searches were already unreliable. Configure the model that wrote the vectors, or reindex. `EMBEDDING_MODEL_CHECK=false` starts the server anyway, but new documents then get vectors of the configured model next to the old ones. Remove the setting after the reindex.
- When the settings differ from a recorded embedding profile, the refusal now lists the settings that the profile covers instead of two hashes. The text is the same in grants mode.
- With `-max-embed-calls`, `-verify` fails if a sampled chunk was staged with another embedding model than the configured one, even if `-min-recall` is low.
- `-verify -apply` for another or an unknown embedding model needs `-max-embed-calls` or `-query-fixtures`. Without both, it now stops before it withdraws an earlier approval.
- `-verify` no longer ignores `-max-embed-calls`. It refuses a value above 0 and below `-sample-size`, and a value together with `-query-fixtures`.
- Reading a document stays quick on a busy service. A replica now divides its pooled PostgreSQL connections between long searches and filters, metadata changes and the acceptance of documents, and work beyond its part waits without a connection. With the default pool of 16, these are 8, 4 and 2 connections.

## [0.8.0] - 2026-12-23

### Documentation

- The deployment guide describes how to move the files to another bucket: a copy while the service runs, a short pause of uploads and deletions, a second copy that makes both buckets equal, and the switch of `S3_BUCKET`.
- The restore guide asks for the file download only when the service has a bucket.
- The guide for stored documents says that a new `CHUNK_TOKEN_SIZE` or `CHUNK_OVERLAP` applies only to new uploads.

### Added

- `POST /query` accepts `filter_metadata`, a list of 1 to 8 conditions on the metadata stored with each document, such as `{"key": "year", "op": "gte", "value": 2024}`. The operators are `eq`, `in`, `gte` and `lte`. Only documents that satisfy every condition are searched. No migration and no new ingestion is needed.
- With `filter_metadata`, the answer has `filter_matched`. It is `false` when no document in scope satisfies the conditions, for example because of a misspelled key. Nothing is embedded or searched then.
- With PostgreSQL vectors, a search with `filter_metadata` compares the question with every matching chunk up to 250,000 chunks and misses none. Above that it uses the vector index, and hits can be missing without a sign in the answer. `PGVECTOR_EXACT_SCOPE_MAX` does not change this limit.
- `AUTHZ_MODE=grants` answers 400 to `filter_metadata`. The filter only narrows a query: it is not access control and does not replace `allowed_document_ids`.
- `filter_metadata` also works with Pinecone and in offline mode. The service finds the matching documents in PostgreSQL and searches only those. No vector is written again. Speed and cost at Pinecone were not measured, because no account was available.
- With Pinecone or in offline mode, `filter_metadata` can match at most `MAX_ALLOWED_DOCUMENT_IDS` documents. If more match, `POST /query` answers 422 `scope_too_large` before anything is embedded; add a condition or a collection.
- The Go client can limit a query to documents by their stored metadata: set `FilterMetadata` on a `QueryRequest`. `FilterMatched` on the answer, or on the context event of a stream, tells whether any document satisfied the conditions. An older service refuses the field with a validation error.
- The `quarry_query` tool of the MCP server, over standard input and over HTTP, takes an optional `filter_metadata` list and returns `filter_matched`. Its description tells a model that a condition on an unknown key matches nothing, and that the filter is not an access restriction.
- `GET /documents/{id}` shows an `ingestion` object while a document is `processing`: `attempt`, `max_attempts` and, while it waits, `next_attempt_at`. A time in the past means that the document waits for a free worker. It holds no error text, also in grants mode. The Go client returns it in `DocumentSummary.Ingestion`, and `quarry_get_document` shows it. Listings do not. A client that refuses unknown response fields must accept it before the upgrade.

### Fixed

- With `SYNTHESIS_INPUT_PROFILE=strict` and an OpenAI model, a request that is too long for the model is shortened 2 to 15 times faster. Before, this took 0.2 to 1 second of processor time in measurements with the largest `SYNTHESIS_CONTEXT_TOKENS`, and that time counts toward `SYNTHESIS_TIMEOUT`. The chosen excerpts and the token counts are the same.
- With PostgreSQL vectors and without grants mode, a search limited by `allowed_document_ids` is now exact up to 250,000 matching chunks. Before, the limit was 10,000, and just above it the search could miss more than half of the hits when the documents were about other subjects than the question.
- Above 250,000 matching chunks, such a search ranks 5,000 candidates from the vector index again. It can still miss hits there. `PGVECTOR_EXACT_SCOPE_MAX` no longer changes these limits.
- An exact search takes longer the more chunks match. With 1,024 dimensions and all vectors in memory, 95 percent of the searches over 250,000 matching chunks took up to 0.7 seconds. If the vectors do not fit into memory, it takes several seconds.

## [0.7.2] - 2026-12-23

### Fixed

- With PostgreSQL vectors and without grants mode, the same question with the same `allowed_document_ids` is searched the same way on every call. Before, the first five searches of a connection could miss hits, and later ones took up to two seconds for very long lists.
- Such a search is exact up to 10,000 listed chunks, and slowest there: about 70 to 190 ms, against 20 to 30 ms for the fastest searches before. Longer lists stay approximate. They found 97 to 100 percent of the hits with one chunk per document, but as few as 77 percent with 100 chunks per document. A higher `PGVECTOR_EXACT_SCOPE_MAX` raises the limit.
- `quarry_pgvector_search_total` counts these searches as `exact` up to the limit, also with `PGVECTOR_EXACT_SCOPE_MAX=0`. Before, they were `hnsw`, with `partial` when they found fewer hits than requested.
- In grants mode with PostgreSQL vectors, a question with a long `allowed_document_ids` list is answered faster. One search of 6,000 documents with one passage each took 4 to 5 seconds and now takes about 0.1 on the same data. Access does not change. The hits can only differ among passages that are equally near.

## [0.7.1] - 2026-12-23

### Changed

- `quarry_model_calls_total` has the results `throttled` (rate limit or overload) and `rejected` (the provider refused the request itself), for every purpose and provider. `result="failed"` counts fewer calls than before: queries that sum all results are unchanged, but an alert on `failed` alone no longer sees throttled or rejected calls.
- `quarry_rerank_total` has a `cause` label, empty for `reranked`, and each series starts at zero when reranking is configured. A query on `result="fallback"` still matches; a rate of it without `sum` now returns one series for each cause.
- Streamed answers need far less memory and database work, and a fast model finishes sooner. Text that arrives less than 50 ms after the last `delta` event is joined into the next one, so events are fewer and longer. The first text still goes out at once, and the evidence check still precedes every event.

### Fixed

- An embedding of the wrong length now fails with `got 3 dimensions, want 1024`, naming the configured and the received length, in place of `unexpected dimensions or response cardinality`. The status stays 500, because the setting is wrong, and ingestion keeps its retries.
- An OpenAI-compatible server that reports a rate limit or an overloaded model in an error object inside a 200 chat answer, complete or streamed, now gets `upstream_throttled` (503, or an error event) like status 429, not `model_failed`. The code of the object decides, also as the number 429 or 503, and the type only without a code. Spent credit stays `model_failed`. No text of the provider reaches a message.
- When an answer ends without text because the model refused or the provider filtered it, the log now names that, beside the output limit, for OpenAI-compatible servers and for Bedrock content filters and guardrails. The status stays `502` `synthesis`.
- The warning of a reranking that kept the vector order now carries a `cause`: `status`, `invalid_response`, `incomplete`, `timeout`, `network` or `other`, also when identifiers are redacted.
- `SYNTHESIS_CONTEXT_TOKENS` counts each Chinese, Japanese, Korean, Thai, Lao, Khmer, Burmese and Tibetan character as one token, not a quarter. Questions about such texts get fewer excerpts, whose size is much closer to the budget, and `context_tokens` is higher. A model can still count more. Other text is counted as before.
- The `overlap` of a citation treats full-width letters and digits, and half-width kana, like the normal ones, so an answer with `30` for `３０` in the excerpt is no longer marked as unverified for that reason.
- A query whose documents change while it runs now answers `503` with `Retry-After: 1` and the error code `evidence_changed`, instead of `500`. Send the query again, a few times at most. A stream ends with the same code. The server logs it at `INFO`, and the query metric has the outcome `evidence_changed`. In grants mode most of these changes still answer `403`.
- A failed request to a model server (chat, embeddings or reranker) now ends its log line with the cause: `connection refused`, `host name lookup failed`, `TLS failure`, `timed out`, `connection closed by the server` or `network error`. Before, all read `openai: HTTP request failed`. No host, port or address is added. In grants mode the line keeps only the category of the error.
- Every start writes one `WARN` line that begins with `database schema is newer than this server`, with `newest_applied_migration` and `newest_known_migration`, when the database was migrated by a newer release. The start goes on as before.
- While the database cannot be reached, the ingestion workers write the first `claim ingestion job` error at once, then at most one line every 10 seconds for the whole server with the number of lines left out, and one line when a claim works. Before, each worker wrote one every second.
- The fatal line for an unreachable database at the start reads `startup: postgres: ping: connection refused`. It repeated `postgres:` before.
- The trace attribute `gen_ai.response.finish_reasons` holds a finish reason that is documented for the model servers, and `other` for any other text, also when identifiers are redacted.
- The configuration guide has an alert rule for a model server that is away, and the API guide says that the probes do not call model servers.
- With vectors in PostgreSQL, a delete now reserves the document before it removes the original file, as with Pinecone. Before, a database error between the two steps could leave a document without its file.
- With vectors in PostgreSQL, two simultaneous deletes of the same document no longer end with 500. The second one gets 503 `busy` with `Retry-After: 5`.
- With vectors in PostgreSQL, a delete that was cut short, because the server stopped or the bucket did not answer, is finished by the next delete of that document or the next server start. Until then, an upload with that document ID is refused with 409, and the same content without an ID is stored as a new document.

## [0.7.0] - 2026-12-23

### Added

- MCP clients that cannot start a local process can use the tools over HTTP. `MCP_HTTP_ENABLED=true` serves them at `/mcp` on a separate listener, `127.0.0.1:8082` by default. Every request carries the credentials of its caller and passes the checks of the API. The guide describes the setup with a TLS proxy, the risks and when `quarry-mcp` is the better choice. Without the setting, the service opens no additional port.
- `MCP_HTTP_ADDR`, `MCP_HTTP_ALLOWED_ORIGINS`, `MCP_HTTP_CONCURRENCY` and `MCP_HTTP_READ_ONLY` set the address, the allowed browser origins, the number of concurrent requests and a read-only mode. A wrong value stops the start with a message that says what the setting accepts. An address beyond this machine has to be written out and logs a warning, because the service has no TLS.
- `MCP_HTTP_OAUTH_DISCOVERY` lets MCP clients find the authorization server of a service in grants mode and renew their tokens themselves. It is off by default and needs an `AUTHZ_AUDIENCE` that is the public HTTPS address of the MCP endpoint. `X-Service-Token` is still required. See [Authorization discovery](docs/mcp.md#authorization-discovery).

## [0.6.3] - 2026-12-23

### Documentation

- The backup and deployment guides cover the local Compose stack: backup and restore with `docker compose exec` into a new stack, a check that works in offline mode, upgrade to a release by checking out its tag, and the way back. They also state that the database keeps the password that was set last.
- The deployment guide changes the password of the local database with the `\password` command of `psql`, which asks for the new value twice and does not show it.

### Fixed

- `unmatched_numbers` no longer lists a number that the cited excerpt writes as an English or Spanish number word: `seven years` contains 7, `treinta y cinco días` 35, and `two million` both `2,000,000` and `2 million`. All words of a number belong together, so `seven hundred` contains neither 7 nor 100. A lone `one` or `un`, ordinals, fractions and `dozen` do not count. `verified`, `support` and `overlap` do not change.
- Equations of Word files keep their meaning: a numerator, denominator, root, script or limit with more than one term gets parentheses. One plus two, over three, reads `(1+2)/3` instead of `1+2/3`, and the quadratic formula `x=(-b±√(b^2-4ac))/(2a)`. So does a fraction after a division sign: `6÷(1/2)`. Parts with one term stay as they were, such as `1/2`, `10^-6` and `H_2O`.
- A space in equations of Word files separates a power, a fraction, a root, a subscript, a function or a limit from text that would continue it. `x^k a` no longer reads `x^ka`, `1/a b` no longer reads `1/ab`, `1/2 √3` no longer reads `1/2√3`, `sin x dx` no longer reads `sin xdx`, and `10^6 cells` no longer reads `10^6cells`. `H_2O` has no space.
- A root with a degree in a Word file reads `√_3 27` instead of `3√27`, which is also three times the square root of 27. A degree, a limit or a phantom that Word hides is left out.
- Primes and degree signs that are superscripts in equations of Word files read `f′(x)` and `20°C` instead of `f^′(x)` and `20^°C`.
- The rules for files of the type `docx` have a new number. Stored DOCX documents therefore count as outdated, also those without an equation, whose text does not change; `outdated_extraction=true` lists them. Ingest a document again to apply the new rules to it.
- HTML pages lose hidden text that is certainly no content: `template`, `noscript` without a heading, and hidden elements that are or stand in navigation, menus, dialogs, search, status messages or form controls. Hidden means a closed `dialog`, `hidden`, or an inline `display:none` or `visibility:hidden`. All other hidden text stays, such as tabs, answers and tooltips, because a reader can often open it.
- Items of ordered HTML lists keep their number, as in `3. Text`, with `start`, `value`, `reversed`, letters and Roman numerals. An item that already starts with its number does not get it twice.
- Fractions, powers, subscripts, roots and matrices in MathML no longer run together into another number: one half reads `1/2` instead of `12`. A part gets parentheses when the line would otherwise mean something else, as in `(1+2)/3`, and a space before a term that would join it, as in `x^k a`.
- An empty cell in a tab-separated table of a text file reads `|` when a cell with text follows in its line, so later values do not seem to stand in the column before. Word and PDF files do not change.
- The rules for files of the type `text`, which includes HTML and Markdown, have a new number. Stored documents of this type therefore count as outdated, also those whose text would not change. Ingest a document again to apply the new rules to it.
- A table tag that breaks over two lines, such as `<TH` followed by a line that starts with `>`, is removed from a Markdown or text file with HTML in a quote also when an empty table cell stands before it. Before, the tag stayed in the stored text in that case. No word of the text was lost.
- Equations of Word files write a ring in a superscript, the degree sign of LaTeX, like a degree sign: `90∘` instead of `90^∘`. A space stands before a limit: `2 lim n→∞` instead of `2lim n→∞`.

## [0.6.2] - 2026-12-23

### Documentation

- The grants guide explains when a `subject_auth` audit row has a tenant and principal ID, and how to find the user of a row with the reason `principal_missing_or_disabled`: the calling service logs the `X-Request-ID` of the answer. A request without a valid service token has a line in the server log and no audit row. The behavior does not change.
- The API reference says how to exclude a document from a query reliably: list the documents that may be used in `allowed_document_ids`. A phrase such as "not the Heron manual" is recognized only in some forms, and explicit `local` ignores it.

### Changed

- `POST /ingest`, `POST /query` and `POST /evaluation/fixtures` refuse a JSON string or field name that is not UTF-8 with 400 and the name of the field. The damaged characters were replaced with `U+FFFD`, stored and cited. The JSON `metadata` of an upload follows the same rule. Send the body in UTF-8. An escaped surrogate without its pair, such as `\ud83d` from a text that was cut inside an emoji, is still accepted and becomes `U+FFFD`.
- A JSON request with a query parameter that has the exact name of a body field, such as `/ingest?document_id=` or `/query?max_chunks=1`, returns 400 with `<field> must be sent in the JSON body`, also when its value is empty or the body has the field too. It was ignored, so the document got another ID and the query used the default. Other query parameters are still ignored.

### Fixed

- In grants mode, the server logs one `ERROR` line when the trust key file is refused, with its path, the failed check and, for an expired file, the time. An `INFO` line follows when the file is good again. Each replica writes at most one of these lines in a minute. Before, every request failed with `503` and the log named no cause.
- The security audit table records why a delegated token was refused, for example `wrong_audience`, `untrusted_signature` or `not_yet_valid`. The answer to the caller stays the same. Before, each row had the reason `invalid_or_expired_token`, which only older rows and replicas of an older version still use, so change searches and alerts for it. No migration is needed.
- A refused grant import names the group and number of the first wrong entry and what it has to match. An old `expected_revision` is shown with the current revision, and a JSON error with its line and column. If another role can create objects in the catalog schema, the import and the cutover show the SQL commands that correct it.
- When the server does not start because the stored vectors have another size, the message names `EMBEDDING_DIMENSIONS` and both sizes, also in grants mode.
- A query with `document_set_id` on a server without document sets still gets `400` `validation`, and the message now says that document sets are disabled there.
- When `make cleanup` fails, its log line names the requested action, for example `activate checkpointed deletion`, instead of always `delete documents`.
- The grant catalog guide shows how to create the four logins, give the schema to its owner and import a first batch into an empty corpus. The deployment guide lists the settings that the activation of checkpointed deletion needs.
- A plain-text upload of fewer than 10 bytes is accepted, as the same text already was in JSON. It returned 422 `no_text`. A text file with only white space still does.
- The API reference no longer says that `next_after` is null in a listing without `limit`. The field is only present when the request sets `limit`.

## [0.6.1] - 2026-12-23

### Documentation

- The backup guide lists every file that a setting names, including the tokenizer artifact of an embedding profile and the certificate files of `DATABASE_URL`. The deployment guide shows a read-only mount with the path in the environment file, and the owner and mode that the user of the image needs.

### Changed

- LangSmith exports no longer follow redirects, and generic OTLP exports follow one only on the same host, never from HTTPS to HTTP. Otherwise the export fails, and the log line `trace export failed` gives the status. If a trace endpoint of yours redirects, set it to the final address.

### Fixed

- `make cleanup` with several document IDs goes on after a document that is already gone or that the store refuses for its own reason. It prints one tab-separated line for each ID, in the order given, and succeeds only when every line says `deleted`. A fault that others would meet too, such as a lost database, stops the run and marks the rest `not_tried`. Each document has its own two-minute limit. Ctrl-C ends the run after the present document.
- `docker-compose.yml` publishes the port that `SERVER_PORT` names and passes that value to the container, so the published port reaches the server. Without the setting both sides stay 8081. If `SERVER_PORT` is not 8081, the service is now reachable on that port on every address of the host; remove a port for it from your `docker-compose.override.yml`, or write `ports: !override` there.
- The local Compose stack passes every setting of the service under its name with the prefix `QUARRY_`, for example `QUARRY_QUERY_TIMEOUT` for `QUERY_TIMEOUT`. Before, only 16 names reached the service, and every other name was ignored without a message. Check `.env.local` before the upgrade: names that were ignored now take effect. `QUARRY_SERVER_PORT` sets the published port and the health check of the stack.
- DOCX and DOC: Basic letters, digits and signs typed in the Symbol or Wingdings font become the characters that the font shows, so a dose typed as `m` in Symbol reads `5 μg` and no longer `5 mg`. The font also comes from styles and the document defaults. Letters above U+007F, such as `£`, stay as stored ([DOCX extraction](docs/api.md#docx-story-selection)). Every DOCX and DOC file stored before counts as [outdated](docs/api.md#extraction-version) and changes only after a new upload.
- A wrong setting now stops the start before the first database connection and migration. The message names the setting and what it accepts, such as `true or false`, `a whole number` or `a duration such as 30s`, and no longer repeats the value.
- The start also checks a blank `DATABASE_URL`, a blank or malformed name of a Bedrock model that requests call, the form of `METRICS_ADDR` and its clash with the address of the API, and `EMBEDDING_DIMENSIONS` above 2000 with `VECTOR_STORE=postgres`. If another program holds the metrics port, the message names `METRICS_ADDR`.
- A setting that nothing uses gives one warning at the start instead of silence: a malformed model name, the citation verifier settings without `CITATION_SUPPORT_MODEL`, `SYNTHESIS_MODEL` with `LLM_PROVIDER=openai`, and `EMBEDDING_DIMENSIONS` above the PostgreSQL limit in offline mode. See [Start Checks](docs/configuration.md#start-checks).
- The Quick Start says that `go run` needs the source code and shows how to install the server without it. The API reference says that `pinecone` in `GET /health` reports the vector store in use.
- `scripts/langeval` no longer reports a run that measured nothing as good. A query that cannot be sent, that the service refuses or that returns an unreadable answer prints its error, and the command exits with 1. A mistyped `-set` ID or a missing `-rescore` tag exits with 2. A run that answered nothing writes no report.
- `scripts/langeval` counts `Grounded` only over questions that name a required text and reads `not measured` otherwise. Latencies cover answered queries, and the 95th percentile of 15 queries is the slowest, as in the evidence evaluation. Stored reports of earlier versions are read with the same rules.
- `scripts/validate` and `scripts/simulate` connect to the address of `SERVER_HOST` and `SERVER_PORT`, or to `-base`, and keep `localhost` port `8081` as the default. `validate` reports a refused query with its status and message, such as `HTTP 401 unauthorized`, instead of a failed retrieval check.
- `scripts/langeval`, `scripts/validate` and `scripts/simulate` report a redirect with its status, as the answer of the service, instead of following it.
- `scripts/simulate` deletes the documents it created, also when a scenario fails or the run is stopped, and names each one it could not delete. Its texts carry a mark of their own, so it never uses or deletes a document of another client or of a second run.
- `scripts/document-sets` refuses `-ttl 0` instead of creating a set that lives for one hour.
- After a Pinecone request without a known result, an untagged document that no later attempt can publish is no longer extracted and embedded again. Its job ends at the next attempt, and the stored reason says what to do. Before, it was embedded up to four more times with the defaults. After a write, workers with `HOSTED_VECTOR_MANIFEST=true` can still publish the document, so workers without it leave the job to them for five minutes before they end it.
- With `HOSTED_VECTOR_MANIFEST=true`, a tagged document is published again after a worker without manifests stopped during a Pinecone request. Before, all remaining attempts failed with `vector mutation is unresolved for the publication target`, although the open request had expired and could not reach the new vectors.

## [0.6.0] - 2026-12-23

### Documentation

- The API reference no longer says that a protected DOC file returns `encrypted` whatever its extension is. With the extension of another supported format it returns 415 `type_mismatch`.

### Added

- `quarry_queries_total{outcome}` counts each request to `POST /query` once, also a streamed answer that fails after its first event: completed, refused, canceled or the error code.
- `quarry_model_calls_total` and `quarry_model_tokens_total` count the calls to model providers and the tokens that these report, by purpose and configured model.
- `quarry_ingest_jobs_running`, `quarry_ingest_oldest_job_age_seconds` and `quarry_ingest_leases_expired_total` show ingestion that does not move. The configuration guide has an example of an alert. A slow database now holds a scrape of `/metrics` for at most one second.
- `make reindex ARGS="-check-active"` names completed documents whose vectors are missing or unusable in the active index, which happens after an older database is restored next to a newer index. It never writes, needs no freeze and exits with an error if a document is affected or the check is not complete. `-verify` also names up to 20 sampled chunks that had no baseline.
- DOCX extraction writes the automatic numbers of headings and list items before their text, as in `2. Liability`. Bullets add nothing. The extracted text of files with numbered paragraphs changes, but stored documents do not. Uploading such a file again under its document ID returns 409, and without an ID it is stored as a new document. To add the numbers, upload it with a new ID and delete the old document.
- `client.WithExactMetadataNumbers` makes the Go client return each number in the metadata of a document as a `json.Number` with the digits as stored, at any depth, in every document read and list. Without it nothing changes: the field keeps the type `map[string]any` and numbers stay `float64`, which rounds an integer beyond 2^53 and a decimal with more than 15 digits. `quarry_get_document` of `quarry-mcp` uses the option, so its answer holds the digits as stored.
- List the documents that older extraction rules produced: `GET /documents?outdated_extraction=true`, `OutdatedDocuments` in the Go client, and `outdated_extraction` in the MCP tool `quarry_list_documents`. Documents from before this release count as older. With this filter, `limit` counts the documents examined, so follow `next_after` until it is null ([Extraction version](docs/api.md#extraction-version)).
- See which extraction rules made a document: `include_extraction=true` adds `extraction` with `version` and `outdated` to the listing and the document status. Every file type has its own number, and all start at 1. From this release on, the changelog names the file types whose number goes up.
- Migration 055 adds two columns to `documents` and one to `document_pdf_extractions` without rewriting the tables. It waits up to 15 seconds for running transactions, and requests for documents wait with it. An older release still starts on the migrated database, but the documents that it accepts or processes get no extraction version. The published database roles need no new privilege.
- Citations have the optional field `unmatched_numbers`. It lists the numbers before a marker that the cited excerpt does not contain, for example `["9.7"]` when the excerpt says 4.7. Other separators and the usual date and time formats count as the same number. A number that the excerpt writes as a word, a computed sum and a converted unit are listed too. `verified` and `overlap` do not change. JSON and streamed answers, the Go client and `quarry-mcp` return the field.

### Changed

- The Go client type `CitationResponse` now contains a slice, so code that compares it with `==` or uses it as a map key no longer compiles; use `reflect.DeepEqual` or compare the fields.

### Fixed

- In grants mode, a refused request keeps its audit record when no database connection is free in time, for example after a credential expired during a statement. The answer still waits at most two seconds; the record is finished afterwards, within 15 seconds ([Corpus cutover and security audit](docs/grant-catalog.md#corpus-cutover-and-security-audit)).
- `make reindex` with `-apply` no longer reports `complete: true` for a run continued with `-after` when a document is still missing. At the end of the corpus, `missing_documents` counts the eligible documents without a current checkpoint, also those before the cursor and those added or recreated meanwhile, and `next_step` says what to do. While the service accepts documents, such a run still exits with `0`. Under the freeze for the generation it ends with an error.

## [0.5.3] - 2026-12-23

### Documentation

- The deployment guide asks for a grace period of `SHUTDOWN_DRAIN_DELAY + 60s` while the vector sweeper runs, 20 seconds more than before, and names the two cases that can need longer, and the shutdown sequence in the architecture guide lists the sweeper. The guide also gives the steps to change the database password of the local stack without losing documents, and says why the document of a killed server stays in `processing` until its lease ends.
- The README says that offline mode ranks a passage first only for a query with its exact text, sends `$QUARRY_SERVICE_TOKEN` in the examples instead of `dev-token`, warns that `down -v` deletes every document, and uses `docker compose` in every command.
- The API reference says that unknown routes and unsupported methods answer in plain text, and that an `include_` option applies only as a single `true`. The configuration guide says that the excerpt estimate counts each Chinese, Japanese and Korean character as one token, which a model can exceed.
- The deployment guide has a section "Upgrades and Going Back": the order of an upgrade, the limits while old and new replicas run together, what is the same in every release since 0.3.0, and what to check before you start an older release.
- The deployment guide says that releases before 0.5.0 ignore `SERVER_HOST` and listen on every interface, and that `docker-compose.yml` publishes port 8081 on every address of the host, while `docker-compose.local.yml` publishes it on loopback only.

### Changed

- The text of a `client.APIError` now ends with the extraction code and the request ID, and the text of a `client.StreamError` with the request ID, for example `503 overloaded: too many concurrent queries (request 0190…)`. A part is left out when the response had none or it is not a plain identifier. The earlier text stays at the start, so code that compares the whole text of an error must change. `quarry-mcp` shows the same texts.
- A response that arrives and cannot be read, such as a 200 that is not JSON or a stream with another content type, returns the new `*client.ResponseError`. Its text ends with the status, the media type and the request ID, and never quotes a value of the body: for a value of the wrong type it names only the kind and the expected type. `quarry-mcp` shows it instead of `request failed`. `errors.Is` and `errors.As` reach the cause as before.
- `quarry_get_document`, `quarry_delete_document` and the Go client methods that take a document ID refuse an empty ID before they send a request, with the new `client.ErrDocumentIDRequired`. The `max_chunks` description of `quarry_query` now says that a value above 100 is refused and that a value above the service maximum is capped.
- A caller that leaves no longer makes an `ERROR` line. An abandoned query is logged at `INFO` as `query canceled by the caller`, for complete and streamed answers, and so is a read of the document list, a status or a file address. A stop of the service, an expired query time limit and a failed provider stay at `ERROR`.

### Fixed

- The MCP tool `quarry_query` refuses `null` for `allowed_document_ids` and an empty `document_set_id`. It used to leave them out of the request, which ran the query without that restriction. A client that sends one of these values has to omit the argument or send a list or a set ID. The HTTP API does not change.
- An excerpt that is shortened to fit the token budget no longer ends inside a number, version or file name. Before, "2.5 mg" could reach the model as "2.", and the citation check then accepted the wrong number. Full stops such as `。` now also end a sentence. With the default selection, a later excerpt is left out if no sentence or line ends after at least 64 estimated tokens; a period inside a number or name no longer counts.
- The lexical citation check compares the whole sentence with the excerpt. A decimal point, thousands separator, version, file name or common abbreviation no longer starts a new sentence, so `overlap` and `verified` can change. A marker after the final period, as in "The dose is 4.7 mg. [1]", now belongs to that sentence instead of giving an overlap of 0. The limit of 0.30 is unchanged.
- Citation assessment leaves list items `unchecked` when the text before the list ends in a colon or question mark. Before, "The plan does not cover:" with the item "Dental care" was sent to the verifier as "Dental care", which could report a wrong answer as `supported`. Lists without such an introduction are assessed as before.
- Both Compose files give the service 75 seconds to stop. Docker used to kill it after ten seconds, in the middle of a job or a request. A killed job kept its lease and waited for it to end, up to two minutes, before a server could continue, and every kill used one of the five attempts. The `docker run` example in the deployment guide sets `--stop-timeout 75`.
- `docker-compose.yml` no longer has the obsolete `version` line, so Docker Compose stops warning about it.
- `make reconcile` finds vectors of a deleted document whose ID a completed document uses again, and `-apply` deletes them. It selects them by their `document_revision` tag, and only while the document has no ingestion job and no pending vector change. Vectors without a valid tag stay. After an upgrade, a dry run can therefore list more vectors than before.
- `make reconcile` prints its report also when a run stops with an error, and still exits nonzero. The new fields `deleted_vectors` and `deleted_namespaces` count what Pinecone acknowledged as deleted. `orphan_vectors` stays the number of selected vectors; after an error, a zero there does not mean that the index has none.
- With Pinecone and `HOSTED_VECTOR_MANIFEST=false`, an ingestion attempt is logged and retried after the usual delay when PostgreSQL stores the success of a vector request too late. Before, nothing was logged, the job waited until its lease ended, and a last attempt was stored as `exceeded maximum attempts`. The late success does not count: a document from before the activation of tagged vectors ends as `failed`, as after a timeout. The architecture guide says how to recover it.
- `make reindex` finds a document with a vector record that Pinecone cannot store before it embeds the document, so the document costs no embedding call in any run. The run goes on with the other documents, lists every such document in `oversized_documents`, leaves `complete` false and ends with an error, so the generation cannot be verified until the document is split or deleted.

## [0.5.2] - 2026-12-23

### Documentation

- The grant catalog guide now says that token expiry has no clock tolerance. The 30 seconds apply only to the issue time and to `nbf`.

### Changed

- Clients generated again from `docs/openapi.yaml` get the type `IngestError` for the 415 and 503 answers of `POST /ingest`, and for the 503 answer of `POST /evaluation/fixtures`. It replaces the generated `InlineObject` in clients of OpenAPI Generator, and `APIError` for these answers in `openapi-python-client`. Its `code` is optional. Existing generated clients keep working, and answers of the service do not change.
- In the security audit trail, a listing or status request that is refused because its credential expired now has the reason `credential_expired`, as on all other routes. It was `unauthorized` before. Update filters that use the old reason.
- Refused uploads and requests name the mistake. A repeated `file` returns `file field must be supplied exactly once`; a body that is no readable form, or has no boundary, a field of the wrong type (`max_chunks must be an integer`) and an unknown `answer_mode` have their own messages; an empty file returns `file is empty`, and the message for a refused text names the accepted encodings. Their statuses and codes stay.
- A file or query that the service refuses because of the caller's mistake is logged at level `INFO`, as an unsupported file, a denied query or an expired credential. Level `ERROR` is for failures of the service. A file that cannot be parsed stays at `ERROR`.
- In grants mode, principals that upload to the same replica share its upload slots. Once a second one has asked for a slot, each can hold one less than `EXTRACT_CONCURRENCY`, and at least one. With the default of 2, each uploads one file at a time, and further uploads can receive 503 `busy`. For two at a time, set `EXTRACT_CONCURRENCY=3`, which needs 832 MiB more container memory by default. A principal that uploads alone is not affected.

### Fixed

- `make reconcile ARGS="-apply"` reads vectors and their documents again directly before each delete request. A document that is completed while the command still reads the index keeps its vectors. The report counts what this check kept in `skipped_vectors` and `skipped_namespaces`.
- `make reconcile` also finds vectors that an earlier ingestion attempt of a completed document left in Pinecone. Queries never used them, but no command reported or deleted them.
- Deleting the vectors of a document revision no longer reports success when Pinecone returns a full page of vectors that are already deleted. Other vectors could remain. The deletion now ends with an error, and also when it takes longer than `PINECONE_TIMEOUT`.
- Embedding with Bedrock uses the wait in `Retry-After` when Bedrock limits the rate. Ingestion and repeated requests wait at least that long, and `POST /query` returns the wait in its own `Retry-After`. Before, the header was ignored.
- Generated Python clients return the `code` of a refused upload, such as `unsupported_type`. Before, `openapi-python-client` dropped it, and the Python client of OpenAPI Generator returned no error data at all for an answer with a `code`.
- `quarry_ingest_text` and `quarry_ingest_file` also say that the service may have accepted the document when its answer breaks off or cannot be read. Before, they said only `request failed`.
- In grants mode, a credential that expires while a request waits for the database, for a query slot, for upload capacity, for text extraction or for source storage now gets `401` `unauthorized`, or a terminal `unauthorized` event once a query stream has started. Such requests answered `422`, `500`, `503`, `504` or an empty `200`, so clients retried or gave up on a good file. Each leaves one `credential_expired` denial in the audit trail.
- A streamed query that is refused at the last check before its `done` event now leaves a record in the security audit trail, as a JSON answer does. This covers a removed grant, a disabled principal and unavailable authorization data.
- `make cleanup IDS="--release-held …"` can release a finished `revision` or `manifest` receipt after a switch to another index. Set `PINECONE_INDEX_NAME` to the recorded index and `VECTOR_GENERATION` to the active generation, as for `legacy` receipts. Previously no configuration released it and its document ID could not be used again. The release is still refused while the deletion is unfinished or the document exists. While the recorded index is active, the release uses the provider as before.
- Activation of a new vector generation is refused while a job completion can still commit. A running job now counts until the settling time after its lease has passed, and an open transaction that has changed the job queue counts until it ends. Previously a completion that committed after the switch left a `completed` document without vectors in the active index. The readiness report shows such transactions as `uncommitted_jobs`.
- An instance that still uses the previous index no longer claims cleanup records of the active index. Previously it found nothing in its own index and removed the record, so the vectors stayed in the active index until `make reconcile ARGS="-apply"`. A writer freeze does not stop the cleanup.
- Markdown and plain text keep what follows an unescaped comparison such as `a <b`. The text up to a later `>` was removed, also across list items, paragraphs and code: `if a <b`, `give 12 mg` and `stop when c > 5` were stored as `if a 5`. Placeholders such as `<summary of the issue>` stay too. In HTML documents, tags are removed as before. Stored chunks change only after a document is deleted and uploaded again.
- `make reconcile ARGS="-apply"` keeps uploads waiting from its last check of the documents to the answer of Pinecone, at most 6 seconds for each delete request of vectors. Before, an upload that was accepted in this time could be completed and then lose its vectors. When a writer freeze or many uploads leave the command no turn for 5 seconds, or Pinecone does not answer within 5 seconds, it stops with an error.
- In grants mode, start-up configuration errors now name the missing or invalid setting and its rule (for example, `startup: configuration: AUTHZ_MODE=grants requires INGEST_CONTENT_DEDUP=off` or `startup: configuration: QUERY_TIMEOUT must be a duration`) instead of reporting only `operation failed`. Configured values, file paths, addresses, and parser messages remain omitted, and errors from later start-up stages keep their existing bounded format.
- Start-up now stops when S3 file store initialization fails (for example, when `S3_BUCKET` is set with a broken `AWS_PROFILE`) instead of warning and running without storing originals; transient bucket verification or credential errors still log a warning and keep the client usable. Fatal start-up and server errors now log one JSON line at `ERROR` severity, including configuration failures, and graceful shutdown logs the stop signal and completion.
- A request body that does not arrive within `HTTP_READ_TIMEOUT` now gets `408` with the error `timeout` on `POST /ingest` and `POST /query`, for JSON and for uploads, in both authorization modes. Before, it got `400` and looked like an invalid document. A broken body, or one that ends early because the client left, keeps its `400`. The OpenAPI file lists the new status.
- An upload whose file name is not valid UTF-8 now gets `400` `validation` with `file name must be valid UTF-8`. Before, PostgreSQL refused the name and the answer was `503`, which asks the caller to repeat a request that can never succeed.
- A form over `MAX_UPLOAD_BYTES` always gets `413`. Before, it got `400` when the limit was reached inside a part header.
- A failed ownership check no longer ends an ingestion attempt. Before the text detection of a whole document and before a final failure, the worker repeats the check until it or a lease renewal succeeds, the lease ends or the service stops. A short PostgreSQL outage no longer replaces the real reason of a failed document with `exceeded maximum attempts`. The log names the cause when the job was lost.
- Lease renewals that get no answer end sooner, so more of them fit into one lease: seven instead of four when none is answered. A document is more often kept after a PostgreSQL failover that leaves dead connections in the pool. In exchange, a lease is lost when every renewal needs longer than about a sixth of `INGEST_LEASE`, instead of a third: 20 seconds with the default, 5 seconds with `30s`. The cleanup of old vectors uses the same renewals.
- An ingestion attempt whose Pinecone request timed out is logged and retried after the usual delay. Before, nothing was logged, the job waited until its lease ended, and a last attempt was stored as `exceeded maximum attempts`.
- Switching back to an earlier vector target with another embedding model no longer embeds the whole corpus again. `make reindex` reuses the vectors that a target still holds from the time it was active under the same profile, if document, position, text and dimension match. It embeds only the other chunks, within `-max-embed-calls`.
- A target write that was certainly refused no longer blocks `make reindex` until an operator confirms it. A document that is deleted while it is staged is skipped, and a record that is too large is reported with its document. An unclear result, such as a timeout, a lost connection or an internal error, still needs it.
- `make reindex` stages documents again when an applied verification finds missing, invalid or different records. Before, staging reported them as complete, and only a new target helped. The verification report counts them in `reopened_documents` and names the next step. A verification without `-apply` changes nothing.
- `make reindex` counts the old keys of a replaced document in `-max-chunks` before it embeds the document. Before, a document that did not fit was embedded on every run and never written.
- `POST /ingest` and the metadata field of an upload keep the digits of every metadata number. An integer such as `1234567890123456789` or a decimal such as `0.12345678901234567891` is stored as sent and no longer rounded to a 64-bit floating point value. Trailing zeros are kept too: `1.0` reads back as `1.0` and no longer as `1`.
- Some metadata that was accepted and rounded before now returns 400: a number with more than 16,383 digits after the decimal point, a number with an exponent above 1,000,000 or below -1,000,000, and metadata that exceeds 65,536 bytes with all digits of its numbers.
- `quarry_ingest_text` and `quarry_ingest_file` keep the digits of metadata numbers in the same way, but send a number below 2^53 with no fractional part, such as `2.0`, in integer form.
- In grants mode, a running request checks its signing key again before each inventory page, status answer, file address, accepted upload and deletion, as queries already do. A removed key gets 401, and unavailable trust data gets 503 `authorization unavailable`. A listing that has started ends without its final `count`. The audit trail records `trust_check_failed` or `trust_check_unavailable`.
- While another request publishes a changed trust file, the check in a running request waits up to three seconds for the result. A key rotation with overlap does not interrupt running requests, including queries.
- Signing a download address has its own limit of 5 seconds, which covers a refresh of the AWS credentials. After that, `GET /documents/{doc_id}/file` returns the known 500 answer, and grants mode records `presign_failed`.

## [0.5.1] - 2026-12-22

### Documentation

- The API reference states that an upload resolving to an existing document keeps its `doc_type`, `metadata` and file name, and how to change them.
- New guide [Backup and Restore](docs/backup-restore.md): what to save and in which order, how to restore, how to find deletions and permission changes made after the backup, how to check a Pinecone index, and how to practise without touching production. Commands that delete stop by themselves when their input is missing, incomplete or too old. It names a limit: a lost Pinecone index can be computed again, but not activated yet.
- The OpenAPI file states that a query without `allowed_document_ids` searches every document that the credentials can reach, and that an empty `collection` or `filter_doc_type` does not restrict the search.
- The guides connect `QUARRY_TIMEOUT` and `client.WithTimeout` (90 seconds by default) with `QUERY_TIMEOUT`, and say to open a file again for a new upload attempt instead of rewinding it.
- The ingestion diagram in the architecture guide is shown again. A semicolon in a note had ended the statement early.

### Changed

- Clients generated again from `docs/openapi.yaml` have new type names; existing ones keep working. Use `DocumentList` for `DocumentInventoryResponse`, `DocumentIncarnationList` and `DocumentMetadataList`, and `DocumentSummary` for `DocumentStatusResponse`, `DocumentIncarnationSummary`, `DocumentMetadataSummary`, `DocumentRef` and the generated `DocumentListDocumentsInner`. `incarnation` and `metadata` are optional fields of `DocumentSummary`. In Python, Go and Java, read the answer directly, without a wrapper (`actual_instance`, a pointer field such as `DocumentSummary`, or `getActualInstance()`). Answers of the service do not change.
- `POST /ingest` and `POST /query` read a JSON body as it arrives and keep each value only up to its limit. The same requests are accepted, with the same statuses and messages. One exception: if a body has several errors, the wording of a 400 can differ in rare cases, at a field name longer than 512 bytes, a number with more than 400 digits in a row, or metadata over its size as sent.
- `POST /ingest` has room for 64 MiB of complete JSON requests in each replica. A request takes its room when its body is complete and gives it back with its answer; metadata counts with 48 times its size as sent. That is enough for 64 documents of the largest size without metadata. A request that finds no room within five seconds gets 503 `busy` with `Retry-After: 5`, as uploads do. `POST /evaluation/fixtures` shares the room.

### Fixed

- Default and `evidence` routing recognize more ways to exclude a document by name, in English and Spanish, for example "not counting", "but not in", "not the one from", "do not use" and "no el de". These queries now select `GLOBAL` with the reason `negated_entity` instead of being answered only from the excluded document, so `mode`, the returned chunks and the `reason` label of `quarry_query_route_reason_total` can change for them.
- In default and `evidence` routing, a query that asks to use only one document now names it instead of excluding it, for example "do not use anything except the Heron manual" or "do not answer without using the Heron manual". These queries can now select `LOCAL` with the reason `named_entity`.
- In a German question, one noun no longer selects a document. German capitalizes every noun, so "Ist ein Brand im Gebäude gedeckt?" was answered only from "Hausordnung Gebäude Nord". Default routing and explicit `local` now use the scores for these questions, so `mode`, the returned chunks and the `reason` label of `quarry_query_route_reason_total` can change. Two or more words of a title still select its document.
- A hyphen at the end of a line is removed only when it divides a word: a letter before it and a lower-case letter after the break. Otherwise the hyphen stays and the text on both sides stays apart, as in table rows with a lone `-`, number ranges, and words divided in capital letters. The line after a Markdown rule is no longer joined to it. Stored chunks do not change until a document is deleted and uploaded again.
- Half-width katakana with a voiced sound mark is stored composed.
- HTML tables in Markdown and text keep their cells apart. `<td>10</td><td>20 EUR</td>` was stored as `1020 EUR` and now reads `10 20 EUR`; definition lists and options follow the same rule. An empty cell reads `|` when a cell with text follows in its row. `summary`, `pre`, `blockquote`, `caption` and similar elements become paragraphs of their own, and buttons and labels no longer join words. Stored chunks change only after a document is deleted and uploaded again.
- HTML superscripts that start with a digit or sign no longer join the text before them, and such subscripts no longer join a number: `10<sup>6</sup>` was stored as `106` and now reads `10^6`, with the marks that Word extraction uses. `H2O` and `1st` keep their written form. Stored chunks change only after a document is deleted and uploaded again.
- A long document analyzed with `PDF_LAYOUT_MODE=textract` is no longer refused with `ocr_text_too_large` because of its number of table cells. The limit on table grids now follows the cells of the response: twice their number, and at least 20,000. Tables that claim more grid than this are still refused. The documentation lists the remaining limits of layout analysis.
- Layout analysis keeps the text of tables without data rows and of lines outside the cells. A table in which every row is a header is written as rows, and a line of a layout table that its matching table does not hold is written and marks the page `partial`. Before, both were missing from the stored text while the page counted as complete.
- HTML in Markdown and text keeps the blocks after an unescaped comparison. In a list with `if a <b`, `give 12 mg` and `stop when c > 5`, the second item was removed and the rest was stored as `if a 5`. The same happened with paragraphs, headings and line breaks. Stored chunks change only after a document is deleted and uploaded again.
- In grants mode, queries on Pinecone find documents again that were ingested with PostgreSQL vectors before the corpus moved. They were answered without evidence, although verification had passed. An index that was moved with an earlier release needs no new move, only this release on every replica. `make reindex` with `-verify` now also queries sampled documents as their owner and fails when it finds nothing.
- With `HOSTED_VECTOR_MANIFEST=true`, a deletion by ID that failed before checkpointed deletion was activated can be finished by repeating it with `X-Document-Incarnation`. Every retry was answered with `503` `busy`, the document stayed readable, and the open receipt blocked the freeze and activation of every reindex.
- Generated Python clients read document lists, and single documents with `include_incarnation` or `include_metadata`. Before, they raised an error for a valid answer or dropped the requested field. OpenAPI Generator 7.17.0 accepts the file again.
- Clients generated with `typescript-axios` ask `POST /query` for JSON only. Before, they also listed `text/event-stream` and received a stream where their type promised a `QueryResponse`. The OpenAPI file now describes in words how to ask for a stream. A tool that checks answers against the file must now make an exception for streamed answers of `POST /query`.
- `quarry_ingest_text` and `quarry_ingest_file` no longer set `idempotentHint`, because a repeated call can store a second document. After a timeout or a lost connection they say that the document may have been accepted, and whether it is safe to repeat the call. The descriptions of `document_id` and `incarnation` explain what is safe to repeat.
- Symbols inserted from the Symbol or Wingdings font in DOCX and DOC files are extracted as their Unicode characters, so `5 μg`, `≤ 7` and ticks in tables are kept. Before, a DOCX file lost them without a trace and a DOC file showed a bracket. A symbol without a known character becomes `�`.
- DOC files keep the text of content controls. The marks around a control were extracted as angle brackets, and the text inside could then be removed as an HTML tag.
- Text with the format Hidden is left out of DOCX and DOC files, also when a paragraph or character style sets it, together with notes and comments whose reference is hidden. Before, answers could quote text that a reader of the document does not see.
- The reading of a phonetic guide, such as furigana, is left out of DOCX files. Before, it was joined to the front of the word it explains.
- A DOCX, XLSX or PPTX file that needs a password to open returns 422 with the code `encrypted`. Before, a protected DOCX file returned 415 with a message that listed DOCX as an accepted format.
- The style sheet of a DOCX file now counts toward the 50 MiB limit of expanded XML, so a file just below the limit can be refused.
- The extracted text of Word files with symbols, content controls, hidden text or phonetic guides changes. Stored documents keep their text. Uploading such a file again under its existing `document_id` returns 409; upload it with a new ID and delete the old document once the replacement has completed.
- A server without OCR keeps ingesting while PDFs wait for OCR, for example after OCR was switched off. It skips only the PDFs that need OCR, keeps them waiting and logs their number as a warning at the start and every 10 minutes. Before, it claimed no job at all while a mixed or layout PDF waited, and it failed image-only scans.
- A running job of a server without OCR no longer refuses new mixed and layout uploads. Servers up to 0.5.0 without OCR still refuse them and still stop while such a PDF waits, so upgrade them first.
- When OCR is off, the server answers a repeated upload of a failed mixed PDF with its `document_id` with `503` and the code `unavailable`. The stored document keeps its status and its error. With `AUTHZ_MODE=grants` the answers are as before.

## [0.5.0] - 2026-12-22

### Documentation

- The deployment guide now has a "Local Model Server" section that sets up chat, embeddings and optional reranking on your own machine with the Compose stack.

### Added

- Optional reranking through a compatible HTTP endpoint, without AWS (`RERANK_BASE_URL`, `RERANK_MODEL`, `RERANK_API_KEY`). It is off by default and cannot be combined with `RERANK_MODEL_ARN`. The endpoint receives the question and up to 100 chunk texts; a failed, slow or invalid response keeps retrieval order.
- `GET /documents/{doc_id}` and `GET /documents` accept `include_metadata=true` and return the metadata stored with each document, including the `doc_type` and `source_file` keys that the service sets. The listing requires `limit` between 1 and 100 with this parameter, and a page is limited to 8 MiB of metadata; follow `next_after` until it is null. With `AUTHZ_MODE=grants` both routes refuse the parameter with a validation error.
- The local Compose stack passes `QUARRY_RERANK_BASE_URL`, `QUARRY_RERANK_MODEL` and `QUARRY_RERANK_API_KEY` to the service; all three are empty by default.
- The Go client reads stored caller metadata with `DocumentOptions.IncludeMetadata` and `ListOptions.IncludeMetadata`, which fill `DocumentSummary.Metadata`, and `quarry_get_document` accepts an optional `include_metadata` argument (default false). Calls without the option are unchanged, `quarry_list_documents` does not return metadata, and grants mode refuses the option with a `400` tool error.
- Set `SERVER_HOST` to make the API listen on one address, for example `127.0.0.1` for local connections only. Empty, the default, keeps listening on every interface. A malformed value stops the startup. Offline `make cleanup` connects to the same address, with the unspecified address replaced by loopback.
- `OPENAI_EMBEDDING_BASE_URL` and `OPENAI_EMBEDDING_API_KEY` send embedding requests to a different OpenAI-compatible server than answers. Both are empty by default, which keeps one server for both. `OPENAI_API_KEY` is never sent to the separate address. `OPENAI_BASE_URL` is not required when only embeddings use an OpenAI-compatible server and they have their own address. The local Compose stack reads them as `QUARRY_OPENAI_EMBEDDING_BASE_URL` and `QUARRY_OPENAI_EMBEDDING_API_KEY`.
- `POST /query` accepts `include_file_name` and returns the stored `file_name`, if there is one of at most 1,024 bytes, with each scored chunk, in JSON and in the `context` event, also with `AUTHZ_MODE=grants`. The Go client and `quarry_query` support it. Upgrade the server first, because older servers reject the option. Without the option, responses do not change.

### Changed

- The Go client types `DocumentSummary` and `DocumentIncarnationSummary` now contain a map, so code that compares them with `==` no longer compiles; use `reflect.DeepEqual` or compare the fields.
- The release workflow publishes a tag only if its commit is on `main`, or on the `release/X.Y` branch of its version, and every check that `main` requires succeeded on it.

### Fixed

- A query continues in retrieval order and counts one rerank `fallback` when `RERANK_TIMEOUT` ends during the evidence check directly before the first rerank request. Previously the query failed. Queries that use hosted visibility refill still end on a failed check.
- The image tag `latest` and the latest GitHub release no longer move back when a fix for an older version is published.

## [0.4.3] - 2026-12-22

### Changed

- Access logs cut a method longer than 32 bytes or a path longer than 512 bytes. The start of the value is followed by its size, as in `...[600 bytes]`. All other lines are unchanged.

### Fixed

- A failed lease renewal no longer ends an ingestion attempt or a cleanup of old vectors; it is repeated every `INGEST_LEASE / 12`. A renewal that got no answer let the work go on after the lease had ended, until `INGEST_JOB_TIMEOUT`. Processing now stops shortly before the last confirmed lease ends, and one log line names the reason.
- In service mode, requests refused because the authorization mode cannot be read from PostgreSQL return `503` with `document store unavailable` and `Retry-After: 30` instead of `authorization unavailable`, which pointed at the token. The server logs the cause at most once every 10 seconds for each route, and separately for callers that disconnected. The OpenAPI file lists `Retry-After` for the `503` of the three `GET /documents` routes. Grants mode keeps its answer.
- In grants mode, the server logs one warning when it refuses a request and cannot store the audit record. The warning contains no token, principal or document ID, and the response is unchanged.
- Data routes answer when PostgreSQL accepts connections but stops responding. A request is refused with `503` when one of the database reads that admit it, the authorization mode and in grants mode the principal, takes longer than 5 seconds. A token that expires while the principal is read gets `401`. Queries, uploads and deletions that take longer after this check are not affected.
- After startup, a new pooled PostgreSQL connection has 10 seconds for each address of the host instead of two minutes, so attempts left from an outage no longer block the pool for minutes. The first connection at startup keeps its time. A database that needs longer for a new connection after startup, for example to wake from a pause, needs a higher `connect_timeout` in `DATABASE_URL` or `PGCONNECT_TIMEOUT`.
- `GET /readyz` keeps a failed check for at most 1 second instead of `HEALTH_CACHE_TTL`, so a database that is back is noticed sooner. After a failure only PostgreSQL is asked again. `GET /health` is unchanged.
- With Pinecone and `HOSTED_VECTOR_MANIFEST=false`, once checkpointed deletion is active or in grants mode, a failed ingestion attempt left its vectors in the index. They used up places in the search results: after one failed attempt, 5 of 10 results were usable. The next attempt now removes them before it writes. Extra vectors of documents that are already completed stay.
- On a Pinecone index that refuses prefix listing with `InvalidArgument`, every document accepted after checkpointed deletion was activated, or in grants mode, failed at its first ingestion attempt when `HOSTED_VECTOR_MANIFEST=false`. The cleanup now finds the vectors with a query instead.
- A citation verifier that fails is no longer silent. Each failed assessment logs one warning with its reason (`timeout`, `status`, `invalid` or `unavailable`) and, for an unexpected reply status, the HTTP status. The new metric `quarry_citation_support_total{result}` counts `assessed`, `failed` and, when no calibration profile qualifies, `skipped`. The log and the metric contain no claim, excerpt, address or verifier text. Answers are unchanged, and their citations stay `unchecked` when the verifier fails.

## [0.4.2] - 2026-12-22

### Added

- Run the service with PostgreSQL and pgvector on your machine with one command. `docker-compose.local.yml` listens only on `127.0.0.1:8081` and refuses to start without `QUARRY_POSTGRES_PASSWORD` and `QUARRY_SERVICE_TOKEN`; the README and the deployment guide describe it.

### Changed

- Metadata is refused by size before it is decoded. As sent, including escaping and white space, it can have at most 393,216 bytes. The limit of 65,536 bytes when serialized is unchanged.
- Uploads refuse file names longer than 1,024 bytes. In grants mode, metadata that fits only without the file name is now refused, as it already was in service mode. In grants mode, these checks and the check for NUL in a file name now come before the authorization: such an upload gets 400 instead of 403 or 404 and leaves no denial in the audit trail.
- `POST /ingest` and `POST /query` refuse an unknown or repeated field where it appears in the body. A field name longer than 512 bytes as sent is cut in the message.
- If a body of `POST /ingest` or `POST /query` has several errors, the message can name a different one than before. An unknown field now comes before a wrong type or a malformed `document_set_id`, and before errors that follow it. The metadata limit now comes before messages such as `content is required`. The status is still 400.
- The length of `doc_type`, `filter_doc_type` and `collection` is checked before they are normalized. The same labels are accepted as before.

### Fixed

- The OpenAPI file gives the bounds of `limit` for `GET /documents`, the accepted query modes and the `404` answer of `POST /ingest`, so generated clients match the service.
- Default routing and explicit `local` mode no longer select a document because of one shared general word such as "policy" or "manual". A query must contain the document's title, at least two consecutive words of it, or one capitalized word inside a sentence that no other probed document has in its title. One lower-case word, or one word at the start of a sentence, no longer selects a document.
- The title is read from the first line of the document, so a title further down is no longer found.
- In default routing, a name that fits several documents, the middle or end of a title with a different word in front of it, or a name after a word such as "excluding" now selects `GLOBAL`.
- For the queries of the three entries above, `mode`, the returned chunks and the `reason` label of `quarry_query_route_reason_total` can change. No setting, migration or new embeddings are needed. Use `allowed_document_ids` to select a document reliably.
- Ingestion and the staging of `make reindex` wait when Bedrock limits the rate of embedding requests, as they already do for OpenAI-compatible servers: the document keeps its embeddings and continues when the limit allows. Before, a limit that lasted a minute failed the document, and each attempt paid for its embeddings again. No setting or migration is needed. Upload documents that failed this way again.
- When the next retry of a Bedrock embedding call no longer fits into `EMBED_TIMEOUT`, the call ends with the error of Bedrock. `POST /query` then answers `503 upstream_throttled` or `502 model_failed` instead of `504 timeout`. With the default settings this needs slow answers as well.
- Each retried or failed ingestion attempt writes one log line with its cause, without document ID or error text in grants mode. A reason caused by `INGEST_JOB_TIMEOUT` names that setting, and the cleanup of old vectors records why a delete failed.

## [0.4.1] - 2026-12-22

### Documentation

- The deployment, architecture, grant catalog and development guides are shorter, and each default and limit is stated in one guide that the others link to.
- The grant catalog guide states the latency of exact search by document-set size.
- The contributing guide lists the writing rules for Markdown files.
- A unit test checks the line breaks, paragraph, list item and table limits of every Markdown file, and the links in the OpenAPI descriptions.
- State in the grant catalog guide how search latency grows with the number of chunks a principal can read, what does not shorten it, and how to narrow a slow search.

### Fixed

- `quarry_get_document` and `quarry_list_documents` accept `include_incarnation` and return each document's `incarnation`, so a document can be read and deleted with MCP tools alone once checkpointed deletion is active. Without the argument, requests and outputs stay the same. The Go client gains `GetDocumentWithOptions`, which combines the incarnation, index visibility and PDF coverage in one read.

## [0.4.0] - 2026-12-22

### Upgrade from 0.3.0

This release has no migrations and no new settings. Deploy the new version over 0.3.0; going back to 0.3.0 needs no database change.

- **Clients:** a `503` `upstream_throttled` answer can now carry a `Retry-After` of up to 120 seconds instead of always 2. Check that clients and proxies accept a wait of that length.
- **Ingestion alerts:** when an OpenAI-compatible embedding server asks for a long wait, a document can stay unfinished for up to about four hours with the default `INGEST_MAX_ATTEMPTS` before it is marked `failed`, instead of about 80 seconds. Adjust alerts that expect a quick failure.
- **`local` queries:** the order of the results and, at a low `max_chunks`, the chunks they contain can differ from 0.3.0.
- **Stored documents:** fixes to extraction and chunking apply only to newly ingested documents. To replace a DOC, Markdown or HTML document affected by an entry under Fixed, upload it with a new `document_id` and delete the old document once the new one has completed.

### Documentation

- State in the API reference that reranking can leave the routed document out of the synthesis context of a `LOCAL` query.

### Changed

- Explicit `local` requests and legacy `LOCAL` routes list the routed document's chunks first when its matching chunks are topped up from the authorized scope. Before, higher-scoring chunks of other documents could move ahead of them or push them out of the result at any `max_chunks`. The order of these results and, when `max_chunks` trims the top-up, the chunks they contain can change. That change adds no search.
- When an OpenAI-compatible embedding server asks for a longer wait than an ingestion attempt can spend, the next attempt starts after that wait, up to one hour, instead of after 5 to 40 seconds. Documents that meet an exhausted hourly quota can be completed after it resets instead of being marked `failed` after about 80 seconds. Documents that meet a longer quota are marked `failed` after about four hours with the default `INGEST_MAX_ATTEMPTS`.
- A query that answers `503` `upstream_throttled` forwards the wait that an OpenAI-compatible provider asks for in `Retry-After`, from 2 to 120 seconds, instead of always 2. Bedrock errors and providers that name no wait keep 2, and a streamed query that has already started reports the error without a wait, as before.
- Explicit `local` requests and legacy `LOCAL` routes no longer repeat the vector search when `allowed_document_ids` names only the routed document and the search already covered it. A sparse document queried this way costs one vector search less; the results stay the same.
- With the grant catalog on pgvector, the check that a principal can read any document, and the count that decides between exact and index search, stop as soon as they have their answer. Principals who can read many documents wait less.
- Updated root Go module dependencies (AWS SDK v2 clients v1.49.1, `github.com/aws/smithy-go` v1.29.0, MCP Go SDK v1.9.1, `github.com/moby/moby/client` v0.6.4, `moby/api` v1.57.1, `golang.org/x/net` v0.65.0, `golang.org/x/text` v0.45.0, `google.golang.org/grpc` v1.86.0 and `go.opentelemetry.io/proto/otlp` v1.12.0) and `tools/diagrams` (`golang.org/x/image` v0.49.0), and updated the `github/codeql-action` pin to v4.39.7.

### Fixed

- Without `HOSTED_VISIBILITY_REFILL`, explicit `local` requests and legacy `LOCAL` routes count only the routed document's visible chunks when deciding whether to top up from the authorized scope. Before, a routed document whose hits were mostly outdated vectors could give a short or empty result although other visible chunks were available. Queries that lose chunks this way make one more vector search and one more visibility check.
- DOC extraction keeps superscript and subscript digits apart from the text around them, with the marks that DOCX extraction uses, so 10 with a raised 2 reads `10^2` instead of `102` and a raised -19 reads `10^-19`. Uploading an affected DOC file again under its existing `document_id` returns 409.
- AWS credentials that STS or SSO refuses are no longer reported as a missing S3 bucket. The server logs a warning, with the credential service's answer unless identifiers are redacted, and starts, as it already did for other credential failures, instead of exiting with `s3: bucket unavailable`. File storage works once the credentials can be obtained; until then `GET /health` reports `s3` as `unreachable`. A 403 or 404 from S3 itself still prevents startup.
- DOC extraction skips text that a tracked change deleted or moved away, and notes and comments whose reference was deleted, as DOCX extraction does. A document in which 10 was replaced by 20 reads `20` instead of `1020`. Documents already stored keep the deleted text until they are deleted and uploaded again; uploading an affected DOC file under its existing `document_id` returns 409, and a file with only deleted text returns 422 `no_text`.
- HTML removal no longer leaves tags between backticks that Markdown does not read as code, after a `script` or `style` element or an escaped or malformed comment in the same paragraph. Only newly ingested chunks change.
- Markdown code blocks indented by four spaces or a tab are kept when a document also contains HTML, if the text also holds a backtick or a `~~~` fence. Indented text at the start of a document or after an HTML block is processed as before when only code comes between them. Only newly ingested chunks change.
- With `HOSTED_VISIBILITY_REFILL`, the `LOCAL` top-up requests as many extra hits as the visibility check removed from the routed document, within the hosted response limit. Before, the outdated vectors that caused the top-up could fill it again, and the query returned a short or empty result although other documents had visible chunks. This change adds no search and does not change how `HOSTED_VISIBILITY_EXTRA_REQUESTS` is spent.
- DOC files written by macOS `textutil` are no longer refused as `unparseable` when their allocation table omits the last sectors of the file, which depended only on the length of the document.

## [0.3.0] - 2026-12-21

### Upgrade from 0.2.0 or 0.2.1

These steps apply from 0.2.0 and from 0.2.1. Where they name 0.2.0, 0.2.1 is meant as well. Step 4 is already done if 0.2.1 runs with containers of the size that its upgrade notes give.

1. Back up the metadata database and plan a maintenance window. Stop every 0.2.0 server, worker, maintenance command and scheduled job that uses the schema. Pause layout admissions with `PDF_LAYOUT_MODE=plain` and drain or release running layout leases (migration 040). Pause operator grant imports, source snapshots and scoped backfill (migrations 034 and 043), and stop pre-upgrade staging executables (migration 041). With PostgreSQL vectors, also disable the logins of older vector writers and generation creators, end their sessions and issue fresh credentials for a shared login (migration 039). See [PDF layout analysis rollout](docs/deployment.md#pdf-layout-analysis-rollout) and [changing models or vector stores](docs/deployment.md#changing-models-or-vector-stores).
2. Check `DATABASE_URL` against the stricter startup validation under Security, and remove a `client_encoding` other than UTF8, which the client encoding entry under Fixed now refuses. As the metadata schema owner, run `go run ./scripts/grant-catalog -migrate` from a 0.3.0 checkout, or start one upgraded server with that login. It applies migrations `027`, `031` and `033` through `054` in one transaction and holds every lock they take until it commits. Migration 039 locks each PostgreSQL vector table exclusively and checks every row, 040 locks `ingest_jobs` and 053 builds two grant catalog indexes. A session that still holds `vector_state` or `vector_generations` fails the batch with `55P03` within 15 seconds, and an unexpired layout lease fails migration 040; either way nothing is applied, so stop that work and run the command again. Afterwards `schema_migrations` holds 24 new versions, recorded after 029 and 030. See [schema migrations](docs/configuration.md#schema-migrations).
3. Before starting upgraded processes with restricted logins, apply the [serving-role upgrade grants](docs/grant-catalog.md#upgrade-an-existing-serving-role) for migrations 034, 036 and 037, and the migration 039 layout column grants where logins hold column-level vector privileges. With PostgreSQL vectors, also grant restricted serving and cleanup logins `SELECT (document_id, incarnation, state)` on `hosted_vector_manifests`, as [database roles](docs/grant-catalog.md#database-roles) shows; deleting a tagged document needs it. Grant a restricted reindex login `EXECUTE` on `hosted_manifest_cutover_counts()` (migration 047), which inventory and activation with PostgreSQL vectors call, as [vector reindex database privileges](docs/deployment.md#vector-reindex-database-privileges) lists. Grant the migration 031 set relations and functions before enabling document sets, the migration 044 functions before using [hosted scoped backfill](docs/grant-catalog.md#upgrade-hosted-scoped-backfill), and the [superseded vector cleanup](docs/deployment.md#superseded-vector-cleanup) grants before running that mode with a restricted login. Migration 040 needs no new grant.
4. Before starting upgraded processes, size each container to at least `base + EXTRACT_CONCURRENCY × (EXTRACT_MEMORY_LIMIT_MB + 320 MiB)`, where `base` covers the server, buffered uploads and background ingestion. With the defaults (2 × 512 MiB) that is `base` plus 1,664 MiB. For a smaller container, lower `EXTRACT_MEMORY_LIMIT_MB` or `EXTRACT_CONCURRENCY`; otherwise the container can reach its own limit before an extraction child reaches its hard limit. Keep `EXTRACT_MEMORY_LIMIT_MB` at least three times `MAX_UPLOAD_BYTES` in MiB; below that, large uploads can return `422` `unparseable`. Each extraction child must be able to lower its own address space limit; if the runtime's process policy forbids that, PDF, DOCX and DOC uploads return `503` `unavailable`.
5. Before sending traffic to 0.3.0, update clients, alerts and proxies:
   - Queries that fail at a model provider no longer answer `500` `pipeline`. Match `502` `model_rejected`, `502` `model_failed`, `503` `upstream_throttled` and `504` `timeout` instead, also in the `error` event of streamed queries, and exclude `model_rejected` from automatic retries. AWS credentials that cannot be obtained still answer `500` `pipeline`. See [POST /query](docs/api.md#post-query).
   - Multipart uploads must send `document_id`, `doc_type`, `collection` and `metadata` as form fields, each at most once. The same names in the query string, and repeated fields, return `400`. See [multipart uploads](docs/api.md#variant-b-multipart-form-upload).
   - `HTTP_WRITE_TIMEOUT` now starts with the response, so proxy and load balancer timeouts must cover the request body, the work before the response and that timeout. See [query and proxy timeouts](docs/deployment.md#query-and-proxy-timeouts).
   - Deletions with `AUTHZ_MODE=grants` must send the document's incarnation in `X-Document-Incarnation`, also on retries; without it, deleting a live document returns `428`. They also need activated checkpointed deletion, which 0.2.0 did not require. If a corpus already uses grants and has not activated it, deletions return `412` until the schema owner does. Activation is one-way; do it before reopening traffic, while the 0.2.0 processes are still stopped. See [grants cutover](docs/deployment.md#grants-cutover).
6. Take fresh source snapshots for unapplied grant batches and refresh pending imported assignments once, as [upgrade the source version](docs/grant-catalog.md#upgrade-the-source-version) describes, then resume the paused jobs.
7. Replace the stored documents that need the new behavior. The upgrade does not extract, chunk or embed stored documents again. Upload each of these documents under a new `document_id`, and delete the old one once the new one has completed:

   - Documents uploaded while the session client encoding was not UTF8. These must be replaced (see the client encoding entry under Fixed).
   - PDF files, because the extracted text of most of them changes (see the PDF extraction entry under Fixed), and Word files, to apply the new text layout.
   - Documents that contain both HTML and Markdown code, to keep the code.
   - Text in scripts without spaces between words, to correct its quality labels. A new vector generation written by `make reindex` corrects them too.

   Uploading the same file again does not replace the stored document. If its extracted text changed, as for most PDF files, an upload under the existing `document_id` returns `409`, also as a retry of a failed document, and an upload without an ID stores a second document. Do not upload a folder of stored PDFs again without IDs: nearly all of them would be stored a second time. If the extracted text did not change, an upload under the existing `document_id` matches the stored document and does not rebuild it, and an upload without an ID can return the stored document's ID. Deleting first and reusing the ID can return `409`, because a deletion can keep the ID [reserved](docs/api.md#id-only-deletion-across-activation). See [document identity](docs/api.md#document-identity).

New settings are optional, and no setting was removed or changed its default: `DATABASE_SCHEMA`, `DOCUMENT_SETS_ENABLED` with `DOCUMENT_SET_MAX_MEMBERS` and `DOCUMENT_SET_MAX_BATCHES`, `PRESERVE_SOURCE_LINE_BOUNDARIES`, `SYNTHESIS_MAX_OUTPUT_TOKENS`, `OPENAI_CHAT_SAMPLING`, `OPENAI_CHAT_TOKEN_LIMIT_FIELD`, `BEDROCK_PRIMARY_SAMPLING` and `BEDROCK_FALLBACK_SAMPLING`. The durable writer barrier stays disabled until the schema owner enables it; grant the [writer operation functions](docs/grant-catalog.md#writer-operation-grants) of migrations 045 and 050 first.

Two provider behaviors also differ from 0.2.0 with unchanged settings. With the default `auto` of the Bedrock sampling settings, requests to some models no longer carry `topP`, or carry neither sampling parameter (see the Bedrock synthesis entry under Fixed). An ARN that does not name its model still gets both; if the model accepts fewer, set the value it accepts ([Bedrock sampling parameters](docs/deployment.md#bedrock-sampling-parameters)). Ingestion and reindex staging wait when an OpenAI-compatible embedding server limits the rate. The waits count against `INGEST_JOB_TIMEOUT` and the reindex `-timeout`, and refused staging requests count against `-max-embed-calls`, so raise these limits for large documents ([OpenAI-compatible providers](docs/deployment.md#openai-compatible-providers)).

Migrations cannot be reverted; only a backup taken before them restores the 0.2.0 schema. 0.2.0 binaries start on the upgraded schema and skip versions they do not embed. Before starting them, disable the writer barrier with an empty journal ([roll back](docs/deployment.md#roll-back-or-recover-a-database)). While they run, keep PostgreSQL vector writes and generation creation paused (039), set `PDF_LAYOUT_MODE=plain` and keep a layout-capable 0.3.0 worker until queued layout jobs drain (040), use the 0.3.0 maintenance executable for staging and its recovery or leave them disabled (041), suspend hosted scoped backfill on corpora with hosted manifests (044), and keep the grants that older replicas use (034 and 037).

### Documentation

- The schema migrations table in the configuration guide lists every migration again.
- The short unit suite command in the development guide also tests the CI race reporter, which Go's `./...` pattern skips.
- Clarify the public probes and the optional metrics listener in the security policy.
- Document the metadata fields Pinecone must index for hosted search and cleanup, with an opt-in selective-index staging check that pins both index descriptions to the public controller.
- Document the reference pgvector document-set recall results: no set-scoped sample ran on the HNSW or IVFFlat index, exact plans at k=50 exceed a 50 ms p95 from 10,000 members, and the published exact-search cutoff is 0.
- Document column-restricted `SELECT`, `INSERT`, and `UPDATE` privileges for the new pgvector layout provenance columns and fresh-generation backfill guidance.

### Added

- `SYNTHESIS_MAX_OUTPUT_TOKENS` raises the output token limit of generated answers, so that a model that reasons first has room to write its answer. The default of 1024 sends the same requests as before. Under strict synthesis budgets the limit is reserved from the context window, and startup rejects a value above a reachable model's maximum output. Streams from OpenAI-compatible servers may grow with the limit, but not beyond 4 MiB of answer text, and the log names the limit when a model spends it without writing text.
- `OPENAI_CHAT_SAMPLING` and `OPENAI_CHAT_TOKEN_LIMIT_FIELD` let OpenAI-compatible chat requests omit `temperature` and carry the answer token limit in `max_completion_tokens`, for models that reject `temperature` or `max_tokens`, such as some OpenAI reasoning models. The defaults send the same request as before. Tracing records the chat request temperature only when it is sent.
- `BEDROCK_PRIMARY_SAMPLING` and `BEDROCK_FALLBACK_SAMPLING` choose whether Bedrock synthesis requests to each model carry `temperature` and `topP`, for model identifiers that do not name their model, such as application inference profile and Provisioned Throughput ARNs.
- CI builds the Docker `test` and `lint` stages, so a change to their commands runs before merge.
- Optional `DATABASE_SCHEMA` binds metadata access, writer admission and freeze to one named PostgreSQL schema regardless of the login's search path; the server, the maintenance commands and the end-to-end simulation read it, and pooled connections recheck the schema when acquired, which replaces the liveness ping of idle connections unless `pool_ping_timeout` is set. With it set, a connection failure at startup, in grant-catalog, in document-sets or when a pooled connection is opened later, including one while a new connection reads its current schema, reports its failure class and SQLSTATE instead of a metadata schema refusal, as it does without the setting.
- Chat token counting is checked against split boundaries and token counts recorded from tiktoken 0.14.0 for `cl100k_base` and `o200k_base`.
- The hosted race report uses bounded temporary storage to retain full failure diagnostics within its disk budget. It reuses that storage from completed successful diagnostics and from a failed package's test and package output once its diagnostics are written, so cumulative output can exceed the spool limit when live output fits, and after a diagnostic storage failure it keeps failure output while later passing tests write output.
- Read-only PostgreSQL durability preflight for writer sessions and a designated synchronous physical standby.
- Opt-in `PRESERVE_SOURCE_LINE_BOUNDARIES` stores the source line and paragraph boundaries of each chunk for internal layout-aware retrieval (migration `046_chunk_source_line_boundaries.sql`); diverse context selection reads them.
- An opt-in durable maintenance writer barrier prevents vector freeze while deletion or hosted reconciliation operations are unsettled (migration `045_vector_writer_operations.sql`). Migration `050_vector_writer_attempts.sql` makes the barrier record every provider request of an operation before it is sent, with the provider, the Pinecone namespace, a sequence number and the reply outcome (rejected, acknowledged or unconfirmed), plus the S3 request identifier. An operation that ends unsettled releases its journal row and keeps it until it is resolved. An operation whose finish write fails releases its row too, and an attempt whose registration commit fails is recorded as rejected after the release, so neither needs the manual procedure when nothing else blocks settlement. With the barrier enabled, admission refuses a writer login that lacks `vector_writer_operation_attempt`, `vector_writer_operation_attempt_reply` or `vector_writer_operation_release` and names the missing grant. Each provider request adds two short commits while the barrier is enabled, and nothing changes while it is disabled.
- With `INDEX_VISIBILITY_MODE=lsn` and the durable writer barrier enabled, guarded Pinecone deletes, including those from `make reconcile`, use the HTTP data plane and record the request sequence number in the writer journal.
- `make reindex ARGS="-settle-writers -apply"` removes released writer journal rows whose attempts were all rejected, acknowledged by S3, or acknowledged by Pinecone with a sequence number that the pinned host has indexed; without `-apply` it only lists them with the reason each remaining row is kept. A pass reads up to 10,000 rows in pages of 1,000 (migration `054_vector_writer_settlement_pages.sql`) and reports `next_settle_after` when more remain; `-settle-after` continues from that position, so rows kept for the manual procedure do not hide newer ones. `-freeze -apply` runs the same pass first and never fails because of it.
- An opt-in pgvector document-set recall evaluation for precomputed embeddings, with HNSW and IVFFlat comparisons and an exact-scope threshold rule. It classifies each cell by the plans its samples ran, reports an index that no set-scoped sample with eligible chunks used instead of failing, checks that plans without the index return the exhaustive top k, and states the reason for its exact-search cutoff.
- Vector reindex supports tagged documents in both directions between Pinecone and PostgreSQL, including retrieval and checkpointed deletion after PostgreSQL cutover.
- Opt-in subject-bound document sets (`DOCUMENT_SETS_ENABLED`, `DOCUMENT_SET_MAX_MEMBERS`, `DOCUMENT_SET_MAX_BATCHES`, migration `031_document_sets.sql`, `scripts/document-sets`). Under `AUTHZ_MODE=grants`, `POST /query`, the Go client and the stdio query tool accept an optional `document_set_id` that narrows a query to an immutable, expiring selection of up to 100,000 documents owned by the authenticated subject. A reference grants no access, an unusable one returns one uniform `404`, and pgvector joins the set before ranking while Pinecone partitions the authorized incarnations within a total search budget.
- Opt-in `make reconcile ARGS=-superseded-unrevisioned` finds and removes bare Pinecone vectors superseded by an active hosted manifest, with a durable cleanup journal (migrations `033_active_vector_cleanup.sql` and `042_active_cleanup_sender.sql`) protecting the writer freeze during apply. It splits oversized exact-ID fetches and checks the namespace of each reply before deleting vectors from the page, and its recovery requires confirmation that the recorded sender has stopped and that the provider requests for the matching reservation have settled.
- Each CI race job prints its runner's CPU model before its tests, so PostgreSQL store shard times can be compared by runner class.
- A CI benchmark of the race reporter's memory reads each reporter process's own peak resident set size and reports the bytes the reporter allocates for 16 MiB and 128 MiB streams. It counts the bytes in a separate process with the collector off, so they vary much less between runs than its peak resident set size.

### Changed

- On Linux, each PDF, DOCX and DOC extraction child has a hard memory limit, and a document that needs more returns 422 `unparseable`. Size containers to at least `base + EXTRACT_CONCURRENCY × (EXTRACT_MEMORY_LIMIT_MB + 320 MiB)`. When upgrading, keep `EXTRACT_MEMORY_LIMIT_MB` at least three times `MAX_UPLOAD_BYTES` in MiB; below that, large uploads can return 422 `unparseable`, and the server logs a warning at startup.
- A PDF whose Unicode font map gives more than 8 bytes of text for one character code in literal notation returns 422 `unparseable`, as it already did in hexadecimal notation. So does a PDF with more than 8 filters on a content stream or font map, or with a font map that opens more than 16 resources.
- Update the PDF library. Some Chinese, Japanese and Korean characters, 40-bit encrypted files and ASCII85 streams that were misread are now read correctly.
- A query answers `502` `model_failed` instead of `500` `pipeline` when the synthesis or embedding provider fails without refusing the request: an error answer such as HTTP 424, 500 or 502, a failed connection, an unreadable answer, or a response stream that reports an error or ends early. A streamed query's `error` event carries the same code. Retries of `502` can succeed for `model_failed`, but not for `model_rejected`.
- A query whose synthesis or embedding request the model provider refuses, for example because of an unknown model identifier, an unsupported parameter, a missing permission or invalid credentials, answers `502` `model_rejected` instead of `500` `pipeline`, and a streamed query's `error` event carries the same code. Throttling and exhausted quota keep `503` `upstream_throttled`. AWS credentials that cannot be obtained, for example from an instance metadata service without a role, STS or a container credential endpoint, keep `500` `pipeline` whatever that service answers, because no request reaches the provider. A query answered with `model_rejected` keeps failing until the configuration changes. Failed queries are logged with the answer's error code in `api_error`.
- Multipart uploads with the service token read `document_id` and `doc_type` only from the multipart body, as uploads with a subject already did, and a query parameter named `document_id`, `doc_type`, `collection` or `metadata` now returns 400 `<field> must be sent as a form field` for both kinds of upload, even with an empty value and before the upload takes a slot. Uploads with a subject ignored such a parameter, and uploads with the service token used it up to 0.2.0, so a caller that sent `document_id` or `doc_type` in the query must send it as a form field. A repeated `document_id` or `doc_type` field or a second `file` part now returns 400 instead of using the first. A repeated `metadata` field, which already returned 400, reports `metadata must be supplied at most once`. Send each field once as a form field.
- Fuzz runs minimize each new interesting input for at most ten executions, so hosted runs spend their budget on new inputs; `FUZZMINIMIZETIME` overrides the bound.
- With `SYNTHESIS_CONTEXT_POLICY=diverse` and `PRESERVE_SOURCE_LINE_BOUNDARIES`, diverse selection treats spaced page ranges, word and spaced totals, framed footers and dash-framed labeled pages, bare CJK page counts and `共…页` totals after a slash or comma, and spaced copyright ranges as incidental when stored line boundaries show the line holds only such references. A reference line may end with one period. With this pair of settings the source line lookup runs before selection instead of after it. A capitalized word that opens a sentence on the next line, such as `A new` or `Ms. Rivera`, ends a reference line even when it spells a unit symbol.
- With `preserve_code`, indented code blocks and code inside block quotes are preserved, and an answer longer than 64 KiB or nested more than 32 containers deep is returned unchanged without citations.
- Updated root Go module dependencies (AWS SDK v2 clients v1.49.0, OpenTelemetry v1.48.0, `github.com/moby/moby/client` v0.6.3, `golang.org/x/sys` v0.51.0, `regexp2` v2.14.0, MCP Go SDK v1.9.0, `moby/api` v1.57.0 and `mscfb` v1.0.10) and `tools/diagrams` (`golang.org/x/image` v0.48.0), pinned the runtime image to Alpine 3.25.0, and updated GitHub Actions pins (`actions/setup-go` v7.1.0, `github/codeql-action` v4.39.5, `actions/dependency-review-action` v5.0.1 and `ossf/scorecard-action` v2.6.0).
- Delegated trust-file checks can proceed independently while another check reads unchanged trust data.
- Hosted and memory queries take one PostgreSQL snapshot before searching to validate historical vector hits (migration `027_untagged_vector_stamps.sql`).
- PostgreSQL vector storage (`chunk_vectors` and `chunk_vectors_<generation>`, migration `039_vector_layout_provenance.sql`) now persists and returns ordered PDF layout provenance (`pages`, `table_ids`, `row_ids`) from completion, approximate and exact search, internal vector fetches, and `make reindex` verification, omitting empty or legacy `NULL` fields. Opening a PostgreSQL vector generation rejects missing, invalid or unenforced layout provenance checks before accepting a target.
- Grants cutover preview and activation require checkpointed deletion to be activated first (migration `038_grants_require_deletion_activation.sql`). Existing grants corpora retain their mode when upgraded.
- Grants-mode deletion of a live or deleting document requires its original incarnation and an active checkpointed-deletion marker. Inaccessible or absent documents retain private `404` responses unless an active owner retries with a matching finalized receipt.
- Scoped original-file signing uses advisory locks after checkpointed deletion activation and retains the mandatory allow audit (migration `034_scoped_file_advisory.sql`).
- Authorized pgvector retrieval and document-set creation check grant catalog access per document: document-set queries start from the set's members, set creation from the requested documents, and hit visibility checks, previews and document allowlists from the documents they name, instead of listing every document the principal may read; unrestricted reads no longer sort and group them. PostgreSQL migration `052_grant_catalog_access_per_document.sql` replaces `grant_catalog_document_access`, `grant_catalog_document_set_readable` and the set creation function in place, with identical rows, results and privileges.
- The check for an empty readable scope no longer sorts the principal's documents. Migration `053_grant_catalog_principal_indexes.sql` adds two grant catalog indexes; writes to those tables wait while it builds, and so do authorized searches when it is applied together with migration 052.

### Fixed

- Default PDF extraction reads Form XObjects, text shown with the `"` operator, pages with inline images and documents with hundreds of pages in one page list. A page that cannot be interpreted now fails the upload with 422 `unparseable`; it was dropped without notice before. Text from composite fonts without a Unicode map is left out instead of stored as unreadable characters, so a PDF with no other text returns `no_text` or goes to OCR where image-only OCR is enabled, and a warning reports pages where that was all the text. Both PDF extraction modes keep the word and line breaks that a page shows by position: words no longer run together when a PDF writes gaps as `Td`, `TD`, `Tm` or `TJ` moves or split where a new text object continues a line, and a raised or lowered number, such as a note mark after a year, stays apart from the number before it. The extracted text of most PDFs changes: stored documents keep their text, a new upload of such a PDF with its `document_id` returns 409 `conflict`, and one without an ID is stored and embedded as a second document, so uploading a folder of stored PDFs again duplicates nearly all of them. The upgrade steps describe how to replace a stored document.
- Vector reindex staging waits when an OpenAI-compatible embedding server limits the rate, with the same rules as ingestion, instead of ending the run at the first HTTP 429 or 503. A document with more chunks than the server accepts in one interval can now be staged within `-timeout`. Refused requests still count against `-max-embed-calls`, and a run stops with `embedding call budget` when the remaining chunks no longer fit.
- A document with more chunks than an OpenAI-compatible embedding server accepts in one interval is no longer marked `failed`. When the server answers HTTP 429 or 503, ingestion keeps the embeddings it has, waits for the time in `Retry-After` or with growing delays, and continues within `INGEST_JOB_TIMEOUT`. Documents that a server keeps refusing take longer to fail. Queries still send one request.
- A document with a chunk that an OpenAI-compatible embedding server refuses with HTTP 400, 413 or 422 fails at the first attempt instead of embedding the whole document again up to `INGEST_MAX_ATTEMPTS` times, as already happens with Bedrock. An answer with `Retry-After` is still retried, and so are refused credentials, missing permissions and unknown models reported with 401, 403 or 404.
- A query answers `503` `upstream_throttled` with `Retry-After: 2` when Bedrock is unavailable or the model is not ready, and `504` `timeout` when Bedrock or an OpenAI-compatible server reports a timeout (HTTP 408 or 504), instead of `500` `pipeline`. This covers query embedding, strict input counting and synthesis, and a streamed query's `error` event carries the same code.
- Chunks of Chinese, Japanese, Thai, Lao, Khmer, Myanmar and Tibetan prose are labeled `high` quality instead of `low`. Short labels, headings and contact lines in these scripts stay `low`. Stored labels change only when a document is deleted and ingested again or when `make reindex` writes a new vector generation, so results can mix old and new labels until then. Chunk text, embeddings and document identity are unchanged.
- Text and Markdown uploads that mention a PDF header in their first 1,024 bytes are accepted instead of returning 415 or 422, and DOCX files that store a PDF near their start are identified as DOCX. DOC files are treated the same way, and a ZIP file that is not DOCX and stores a PDF near its start returns 415 instead of 422.
- Plain text uploads are decoded in one pass that keeps at most 1,000,000 bytes of text. Refusing a 100 MiB UTF-16 upload takes about 5 MiB of additional heap instead of more than 900 MiB. Extracted text and errors are unchanged.
- Word extraction separates paragraphs with a blank line, so DOCX and DOC headings, list items and paragraphs reach the chunker as separate paragraphs instead of being joined with spaces, and cells of one DOCX table row are separated by tabs with one row per paragraph. Existing documents keep their stored text, chunks and vectors and are not re-extracted or re-embedded. Because the extracted text of most Word files changes, uploading one again under its existing `document_id` returns 409, also for a retry of a failed document, an upload without an ID is stored as a new document, and a file close to the 1,000,000-byte text limit can exceed it. See [document identity](docs/api.md#document-identity).
- DOCX extraction keeps equations as linear text, such as `E=mc^2` and `x=-b±√b^2-4ac/2a`, so documents that contain only equations no longer return 422 `no_text`, and positional tabs separate the text around them.
- DOCX extraction keeps superscript digits, and subscript digits after a number, apart from the numbers around them, so 10 with a raised 2 reads `10^2` instead of `102`, a note mark after a number no longer extends it, and a raised -19 reads `10^-19`. Chemical formulas such as `H2O` and ordinals such as `1st` keep their written form. DOC files still join these digits.
- Markdown code spans, fenced code blocks and type parameters such as `List<String>` are kept when a document also contains HTML. Existing chunks are unchanged, and uploading the same content again under the same `document_id` does not rebuild them; delete and ingest a document again to apply the change. Document identity is unchanged and nothing is embedded again by the upgrade.
- Bedrock synthesis requests to Anthropic Claude models carry only the sampling parameters those models accept: `temperature` alone before Claude 4.7, and neither `temperature` nor `topP` from Claude 4.7 on. Requests to Claude Opus 4.1, Claude Opus 4.7 and later models no longer combine parameters that the providers document as rejected, which failed every query. Requests to other models, including the default Nova and Llama models, are unchanged. Tracing records the request temperature only when it is sent.
- The end-to-end simulation fails the delete scenario when its follow-up query cannot be sent, answers with a status other than 200, or returns a body that does not decode, and fails any scenario whose response body does not decode. Before, the delete check and the `filter_doc_type` query checks could pass without inspecting a result.
- Vector reindex verification with `-apply` runs its read-only checks and opens the target and the current target before it revokes an earlier approval, so a drifted `-profile`, missing query encoder settings, an unconfirmed target write, a changed Pinecone host or a failing target open no longer revokes it. When the connection fails after the commit was sent, it reports that an earlier approval may already be revoked, or that a passing result may already be recorded, instead of a bare database error or an unrecorded result.
- PostgreSQL sessions always use the UTF8 client encoding, whatever the role, database or server default, so non-ASCII text is no longer stored double-encoded and its evidence is no longer dropped by the visibility check. On a UTF8 database, server-side byte counts now match the service's own. A connection that reports another client encoding is refused with a configuration error. On a database whose server encoding is not UTF8, such as LATIN1, PostgreSQL now converts text to that encoding: it rejects an upload with characters the encoding cannot represent, and byte limits count the server's bytes. Documents uploaded while the client encoding was not UTF8, which includes documents uploaded to such a database without `client_encoding=UTF8` in `DATABASE_URL`, must be ingested again.
- A `statement_timeout` set through the `options` connection setting or `PGOPTIONS` now replaces the 30-second default instead of being silently overridden by it.
- The end-to-end simulation reads `.env` as Compose does: a quoted value of another key that spans lines no longer fails the run or supplies `DATABASE_URL`, a setting after another key's closing quote on the same line is read, a key name that Compose rejects, such as text left after another key's closing quote, fails the run, whitespace that Compose skips after `=` in `DATABASE_URL` or `DATABASE_SCHEMA` fails the run as a space after `=`, an `export` followed only by whitespace other than a line break at the end of `.env` fails the run, and a backslash before a quote in a single-quoted `DATABASE_URL` is read as Compose reads it.
- With `SYNTHESIS_CONTEXT_POLICY=diverse`, a number that changes at the same surrounding text (for example the section identifiers in "Section 4.2 requires signoff. Appendix 5.1 remains in force." and its swapped counterpart) now keeps a similar passage in the context even when each digit run also appears elsewhere in the other passage. A changed sign before the number also counts. So does a value moved between a bare list item and a row with another label. Reordered clauses whatever the spacing around their punctuation, reordered items of labeled lists, also when several lists share values, rows that share their labels within each clause and the same values, rows reordered at the start or end of a passage, removed rows, rows whose surrounding words changed, numbers next to the start or end of a passage (unless the first and last rows swap their values), page references, copyright years, the separators of a year-first date, and spacing or dash edits keep the overlap penalty.
- Writer sessions, guarded legacy deletions, held releases, deletion activation, fixture document removals and exact-scope index initialization close a PostgreSQL session that pgx has already marked lost before they return, and pooled connections close it as soon as the pool drops the connection, so admissions, worker leases, writer freezes, deletion activation, claim retries and index builds no longer wait up to 15 seconds behind the old session's locks. A guarded legacy deletion, a generation fence step or ledger write, or a fixture document removal called with a context that is already canceled or past its deadline returns the context error and keeps its session; its locks are released when the session closes, not when its backend exits.
- `make test`, the vulnerability scan, the package builds in CI and CodeQL, and the Docker `test` and `lint` stages include the CI race reporter, so CodeQL also analyzes it, and a unit test fails when a root-module package outside `./...` is missing from vet, lint, tests, package builds or the vulnerability scan; the same check covers each nested module's CodeQL build and CI vet, lint, test and vulnerability scan, and a command that `cd`, `go -C` or a Dockerfile `WORKDIR` moves into another module no longer counts for the root module.
- `quarry-mcp` rejects a `quarry_query` `max_chunks` outside 0 to 100 with an argument validation error before calling the service, and the tool's input schema and the OpenAPI `QueryRequest` declare that range.
- `quarry-mcp` rejects a fractional value for `quarry_query` `max_chunks` or `quarry_list_documents` `limit`, including one that rounds to an integer in float64 such as `100.00000000000000001` or `1e-400`, with an argument validation error that names the argument instead of a Go decoding message.
- With `SYNTHESIS_CONTEXT_POLICY=diverse`, a count after `U.S.` or after dotted initials split across a line break, a possessive `'s.`, the German `Seite` meaning side or a `(c)` list marker, and a page number followed by a spaced unit or percent sign, stay meaning-bearing. In running text, `Seite` and a `(c)` without `copyright` no longer mark page or copyright numbers.
- Changing the active generation requires READ COMMITTED and, for any name other than `legacy`, a registered generation (migration `051_activation_switch_isolation.sql`), so a switch cannot rely on a registry row that changed after its snapshot or resolve an unregistered name through the legacy binding.
- Reindex and `make reconcile -superseded-unrevisioned -apply` end a lost generation fence session at the failing activation, staging, verification or cleanup step, and bound the rollback of every transaction on that session, so the generation lock and the vector state lock are released before the report is written.
- Tests that replace the default logger restore the standard `log` output afterwards, so later tests in the same package keep their log lines.
- The hosted binding deadlock test names the deadlock victim from either side's outcome instead of which one returns first.
- Reindex reports a closed output pipe on Unix as a write error and exits with status 1, keeping hosted drain diagnostics on stderr, and, when a report cannot be written, keeps the command's own error and names what staging, verification, a freeze, a thaw, an attestation or an activation already changed. It names the activated generation when only the report write fails after activation. When the activation report cannot be written, activation keeps its hosted-manifest refusal and reports the drain reason and the available counts on stderr. After an applied freeze, thaw or verification, errors also name what the command already changed when a later state read, scan or recording fails.
- The end-to-end simulation validates `DATABASE_URL` with the service's PostgreSQL client: a zero or negative `pool_health_check_period` fails with a configuration error instead of crashing, and a malformed or unreachable `DATABASE_URL` fails the run instead of being skipped; a quoted `DATABASE_URL` in `.env` is unquoted, and an unmatched quote or other unsupported `.env` syntax fails the run instead of connecting with PostgreSQL defaults; a UTF-8 byte order mark at the start of `.env` no longer hides the first setting, and a database setting written as `KEY:` or without `=` fails the run instead of skipping or unbinding the check.
- The end-to-end simulation reports a failed PostgreSQL query or scan as `document query failed` with the SQLSTATE or failure detail. A missing row is retried once. A failed read after a pending status fails the check before it evaluates the refreshed status and `doc_type`. The check keeps the cancellation cause and reports server and driver errors by failure class and SQLSTATE, without the server's message or the user, database or address.
- PostgreSQL startup returns when its deadline expires or it is canceled while reading password, service or TLS files.
- With `preserve_code`, code is located with CommonMark block structure, so fences in list items, after indented code and in marker-only list items no longer hide later citations or expose code to cleanup. A carriage return alone also ends a line.
- Held deletion release no longer takes the admission lock and, while the durable writer barrier is disabled, updates its receipt on a dedicated session, so a writer freeze started during the release waits for it instead of stalling until timeout.
- PostgreSQL rollback is bounded, so a stalled rollback closes its connection instead of keeping it and its locks indefinitely, and each call returns its original error. The bound is five seconds for document deletion, file signing, deletion activation, legacy cleanup reservations, schema migration, vector table setup, vector and chunk writes, corpus, inventory, read-scope, search and evaluation reads, grant imports, grants activation, document set creation and document set purges; for quarantine, writer freeze, evaluation fixture reconciliation and generation registration after taking the admission lock; and for evaluation fixture deletion and vector generation pinning after locking the vector state. It is three seconds for ingest admission, lease claims, completion, release, retry and failure, OCR text persistence, mixed and layout PDF OCR lease-window, provider-start and checkpoint writes, the vector manifest and vector mutation claims of ingest jobs, vector reindex activation, and held deletion release finalization, where a stalled connection can no longer delay claim cleanup and a writer freeze indefinitely.
- Vector generation commands release their PostgreSQL fence immediately when a commit, lock or cleanup response is lost.
- PostgreSQL scoped metadata backfill takes the writer barrier in each publication transaction instead of holding it for the whole pass, so verification can finish during a writer freeze. Resuming the pass after thaw publishes the documents that stayed quarantined.
- Scheduled fuzzing includes the CI race reporter's fuzz targets and keeps their failing inputs.
- The CI race job runs its PostgreSQL and pgvector services without crash durability so the PostgreSQL store tests stay within the per-binary time limit.
- The CI race suite runs the PostgreSQL store tests in three shards, one in the module race job and two in jobs of their own, and the required race check passes only when all three jobs pass, so the store tests stay within the per-binary time limit on slower runners.
- `quarry-mcp` no longer exits when a client calls a tool with `"arguments": null`; the call is handled like an empty argument object, so `quarry_list_documents` uses its default page size and tools with required arguments return a validation error.
- With `preserve_code`, citations after a top-level code block are no longer hidden by an earlier fence-like line indented four or more spaces.
- The CI race report validates `-slowest` as a nonnegative integer in both modes, exiting with status 2 before reading input instead of panicking in default mode.
- The CI race report keeps each test, package and build name and each cache state in one table cell or list item: pipes, backslashes and other Markdown syntax are written as character references, web addresses in names are no longer turned into links, and line breaks show as a visible `\n` or `\r`; a list item no longer starts a heading, a nested list, a code block or a thematic break.
- The opt-in `diverse` context policy no longer treats negator substrings inside common Korean, Chinese and Japanese words, or numbers in compact page references and copyright years, as meaning-bearing changes, so near-duplicate passages no longer displace a second required fact.
- With `SYNTHESIS_CONTEXT_POLICY=diverse`, Korean `안` and `못` and Japanese `ない` lift the overlap penalty only with predicate evidence, so lexical paraphrases such as `상자 안`/`상자 내부` and nouns followed by the copula, as in `상자 안 내용이다`/`상자 내부 내용이다`, and `もったいない`/`惜しい` keep it. A Korean negator needs a supported predicate ending or a matched deletion in the other excerpt, including casual endings such as `가` and attributive forms such as `못하는`, and a Japanese one needs the matched affirmative counterpart of its ending in the plain, polite `ます` or `て` form, including `いって` for `いかないで` and `去って` for `去かないで`, or `いい` for `よくない`.
- A migration that fails on a deadlock or lock timeout, including the column preparation for migrations 003 and 004, keeps its PostgreSQL error code and tells the schema owner to pause conflicting metadata activity and rerun it. The deployment guide describes the recovery for migration 048.
- PostgreSQL migration `049_active_vector_binding_guard.sql` refuses direct edits that change an active vector route in place: rewriting or clearing the recorded physical legacy binding, shadowing it with a registry row, and updating, renaming or deleting the active registry row. Exact attestation, unchanged retries, first Pinecone binding and activation of a separate generation keep working, and the first PostgreSQL binding still requires a drained hosted journal.
- The CI race report no longer mistakes test diagnostics for cached package results.
- The CI race report retains unfinished test output when a compiler failure shares the package name.
- The CI race report shows package failures even when diagnostics mention `[no test files]`.
- Vector reindex activation reports readiness blockers before scanning the corpus, reports unsettled freezes and live ingestion jobs before applying, and reflects blockers found under the database lock.
- The CI race report prints each shared compiler diagnostic once, preserves standalone build failures, and flags expected packages with missing results.
- PostgreSQL client startup returns a configuration error before opening the pool when the effective health check interval is zero or negative.
- Held deletion release recovers claims left by lost commit replies.
- `make cleanup IDS="--release-held ..."` releases an exact legacy Pinecone hold without contacting Pinecone.
- Vector reindex validates Pinecone chunk positions before copying vectors or accepting verification evidence.
- Vector reindex rejects same-space verification seeds whose source identity disagrees with the canonical chunk.
- The diagram generator rejects ambiguous placement JSON and names the source file in its error.
- Scoped Pinecone backfill verifies and labels the active hosted revision before publishing imported grant readiness (migration `044_hosted_backfill_snapshot.sql`).
- The CI race report preserves test-attributed timeout stacks and diagnostics from interrupted packages.
- PostgreSQL vector cutover reports outstanding hosted manifests and cleanups (migration `047_hosted_manifest_cutover_guard.sql`) and waits for them to drain on the original Pinecone source.
- Serving startup, cleanup startup, and registration refuse to first route the legacy generation to PostgreSQL until outstanding hosted manifests and cleanups drain (migration `048_hosted_manifest_legacy_binding_guard.sql`).
- With `SOURCE_UPLOAD_JOURNAL=true`, owned multipart uploads journal each incarnation-scoped original before writing it, so reconciliation can reclaim originals that acceptance never adopted.
- Vector reindex inventory includes documents marked `deleting` or blocked by a deletion receipt in `documents.deleting_or_held`.
- Grant catalog source versions stay stable across unrelated schema and bookkeeping changes (migration `043_grant_catalog_stable_source_version.sql`).
- Pinecone queries in grants and service mode can retrieve scoped documents with an active hosted vector revision without reindexing.
- Scoped Pinecone queries exclude hosted manifest vectors stamped with an unauthorized document incarnation before ranking.
- Pinecone fetch and search omit malformed PDF layout fields without dropping the chunk or its valid layout fields.
- Unscoped ingestion with hosted vector manifests can recover from an uncertain legacy vector upsert.
- Grants-mode document listings and status avoid retries for unrelated policy changes (migration `037_inventory_policy_revisions.sql`). A stream ends before releasing another batch when the caller's policy changes.
- Grants activation now waits for in-flight service-mode acceptance, claims and job publication (migration `036_corpus_writer_mode_lock.sql`).
- Grants-mode server fatal errors identify the failing stage while keeping underlying diagnostics private.
- Reindex staging recovery requires the pending write UUID (migration `041_generation_pending_write_id.sql`), preventing stale confirmations from clearing a later mutation.
- Without `DATABASE_SCHEMA`, reindex generation operations and writer thaw bind to the schema of the resolved writer gate when they take the generation lock, and name it in their vector state and generation registry statements; activation also reads running jobs and open deletions from it. A writer freeze reports a schema mismatch when a shadow table is already visible at its initial schema check, including on a fresh connection, and before publishing checks that the writer gate and vector state still resolve to the same corpus after the fixture check. Its fixture check reads the vector state, the target generation and the active fixtures from the schema the freeze publishes to, and activation checks fixtures against the vector state it has locked and reads the target and the fixtures from the same schema. A freeze refused because writers are already frozen for another generation names the generation recorded in the row it locked instead of reading the vector state again through the search path. A `vector_state`, `vector_generations` or `evaluation_fixtures` table placed ahead of the corpus on the search path, including one committed during a freeze, can no longer split an activation, a verification or a thaw between two schemas, change a freeze report or replace it with a database error, let a freeze or an activation proceed while active fixtures would lose their receipts, or refuse a freeze whose fixtures stay serviceable, and an operation refuses when the gate and the vector state resolve to different schemas.
- Explicit `local` requests and legacy `LOCAL` routes with `max_chunks` 1 or 2 answer from the routed document when it has that many matching chunks, instead of from higher-scoring chunks of other documents, and no longer search the whole scope again in that case. With `HOSTED_VISIBILITY_REFILL`, a top-up needed only because the visibility check removed routed chunks now counts against `HOSTED_VISIBILITY_EXTRA_REQUESTS` at these limits too. Results at `max_chunks` 3 or more are unchanged.
- Document routes use the canonical form of a `doc_id` path value: the service-token file route returns 404 instead of 500 for a `urn:uuid:` ID, and ID-only deletion returns `doc_id` as the canonical UUID rather than the path spelling.
- A multipart upload whose query string cannot be parsed returns 400 `invalid query parameters` before the upload is read, instead of `file field is required`.
- Exact-ID Pinecone fetches in the default `make reconcile` orphan scan and its retired-revision check, reindex copy and verification, and the server's hosted vector sweeper split a reply that exceeds the receive limit into smaller requests instead of failing. Reindex no longer re-embeds copyable vectors within `-max-embed-calls` when such a reply fails, and the sweeper deletes residue behind it again instead of deferring the revision with the same error on every pass.
- A response is no longer lost when the request body or the work before the response takes longer than `HTTP_WRITE_TIMEOUT`, which now starts with the first byte of the response. Uploads over slow links or with long extraction, JSON ingestion and queries whose bodies arrive slowly, and deletions longer than the write timeout took effect while the client saw a closed connection, and a retry without `document_id` could store a second document.
- An upload that is not accepted as a new document is answered before the service removes its source object from S3. The client no longer waits up to 10 seconds when S3 is slow, and a short `HTTP_WRITE_TIMEOUT` no longer loses the response. These responses close the connection. With `SOURCE_UPLOAD_JOURNAL=true` nothing changes.
- CodeQL also analyzes the `tools/diagrams` module, which the root module's package build does not reach, and a unit test fails when a nested module is missing from the analysis build.
- Grants replicas wait for a successful trust-file audit before accepting newly loaded or rotated keys.

### Security

- Fix GHSA-g9h2-mcrv-whc2: a caller with a valid service token or subject credential could upload a small crafted PDF that made text extraction allocate memory, or keep one CPU busy, without end. With default settings on a runtime that ends only the process that exhausted memory, the extraction child ended and the upload returned 422. Where the runtime ends all processes of a container together, which is the default for Kubernetes nodes on cgroup v2, the container restarted, and with `EXTRACT_ISOLATION=false` the server process ended. This release fixes two causes: loops in the PDF library, and a missing length limit in this service's check of PDF font maps. The updated library ends the loops, a font map can assign at most 8 bytes to one character code, the text of one operator is limited while it is decoded, and the hard memory limit under Changed stops an extraction child before the container limit when the container is sized as the upgrade notes describe. With `EXTRACT_ISOLATION=false` no memory limit applies to extraction; use that setting only for trusted documents. First fixed in 0.2.1.
- Update Go to 1.27.5 and `golang.org/x/net` to v0.64.0 to fix GO-2026-7037, GO-2026-7038, GO-2026-7039, GO-2026-7049, GO-2026-7051, and GO-2026-7052.
- PostgreSQL startup rejects a `DATABASE_URL` whose setting names are not identifiers joined by dots, such as a URI with an uppercase or misspelled scheme and a query string, instead of connecting to the default socket and sending the URI, password included, as a startup parameter name. It also rejects a connection keyword written in another case, such as `HOST` or `Password`, which pgx would otherwise send to the server as a setting, together with its value, a `statement_timeout`, `client_encoding` or `search_path` written in another case, and a setting given in two spellings, which made the session value unpredictable.
- PostgreSQL connection failures at startup, in maintenance commands, when a pooled connection is opened later, including the readiness probe, and when the writer barrier, generation fence, guarded legacy deletion or held deletion release opens its own session, report the failure class and SQLSTATE without the host, user, database or password from `DATABASE_URL`, including a failure during the metadata corpus check with `DATABASE_SCHEMA` set, which no longer repeats the server's message. A read or write that fails on an open connection no longer includes the local or server address and port. Startup configuration errors name the invalid setting without repeating the user, host, database or other connection string values.
- Bound operational error logs and trace errors in grants mode to prevent disclosure of document identifiers and input excerpts.
- Restrict the PostgreSQL serving audit writer to runtime actions and valid outcomes, reserving cutover and grant import events for operator transactions (migration `035_restrict_runtime_security_audit.sql`).
- Scoped deletion now checks PostgreSQL transaction status, server identity, and the exact receipt after an uncertain intent `COMMIT`. A confirmed commit resumes detached cleanup. A confirmed rollback or precommit failure preserves the existing cancellation and expiry responses. Unconfirmed commits and postcommit cleanup failures return a retryable `500` and record `commit_unconfirmed` and `delete_failed`, respectively.
- PDF layout jobs, including retries with saved checkpoints, wait for a worker with layout analysis support (migration `040_layout_pdf_claim_capability.sql`).

## [0.2.1] - 2026-12-21

### Upgrade from 0.2.0

No database migration and no new setting. Replace the image or binary and restart.

1. Size each container to at least `base + EXTRACT_CONCURRENCY × (EXTRACT_MEMORY_LIMIT_MB + 320 MiB)`, where `base` covers the server, buffered uploads and background ingestion. With the defaults (2 × 512 MiB) that is `base` plus 1,664 MiB. For a smaller container, lower `EXTRACT_MEMORY_LIMIT_MB` or `EXTRACT_CONCURRENCY`; otherwise the container can reach its own limit before a child reaches its hard limit.
2. Keep `EXTRACT_MEMORY_LIMIT_MB` at least three times `MAX_UPLOAD_BYTES` in MiB. Below that, large uploads can return 422 `unparseable`, and the server logs a warning at startup.
3. Each extraction child must be able to lower its own address space limit. If the runtime's process policy forbids that, PDF, DOCX and DOC uploads return 503 `unavailable`.
4. The upgrade does not extract stored documents again. The text of a few PDFs changes (see Changed). Uploading such a file again under its existing `document_id` returns 409 `conflict`. To store the corrected text, upload the file under a new `document_id`, then delete the old document once the new one has completed. Deleting first and reusing the ID can also return 409, because a deletion can keep the ID [reserved](docs/api.md#id-only-deletion-across-activation).

### Changed

- On Linux, each PDF, DOCX and DOC extraction child has a hard memory limit, and a document that needs more returns 422 `unparseable`. Size containers to at least `base + EXTRACT_CONCURRENCY × (EXTRACT_MEMORY_LIMIT_MB + 320 MiB)`. When upgrading, keep `EXTRACT_MEMORY_LIMIT_MB` at least three times `MAX_UPLOAD_BYTES` in MiB; below that, large uploads can return 422 `unparseable`, and the server logs a warning at startup.
- A PDF whose Unicode font map gives more than 8 bytes of text for one character code in literal notation returns 422 `unparseable`, as it already did in hexadecimal notation. So does a PDF with more than 8 filters on a content stream or font map, or with a font map that opens more than 16 resources.
- Update the PDF library. Some Chinese, Japanese and Korean characters, 40-bit encrypted files and ASCII85 streams that were misread are now read correctly.

### Security

- Fix GHSA-g9h2-mcrv-whc2: a caller with a valid service token or subject credential could upload a small crafted PDF that made text extraction allocate memory, or keep one CPU busy, without end. With default settings on a runtime that ends only the process that exhausted memory, the extraction child ended and the upload returned 422. Where the runtime ends all processes of a container together, which is the default for Kubernetes nodes on cgroup v2, the container restarted, and with `EXTRACT_ISOLATION=false` the server process ended. This release fixes two causes: loops in the PDF library, and a missing length limit in this service's check of PDF font maps. The updated library ends the loops, a font map can assign at most 8 bytes to one character code, the text of one operator is limited while it is decoded, and the hard memory limit under Changed stops an extraction child before the container limit when the container is sized as the upgrade notes describe. With `EXTRACT_ISOLATION=false` no memory limit applies to extraction; use that setting only for trusted documents.
- Update Go to 1.27.5 and `golang.org/x/net` to v0.64.0 to fix GO-2026-7037, GO-2026-7038, GO-2026-7039, GO-2026-7049, GO-2026-7051, and GO-2026-7052.

## [0.2.0] - 2026-11-26

### Upgrade from 0.1.0

1. As the schema owner, apply the pending PostgreSQL migrations `009` through `030` in order. Apply the [serving-role upgrade grants](docs/grant-catalog.md#upgrade-an-existing-serving-role) before starting upgraded processes. For hosted and offline vector stores, grant restricted serving logins execution of `document_deletion_active_shared` after migration 030 and before starting upgraded processes in either authorization mode. Admission that may select the tagged vector format uses the function even while checkpointed deletion is inactive.
2. Prepare callers to save each document's incarnation with `include_incarnation=true`. Pause mutations and retire pre-upgrade executables. Deploy 0.2.0 with the deletion marker unset. Settle or quarantine outstanding hosted effects by UUID, index and namespace before activation.
3. As the schema owner, run `make cleanup IDS=--activate-deletion`. Verify the mode on every replica and switch callers before resuming writes. After activation, retain the marker and deploy only compatible builds. See the [checkpointed deletion upgrade order](docs/deployment.md#upgrade-order).

If changing embedding models or vector stores, finish upgrading all replicas and workers before running `make reindex`. Stage the target, freeze writers and wait for quiescence, then catch up, verify and activate the generation. Deploy all replicas sharing the queue with the new generation and matching settings before thawing writers. See [changing models or vector stores](docs/deployment.md#changing-models-or-vector-stores).

### Added

- `make reconcile ARGS=-canonical-document-ids` rewrites hosted vector document IDs written in another UUID spelling, such as upper case, so allowlisted queries, deletions and backfills match them.
- Public `AUTHZ_MODE=service|grants` configuration switch (default `service`) activating per-subject tenant and document grant enforcement across HTTP data routes, `cmd/server`, the worker, Go client, and stdio MCP (`QUARRY_SUBJECT_TOKEN_FILE`).
- Existing restricted serving roles must receive EXECUTE on `grant_catalog_corpus_authz_mode()` after migration 029 and before upgraded processes start; see the serving-role upgrade procedure.
- Fenced corpus cutover in migration `029_authz_corpus_mode.sql` and `scripts/grant-catalog -activate-grants` (with `-dry-run`), enforcing corpus-mode parity on `/readyz`, HTTP routes, and database gates (`ErrAuthzModeMismatch`) while keeping unassigned historical documents quarantined and invisible in `grants` mode.
- Restricted PostgreSQL security audit table `grant_catalog_security_audit` (`SELECT`-only for `quarry_auditor`), mirroring policy catalog audit events and failing closed on missing trust audit or query/list/status audit writes.
- Benchmarks comparing `service` and `grants` authorization paths across scopes `0`, `1`, `10,000`, and `25,000` (`BenchmarkQueryHandlerAuthzModes`, `BenchmarkPGVectorAuthzModes`, and opt-in live `BenchmarkPineconeAuthzModes`).

- `make cleanup` lists held deletion receipts, quarantines absent UUIDs and releases verified holds, and `Client.ReleaseHeldOfflineDeletion` releases a hold on the offline service; see [quarantine and hold release](docs/deployment.md#quarantine-and-hold-release).
- Qualified document deletion for callers: `Client.DeleteDocumentIncarnation`, `UUID@incarnation` arguments for `make cleanup` and an optional `incarnation` for `quarry_delete_document`. An empty or malformed incarnation is rejected and never becomes an ID-only request.
- Legacy deletion reservations commit a durable receipt before ID-only cleanup mutates a vector store, so activating checkpointed deletion or losing a database session cannot let a replacement overtake the last call. The server and `make cleanup` enable them; see [legacy deletion reservations](docs/deployment.md#legacy-deletion-reservations).
- `make cleanup IDS="--activate-deletion"` is the only operation that activates checkpointed deletion. It is exclusive, waits for healthy ID-only cleanups, sets the database marker once and reports the recorded instant when repeated; see [activating checkpointed deletion](docs/deployment.md#activate-checkpointed-deletion).
- `GET /deletion-mode` and `Client.GetDeletionMode` report the mode recorded in the service's own database for operators and smoke checks. They only read; see [GET /deletion-mode](docs/api.md#get-deletion-mode).
- Queries with `include_citations` can set `preserve_code` to keep Markdown code unchanged and exclude bracketed numbers in code from citations, including through the Go client and MCP query tool.
- Opt-in revision-fenced hosted vector manifests (`HOSTED_VECTOR_MANIFEST`, disabled by default), durable write-intent and cleanup tombstone tables (`025_hosted_vector_manifest.sql`), lease-fenced revision activation, reader revision visibility gating, `quarry_hosted_vector_cleanups_total` metrics, and a leased background and `scripts/reconcile` cleanup sweeper (`HOSTED_VECTOR_SWEEP_*`, `HOSTED_VECTOR_DRAIN_DELAY`, `HOSTED_VECTOR_CONVERGENCE_DELAY`). Restricted serving logins need execution on `hosted_vector_revision_visible` after the migration, and only replicas that enable the flag need access to the new tables; see the [serving-role upgrade procedure](docs/grant-catalog.md#upgrade-an-existing-serving-role).
- A PostgreSQL grant catalog and operator import for staging tenant-bound document ownership and direct grants.
- Optional [Word binary stories](docs/api.md#word-binary-extraction) for `.doc` uploads.
- Optional [strict synthesis budgeting](docs/configuration.md#strict-synthesis-budgets) measures complete model input, reserves answer space and reports the measured input count.
- `DOCX_STORIES` lets deployments opt in to indexing DOCX headers, footers and comments.
- An internal owned ingestion path binds private documents, jobs, original objects and vectors to a verified tenant, owner and document incarnation, and a scoped backfill verifies historical assignments before they become readable. See [grant catalog](docs/grant-catalog.md#owned-ingestion).
- An internal authorized retrieval path confines every search, routing preview, model input and response to the verified principal's current grants on pgvector and Pinecone, and rechecks them before each disclosure, including server-sent frames (migration 026). Both paths are available only through internal entry points. See [grant catalog](docs/grant-catalog.md#authorized-retrieval).
- Internal scoped handlers authorize document inventory, status, assertion-bounded original-file signing and owner-only checkpointed deletion against the grant catalog. No public route enables them. See [grant catalog](docs/grant-catalog.md#scoped-document-operations).
- Staged delegated access-token verification with request-scoped subject credentials for the Go client and stdio MCP.
- Document status and inventory can include the ingestion-time index visibility observation and timestamp on request, with opt-in Pinecone serverless watermark checks.

- Opt-in evidence-based automatic retrieval routing (`ROUTING_POLICY=evidence`, `ROUTING_MARGIN`, `ROUTING_PROFILE_FILE`) using visible per-document score aggregation, entity ambiguity and exclusion matching, calibrated margins, and bounded `quarry_query_route_reason_total` metrics.
- `INGEST_CONTENT_DEDUP=off` lets deployments disable content matching across upload IDs and retain explicit UUID retries.
- Optional OCR of image-only PDF uploads through Amazon Textract (`OCR_PROVIDER=textract`, requires `S3_BUCKET`; migration 008).
- Opt-in page-aware OCR recovers scanned pages in mixed PDFs, including baseline, extended and progressive JPEG scans and ICC-based color spaces. Request recorded extraction coverage in document summaries with `include_pdf_coverage=true`.
- Opt-in Textract PDF layout and table extraction (`PDF_LAYOUT_MODE=textract`) preserving reading order, labeled table rows with merged headers, and document-scoped chunk provenance (`pages`, `table_ids`, `row_ids`).
- Optional PostgreSQL vector store (`VECTOR_STORE=postgres`, pgvector) that writes vectors in the completion transaction.
- The README shows release and Go reference badges and describes installing released artifacts.
- Queries report which retrieved chunks reached synthesis (`excerpt`, `truncated`) and, with `include_citations`, return citations checked against their excerpts.
- Opt-in semantic citation support reports calibrated claim assessments, cited evidence sets and citation coverage in generated query results.
- Queries and document listings accept a `collection` filter applied inside vector search; `make reconcile ARGS=-backfill-collections` labels vectors written before this release.
- `docs/openapi.yaml` describes the HTTP API in OpenAPI 3.1, and a test keeps it in sync with the router and handler types.
- Optional Bedrock Guardrails for answer synthesis (`BEDROCK_GUARDRAIL_ID`, `BEDROCK_GUARDRAIL_VERSION`), with the question and excerpts marked for prompt-attack and grounding checks.
- `POST /query` streams answers as server-sent events when the request accepts `text/event-stream`.
- Optional Bedrock reranking of retrieved chunks before synthesis (`RERANK_MODEL_ARN`).
- OpenAI-compatible chat and embedding providers (`LLM_PROVIDER`, `EMBEDDING_PROVIDER`, `OPENAI_BASE_URL`) for local or self-hosted models.
- Evidence-only queries return scoped excerpts without answer generation over JSON, SSE, the Go client and MCP.
- Pinecone queries can opt into bounded recovery of live chunks displaced by stale index hits.
- Optional source upload journal (`SOURCE_UPLOAD_JOURNAL=true`, migration 014) that records each original file's owner in PostgreSQL before it is written to S3, and `make reconcile ARGS="-source-uploads"`, which inventories and, with `-apply`, reclaims originals that no document adopted, including versions in versioned buckets, while preserving held versions and referenced objects.
- `make reindex` moves completed documents to a new vector target without changing document or chunk IDs: it inventories read-only by default, stages into a separate PostgreSQL table or Pinecone index with durable per-document checkpoints, reuses vectors only when the source target and profile are proven and recomputes the rest within a declared call budget, verifies key, scope, recall and latency criteria, and activates a generation under a writer freeze.
- `VECTOR_GENERATION` selects the vector target recorded for a migration and pins every replica of a shared ingestion queue to the active generation and its recorded profile (migration 016). While writers are frozen for a migration, ingestion and deletion return 503 `frozen`, and `make cleanup` and `make reconcile -apply` stop.
- Authenticated document status and inventory can include stable incarnations on request. [Document deletion](docs/api.md#delete-documentsdoc_id) returns `412` for reserved selectors and `400` for malformed queries.
- Optional embedding input profiles enforce model-specific allowances, split overlong ingestion chunks and reject overlong queries before embedding.
- Optional exact cosine search for small filtered pgvector scopes (`PGVECTOR_EXACT_SCOPE_MAX`, disabled by default) with bounded single-snapshot probing and `quarry_pgvector_search_total` metrics.
- The [evidence evaluation](docs/development.md#evidence-evaluation) replays a labeled fixture locally and compares scoped retrieval, answer support and index visibility against opted-in staging deployments with receipt-qualified fixture cleanup.
- Deployments can add fixed no-evidence translations through a [local catalog](docs/configuration.md#no-evidence-translation-catalog).
- Optional diversity-aware synthesis context selection (`SYNTHESIS_CONTEXT_POLICY=diverse`, defaulting to `ranked`) to reduce repeated passages and pack complementary evidence within `SYNTHESIS_CONTEXT_TOKENS`.

### Changed

- Guarded ID-only deletions, which legacy deletion reservations introduce, run on a PostgreSQL session outside the pool, so slow provider calls no longer hold pooled connections. A replica runs at most `LEGACY_DELETION_CONCURRENCY` of them (default a quarter of `pool_max_conns`, at least one), answers further requests with `503` `busy` and `Retry-After: 5` before it takes a lock or a connection, and the [connection sizing formula](docs/deployment.md#concurrency-limits) counts the extra sessions.
- **Breaking after activation.** While the database is inactive, bare `DELETE`, `make cleanup <uuid>` and the MCP tool keep addressing the live UUID. After an operator runs `make cleanup IDS="--activate-deletion"`, deletion of a live document requires its saved incarnation (`428` without it and `412` for the wrong lifetime). Subsequent admissions record incarnation-tagged vectors where supported. See [activating checkpointed deletion](docs/deployment.md#activating-checkpointed-deletion).
- Smoke tests that write documents require an activated target, check it through `GET /deletion-mode` before their first ingest, never activate it and remove only their own documents with a qualified request through the service; see the [staging procedure](docs/deployment.md#smoke-testing-a-staging-deployment).
- `make reindex` freeze, activation and inventory reports now include up to 20 document IDs of open deletion receipts blocking quiescence, and the [deployment guide](docs/deployment.md#changing-models-or-vector-stores) documents how to thaw, complete qualified retries and re-freeze.
- Deployment and grant-catalog documentation specifies the PostgreSQL privileges required by a non-owner `make reindex` maintenance login, including `EXECUTE` on `grant_catalog_document_tenant`, `ingest_jobs`, `evaluation_fixtures`, `document_pdf_extractions`, and pre-created or self-created generation vector tables.
- `DELETE /documents/{doc_id}` accepts `release_held=true` for offline hold release and rejects empty, repeated, malformed or non-literal values with `400`; see [document deletion](docs/api.md#delete-documentsdoc_id).
- Release archives are checked for platform coverage and package contents before publication. See [release packaging](docs/development.md#releases).
- PostgreSQL vector queries handle server query timeouts consistently across locales.
- `make cleanup` with `GO_RAG_FAKE_MODE` forwards each deletion once to the running service on `SERVER_PORT`, because that service owns the in-memory vectors.
- Local and scheduled fuzzing discover all active targets, and CI exercises them nightly.
- The file download API and Go client describe `expires_in` as the requested lifetime and explain why access can end earlier.
- The no-evidence answer follows `Accept-Language` for English, Spanish, Portuguese, French, German and Italian and sets `Content-Language`.
- Documentation keeps each operational fact in one document and links to it elsewhere.
- Synthesis context is selected by `SYNTHESIS_CONTEXT_TOKENS` estimated tokens and `SYNTHESIS_RELATIVE_SCORE_FLOOR` instead of at most 5 excerpts (8 for multi-part questions) cut near 1,200 characters.
- Synthesis excerpt selection now drops empty or control-only bodies before choosing the leading passage in every mode (returning `no_evidence` with zero synthesis calls, `chunks_used: 0` and empty `scored_chunks` when none remain), skips later candidates with `NaN` scores, stops adding zero-token fragments once the token budget is spent and caps output at 100 excerpts.
- Deployment documentation includes PostgreSQL connections in the cross-replica concurrency limits.
- Documentation diagrams animate one step at a time at a slower pace, keep each highlight lit before it fades, and pause briefly before repeating.
- The runtime image uses Alpine 3.24.4.
- Multi-platform image builds compile each target architecture on the build host instead of under emulation, and CI checks the executable, user, entry point and notices of both published platforms.
- AWS retries distinguish throttling from transient errors and honor service-provided retry delays.
- Textract OCR uses Smithy RPC v2 CBOR by default.
- PostgreSQL connections reload file-backed client certificates and keys on TLS certificate requests.

### Fixed

- Mixed PDF JPEG inspection skips bounded runs of extraneous non-marker bytes between segments (up to 64 bytes per gap and 256 bytes per image) instead of rejecting valid scans as `unparseable`.
- `preserve_code` citation cleanup tracks fence-like openers indented four or more spaces until their matching closing line and closes two- or three-space list-item fences across four- to six-space closing lines, preventing nested fence straddles from hiding later citations.
- Document deletion can checkpoint each external step under a durable, incarnation-qualified receipt before it removes the document, so a retry resumes the same lifetime instead of returning `404` or reaching a replacement. A database uses [checkpointed deletion](docs/api.md#checkpointed-deletion) only after explicit activation. Migration `023_deletion_predicates.sql` adds owner-defined predicates, and restricted serving logins need the [upgrade grants](docs/grant-catalog.md#upgrade-an-existing-serving-role) before they run upgraded processes.
- Ingestion checks the current document incarnation and lease before vector mutations. Queries validate the document lifetime before using search hits for routing or evidence.
- Failed-document retries respect the persisted ingestion queue limit.
- The API reference distinguishes JSON responses from streamed query answers and explains how callers recognize stream completion or interruption.
- Deployment prerequisites now follow the selected vector store, model providers and optional AWS integrations. Offline setup documents the database, embedding dimensions and multipart parser behavior.
- The ingestion and query sequence diagrams in the architecture documentation render again.
- The architecture documentation lists the tracing middleware in the request middleware order.
- Every Dockerfile base image is pinned by digest in the `FROM` line that uses it, so dependency scanners recognize each pin. The resolved images are unchanged.
- **Breaking:** Startup rejects `CHUNK_OVERLAP` above `CHUNK_TOKEN_SIZE/2`, which was previously accepted, and chunk output now grows linearly with document size. Chunks keep the source spacing between sentences instead of adding a space after full-width terminators such as `。`.

### Security

- In `AUTHZ_MODE=grants`, access logs log route templates rather than raw path identifiers, OpenTelemetry tracing forces content capture off and omits `document_id`, object storage errors/debug logs omit `s3_key`, and startup rejects incompatible debug/unsafe combinations (`GO_RAG_FAKE_MODE=true`, empty `SERVICE_TOKEN`/`SERVICE_TOKENS`, invalid JWKS/issuer/audience, `INGEST_CONTENT_DEDUP!=off`, tracing message content capture, or evaluation fixture prefixes).

- Build Quarry with Go 1.27.4 to fix GO-2026-6859 in the HTTP server.
- Update pgx to 5.13.0, which fixes GHSA-w9rp-vfrh-q8vv in row decoding.

## [0.1.0] - 2026-11-09

### Added

- OpenSSF Scorecard analysis publishes results for `main`, and the README shows CI, CodeQL, Scorecard, Go version and license badges with requirements, usage, configuration, operations, contributing and security sections.
- Ingestion accepts an optional `collection` that scopes content deduplication; document summaries report it (migration 007).
- Tagged releases publish archives for each command with checksums, third-party licenses and signed build provenance, and attest the runtime image; base images are pinned by digest.
- Optional OpenTelemetry trace export over OTLP/HTTP, including LangSmith, for requests, pipeline stages, model calls and storage operations; disabled by default and without message content unless enabled.
- `quarry-mcp`, a local stdio Model Context Protocol server for ingestion, queries and document management, and the `client` package, a typed Go client for the HTTP API.
- Fuzz tests cover format detection, document extraction, chunking, prompt sanitization, prompt markers and JSON request decoding, and run weekly in CI.
- Optional Prometheus-format metrics on `METRICS_ADDR` for requests, pipeline stages, ingestion jobs and routing modes.
- `make reconcile` lists, and with `ARGS=-apply` removes, vectors and legacy namespaces that no stored document references.
- Requests carry an `X-Request-ID`, accepted from callers or generated, that appears in structured access and panic logs; `LOG_LEVEL` sets verbosity.
- Multipart uploads accept UTF-8 and UTF-16 plain text (`.txt`, `.md`).
- `SERVICE_TOKENS` accepts several comma-separated tokens for rotation without downtime; tokens are trimmed and compared by digest in constant time.
- `GET /documents/{doc_id}` reports ingestion status, timestamps and the last error; `GET /documents` accepts `limit` and `after` and reports `status`, `chunk_count` and `created_at`.
- Use the AWS default credential chain when static keys are not configured, with optional `AWS_SESSION_TOKEN`.
- Multipart uploads accept a `metadata` form field.
- `GET /livez` and `GET /readyz`, with readiness failing during a configurable shutdown drain delay.
- JSON and multipart document ingestion with content deduplication, asynchronous processing and caller-supplied document identifiers.
- Text extraction, normalization, semantic chunking and chunk quality metadata.
- Local and global retrieval with document type filters, scored evidence and context-based answer generation.
- Document reference listing, deletion and temporary original-file downloads.
- Local offline mode, health probes and environment-based configuration.
- Automated checks, dependency updates, security analysis and version-tagged multi-architecture runtime images.

### Changed

- Ingestion waits up to `INDEX_VISIBILITY_TIMEOUT` (30 s by default) for new vectors to become searchable before marking a document completed.
- **Breaking:** `PINECONE_INDEX_NAME` has no implicit default and is required when external services are enabled; missing values prevent startup. Offline mode does not require it.
- The architecture, data model and repository layout diagrams are animated vector images with sequential flow highlights and reduced-motion support.
- Examples use the index name `quarry-rag`.
- `PINECONE_ENVIRONMENT` is ignored, is no longer stored in configuration, and emits a startup warning when non-empty.
- Logs use leveled JSON records with structured attributes; unused routing code was removed.
- The offline vector store rejects records the hosted index would reject (metadata above 40 KB, unsupported metadata types, mismatched dimensions).
- Use Pinecone API version 2025-10 through the v5 Go SDK; namespace operations share one connection.
- Uploads are identified by content as well as extension; mismatches return 415; extraction errors return fixed messages with a `code` field.
- LOCAL retrieval draws evidence from the routed document (named entity or best match) and tops up from the authorized scope when it has fewer than 3 matching chunks; explicit `global` skips the routing probe.
- Query failures return 504, 503 (with `Retry-After`) or 502 with generic messages; responses report `finish_reason`; HTTP server timeouts are configurable.

- AWS calls share one retry policy (`AWS_MAX_ATTEMPTS`, no client-side retry quota, `ModelTimeoutException` retried); embedding calls time out after `EMBED_TIMEOUT`.
- JSON requests with unknown fields or duplicate top-level keys return 400; labels are limited to 128 bytes without control or format characters; metadata is limited to 64 KiB and depth 8; `max_chunks` is capped by `MAX_CHUNKS_PER_QUERY`.
- `WORKER_QUEUE_SIZE` limits pending jobs (default 1000); identical in-flight submissions return the existing identifier with 202; resubmitting the content of a failed document retries it; source file upload failures return 503.

- Content deduplication applies only to requests without `document_id`; fingerprint lookup failures return 503.
- `allowed_document_ids` entries must be UUIDs (at most `MAX_ALLOWED_DOCUMENT_IDS`); an empty list returns the no-information answer without embedding or search; GLOBAL retrieval issues a single vector query.

- New documents are indexed only in the default vector namespace; per-document namespaces created by earlier versions are still removed on deletion.
- Database connections default to 16 pooled connections and a 30-second statement timeout unless `DATABASE_URL` sets them.
- Deleting a document with a stored file returns 503 when file storage is not configured; deletion continues after the caller disconnects; presigned downloads are served as attachments.
- Startup fails when the vector index dimension, metric or readiness does not match the configuration.
- Document labels default to `document` when omitted and are never inferred from content; migration 005 changes the database default without relabelling rows.
- Evidence-backed answers follow the question's language. Empty authorized results return a fixed English no-information answer without synthesis and with zero synthesis token usage.
- Blank content or queries, unknown retrieval modes, `max_chunks` outside 0–100, and trailing JSON values return 400.
- JSON bodies over 8,097,152 bytes for ingestion or 1 MiB for queries return 413. Ingestion retains its 1,000,000-byte decoded-content limit; the body allowance includes worst-case JSON escaping and metadata overhead.
- Extraction-limit failures return 422, including PDF text above 1,000,000 bytes, PDF work-budget exhaustion and DOCX document XML above 16 MiB.
- Document lookup and external deletion failures return 500 rather than a false missing-document or success result; already-missing vector namespaces are accepted on retries.
- Response snippets and document previews truncate at UTF-8 character boundaries.
- Startup rejects malformed numbers and booleans, unsupported synthesis policies and embedding dimensions, and values outside documented configuration bounds.
- Automatic retrieval falls back to GLOBAL if its similarity probe fails.
- The runtime uses numeric UID/GID 10001; local validation targets run on the host, and the Docker test stage runs the short suite without a Docker daemon.
- The deletion command requires explicit document UUIDs, accepts them through `make cleanup IDS="<uuid> ..."`, and reuses connections across documents.

### Deprecated

- The `neon` field of `GET /health`; read `postgres`.

### Fixed

- DOCX extraction keeps text around text boxes, avoids duplicated alternate content, supports strict Open XML and includes footnotes and endnotes.
- Panicking requests appear in the access log with status 500 when no response has started; aborted handlers are not reported as errors.
- Bound chunks by estimated tokens and 30,000 bytes, splitting unspaced scripts, long tokens and long sentences; stop emitting chunks that repeat only the previous chunk's overlap.
- Require `CHUNK_TOKEN_SIZE` to be at least 2, the minimum estimate for a non-dense character.
- Bound each query by `QUERY_TIMEOUT` and its synthesis call by `SYNTHESIS_TIMEOUT`, limit concurrent queries, and retry upstream calls in a single layer.

- `GET /documents` returns an empty array instead of `null` and streams large listings.
- Preserve superscripts, fractions, circled numbers and text between comparison operators during ingestion; keep carriage-return paragraph breaks; strip HTML only from documents that contain markup.
- Reject embeddings whose length differs from `EMBEDDING_DIMENSIONS`.
- Extract legacy `.doc` text through the document piece table, keeping accented and non-Latin characters and dropping field codes and binary noise; encrypted and pre-Word 97 files return 422.
- Retain source files for caller-owned documents with identical text and after uncertain acceptance results; bound acceptance independently of caller cancellation.
- Clear existing vectors before each ingestion attempt and again after document deletion; perform terminal cleanup under the live lease before recording failure.
- Reject NUL characters in document labels before storage.

- Persist accepted documents and their ingestion jobs in PostgreSQL before responding; jobs survive restarts, are retried with backoff under leases, and failures are recorded with `last_error`.
- Remove NUL characters from document content and reject them in metadata before storage.
- Embed chunks concurrently and process documents in parallel (`INGEST_WORKERS`).

- Keep caller-supplied document identifiers: identical resubmissions return the same identifier, conflicting content returns 409, malformed identifiers return 400, and existing documents are never overwritten.
- Restricted queries no longer lose authorized evidence to documents outside the allowlist.

- Apply each schema migration once under a PostgreSQL advisory lock and record it in `schema_migrations`, so concurrent replicas start safely and restarts take no table locks.
- Write vectors in batches of at most 100 records by default and 1.5 MiB with retries, so documents near the 1,000,000-byte limit no longer exceed the vector index request limit; reuse one index connection; fall back to identifier-based deletion when metadata-filter deletion is rejected.
- Wait for active requests and current ingestion attempts before closing stores; release unfinished leases at the shutdown deadline.
- Persist failure status with a bounded independent context after cancellation.
- Roll back failed chunk batches, refresh conflicting chunks, propagate metadata errors and isolate entity caches by database connection pool.
- Preserve DOCX text across formatting runs, bound PDF stream expansion, and retain chunk quality metadata without sharing mutable caller maps.
- Remove multipart temporary files and source uploads rejected by a full queue.
- Defer live-test deletion until asynchronous ingestion has stored the document.
- Report panic responses as JSON and log the status actually written.

### Security

- Upgrade `github.com/klauspost/compress` for GO-2026-6865, `golang.org/x/net` for GO-2026-6866 and GO-2026-6860, and `golang.org/x/crypto` for GO-2026-5932.
- Wrap retrieved excerpts in per-request markers, place the question before them, and strip invisible characters from stored chunks before synthesis.
- Stop logging query text; logs record its length and digest.

- Remove invisible Unicode format characters, such as tag characters and bidirectional isolates, from ingested text.
- Cache dependency checks behind `GET /health` so unauthenticated requests cannot multiply calls to the vector index, database or file storage.
- Apply document allowlists and type filters inside every vector query, including the routing probe, and derive entity routing only from authorized candidates.

- Remove the implicit `S3_BUCKET` default, verify bucket access and an optional expected owner at startup, and send the expected owner on storage writes.
- Exclude chunks of deleted, failed and unfinished documents from query results and answer generation.
- Reject DOCX, DOC and text extractions above 1,000,000 bytes and bound legacy DOC stream reads to the uploaded file size.
- Parse uploaded PDF, DOCX and DOC files in a separate process with time, memory and concurrency limits, so a malformed file cannot stop the service.
- Service token authentication for document and query routes, with startup checks that reject missing tokens outside offline mode.
- Document allowlists applied before answer generation for restricted queries.
- Upgrade affected dependencies to remove reachable vulnerability findings and enforce header, idle and request timeout boundaries.
