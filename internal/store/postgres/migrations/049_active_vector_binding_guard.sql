-- Fail the whole migration instead of waiting behind serving or reindex work.
-- Retry in the owner maintenance window described in docs/deployment.md.
LOCK TABLE vector_state IN ACCESS EXCLUSIVE MODE NOWAIT;
LOCK TABLE vector_generations IN ACCESS EXCLUSIVE MODE NOWAIT;

DROP TRIGGER hosted_manifest_legacy_registration_guard ON vector_generations;
DROP TRIGGER hosted_manifest_legacy_registration_update_guard ON vector_generations;
DROP TRIGGER hosted_manifest_legacy_registration_fence ON vector_generations;
DROP TRIGGER hosted_manifest_legacy_registration_update_fence ON vector_generations;
DROP TRIGGER hosted_manifest_cutover_guard ON vector_state;

-- The caller holds the singleton lock, so the counts run in a fresh snapshot
-- that sees hosted intents committed while it waited.
CREATE FUNCTION require_hosted_manifest_drain(p_schema TEXT, p_first_binding BOOLEAN) RETURNS VOID
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
    outstanding RECORD;
BEGIN
    IF current_setting('transaction_isolation') <> 'read committed' THEN
        IF p_first_binding THEN
            RAISE EXCEPTION 'first PostgreSQL legacy binding requires READ COMMITTED'
                USING ERRCODE = '55000', CONSTRAINT = 'hosted_manifest_cutover_guard';
        END IF;
        RAISE EXCEPTION 'PostgreSQL generation activation requires READ COMMITTED'
            USING ERRCODE = '55000', CONSTRAINT = 'hosted_manifest_cutover_guard';
    END IF;

    EXECUTE format('SELECT * FROM %I.hosted_manifest_cutover_counts()', p_schema) INTO outstanding;
    IF outstanding.writing > 0 OR outstanding.active > 0 OR
       outstanding.retired > 0 OR outstanding.cleanups > 0 THEN
        IF p_first_binding THEN
            RAISE EXCEPTION 'drain outstanding hosted manifest work on the original source before binding legacy to PostgreSQL'
                USING ERRCODE = '55000', CONSTRAINT = 'hosted_manifest_cutover_guard';
        END IF;
        RAISE EXCEPTION 'drain outstanding hosted manifest work on the original source before activating PostgreSQL'
            USING ERRCODE = '55000', CONSTRAINT = 'hosted_manifest_cutover_guard';
    END IF;
END;
$$;

-- Guards the singleton: a populated physical tuple never changes, a first
-- tuple must agree with a registered legacy route, and a switch into
-- PostgreSQL still requires a drained hosted journal.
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
        EXECUTE format('SELECT store FROM %I.vector_generations WHERE name = $1', TG_TABLE_SCHEMA)
            INTO destination_store USING NEW.active_generation;
        IF destination_store IS NULL AND NEW.active_generation = 'legacy' THEN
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

CREATE TRIGGER hosted_manifest_cutover_guard
    BEFORE UPDATE OF active_generation, legacy_store, legacy_target, legacy_host ON vector_state
    FOR EACH ROW EXECUTE FUNCTION guard_hosted_manifest_cutover();

-- Registry edits lock the singleton before any registry row, as registration
-- and activation do. A stale reader then cannot lock the old singleton version.
CREATE FUNCTION lock_vector_binding_state() RETURNS trigger
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
    locked BOOLEAN;
BEGIN
    EXECUTE format('SELECT singleton FROM %I.vector_state WHERE singleton FOR UPDATE', TG_TABLE_SCHEMA)
        INTO locked;
    IF locked IS NOT TRUE THEN
        RAISE EXCEPTION 'active vector binding state is missing'
            USING ERRCODE = '55000', CONSTRAINT = 'active_vector_binding_guard';
    END IF;
    RETURN NULL;
END;
$$;

-- Registry rows that resolve the active route are immutable. The only
-- accepted new row is the active legacy registration, which must agree with
-- a recorded physical binding and profile or, for the first PostgreSQL
-- binding, meet the hosted drain rules.
CREATE FUNCTION guard_active_vector_binding() RETURNS trigger
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
    active_name TEXT;
    active_hash TEXT;
    physical_store TEXT;
    physical_target TEXT;
    physical_host TEXT;
    name_taken BOOLEAN;
    target_taken BOOLEAN;
