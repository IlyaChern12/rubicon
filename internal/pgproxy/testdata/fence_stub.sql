-- Stand-in for the fence schema used by the proxy integration tests until
-- the real migrations land. It follows docs/contracts.md sections 6 and 7
-- closely enough for the gateway side: fence.enter sets the GUCs, applies
-- rule A13 with the row strategy and raises 40001 with a JSON DETAIL; the
-- trigger on public.accounts refuses writes without fence.via.

CREATE ROLE rubicon_owner NOLOGIN;
CREATE ROLE rubicon_gateway LOGIN PASSWORD 'gateway-secret';
CREATE ROLE app_billing LOGIN PASSWORD 'backend-secret';

CREATE SCHEMA fence AUTHORIZATION rubicon_owner;

CREATE TABLE fence.fence_state (
    lock_key     text PRIMARY KEY,
    generation   bigint NOT NULL,
    counter      bigint NOT NULL,
    owner_client text,
    updated_at   timestamptz NOT NULL DEFAULT now()
);

-- Calls are logged so that tests can count them; the row disappears with
-- a rolled back transaction, like the outbox row of the real schema.
CREATE TABLE fence.enter_log (
    id     bigserial PRIMARY KEY,
    txid   bigint NOT NULL DEFAULT txid_current(),
    client text NOT NULL,
    epochs jsonb NOT NULL,
    via    text NOT NULL,
    at     timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE FUNCTION fence.enter(p_client text, p_epochs jsonb, p_via text) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = fence, pg_temp AS $$
DECLARE
    k   text;
    v   text;
    g   bigint;
    c   bigint;
    cur fence.fence_state;
BEGIN
    PERFORM set_config('fence.client', p_client, true);
    PERFORM set_config('fence.epochs', p_epochs::text, true);
    PERFORM set_config('fence.via', p_via, true);
    INSERT INTO fence.enter_log (client, epochs, via) VALUES (p_client, p_epochs, p_via);
    FOR k, v IN SELECT key, value FROM jsonb_each_text(p_epochs) ORDER BY key LOOP
        g := split_part(v, ':', 1)::bigint;
        c := split_part(v, ':', 2)::bigint;
        INSERT INTO fence.fence_state (lock_key, generation, counter) VALUES (k, 0, 0)
        ON CONFLICT DO NOTHING;
        SELECT * INTO cur FROM fence.fence_state WHERE lock_key = k FOR UPDATE;
        IF (g, c) > (cur.generation, cur.counter) THEN
            UPDATE fence.fence_state
            SET generation = g, counter = c, owner_client = p_client, updated_at = now()
            WHERE lock_key = k;
        ELSIF (g, c) = (cur.generation, cur.counter) AND cur.owner_client = p_client THEN
            NULL;
        ELSE
            RAISE EXCEPTION USING
                ERRCODE = '40001',
                MESSAGE = 'rubicon: fencing violation on ' || k,
                DETAIL = json_build_object(
                    'reason', CASE WHEN (g, c) < (cur.generation, cur.counter) THEN 'stale_epoch' ELSE 'foreign_owner' END,
                    'lock_key', k, 'epoch', v, 'mode', 'protect', 'client', p_client,
                    'registered', cur.generation || ':' || cur.counter)::text;
        END IF;
    END LOOP;
END
$$;
ALTER FUNCTION fence.enter(text, jsonb, text) OWNER TO rubicon_owner;
ALTER TABLE fence.fence_state OWNER TO rubicon_owner;
ALTER TABLE fence.enter_log OWNER TO rubicon_owner;
REVOKE ALL ON FUNCTION fence.enter(text, jsonb, text) FROM PUBLIC;
GRANT USAGE ON SCHEMA fence TO app_billing;
GRANT EXECUTE ON FUNCTION fence.enter(text, jsonb, text) TO app_billing;

CREATE FUNCTION fence.require_via() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = fence, pg_temp AS $$
BEGIN
    IF coalesce(current_setting('fence.via', true), '') = '' THEN
        RAISE EXCEPTION USING
            ERRCODE = '40001',
            MESSAGE = 'rubicon: write without gateway mark',
            DETAIL = json_build_object('reason', 'missing_via', 'mode', 'protect',
                                       'table', TG_TABLE_SCHEMA || '.' || TG_TABLE_NAME)::text;
    END IF;
    RETURN coalesce(NEW, OLD);
END
$$;

CREATE TABLE public.accounts (id int PRIMARY KEY, balance bigint NOT NULL, note text);
CREATE TABLE public.audit_notes (id serial PRIMARY KEY, body text);
INSERT INTO public.accounts (id, balance) SELECT g, 100 FROM generate_series(1, 10) g;
CREATE TRIGGER accounts_require_via BEFORE INSERT OR UPDATE OR DELETE ON public.accounts
    FOR EACH ROW EXECUTE FUNCTION fence.require_via();
GRANT SELECT, INSERT, UPDATE, DELETE, TRUNCATE ON public.accounts, public.audit_notes TO app_billing;
GRANT USAGE ON SEQUENCE public.audit_notes_id_seq TO app_billing;
