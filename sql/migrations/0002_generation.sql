-- Generations of epochs and compaction of fence_state.

-- +goose Up
SET LOCAL ROLE rubicon_owner;

-- Internal helper: one row in outbox_event. Not granted to anyone; only the
-- SECURITY DEFINER functions of the schema call it. Helpers are PL/pgSQL
-- rather than SQL functions because PostgreSQL 17 plans a non-inlined SQL
-- function on every call, while PL/pgSQL keeps its plans for the session.
-- +goose StatementBegin
CREATE FUNCTION fence.emit_event(
    p_type     text,
    p_gateway  text,
    p_client   text,
    p_lock_key text,
    p_epoch    text,
    p_table    text,
    p_mode     text,
    p_details  jsonb
) RETURNS uuid
LANGUAGE plpgsql VOLATILE
SET search_path = fence, pg_temp
AS $$
DECLARE
    v_id uuid;
BEGIN
    INSERT INTO fence.outbox_event (type, gateway_id, client_id, lock_key, epoch, table_name, mode, details)
    VALUES (p_type, coalesce(nullif(p_gateway, ''), 'postgres'), nullif(p_client, ''), p_lock_key,
            nullif(p_epoch, '0:0'), p_table, p_mode, coalesce(p_details, '{}'))
    RETURNING id INTO v_id;
    RETURN v_id;
END
$$;
-- +goose StatementEnd

-- The meta row is locked so that gateways reporting the same replid at the
-- same time get one generation. Only the last replid is remembered: a replid
-- seen again after another one gets a new generation, which is safe because
-- generations only have to grow.
-- +goose StatementBegin
CREATE FUNCTION fence.next_generation(replid text) RETURNS bigint
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = fence, pg_temp
AS $$
DECLARE
    v_meta fence.meta%ROWTYPE;
    v_gen  bigint;
BEGIN
    IF replid IS NULL OR replid = '' THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = 'rubicon: master replid is empty';
    END IF;

    SELECT * INTO STRICT v_meta FROM fence.meta FOR UPDATE;
    IF v_meta.last_master_replid = replid AND v_meta.current_generation > 0 THEN
        RETURN v_meta.current_generation;
    END IF;

    v_gen := nextval('fence.generation_seq');
    UPDATE fence.meta
       SET current_generation = v_gen, last_master_replid = replid, updated_at = now();
    INSERT INTO fence.generation_history (generation, master_replid) VALUES (v_gen, replid);
    PERFORM fence.emit_event('generation_changed', NULL, NULL, NULL, NULL, NULL, NULL,
        jsonb_build_object('generation', v_gen, 'previous', v_meta.current_generation,
                           'master_replid', replid));
    RETURN v_gen;
END
$$;
-- +goose StatementEnd

-- Compaction never weakens protection. min_generation becomes the generation
-- that was current at now() - horizon: every lock of an older generation has
-- expired by then, assuming lock TTLs are far below the horizon. Rows below
-- min_generation are redundant, because fence.enter rejects any epoch of an
-- older generation and every newer epoch wins over them anyway. Rows locked by
-- running transactions are skipped rather than waited for.
-- +goose StatementBegin
CREATE FUNCTION fence.compact(horizon interval) RETURNS bigint
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = fence, pg_temp
AS $$
DECLARE
    v_cutoff  timestamptz;
    v_floor   bigint;
    v_min     bigint;
    v_deleted bigint;
BEGIN
    IF horizon IS NULL OR horizon <= interval '0' THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = 'rubicon: compaction horizon must be positive';
    END IF;
    v_cutoff := now() - horizon;

    SELECT min_generation INTO STRICT v_min FROM fence.meta FOR UPDATE;
    SELECT max(generation) INTO v_floor FROM fence.generation_history WHERE started_at <= v_cutoff;
    IF v_floor IS NOT NULL AND v_floor > v_min THEN
        UPDATE fence.meta SET min_generation = v_floor, updated_at = now();
        v_min := v_floor;
    END IF;

    WITH victims AS (
        SELECT lock_key FROM fence.fence_state
         WHERE generation < v_min AND updated_at < v_cutoff
         FOR UPDATE SKIP LOCKED
    )
    DELETE FROM fence.fence_state s USING victims v WHERE s.lock_key = v.lock_key;
    GET DIAGNOSTICS v_deleted = ROW_COUNT;
    RETURN v_deleted;
END
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION fence.emit_event(text, text, text, text, text, text, text, jsonb) FROM PUBLIC;
REVOKE ALL ON FUNCTION fence.next_generation(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION fence.compact(interval) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fence.next_generation(text) TO rubicon_gateway;
GRANT EXECUTE ON FUNCTION fence.compact(interval) TO rubicon_control;

RESET ROLE;

-- +goose Down
DROP FUNCTION IF EXISTS fence.compact(interval);
DROP FUNCTION IF EXISTS fence.next_generation(text);
DROP FUNCTION IF EXISTS fence.emit_event(text, text, text, text, text, text, text, jsonb);