BEGIN
    IF TG_WHEN = 'AFTER' THEN
        -- Advance the singleton row version without changing a value, so a
        -- stale snapshot cannot lock the version that omits this route.
        EXECUTE format('UPDATE %I.vector_state SET active_profile_hash = active_profile_hash
            WHERE singleton AND active_generation = $1', TG_TABLE_SCHEMA)
            USING NEW.name;
        RETURN NULL;
    END IF;

    EXECUTE format('SELECT active_generation, active_profile_hash, legacy_store, legacy_target, legacy_host
        FROM %I.vector_state WHERE singleton FOR UPDATE', TG_TABLE_SCHEMA)
        INTO active_name, active_hash, physical_store, physical_target, physical_host;
    IF active_name IS NULL THEN
        RAISE EXCEPTION 'active vector binding state is missing'
            USING ERRCODE = '55000', CONSTRAINT = 'active_vector_binding_guard';
    END IF;

    IF TG_OP = 'DELETE' THEN
        IF OLD.name = active_name THEN
            RAISE EXCEPTION 'active vector binding cannot change in place'
                USING ERRCODE = '55000', CONSTRAINT = 'active_vector_binding_guard';
        END IF;
        RETURN OLD;
    END IF;

    IF TG_OP = 'UPDATE' THEN
        IF ROW(NEW.name, NEW.store, NEW.target, NEW.host) IS NOT DISTINCT FROM ROW(OLD.name, OLD.store, OLD.target, OLD.host) THEN
            RETURN NEW;
        END IF;
        IF OLD.name = active_name THEN
            RAISE EXCEPTION 'active vector binding cannot change in place'
                USING ERRCODE = '55000', CONSTRAINT = 'active_vector_binding_guard';
        END IF;
        IF NEW.name IS DISTINCT FROM active_name THEN
            RETURN NEW;
        END IF;
        -- A rename into the active name is a registration unless the name or
        -- target is taken, which PostgreSQL reports as a uniqueness error.
        EXECUTE format('SELECT EXISTS (SELECT 1 FROM %1$I.vector_generations WHERE name = $1),
            EXISTS (SELECT 1 FROM %1$I.vector_generations WHERE store = $2 AND target = $3 AND name <> $4)', TG_TABLE_SCHEMA)
            INTO name_taken, target_taken USING NEW.name, NEW.store, NEW.target, OLD.name;
    ELSE
        IF NEW.name IS DISTINCT FROM active_name THEN
            RETURN NEW;
        END IF;
        -- A conflicting insert is resolved by ON CONFLICT or a uniqueness
        -- error. A DO UPDATE branch reaches the guarded update path.
        EXECUTE format('SELECT EXISTS (SELECT 1 FROM %1$I.vector_generations WHERE name = $1),
            EXISTS (SELECT 1 FROM %1$I.vector_generations WHERE store = $2 AND target = $3)', TG_TABLE_SCHEMA)
            INTO name_taken, target_taken USING NEW.name, NEW.store, NEW.target;
    END IF;
    -- A visible row with the active name is the active route. No statement can
    -- change or remove it while it stays active, and changing the active name
    -- rewrites the singleton, so an older snapshot fails when it locks the
    -- singleton. Another row's target can move after an older snapshot, so only
    -- a fresh READ COMMITTED snapshot may leave that conflict to PostgreSQL.
    IF name_taken OR (target_taken AND current_setting('transaction_isolation') = 'read committed') THEN
        RETURN NEW;
    END IF;

    -- vector_writer_state() ignores a row's state, so any row that takes the
    -- active name is the route.
    IF NEW.name <> 'legacy' THEN
        RAISE EXCEPTION 'active vector binding cannot change in place'
            USING ERRCODE = '55000', CONSTRAINT = 'active_vector_binding_guard';
    END IF;
    IF physical_store IS NOT NULL AND
        ROW(NEW.store, NEW.target, NEW.host) IS DISTINCT FROM ROW(physical_store, physical_target, physical_host) THEN
        RAISE EXCEPTION 'active vector binding cannot change in place'
            USING ERRCODE = '55000', CONSTRAINT = 'active_vector_binding_guard';
    END IF;
    IF active_hash <> '' AND NEW.profile_hash IS DISTINCT FROM active_hash THEN
        RAISE EXCEPTION 'active vector binding cannot change in place'
            USING ERRCODE = '55000', CONSTRAINT = 'active_vector_binding_guard';
    END IF;
    IF physical_store IS NULL AND NEW.store = 'postgres' THEN
        EXECUTE format('SELECT %I.require_hosted_manifest_drain($1, TRUE)', TG_TABLE_SCHEMA)
            USING TG_TABLE_SCHEMA;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER vector_generations_lock_binding_state
    BEFORE INSERT OR UPDATE OF name, store, target, host OR DELETE ON vector_generations
    FOR EACH STATEMENT EXECUTE FUNCTION lock_vector_binding_state();

CREATE TRIGGER vector_generations_guard_hosted_binding
    BEFORE INSERT OR UPDATE OF name, store, target, host OR DELETE ON vector_generations
    FOR EACH ROW EXECUTE FUNCTION guard_active_vector_binding();

CREATE TRIGGER vector_generations_fence_active_registration_insert
    AFTER INSERT ON vector_generations
    FOR EACH ROW EXECUTE FUNCTION guard_active_vector_binding();

CREATE TRIGGER vector_generations_fence_active_registration_update
    AFTER UPDATE OF name ON vector_generations
    FOR EACH ROW WHEN (OLD.name IS DISTINCT FROM NEW.name)
    EXECUTE FUNCTION guard_active_vector_binding();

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
          AND p.proname IN ('guard_hosted_manifest_cutover', 'lock_vector_binding_state',
                            'guard_active_vector_binding', 'require_hosted_manifest_drain')
          AND acl.grantee <> p.proowner
    LOOP
        EXECUTE format('REVOKE ALL PRIVILEGES ON FUNCTION %s FROM %s CASCADE',
            permission.identity,
            CASE WHEN permission.grantee = 0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(permission.grantee)) END);
    END LOOP;
END;
$$;
