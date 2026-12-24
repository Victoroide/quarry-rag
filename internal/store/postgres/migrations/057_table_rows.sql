-- How many rows the table of a document has, and which of them a chunk holds. The columns
-- are nullable without a default, so no row is rewritten. Other documents, and tables that
-- an earlier release stored, keep none.

-- A search locks chunks before documents, and a writer the other way round. A wait for the
-- second table with the first one locked could end in a deadlock with either. So both locks
-- are taken together, or given back before PostgreSQL looks for a deadlock, after a second.
DO $$
DECLARE
    deadline TIMESTAMPTZ := clock_timestamp() + INTERVAL '15 seconds';
BEGIN
    PERFORM set_config('lock_timeout', '200ms', TRUE);
    LOOP
        BEGIN
            LOCK TABLE chunks, documents IN ACCESS EXCLUSIVE MODE;
            EXIT;
        EXCEPTION WHEN lock_not_available THEN
            IF clock_timestamp() >= deadline THEN
                RAISE;
            END IF;
            PERFORM pg_sleep(0.05);
        END;
    END LOOP;
    PERFORM set_config('lock_timeout', '15s', TRUE);
END
$$;

ALTER TABLE documents
    ADD COLUMN table_rows INTEGER;

ALTER TABLE chunks
    ADD COLUMN table_row_first INTEGER,
    ADD COLUMN table_row_last INTEGER;
