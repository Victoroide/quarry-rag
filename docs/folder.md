# Folder Synchronization

`quarry-folder` keeps the documents that Quarry stores for a folder in step with its files: it uploads new files, replaces changed and moved ones, and deletes the documents of removed files if you allow it. It uses the HTTP API and needs no access to the database.

It can also [copy a collection](#copy-a-collection) into a folder and from there into another installation.

`init`, `plan` and `apply` work with one folder and one collection. The program does not support `AUTHZ_MODE=grants`, because it needs document IDs of its own choice and document metadata.

## Install

```sh
go install github.com/Victoroide/quarry-rag/cmd/quarry-folder@latest
```

It is also in the [release archives](deployment.md#releases). To build it from the repository root, use `go build -o bin/quarry-folder ./cmd/quarry-folder`.

The program reads the address, the token and the time limit for one request from `QUARRY_URL`, `QUARRY_SERVICE_TOKEN` and `QUARRY_TIMEOUT`, with the same values as [`quarry-mcp`](configuration.md#mcp-server-environment).

## First Run

```sh
export QUARRY_URL=127.0.0.1:8081 QUARRY_SERVICE_TOKEN=dev-token
quarry-folder init --collection handbook ./handbook
quarry-folder plan ./handbook
quarry-folder apply ./handbook
```

- **`init`** writes the settings file `.quarry-folder.json` into the folder. It refuses a collection that holds other documents.
- **`plan`** shows what differs and changes nothing.
- **`apply`** makes its own plan and carries it out. It asks no question, so a scheduler can run it.

Options come before the folder. `quarry-folder help` lists them.

## The Collection Belongs to the Folder

Do not upload documents by hand into the collection of a folder. With the default [`INGEST_CONTENT_DEDUP`](configuration.md#environment-variables), an upload without a `document_id` can receive the ID of a document that has the same text in the same collection. If that is a document of the folder, it disappears for both when its file changes. `INGEST_CONTENT_DEDUP=off` avoids this.

Documents that do not come from the folder are counted in the output and never changed or deleted. A document belongs to the folder only if two things hold:

- Its metadata field `folder_sync` names the folder, the path and the SHA-256 digest of the file.
- Its ID can be computed again from this field, the collection and the document type. A copy of the field in another document is not enough.

## Settings File

```json
{
  "version": 1,
  "folder": "6194666f-370f-4a71-9373-817daa316df6",
  "collection": "handbook",
  "doc_type": "document",
  "metadata": {"department": "legal"}
}
```

| Field | Meaning |
|---|---|
| `folder` | Identity of the folder. It stays the same when the folder is renamed or moved |
| `collection` | Collection of the documents. After a change, the documents in the old collection stay and have to be deleted by hand |
| `doc_type` | Document type of every file. After a change, every file is uploaded again |
| `metadata` | [Metadata](#metadata) of every file. It cannot have the names `doc_type`, `source_file` and `folder_sync` |
| `text_encoding` | Optional. `windows-1252` is the encoding of all `.txt`, `.md`, `.markdown`, `.csv` and `.tsv` files that are not valid UTF-8 |
| `leave_out` | Optional. Up to 100 [patterns](#leave-files-out) for files and folders that are not synchronized |

**Files that are not UTF-8** are refused by the service unless `text_encoding` names their encoding. A file that is valid UTF-8 is always read as UTF-8. The program cannot see whether the name is right, so look at one of the documents. `plan` and `apply` count the files that are not UTF-8. The setting acts on uploads: a stored document stays as it is when you change it, until its file changes. A program from before `text_encoding` or `leave_out` refuses a settings file that has it, and changes nothing.

The file holds no secret and can be committed with the folder. It also shows that the folder is there: without it, for example because a disk is not mounted, `plan` and `apply` stop before they change anything.

If the file is lost, `init` refuses the collection and prints the values to repeat it with `--folder` and `--doc-type`. Add the metadata and `leave_out` again before the next `apply`. Without the metadata it removes it from the documents, and without `leave_out` it sends the files again that you left out. A new identity in another collection would store every file a second time.

## Metadata

A query can [filter by metadata](api.md#metadata-filters). `apply` sends the metadata of the settings file with every upload. When you change it there, `apply` changes the stored documents too, without uploading or embedding the files again:

- A new or changed field is written to the document of every file. A document that stays without its file, or an old version whose replacement failed, keeps its metadata.
- A field that you remove from the settings file is removed from the documents, if the program wrote it. Its names are in the field `folder_sync`.
- Fields that somebody else added to a document stay. If the settings file has a field with the same name, its value wins.
- A changed or renamed file is a new document with the metadata of the settings file only. Fields that somebody added to the old document go with it.

`plan` lists each document that needs a change, with the names of the fields. This needs version 0.9.0 of the service or later. With an older one, uploads still work, and each change is an error.

If somebody removes or changes the field `folder_sync` of a document, the program does not recognize the document. While its file exists, the next `apply` sends the file, receives the same document and writes the field again. If the file is gone or has other content by then, the old document stays in the answers, and you have to delete it by hand.

## Who May Write to the Folder

**Whoever can write to the folder decides what Quarry answers from its collection.** They can add, change and remove files, and the next run carries that over. The program cannot prevent it, and everybody who may upload to the collection can add to its answers too. Give write access only to people who may do this, also when they write through a shared disk or a pull request.

They can also change the settings file, and with it the collection in which your token replaces and deletes documents. To keep the other collections out of their reach, name the collection in the command. `plan` and `apply` then stop at a settings file with another one:

```sh
quarry-folder apply --collection handbook ./handbook
```

## Run It Regularly

Let the scheduler of the system start the program. Put the lines `QUARRY_URL=...` and `QUARRY_SERVICE_TOKEN=...` into a file that only the user of the job can read, here `/etc/quarry-folder.env`. The script then keeps them outside of the folder and of the command line:

```sh
#!/bin/sh
set -a
. /etc/quarry-folder.env
exec quarry-folder apply --collection handbook /srv/handbook
```

A run without differences sends no upload and no deletion, and two runs may overlap. Let the scheduler report an exit status other than 0: a file could not be processed, or somebody has to decide about a removed file.

**Run it in one place.** An old copy of the folder with the same settings file replaces newer versions by its old ones, until the program runs again in the right place. If a copy is to become a folder of its own, delete the settings file in it and run `init` with another collection.

## Which Files Count

PDF, DOCX, DOC, PPTX, XLSX, TXT, Markdown (`.md`, `.markdown`), [HTML pages](api.md#html-pages) (`.html`, `.htm`), [tables](api.md#csv-and-tsv-files) (`.csv`, `.tsv`), [e-mail messages](api.md#e-mail-messages) (`.eml`) and [OpenDocument files](api.md#opendocument-files) (`.odt`, `.ods`) count, in all subfolders and whatever the case of the extension. The speaker notes of a [PowerPoint file](api.md#powerpoint-files) become searchable too. So do hidden rows and columns of an [Excel or OpenDocument workbook](api.md#excel-workbooks); `apply` names their number behind the file, and that of hidden sheets, which are left out of the text. Behind a message, it names up to 20 attached files and counts the rest. They are not read.

A folder that was synchronized before its pages, tables, workbooks, messages or OpenDocument files counted gets them with the next `apply`. Those that somebody uploaded by hand stay beside them, so delete them.

**Update the service before the program.** A service that does not read tables or messages yet stores them as plain text. The first `apply` after its update sends these files again and then deletes the old documents.

These are skipped:

- Files of other types.
- Names that start with `.` or `~$`, and everything in such a folder.
- Symbolic links and special files, because a link can lead out of the folder.

These are errors for one file, and the others are still processed:

- A file above 20 MiB, or above `--max-file-bytes`. Set it to the [`MAX_UPLOAD_BYTES`](configuration.md#environment-variables) of the service if that is different.
- A file that changes while it is read. The next run sends it.
- An empty file, and any other file that the service refuses, such as a text or a page in an encoding that it does not read. The output names the file, and each run tries it again.
- A name that is not valid UTF-8, a path above 4096 bytes, and two names that differ only in their Unicode form.
- A file that cannot be sent within `QUARRY_TIMEOUT`, five times in a row. Raise it for large files and a slow connection.

Upper and lower case differ: `a.md` and `A.md` are two files.

## Leave Files Out

A file that the service refuses is an error in every run, so a scheduled `apply` ends with 1 and a new error is easy to miss. `leave_out` names files and folders that are not synchronized:

```json
"leave_out": ["prices/broken.xlsx", "old", "*-draft.docx"]
```

A pattern without `/` fits the name of a file or folder at every level. One with `/` fits the path from the top of the folder. `*`, `?` and `[a-z]` work inside a name, and `*` does not go over a `/`. Upper and lower case differ, as everywhere in the program. A name with accents fits in both of its Unicode forms, whichever one the settings file or the disk has.

| Pattern | Leaves out |
|---|---|
| `old` | Every file and folder named `old`, at every level |
| `/old`, `./old` | The file or folder `old` at the top of the folder only |
| `a/**` | What is in the folder `a` at the top, with everything below it. `a` itself stays |
| `prices/*.xlsx` | The workbooks directly in `prices` at the top |
| `old/` | Nothing: the program refuses it. Write `old`, or `/old` for the top |

A folder that fits is not entered. So a folder that cannot be read, or is very large, can be left out.

These patterns end `plan` and `apply` with 2 before any request, and the message names the pattern. Nothing is ignored in silence:

- An empty pattern, a pattern that ends with `/`, or one that has an empty part (`a//b`) or a part `.` or `..`. Only a leading `./` is allowed.
- `**` anywhere but as the last part after a folder. `**/old` is not needed, because `old` already fits at every level.
- A pattern that is malformed, such as `[a`, or has a backslash that does not escape one of `*?[]\`. Separate folders with `/`.
- More than 100 patterns, or a pattern longer than a path can be.

`plan` and `apply` list what is left out, and count it. With `--json`, `left_out` has the `path` and the `pattern` of each entry, and `folder` is true for a folder that was not entered. A pattern that fits nothing is named in the output, because it can be a typing error, and `--json` has it in `unmatched_patterns`. It does not change the exit status. A pattern also fits files that are skipped anyway, such as hidden ones, and then names them.

**A pattern alone never deletes a document.** A file that is left out counts as removed, also when it is still there. Its document is listed as `keep`, with the pattern, and stays until `--delete-up-to` allows its deletion, together with the other [removed files](#removed-files). This holds for a document that is still in processing or has failed too. Add the pattern, run `plan`, and then run `apply --delete-up-to N` with the number that the output names. A scheduled run that already has the option deletes such documents within its number.

## What `apply` Does

1. It uploads new, changed and moved files, one after the other. Each file is one document, also when two files have the same content.
2. It waits until the service has processed them.
3. It reads the collection and the folder again and changes the [metadata](#metadata) of stored documents.
4. It deletes a document only if the present content of its file is `completed`, under the same path or a new one. Until then, the old version answers questions. Directly before each deletion it looks at the file once more, and reads it again if its size and time are as before, so a replacement with the same size and time is seen too.

If a new version fails or is refused, the old one stays. A failed document is sent again once in each run. If a deletion fails with [checkpointed deletion](api.md#checkpointed-deletion), the output names the `X-Document-Incarnation` to repeat it with, because the document is no longer listed. After three such deletions in a row the run ends, because a store is probably not available.

The same file always gets the same document ID. A run that was stopped can be repeated, and two runs at the same time store no file twice. After 503, the program tries again until `--time-limit`, one hour by default; it can then need up to two more minutes to finish. Only a deletion that the service refuses because a store is not configured is an error at once. A later run continues.

A file that gets 503 with the category `queue`, such as a scan without room, goes behind the other files. The program waits when every file that is left, or 20 files in a row, were refused.

## Removed Files

A missing file has two meanings: somebody removed it, or it cannot be seen, for example because a disk is not mounted. The program cannot know which. So `apply` keeps the documents of removed files, lists them, and ends with 1. To delete them, give the number that the output names:

```sh
quarry-folder apply --delete-up-to 3 ./handbook
```

- **More than N**: If more than N documents would be deleted, none is. A scheduled run with a small number then reports a missing disk each time and does not delete N more documents in every run.
- **Read errors**: If any part of the folder cannot be read, or a name is not valid UTF-8 or too long, none is deleted.
- **Changes during the run**: If a file disappears while the program runs, none is deleted. If one comes back before its document is deleted, the document stays. The next run decides.
- **Files that are still there** keep their documents, also when they do not count any more, for example after a folder was replaced by a link. A [file that `leave_out` names](#leave-files-out) is the exception: it counts as removed.

Old versions and moved files need no permission and do not count, because their present content is in the collection. This is also true for one of two files with the same content: when it is removed, the content stays in the collection under the path of the other. `plan --delete-up-to N` shows what `apply` with the same number would delete.

A small number in a scheduled run allows small mistakes: with `--delete-up-to 5`, a missing subfolder with five files loses its documents, and a later run uploads them again when the subfolder is back.

## Output

Each line names one action, the path and the details. The last line has the counts.

| Action | Meaning |
|---|---|
| `upload`, `replace`, `move` | A new file, new content under a known path, or known content under a new path |
| `retry` | The service could not process the document before |
| `wait` | The service is processing the document |
| `metadata` | The settings file has other metadata than the document |
| `delete` | An old version, the earlier path of a moved file, or a removed file |
| `keep` | A document without a file that counts. It stays |
| `error` | What went wrong with this file |
| `left out` | A file or folder that a [pattern](#leave-files-out) names. It is not an action and has no effect on the exit status |

`plan` lists what is to be done, and `apply` what was done and what is left. With `--json`, both print one object with `folder`, `collection`, `counts`, `foreign_documents`, `not_utf8`, `text_encoding`, `actions`, and, when there is something to list, `left_out` and `unmatched_patterns`. `counts` has `left_out` too. `error` is there too when `apply` ended early, with the reason. With exit status 2 there is no object. Messages about waiting go to the error output.

| Exit status | Meaning |
|---|---|
| 0 | No difference is left |
| 1 | `plan` found differences, or `apply` left errors or documents without a file |
| 2 | The command could not run, and nothing was changed |

## Copy a Collection

`export` writes every document of a collection into a folder, and `import` stores that folder in another installation under the same IDs:

```sh
quarry-folder export --collection handbook ./copy
QUARRY_URL=quarry.example.internal:8081 QUARRY_SERVICE_TOKEN=other-token quarry-folder import ./copy
```

The second line names the other installation for this command only. An export that reads from the wrong address [stops](#export).

Use a new folder, not a synchronized one. `--collection ""` stands for the documents without a collection. For a whole installation with its vectors and grants, use a [backup](backup-restore.md).

| Part of the folder | Content |
|---|---|
| `files/<document_id>-<name>` | The original file. The name is only a label: characters that a file system may refuse become `_`, and a long name is cut |
| `files/<document_id>-<name>` of a table without its original file | The stored rows, with a first line that names the tab as separator |
| `files/<document_id>-<name>` of an [Excel workbook](api.md#excel-workbooks) without its original file | A new workbook with the [stored tables](#export) |
| `files/<document_id>.txt` | The stored text of any other document without an original file, also of an `.odt` or `.ods` document |
| `quarry-export.jsonl` | The version, the collection and whether the copy is complete, then a line for each document with its ID, true name, labels, encoding, digest and state |

The folder holds everything that the documents say, so protect it like the service. A new folder and its files can be read only by the user who runs the program.

### Export

- **Text needs a setting.** Text that was sent as JSON has no original file, and without `S3_BUCKET` no upload has one. The service returns such text only with [`DOCUMENT_TEXT_DOWNLOAD=true`](configuration.md#authorization-and-tokens). Without it, each of these documents is an error. Turn it off again after the export, because until then every service token can read all text.
- **Original files come from the bucket.** The program must reach its address. It never sends the service token there and follows no redirect. [`QUARRY_TIMEOUT`](configuration.md#mcp-server-environment) limits each download too.
- **Workbooks without their original file** are written from the stored tables: each sheet under its name, with its tables below each other. Formats, formulas, hidden sheets and merged cells are gone. Whole and decimal numbers of up to 15 digits are numbers, and everything else is text, also dates and percentages. No text becomes a formula.
- **Tables that could not be told apart** below each other get a sheet each, such as `Prices (2)`. Such a name can have more than the 31 characters that Excel allows. Excel then offers to repair the file, and `import` reads it as it is.
- **Workbooks that stay text**: The program reads each new workbook again before it keeps it. If that would give other tables, it copies the text as `.txt` and says why. This happens if a cell has more than 32,767 characters, which Excel does not take, if a sheet has more than about 230,000 cells with text, or if the tables would need more than 1,000 sheets.
- **Run it again** with the address of the source to copy what is new, but not twice at the same time. A file that is there with the right digest is not downloaded again, and metadata is always current. After a stop, the next run continues. A run that finds no document ends with an error and leaves an earlier copy as it is.
- **Another source is refused.** If the collection has documents, but none is stored as the copy has it, the run stops with exit status 2 and changes nothing. Then `QUARRY_URL` probably names another installation, such as the one that imported the copy. After you stored all documents again, go on with `--new-source`. A database that was restored from a backup counts as the same source.
- **No file is deleted.** A deletion in Quarry does not reach the copies. The output names each file whose document is gone as `left`. The new list has no line for it, and `import` ignores it. To keep a copy as it is, use another folder for the next one.
- **The last list is kept** as `quarry-export.jsonl.old` when the new one lacks a document of it, or the file of one. It has the true name, the type and the metadata. The next run that lacks something replaces it. To go back, rename it to `quarry-export.jsonl`. Delete a file that is `left` only when neither list names it; the output says so.
- **Documents that are still being processed** or that failed have a line without a file. The next run copies them once they are completed.

While the service is busy, the program waits and says so.

### Import

- **Only what is missing is sent.** A second import stores nothing twice. A document that is already there keeps its name, type and metadata, and is an error if they differ. Its content is not compared: if a document was stored again under its ID with other content, delete it in the target before the import.
- **The service reads the files again.** It cuts and embeds them, which costs model calls, and text detection for scanned pages. Its settings and limits apply, such as [`MAX_UPLOAD_BYTES`](configuration.md#environment-variables), and without `S3_BUCKET` it keeps no original files.
- **Original files in Windows-1252**: The list has their [encoding](api.md#text-encoding), and the import names it. So update the service and the program at the new installation first; an older one refuses these files with 415.
- **Files that the service refuses now**, such as an RTF file that an earlier release stored, are errors with the reason, and all others are stored. See [which files are read](api.md#variant-b-multipart-form-upload).
- **Digests are checked.** A file that does not match its line is refused, and so is a link.
- **An ID in use** by another collection is an error. The import changes no document that it finds.
- **The time limit** is one hour for sending and processing, or `--time-limit`. Documents left over are errors, and the next import continues.
- **A synchronized folder** recognizes its documents at the new installation, because `folder_sync` is part of the metadata. The next `apply` sends the files of a table, workbook or message that the copy holds only as text once more, and they are embedded again.

Whoever can write to the folder decides what the import stores and in which collection. Import only a copy that you trust, and name the collection with `--collection` when others can write to the folder. The import then stops at a copy of another collection.

These are not kept: times, incarnations, grants, chunks and vectors. A file that was exported as text is imported as text. It loses its file name and its page and slide numbers, and only the metadata field `source_file` still has the name.

For both commands, exit status 0 means that every document is there, 1 that some are missing or the run ended early, and 2 that the command could not run.
