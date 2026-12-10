-- Compensation for lock key lock:account:1.
-- Built by rubiconctl recover from the audit journal. Review every statement:
-- it restores the row as it was before the first write of the owner and
-- overwrites whatever happened to it since. Replace ROLLBACK with COMMIT to apply.

SET standard_conforming_strings = on;
BEGIN;

-- Epoch 1:3, client pod-c -- injected: not_released.
-- public.items: the first write deleted the row; put it back.
INSERT INTO "public"."items" SELECT * FROM jsonb_populate_record(NULL::"public"."items", '{"id":5,"name":"O''Brien"}'::jsonb) ON CONFLICT DO NOTHING;
-- public.log has no primary key, restore by hand. Row before the first write:
--   {"msg":"x"}
-- public.orders: the first write was an INSERT, there is no earlier row. Rows that carry the key now:
-- DELETE FROM "public"."orders" WHERE "id" = 'a1';
--   {"account_id":1}
-- public.keys: the first write was an UPDATE; restore the row.
-- public.keys has only key columns, nothing to restore.
-- public.bad: the first write was an UPDATE; restore the row.
-- before-image is not a JSON object, restore by hand: [1]
-- Weird.Table: table name not supported, restore by hand.
-- public.nopk: the first write was an INSERT, there is no earlier row. Rows that carry the key now:
--   {"v":1}

-- Epoch 1:4, client pod-d: precommit_rollback.
-- Epoch 1:5 wrote under this key later; undoing this window would undo its writes too.
-- The statements are commented out.
-- No before-image is stored for this window.

ROLLBACK;
