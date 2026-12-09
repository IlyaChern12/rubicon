-- billing.orders: mapping account-balance, mode protect, strategy row
CREATE OR REPLACE FUNCTION fence_protect.protect_billing_orders_b95388c7() RETURNS trigger
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $rubicon$
BEGIN
    IF TG_OP = 'INSERT' THEN
        PERFORM fence.check_write('billing.orders', 'protect', 'row', TG_OP,
            ARRAY[('lock:account:' || NEW."account_id")::text], NULL);
        RETURN NEW;
    ELSIF TG_OP = 'UPDATE' THEN
        PERFORM fence.check_write('billing.orders', 'protect', 'row', TG_OP,
            ARRAY[('lock:account:' || NEW."account_id")::text, ('lock:account:' || OLD."account_id")::text], to_jsonb(OLD));
        RETURN NEW;
    END IF;
    PERFORM fence.check_write('billing.orders', 'protect', 'row', TG_OP,
        ARRAY[('lock:account:' || OLD."account_id")::text], to_jsonb(OLD));
    RETURN OLD;
END
$rubicon$;
ALTER FUNCTION fence_protect.protect_billing_orders_b95388c7() OWNER TO rubicon_control;
REVOKE ALL ON FUNCTION fence_protect.protect_billing_orders_b95388c7() FROM PUBLIC;
DROP TRIGGER IF EXISTS rubicon_protect ON "billing"."orders";
CREATE TRIGGER rubicon_protect BEFORE INSERT OR UPDATE OR DELETE ON "billing"."orders"
    FOR EACH ROW EXECUTE FUNCTION fence_protect.protect_billing_orders_b95388c7();
DROP TRIGGER IF EXISTS rubicon_precommit ON "billing"."orders";
CREATE CONSTRAINT TRIGGER rubicon_precommit AFTER INSERT OR UPDATE OR DELETE ON "billing"."orders"
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION fence.precommit_check('protect');

-- public.accounts: mapping account-balance, mode protect, strategy row
CREATE OR REPLACE FUNCTION fence_protect.protect_public_accounts_bd496582() RETURNS trigger
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $rubicon$
BEGIN
    IF TG_OP = 'INSERT' THEN
        PERFORM fence.check_write('public.accounts', 'protect', 'row', TG_OP,
            ARRAY[('lock:account:' || NEW."id")::text], NULL);
        RETURN NEW;
    ELSIF TG_OP = 'UPDATE' THEN
        PERFORM fence.check_write('public.accounts', 'protect', 'row', TG_OP,
            ARRAY[('lock:account:' || NEW."id")::text, ('lock:account:' || OLD."id")::text], to_jsonb(OLD));
        RETURN NEW;
    END IF;
    PERFORM fence.check_write('public.accounts', 'protect', 'row', TG_OP,
        ARRAY[('lock:account:' || OLD."id")::text], to_jsonb(OLD));
    RETURN OLD;
END
$rubicon$;
ALTER FUNCTION fence_protect.protect_public_accounts_bd496582() OWNER TO rubicon_control;
REVOKE ALL ON FUNCTION fence_protect.protect_public_accounts_bd496582() FROM PUBLIC;
DROP TRIGGER IF EXISTS rubicon_protect ON "public"."accounts";
CREATE TRIGGER rubicon_protect BEFORE INSERT OR UPDATE OR DELETE ON "public"."accounts"
    FOR EACH ROW EXECUTE FUNCTION fence_protect.protect_public_accounts_bd496582();
DROP TRIGGER IF EXISTS rubicon_precommit ON "public"."accounts";
CREATE CONSTRAINT TRIGGER rubicon_precommit AFTER INSERT OR UPDATE OR DELETE ON "public"."accounts"
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION fence.precommit_check('protect');

-- public.inventory: mapping inventory, mode observe, strategy advisory
CREATE OR REPLACE FUNCTION fence_protect.protect_public_inventory_21837a5e() RETURNS trigger
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $rubicon$
BEGIN
    IF TG_OP = 'INSERT' THEN
        PERFORM fence.check_write('public.inventory', 'observe', 'advisory', TG_OP,
            ARRAY[('lock:sku:' || upper(NEW."sku"))::text], NULL);
        RETURN NEW;
    ELSIF TG_OP = 'UPDATE' THEN
        PERFORM fence.check_write('public.inventory', 'observe', 'advisory', TG_OP,
            ARRAY[('lock:sku:' || upper(NEW."sku"))::text, ('lock:sku:' || upper(OLD."sku"))::text], to_jsonb(OLD));
        RETURN NEW;
    END IF;
    PERFORM fence.check_write('public.inventory', 'observe', 'advisory', TG_OP,
        ARRAY[('lock:sku:' || upper(OLD."sku"))::text], to_jsonb(OLD));
    RETURN OLD;
END
$rubicon$;
ALTER FUNCTION fence_protect.protect_public_inventory_21837a5e() OWNER TO rubicon_control;
REVOKE ALL ON FUNCTION fence_protect.protect_public_inventory_21837a5e() FROM PUBLIC;
DROP TRIGGER IF EXISTS rubicon_protect ON "public"."inventory";
CREATE TRIGGER rubicon_protect BEFORE INSERT OR UPDATE OR DELETE ON "public"."inventory"
    FOR EACH ROW EXECUTE FUNCTION fence_protect.protect_public_inventory_21837a5e();
DROP TRIGGER IF EXISTS rubicon_precommit ON "public"."inventory";
CREATE CONSTRAINT TRIGGER rubicon_precommit AFTER INSERT OR UPDATE OR DELETE ON "public"."inventory"
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION fence.precommit_check('observe');
