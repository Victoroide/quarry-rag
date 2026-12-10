-- Evidence for every provider request a writer operation sends. The journal
-- row of an operation that could not be proven settled is released by its
-- sender; settlement removes a released row only on the evidence recorded here.
ALTER TABLE vector_writer_operations
    ADD COLUMN released_at TIMESTAMPTZ,
    ADD COLUMN sql_unconfirmed BOOLEAN NOT NULL DEFAULT FALSE;

CREATE TABLE vector_writer_operation_attempts (
    operation_id UUID NOT NULL REFERENCES vector_writer_operations(operation_id) ON DELETE CASCADE,
    attempt_seq INTEGER NOT NULL CHECK (attempt_seq >= 1),
    provider TEXT NOT NULL CHECK (provider IN ('pinecone', 's3')),
    namespace TEXT CHECK (namespace IS NULL OR octet_length(namespace) <= 2048),
    started_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    outcome TEXT NOT NULL DEFAULT 'pending'
        CHECK (outcome IN ('pending', 'rejected', 'acknowledged', 'unconfirmed')),
    replied_at TIMESTAMPTZ,
    request_lsn NUMERIC(20,0) CHECK (request_lsn IS NULL OR request_lsn BETWEEN 0 AND 18446744073709551615),
    request_id TEXT CHECK (request_id IS NULL OR request_id ~ '^[A-Za-z0-9]{1,64}$')
);

-- One attempt per sequence number of an operation. The index leads with the
-- operation, which also serves the cascade of a deleted operation.
CREATE UNIQUE INDEX idx_vector_writer_operation_attempts_key
    ON vector_writer_operation_attempts (operation_id, attempt_seq);

ALTER TABLE vector_writer_operation_attempts
    ADD CONSTRAINT vector_writer_operation_attempts_namespace_provider CHECK ((provider = 'pinecone') = (namespace IS NOT NULL)),
    ADD CONSTRAINT vector_writer_operation_attempts_lsn_provider CHECK (provider = 'pinecone' OR request_lsn IS NULL),
    ADD CONSTRAINT vector_writer_operation_attempts_request_provider CHECK (provider = 's3' OR request_id IS NULL),
    ADD CONSTRAINT vector_writer_operation_attempts_reply_time CHECK ((outcome = 'pending') = (replied_at IS NULL)),
    ADD CONSTRAINT vector_writer_operation_attempts_lsn_outcome CHECK (outcome = 'acknowledged' OR request_lsn IS NULL);

-- The update takes the operation row lock, which serializes a new attempt with
-- settlement. A duplicate sequence number raises a unique violation.
CREATE FUNCTION vector_writer_operation_attempt(
    p_operation UUID, p_sender UUID, p_seq INTEGER, p_provider TEXT, p_namespace TEXT
) RETURNS BOOLEAN
LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
BEGIN ATOMIC
    WITH marked AS (
        UPDATE vector_writer_operations SET pending_provider=TRUE
        WHERE operation_id=p_operation AND sender_id=p_sender AND writer_role=session_user
          AND generation=(SELECT active_generation FROM vector_state WHERE singleton)
          AND released_at IS NULL
        RETURNING operation_id
    ), recorded AS (
        INSERT INTO vector_writer_operation_attempts(operation_id, attempt_seq, provider, namespace)
        SELECT marked.operation_id, p_seq, p_provider, p_namespace FROM marked
        RETURNING operation_id
    )
    SELECT EXISTS(SELECT 1 FROM recorded);
END;

