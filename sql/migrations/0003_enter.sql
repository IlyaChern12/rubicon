-- fence.enter and rule A13.

-- +goose Up
SET LOCAL ROLE rubicon_owner;

-- +goose StatementBegin
CREATE FUNCTION fence.parse_epoch(p_epoch text, OUT generation bigint, OUT counter bigint)
LANGUAGE plpgsql IMMUTABLE STRICT
SET search_path = fence, pg_temp
AS $$
BEGIN
    -- 18 digits always fit in bigint, so the casts below cannot fail and
    -- no exception block (a subtransaction per call) is needed.
    IF p_epoch !~ '^[0-9]{1,18}:[0-9]{1,18}$' THEN
        RAISE EXCEPTION USING ERRCODE = '22P02', MESSAGE = format('rubicon: invalid epoch %L', p_epoch);
    END IF;
    generation := split_part(p_epoch, ':', 1)::bigint;
    counter := split_part(p_epoch, ':', 2)::bigint;
END
$$;
-- +goose StatementEnd

-- fence.client, fence.epochs and fence.via are ordinary settings that any
-- session can set with set_config. fence.enter adds fence.seal, a digest of
-- them under a key only the owner can read, bound to the backend and to the
-- start of the transaction; the triggers trust the settings only if the seal
-- matches. A session that bypasses the gateway therefore cannot pose as one,
-- and a seal cannot be carried over into another transaction. The start time
-- goes in as epoch seconds so that a TimeZone change cannot break it.
-- +goose StatementBegin
CREATE FUNCTION fence.seal(p_client text, p_epochs text, p_via text) RETURNS text
LANGUAGE plpgsql STABLE
SET search_path = fence, pg_temp
AS $$
DECLARE
    v_secret text;
BEGIN
    SELECT secret INTO STRICT v_secret FROM fence.seal_key;
    RETURN md5(concat_ws('|', v_secret, pg_backend_pid(), extract(epoch FROM now()),
                         length(p_client), p_client, length(p_epochs), p_epochs, p_via));
END
$$;
-- +goose StatementEnd

-- Mode and strategy of a lock key: the active mapping with the longest
-- matching pattern, otherwise the defaults from meta. Unknown keys default to
-- protect, so a missing mapping fails closed.
-- +goose StatementBegin
CREATE FUNCTION fence.key_policy(p_key text, OUT mode text, OUT strategy text)
LANGUAGE plpgsql STABLE
SET search_path = fence, pg_temp
AS $$
BEGIN
    SELECT lm.mode, lm.lock_strategy INTO mode, strategy
      FROM fence.lock_mapping lm
      JOIN fence.config_version cv ON cv.version = lm.config_version AND cv.status = 'active'
     WHERE p_key ~ lm.key_regex
     ORDER BY length(lm.lock_key_pattern) DESC, lm.id
     LIMIT 1;
    IF NOT FOUND THEN
        SELECT default_mode, default_strategy INTO STRICT mode, strategy FROM fence.meta;
    END IF;
END
$$;
-- +goose StatementEnd

-- Stores a violation and its write_rejected (or precommit_rollback) event in
-- one go. p is the same JSON that protect mode puts into DETAIL.
-- +goose StatementBegin
CREATE FUNCTION fence.record_violation(p jsonb) RETURNS bigint
LANGUAGE plpgsql VOLATILE
SET search_path = fence, pg_temp
AS $$
DECLARE
    v_id bigint;
BEGIN
    INSERT INTO fence.fence_violation (reason, stage, mode, gateway_id, client_id, lock_key, epoch,
                                       registered_epoch, registered_owner, table_name, operation, details)
    VALUES (p->>'reason', coalesce(p->>'stage', 'enter'), coalesce(p->>'mode', 'protect'),
            coalesce(nullif(p->>'gateway_id', ''), 'postgres'), p->>'client_id', p->>'lock_key',
            p->>'epoch', p->>'registered_epoch', p->>'registered_owner', p->>'table', p->>'operation',
            coalesce(p->'details', '{}'))
    RETURNING id INTO v_id;

    PERFORM fence.emit_event(coalesce(p->>'type', 'write_rejected'), p->>'gateway_id', p->>'client_id',
        p->>'lock_key', p->>'epoch', p->>'table', p->>'mode',
        jsonb_strip_nulls(jsonb_build_object(
            'reason', p->>'reason', 'stage', p->>'stage', 'violation_id', v_id,
            'registered_epoch', p->>'registered_epoch', 'registered_owner', p->>'registered_owner',
            'operation', p->>'operation')) || coalesce(p->'details', '{}'));
    RETURN v_id;
END
$$;
-- +goose StatementEnd

