-- Checks behind the generated protection triggers.

-- +goose Up
SET LOCAL ROLE rubicon_owner;

-- Writes without fence.via are let through only for maintenance roles. The
-- check uses session_user because inside SECURITY DEFINER current_user is the
-- owner; applications log in as their own role through PgBouncer, so their
-- session_user is that role.
-- +goose StatementBegin
CREATE FUNCTION fence.is_service_session() RETURNS boolean
LANGUAGE plpgsql STABLE
SET search_path = fence, pg_temp
AS $$
BEGIN
    RETURN coalesce((SELECT rolsuper FROM pg_roles WHERE rolname = session_user), false)
           OR pg_has_role(session_user, 'rubicon_owner', 'MEMBER')
           OR pg_has_role(session_user, 'rubicon_control', 'MEMBER');
END
$$;
-- +goose StatementEnd

-- One row written to a protected table. p_keys holds the lock key of NEW and,
-- for UPDATE and DELETE, of OLD; an UPDATE that moves a row to another key is
-- checked against both.
-- +goose StatementBegin
CREATE FUNCTION fence.check_write(
    p_table    text,
    p_mode     text,
    p_strategy text,
    p_op       text,
    p_keys     text[],
    p_old      jsonb
) RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = fence, pg_temp
AS $$
DECLARE
    v_via    text := nullif(current_setting('fence.via', true), '');
    v_client text := nullif(current_setting('fence.client', true), '');
    v_raw    text := current_setting('fence.epochs', true);
    v_epochs jsonb;
    v_base   jsonb;
    v_key    text;
    v_epoch  text;
    v_parsed record;
    v_state  record;
    v_res    record;
    v_verdict text;
BEGIN
    v_base := jsonb_build_object('type', 'write_rejected', 'stage', 'trigger', 'mode', p_mode,
                                 'gateway_id', v_via, 'client_id', v_client,
                                 'table', p_table, 'operation', p_op);

    -- Settings without a valid seal were not put there by fence.enter, so
    -- they count as no gateway mark at all.
    IF v_via IS NOT NULL
       AND current_setting('fence.seal', true) IS DISTINCT FROM fence.seal(v_client, v_raw, v_via) THEN
        v_via := NULL;
        v_client := NULL;
    END IF;

    IF v_via IS NULL THEN
        IF fence.is_service_session() THEN
            PERFORM fence.emit_event('write_without_epoch', NULL, NULL, NULL, NULL, p_table, p_mode,
                jsonb_build_object('reason', 'service_role', 'role', session_user::text, 'operation', p_op));
        ELSE
            PERFORM fence.violate(v_base || jsonb_build_object(
                'reason', 'missing_via', 'details', jsonb_build_object('role', session_user::text)));
        END IF;
        RETURN;
    END IF;

    v_epochs := coalesce(nullif(v_raw, '')::jsonb, '{}'::jsonb);
    FOR v_key IN SELECT DISTINCT k FROM unnest(p_keys) AS k WHERE k IS NOT NULL ORDER BY k LOOP
        v_epoch := v_epochs->>v_key;

        IF v_epoch IS NULL OR v_epoch = '0:0' THEN
            -- The row is created if missing so that FOR SHARE has something
            -- to hold: until this transaction ends, fence.enter of another
            -- client cannot register an owner for the key.
            INSERT INTO fence.fence_state (lock_key) VALUES (v_key) ON CONFLICT (lock_key) DO NOTHING;
            SELECT generation, counter, owner_client INTO STRICT v_state
              FROM fence.fence_state WHERE lock_key = v_key FOR SHARE;
            IF v_state.owner_client IS NULL OR v_state.owner_client = v_client THEN
                PERFORM fence.emit_event('write_without_epoch', v_via, v_client, v_key, NULL, p_table, p_mode,
                    jsonb_build_object('operation', p_op));
            ELSE
                PERFORM fence.violate(v_base || jsonb_build_object(
                    'reason', 'missing_epoch', 'lock_key', v_key,
                    'registered_epoch', v_state.generation || ':' || v_state.counter,
                    'registered_owner', v_state.owner_client));
            END IF;
            CONTINUE;
        END IF;

        SELECT * INTO v_parsed FROM fence.parse_epoch(v_epoch);
        SELECT generation, counter, owner_client INTO v_state
          FROM fence.fence_state WHERE lock_key = v_key FOR SHARE;
        IF FOUND AND v_state.generation = v_parsed.generation AND v_state.counter = v_parsed.counter
           AND v_state.owner_client = v_client THEN
            v_verdict := 'accepted';
        ELSE
            SELECT * INTO v_res
              FROM fence.apply_epoch(v_key, v_parsed.generation, v_parsed.counter, v_client, p_strategy);
            v_verdict := v_res.verdict;
        END IF;

        IF v_verdict IN ('accepted', 'registered') THEN
            -- First write of this owner to this table under this epoch: keep
            -- the row as it was before and announce the accepted write once.
            INSERT INTO fence.before_image (table_name, lock_key, epoch, client_id, operation, row_data)
            VALUES (p_table, v_key, v_epoch, v_client, p_op, p_old)
            ON CONFLICT (table_name, lock_key, epoch) DO NOTHING;
            IF FOUND THEN
                PERFORM fence.emit_event('write_accepted', v_via, v_client, v_key, v_epoch, p_table, p_mode,
                    jsonb_build_object('operation', p_op));
            END IF;
        ELSE
            PERFORM fence.violate(v_base || jsonb_build_object(
                'reason', v_verdict, 'lock_key', v_key, 'epoch', v_epoch,
                'registered_epoch', CASE WHEN v_res.reg_gen IS NOT NULL
                                         THEN v_res.reg_gen || ':' || v_res.reg_cnt END,
                'registered_owner', v_res.reg_owner));
        END IF;
    END LOOP;
