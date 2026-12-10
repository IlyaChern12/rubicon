-- Minimal stand-in for fence.next_generation from sql/migrations, enough to
-- test the gateway side against a real PostgreSQL. The real function also
-- records the replid in fence.meta.
CREATE SCHEMA IF NOT EXISTS fence;

CREATE SEQUENCE IF NOT EXISTS fence.generation_seq;

CREATE TABLE IF NOT EXISTS fence.generation_by_replid (
    replid     text PRIMARY KEY,
    generation bigint NOT NULL
);

CREATE OR REPLACE FUNCTION fence.next_generation(replid text) RETURNS bigint
LANGUAGE plpgsql AS $$
DECLARE
    v_gen bigint;
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('fence.next_generation', 0));
    SELECT g.generation INTO v_gen FROM fence.generation_by_replid g WHERE g.replid = next_generation.replid;
    IF FOUND THEN
        RETURN v_gen;
    END IF;
    v_gen := nextval('fence.generation_seq');
    INSERT INTO fence.generation_by_replid VALUES (next_generation.replid, v_gen);
    RETURN v_gen;
END;
$$;
