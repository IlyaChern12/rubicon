-- Tables of the demo services. Columns are kept to what the services need:
-- protection is added later by triggers generated from the mappings, not by
-- columns in these tables. The one exception is inventory.version, used only
-- by the manual fencing reference.

GRANT USAGE, CREATE ON SCHEMA public TO demo_admin;
SET ROLE demo_admin;

CREATE TABLE accounts (
    id      bigint PRIMARY KEY,
    balance bigint NOT NULL
);

CREATE TABLE inventory (
    sku     text PRIMARY KEY,
    qty     bigint NOT NULL,
    version bigint NOT NULL DEFAULT 0
);

CREATE TABLE orders (
    id         bigserial PRIMARY KEY,
    account_id bigint NOT NULL REFERENCES accounts (id),
    amount     bigint NOT NULL CHECK (amount > 0),
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX orders_account_id_idx ON orders (account_id);

-- Journal of the inventory services: one row per reservation, written in the
-- same transaction as the stock update. qty_before is what the service read
-- under the lock, so two rows with the same qty_before for one SKU mean two
-- critical sections overlapped.
CREATE TABLE reservations (
    id          bigserial PRIMARY KEY,
    sku         text NOT NULL REFERENCES inventory (sku),
    qty_before  bigint NOT NULL,
    qty_after   bigint NOT NULL,
    instance    text NOT NULL,
    fence_token bigint,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX reservations_sku_idx ON reservations (sku);

-- State a run started from; written by checker reset.
CREATE TABLE checker_baseline (
    kind    text NOT NULL CHECK (kind IN ('inventory', 'account')),
    key     text NOT NULL,
    initial bigint NOT NULL,
    PRIMARY KEY (kind, key)
);

GRANT USAGE ON SCHEMA public TO app_inventory, app_billing, app_manual, rubicon_control;

GRANT SELECT, UPDATE ON inventory TO app_inventory, app_manual;
GRANT SELECT, INSERT ON reservations TO app_inventory, app_manual;
GRANT USAGE ON SEQUENCE reservations_id_seq TO app_inventory, app_manual;

GRANT SELECT, UPDATE ON accounts TO app_billing;
GRANT SELECT, INSERT ON orders TO app_billing;
GRANT USAGE ON SEQUENCE orders_id_seq TO app_billing;

-- The control plane installs protection triggers generated from mappings.
GRANT SELECT, TRIGGER ON accounts, inventory, orders TO rubicon_control;

INSERT INTO inventory (sku, qty) VALUES ('sku-1', 10), ('sku-2', 100);
INSERT INTO accounts (id, balance) VALUES (42, 1000), (43, 1000);

RESET ROLE;
