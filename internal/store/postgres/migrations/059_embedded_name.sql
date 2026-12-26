-- The name of a document that its vectors hold beside the text of each chunk. It is
-- empty if they come from the text alone, as those of every earlier document do. The
-- column is nullable without a default, so no row is rewritten.

-- Every search reads documents, and all statements that come after a waiting lock wait with
-- it. So the lock is given back after 0.2 seconds and tried again, as in 057.
DO $$
DECLARE
    deadline TIMESTAMPTZ := clock_timestamp() + INTERVAL '15 seconds';
BEGIN
    PERFORM set_config('lock_timeout', '200ms', TRUE);
    LOOP
        BEGIN
            LOCK TABLE documents IN ACCESS EXCLUSIVE MODE;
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
    ADD COLUMN embedded_name TEXT;