-- protect: abort the transaction with 40001 and the violation as JSON in
-- DETAIL. The rollback takes any row written here with it, so the gateway
-- stores the violation through fence.log_violation in its own transaction.
-- observe: store it right away and let the transaction go on.
-- +goose StatementBegin
CREATE FUNCTION fence.violate(p jsonb) RETURNS void
LANGUAGE plpgsql VOLATILE
SET search_path = fence, pg_temp
AS $$
BEGIN
    IF coalesce(p->>'mode', 'protect') = 'protect' THEN
        RAISE EXCEPTION USING
            ERRCODE = '40001',
            MESSAGE = format('rubicon: write rejected (%s) for lock key %s',
                             p->>'reason', coalesce(p->>'lock_key', '-')),
            DETAIL = jsonb_strip_nulls(p)::text;
    END IF;
    PERFORM fence.record_violation(p);
END
$$;
-- +goose StatementEnd

-- Rule A13 for one key. Verdicts: registered (the epoch is new and now owns
-- the key), accepted (same epoch, same owner), stale_epoch, foreign_owner,
-- stale_generation. Whatever the verdict, the key stays locked until the end
-- of the transaction: the fence_state row (row) or the advisory lock
-- (advisory), so a newer owner cannot register in between.
-- +goose StatementBegin
CREATE FUNCTION fence.apply_epoch(
    p_key      text,
    p_gen      bigint,
    p_cnt      bigint,
    p_client   text,
    p_strategy text,
    OUT verdict   text,
    OUT reg_gen   bigint,
    OUT reg_cnt   bigint,
    OUT reg_owner text
)
LANGUAGE plpgsql VOLATILE
SET search_path = fence, pg_temp
AS $$
DECLARE
    v_min bigint;
BEGIN
    IF p_strategy = 'advisory' THEN
        PERFORM pg_advisory_xact_lock(hashtextextended(p_key, 0));
        SELECT generation, counter, owner_client INTO reg_gen, reg_cnt, reg_owner
          FROM fence.fence_state WHERE lock_key = p_key;
    ELSE
        SELECT generation, counter, owner_client INTO reg_gen, reg_cnt, reg_owner
          FROM fence.fence_state WHERE lock_key = p_key FOR UPDATE;
    END IF;

    SELECT min_generation INTO STRICT v_min FROM fence.meta;
    IF p_gen < v_min THEN
        verdict := 'stale_generation';
        RETURN;
    END IF;

    IF reg_gen IS NULL THEN
        INSERT INTO fence.fence_state (lock_key, generation, counter, owner_client)
        VALUES (p_key, p_gen, p_cnt, p_client)
        ON CONFLICT (lock_key) DO NOTHING;
        IF FOUND THEN
            verdict := 'registered';
            reg_gen := p_gen; reg_cnt := p_cnt; reg_owner := p_client;
            RETURN;
        END IF;
        -- Someone inserted the row after our read: compare with it under the
        -- row lock.
        SELECT generation, counter, owner_client INTO STRICT reg_gen, reg_cnt, reg_owner
          FROM fence.fence_state WHERE lock_key = p_key FOR UPDATE;
    END IF;

    IF (p_gen, p_cnt) > (reg_gen, reg_cnt)
       OR ((p_gen, p_cnt) = (reg_gen, reg_cnt) AND reg_owner IS NULL) THEN
        -- The guard matters for advisory, where the row is not locked yet: a
        -- writer with the row strategy may have moved it since our read.
        UPDATE fence.fence_state
           SET generation = p_gen, counter = p_cnt, owner_client = p_client, updated_at = now()
         WHERE lock_key = p_key
           AND ((generation, counter) < (p_gen, p_cnt)
                OR ((generation, counter) = (p_gen, p_cnt) AND owner_client IS NULL));
        IF FOUND THEN
            verdict := 'registered';
            reg_gen := p_gen; reg_cnt := p_cnt; reg_owner := p_client;
            RETURN;
        END IF;
        SELECT generation, counter, owner_client INTO STRICT reg_gen, reg_cnt, reg_owner
          FROM fence.fence_state WHERE lock_key = p_key FOR UPDATE;
    END IF;

    IF (p_gen, p_cnt) = (reg_gen, reg_cnt) THEN
        verdict := CASE WHEN reg_owner = p_client THEN 'accepted' ELSE 'foreign_owner' END;
    ELSE
        verdict := 'stale_epoch';
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION fence.enter(p_client text, p_epochs jsonb, p_via text) RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = fence, pg_temp
AS $$
DECLARE
    v_key    text;
    v_epoch  text;
    v_parsed record;
    v_policy record;
    v_res    record;
    v_text   text;
