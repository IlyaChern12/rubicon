-- billing.orders: remove protection
DROP TRIGGER IF EXISTS rubicon_precommit ON "billing"."orders";
DROP TRIGGER IF EXISTS rubicon_protect ON "billing"."orders";
DROP FUNCTION IF EXISTS fence_protect.protect_billing_orders_b95388c7();

-- public.accounts: remove protection
DROP TRIGGER IF EXISTS rubicon_precommit ON "public"."accounts";
DROP TRIGGER IF EXISTS rubicon_protect ON "public"."accounts";
DROP FUNCTION IF EXISTS fence_protect.protect_public_accounts_bd496582();

-- public.inventory: remove protection
DROP TRIGGER IF EXISTS rubicon_precommit ON "public"."inventory";
DROP TRIGGER IF EXISTS rubicon_protect ON "public"."inventory";
DROP FUNCTION IF EXISTS fence_protect.protect_public_inventory_21837a5e();
