-- Lock hold histograms and computed lease TTLs.

-- +goose Up
SET LOCAL ROLE rubicon_owner;

-- One row per pattern, gateway and flush window instead of one per lock hold,
-- so the table grows with time, not with load. Daily partitions are dropped
-- whole once they leave the retention window.
CREATE TABLE fence.hold_histogram (
    pattern      text NOT NULL,
    gateway_id   text NOT NULL,
    bucket_start timestamptz NOT NULL,
    window_ms    integer NOT NULL CHECK (window_ms > 0),
    sample_count bigint NOT NULL CHECK (sample_count >= 0),
    max_hold_ms  bigint,
    histogram    bytea NOT NULL,
    PRIMARY KEY (pattern, gateway_id, bucket_start)
) PARTITION BY RANGE (bucket_start);

-- Creates daily partitions (UTC) from yesterday to p_ahead_days ahead and
-- drops those that ended before p_now - p_retention. Safe to call often.
-- +goose StatementBegin
CREATE FUNCTION fence.maintain_hold_histogram(
    p_now        timestamptz DEFAULT now(),
    p_ahead_days integer DEFAULT 7,
    p_retention  interval DEFAULT interval '30 days'
) RETURNS integer
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = fence, pg_temp
AS $$
DECLARE
    v_today   date := (p_now AT TIME ZONE 'UTC')::date;
    v_day     date;
    v_name    text;
    v_dropped integer := 0;
    v_part    record;
BEGIN
    IF p_ahead_days < 0 OR p_retention <= interval '0' THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = 'rubicon: invalid hold histogram maintenance window';
    END IF;

    FOR v_day IN SELECT generate_series(v_today - 1, v_today + p_ahead_days, interval '1 day')::date LOOP
        v_name := 'hold_histogram_' || to_char(v_day, 'YYYYMMDD');
        IF to_regclass('fence.' || v_name) IS NULL THEN
            EXECUTE format(
                'CREATE TABLE fence.%I PARTITION OF fence.hold_histogram FOR VALUES FROM (%L) TO (%L)',
                v_name, v_day::timestamp AT TIME ZONE 'UTC', (v_day + 1)::timestamp AT TIME ZONE 'UTC');
        END IF;
    END LOOP;

    FOR v_part IN
        SELECT c.relname
          FROM pg_inherits i
          JOIN pg_class c ON c.oid = i.inhrelid
         WHERE i.inhparent = 'fence.hold_histogram'::regclass
           AND c.relname ~ '^hold_histogram_[0-9]{8}$'
    LOOP
        IF (to_date(right(v_part.relname, 8), 'YYYYMMDD') + 1)::timestamp AT TIME ZONE 'UTC'
           <= p_now - p_retention THEN
            EXECUTE format('DROP TABLE fence.%I', v_part.relname);
            v_dropped := v_dropped + 1;
        END IF;
    END LOOP;
    RETURN v_dropped;
END
$$;
-- +goose StatementEnd

SELECT fence.maintain_hold_histogram();

CREATE TABLE fence.ttl_recommendation (
    id             bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    pattern        text NOT NULL,
    ttl_ms         bigint NOT NULL CHECK (ttl_ms > 0),
    epsilon        double precision NOT NULL CHECK (epsilon > 0 AND epsilon < 1),
    sample_count   bigint NOT NULL CHECK (sample_count >= 0),
    method         text NOT NULL,
    params         jsonb NOT NULL DEFAULT '{}',
    config_version bigint REFERENCES fence.config_version (version) ON DELETE SET NULL,
    computed_at    timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ttl_recommendation_latest ON fence.ttl_recommendation (pattern, computed_at DESC);

REVOKE ALL ON FUNCTION fence.maintain_hold_histogram(timestamptz, integer, interval) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fence.maintain_hold_histogram(timestamptz, integer, interval) TO rubicon_control;

GRANT SELECT, INSERT, UPDATE ON fence.hold_histogram TO rubicon_gateway;
GRANT SELECT ON fence.ttl_recommendation TO rubicon_gateway;
GRANT SELECT ON fence.hold_histogram TO rubicon_control;
GRANT SELECT, INSERT ON fence.ttl_recommendation TO rubicon_control;

RESET ROLE;

-- +goose Down
DROP TABLE IF EXISTS fence.ttl_recommendation;
DROP FUNCTION IF EXISTS fence.maintain_hold_histogram(timestamptz, integer, interval);
DROP TABLE IF EXISTS fence.hold_histogram;