END
$$;
-- +goose StatementEnd

-- Deferred constraint trigger: at commit, compares every epoch of the
-- transaction with fence_state once more. The locks taken by fence.enter make
-- a mismatch unlikely; what it catches is a min_generation raised by
-- compaction while the transaction was running. TG_ARGV[0] is the mode.
-- +goose StatementBegin
CREATE FUNCTION fence.precommit_check() RETURNS trigger
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = fence, pg_temp
AS $$
DECLARE
    v_mode   text := coalesce(TG_ARGV[0], 'protect');
    v_done   text := current_setting('fence.precommit', true);
    v_via    text := nullif(current_setting('fence.via', true), '');
    v_client text := nullif(current_setting('fence.client', true), '');
    v_raw    text := nullif(current_setting('fence.epochs', true), '');
    v_table  text := TG_TABLE_SCHEMA || '.' || TG_TABLE_NAME;
    v_min    bigint;
    v_key    text;
    v_epoch  text;
    v_parsed record;
    v_state  record;
    v_reason text;
BEGIN
    -- Fires once per row; one check per transaction is enough, and a protect
    -- check covers an observe one.
    IF v_done = 'protect' OR v_done = v_mode OR v_raw IS NULL OR v_via IS NULL
       OR current_setting('fence.seal', true) IS DISTINCT FROM fence.seal(v_client, v_raw, v_via) THEN
        RETURN NULL;
    END IF;
    PERFORM set_config('fence.precommit', v_mode, true);

    SELECT min_generation INTO STRICT v_min FROM fence.meta;
    FOR v_key, v_epoch IN SELECT key, value FROM jsonb_each_text(v_raw::jsonb) ORDER BY key LOOP
        CONTINUE WHEN v_epoch IS NULL OR v_epoch = '0:0';
        SELECT * INTO v_parsed FROM fence.parse_epoch(v_epoch);
        SELECT generation, counter, owner_client INTO v_state
          FROM fence.fence_state WHERE lock_key = v_key;

        v_reason := CASE
            WHEN v_parsed.generation < v_min THEN 'stale_generation'
            WHEN NOT FOUND THEN NULL
            WHEN (v_state.generation, v_state.counter) > (v_parsed.generation, v_parsed.counter) THEN 'stale_epoch'
            WHEN (v_state.generation, v_state.counter) = (v_parsed.generation, v_parsed.counter)
                 AND v_state.owner_client IS DISTINCT FROM v_client THEN 'foreign_owner'
        END;
        CONTINUE WHEN v_reason IS NULL;

        PERFORM fence.violate(jsonb_build_object(
            'type', 'precommit_rollback', 'stage', 'precommit', 'reason', v_reason, 'mode', v_mode,
            'gateway_id', v_via, 'client_id', v_client, 'table', v_table, 'operation', TG_OP,
            'lock_key', v_key, 'epoch', v_epoch,
            'registered_epoch', CASE WHEN v_state.generation IS NOT NULL
                                     THEN v_state.generation || ':' || v_state.counter END,
            'registered_owner', v_state.owner_client));
    END LOOP;
    RETURN NULL;
END
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION fence.is_service_session() FROM PUBLIC;
REVOKE ALL ON FUNCTION fence.check_write(text, text, text, text, text[], jsonb) FROM PUBLIC;
REVOKE ALL ON FUNCTION fence.precommit_check() FROM PUBLIC;
-- The control plane creates the protection triggers, which needs EXECUTE on
-- the functions they call.
GRANT EXECUTE ON FUNCTION fence.check_write(text, text, text, text, text[], jsonb) TO rubicon_control;
GRANT EXECUTE ON FUNCTION fence.precommit_check() TO rubicon_control;

RESET ROLE;

-- +goose Down
DROP FUNCTION IF EXISTS fence.precommit_check() CASCADE;
DROP FUNCTION IF EXISTS fence.check_write(text, text, text, text, text[], jsonb) CASCADE;
DROP FUNCTION IF EXISTS fence.is_service_session();
