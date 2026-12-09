-- Service schema fence: roles, tables and privileges.
--
-- Migrations run as a superuser (or a role that is a member of every role
-- below). Objects are created under rubicon_owner so that SECURITY DEFINER
-- functions run with the owner's rights, not the migrator's.

-- +goose Up

-- Roles are cluster-wide: two databases of one cluster may be migrated at the
-- same time, so the existence check can race and CREATE ROLE can still fail
-- with a duplicate.
-- +goose StatementBegin
DO $$
DECLARE
    r text;
BEGIN
    FOREACH r IN ARRAY ARRAY[
        'rubicon_owner', 'rubicon_gateway', 'rubicon_control', 'rubicon_exporter',
        'rubicon_auditor', 'app_billing', 'app_inventory'
    ] LOOP
        IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = r) THEN
            BEGIN
                EXECUTE format('CREATE ROLE %I NOLOGIN', r);
            EXCEPTION WHEN duplicate_object OR unique_violation THEN
                NULL;
            END;
        END IF;
    END LOOP;
END
$$;
-- +goose StatementEnd

CREATE SCHEMA fence AUTHORIZATION rubicon_owner;
REVOKE ALL ON SCHEMA fence FROM PUBLIC;

-- Generated protection functions live apart from fence so that the control
-- plane, which creates them, needs no CREATE right on the schema that holds
-- the SECURITY DEFINER functions.
CREATE SCHEMA fence_protect AUTHORIZATION rubicon_control;
REVOKE ALL ON SCHEMA fence_protect FROM PUBLIC;

SET LOCAL ROLE rubicon_owner;

-- Functions are executable by PUBLIC by default; every grant below is explicit.
ALTER DEFAULT PRIVILEGES FOR ROLE rubicon_owner REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

-- PostgreSQL 17 has no built-in uuidv7(): 48 bits of Unix milliseconds over a
-- random v4 UUID, with the version nibble switched from 4 to 7.
CREATE FUNCTION fence.uuid_v7() RETURNS uuid
LANGUAGE sql VOLATILE PARALLEL SAFE
RETURN encode(
    set_bit(set_bit(
        overlay(uuid_send(gen_random_uuid())
            PLACING substring(int8send((extract(epoch FROM clock_timestamp()) * 1000)::bigint) FROM 3)
            FROM 1 FOR 6),
        52, 1), 53, 1),
    'hex')::uuid;

-- Turns a lock key pattern such as lock:account:{id} into an anchored regular
-- expression: regex metacharacters are escaped, every {placeholder} matches
-- one or more characters.
CREATE FUNCTION fence.pattern_regex(p_pattern text) RETURNS text
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
RETURN '^' || regexp_replace(
    regexp_replace(p_pattern, '([.^$*+?()\[\]\\|{}])', '\\\1', 'g'),
    '\\\{[^\\{}]*\\\}', '.+', 'g') || '$';

CREATE TABLE fence.config_version (
    version    bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    status     text NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'active', 'superseded')),
    author     text NOT NULL,
    comment    text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    applied_at timestamptz
);
CREATE UNIQUE INDEX config_version_single_active ON fence.config_version ((true)) WHERE status = 'active';

CREATE TABLE fence.lock_mapping (
    id               bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    config_version   bigint NOT NULL REFERENCES fence.config_version (version) ON DELETE CASCADE,
    name             text NOT NULL,
    lock_key_pattern text NOT NULL,
    key_regex        text NOT NULL GENERATED ALWAYS AS (fence.pattern_regex(lock_key_pattern)) STORED,
    table_name       text NOT NULL,
    key_expr         text NOT NULL,
    mode             text NOT NULL CHECK (mode IN ('observe', 'protect')),
    lock_strategy    text NOT NULL CHECK (lock_strategy IN ('row', 'advisory')),
    source           text NOT NULL DEFAULT 'manual' CHECK (source IN ('manual', 'inferred')),
    UNIQUE (config_version, table_name)
);

-- Rows are updated in place on every change of owner; the lower fill factor
-- keeps those updates HOT.
CREATE TABLE fence.fence_state (
    lock_key     text PRIMARY KEY,
    generation   bigint NOT NULL DEFAULT 0 CHECK (generation >= 0),
    counter      bigint NOT NULL DEFAULT 0 CHECK (counter >= 0),
    owner_client text,
    updated_at   timestamptz NOT NULL DEFAULT now()
) WITH (fillfactor = 80);
CREATE INDEX fence_state_generation ON fence.fence_state (generation, updated_at);

