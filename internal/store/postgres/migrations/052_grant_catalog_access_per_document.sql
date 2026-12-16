-- The set relation is replaced first, in the order a reading statement locks
-- these relations, so a statement that has already locked it finishes instead
-- of deadlocking with this migration.

-- A set member is checked against its own ownership row, document and the
-- owner's grant, so a query starts from the members instead of from every
-- document the owner may read. The live-set relation already requires an
-- active owner.
CREATE OR REPLACE VIEW grant_catalog_document_set_readable AS
SELECT s.set_id, s.tenant_id, s.owner_principal_id AS principal_id, m.document_id, m.incarnation, o.collection, d.doc_type
FROM grant_catalog_document_sets_live s
JOIN grant_catalog_document_set_members m ON m.set_id = s.set_id AND m.tenant_id = s.tenant_id
JOIN grant_catalog_document_ownership o ON o.tenant_id = m.tenant_id AND o.document_id = m.document_id
    AND o.incarnation = m.incarnation
JOIN documents d ON d.id = o.document_id AND COALESCE(d.incarnation, d.id) = o.incarnation
    AND d.collection = o.collection AND d.grant_catalog_assigned AND d.status = 'completed'
WHERE o.ready AND (o.principal_id = s.owner_principal_id OR EXISTS (
    SELECT 1 FROM grant_catalog_document_grants g
    WHERE g.tenant_id = o.tenant_id AND g.document_id = o.document_id AND g.incarnation = o.incarnation
        AND g.principal_id = s.owner_principal_id AND g.can_read));

-- Access is decided one document at a time. Owners and readers come from
-- separate branches without grouping: an owner's own grant adds nothing to
-- ownership, so the second branch keeps only grants to other principals.
-- Columns, rows, owner and privileges are unchanged.
CREATE OR REPLACE VIEW grant_catalog_document_access AS
SELECT o.tenant_id, o.principal_id, o.document_id, o.incarnation, o.collection, TRUE AS can_read,
       TRUE AS can_download, TRUE AS is_owner
FROM grant_catalog_document_ownership o
JOIN grant_catalog_active_principals p ON p.tenant_id = o.tenant_id AND p.principal_id = o.principal_id
JOIN documents d ON d.id = o.document_id AND COALESCE(d.incarnation, d.id) = o.incarnation
    AND d.collection = o.collection AND d.grant_catalog_assigned
WHERE o.ready
UNION ALL
SELECT o.tenant_id, g.principal_id, o.document_id, o.incarnation, o.collection, TRUE,
       g.can_download, FALSE
FROM grant_catalog_document_grants g
JOIN grant_catalog_active_principals p ON p.tenant_id = g.tenant_id AND p.principal_id = g.principal_id
JOIN grant_catalog_document_ownership o ON o.tenant_id = g.tenant_id AND o.document_id = g.document_id
    AND o.incarnation = g.incarnation
JOIN documents d ON d.id = o.document_id AND COALESCE(d.incarnation, d.id) = o.incarnation
    AND d.collection = o.collection AND d.grant_catalog_assigned
WHERE o.ready AND g.can_read AND g.principal_id <> o.principal_id;

-- Set creation checks each requested member the same way, so the check starts
-- from the request instead of from every document the owner may read. The
-- owner row stays locked and enabled for the whole call, which is the active
-- owner the readable relation required. Only the member check changes.
-- Replacing the function keeps its owner and privileges and locks no relation.
CREATE OR REPLACE FUNCTION grant_catalog_create_document_set_impl(
    p_tenant UUID, p_owner UUID, p_ttl_seconds INTEGER, p_import_key TEXT, p_documents UUID[], p_max_members INTEGER)
RETURNS TABLE (result_set UUID, result_revision UUID, result_expires TIMESTAMPTZ, result_members INTEGER, result_replayed BOOLEAN)
LANGUAGE plpgsql AS $$
DECLARE
    ids UUID[];
    digest BYTEA;
    started TIMESTAMPTZ;
    existing grant_catalog_document_sets%ROWTYPE;
    created grant_catalog_document_sets%ROWTYPE;
    active INTEGER;
    inserted BIGINT;
