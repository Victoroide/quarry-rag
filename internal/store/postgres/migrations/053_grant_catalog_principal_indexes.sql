-- A principal's own documents and the read grants it holds are found by
-- principal, so the emptiness check before a search, the exact-scope probe and
-- the ranking of a principal that reads few documents read that principal's
-- rows instead of every row of both tables. Views, rows and privileges are
-- unchanged.
--
-- Each build holds a SHARE lock on its table until the migration commits, so
-- writes to the table wait while it builds. Ownership is indexed before grants
-- because catalog imports write ownership before grants: taking the locks in
-- the same order makes an import and this migration wait for each other
-- instead of deadlocking.
CREATE INDEX grant_catalog_document_ownership_principal
    ON grant_catalog_document_ownership (tenant_id, principal_id, document_id);
CREATE INDEX grant_catalog_document_grants_principal
    ON grant_catalog_document_grants (tenant_id, principal_id, document_id) WHERE can_read;