BEGIN
    IF p_client IS NULL OR p_client = '' THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = 'rubicon: fence.enter needs a client id';
    END IF;
    IF p_epochs IS NOT NULL AND jsonb_typeof(p_epochs) <> 'object' THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = 'rubicon: fence.enter epochs must be a JSON object';
    END IF;

    v_text := coalesce(p_epochs, '{}'::jsonb)::text;
    PERFORM set_config('fence.client', p_client, true);
    PERFORM set_config('fence.epochs', v_text, true);
    PERFORM set_config('fence.via', coalesce(p_via, ''), true);
    PERFORM set_config('fence.seal', fence.seal(p_client, v_text, coalesce(p_via, '')), true);

    -- Sorted keys give every transaction the same lock order, so two clients
    -- entering with overlapping key sets cannot deadlock.
    FOR v_key, v_epoch IN
        SELECT key, value FROM jsonb_each_text(coalesce(p_epochs, '{}'::jsonb)) ORDER BY key
    LOOP
        IF v_epoch IS NULL THEN
            RAISE EXCEPTION USING ERRCODE = '22P02', MESSAGE = format('rubicon: epoch of %s is null', v_key);
        END IF;
        SELECT * INTO v_parsed FROM fence.parse_epoch(v_epoch);
        CONTINUE WHEN v_parsed.generation = 0 AND v_parsed.counter = 0;

        SELECT * INTO v_policy FROM fence.key_policy(v_key);
        SELECT * INTO v_res FROM fence.apply_epoch(v_key, v_parsed.generation, v_parsed.counter, p_client, v_policy.strategy);

        IF v_res.verdict = 'registered' THEN
            PERFORM fence.emit_event('txn_entered', p_via, p_client, v_key, v_epoch, NULL, v_policy.mode,
                jsonb_build_object('strategy', v_policy.strategy));
        ELSIF v_res.verdict <> 'accepted' THEN
            PERFORM fence.violate(jsonb_build_object(
                'type', 'write_rejected',
                'reason', v_res.verdict,
                'stage', 'enter',
                'mode', v_policy.mode,
                'gateway_id', nullif(p_via, ''),
                'client_id', p_client,
                'lock_key', v_key,
                'epoch', v_epoch,
                'registered_epoch', CASE WHEN v_res.reg_gen IS NOT NULL
                                         THEN v_res.reg_gen || ':' || v_res.reg_cnt END,
                'registered_owner', v_res.reg_owner));
        END IF;
    END LOOP;
END
$$;
-- +goose StatementEnd

-- Called by the gateway on its own connection after a 40001 from fence.enter
-- or a trigger, with the DETAIL of that error. Records the violation and its
-- event in this, separate, transaction.
-- +goose StatementBegin
CREATE FUNCTION fence.log_violation(p_detail jsonb) RETURNS bigint
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = fence, pg_temp
AS $$
BEGIN
    IF p_detail IS NULL OR jsonb_typeof(p_detail) <> 'object' THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = 'rubicon: violation detail must be a JSON object';
    END IF;
    IF coalesce(p_detail->>'type', 'write_rejected') NOT IN ('write_rejected', 'precommit_rollback') THEN
        RAISE EXCEPTION USING ERRCODE = '22023',
            MESSAGE = format('rubicon: unexpected violation type %L', p_detail->>'type');
    END IF;
    RETURN fence.record_violation(p_detail);
END
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION fence.seal(text, text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION fence.parse_epoch(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION fence.key_policy(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION fence.record_violation(jsonb) FROM PUBLIC;
REVOKE ALL ON FUNCTION fence.violate(jsonb) FROM PUBLIC;
REVOKE ALL ON FUNCTION fence.apply_epoch(text, bigint, bigint, text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION fence.enter(text, jsonb, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION fence.log_violation(jsonb) FROM PUBLIC;

GRANT EXECUTE ON FUNCTION fence.enter(text, jsonb, text) TO app_billing, app_inventory;
GRANT EXECUTE ON FUNCTION fence.log_violation(jsonb) TO rubicon_gateway;

RESET ROLE;

-- +goose Down
DROP FUNCTION IF EXISTS fence.log_violation(jsonb);
DROP FUNCTION IF EXISTS fence.enter(text, jsonb, text);
DROP FUNCTION IF EXISTS fence.apply_epoch(text, bigint, bigint, text, text);
DROP FUNCTION IF EXISTS fence.violate(jsonb);
DROP FUNCTION IF EXISTS fence.record_violation(jsonb);
DROP FUNCTION IF EXISTS fence.key_policy(text);
DROP FUNCTION IF EXISTS fence.parse_epoch(text);
DROP FUNCTION IF EXISTS fence.seal(text, text, text);
