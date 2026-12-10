-- A switch commits only on a fresh registry read. Refuse instead of waiting
-- behind a switch already in progress; retry in the owner maintenance window.
LOCK TABLE vector_state IN SHARE ROW EXCLUSIVE MODE NOWAIT;

CREATE OR REPLACE FUNCTION guard_hosted_manifest_cutover() RETURNS trigger
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
    destination_store TEXT;
    registered_store TEXT;
    registered_target TEXT;
    registered_host TEXT;
BEGIN
    IF ROW(OLD.legacy_store, OLD.legacy_target, OLD.legacy_host)
        IS DISTINCT FROM ROW(NEW.legacy_store, NEW.legacy_target, NEW.legacy_host) THEN
        IF OLD.legacy_store IS NOT NULL OR OLD.active_generation <> 'legacy' OR NEW.active_generation <> 'legacy' THEN
            RAISE EXCEPTION 'active vector binding cannot change in place'
                USING ERRCODE = '55000', CONSTRAINT = 'active_vector_binding_guard';
        END IF;
        EXECUTE format('SELECT store, target, host FROM %I.vector_generations WHERE name = $1', TG_TABLE_SCHEMA)
            INTO registered_store, registered_target, registered_host USING NEW.active_generation;
        IF registered_store IS NOT NULL THEN
            -- The registered route is already effective. Attesting its exact
            -- physical identity changes no route.
            IF ROW(registered_store, registered_target, registered_host)
                IS DISTINCT FROM ROW(NEW.legacy_store, NEW.legacy_target, NEW.legacy_host) THEN
                RAISE EXCEPTION 'active vector binding cannot change in place'
                    USING ERRCODE = '55000', CONSTRAINT = 'active_vector_binding_guard';
            END IF;
            RETURN NEW;
        END IF;
        IF NEW.legacy_store = 'postgres' THEN
            EXECUTE format('SELECT %I.require_hosted_manifest_drain($1, TRUE)', TG_TABLE_SCHEMA)
                USING TG_TABLE_SCHEMA;
        END IF;
        RETURN NEW;
    END IF;

    IF OLD.active_generation IS DISTINCT FROM NEW.active_generation THEN
        -- Only a READ COMMITTED statement reads registry rows committed after
        -- the transaction began, including a destination inserted, renamed,
        -- moved or deleted since then.
        IF current_setting('transaction_isolation') <> 'read committed' THEN
            RAISE EXCEPTION 'generation activation requires READ COMMITTED'
                USING ERRCODE = '55000', CONSTRAINT = 'hosted_manifest_cutover_guard';
        END IF;
        EXECUTE format('SELECT store FROM %I.vector_generations WHERE name = $1', TG_TABLE_SCHEMA)
            INTO destination_store USING NEW.active_generation;
        IF destination_store IS NULL THEN
            -- vector_writer_state() resolves an unregistered active name
            -- through the legacy binding. Only the legacy name may rely on
            -- it; any other name would reach that route without the drain.
            IF NEW.active_generation <> 'legacy' THEN
                RAISE EXCEPTION 'generation activation requires a registered generation'
                    USING ERRCODE = '55000', CONSTRAINT = 'hosted_manifest_cutover_guard';
            END IF;
            destination_store := NEW.legacy_store;
        END IF;
        IF destination_store IS NOT DISTINCT FROM 'postgres' THEN
            EXECUTE format('SELECT %I.require_hosted_manifest_drain($1, FALSE)', TG_TABLE_SCHEMA)
                USING TG_TABLE_SCHEMA;
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

DO $$
DECLARE
    permission RECORD;
BEGIN
    FOR permission IN
        SELECT format('%I.%I(%s)', n.nspname, p.proname, pg_get_function_identity_arguments(p.oid)) AS identity,
               acl.grantee
        FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
        CROSS JOIN LATERAL aclexplode(coalesce(p.proacl, acldefault('f', p.proowner))) acl
        WHERE n.nspname = current_schema()
          AND p.proname = 'guard_hosted_manifest_cutover'
          AND acl.grantee <> p.proowner
    LOOP
        EXECUTE format('REVOKE ALL PRIVILEGES ON FUNCTION %s FROM %s CASCADE',
            permission.identity,
            CASE WHEN permission.grantee = 0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(permission.grantee)) END);
    END LOOP;
END;
$$;
