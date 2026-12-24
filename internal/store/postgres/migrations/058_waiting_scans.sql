-- The files of scans that wait for a text recognition server without a bucket. A
-- file is stored before its document is accepted, and acceptance sets the document.
-- The row stays until the text is stored, the document failed or its deletion begins.
--
-- A scan is compressed already, so its bytes are stored as they are. PostgreSQL
-- keeps them in pieces of 2 kB: 10,000 dead pieces, about 20 MB, start a vacuum.
CREATE TABLE waiting_scans (
    id UUID PRIMARY KEY,
    document_id UUID UNIQUE REFERENCES documents(id) ON DELETE CASCADE,
    tenant_id UUID,
    pages INTEGER NOT NULL CHECK (pages BETWEEN 1 AND 1000),
    stored_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    started_at TIMESTAMPTZ,
    content BYTEA NOT NULL CHECK (octet_length(content) BETWEEN 1 AND 104857600)
) WITH (toast.autovacuum_vacuum_scale_factor = 0, toast.autovacuum_vacuum_threshold = 10000);
ALTER TABLE waiting_scans ALTER COLUMN content SET STORAGE EXTERNAL;

-- The size of each removed file, which counts toward the limit for one hour more.
-- accepted says whether a document had the file.
CREATE TABLE removed_scans (
    size BIGINT NOT NULL,
    tenant_id UUID,
    accepted BOOLEAN NOT NULL,
    started_at TIMESTAMPTZ,
    removed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX idx_removed_scans_removed_at ON removed_scans (removed_at);

-- Both triggers run as the schema owner, so a serving login without a right on the
-- tables can still change its documents. They also hold for writers of earlier
-- releases, which do not know the tables.
CREATE FUNCTION remove_waiting_scan() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
BEGIN
    EXECUTE format('DELETE FROM %I.waiting_scans WHERE document_id = $1', TG_TABLE_SCHEMA) USING NEW.id;
    RETURN NULL;
END;
$$;
CREATE FUNCTION record_removed_scan() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
BEGIN
    EXECUTE format('INSERT INTO %I.removed_scans (size, tenant_id, accepted, started_at) VALUES ($1, $2, $3, $4)', TG_TABLE_SCHEMA)
        USING octet_length(OLD.content)::bigint, OLD.tenant_id, OLD.document_id IS NOT NULL, OLD.started_at;
    RETURN NULL;
END;
$$;
REVOKE EXECUTE ON FUNCTION remove_waiting_scan(), record_removed_scan() FROM PUBLIC;

CREATE TRIGGER documents_remove_waiting_scan
    AFTER UPDATE OF status, text_source ON documents
    FOR EACH ROW WHEN (
        OLD.status = 'processing' AND OLD.text_source = 'ocr_pending'
        AND (NEW.status <> 'processing' OR NEW.text_source <> 'ocr_pending')
    )
    EXECUTE FUNCTION remove_waiting_scan();
CREATE TRIGGER waiting_scans_record_removal
    AFTER DELETE ON waiting_scans
    FOR EACH ROW EXECUTE FUNCTION record_removed_scan();
