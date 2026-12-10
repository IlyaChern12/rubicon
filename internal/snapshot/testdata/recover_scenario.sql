-- Compensation for lock key lock:account:1.
-- Built by rubiconctl recover from the audit journal. Review every statement:
-- it restores the row as it was before the first write of the owner and
-- overwrites whatever happened to it since. Replace ROLLBACK with COMMIT to apply.

SET standard_conforming_strings = on;
BEGIN;

-- Epoch 1:1, client pod-a: write_rejected, not_released.
-- Epoch 1:2 wrote under this key later; undoing this window would undo its writes too.
-- The statements are commented out.
-- public.accounts: the first write was an UPDATE; restore the row.
-- UPDATE "public"."accounts" AS t SET "balance" = r."balance"
--   FROM jsonb_populate_record(NULL::"public"."accounts", '{"id":1,"balance":100}'::jsonb) AS r
--  WHERE t."id" = r."id";

-- Epoch 1:3, client pod-c: not_released.
-- public.accounts: the first write was an UPDATE; restore the row.
UPDATE "public"."accounts" AS t SET "balance" = r."balance"
  FROM jsonb_populate_record(NULL::"public"."accounts", '{"id":1,"balance":50}'::jsonb) AS r
 WHERE t."id" = r."id";
-- public.orders: the first write was an INSERT, there is no earlier row. Rows that carry the key now:
-- DELETE FROM "public"."orders" WHERE "id" = '1';

ROLLBACK;
