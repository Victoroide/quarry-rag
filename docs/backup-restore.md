# Backup and Restore

PostgreSQL and the stored original files are the record. Back up both, together with the settings of the deployment. Vectors are computed from the text in PostgreSQL. In an outage, go to [Restore](#restore). To take a single collection to another installation, [export and import it](folder.md#copy-a-collection), which needs neither the database nor the bucket.

## What to Back Up

| Part | Holds | Lost without it |
|---|---|---|
| Original files in `S3_BUCKET` | The files of multipart uploads | Downloads, and extracting a document again; search and answers still work |
| Pinecone index | Vectors | Embedding calls and time; see [Lost index](#lost-index) |
| PostgreSQL database | Documents, chunk text, jobs, deletion receipts, grants, audit records, [scans that wait for Tika](#scans-that-wait-for-tika), and the vectors with `VECTOR_STORE=postgres` | Everything; files alone carry no collection, metadata or grants |
| PostgreSQL roles | Logins of the service and its operators | The restore stops at the first grant to a missing role |
| Release | Version of the image and of the checkout | The database can be opened by a release that does not match it |
| Settings and secrets | Environment variables, service tokens, embedding model, revision and chunk settings | The restored database refuses replicas with another vector store, index or embedding model |
| Files that settings name | Listed below the table | A replica stops at its start, after the step from which the old database cannot be used |

The files that settings name are `AUTHZ_JWKS_FILE`, `ROUTING_PROFILE_FILE`, `EMBEDDING_INPUT_PROFILE` with the tokenizer artifact that its profile names, `CITATION_SUPPORT_CALIBRATION_FILE` and `NO_EVIDENCE_CATALOG_FILE`, and the files that `DATABASE_URL` names with `sslrootcert`, `sslcert`, `sslkey` and `passfile`. Neither the database nor the bucket holds them. The drill under [Practise the Restore](#practise-the-restore) reads the `EMBEDDING_INPUT_PROFILE` file as `profile.json`. [Files that Settings Name](deployment.md#files-that-settings-name) shows how a container gets them.

A backup contains the text of all documents and, in grants mode, who may read them. Encrypt it and restrict access as you do for production.

## Make a Backup

On the local Compose stack, follow [Local Compose Stack](#local-compose-stack) instead. Run `make` and `go run` commands from a checkout of the release that is deployed. The commands of this guide use these variables and stop when one that they need is not set:

| Variable | Meaning |
|---|---|
| `BACKUP_BUCKET` | Bucket for the copy of the files, with versioning, in another account or with other credentials |
| `BACKUP_DIR` | Directory for this backup, which does not exist yet |
| `DATABASE_URL` | Production database, with the login of the schema owner |
| `LIST_DIR` | Directory for the [lists of documents](#list-of-documents), outside the database server |
| `S3_BUCKET` | Production bucket |

The PostgreSQL tools refuse `pool_` settings in `DATABASE_URL`, so leave them out here. If you use `DATABASE_SCHEMA`, set the same schema for `psql`:

```sh
export PGOPTIONS="-c search_path=\"${DATABASE_SCHEMA:?}\",public"
```

1. Save the roles and the database, and read the whole dump once. Use the `pg_dump` of the server's major version. The command prints nothing and exits with `0`. After an error, start again with another directory; an earlier backup is never changed.

   ```sh
   mkdir -m 700 "${BACKUP_DIR:?}" &&
     pg_dumpall --roles-only --no-role-passwords --dbname="${DATABASE_URL:?}" --file="$BACKUP_DIR/roles.sql" &&
     pg_dump --format=custom --file="$BACKUP_DIR/quarry.dump" "$DATABASE_URL" &&
     pg_restore --file=/dev/null "$BACKUP_DIR/quarry.dump"
   ```

2. Copy the files after the dump has finished. Each new file prints one `copy:` line. Do not add `--delete`.

   ```sh
   aws s3 sync "s3://${S3_BUCKET:?}" "s3://${BACKUP_BUCKET:?}"
   ```

3. Save a [list of documents](#list-of-documents). See [How often](#how-often) for the schedule of all three steps.

The two files of step 1 do not include passwords, original files, the Pinecone index, or settings and `CONNECT` rights of the database itself, such as a `search_path` set with `ALTER DATABASE` or `ALTER ROLE ... IN DATABASE`. Note those with your deployment settings, and keep the passwords in your secret store.

### List of documents

After a restore, this list shows which documents were deleted after the backup. Save it after each dump and every few minutes. For cron, put the command into a script file, because `%` has a special meaning in a crontab.

```sh
LIST="${LIST_DIR:?}/documents-$(date -u +%Y%m%d%H%M%S)" &&
  psql "${DATABASE_URL:?}" -At -o "$LIST.new" -c "SELECT id || '|' || COALESCE(incarnation, id) FROM documents WHERE status <> 'deleting' UNION ALL SELECT '~end'" &&
  LC_ALL=C sort -o "$LIST.new" "$LIST.new" &&
  mv "$LIST.new" "$LIST.txt"
```

Each run writes a new file whose name is the time in UTC. Its last line is `~end`, so that a shortened copy is noticed. If the database cannot be read, no `.txt` file appears, and the earlier lists stay as they were. Keep the lists of several days, because the newest one can already show a deletion by mistake.

### Text without a document

An earlier release could leave text of a deleted document in the PostgreSQL table that `make reindex` was filling. An older server or an older `make reindex` that still runs, or a `DELETE` by hand, can do so too. No search finds this text, but a dump that contains it does not restore.

1. When no older release runs any more, open `psql "${DATABASE_URL:?}"` and count these rows in every table of vectors and words. This changes nothing.

   ```sql
   SELECT format('SELECT %1$L AS "table", count(*) AS "without a document" FROM %1$s v WHERE NOT EXISTS (SELECT 1 FROM documents d WHERE d.id = v.document_id)', oid::regclass)
   FROM pg_class
   WHERE relkind = 'r' AND relname ~ '^chunk_(vectors|words)(_|$)'
     AND relnamespace = (SELECT relnamespace FROM pg_class WHERE oid = 'documents'::regclass)
   ORDER BY relname
   \gexec
   ```

2. If a count is not `0`, wait until no `make reindex` runs, because the statement could also remove a vector that it has just written for a document with a used ID. The servers can keep running. Delete the rows, count again and make a new backup.

   ```sql
   SELECT format('DELETE FROM %s v WHERE NOT EXISTS (SELECT 1 FROM documents d WHERE d.id = v.document_id)', oid::regclass)
   FROM pg_class
   WHERE relkind = 'r' AND relname ~ '^chunk_(vectors|words)(_|$)'
     AND relnamespace = (SELECT relnamespace FROM pg_class WHERE oid = 'documents'::regclass)
   ORDER BY relname
   \gexec
   ```

3. To restore a dump that contains such text, replace the command in step 3 of the [restore](#restore) by these two. Delete the rows between them.

   ```sh
   pg_restore --exit-on-error --single-transaction --section=pre-data --section=data --dbname="${DATABASE_URL:?}" "${BACKUP_DIR:?}/quarry.dump"
   ```

   ```sh
   pg_restore --exit-on-error --single-transaction --section=post-data --dbname="${DATABASE_URL:?}" "${BACKUP_DIR:?}/quarry.dump"
   ```

## Restore

**Warning:** A restored database does not know what happened after the backup. Deleted documents are back and are found by queries, and withdrawn permissions are valid again. Repeat [later deletions](#later-deletions) and [later permission changes](#grants-mode) before users reach the service.

Open a new shell for the restore, with these variables. The notes on `pool_` settings and `DATABASE_SCHEMA` in [Make a Backup](#make-a-backup) apply here too.

| Variable | Meaning |
|---|---|
| `BACKUP_BUCKET` | Bucket with the copy of the files |
| `BACKUP_DIR` | Directory with `roles.sql` and `quarry.dump`; the commands add their lists here |
| `DATABASE_URL` | The restored database |
| `DOCUMENT_LIST` | The [list](#later-deletions) that is compared with the restored database |
| `OLD_DATABASE_URL` | The damaged database, if it can still be read |
| `S3_BUCKET` | The bucket that the restored service will use |

1. Stop all replicas, scheduled jobs and maintenance commands of the old deployment. Do not change the old database, bucket or index before step 6. If the old deployment did not stop cleanly, first [make sure that it cannot come back](#unclean-stop).

2. Create an empty database on the same or a later major version of PostgreSQL, with pgvector available if you use it. For steps 2 and 3, use an administrator login that may create roles and extensions. Then restore the roles.

   **Warning:** On a server with other databases, read `roles.sql` first, because it also changes the attributes of roles that exist.

   ```sh
   psql "${DATABASE_URL:?}" -qf "${BACKUP_DIR:?}/roles.sql"
   ```

   The message `already exists` is harmless; correct every other error before you continue. Set the passwords afterwards.

3. Restore the dump. The command prints nothing and exits with `0`. After an error, for example with a damaged dump, the database is still empty. If the error is `violates foreign key constraint`, the dump contains [text without a document](#text-without-a-document).

   ```sh
   pg_restore --exit-on-error --single-transaction --dbname="${DATABASE_URL:?}" "${BACKUP_DIR:?}/quarry.dump"
   ```

   Then set the `search_path` and the `CONNECT` rights of the database again, if you had changed them. From here on, `DATABASE_URL` uses the login of the schema owner again.

4. If the bucket survived, keep using it and skip this step. If it is lost, copy the files into a new one. The command stops if the bucket is not empty; to continue an interrupted copy, run its last line alone.

   ```sh
   test "$(aws s3api list-objects-v2 --bucket "${S3_BUCKET:?}" --max-keys 1 --no-paginate --query KeyCount --output text)" = 0 &&
     aws s3 sync "s3://${BACKUP_BUCKET:?}" "s3://$S3_BUCKET"
   ```

   If the new bucket is in another account, change the `S3_EXPECTED_BUCKET_OWNER` setting of the service too.

5. [Check the restored state](#check-the-restored-state).

   **Warning:** From here on, the commands change the bucket and the Pinecone index. If they are the surviving ones, you cannot go back to the old database afterwards: `make cleanup` deletes files and vectors, the first replica finishes old jobs, and `make reconcile` with `-apply` removes all vectors that are newer than the backup. Continue only when you have decided to give up the old database.

6. Repeat the [later deletions](#later-deletions). In grants mode, repeat deletions and permission changes together, in the order that [Grants mode](#grants-mode) describes.

7. [Compare the files](#compare-the-files).

8. Start one replica with the settings of the old deployment, the files that they name, and the new `DATABASE_URL` and `S3_BUCKET`, still without access for users. `GET /readyz` answers `{"status":"ready"}`. Wait until no document that was in work is `processing`, and check documents with status `failed`.

9. With Pinecone, [check the index](#check-a-pinecone-index).

10. Ask a question whose answer you know and, if the service has a bucket, download one file. Then open the service for users and make a new backup.

### Release for the restore

Use the release that made the backup, for the replicas and for the `make` commands. `make cleanup` and each replica apply the migrations of their release when they start. An older release does not notice that the database is newer. Upgrade after the restore.

If only a newer release is available, run its migrations as the schema owner before step 6 and apply the [grants for an existing serving role](grant-catalog.md#upgrade-an-existing-serving-role).

### Unclean stop

Follow [writer journal failover and recovery](deployment.md#writer-journal-failover-and-recovery) before step 6. Requests that the old service sent to Pinecone or S3 can still take effect, and the restored journal does not list them.

### Check the restored state

```sh
psql "${DATABASE_URL:?}" -c "SELECT status, count(*) FROM documents GROUP BY status" \
  -c "SELECT state, count(*) FROM ingest_jobs GROUP BY state" \
  -c "SELECT active_generation, frozen, legacy_store, legacy_target FROM vector_state" \
  -c "SELECT activated_at FROM document_deletion_activation" \
  -c "SELECT grant_catalog_corpus_authz_mode()"
```

- **Documents and jobs**: The counts match the time of the backup. The first replica takes over jobs in `running`.
- **`active_generation`**: The replicas need the same `VECTOR_GENERATION`, vector store and index. If you switched after the backup, the restored database still names the old target, and replicas with the new one do not start.
- **`frozen`**: `f`. If it is `t`, the backup was made during a freeze. [Thaw the writers](deployment.md#reindex-procedure) after the check.
- **`activated_at`**: Empty if checkpointed deletion was activated after the backup or never. In the first case, [activate it again](deployment.md#activate-checkpointed-deletion) before the replicas start.
- **Mode**: `grants` or `service`, equal to `AUTHZ_MODE`. If it is `service` although you had switched to grants, see [recovery and retention](grant-catalog.md#recovery-and-retention).

With `VECTOR_STORE=postgres`, the vectors come from the same dump. This query returns no rows. Replace `chunk_vectors` with `chunk_vectors_<generation>` if `active_generation` is not `legacy`:

```sh
psql "${DATABASE_URL:?}" -c "SELECT d.id, d.chunk_count, count(v.chunk_id) AS vectors FROM documents d LEFT JOIN chunk_vectors v ON v.document_id = d.id WHERE d.status = 'completed' GROUP BY d.id, d.chunk_count HAVING count(v.chunk_id) <> d.chunk_count"
```

### Later deletions

1. Choose the list. If the old database can be read, save its list now:

   ```sh
   unset DOCUMENT_LIST; LIST="${BACKUP_DIR:?}/documents-$(date -u +%Y%m%d%H%M%S)" &&
     psql "${OLD_DATABASE_URL:?}" -At -o "$LIST.new" -c "SELECT id || '|' || COALESCE(incarnation, id) FROM documents WHERE status <> 'deleting' UNION ALL SELECT '~end'" &&
     LC_ALL=C sort -o "$LIST.new" "$LIST.new" &&
     mv "$LIST.new" "$LIST.txt" && DOCUMENT_LIST="$LIST.txt" && wc -l "$DOCUMENT_LIST"
   ```

   If this command fails, or if documents were deleted by mistake, set `DOCUMENT_LIST` to the last good [saved list](#list-of-documents). Do not rename it: its name holds its time. Deletions after that time are not in the list. Look for them in the service logs, as described at the end of this section, and delete those documents too. Do not upload their files again.

2. Write the later deletions to `delete.txt`:

   ```sh
   rm -f "${BACKUP_DIR:?}/delete.txt" &&
     test "$(tail -n 1 "${DOCUMENT_LIST:?}")" = "~end" && LISTED="${DOCUMENT_LIST##*-}" &&
     NEWEST="$(psql "${DATABASE_URL:?}" -Atc "SELECT to_char(max(created_at) AT TIME ZONE 'UTC', 'YYYYMMDDHH24MISS') FROM documents")" &&
     test -n "$NEWEST" && test "${LISTED%.txt}" -gt "$NEWEST" &&
     psql "$DATABASE_URL" -At -o "$BACKUP_DIR/restored.txt" -c "SELECT id || '|' || COALESCE(incarnation, id) FROM documents UNION ALL SELECT '~end'" &&
     LC_ALL=C sort -o "$BACKUP_DIR/restored.txt" "$BACKUP_DIR/restored.txt" &&
     LC_ALL=C comm -23 "$BACKUP_DIR/restored.txt" "$DOCUMENT_LIST" > "$BACKUP_DIR/deletions.new" &&
     wc -l "$DOCUMENT_LIST" "$BACKUP_DIR/restored.txt" "$BACKUP_DIR/deletions.new" &&
     test "$(($(wc -l < "$BACKUP_DIR/deletions.new") * 100))" -le "$(($(wc -l < "$BACKUP_DIR/restored.txt") * ${MAX_PERCENT:-10}))" &&
     mv "$BACKUP_DIR/deletions.new" "$BACKUP_DIR/delete.txt" && cat "$BACKUP_DIR/delete.txt"
   ```

   Each line is one document that was deleted, or replaced under the same ID, as `<document-uuid>|<incarnation-uuid>`. If the command stops, there is no `delete.txt`:

   - **No line counts**: The list is missing or shortened, or it is older than the newest restored document and would mark good documents. Use another list.
   - **Line counts, but no documents**: More than 10 percent of the documents would be deleted, so the list is probably not complete, or it shows a deletion by mistake. If you have checked that all of them must go, set `MAX_PERCENT` higher and repeat the command.

3. **Warning:** This command deletes every document in `delete.txt` with its file and vectors, and the only copy left is the backup. Read the file first. In grants mode, do not run it; delete one document at a time in the order of [Grants mode](#grants-mode).

   ```sh
   while IFS='|' read -r id incarnation; do
     make cleanup IDS="$id@$incarnation" < /dev/null || echo "not deleted: $id"
   done < "${BACKUP_DIR:?}/delete.txt"
   ```

   If checkpointed deletion is not active, leave out `@$incarnation`.

4. Repeat step 2. It prints only the documents that are still there. Two errors can occur in step 3:

   - `document changed or has a pending vector mutation`: The document was in work. Delete it after step 8 of the restore, before users reach the service.
   - `configured stores differ from the recorded cleanup target`: The document was already being deleted, and the bucket has another name now. It stays hidden from users, but it blocks a later reindex.

Without the old database and without a list, look for `DELETE` requests in the service logs after the time of the backup, also those without status `200`. Deletions with `make cleanup` are not in these logs. In grants mode the logs contain no document IDs.

### Compare the files

```sh
rm -f "${BACKUP_DIR:?}/extra.txt" &&
  psql "${DATABASE_URL:?}" -At -o "$BACKUP_DIR/recorded.txt" -c "SELECT s3_key FROM documents WHERE s3_key IS NOT NULL" &&
  aws s3api list-objects-v2 --bucket "${S3_BUCKET:?}" --prefix documents/ --query "Contents[].[Key]" --output text > "$BACKUP_DIR/stored.txt" &&
  LC_ALL=C sort -o "$BACKUP_DIR/recorded.txt" "$BACKUP_DIR/recorded.txt" &&
  LC_ALL=C sort -o "$BACKUP_DIR/stored.txt" "$BACKUP_DIR/stored.txt" &&
  test -s "$BACKUP_DIR/recorded.txt" && test -s "$BACKUP_DIR/stored.txt" &&
  echo "missing files:" && LC_ALL=C comm -23 "$BACKUP_DIR/recorded.txt" "$BACKUP_DIR/stored.txt" &&
  LC_ALL=C comm -13 "$BACKUP_DIR/recorded.txt" "$BACKUP_DIR/stored.txt" > "$BACKUP_DIR/extra.txt" &&
  echo "files without a document:" && cat "$BACKUP_DIR/extra.txt"
```

If it prints no headings, one side could not be read or has no files.

- **Missing files** belong to documents that were deleted after the backup and are not deleted here yet. Any other missing file is a loss.
- **Files without a document** have three possible origins: an upload after the backup, a document that was deleted earlier, or a failed upload.

**Warning:** Do not upload all files without a document again, because deleted documents would come back. Upload only those that this command prints; they belong to documents that are in the list and not in the restored database.

```sh
LC_ALL=C comm -13 "${BACKUP_DIR:?}/restored.txt" "${DOCUMENT_LIST:?}" | cut -d '|' -f 1 > "$BACKUP_DIR/later.txt" &&
  test -s "$BACKUP_DIR/later.txt" &&
  grep -F -f "$BACKUP_DIR/later.txt" "$BACKUP_DIR/extra.txt"
```

Upload them after step 8 of the restore. If a document has several files, take the newest. An ID in `later.txt` without a file is a document that was sent as JSON and is lost. No Quarry command finds the other files, because the restored upload journal does not know them. Keep them until the restored service is proven, then remove them by hand.

### Check a Pinecone index

The index is not part of the dump. If it survived, it is newer than the restored database:

- Vectors of documents that were uploaded after the backup are still there. Queries do not return them, because PostgreSQL does not know the documents.
- Documents that were deleted after the backup have no vectors. Such a document shows as `completed`, but no query finds it.

1. Count the vectors without a document, as described in [vector index maintenance](deployment.md#vector-index-maintenance). Uploads must be paused. The command only reads:

   ```sh
   make reconcile
   ```

   `orphan_vectors` is about the number of chunks that were uploaded after the backup. If the command prints a `warning`, more than half of the vectors have no document. Continue only if you know that so many were uploaded after the backup; otherwise `DATABASE_URL` or `DATABASE_SCHEMA` names the wrong database, or another installation uses the index.

2. **Warning:** This command deletes the vectors of all documents that were uploaded after the backup. Replace `<orphan_vectors>` with the number from step 1; the command never deletes more than that, and it stops if the database has no completed document.

   ```sh
   test "$(psql "${DATABASE_URL:?}" -Atc "SELECT count(*) > 0 FROM documents WHERE status = 'completed'")" = t &&
     make reconcile ARGS="-apply -limit=<orphan_vectors>"
   ```

   After a `warning` in step 1 that you can explain, add `-confirm-index-owned` to `ARGS`; without it, the command deletes nothing.

   Repeat steps 1 and 2 until step 1 ends without an error and prints `"orphan_vectors":0`.

3. Name the documents without vectors. The command only reads, and the service can keep running:

   ```sh
   make reindex ARGS="-check-active"
   ```

   It succeeds only if every document has its vectors: `"complete":true` with `"affected_documents":0` and `"unchecked_documents":0`. Otherwise it exits with an error, and the output says why:

   - `affected_document_ids`: Up to 20 documents with missing or unusable vectors. Continue with step 4.
   - `"stopped":"document limit"` or `"stopped":"chunk or byte limit"`: The rest is not checked yet. Note the listed documents and repeat the command with `-after <next_after>`, or raise `-max-documents`, `-max-chunks` and `-max-bytes`. With `-after`, the output covers only the documents after that ID.
   - `unchecked_document_ids`: Up to 20 documents that changed during the check or are in work. Repeat the command later.
   - `"complete":false` without `stopped`: A read failed, and the error names the document. Repeat the command.
   - No output, and an error that the index cannot be opened: If the index is gone, continue with [Lost index](#lost-index).

4. **Warning:** Compare `affected_documents` with `scanned_documents` before you delete anything. If all or nearly all documents are affected, delete none of them: the index was probably created again under the old name after a loss. Continue with [Lost index](#lost-index).

   Otherwise, treat each listed document in one of two ways, and repeat step 3 until it succeeds:

   - **Later deletion**: Delete it.
   - **Any other**: First upload its content under a new ID. Delete the listed document when the new one is `completed`, because the deletion also removes the original file and the stored text. The file is in `S3_BUCKET` under the `s3_key` of the document, and a text that was sent as JSON is in the column `documents.content`.

A document can be listed for a few seconds after its upload, until Pinecone shows its new vectors.

### Lost index

**Warning:** If the active Pinecone index is lost, the present version cannot return the corpus to service. Staging computes all vectors again from PostgreSQL, but verification needs the old index, so the new one cannot be activated. Turn on deletion protection for the index in Pinecone.

An index with another name, or with the same name on another host, is refused with `vector generation identity drifted`. The way out is a new installation into which you upload the documents again. The text of documents that were sent as JSON is in the column `documents.content`.

### Grants mode

Grants, principals and audit records are in the same dump. After the restore:

- Permissions and principals that were withdrawn after the backup are valid again.
- Audit records since the backup are missing. Save both audit tables of the old database, if it can be read, before you discard it.

Keep every batch file that you apply, outside the database. If the old database can be read, this lists what the restored one lacks:

```sh
for u in "${OLD_DATABASE_URL:?}" "${DATABASE_URL:?}"; do
  echo "revisions:" && psql "$u" -Atc "SELECT revision, coalesce(batch_id::text, 'deleted ' || document_id) FROM grant_catalog_policy_audit ORDER BY revision"
done
```

Each line is a revision with its batch or deletion. Repeat what is missing in this order, before users reach the service: a deletion also raises the revision, so a batch that was applied before it is refused with `stale revision` if the deletion comes first.

- **Deletion**: Delete only documents that are in [`delete.txt`](#later-deletions), with the incarnation from there. Skip deletions of documents that the restored database does not have.

  ```sh
  grep -Fxq "<document-uuid>|<incarnation-uuid>" "${BACKUP_DIR:?}/delete.txt" &&
    make cleanup IDS="<document-uuid>@<incarnation-uuid>"
  ```

- **Batch**: The preview prints the current revision with `"dry_run":true`. The second command runs only after a good preview and prints the next revision.

  ```sh
  go run ./scripts/grant-catalog -dry-run < batch.json &&
    go run ./scripts/grant-catalog < batch.json
  ```

A batch that names a document which is not restored is refused until the document is uploaded again. If a batch is refused, [prepare a new batch](grant-catalog.md#prepare-a-batch) with the same changes. A missing number in the list is the switch to grants mode.

## Practise the Restore

Practise after each release that changes the database, and at least every few months. A backup that was never restored is not proven.

**Warning:** Never run a drill against the production index or bucket. A replica on a restored copy finishes old jobs there, and `make reconcile` with `-apply` removes every vector that the older copy does not know. Use a database, a bucket and an index that exist only for the drill.

### With PostgreSQL vectors

1. Use a separate database server and an empty bucket, and a shell and credentials that cannot reach production.
2. Follow the [restore](#restore) from step 2 to step 10, with the backup as the only source.
3. Compare the counts and one known answer with production, note how long it took, and delete the database and the bucket.

### With Pinecone

A restored database accepts only the index that it recorded, which is the production index. Switch the copy to its own index **before** any replica, `make cleanup` or `make reconcile` uses it. The API key must be able to read the production index and write to the drill index, so a wrong index name is the main risk.

In a store of short documents, `-verify` in step 3 can stop and name a value of `-scope-documents` or `-top-k`. Add the value and go on from this command.

1. Make the backup at a moment without running jobs, and do step 3 before anyone deletes a document. Otherwise attestation or verification of the copy fails.
2. Create an empty Pinecone index for the drill and a database with the name `quarry_drill`. Restore the database and the files as in steps 2 to 5 of the [restore](#restore).
3. In a shell with the restored `DATABASE_URL`, the drill bucket and `PINECONE_INDEX_NAME` of production, attest the source and fill the drill index.

   **Warning:** These commands freeze the database and switch its index. They stop if the database is not named `quarry_drill`, and they only read the production index.

   ```sh
   test "$(psql "${DATABASE_URL:?}" -Atc "SELECT current_database()")" = quarry_drill &&
     make reindex ARGS="-attest-source -apply -profile profile.json" &&
     make reindex ARGS="-generation drill -target-store pinecone -target-index <drill-index> -profile profile.json -apply" &&
     make reindex ARGS="-freeze -apply -generation drill" &&
     make reindex ARGS="-generation drill -target-store pinecone -target-index <drill-index> -profile profile.json -verify -apply -sample-size <chunks> -min-recall 0.9 -max-p95 1s" &&
     make reindex ARGS="-activate -generation drill -apply"
   ```

   Each command runs only if the one before it succeeded. Leave out the first `make` command if the profile is recorded already. The freeze takes at least one minute.

4. Set `PINECONE_INDEX_NAME` to the drill index and `VECTOR_GENERATION=drill`, and start one replica. From here on, the copy refuses the production index.
5. Resume the writers. The command prints `"frozen":false`.

   ```sh
   test "$(psql "${DATABASE_URL:?}" -Atc "SELECT current_database()")" = quarry_drill &&
     make reindex ARGS="-thaw -apply"
   ```

6. Compare one known answer with production, upload one test file, and delete the database, the bucket and the drill index.

The five `make` commands of step 3 print, in this order: `"applied":true`, `"complete":true`, `"Settled":true`, `"passed":true`, and `"active_generation":"drill"` with `"applied":true`. `<chunks>` is the number of test queries, for example 100, and at most the `staged_chunks` of the second command. Verification fails if the corpus has fewer chunks than that. For more than 1,000 documents or 100,000 chunks, add `-max-documents`, `-max-chunks` and `-max-bytes` with higher values to the second, fourth and fifth command.

## Local Compose Stack

The [local stack](deployment.md#local-compose-stack) publishes no database port, so the commands above cannot reach its database. Run the PostgreSQL tools inside its `db` container instead, from the checkout with `docker-compose.local.yml` and `.env.local`. The tools there have the version of the server, and the login needs no password.

In offline mode the stack never opens a bucket, even when `QUARRY_S3_BUCKET` is set, so the file steps of this guide do not apply: leave out step 2 of [Make a Backup](#make-a-backup) and [Compare the files](#compare-the-files). With a model server and a bucket they apply here too. Without a bucket the server extracts the text of an uploaded file and keeps no original, so the original files exist only where you got them. The extracted text is in the database and in the dump.

### Back up the local stack

1. Save the roles and the database, and read the whole dump once. The chain stops at the first command that fails. After an error, start again with another directory, because a failed dump leaves a partial file. The commands print nothing and exit with `0`.

   ```sh
   mkdir -m 700 "${BACKUP_DIR:?}" &&
     docker compose -f docker-compose.local.yml --env-file .env.local exec -T db pg_dumpall -U rag --roles-only --no-role-passwords > "$BACKUP_DIR/roles.sql" &&
     docker compose -f docker-compose.local.yml --env-file .env.local exec -T db pg_dump -U rag --format=custom rag > "$BACKUP_DIR/quarry.dump" &&
     docker compose -f docker-compose.local.yml --env-file .env.local exec -T db pg_restore --file=/dev/null < "$BACKUP_DIR/quarry.dump"
   ```

2. Save the list of documents, whose last line is `~end`. The command prints the number of lines.

   ```sh
   docker compose -f docker-compose.local.yml --env-file .env.local exec -T db psql -U rag -d rag -At -c "SELECT id || '|' || COALESCE(incarnation, id) FROM documents WHERE status <> 'deleting' UNION ALL SELECT '~end'" > "$BACKUP_DIR/documents.new" &&
     LC_ALL=C sort -o "$BACKUP_DIR/documents.new" "$BACKUP_DIR/documents.new" &&
     mv "$BACKUP_DIR/documents.new" "$BACKUP_DIR/documents.txt" &&
     wc -l "$BACKUP_DIR/documents.txt"
   ```

### Restore into a new local stack

Use another project name, so that the new stack gets its own volume and leaves the old one as it is. If the old stack still runs, also export `QUARRY_SERVER_PORT` with a free port, which wins over `.env.local`. Keep the other settings of `.env.local`, or the restored stack differs from the old one.

**Warning:** With `QUARRY_S3_BUCKET` or Pinecone, the copy uses the same bucket and index as the old stack. A deletion in the copy then removes the file and the vectors of the old stack too. Continue only if you give up the old stack. To try a restore, [practise](#practise-the-restore) with a bucket and an index of their own.

1. Start only the database. The app would create the tables first, and the restore would then fail.

   ```sh
   docker compose -p quarry-restore -f docker-compose.local.yml --env-file .env.local up -d --wait db
   ```

2. Restore the roles. The message `role "rag" already exists` is harmless; correct every other error.

   ```sh
   docker compose -p quarry-restore -f docker-compose.local.yml --env-file .env.local exec -T db psql -U rag -d rag -q < "${BACKUP_DIR:?}/roles.sql"
   ```

3. Restore the dump. The command prints nothing and exits with `0`. After an error the database is still empty.

   ```sh
   docker compose -p quarry-restore -f docker-compose.local.yml --env-file .env.local exec -T db pg_restore -U rag --exit-on-error --single-transaction --dbname=rag < "${BACKUP_DIR:?}/quarry.dump"
   ```

4. Start the app. The command exits with `0` when the app is healthy.

   ```sh
   docker compose -p quarry-restore -f docker-compose.local.yml --env-file .env.local up -d --wait
   ```

5. [Check the local stack](#check-a-local-stack), with `-p quarry-restore` after `docker compose`. Do step 10 of the [restore](#restore) only on a stack that keeps its vectors, which is a stack with a model server.

6. Decide which stack stays. `.env.local` still names the old one, so every command without `-p quarry-restore` acts on the old stack, also the one that deletes all documents.

   - **The copy stays**: Add the line `COMPOSE_PROJECT_NAME=quarry-restore` to `.env.local`. The commands of the guides then act on the copy. The old stack keeps its volume.
   - **The copy goes**: This deletes the database of the copy and nothing of the old stack:

     ```sh
     docker compose -p quarry-restore -f docker-compose.local.yml --env-file .env.local down -v
     ```

### Check a local stack

Offline mode keeps its vectors in memory, so a restored or restarted stack has none, and a question finds nothing. Check the document list and the status instead. Documents that were deleted or added after the backup make the lists differ.

```sh
docker compose -f docker-compose.local.yml --env-file .env.local exec -T db psql -U rag -d rag -At -c "SELECT id || '|' || COALESCE(incarnation, id) FROM documents WHERE status <> 'deleting' UNION ALL SELECT '~end'" | LC_ALL=C sort | diff - "${BACKUP_DIR:?}/documents.txt" &&
  docker compose -f docker-compose.local.yml --env-file .env.local exec -T db psql -U rag -d rag -c "SELECT status, count(*) FROM documents GROUP BY status"
```

The first command prints nothing when the lists are equal. The second shows the same counts as before the backup, and every document that was `completed` still is.

## Background

### Order of database and files

Copy the database first. A file is stored before its document is accepted, so the copy contains every file that the dump names, except those of documents deleted in between. In the other order, a document uploaded between the two steps would be in the dump without its file.

Without `--delete`, the copy keeps the files of documents that were deleted after the dump, and an older dump stays usable. Remove old copies when the dumps that need them expire, so that deleted documents do not stay in the backup for ever.

### Dump of a running service

The service can keep running. The dump is one consistent moment of the database and includes:

- Jobs that were running. After the restore, a replica takes them over when their lease has ended ([`INGEST_LEASE`](configuration.md#environment-variables)) and works on them again.
- The freeze of the writers, if one was active, and the markers for checkpointed deletion and grants mode.
- The recorded vector store, index, host and active generation.

### Scans that wait for Tika

With [`OCR_PROVIDER=tika`](api.md#scans-with-tika), PostgreSQL holds the files of the scans whose text is not stored yet:

- **Dump**: it contains the files that wait at that moment.
- **Physical backup or disk snapshot**: it contains them too, and can still contain files of deleted documents.
- **Archive of the write-ahead log**: it contains every scan that was uploaded, also those of deleted documents, until its segments expire.
- **Physical replica**: it holds the same files as the primary database.

To leave the files out of a dump, add `--exclude-table-data='*.waiting_scans'` to `pg_dump`. After a restore of such a dump, the documents that waited fail, or stay `processing` if their original is in S3. Delete them and upload the files again.

### How often

- **Database**: The time between two backups is the work you can lose. Use point-in-time recovery if you cannot accept a day. It restores the moment before the failure, so few or no later deletions and permission changes are missing. Keep dumps as well, for example daily, because they do not depend on the server.
- **Files**: Copy them after each dump. With point-in-time recovery, copy them continuously or turn on bucket versioning.
- **Extra dump**: Make one before each upgrade, reindex and grants cutover.