-- Outcomes are monotonic: only a pending attempt accepts a reply.
CREATE FUNCTION vector_writer_operation_attempt_reply(
    p_operation UUID, p_sender UUID, p_seq INTEGER, p_outcome TEXT, p_lsn NUMERIC, p_request_id TEXT
) RETURNS BOOLEAN
LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
BEGIN ATOMIC
    WITH replied AS (
        UPDATE vector_writer_operation_attempts AS a
        SET outcome=p_outcome, replied_at=clock_timestamp(), request_lsn=p_lsn, request_id=p_request_id
        FROM vector_writer_operations AS o
        WHERE a.operation_id=p_operation AND a.attempt_seq=p_seq AND a.outcome='pending'
          AND p_outcome IN ('rejected', 'acknowledged', 'unconfirmed')
          AND o.operation_id=a.operation_id AND o.sender_id=p_sender AND o.writer_role=session_user
          AND o.generation=(SELECT active_generation FROM vector_state WHERE singleton)
        RETURNING a.operation_id
    )
    SELECT EXISTS(SELECT 1 FROM replied);
END;

-- The sender declares that it will make no further attempts for the operation.
CREATE FUNCTION vector_writer_operation_release(p_operation UUID, p_sender UUID, p_sql_unconfirmed BOOLEAN)
RETURNS BOOLEAN
LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
BEGIN ATOMIC
    WITH released AS (
        UPDATE vector_writer_operations
        SET released_at=clock_timestamp(), sql_unconfirmed=sql_unconfirmed OR COALESCE(p_sql_unconfirmed, FALSE)
        WHERE operation_id=p_operation AND sender_id=p_sender AND writer_role=session_user
          AND generation=(SELECT active_generation FROM vector_state WHERE singleton)
          AND released_at IS NULL
        RETURNING operation_id
    )
    SELECT EXISTS(SELECT 1 FROM released);
END;

-- Owner only. The caller must first confirm that the sender's process and
-- database sessions ended, because a running sender is no longer refused.
CREATE FUNCTION vector_writer_operation_release_sender(p_sender UUID) RETURNS BIGINT
LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
BEGIN ATOMIC
    WITH released AS (
        UPDATE vector_writer_operations SET released_at=clock_timestamp()
        WHERE sender_id=p_sender AND released_at IS NULL
        RETURNING operation_id
    )
    SELECT count(*) FROM released;
END;

-- Lists operations in start order with the first reason each one cannot settle
-- (NULL when only the watermarks remain to be checked) and, for the rows that
-- can, the highest acknowledged request sequence number per Pinecone namespace.
CREATE FUNCTION vector_writer_operation_settlement_candidates(p_limit INTEGER)
RETURNS TABLE (
    operation_id UUID, sender_id UUID, kind TEXT, vector_store TEXT, vector_target TEXT, vector_host TEXT,
    namespaces TEXT[], namespace_lsns NUMERIC[], blocking TEXT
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
        ORDER BY o.started_at, o.operation_id
        LIMIT least(greatest(COALESCE(p_limit, 0), 0), 1000)
    )
    SELECT c.operation_id, c.sender_id, c.kind, c.vector_store, c.vector_target, c.vector_host,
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

DO $migration$
DECLARE
    metadata_schema NAME := current_schema();
    permission RECORD;
