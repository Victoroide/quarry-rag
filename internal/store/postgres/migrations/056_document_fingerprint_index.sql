-- An upload without an ID finds every stored copy of its content by the
-- fingerprint, also after the document that the entry of the content named was
-- deleted.
--
-- The build holds a SHARE lock on documents until the migrations commit, so
-- writes to documents wait while it runs. Reads do not wait. A start ends after
-- 30 seconds, so an operator can build the index of a large table before, with
-- CREATE INDEX CONCURRENTLY. An interrupted build leaves an index that no search
-- uses, and this migration refuses it.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_index WHERE indexrelid = to_regclass('idx_documents_fingerprint') AND NOT indisvalid) THEN
        RAISE EXCEPTION 'index idx_documents_fingerprint is invalid; drop it with DROP INDEX CONCURRENTLY and build it again';
    END IF;
END;
$$;
CREATE INDEX IF NOT EXISTS idx_documents_fingerprint ON documents (fingerprint) WHERE content_dedup = 'collection';
