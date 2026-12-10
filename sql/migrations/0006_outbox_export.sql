-- Export of the journal: batch claims of the exporter and gateway events.

-- +goose Up
SET LOCAL ROLE rubicon_owner;

-- An exporter first names the batch of every row it takes and commits that,
-- and only then uploads the object. A batch picked up again after a crash is
-- read back by this name, so the retry uploads exactly the same rows under
-- the same key, whatever was inserted or claimed by other replicas meanwhile.
ALTER TABLE fence.outbox_event ADD COLUMN batch text;

CREATE INDEX outbox_event_unclaimed ON fence.outbox_event (id)
    WHERE exported_at IS NULL AND batch IS NULL;
CREATE INDEX outbox_event_claimed ON fence.outbox_event (batch)
    WHERE exported_at IS NULL AND batch IS NOT NULL;

GRANT UPDATE (batch) ON fence.outbox_event TO rubicon_exporter;

-- Events the gateway produces outside application transactions: lock
-- operations seen in Redis, fail-closed and configuration changes. Events of
-- writes come from fence.enter and the triggers only, so the gateway cannot
-- put them into the journal. The id comes from the gateway, which makes a
-- retried call after a lost reply harmless.
-- +goose StatementBegin
CREATE FUNCTION fence.append_events(p_events jsonb) RETURNS integer
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = fence, pg_temp
AS $$
DECLARE
    v_bad text;
    v_n   integer;
BEGIN
    IF p_events IS NULL OR jsonb_typeof(p_events) <> 'array' THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = 'rubicon: events must be a JSON array';
    END IF;
    IF jsonb_array_length(p_events) > 1000 THEN
        RAISE EXCEPTION USING ERRCODE = '54000', MESSAGE = 'rubicon: more than 1000 events in one call';
    END IF;

    SELECT coalesce(e->>'type', 'null') INTO v_bad
      FROM jsonb_array_elements(p_events) e
     WHERE jsonb_typeof(e) <> 'object'
        OR coalesce(e->>'type', '') NOT IN
           ('lock_acquired', 'lock_extended', 'lock_released', 'generation_changed', 'fail_closed', 'config_applied')
        OR coalesce(e->>'gateway_id', '') = ''
        OR coalesce(e->>'epoch', '0:0') !~ '^[0-9]+:[0-9]+$'
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION USING ERRCODE = '22023',
            MESSAGE = format('rubicon: event of type %s cannot be appended by the gateway', v_bad);
    END IF;

    INSERT INTO fence.outbox_event (id, ts, type, gateway_id, client_id, lock_key, epoch, table_name, mode,
                                    trace_id, details)
    SELECT coalesce((e->>'id')::uuid, fence.uuid_v7()),
           coalesce((e->>'ts')::timestamptz, clock_timestamp()),
           e->>'type', e->>'gateway_id', nullif(e->>'client_id', ''), nullif(e->>'lock_key', ''),
           nullif(e->>'epoch', '0:0'), nullif(e->>'table', ''), nullif(e->>'mode', ''),
           nullif(e->>'trace_id', ''),
           CASE WHEN jsonb_typeof(e->'details') = 'object' THEN e->'details' ELSE '{}' END
      FROM jsonb_array_elements(p_events) e
    ON CONFLICT (id) DO NOTHING;
    GET DIAGNOSTICS v_n = ROW_COUNT;
    RETURN v_n;
END
$$;
-- +goose StatementEnd

-- rubiconctl recover runs as the auditor and needs the key expressions of
-- the active mappings to find the rows a lock key covers.
GRANT SELECT ON fence.lock_mapping, fence.config_version TO rubicon_auditor;

REVOKE ALL ON FUNCTION fence.append_events(jsonb) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fence.append_events(jsonb) TO rubicon_gateway;

RESET ROLE;

-- +goose Down
REVOKE SELECT ON fence.lock_mapping, fence.config_version FROM rubicon_auditor;
DROP FUNCTION IF EXISTS fence.append_events(jsonb);
DROP INDEX IF EXISTS fence.outbox_event_claimed;
DROP INDEX IF EXISTS fence.outbox_event_unclaimed;
ALTER TABLE fence.outbox_event DROP COLUMN IF EXISTS batch;