BEGIN
    -- Settlement locks the operation first and then reads the attempts in a
    -- fresh statement, so a concurrent attempt either sees the released row
    -- or is seen here. That needs READ COMMITTED.
    EXECUTE format($ddl$
        CREATE FUNCTION %1$I.vector_writer_operation_settle(
            p_operation UUID, p_sender UUID, p_host TEXT, p_namespaces TEXT[], p_watermarks NUMERIC[]
        ) RETURNS BOOLEAN
        LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $function$
        DECLARE
            op %1$I.vector_writer_operations%%ROWTYPE;
        BEGIN
            IF current_setting('transaction_isolation') <> 'read committed' THEN
                RAISE EXCEPTION 'writer operation settlement requires READ COMMITTED'
                    USING ERRCODE = '25000';
            END IF;
            SELECT * INTO op FROM %1$I.vector_writer_operations
            WHERE operation_id = p_operation AND sender_id = p_sender FOR UPDATE;
            IF NOT FOUND THEN
                RETURN FALSE;
            END IF;
            IF op.released_at IS NULL OR op.sql_unconfirmed
                OR op.generation IS DISTINCT FROM (SELECT active_generation FROM %1$I.vector_state WHERE singleton) THEN
                RETURN FALSE;
            END IF;
            IF op.pending_provider AND NOT EXISTS (
                SELECT 1 FROM %1$I.vector_writer_operation_attempts a WHERE a.operation_id = op.operation_id
            ) THEN
                RETURN FALSE;
            END IF;
            IF EXISTS (
                SELECT 1 FROM %1$I.vector_writer_operation_attempts a
                WHERE a.operation_id = op.operation_id AND a.outcome IN ('pending', 'unconfirmed')
            ) OR EXISTS (
                SELECT 1 FROM %1$I.vector_writer_operation_attempts a
                WHERE a.operation_id = op.operation_id AND a.provider = 'pinecone'
                  AND a.outcome = 'acknowledged' AND a.request_lsn IS NULL
            ) THEN
                RETURN FALSE;
            END IF;
            IF EXISTS (
                SELECT 1 FROM %1$I.vector_writer_operation_attempts a
                WHERE a.operation_id = op.operation_id AND a.provider = 'pinecone' AND a.outcome = 'acknowledged'
            ) THEN
                IF p_host IS NULL OR p_host = '' OR op.vector_store <> 'pinecone' OR op.vector_host <> p_host
                    OR p_namespaces IS NULL OR p_watermarks IS NULL
                    OR cardinality(p_namespaces) <> cardinality(p_watermarks) THEN
                    RETURN FALSE;
                END IF;
                IF EXISTS (
                    SELECT 1 FROM %1$I.vector_writer_operation_attempts a
                    WHERE a.operation_id = op.operation_id AND a.provider = 'pinecone' AND a.outcome = 'acknowledged'
                      AND NOT EXISTS (
                          SELECT 1 FROM unnest(p_namespaces, p_watermarks) AS w(namespace, watermark)
                          WHERE w.namespace = a.namespace
                            AND w.watermark BETWEEN a.request_lsn AND 18446744073709551615
                            AND trunc(w.watermark) = w.watermark
                      )
                ) THEN
                    RETURN FALSE;
                END IF;
            END IF;
            DELETE FROM %1$I.vector_writer_operations WHERE operation_id = op.operation_id;
            RETURN TRUE;
        END;
        $function$;
    $ddl$, metadata_schema);

    FOR permission IN
        SELECT format('%I.%I(%s)', metadata_schema, p.proname, pg_get_function_identity_arguments(p.oid)) AS identity, acl.grantee
        FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
        CROSS JOIN LATERAL aclexplode(coalesce(p.proacl, acldefault('f', p.proowner))) acl
        WHERE n.nspname = metadata_schema AND p.proname IN (
            'vector_writer_operation_attempt', 'vector_writer_operation_attempt_reply',
            'vector_writer_operation_release', 'vector_writer_operation_release_sender',
            'vector_writer_operation_settlement_candidates', 'vector_writer_operation_settle'
        ) AND acl.grantee <> p.proowner
    LOOP
        EXECUTE format('REVOKE ALL PRIVILEGES ON FUNCTION %s FROM %s CASCADE',
            permission.identity, CASE WHEN permission.grantee = 0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(permission.grantee)) END);
    END LOOP;

    FOR permission IN
        SELECT acl.grantee FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
        CROSS JOIN LATERAL aclexplode(coalesce(c.relacl, acldefault('r', c.relowner))) acl
        WHERE n.nspname = metadata_schema AND c.relname = 'vector_writer_operation_attempts' AND acl.grantee <> c.relowner
    LOOP
        EXECUTE format('REVOKE ALL PRIVILEGES ON TABLE %I.vector_writer_operation_attempts FROM %s CASCADE',
            metadata_schema, CASE WHEN permission.grantee = 0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(permission.grantee)) END);
    END LOOP;
END;
$migration$;