CREATE TABLE fence.fence_violation (
    id               bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    ts               timestamptz NOT NULL DEFAULT clock_timestamp(),
    reason           text NOT NULL CHECK (reason IN
        ('stale_epoch', 'foreign_owner', 'stale_generation', 'missing_via', 'missing_epoch')),
    stage            text NOT NULL CHECK (stage IN ('enter', 'trigger', 'precommit')),
    mode             text NOT NULL CHECK (mode IN ('observe', 'protect')),
    gateway_id       text NOT NULL,
    client_id        text,
    lock_key         text,
    epoch            text,
    registered_epoch text,
    registered_owner text,
    table_name       text,
    operation        text,
    details          jsonb NOT NULL DEFAULT '{}'
);
CREATE INDEX fence_violation_ts ON fence.fence_violation (ts);

CREATE TABLE fence.meta (
    singleton          boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    current_generation bigint NOT NULL DEFAULT 0,
    min_generation     bigint NOT NULL DEFAULT 0,
    last_master_replid text,
    default_mode       text NOT NULL DEFAULT 'protect' CHECK (default_mode IN ('observe', 'protect')),
    default_strategy   text NOT NULL DEFAULT 'row' CHECK (default_strategy IN ('row', 'advisory')),
    updated_at         timestamptz NOT NULL DEFAULT now()
);
INSERT INTO fence.meta DEFAULT VALUES;

-- Key of the seal that fence.enter puts next to its settings (see
-- fence.seal). Readable by the owner only.
CREATE TABLE fence.seal_key (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    secret    text NOT NULL
        DEFAULT encode(sha256(convert_to(gen_random_uuid()::text || gen_random_uuid()::text, 'UTF8')), 'hex')
);
INSERT INTO fence.seal_key DEFAULT VALUES;

CREATE SEQUENCE fence.generation_seq AS bigint START 1 NO CYCLE;

-- When each generation started; compaction derives min_generation from it.
CREATE TABLE fence.generation_history (
    generation    bigint PRIMARY KEY,
    master_replid text NOT NULL,
    started_at    timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE fence.outbox_event (
    id          uuid PRIMARY KEY DEFAULT fence.uuid_v7(),
    ts          timestamptz NOT NULL DEFAULT clock_timestamp(),
    type        text NOT NULL CHECK (type IN (
        'lock_acquired', 'lock_extended', 'lock_released', 'txn_entered', 'write_accepted',
        'write_rejected', 'write_without_epoch', 'precommit_rollback', 'generation_changed',
        'fail_closed', 'config_applied')),
    gateway_id  text NOT NULL,
    client_id   text,
    lock_key    text,
    epoch       text,
    table_name  text,
    mode        text CHECK (mode IN ('observe', 'protect')),
    trace_id    text,
    details     jsonb NOT NULL DEFAULT '{}',
    exported_at timestamptz
);
CREATE INDEX outbox_event_pending ON fence.outbox_event (ts) WHERE exported_at IS NULL;

CREATE TABLE fence.before_image (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    ts          timestamptz NOT NULL DEFAULT clock_timestamp(),
    table_name  text NOT NULL,
    lock_key    text NOT NULL,
    epoch       text NOT NULL,
    client_id   text,
    operation   text NOT NULL CHECK (operation IN ('INSERT', 'UPDATE', 'DELETE')),
    row_data    jsonb,
    exported_at timestamptz,
    UNIQUE (table_name, lock_key, epoch)
);
CREATE INDEX before_image_pending ON fence.before_image (ts) WHERE exported_at IS NULL;

GRANT USAGE ON SCHEMA fence TO
    rubicon_gateway, rubicon_control, rubicon_exporter, rubicon_auditor, app_billing, app_inventory;

GRANT SELECT ON fence.meta, fence.lock_mapping, fence.config_version TO rubicon_gateway;

GRANT SELECT ON ALL TABLES IN SCHEMA fence TO rubicon_control;
GRANT INSERT, UPDATE, DELETE ON fence.config_version, fence.lock_mapping TO rubicon_control;

GRANT SELECT ON fence.outbox_event, fence.before_image TO rubicon_exporter;
GRANT UPDATE (exported_at) ON fence.outbox_event, fence.before_image TO rubicon_exporter;

GRANT SELECT ON fence.outbox_event, fence.before_image, fence.fence_violation TO rubicon_auditor;

RESET ROLE;

-- +goose Down
DROP SCHEMA IF EXISTS fence_protect CASCADE;
DROP SCHEMA IF EXISTS fence CASCADE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'rubicon_owner') THEN
        ALTER DEFAULT PRIVILEGES FOR ROLE rubicon_owner GRANT EXECUTE ON FUNCTIONS TO PUBLIC;
    END IF;
END
$$;
-- +goose StatementEnd