BEGIN
    IF p_tenant IS NULL OR p_owner IS NULL OR p_documents IS NULL OR p_max_members IS NULL OR p_ttl_seconds IS NULL
       OR p_max_members NOT BETWEEN 1 AND 100000 OR p_ttl_seconds NOT BETWEEN 1 AND 86400
       OR (p_import_key IS NOT NULL AND octet_length(p_import_key) NOT BETWEEN 1 AND 128)
       OR COALESCE(array_ndims(p_documents), 1) <> 1
       OR cardinality(p_documents) > p_max_members
       OR EXISTS (SELECT FROM unnest(p_documents) AS u(id) WHERE u.id IS NULL) THEN
        RAISE SQLSTATE 'QD001' USING MESSAGE = 'invalid document set request';
    END IF;

    -- Creations for one owner run one at a time, and a concurrent change to the
    -- owner waits for the creation or is already visible to it.
    PERFORM 1 FROM grant_catalog_principals p
    WHERE p.tenant_id = p_tenant AND p.principal_id = p_owner AND p.enabled
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RAISE SQLSTATE 'QD005' USING MESSAGE = 'unknown or inactive owner';
    END IF;

    -- Expired rows leave in small steps, so no creation pays for an unbounded cleanup.
    DELETE FROM grant_catalog_document_sets s WHERE s.set_id IN (
        SELECT x.set_id FROM grant_catalog_document_sets x
        WHERE x.tenant_id = p_tenant AND x.owner_principal_id = p_owner AND x.expires_at <= clock_timestamp()
        ORDER BY x.expires_at LIMIT 4 FOR UPDATE SKIP LOCKED);

    SELECT array_agg(d.id ORDER BY d.id) INTO ids FROM (SELECT DISTINCT u.id FROM unnest(p_documents) AS u(id)) d;
    ids := COALESCE(ids, ARRAY[]::UUID[]);
    digest := sha256(convert_to(array_to_string(ids, ','), 'UTF8'));

    IF p_import_key IS NOT NULL THEN
        SELECT s.* INTO existing FROM grant_catalog_document_sets s
        WHERE s.tenant_id = p_tenant AND s.owner_principal_id = p_owner AND s.import_key = p_import_key
        FOR UPDATE;
        IF FOUND THEN
            IF existing.expires_at <= clock_timestamp() THEN
                -- An expired set frees its key, so a later import creates a new reference.
                DELETE FROM grant_catalog_document_sets s WHERE s.set_id = existing.set_id;
            ELSIF existing.content_digest = digest THEN
                RETURN QUERY SELECT existing.set_id, existing.revision, existing.expires_at, existing.member_count, TRUE;
                RETURN;
            ELSE
                RAISE SQLSTATE 'QD002' USING MESSAGE = 'import key conflict';
            END IF;
        END IF;
    END IF;

    SELECT count(*) INTO active FROM grant_catalog_document_sets s
    WHERE s.tenant_id = p_tenant AND s.owner_principal_id = p_owner AND s.expires_at > clock_timestamp();
    IF active >= 16 THEN
        RAISE SQLSTATE 'QD003' USING MESSAGE = 'active document set limit reached';
    END IF;

    started := clock_timestamp();
    INSERT INTO grant_catalog_document_sets (tenant_id, owner_principal_id, import_key, content_digest, member_count, created_at, expires_at)
    VALUES (p_tenant, p_owner, p_import_key, digest, cardinality(ids), started, started + make_interval(secs => p_ttl_seconds))
    RETURNING * INTO created;

    -- Every member must be a completed document the owner may read now. The
    -- failure is the same for an unknown, foreign, unfinished or unreadable
    -- identifier, and the raise discards the whole set.
    INSERT INTO grant_catalog_document_set_members (set_id, tenant_id, document_id, incarnation)
    SELECT created.set_id, p_tenant, o.document_id, o.incarnation
    FROM unnest(ids) AS u(id)
    JOIN grant_catalog_document_ownership o ON o.tenant_id = p_tenant AND o.document_id = u.id
    JOIN documents d ON d.id = o.document_id AND COALESCE(d.incarnation, d.id) = o.incarnation
        AND d.collection = o.collection AND d.grant_catalog_assigned AND d.status = 'completed'
    WHERE o.ready AND (o.principal_id = p_owner OR EXISTS (
        SELECT 1 FROM grant_catalog_document_grants g
        WHERE g.tenant_id = o.tenant_id AND g.document_id = o.document_id AND g.incarnation = o.incarnation
            AND g.principal_id = p_owner AND g.can_read));
    GET DIAGNOSTICS inserted = ROW_COUNT;
    IF inserted <> cardinality(ids) THEN
        RAISE SQLSTATE 'QD004' USING MESSAGE = 'unknown or unauthorized document set member';
    END IF;

    RETURN QUERY SELECT created.set_id, created.revision, created.expires_at, created.member_count, FALSE;
END;
$$;
