# Backup and Restore

PostgreSQL and the stored original files are the record. Back up both, together with the settings of the deployment. Vectors are computed from the text in PostgreSQL.

## What to Back Up

| Part | Holds | Lost without it |
|---|---|---|
| Original files in `S3_BUCKET` | The files of multipart uploads | Downloads, and extracting a document again; search and answers still work |
| Pinecone index | Vectors | Embedding calls and time; see [Lost index](#lost-index) |
| PostgreSQL database | Documents, chunk text, jobs, deletion receipts, grants, audit records, and the vectors with `VECTOR_STORE=postgres` | Everything; files alone carry no collection, metadata or grants |
| PostgreSQL roles | Logins of the service and its operators | The restore stops at the first grant to a missing role |
| Settings and secrets | Environment variables, service tokens, `AUTHZ_JWKS_FILE`, embedding model, revision and chunk settings | The restored database refuses replicas with another vector store, index or recorded profile |

A backup contains the text of all documents and, in grants mode, who may read them. Encrypt it and restrict access as you do for production.

## Make a Backup

The commands use these variables. Run `make` and `go run` commands from a checkout of the release that is deployed.

| Variable | Meaning |
|---|---|
| `BACKUP_BUCKET` | Bucket for the copy of the files, in another account or with other credentials |
| `BACKUP_DIR` | Directory for the dump |
| `DATABASE_URL` | Production database, with the login of the schema owner |
| `S3_BUCKET` | Production bucket |

1. Save the roles. The file has no passwords, so keep those in your secret store.

   ```sh
   pg_dumpall --roles-only --no-role-passwords --dbname="$DATABASE_URL" > "$BACKUP_DIR/roles.sql"
   ```

2. Dump the database with the `pg_dump` of the server's major version. It prints nothing when all is well.

   ```sh
   pg_dump --format=custom --file="$BACKUP_DIR/quarry.dump" "$DATABASE_URL"
   ```

3. Copy the files after the dump has finished. Each new file prints one `copy:` line.

   ```sh
   aws s3 sync "s3://$S3_BUCKET" "s3://$BACKUP_BUCKET"
   ```

4. Check that the dump can be read. The command prints the number of tables with data, which is not zero.

   ```sh
   pg_restore --list "$BACKUP_DIR/quarry.dump" | grep -c "TABLE DATA"
   ```

### Order of database and files

Copy the database first. A file is stored before its document is accepted, so every file that the dump names already exists when the copy starts. In the other order, a document uploaded between the two steps would be in the dump without its file.

Do not pass `--delete` to `aws s3 sync`. The copy then keeps the files of documents that were deleted after the dump, and an older dump stays usable. Remove old copies when the dumps that need them expire, so that deleted documents do not stay in the backup for ever.

### Dump of a running service

The service can keep running. The dump is one consistent moment of the database and includes:

- Jobs that were running. After the restore, a replica takes them over when their lease has ended ([`INGEST_LEASE`](configuration.md#environment-variables)) and finishes them.
- The freeze of the writers, if one was active, and the markers for checkpointed deletion and grants mode.
- The recorded vector store, index, host and active generation.

A dump does not include roles, passwords, original files or the Pinecone index.

### How often

- **Database**: The time between two backups is the work you can lose. Use point-in-time recovery if you cannot accept a day. It restores the moment before the failure, so few or no later deletions and permission changes are missing. Keep dumps as well, for example daily, because they do not depend on the server.
- **Files**: Copy them after each dump. With point-in-time recovery, copy them continuously or turn on bucket versioning.
- **List of documents**: Save it every few minutes to a place outside the database. After a restore it shows [which documents were deleted later](#later-deletions).

  ```sh
  psql "$DATABASE_URL" -Atc "SELECT id, incarnation FROM documents" | LC_ALL=C sort > "$BACKUP_DIR/documents.txt"
  ```

- **Extra dump**: Make one before each upgrade, reindex and grants cutover.

## Restore

**Warning:** A restored database does not know what happened after the backup. Deleted documents are back and are found by queries, and withdrawn permissions are valid again. Repeat [later deletions](#later-deletions) and [later permission changes](#grants-mode) before users reach the service.

Open a new shell for the restore. In it, `DATABASE_URL` is the restored database and `S3_BUCKET` the bucket that the restored service will use. `OLD_DATABASE_URL` is the damaged database, if it can still be read.

1. Stop all replicas, scheduled jobs and maintenance commands of the old deployment, and keep the old database, bucket and index as they are.

2. Create an empty database with pgvector available if you use it, on the same or a later major version of PostgreSQL. Then restore the roles. For a role that exists, `psql` prints `already exists`, which is harmless. Set the passwords afterwards.

   ```sh
   psql "$DATABASE_URL" -qf "$BACKUP_DIR/roles.sql"
   ```

3. Restore the dump. It prints nothing and exits with `0`. After an error the database is still empty, so correct the cause and repeat the command.

   ```sh
   pg_restore --exit-on-error --single-transaction --dbname="$DATABASE_URL" "$BACKUP_DIR/quarry.dump"
   ```

4. If the bucket is lost, copy the files into a new one. If it survived, keep using it.

   ```sh
   aws s3 sync "s3://$BACKUP_BUCKET" "s3://$S3_BUCKET"
   ```

5. [Check the restored state](#check-the-restored-state).

6. Repeat the [later deletions](#later-deletions). In grants mode, repeat deletions and permission changes together, in the order that [Grants mode](#grants-mode) describes.

7. Start one replica with the settings of the old deployment and the new `DATABASE_URL` and `S3_BUCKET`, still without access for users. `GET /readyz` answers `{"status":"ready"}`. Wait until no document that was in work is `processing`.

8. With Pinecone, [check the index](#check-a-pinecone-index).

9. Ask a question whose answer you know, download one file, and open the service for users. Make a new backup.

If the database was lost without a clean stop, also follow [writer journal failover and recovery](deployment.md#writer-journal-failover-and-recovery) before step 7. Requests that the old service sent to Pinecone or S3 can still take effect, and the restored journal does not list them.

### Check the restored state

```sh
psql "$DATABASE_URL" -c "SELECT status, count(*) FROM documents GROUP BY status" \
  -c "SELECT state, count(*) FROM ingest_jobs GROUP BY state" \
  -c "SELECT active_generation, frozen, legacy_store, legacy_target FROM vector_state" \
  -c "SELECT activated_at FROM document_deletion_activation" \
  -c "SELECT grant_catalog_corpus_authz_mode()"
```

- **Documents and jobs**: The counts match the time of the backup. Jobs in `running` are finished by the first replica.
- **`active_generation`**: The replicas need the same `VECTOR_GENERATION`, vector store and index. If you switched after the backup, the restored database still names the old target, and replicas with the new one do not start.
- **`frozen`**: `f`. If it is `t`, the backup was made during a freeze. [Thaw the writers](deployment.md#reindex-procedure) after the check.
- **`activated_at`**: Empty if checkpointed deletion was activated after the backup or never. In the first case, [activate it again](deployment.md#activate-checkpointed-deletion) before the replicas start.
- **Mode**: `grants` or `service`, equal to `AUTHZ_MODE`. If it is `service` although you had switched to grants, see [recovery and retention](grant-catalog.md#recovery-and-retention).

Then compare the files:

```sh
psql "$DATABASE_URL" -Atc "SELECT s3_key FROM documents WHERE s3_key IS NOT NULL" | LC_ALL=C sort > "$BACKUP_DIR/recorded.txt"
aws s3api list-objects-v2 --bucket "$S3_BUCKET" --prefix documents/ --query "Contents[].Key" --output text | tr '\t' '\n' | LC_ALL=C sort > "$BACKUP_DIR/stored.txt"
echo "missing files:"; comm -23 "$BACKUP_DIR/recorded.txt" "$BACKUP_DIR/stored.txt"
echo "files without a document:"; comm -13 "$BACKUP_DIR/recorded.txt" "$BACKUP_DIR/stored.txt"
```

Both lists are empty when database and files belong together. If the bucket is newer than the database:

- **Missing files** belong to documents that were deleted or replaced after the backup.
- **Files without a document** were uploaded after the backup. Upload them again as documents, then remove the old objects. No Quarry command finds them, because the restored upload journal does not know them either.

With `VECTOR_STORE=postgres`, the vectors come from the same dump. This query returns no rows. Replace `chunk_vectors` with `chunk_vectors_<generation>` if `active_generation` is not `legacy`:

```sh
psql "$DATABASE_URL" -c "SELECT d.id, d.chunk_count, count(v.chunk_id) AS vectors FROM documents d LEFT JOIN chunk_vectors v ON v.document_id = d.id WHERE d.status = 'completed' GROUP BY d.id, d.chunk_count HAVING count(v.chunk_id) <> d.chunk_count"
```

### Later deletions

Find the documents that the backup contains and production no longer had. If the old database can be read, save its list first. Otherwise use the last [saved list](#how-often).

```sh
psql "$OLD_DATABASE_URL" -Atc "SELECT id, incarnation FROM documents" | LC_ALL=C sort > "$BACKUP_DIR/documents.txt"
```

```sh
psql "$DATABASE_URL" -Atc "SELECT id, incarnation FROM documents" | LC_ALL=C sort > "$BACKUP_DIR/restored.txt"
comm -23 "$BACKUP_DIR/restored.txt" "$BACKUP_DIR/documents.txt"
```

Each line is one document that was deleted, or replaced under the same ID, as `<document-uuid>|<incarnation-uuid>`. Delete them before a replica starts. The command exits with `0`, and the comparison above then prints nothing for documents that are gone:

```sh
make cleanup IDS="<document-uuid>@<incarnation-uuid>"
```

If checkpointed deletion is not active, pass only `<document-uuid>`.

Without the old database and without a list, look for `DELETE` requests with status `200` in the access logs after the time of the backup. In grants mode the logs contain no document IDs, so the list is the only source outside the database.

### Check a Pinecone index

The index is not part of the dump. If it survived, it is newer than the restored database:

- Vectors of documents that were uploaded after the backup are still there. Queries do not return them, because PostgreSQL does not know the documents.
- Documents that were deleted after the backup have no vectors. Such a document shows as `completed`, no query finds it, and nothing reports it.

1. Preview and remove vectors without a document, as described in [vector index maintenance](deployment.md#vector-index-maintenance). Uploads must be paused. The second command prints the same counts as the first, and a third run prints zero.

   ```sh
   make reconcile
   make reconcile ARGS="-apply"
   ```

2. Create an empty index of the same dimension and stage the documents into it. Without `-max-embed-calls`, staging copies existing vectors and stops at the first document that has none. The active index is only read. The [profile](development.md#profile) must be recorded or [attested](deployment.md#reindex-procedure) first, which needs a moment without running jobs.

   ```sh
   make reindex ARGS="-generation <name> -target-store pinecone -target-index <new-index> -profile profile.json -apply"
   ```

   `"complete":true` means that every document has its vectors. `"stopped":"embedding call budget"` means that the first completed document after `next_after` has none.

3. Name that document, with the value of `next_after`:

   ```sh
   psql "$DATABASE_URL" -Atc "SELECT id FROM documents WHERE status = 'completed' AND id > '<next_after>' ORDER BY id LIMIT 1"
   ```

   Delete it if it is a later deletion. Otherwise delete it and upload its file again under a new ID. Then repeat step 2.

When staging is complete, either keep the old index and delete the new one, or continue with step 4 of the [reindex procedure](deployment.md#reindex-procedure) to switch. Do not switch while documents lack vectors: verification uses the vectors of the old index and fails.

### Lost index

**Warning:** If the active Pinecone index is lost, v0.4.3 cannot return the corpus to service. Staging computes all vectors again from PostgreSQL, but verification needs the old index, so the new one cannot be activated. Turn on deletion protection for the index in Pinecone.

An index with another name, or with the same name on another host, is refused with `vector generation identity drifted`. The way out is a new installation into which you upload the documents again. The text of documents that were sent as JSON is in the column `documents.content`.

### Grants mode

Grants, principals and audit records are in the same dump. After the restore:

- Permissions and principals that were withdrawn after the backup are valid again.
- Audit records since the backup are missing. Save both audit tables of the old database, if it can be read, before you discard it.

Keep every batch file that you apply, outside the database. If the old database can be read, this lists what the restored one lacks:

```sh
for u in "$OLD_DATABASE_URL" "$DATABASE_URL"; do
  psql "$u" -Atc "SELECT revision, coalesce(batch_id::text, 'deleted ' || document_id) FROM grant_catalog_policy_audit ORDER BY revision"
done
```

Each line is a revision with its batch or deletion. Repeat what is missing in this order, before users reach the service: a deletion also raises the revision, so a batch that was applied before it is refused with `stale revision` if the deletion comes first. The preview prints the current revision with `"dry_run":true`, the second command the next one:

```sh
go run ./scripts/grant-catalog -dry-run < batch.json
go run ./scripts/grant-catalog < batch.json
```

If a batch is refused as stale, [prepare a new batch](grant-catalog.md#prepare-a-batch) with the same changes.

## Practise the Restore

Practise after each release that changes the database, and at least every few months. A backup that was never restored is not proven.

**Warning:** Never run a drill against the production index or bucket. A replica on a restored copy finishes old jobs there, and `make reconcile ARGS="-apply"` removes every vector that the older copy does not know. Use a database, a bucket and an index that exist only for the drill.

### With PostgreSQL vectors

1. Use a separate database server and an empty bucket, and a shell and credentials that cannot reach production.
2. Follow the [restore](#restore) from step 2 to step 9, with the backup as the only source.
3. Compare the counts and one known answer with production, note how long it took, and delete the database and the bucket.

### With Pinecone

A restored database accepts only the index that it recorded, which is the production index. Switch the copy to its own index **before** any replica, `make cleanup` or `make reconcile` uses it. The API key must be able to read the production index and write to the drill index, so a wrong index name is the main risk.

1. Make the backup at a moment without running jobs, and do step 3 before anyone deletes a document. Otherwise attestation or verification of the copy fails.
2. Restore the database and the files as in steps 2 to 5 of the [restore](#restore).
3. In a shell with the restored `DATABASE_URL`, the drill bucket and `PINECONE_INDEX_NAME` of production, attest the source and fill the drill index. These commands only read the production index:

   ```sh
   make reindex ARGS="-attest-source -apply -profile profile.json"
   make reindex ARGS="-generation drill -target-store pinecone -target-index <drill-index> -profile profile.json -apply"
   make reindex ARGS="-freeze -apply -generation drill"
   make reindex ARGS="-generation drill -target-store pinecone -target-index <drill-index> -profile profile.json -verify -apply -sample-size <chunks> -min-recall 0.9 -max-p95 1s"
   make reindex ARGS="-activate -generation drill -apply"
   ```

   Stop at the first command that fails. Skip the first one if the profile is recorded already. The freeze takes at least one minute.

4. Set `PINECONE_INDEX_NAME` to the drill index and `VECTOR_GENERATION=drill`, and start one replica. From here on, the copy refuses the production index.
5. Resume the writers. The command prints `"frozen":false`.

   ```sh
   make reindex ARGS="-thaw -apply"
   ```

6. Compare one known answer with production, upload one test file, and delete the database, the bucket and the drill index.

The five commands of step 3 print, in this order: `"applied":true`, `"complete":true`, `"Settled":true`, `"passed":true`, and `"active_generation":"drill"` with `"applied":true`. `<chunks>` is the number of test queries, for example 100, and at most the `staged_chunks` of the second command. Verification fails if the corpus has fewer chunks than that.
