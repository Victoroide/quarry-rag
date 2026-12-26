# Grant catalog

The grant catalog stages tenant-bound access in the metadata database. Ownership imports remain pending until document validation can publish readiness.

## Subject identity

In `AUTHZ_MODE=grants`, all nine data routes (`POST /ingest`, `POST /query`, `GET /documents`, `POST /documents/search`, `GET /documents/{doc_id}`, `GET /documents/{doc_id}/file`, `GET /documents/{doc_id}/text`, `PATCH /documents/{doc_id}`, and `DELETE /documents/{doc_id}`) enforce the subject verifier. Each request must send one valid `X-Service-Token` and one `Authorization` bearer header, each carrying a single credential. See [Authentication](api.md#authentication) for route and `AUTHZ_MODE=service` behavior.

### Access token

- Must be an RFC 9068 access token with `at+jwt` media type, an RS256 signature, a local `kid`, and compact size of at most 8 KiB.
- Must match the configured issuer exactly and carry the configured audience as a string or a single-element array.
- Must include subject, client ID, token ID, issued-at, and expiry claims with a positive lifetime of at most 5 minutes.
- The issue time and, when present, `nbf` can be up to 30 seconds in the future. Expiry is always exact: a token is refused from its `exp` on, at admission and before each disclosure. Neither rule has a setting, so keep the clocks of the issuer and the service synchronized. One valid token can serve multiple requests.
- Reserve the Quarry audience for delegated subject tokens at the issuer, exclude client-credentials grants from issuing tokens for it, and keep issuer subject identifiers stable.
- With [authorization discovery](mcp.md#authorization-discovery), the audience is the public address of the MCP endpoint. Callers of the API then need tokens for the same audience.

### Trust key file

- Supply a regular local JWKS file of at most 64 KiB with a top-level `keys` array and an RFC 3339 `expires_at` timestamp.
- Include at most 16 public RSA signing keys of at least 2,048 bits with distinct `kid` values, exporting `kty`, `n`, `e`, and `kid`.
- When present, `use`, `alg`, and `key_ops` must identify RS256 signature verification.
- Keep the file and its directory writable only by the trusted operator; on Windows, enforce write restrictions with filesystem ACLs.
- A missing, unreadable, invalid, or expired file makes the authority unavailable.

When a file that was good is refused, the server logs one line at `ERROR`, `trust file refused`, with the `path` and the failed `check`. When the file is good again, it logs `trust file accepted again` at `INFO`. Each replica writes at most one of these lines in a minute, however many requests fail. A change within that minute is logged by the first request or readiness check after it, if it lasts, so the `INFO` line can come up to a minute after the repair. No line warns before the expiry.

| `check` | What to correct |
|---|---|
| `file_missing`, `file_unreadable` | The path, or the read permission of the server's user. A symbolic link must stay inside the directory of the file. |
| `file_type`, `file_size` | The path names no regular file, or the file is larger than 64 KiB. |
| `file_permissions` | Group or others can write the file. |
| `format` | The file is not one JSON object with unique field names. |
| `expires_at`, `keys` | This field is missing or breaks a rule of the list above. |
| `expired` | The time in the `expires_at` field of the line has passed. |
| `audit_record` | PostgreSQL did not store the audit record of a changed file, so its keys are not used yet. |

### Key rotation

- Rotate by atomically replacing the file on each replica: include both keys during overlap, then remove the retired key.
- Each trust check enforces the file policy and hashes the bytes it reads; a stalled filesystem read can delay its caller while unchanged trust checks proceed independently.
- Each replica serializes a trust change through a candidate reread, a successful `trust_key_load` allow audit, and a final reread of the same unexpired bytes before use.
- A running request checks its key again before each inventory page, status answer, signed file address, accepted upload, deletion and query disclosure. A removed key ends it with `401` and unavailable trust data with `503`; a listing that has started ends as described in [GET /documents](api.md#get-documents).
- While another request publishes a trust change, this check waits up to three seconds for the result, so a rotation with overlap does not interrupt running requests. A check that then publishes the change itself also waits for its audit record, at most two seconds.
- Replicas can share the same trust files and audit schema during an upgrade; roll back only to a build that audits trust changes before publishing them.

### Gate responses

- Use TLS between clients and trusted ingress, with protected transport from ingress to Quarry.
- The verified, case-sensitive issuer and subject select the active provisioned principal and tenant in PostgreSQL; caller-supplied headers, token roles, and email have no effect.
- After resolving the principal, the gate rechecks that the current key set is still valid and contains the signing key.
- The gate returns generic `401` for invalid credentials, `403` for an absent or disabled principal, and `503` for unavailable authority or a pending trust transition. Readiness also returns `503` while trust data is transitioning or unavailable; subsequent checks can retry, and liveness continues to report process availability.
- The gate passes only the internal principal, tenant, and exact expiry in the request context and bounds that context's deadline at credential expiry.

### Refused tokens

The caller gets the same `401` for every refused token. The reason is in the `subject_auth` rows of the [audit table](#corpus-cutover-and-security-audit) with outcome `deny`; the `X-Request-ID` header of the answer finds the row. The first failed check gives the reason, so a token can have more faults than its reason names:

| `reason` | Meaning |
|---|---|
| `malformed_token` | The value is not a signed token in compact form, or is larger than 8 KiB. |
| `invalid_token_header` | The header has no `kid`, or has a field that the gate refuses, such as an embedded key. |
| `algorithm_not_allowed` | `alg` is not `RS256`. |
| `wrong_token_type` | `typ` is not `at+jwt`, for example in an ID token. |
| `untrusted_signature` | No key of the trust file signed the token, for example after the key was retired. |
| `wrong_issuer`, `wrong_audience` | `iss` or `aud` differs from `AUTHZ_ISSUER` or `AUTHZ_AUDIENCE`. |
| `invalid_claims` | A required claim is missing or has a wrong form. |
| `invalid_lifetime` | The token is valid for more than five minutes, or ends before it starts. |
| `not_yet_valid` | `iat` or `nbf` is more than 30 seconds ahead. Compare the clocks of the issuer and the server. |
| `credential_expired` | `exp` has passed. Compare the clocks if the token is new. |

`untrusted_signature` does not say whether the server knows the `kid`, and no reason holds a value from the token. Builds without this list record `invalid_or_expired_token` for all of them, so a search over older rows or a mixed deployment needs that reason too.

## Database roles

Use separate logins for the schema owner, serving, each operator and audit access, and set `DATABASE_URL` to the appropriate login for each command. Keep the owner credential off request-serving and operator hosts.

Substitute the corpus schema for `public` in the SQL below, and follow the [metadata schema rule](deployment.md#postgresql-metadata-schema) for `DATABASE_SCHEMA` and search path order. If other applications need to create objects in `public`, use a dedicated owner-controlled corpus schema.

### Create the logins

Connect to the database of Quarry with `psql` as its administrator. This login must own the database and be able to create roles; it needs no superuser rights. `vector` is needed only for pgvector. If the service does not let the administrator install it, a superuser has to.

```sql
CREATE EXTENSION IF NOT EXISTS pgcrypto;
CREATE EXTENSION IF NOT EXISTS vector;
CREATE ROLE quarry_owner LOGIN;
CREATE ROLE quarry_service LOGIN;
CREATE ROLE quarry_operator LOGIN;
CREATE ROLE quarry_auditor LOGIN;
GRANT quarry_owner TO CURRENT_USER;
ALTER SCHEMA public OWNER TO quarry_owner;
REVOKE quarry_owner FROM CURRENT_USER;
```

Then set a password for each login, for example with `\password quarry_owner`.

The metadata owner must own the schema, because the catalog refuses every import while another role can create objects there. In PostgreSQL 14, only a superuser can give `public` away. Use a dedicated schema instead: replace the `ALTER SCHEMA` line with `CREATE SCHEMA quarry AUTHORIZATION quarry_owner;` and set `DATABASE_SCHEMA=quarry`.

### Apply the schema and check it

Apply migrations as `quarry_owner` before starting a restricted serving login. A server with such a login that starts while they run can get its turn between two of them. It then tries the next one, has no right to it and stops; start it again when all have finished. For pgvector, add the [vector size](#pgvector-and-generation-privileges). Upgrades need `USAGE`, `CREATE` and ownership of the existing metadata tables.

```sh
go run ./scripts/grant-catalog -migrate
```

Before granting catalog execution, revoke schema `CREATE` from `PUBLIC` and every non-owner role, including roles from which a login inherits privileges. Inspect existing objects before trusting a previously writable schema. Run this as `quarry_owner`:

```sql
REVOKE CREATE ON SCHEMA public FROM PUBLIC, quarry_service, quarry_operator, quarry_auditor;
SELECT acl.grantee::regrole AS role_with_create
FROM pg_namespace AS schema
CROSS JOIN LATERAL aclexplode(coalesce(schema.nspacl, acldefault('n', schema.nspowner))) AS acl
WHERE schema.nspname = 'public' AND acl.privilege_type = 'CREATE';
SELECT login, has_schema_privilege(login, 'public', 'CREATE') AS can_create
FROM (VALUES ('quarry_service'), ('quarry_operator'), ('quarry_auditor')) AS roles(login);
```

Proceed when the first query lists only `quarry_owner` and each login returns `false` for `can_create`. If it lists `quarry_owner` next to another role such as `pg_database_owner`, the schema still belongs to that role: run the last three statements of [Create the logins](#create-the-logins) first. `quarry_owner` then applies the role grants.

```sql
GRANT USAGE ON SCHEMA public TO quarry_service, quarry_operator, quarry_auditor;
GRANT SELECT ON public.schema_migrations TO quarry_service;
GRANT EXECUTE ON FUNCTION public.vector_bind_legacy(text, text, text),
  public.vector_writer_state() TO quarry_service;
GRANT SELECT (name, profile) ON public.vector_generations TO quarry_service, quarry_operator;
GRANT SELECT, INSERT, UPDATE, DELETE ON public.documents, public.chunks,
  public.ingest_jobs, public.document_fingerprints TO quarry_service;
GRANT SELECT, INSERT, UPDATE ON public.document_pdf_extractions TO quarry_service;
GRANT SELECT, INSERT, UPDATE ON public.document_deletions TO quarry_service;
GRANT EXECUTE ON FUNCTION public.evaluation_fixture_claimable(uuid, text),
  public.evaluation_fixture_reserved(uuid), public.document_deletion_active(),
  public.document_deletion_active_shared(),
  public.document_deletion_reserved(uuid), public.hosted_vector_revision_visible(uuid, uuid) TO quarry_service;
GRANT SELECT (revision) ON public.grant_catalog_policy_revision TO quarry_operator;
GRANT EXECUTE ON FUNCTION public.grant_catalog_source_snapshot(uuid) TO quarry_operator;
GRANT EXECUTE ON FUNCTION public.grant_catalog_import_batch(text, boolean) TO quarry_operator;
GRANT EXECUTE ON FUNCTION public.grant_catalog_authorize_ingest(uuid, uuid, text, uuid),
  public.grant_catalog_lock_ingest_permission(uuid, uuid, text),
  public.grant_catalog_bind_accepted_document(uuid, uuid, text, uuid, uuid, boolean),
  public.grant_catalog_publish_accepted_document(uuid, uuid),
  public.grant_catalog_document_tenant(uuid, uuid),
  public.grant_catalog_policy_state(uuid, uuid),
  public.grant_catalog_inventory_policy_state(uuid, uuid),
  public.grant_catalog_list_documents(uuid, uuid, uuid, integer, text, boolean),
  public.grant_catalog_get_document(uuid, uuid, uuid, boolean),
  public.grant_catalog_authorize_file(uuid, uuid, uuid),
  public.grant_catalog_lock_file_principal(uuid, uuid),
  public.grant_catalog_authorize_file_advisory(uuid, uuid, uuid),
  public.grant_catalog_authorize_delete(uuid, uuid, uuid, uuid),
  public.grant_catalog_record_deletion_owner(uuid, uuid, uuid, uuid),
  public.grant_catalog_read_revision(uuid, uuid),
  public.grant_catalog_corpus_authz_mode(),
  public.grant_catalog_corpus_authz_mode_shared(),
  public.grant_catalog_record_security_audit(text, uuid, uuid, bigint, text, text, text, uuid, uuid) TO quarry_service;
GRANT SELECT ON public.grant_catalog_active_principals, public.grant_catalog_readable_documents,
  public.grant_catalog_document_sets_live, public.grant_catalog_document_set_readable TO quarry_service;
GRANT EXECUTE ON FUNCTION public.vector_writer_state(),
  public.grant_catalog_backfill_candidates(uuid, integer),
  public.grant_catalog_publish_verified_document(uuid, uuid, text, text),
  public.grant_catalog_hosted_backfill_candidates(uuid, integer),
  public.grant_catalog_publish_hosted_backfill(uuid, uuid, uuid, text, text, text),
  public.grant_catalog_activate_grants(boolean),
  public.grant_catalog_create_document_set(uuid, uuid, integer, text, uuid[], integer),
  public.grant_catalog_purge_document_sets(integer) TO quarry_operator;
GRANT SELECT ON public.grant_catalog_policy_audit, public.grant_catalog_security_audit TO quarry_auditor;
```

If serving replicas enable the source upload journal, apply the [source upload journal database grants](deployment.md#source-upload-journal-database-grants).

Apply the next block only for replicas with `HOSTED_VECTOR_MANIFEST=true`, which record and sweep hosted vector revisions. Owner-defined triggers handle retirement, and readers consult `hosted_vector_revision_visible`.

```sql
GRANT SELECT, INSERT, UPDATE, DELETE ON public.hosted_vector_manifests,
  public.hosted_vector_revisions, public.hosted_vector_cleanups TO quarry_service;
```

Apply the next block only for replicas with `OCR_PROVIDER=tika`, which keep the files of waiting scans in PostgreSQL. A replica without these rights does not start with that setting.

```sql
GRANT SELECT, INSERT, UPDATE, DELETE ON public.waiting_scans TO quarry_service;
GRANT SELECT, DELETE ON public.removed_scans TO quarry_service;
```

### Pgvector and generation privileges

Preinstall `pgvector` as a database administrator or run as an owner with extension privileges, and make the extension schema visible to the owner and serving logins. Pass the vector size when preparing the table and indexes. It must be the `EMBEDDING_DIMENSIONS` of the server, which defaults to `1024`; a server with another value does not start and names both sizes.

```sh
go run ./scripts/grant-catalog -migrate -vector-dimensions 1024
```

```sql
GRANT SELECT, INSERT, UPDATE, DELETE ON public.chunk_vectors TO quarry_service;
```

Before deploying pgvector binaries that support tagged documents, grant the following privilege to restricted serving and qualified cleanup logins so they can check active and in-progress hosted revisions before recording a local deletion receipt:

```sql
GRANT SELECT (document_id, incarnation, state) ON public.hosted_vector_manifests TO quarry_service;
```

[`make recut`](development.md#new-cut-of-stored-documents-scriptsrecut) runs with the serving login, including its manifest grants above if the replicas have them, and `AUTHZ_MODE=grants`. It also reads whether another vector index is staged:

```sql
GRANT SELECT (state) ON public.vector_generations TO quarry_service;
```

Whole-table `SELECT, INSERT, UPDATE, DELETE` grants on `chunk_vectors` and `chunk_vectors_<generation>` cover the `pages`, `table_ids`, and `row_ids` columns from migration `039_vector_layout_provenance.sql`. Installations using column-level grants must add `SELECT`, `INSERT`, and `UPDATE` on those layout columns (plus `DELETE` on the table) for serving and maintenance roles before starting upgraded binaries:

```sql
-- Column-restricted serving or maintenance upgrade for migration 039
GRANT SELECT (chunk_id, document_id, chunk_index, doc_type, collection, text, kind, quality, token_count, embedding, pages, table_ids, row_ids),
  INSERT (chunk_id, document_id, chunk_index, doc_type, collection, text, kind, quality, token_count, embedding, pages, table_ids, row_ids),
  UPDATE (document_id, chunk_index, doc_type, collection, text, kind, quality, token_count, embedding, pages, table_ids, row_ids),
  DELETE ON public.chunk_vectors TO quarry_service;
```

- A serving login with rights on single columns of `documents` and `chunks` also needs `GRANT SELECT (xmin) ON public.documents, public.chunks` to notice a document that is cut again or replaced during a query. Without it, such a query answers as if the document did not exist, and the server logs one warning.
- After migration 057, a login with rights on single columns keeps its searches and listings, but without the [row numbers of tables](api.md#csv-and-tsv-files), and the server logs one warning. `GRANT SELECT (table_rows) ON public.documents` and `GRANT SELECT (table_row_first, table_row_last) ON public.chunks` add them within a minute. To store tables, such a login also needs `UPDATE (table_rows)` on `documents` and `INSERT` on the two columns of `chunks`; until then only the tables fail, and `make recut` lists them.
- After a `REVOKE` on these columns, searches, listings and status requests can fail for up to a minute, because the server looks at its rights once a minute. A restart ends this.
- After migration 059, a login with rights on single columns needs `GRANT SELECT (embedded_name) ON public.documents` for `make recut` and `make reindex`. Both have to know which name the stored vectors hold, and stop without the right. Serving needs no new right with `EMBEDDING_CONTEXT=none`.
- After migration 060, a login with rights on single columns needs `GRANT SELECT (sheet_line, sheet_line_chunk), INSERT (sheet_line, sheet_line_chunk) ON public.chunks` for [workbooks](api.md#excel-workbooks). The right to read is enough for searches and `make reindex`.
- Without this grant, uploads go on, but workbooks are stored without the sheet in their vectors and count as outdated, and hits have no `table_heading`. `make recut` lists workbooks in `failed`, `make reindex` stops, and `make words` stores their words without the sheet. The server logs one warning.
- With [names in vectors](configuration.md#names-in-vectors), such logins of the servers and of `make recut -context` need `GRANT SELECT (embedded_name), UPDATE (embedded_name) ON public.documents`. The servers do not start with `EMBEDDING_CONTEXT=name` without the right to write. Without the right to read, the [check at the start](deployment.md#check-at-the-start) does not know stored names.
- Apply vector function grants as metadata owner after migrating a new or existing corpus. First startup binds the configured target via the owner-installed initialization function, and subsequent startups validate it. `vector_writer_state()` lets serving transactions participate in freezes.
- Restrict freezes, verification approval, activation and all other access to the generation tables to the maintenance login. The serving and operator logins read only `name` and `profile` of `vector_generations`, with a grant [above](#apply-the-schema-and-check-it), and for `make recut` also `state`. A corpus from before 0.10.0 needs it before a server or an operator command can run with [other text settings](deployment.md#documents-stored-before) than the recorded ones.
- A non-owner maintenance login running `make reindex` also needs `EXECUTE` on `grant_catalog_document_tenant(uuid, uuid)` plus [vector reindex database privileges](deployment.md#vector-reindex-database-privileges).
- Before starting serving replicas on a promoted pgvector generation, grant the same table privileges on `chunk_vectors_<generation>` as table owner and prepare exact-scope indexes if enabled. Serving validates dimensions and indexes without ownership or schema creation privileges.
- After renaming a corpus schema, follow the [metadata schema rule](deployment.md#postgresql-metadata-schema); catalog entry points and document cleanup stay with the renamed corpus.

### Catalog and audit access

- The serving login needs no catalog table privilege; it reads only the four relations granted above (`grant_catalog_active_principals`, `grant_catalog_readable_documents`, `grant_catalog_document_sets_live`, and `grant_catalog_document_set_readable`) and executes the granted owner-rights functions. It needs no privilege on `evaluation_fixtures` receipts; see the [staging evaluation guide](development.md#evidence-evaluation) for fixture-enabled deployments.
- The catalog owner and database administrators have administrative access. Assign each operator a separate internal database login and avoid shared operator logins.
- Audit records capture the authenticated PostgreSQL session login, revision, batch UUID, payload digest, and timestamp. Deleting an assigned document records the login, deleted identity, and resulting revision. Keep audit tables and backups restricted and retain audit records, including import receipts, with the catalog.

### Upgrade an existing serving role

Apply each grant after the schema owner runs the named migration and before starting upgraded processes, substituting deployed schema and role names.

#### Core and deletion predicates

- Migrations `019_evaluation_fixture_guards.sql` and `023_deletion_predicates.sql` add owner-defined predicates and deletion receipts used by ordinary admission, job leasing, removal, deletion-mode checks, and guarded ID-only deletion even when fixtures are disabled and checkpointed deletion is inactive. Guarded ID-only deletion can also insert and update receipts. The serving login reads the activation marker through owner-defined functions and needs no privilege on the marker table.
- Migration `025_hosted_vector_manifest.sql` adds `hosted_vector_revision_visible`, which every query uses to match a hit with the document's active hosted revision, even when `HOSTED_VECTOR_MANIFEST` is disabled. Replicas enabling the flag also need the manifest table grants above.

```sql
-- Serving role upgrade for migrations 019, 023 and 025
GRANT SELECT, INSERT, UPDATE ON public.document_deletions TO quarry_service;
GRANT EXECUTE ON FUNCTION public.evaluation_fixture_claimable(uuid, text),
  public.evaluation_fixture_reserved(uuid), public.document_deletion_active(),
  public.document_deletion_reserved(uuid), public.hosted_vector_revision_visible(uuid, uuid) TO quarry_service;
```

The serving login's existing `SELECT` on `public.document_pdf_extractions` satisfies the `SECURITY INVOKER` layout claim trigger from `040_layout_pdf_claim_capability.sql`; no new runtime grants are needed.

After `030_deletion_mode_lock.sql` and before starting with a hosted or offline vector store in any authorization mode, grant `document_deletion_active_shared`. Admission to incarnation-tagged backends calls it when `HOSTED_VECTOR_MANIFEST` is off even while checkpointed deletion is inactive; PostgreSQL vector admission does not.

```sql
-- Serving role upgrade for migration 030
GRANT EXECUTE ON FUNCTION public.document_deletion_active_shared() TO quarry_service;
```

#### Authorization and catalog upgrades

Grant feature-specific privileges before enabling each feature:

- After `020_owned_ingestion.sql`: `SELECT` on `grant_catalog_active_principals` and `EXECUTE` on the five serving and two operator functions before enabling [owned ingestion](#owned-ingestion) or scoped backfill.
- After `024_document_operations.sql`: `EXECUTE` on `grant_catalog_policy_state`, `grant_catalog_list_documents`, `grant_catalog_get_document`, `grant_catalog_authorize_file`, `grant_catalog_authorize_delete`, and `grant_catalog_record_deletion_owner` before enabling [scoped document operations](#scoped-document-operations).
- After `026_authorized_retrieval.sql`: `SELECT` on `grant_catalog_readable_documents` and `EXECUTE` on `grant_catalog_read_revision` before enabling [authorized retrieval](#authorized-retrieval).

After `029_authz_corpus_mode.sql`, grant `grant_catalog_corpus_authz_mode()` before starting upgraded processes (readiness, data routes, and writer preflight checks call it even in `AUTHZ_MODE=service`). Grant `grant_catalog_record_security_audit(text, uuid, uuid, bigint, text, text, text, uuid, uuid)` before enabling grants mode.

```sql
-- Serving role upgrade for migration 029
GRANT EXECUTE ON FUNCTION public.grant_catalog_corpus_authz_mode() TO quarry_service;
GRANT EXECUTE ON FUNCTION public.grant_catalog_record_security_audit(text, uuid, uuid, bigint, text, text, text, uuid, uuid) TO quarry_service;
```

After `031_document_sets.sql`, grant serving read access to the two live set relations before enabling [document sets](#document-sets), and grant operators execution of both set functions; neither login gets privileges on the set tables.

```sql
-- Role upgrade for migration 031
GRANT SELECT ON public.grant_catalog_document_sets_live, public.grant_catalog_document_set_readable TO quarry_service;
GRANT EXECUTE ON FUNCTION public.grant_catalog_create_document_set(uuid, uuid, integer, text, uuid[], integer),
  public.grant_catalog_purge_document_sets(integer) TO quarry_operator;
```

Pause operator grant imports and let in-flight imports finish before applying `034_scoped_file_advisory.sql`. Apply the migration as schema owner, grant these permissions, then deploy upgraded serving replicas. Operator imports can resume after the migration and keep their existing entry point. Keep the existing file authorization grant for older replicas and rollback.

```sql
GRANT EXECUTE ON FUNCTION public.grant_catalog_lock_file_principal(uuid, uuid),
  public.grant_catalog_authorize_file_advisory(uuid, uuid, uuid) TO quarry_service;
```

After `036_corpus_writer_mode_lock.sql`, grant `grant_catalog_corpus_authz_mode_shared()` before starting lock-aware processes in either authorization mode, keeping the existing grants for unlocked reads and operator cutover.

```sql
-- Serving role upgrade for migration 036
GRANT EXECUTE ON FUNCTION public.grant_catalog_corpus_authz_mode_shared() TO quarry_service;
```

After `037_inventory_policy_revisions.sql`, grant `grant_catalog_inventory_policy_state(uuid, uuid)` before starting upgraded processes, keeping `grant_catalog_policy_state` for older replicas and rollback. Both inventory revision tables are private; during database-owner maintenance on a serving corpus, use ordinary catalog row writes with the inventory constraint deferred and capture triggers enabled.

```sql
GRANT EXECUTE ON FUNCTION public.grant_catalog_inventory_policy_state(uuid, uuid) TO quarry_service;
```

### Writer operation grants

Migration 045 lets logins with the existing vector writer barrier read the current setting. With the barrier disabled, these logins need no new grants. Before enabling the barrier, grant these functions to logins performing protected workflows (substituting schema and login names), and grant drain diagnostics only to the login authorized to freeze writers.

```sql
GRANT EXECUTE ON FUNCTION public.vector_writer_operation_begin(uuid, uuid, text, text, text, text, integer, timestamptz),
  public.vector_writer_operation_mark(uuid, uuid),
  public.vector_writer_operation_finish(uuid, uuid),
  public.vector_writer_operation_attempt(uuid, uuid, integer, text, text),
  public.vector_writer_operation_attempt_reply(uuid, uuid, integer, text, numeric, text),
  public.vector_writer_operation_release(uuid, uuid, boolean)
  TO quarry_service, quarry_operator, quarry_reindex, quarry_cleanup;
GRANT EXECUTE ON FUNCTION public.vector_writer_operation_drain_status()
  TO quarry_reindex;
```

Migration 050 adds the last three functions. With the barrier enabled, a login missing any of them is refused at admission with an error naming the missing grant, so grant them before starting upgraded binaries; pre-migration binaries keep using the dispatch mark without new grants. Migration 050's settlement and stopped-sender release functions stay owner-only.

Keep the journal and attempt tables owner-only. Mode changes and abandoned operations require the owner login; see the [durable maintenance writer barrier](deployment.md#durable-maintenance-writer-barrier).

## Owned ingestion

In `AUTHZ_MODE=grants`, `POST /ingest` uses owned ingestion for a verified principal. This path requires `INGEST_CONTENT_DEDUP=off` and a store that supports owners.

### Acceptance order

Every step that can reveal or change shared state runs after authorization:

1. Parse the request body under the usual size limits. For multipart requests, refuse an upload field named in the query first, then read the full body before deciding so field order cannot alter enforcement ([multipart field rules](api.md#variant-b-multipart-form-upload)). Reject top-level metadata keys matching (case-insensitively) ownership or index labels: tenant, owner, principal, incarnation, document or chunk identifiers, collection, document type, vector revision and attempt tags, and stored chunk fields.
2. Check the principal's create permission on the tenant-local collection; without it, return `403`.
3. Resolve the document UUID. A server-generated UUID creates a new document. A supplied UUID works only as the principal's pending reservation in the same collection or as the principal's own current document (a retry); every other supplied UUID (missing, unreserved, deleted, unassigned, or owned by someone else) returns the same `404` and stops. Reservations have no expiry and stay usable while pending.
4. Detect file type, extract text, defer OCR, and store the original under an object key naming the document, intended incarnation, and attempt. With `SOURCE_UPLOAD_JOURNAL=true`, owned multipart uploads stage a journal row first and leave unadopted uploads for [reclamation](development.md#source-upload-reclamation-scriptsreconcile). With the journal off, a refused acceptance removes only its own attempt's object, and an uncertain acceptance keeps it when the stored key matches the attempt or lookup fails.

### Transaction and completion

- The acceptance transaction locks the principal and collection create permission until commit, so revocation waits or is already visible. It stores the document with private identity and intended incarnation, queues one job, records ownership with origin `accepted` and readiness unset, and spends any reservation.
- Revocation before commit returns `403`; a document replaced since authorization returns `404`; an expired credential checked in the transaction returns `401` and removes the attempt's object.
- An owner's retry returns a duplicate when completed, in-progress when processing, requeues when failed (only with current create permission and queue capacity), and conflicts on different content or collection. In mixed PDF OCR mode, retrying a historical PDF whose stored identity is parser text runs the bounded legacy parser again after confirming ownership and create permission; the second acceptance rechecks both, matching text follows retry rules, and different or missing text conflicts. Only the owner sees these outcomes.
- A tenant gets a new place in the [ingestion queue](configuration.md#environment-variables) only while it holds fewer places than are free, and it keeps the places that it has. One tenant alone can fill half of the queue. Jobs without a tenant count only toward the queue.
- A worker takes its next job from the tenant with the fewest running jobs, and chooses at random between equal tenants. Within a tenant, the job that has been due longest comes first. [Scans with Tika](api.md#scans-with-tika) have their own [order](architecture.md#worker-queue-mechanics), but count as running jobs of their tenant.
- No step reads or registers a shared content fingerprint, including retries of historical documents and job completion.
- Jobs carry catalog tenant and incarnation (never a subject token), so an accepted job can finish after token expiry. Hosted vectors carry a server-authored `tenant_id` beside revision and attempt tags so a retired lease or incarnation cannot publish into or remove a replacement's data. Completion publishes readiness for accepted documents in the completion transaction.

## Scoped document operations

Scoped document handlers authorize inventory, status, original-file signing, and deletion for a verified principal in grants mode. Every scoped response and error sets `Cache-Control: private, no-store`, and handlers never fall back to unscoped stores (`503`).

### Inventory and status

- Listing and status apply same-tenant ownership or `read` grants inside SQL before ordering, counting, limiting, or streaming. They expose accepted `processing`, `failed`, and `completed` documents plus verified historical assignments, excluding unverified legacy rows and `deleting` documents.
- A credential that expires during a listing or status lookup returns `401`, or ends an unpaginated listing that has already started with incomplete JSON.
- Omitted or empty `collection` filters across the caller's tenant without granting default collection access; `after` is an exclusive UUID cursor.
- Each tenant and principal has an inventory revision starting at zero that advances in the transaction changing identity, activity, effective create rights, grants, ownership, or document visibility. The primary database recheck compares this revision and principal activity before releasing a page, status lookup, or streaming batch; imports, query authorization, and audit still use the catalog-wide revision.
- Responses omit raw `s3_key` values and map internal `last_error` messages on failed rows to `no_text`, `ocr_result_expired`, `ocr_text_too_large`, `embedding_limit`, `no_chunks`, `ocr_failed`, or `processing_failed`.

### Original-file signing

- [`GET /documents/{doc_id}/text`](api.md#get-documentsdoc_idtext) is refused with `400`, because no grant covers the whole text of a document. The audit records the refusal as `file_sign` with the reason `text_unsupported`.
- The store verifies active principal status and ownership or `read` plus `download` grants before signing. Before checkpointed deletion is active, shared document and principal row locks guard the check.
- Once active, signing takes shared advisory locks on the document intent key and then the tenant/principal key, reads authorization in a fresh statement, and holds both locks through the mandatory allow audit commit. Checkpointed deletion takes the document key exclusively; grant imports take distinct affected principal keys exclusively in sorted order before locking documents or policy revision.
- A mutation winning the lock is visible to signing; a mutation waiting on signing takes effect only after the signing transaction ends. Already-issued presigned addresses keep their original expiry. Advisory locks avoid authorization tuple-lock writes and multixacts, while the allow audit still writes WAL and commits.
- Apply principal and grant changes through operator import; for trusted owner-only SQL bypassing these locks, drain scoped signing and keep it paused until commit.
- Requested presigned URL lifetime is the smaller of `900` seconds and whole seconds remaining before token expiry; signing returns `401` with less than 1 second left. Missing, unassigned, unverified, denied, read-only, deleting, absent-original, or storage-disabled lookups return the same `404` with zero signing calls.

### Owner-only deletion

See [the grants-mode API contract](api.md#delete-documentsdoc_id) and [checkpointed deletion](api.md#checkpointed-deletion).

- Authorization and the incarnation-pinned `document_deletions` intent commit atomically under the caller's request and credential deadline before detached cross-store cleanup runs. Confirmed cancellation or token expiry before commit leaves the document intact (`503` or `401`) with zero vector or object-store calls.
- When the intent `COMMIT` reply is lost, a bounded check inspects PostgreSQL transaction status, server instance identity, and the `(document_id, incarnation)` receipt on the primary writer: a confirmed commit resumes detached cleanup for that incarnation without affecting any replacement UUID (and credential expiry during detached cleanup does not reclassify it to `401`), a confirmed rollback keeps the precommit failure, and an unconfirmed outcome returns retryable `500` (`commit_unconfirmed` in security audit) without exposing internal identifiers or touching external stores.

## Authorized retrieval

In `AUTHZ_MODE=grants`, `POST /query` runs authorized retrieval for a verified principal. It requires a verified subject and a vector store that enforces read scopes. If either is missing, it returns `503` before anything is embedded. A store without the capability, including the in-memory fake, is refused, and no branch of a scoped request falls back to an unfiltered search.

### Request scope

A request derives its scope from the verified tenant and principal, readable documents, and current policy revision. A document is readable when its principal is active, its current incarnation has a ready ownership row held by the principal or a direct `read` grant, and the document is complete. The scope intersects with `allowed_document_ids`, `collection`, and `filter_doc_type`:

- An omitted or `null` allowlist uses all readable documents, unless `REQUIRE_DOCUMENT_ALLOWLIST` requires one (`400`).
- An explicit empty list matches nothing and never widens the scope.
- Well-formed foreign, deleted, or unknown UUIDs drop out without error.
- An empty intersection returns the localized no-evidence response in both answer modes with no embedding, vector, reranking, or generation call.

### Search

The scope applies to the similarity probe, entity previews, explicit and automatic routing, the selected LOCAL document, GLOBAL retrieval, sparse LOCAL top-up, hosted refill, and fallback after a failed probe.

- pgvector joins `grant_catalog_readable_documents` inside the ranking statement for exact-scope probe, exact ranking, and approximate ranking, filtering grants and current incarnation before ordering and `LIMIT`. Nothing lists membership, so [`MAX_ALLOWED_DOCUMENT_IDS`](configuration.md#environment-variables) limits only the inline allowlist.
- Pinecone sends tenant, allowed incarnations, and allowed document IDs to the default namespace in requests of at most 10,000 values per predicate. Before embedding, the service lists readable members and returns `422` `scope_too_large` if they exceed [`MAX_ALLOWED_DOCUMENT_IDS`](configuration.md#environment-variables), without truncation.
- A Pinecone vector matches only with the tenant and an identity of the document: a revision tag, a hosted revision, or the `document_incarnation` alone on records moved from PostgreSQL vectors. An incarnation on the record must be the one the caller may read; a historical hosted revision without one is decided by PostgreSQL. Historical vectors without an identity never match. A Pinecone index with selective metadata indexing must keep the fields of this match filterable ([Metadata Indexing](deployment.md#metadata-indexing)).

The query embeds only after confirming a non-empty scope within capacity. Both backends then apply the same candidate checks.

### Candidate and preview checks

Hosted hits are untrusted references. Any hit with a contradicting tenant label or missing a listed member's incarnation tag is dropped on return.

Remaining candidates are matched against completed PostgreSQL chunks joined to the principal's readable relation for identity, body digest, category, and incarnation before scores merge or previews load. Previews load only for readable documents, so unreadable documents cannot affect routing or diagnostics. Responses and model inputs use verified fields, and probe candidates influencing routing, previews, or counts are rechecked at release.

### Disclosure checks

Before each reranker or synthesis request, each JSON release, and each `context`, `delta`, and `done` frame, the service rechecks exact credential expiry without skew, signing key trust, principal standing, policy revision from the primary database, and every contributing document and preview. No-evidence responses undergo the same check. A revision lower than one already observed is a lagging read and counts as unavailable authority.

| Outcome | Before the first byte | After streaming began |
|---|---|---|
| Credential expired | `401` `unauthorized` | terminal `error` event, `unauthorized` |
| Database, trust data or scope capability unavailable | `503` `unavailable` | terminal `error` event, `unavailable` |
| Grant, principal, document or preview changed | `403` `forbidden` | terminal `error` event, `forbidden` |
| The document that evidence routing chose is no longer readable when it is searched | `503` `evidence_changed` | not applicable |
| A document is cut again or replaced between a search and the check of its hits | `503` `evidence_changed` | not applicable |
| Scope above hosted capacity | `422` `scope_too_large` | not applicable |

Each outcome uses a fixed message with no identifier or count. A failure cancels upstream work and sends nothing from the rejected disclosure. The decision for a send is bounded by its immediately preceding check. A read that was authorized at dispatch can still be in flight when a grant changes, so a revocation stops the next disclosure, not one already delivered or a request already accepted by a model provider.

Evidence-only queries never call a reranker or model. Responses set `Cache-Control: private, no-store`, the service keeps no shared retrieval, answer, or preview cache, and the Go client and stdio tools return only what the response carries.

### Residual channels

A shared approximate index can shift recall or latency as contents change even when every returned row is authorized. Measure recall, p50 and p95 query-start and frame latency, and database statements per request for deployment corpus, backend, and scope sizes against service mode. Use exact search over the authorized relation or separate indexes for independent search behavior. Provider-side prompt caching and data already sent to a model provider are outside the service's control.

## Document sets

A document set is an immutable, expiring list of document incarnations that one principal can select with one UUID, up to [`DOCUMENT_SET_MAX_MEMBERS`](configuration.md#environment-variables), instead of an inline `allowed_document_ids` list constrained by the 1 MiB request body and [`MAX_ALLOWED_DOCUMENT_IDS`](configuration.md#environment-variables). A set is only a selector and grants no permission.

Enable [`DOCUMENT_SETS_ENABLED`](configuration.md#environment-variables) only with `AUTHZ_MODE=grants`, pgvector or Pinecone, and after every replica runs a build accepting `document_set_id` (older builds reject it with `400`). In `service` mode, a shared credential identifies a calling tier rather than a person, so a set reference would become a transferable capability; keep large selections in the calling application until subjects are verified.

### Create a set

Run the operator command with the operator login in `DATABASE_URL` to read a manifest from standard input and print the reference as JSON, replacing `<tenant UUID>` and `<principal UUID>` with the owning tenant and principal UUIDs:

```sh
go run ./scripts/document-sets -tenant <tenant UUID> -owner <principal UUID> \
  -ttl 1h -import-key nightly-report < manifest.txt
```

Manifest validation runs before any database work:

- Format: one 36-character hyphenated document UUID per line (LF or CRLF). Empty manifests create an empty set. Blank lines, non-hyphenated or malformed values, and nil UUIDs are rejected.
- Limits: raw manifests above 8 MiB or with more raw entries than `DOCUMENT_SET_MAX_MEMBERS` are rejected before canonicalization; remaining IDs are deduplicated before connecting.

Creation runs in one transaction and enforces these rules:

- The server assigns an opaque UUID and immutable revision, recording tenant, owning principal, operator login, and expiry (`-ttl` defaults to 1 hour and takes whole seconds from 1 second to 24 hours; `0` is refused).
- Every member must be a completed document the owner can read now; its current incarnation is stored with composite tenant constraints and unique membership. An unknown, foreign, unfinished, or unreadable member fails the whole creation with one message that does not say which member or why, so no partial set is ever published. An owner that is unknown or disabled in the tenant also fails creation.
- An owner can hold at most 16 unexpired sets; per-owner creations serialize so concurrent calls cannot exceed the cap.
- `-import-key` names one set per owner: retrying with identical members returns the original reference with `replayed: true` and its original expiry; changed members fail with `import key conflict`; the key is free once expired.
- Each creation purges up to four of the owner's expired sets; `-purge-expired` alone purges expired sets of all owners in bounded steps and prints the count removed.

### Use a set

See the [query contract](api.md#document-sets) for request fields, reference resolution, status codes (`403`, `404`, `422`), intersection rules, `DOCUMENT_SET_MAX_BATCHES` pricing, and mid-request disclosure checks.

- Deleting a document removes it from every set, and a document recreated under the same UUID has a new incarnation that no set names.
- The set, live grants, and incarnation also decide candidate checks, routing previews, and every later release, so a document outside the set is never previewed or released, even if a store returns it.
- pgvector adds the set to the [join inside the ranking statement](#search). Scope is exact, though selective sets can still return fewer eligible chunks than requested or miss nearer chunks under an approximate index.
- Pinecone embeds once and searches the intersection sequentially in partitions of at most 10,000 documents (carrying tenant, collection, and type filters). It buffers at most the requested hit count per partition, merges verified hits by descending vector score and ascending chunk ID, deduplicates across partitions, and truncates after merging. Optional hosted refill is unused, and transport retries are disabled so every retry counts against `DOCUMENT_SET_MAX_BATCHES`.
- First attempts never exceed the total priced before embedding, and retries spend only what that total leaves. The checks before each batch, model request, release, and streamed frame include key trust.
- The database clock decides expiry, and a set past its recorded expiry by the service's own clock is also unusable.

### Tune pgvector exact search

Use the [pgvector document-set recall evaluation](development.md#pgvector-document-set-recall) to choose [`PGVECTOR_EXACT_SCOPE_MAX`](configuration.md#environment-variables) on deployment data. Because a member can hold multiple eligible chunks, the cutoff uses chunk counts. The serving index is cosine HNSW; the evaluation also tests a fixture-only cosine IVFFlat index.

The reference rule evaluates positive cutoffs of 100, 1,000, 10,000, and 100,000 chunks across nonempty configured-strategy cells at k=50 with eligible chunks at or below the cutoff, across both layouts and both sample types:

- At least one included cell must exist, and every included cell must select exact search with strict recall 1, zero timeouts, and p95 full-query latency of 50 ms or less.
- At least one included cell must have mean strict recall below 0.95 on verified HNSW plans at the default threshold.
- The evaluation reports the largest passing cutoff, or 0 when none passes, with the supporting cell and sample counts and one `recommendation_reason`:
  - `no_candidate_cells`: no included cell.
  - `cutoff_passes`: a cutoff passes.
  - `no_verified_hnsw_baseline`: no verified HNSW plan at the default threshold for any included cell.
  - `verified_hnsw_recall_sufficient`: verified HNSW recall of at least 0.95 at the default threshold for every included cell.
  - `partial_verified_hnsw_baseline`: default-threshold baselines only partly from verified HNSW plans.
  - `exact_requirements_not_met`: exact search misses a requirement.
- A cutoff of 0 for lack of verified HNSW plans means no completed default-threshold sample at k=50 ran on HNSW (due to planner choice or timeouts) and does not show HNSW recall is sufficient. The 50 ms budget is a reference for this fixture; profile the same rule with deployment data and its latency budget.

The reference evaluation ran twice on 200,000 documents of Qdrant-FineWeb-10B. Both runs publish cutoff 0 with reason `no_verified_hnsw_baseline`: none of the 1,922 default-threshold baseline samples across 62 included cells ran on HNSW, and no sample timed out. The planner chose an exact plan that starts from document-set members, reads their chunks through the document index and sorts by distance. Every natural and configured cell was `exact`, and every forced index cell was `unavailable`. The forced cells switch sequential scans off (`enable_seqscan` off) but leave the exact plan available, so they do not show that no index plan exists.

Both runs measured plan `exact` at k=50 and threshold 0 on both table layouts and on hash and correlated samples. Latency crosses 50 ms p95 between 2,000 and 10,000 members. At a threshold at or above the set size, counting the scope adds cost: 2,000 members took 31.1 to 60.7 ms p95 in the second run at thresholds 10,000 and 100,000.

| Set size (members) | p50 (ms) | p95 (ms) |
|---|---|---|
| 1 | 5.0 to 11.3 | 5.4 to 20.3 |
| 100 | 6.1 to 9.9 | 6.5 to 24.1 |
| 200 | 6.7 to 8.1 | 7.4 to 19.0 |
| 2,000 | 19.7 to 23.3 | 20.7 to 37.4 |
| 10,000 | 73.4 to 95.5 | 78.7 to 269.9 |
| 20,000 | 157.8 to 197.2 | 190.7 to 345.8 |
| 100,000 | 613.7 to 828.3 | 706.8 to 1,140.5 |

A search without a document set ranks every chunk the principal can read, so its cost grows in the same way. The next table uses the same 200,000 documents with one chunk each, 31 queries, k of 5, 10 and 50, and `PGVECTOR_EXACT_SCOPE_MAX` at 2,000. The times include counting the scope. None of the recorded plans used the vector index.

| Readable chunks | p95 (ms) |
|---|---|
| 200 | 4.3 to 5.1 |
| 2,000 | 24.7 to 31.9 |
| 4,000 | 47.2 to 54.8 |
| 10,000 | 94.1 to 102.5 |
| 20,000 | 185.8 to 202.4 |
| 50,000 | 426.9 to 468.6 |
| 100,000 | 531.5 to 889.3 |

At about 4,000 readable chunks, p95 reaches the 50 ms reference. The value of k makes little difference. Raising `PGVECTOR_EXACT_SCOPE_MAX` does not help either: larger scopes are already ranked exactly, and the count takes time of its own. With the setting at 0, the 2,000-chunk scope took 16.7 to 27.2 ms. [Every search has a plan of its own](architecture.md#postgresql-vector-schema), so later searches on a connection take as long as the first ones.

To shorten a slow search, reduce what it ranks. A [document set](#create-a-set) of up to 2,000 members stays within 50 ms in the first table. A `collection` filter also leaves fewer chunks to rank, but its effect on latency was not measured.

## Assign historical documents

Assigning an existing document keeps its stored identity policy, so a historical retry never registers a shared match once assigned. Ownership starts unreadable and is published only by [scoped backfill](development.md#scoped-metadata-backfill) after verifying current chunks and vectors. Refresh the assignment if a bound property changes, which includes a [metadata change](api.md#patch-documentsdoc_id) before readiness is published, verify again if chunks change, and wait for outstanding vector mutations to settle before publishing readiness. Vectors require a validated tenant and incarnation, including vectors in legacy namespaces.

## Prepare a batch

Read the policy revision and capture a source snapshot for each document to assign, supplying an explicit tenant, owner, and collection (even when empty). The source version is an opaque 64-character lowercase hexadecimal SHA-256 digest binding these document properties:

- Document ID, effective incarnation (the document ID when no incarnation is stored), collection, and document type.
- Fingerprint, content deduplication policy, content, metadata, content preview, and text source.
- Original filename, file type, and object key.
- Status, chunk count, creation and completion timestamps, scoped vector format, vector attempt, and required-incarnation flag.

The digest distinguishes null from empty values and remains stable across unrelated schema additions, assignment markers, untagged-vector stamps, visibility observations, error text, generic update timestamps, and lease or vector mutation bookkeeping.

```sql
SELECT revision FROM grant_catalog_policy_revision;
SELECT * FROM grant_catalog_source_snapshot('10000000-0000-4000-8000-000000000004');
```

### Upgrade the source version

1. Pause source snapshots, grant imports, and scoped backfill before applying migration 043.
2. Apply migration 043 before rolling out compatible binaries. Replicas that share the database then compute the same digest through existing SQL functions; older binaries accept the format and ignore unembedded migration history. Existing ready access, grants, audit records, and committed-batch replays (same login, batch ID, and equivalent JSON payload) remain intact.
3. For unapplied batches or pending imported assignments, read the current policy revision and take fresh snapshots. For pending imports, confirm owner, tenant, and incarnation still match and use the current collection, then preview and apply a fresh batch ID before rerunning scoped verification; recapture and revalidate if snapshot or revision changes.
4. For already-ready pre-upgrade assignments, omit the assignment entry and supply the current incarnation on grant entries.
5. Resume paused jobs after cutover.

Keep migration 043 applied when rolling back binaries, and keep the `grant_catalog_source_documents` view in place while import or backfill jobs are active. Restoring a pre-migration backup restores the old digest and policy state; prepare fresh batches for uncommitted work against the restored database.

### Upgrade hosted scoped backfill

Apply migration 044, then run these grants as schema owner before using the upgraded Pinecone backfill command. Use the upgraded operator binary for hosted scoped backfill throughout a mixed-version rollout; older serving binaries and existing pgvector backfill stay compatible.

```sql
GRANT EXECUTE ON FUNCTION public.grant_catalog_hosted_backfill_candidates(uuid, integer),
  public.grant_catalog_publish_hosted_backfill(uuid, uuid, uuid, text, text, text),
  public.vector_writer_state() TO quarry_operator;
```

Keep migration 044 applied when rolling back binaries. Suspend hosted scoped backfill on corpora with hosted manifests if the operator binary rolls back; already-verified ownership stays ready.

### Batch format

Pass one JSON object on standard input with required headers `batch_id` and `expected_revision`, plus at least one entry across the optional groups. The first batch of a corpus without documents has nothing to assign, so it only names who can use and fill it. Replace the issuer and subject with those of your access tokens:

```json
{
  "batch_id": "10000000-0000-4000-8000-000000000007",
  "expected_revision": 0,
  "tenants": [
    {"tenant_id": "10000000-0000-4000-8000-000000000002"}
  ],
  "principals": [
    {"tenant_id": "10000000-0000-4000-8000-000000000002", "principal_id": "10000000-0000-4000-8000-000000000003", "issuer": "example-issuer", "subject": "owner", "enabled": true}
  ],
  "collections": [
    {"tenant_id": "10000000-0000-4000-8000-000000000002", "collection": ""}
  ],
  "create_permissions": [
    {"tenant_id": "10000000-0000-4000-8000-000000000002", "principal_id": "10000000-0000-4000-8000-000000000003", "collection": "", "can_create": true}
  ]
}
```

This batch shows every group, for a corpus with documents. Replace the synthetic incarnation and source version values below with those from the source snapshot.

```json
{
  "batch_id": "10000000-0000-4000-8000-000000000001",
  "expected_revision": 0,
  "tenants": [
    {"tenant_id": "10000000-0000-4000-8000-000000000002"}
  ],
  "principals": [
    {"tenant_id": "10000000-0000-4000-8000-000000000002", "principal_id": "10000000-0000-4000-8000-000000000003", "issuer": "example-issuer", "subject": "owner", "enabled": true},
    {"tenant_id": "10000000-0000-4000-8000-000000000002", "principal_id": "10000000-0000-4000-8000-000000000008", "issuer": "example-issuer", "subject": "reader", "enabled": true}
  ],
  "collections": [
    {"tenant_id": "10000000-0000-4000-8000-000000000002", "collection": ""}
  ],
  "create_permissions": [
    {"tenant_id": "10000000-0000-4000-8000-000000000002", "principal_id": "10000000-0000-4000-8000-000000000003", "collection": "", "can_create": true}
  ],
  "assignments": [
    {"tenant_id": "10000000-0000-4000-8000-000000000002", "principal_id": "10000000-0000-4000-8000-000000000003", "collection": "", "document_id": "10000000-0000-4000-8000-000000000004", "source_version": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
  ],
  "grants": [
    {"tenant_id": "10000000-0000-4000-8000-000000000002", "principal_id": "10000000-0000-4000-8000-000000000008", "document_id": "10000000-0000-4000-8000-000000000004", "incarnation": "10000000-0000-4000-8000-000000000005", "can_read": true, "can_download": false}
  ],
  "reservations": [
    {"tenant_id": "10000000-0000-4000-8000-000000000002", "principal_id": "10000000-0000-4000-8000-000000000003", "collection": "", "document_id": "10000000-0000-4000-8000-000000000006"}
  ]
}
```

Entity and lifecycle rules:

- **Principals and permissions**: An exact issuer and subject pair binds immutably to one principal and tenant; set `enabled` to `false` to disable access. Collections are tenant-local; `can_create` permits uploads and eligible retries (`false` revokes it). Owners can read, sign, delete, and retry their own ready documents. Direct `can_read` covers query, list, and status; adding `can_download` permits signing; setting both `false` removes the grant.
- **Assignments and reservations**: Assignments require an enabled owner and exact stored collection; refreshing a pending assignment updates collection and source snapshot together for the same owner and incarnation. Reservations require an enabled principal and unused UUID and allocate one intended incarnation. An assignment spends a reservation only for matching UUID, incarnation, tenant, principal, and collection; assigning another incarnation marks the old reservation superseded.
- **Deletion**: Deleting an assigned document removes its ownership and direct grants in the same transaction, while incarnation history and reservation records survive UUID reuse. Remove assigned rows via audited deletion before truncating `documents`.

Input constraints:

- Use lowercase canonical nonzero UUIDs, exact case for identity and collection values, and a nonnegative signed 64-bit integer for `expected_revision`.
- Identity fields are 1 to 1,024 UTF-8 bytes; collection labels are 0 to 128 UTF-8 bytes (empty is valid).
- Create permissions and reservations require canonical service labels in UTF-8 databases (stream-safe NFC, no leading/trailing whitespace, no control or format characters); collection and assignment entries accept exact historical labels.
- Both operator entry points limit raw input to 256 KiB, reject duplicate JSON fields, allow at most 500 entries total, and allow each target once per group.

## Validate, apply and recover

Save the batch as `batch.json` and run both commands as the operator login:

```sh
go run ./scripts/grant-catalog -dry-run < batch.json
go run ./scripts/grant-catalog < batch.json
```

Direct SQL and command previews use one snapshot for receipt, revision, and reference checks, returning the observed revision for a new batch. Applying a valid batch commits all entries, the incremented revision, and the audit receipt together; every new committed batch advances the revision once, even if entries restate current values. Stale revisions or exhausted counters are rejected. The import command allows 30 seconds for database work, with a 25-second statement timeout and a 5-second lock timeout.

```json
{"revision":0,"dry_run":true,"replayed":false}
{"revision":1,"dry_run":false,"replayed":false}
```

A refused batch changes nothing, and the message names what to correct without repeating values of an entry:

- **Entry**: The group and the number of the first wrong entry, counted from 1, as in `invalid or conflicting grants entry 2`, and what that entry has to match.
- **JSON**: The line and column of the error.
- **Revision**: `expected_revision` and the current revision.
- **Schema**: The commands that leave `CREATE` to the owner, when another role can create objects in the catalog schema. The cutover gives the same message. An administrator without superuser rights runs `ALTER SCHEMA` as in [Create the logins](#create-the-logins).

Retain the submitted batch until its outcome is confirmed. After an interrupted or uncertain response, resubmit the exact batch under the same login: a committed batch returns its recorded revision with `replayed: true`, while a changed payload or login for that UUID is rejected. If it never committed and the revision is stale, read the current revision, take fresh snapshots, then prepare and preview a new batch with a new UUID before applying it. Invalid or failed batches leave policy and revision intact; investigate unexpected SQLSTATEs from operator database records without logging batch contents.

---

## Corpus cutover and security audit

Migration `029_authz_corpus_mode.sql` records corpus authorization mode in `grant_catalog_corpus_mode` (`service` by default, fenced to `grants` once activated) and creates the append-only security audit log `grant_catalog_security_audit`.

Serving replicas compare their configured mode with `grant_catalog_corpus_authz_mode()` and fail readiness and admissions on mismatch. Readiness reuses a passed check for `HEALTH_CACHE_TTL` and a failed one for at most 1 second; data routes and writer preflight read the marker independently. Acceptance, claim, and publication transactions hold a shared lock on the marker until completion, while cutover takes an exclusive lock so admitted transactions finish first. Later writes from mismatched replicas fail with `ErrAuthzModeMismatch`.

Follow the [grants cutover deployment sequence](deployment.md#grants-cutover) before previewing or activating grants. Migration 038 requires checkpointed deletion to be active for both operations, including replays. The switch hides every document that is not [assigned and verified](#assign-historical-documents), and no command takes it back. Run as the [operator login](#database-roles):

```sh
go run ./scripts/grant-catalog -activate-grants -dry-run
go run ./scripts/grant-catalog -activate-grants
```

The read-only preview can run while a writer holds the marker lock. Activation locks the catalog, advances `grant_catalog_policy_revision`, and records a `corpus_cutover` row in `grant_catalog_security_audit` in one transaction; failure leaves mode, revision, and audit unchanged. On a 5-second lock timeout or uncertain result, inspect the marker and drain blocked writers before retrying; replays report `already_active: true`.

### Recovery and retention

For rollback, close ingress, keep both activation markers, retain serving-role execution grants, and redeploy only a lock-aware build enforcing scoped incarnation-qualified deletion with `AUTHZ_MODE=grants`. Returning to service-only trust requires a separately authorized trust-boundary change through an isolated legacy corpus or an operator migration with a trusted gateway enforcing every operation.

A restored backup carries its own markers. If it predates cutover, re-fence older binaries, reapply the final ownership delta, and follow the [grants cutover sequence](deployment.md#grants-cutover) before reopening ingress.

Audit retention is deployment-defined; only the schema owner can prune or archive rows by `recorded_at` (serving, operator, and auditor logins cannot delete them). `grant_catalog_security_audit` stores bounded actor fields (`tenant_id`, `principal_id`, or `operator`), `policy_revision`, `action`, `outcome`, bounded `reason`, and `request_id`, omitting raw `sub`, credentials, presigned URLs, and text excerpts:

- From migration `035`, `grant_catalog_record_security_audit(...)` accepts only `ingest`, `query`, `document_list`, `document_status`, `file_sign`, `document_delete`, `subject_auth`, and `trust_key_load` with outcome `allow`, `deny`, or `error`, leaving `operator` NULL on runtime rows.
- Ingest acceptance, file signing, and deletion intents record allow events inside their PostgreSQL transactions. Subject authentication, queries, listing, and status fail closed if required allow audits fail, and record denials or errors.
- A `subject_auth` row has a tenant and principal ID only after the gate found the principal. Rows with the reason `principal_missing_or_disabled` have neither, because the gate reads active principals only. To find the user of such a row, let the calling service log the `X-Request-ID` of the answer. A request without a valid service token is refused before the database is used, so it has an `http request` line in the server log and no audit row.
- An answer that refuses a request waits at most two seconds for its audit record. A record that still waits for a database connection is finished after the answer, within 15 seconds and at most 16 at a time. A lost record leaves the warning `record security audit event` in the log.
- Owner-defined operator functions and `mirror_policy_audit` write `corpus_cutover` and `grant_import` rows with a named operator in the same transaction; a historical row with either action and NULL `operator` is not evidence of an operator action. The mirror also records ownership deletion as `document_delete` with reason `ownership_deleted` and the acting login in `operator`, whereas serving deletion intents have NULL `operator`.
- Grant `SELECT` on `grant_catalog_security_audit` to `quarry_auditor` only; the schema owner can modify rows, and the serving login writes runtime events through the audit function.

### Operational telemetry

In grants mode, log error fields and trace exceptions and status descriptions use three categories: `operation failed`, `operation canceled`, and `operation timed out`. The lines about the [trust key file](#trust-key-file) name its path and the failed check. SQL traces omit statement text and record only a recognized SQL verb or `OTHER`. Panic and extraction child diagnostics use fixed log messages, and telemetry omits document, object, and upload identifiers and disables content capture. API responses, restricted audit records, and durable ingestion and cleanup diagnostics keep their existing formats.

Fatal errors from `cmd/server` in grants mode combine a fixed stage with one of those categories (for example, `server error: startup: postgres: operation failed`) and omit underlying error details from stderr. Configuration failures use `startup: configuration`, including invalid explicit `AUTHZ_MODE` values, and name the setting and its rule while keeping configured values, paths, addresses, and parser texts out of stderr. If the stored vectors have another size than configured, `startup: postgres vectors` names `EMBEDDING_DIMENSIONS` and both sizes. Service mode retains detailed fatal diagnostics.

Upgrade every grants-mode replica and worker to apply this behavior across the deployment. In a mixed deployment, each replica uses its binary's format; rolling back to a category-only build removes stages from later failures and restores detailed output for failures before tracing setup completes. Telemetry already exported remains subject to destination retention policies.
