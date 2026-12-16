-- Lists journal rows strictly after a start position, in start order, with the
-- first reason each one cannot settle (NULL when only the watermarks remain to
-- be checked) and, for the rows that can, the highest acknowledged request
-- sequence number per Pinecone namespace. Pass both position values or
-- neither: a NULL position starts at the oldest row. started_at is returned so
-- that the caller can pass the last row back as the next position. A row
-- removed between two calls does not shift the next page.
CREATE FUNCTION vector_writer_operation_settlement_candidates(
    p_after_started TIMESTAMPTZ, p_after_operation UUID, p_limit INTEGER
)
RETURNS TABLE (
    operation_id UUID, sender_id UUID, kind TEXT, vector_store TEXT, vector_target TEXT, vector_host TEXT,
    started_at TIMESTAMPTZ, namespaces TEXT[], namespace_lsns NUMERIC[], blocking TEXT
)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
BEGIN ATOMIC
    WITH candidates AS (
        SELECT o.operation_id, o.sender_id, o.kind, o.vector_store, o.vector_target, o.vector_host,
               o.started_at,
               (CASE
                   WHEN o.released_at IS NULL THEN 'not_released'
                   WHEN o.generation IS DISTINCT FROM (SELECT s.active_generation FROM vector_state s WHERE s.singleton)
                       THEN 'generation_changed'
                   WHEN o.sql_unconfirmed THEN 'sql_unconfirmed'
                   WHEN o.pending_provider AND NOT EXISTS (
                       SELECT 1 FROM vector_writer_operation_attempts a WHERE a.operation_id = o.operation_id
                   ) THEN 'attempts_unrecorded'
                   WHEN EXISTS (
                       SELECT 1 FROM vector_writer_operation_attempts a
                       WHERE a.operation_id = o.operation_id AND a.outcome = 'pending'
                   ) THEN 'attempt_pending'
                   WHEN EXISTS (
                       SELECT 1 FROM vector_writer_operation_attempts a
                       WHERE a.operation_id = o.operation_id AND a.outcome = 'unconfirmed'
                   ) THEN 'attempt_unconfirmed'
                   WHEN EXISTS (
                       SELECT 1 FROM vector_writer_operation_attempts a
                       WHERE a.operation_id = o.operation_id AND a.provider = 'pinecone'
                         AND a.outcome = 'acknowledged' AND a.request_lsn IS NULL
                   ) THEN 'lsn_missing'
               END)::TEXT AS blocking
        FROM vector_writer_operations o
        WHERE p_after_started IS NULL
           OR (o.started_at, o.operation_id) > (p_after_started, p_after_operation)
        ORDER BY o.started_at, o.operation_id
        LIMIT least(greatest(COALESCE(p_limit, 0), 0), 1000)
    )
    SELECT c.operation_id, c.sender_id, c.kind, c.vector_store, c.vector_target, c.vector_host, c.started_at,
           COALESCE(n.namespaces, ARRAY[]::TEXT[]), COALESCE(n.lsns, ARRAY[]::NUMERIC[]),
           c.blocking
    FROM candidates c
    LEFT JOIN LATERAL (
        SELECT array_agg(g.namespace ORDER BY g.namespace) AS namespaces,
               array_agg(g.lsn ORDER BY g.namespace) AS lsns
        FROM (
            SELECT a.namespace, max(a.request_lsn) AS lsn
            FROM vector_writer_operation_attempts a
            WHERE c.blocking IS NULL AND a.operation_id = c.operation_id
              AND a.provider = 'pinecone' AND a.outcome = 'acknowledged'
              AND a.request_lsn IS NOT NULL
            GROUP BY a.namespace
        ) g
    ) n ON TRUE
    ORDER BY c.started_at, c.operation_id;
END;

-- The first page, under the signature of migration 050, for binaries that
-- list a single page.
CREATE OR REPLACE FUNCTION vector_writer_operation_settlement_candidates(p_limit INTEGER)
RETURNS TABLE (
    operation_id UUID, sender_id UUID, kind TEXT, vector_store TEXT, vector_target TEXT, vector_host TEXT,
    namespaces TEXT[], namespace_lsns NUMERIC[], blocking TEXT
)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
BEGIN ATOMIC
    SELECT c.operation_id, c.sender_id, c.kind, c.vector_store, c.vector_target, c.vector_host,
           c.namespaces, c.namespace_lsns, c.blocking
    FROM vector_writer_operation_settlement_candidates(NULL::TIMESTAMPTZ, NULL::UUID, p_limit) c
    ORDER BY c.started_at, c.operation_id;
END;

-- Both overloads stay owner-only, whatever default privileges granted.
DO $migration$
DECLARE
    metadata_schema NAME := current_schema();
    permission RECORD;
BEGIN
    FOR permission IN
        SELECT format('%I.%I(%s)', metadata_schema, p.proname, pg_get_function_identity_arguments(p.oid)) AS identity, acl.grantee
        FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
        CROSS JOIN LATERAL aclexplode(coalesce(p.proacl, acldefault('f', p.proowner))) acl
        WHERE n.nspname = metadata_schema AND p.proname = 'vector_writer_operation_settlement_candidates'
          AND acl.grantee <> p.proowner
    LOOP
        EXECUTE format('REVOKE ALL PRIVILEGES ON FUNCTION %s FROM %s CASCADE',
            permission.identity, CASE WHEN permission.grantee = 0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(permission.grantee)) END);
    END LOOP;
END;
$migration$;
