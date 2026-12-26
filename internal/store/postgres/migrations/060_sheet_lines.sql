-- The line with the sheet and the titles of a table that the vector and the words of a chunk
-- hold beside its text, and the index of the first chunk with them. The columns are nullable
-- without a default, so no row is rewritten. Only chunks with rows of a workbook have them, and
-- those that an earlier release stored have none.

-- Every search reads chunks, and all statements that come after a waiting lock wait with it.
-- So the lock is given back after 0.2 seconds and tried again, as in 057.
DO $$
DECLARE
    deadline TIMESTAMPTZ := clock_timestamp() + INTERVAL '15 seconds';
BEGIN
    PERFORM set_config('lock_timeout', '200ms', TRUE);
    LOOP
        BEGIN
            LOCK TABLE chunks IN ACCESS EXCLUSIVE MODE;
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

ALTER TABLE chunks
    ADD COLUMN sheet_line TEXT,
    ADD COLUMN sheet_line_chunk INTEGER;
