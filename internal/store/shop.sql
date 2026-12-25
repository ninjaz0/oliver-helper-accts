-- Shop, wallet and invitations. Money is an integer number of fen.
-- They share accts.db so that a charge and a delivery commit together.
CREATE TABLE IF NOT EXISTS shop_settings (
    key TEXT PRIMARY KEY,
    value INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS shop_products (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    price INTEGER NOT NULL CHECK(price>0),
    effect TEXT NOT NULL CHECK(effect IN ('exclusive','exclusive_renew','manual')),
    plan TEXT NOT NULL DEFAULT '',
    days INTEGER NOT NULL DEFAULT 0 CHECK(days>=0),
    -- Basis points; -1 follows the shop setting.
    rebate_bp INTEGER NOT NULL DEFAULT -1 CHECK(rebate_bp BETWEEN -1 AND 10000),
    max_per_user INTEGER NOT NULL DEFAULT 0 CHECK(max_per_user>=0),
    allow_queue INTEGER NOT NULL DEFAULT 1,
    listed INTEGER NOT NULL DEFAULT 0,
    sort INTEGER NOT NULL DEFAULT 0,
    version INTEGER NOT NULL DEFAULT 1,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    -- Not 0 for a deleted product that an order or a payment still names.
    deleted_at INTEGER NOT NULL DEFAULT 0
);

-- Fixed prices for some users. A product without a row costs the normal price.
CREATE TABLE IF NOT EXISTS price_groups (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    version INTEGER NOT NULL DEFAULT 1,
    created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS group_prices (
    group_id TEXT NOT NULL REFERENCES price_groups(id) ON DELETE CASCADE,
    product_id TEXT NOT NULL REFERENCES shop_products(id),
    price INTEGER NOT NULL CHECK(price>0),
    PRIMARY KEY(group_id, product_id)
);

-- name to group_name are a snapshot. Later product edits never change an order.
CREATE TABLE IF NOT EXISTS shop_orders (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    id TEXT NOT NULL UNIQUE,
    tenant_id TEXT NOT NULL REFERENCES tenants(id),
    product_id TEXT NOT NULL REFERENCES shop_products(id),
    name TEXT NOT NULL,
    effect TEXT NOT NULL,
    plan TEXT NOT NULL,
    days INTEGER NOT NULL,
    rebate_bp INTEGER NOT NULL,
    group_id TEXT NOT NULL DEFAULT '',
    group_name TEXT NOT NULL DEFAULT '',
    -- cash+bonus is the price that was agreed.
    cash INTEGER NOT NULL CHECK(cash>=0),
    bonus INTEGER NOT NULL CHECK(bonus>=0),
    refunded_cash INTEGER NOT NULL DEFAULT 0 CHECK(refunded_cash BETWEEN 0 AND cash),
    refunded_bonus INTEGER NOT NULL DEFAULT 0 CHECK(refunded_bonus BETWEEN 0 AND bonus),
    status TEXT NOT NULL CHECK(status IN ('queued','active','aftersale','ended','cancelled','refunded')),
    -- A renewal names the order it follows.
    parent_id TEXT NOT NULL DEFAULT '',
    card_id TEXT NOT NULL DEFAULT '',
    paid_at INTEGER NOT NULL,
    started_at INTEGER NOT NULL DEFAULT 0,
    ends_at INTEGER NOT NULL DEFAULT 0,
    -- While in aftersale the clock stands still at this moment.
    paused_at INTEGER NOT NULL DEFAULT 0,
    -- 1 while an aftersale order waits for a replacement card.
    reissue INTEGER NOT NULL DEFAULT 0,
    -- 1 once a card that never worked was replaced without an administrator.
    auto_replaced INTEGER NOT NULL DEFAULT 0,
    -- The card before the last replacement. Computers that used it follow.
    last_card_id TEXT NOT NULL DEFAULT '',
    closed_at INTEGER NOT NULL DEFAULT 0,
    -- An open request of the user, then the answer to the last one.
    help TEXT NOT NULL DEFAULT '',
    -- Counts the requests, so a late answer cannot settle a newer one.
    help_no INTEGER NOT NULL DEFAULT 0,
    help_reply TEXT NOT NULL DEFAULT '',
    idem TEXT NOT NULL,
    UNIQUE(tenant_id, idem)
);
CREATE INDEX IF NOT EXISTS idx_orders_tenant ON shop_orders(tenant_id, seq DESC);
CREATE INDEX IF NOT EXISTS idx_orders_open ON shop_orders(status, plan) WHERE status IN ('queued','active','aftersale');
CREATE UNIQUE INDEX IF NOT EXISTS idx_orders_card ON shop_orders(card_id) WHERE card_id<>'' AND status IN ('active','aftersale');
CREATE UNIQUE INDEX IF NOT EXISTS idx_orders_renewal ON shop_orders(parent_id) WHERE parent_id<>'' AND status='queued';
CREATE INDEX IF NOT EXISTS idx_orders_sold ON shop_orders(card_id, seq) WHERE card_id<>'';
CREATE INDEX IF NOT EXISTS idx_orders_parent ON shop_orders(parent_id) WHERE parent_id<>'';

CREATE TABLE IF NOT EXISTS shop_order_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    order_id TEXT NOT NULL REFERENCES shop_orders(id),
    status TEXT NOT NULL,
    actor TEXT NOT NULL,
    note TEXT NOT NULL DEFAULT '',
    at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_order_events ON shop_order_events(order_id, id);

-- What the switch for lost accounts did. One lost card counts once, when its
-- order enters the queue, whenever the next card arrives.
CREATE TABLE IF NOT EXISTS shop_auto_reissues (
    order_id TEXT NOT NULL REFERENCES shop_orders(id),
    card_id TEXT NOT NULL,
    note TEXT NOT NULL,
    at INTEGER NOT NULL,
    PRIMARY KEY(order_id, card_id)
);
CREATE INDEX IF NOT EXISTS idx_auto_reissues_at ON shop_auto_reissues(at);

CREATE TABLE IF NOT EXISTS wallets (
    tenant_id TEXT PRIMARY KEY REFERENCES tenants(id),
    cash INTEGER NOT NULL DEFAULT 0 CHECK(cash>=0),
    bonus INTEGER NOT NULL DEFAULT 0 CHECK(bonus>=0),
    -- Rebates that were already spent when their order was refunded.
    owed INTEGER NOT NULL DEFAULT 0 CHECK(owed>=0)
);

CREATE TABLE IF NOT EXISTS wallet_entries (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    tenant_id TEXT NOT NULL REFERENCES tenants(id),
    kind TEXT NOT NULL CHECK(kind IN ('topup','topup_refund','topup_refund_undo','order','order_refund','rebate','rebate_revoke','adjust')),
    cash INTEGER NOT NULL,
    bonus INTEGER NOT NULL,
    cash_after INTEGER NOT NULL,
    bonus_after INTEGER NOT NULL,
    ref TEXT NOT NULL,
    note TEXT NOT NULL DEFAULT '',
    actor TEXT NOT NULL,
    at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_wallet_entries ON wallet_entries(tenant_id, id DESC);
CREATE UNIQUE INDEX IF NOT EXISTS idx_wallet_once ON wallet_entries(kind, ref) WHERE kind IN ('topup','order','rebate');
CREATE TRIGGER IF NOT EXISTS wallet_entries_keep BEFORE DELETE ON wallet_entries
BEGIN SELECT RAISE(ABORT, 'wallet_ledger'); END;
CREATE TRIGGER IF NOT EXISTS wallet_entries_fixed BEFORE UPDATE ON wallet_entries
BEGIN SELECT RAISE(ABORT, 'wallet_ledger'); END;

CREATE TABLE IF NOT EXISTS topups (
    no TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL REFERENCES tenants(id),
    provider TEXT NOT NULL,
    amount INTEGER NOT NULL CHECK(amount>0),
    -- expired is only a display state. A late payment is still credited.
    status TEXT NOT NULL CHECK(status IN ('pending','expired','paid','refunding','refunded')),
    provider_no TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    paid_at INTEGER NOT NULL DEFAULT 0,
    checked_at INTEGER NOT NULL DEFAULT 0,
    next_check_at INTEGER NOT NULL,
    checks INTEGER NOT NULL DEFAULT 0,
    problem TEXT NOT NULL DEFAULT '',
    idem TEXT NOT NULL,
    UNIQUE(tenant_id, idem)
);
CREATE INDEX IF NOT EXISTS idx_topups_due ON topups(next_check_at) WHERE next_check_at>0;
CREATE INDEX IF NOT EXISTS idx_topups_tenant ON topups(tenant_id, created_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS idx_topups_provider ON topups(provider, provider_no) WHERE provider_no<>'';

-- What a payment is meant to buy. The money always reaches the wallet first,
-- so a purchase that is no longer possible leaves it there.
CREATE TABLE IF NOT EXISTS topup_purchases (
    topup_no TEXT PRIMARY KEY REFERENCES topups(no),
    product_id TEXT NOT NULL,
    parent_id TEXT NOT NULL DEFAULT '',
    name TEXT NOT NULL,
    price INTEGER NOT NULL CHECK(price>0),
    status TEXT NOT NULL DEFAULT 'waiting' CHECK(status IN ('waiting','placed','failed')),
    order_id TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '',
    -- The other terms of the product when its buyer went to pay. A renewal that
    -- was paid keeps them. Empty for a payment from before 0.7.0 whose product
    -- has changed since.
    effect TEXT NOT NULL DEFAULT '',
    plan TEXT NOT NULL DEFAULT '',
    days INTEGER NOT NULL DEFAULT 0,
    rebate_bp INTEGER NOT NULL DEFAULT 0,
    group_id TEXT NOT NULL DEFAULT '',
    group_name TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_topup_purchases_waiting ON topup_purchases(topup_no) WHERE status='waiting';

CREATE TABLE IF NOT EXISTS invite_codes (
    code TEXT PRIMARY KEY,
    -- NULL for codes issued by the administrator. Those earn no rebate.
    tenant_id TEXT REFERENCES tenants(id),
    -- Only official codes put new users into a price group.
    price_group TEXT NOT NULL DEFAULT '' CHECK(price_group='' OR tenant_id IS NULL AND max_uses>0 AND expires_at>0),
    note TEXT NOT NULL DEFAULT '',
    max_uses INTEGER NOT NULL DEFAULT 0 CHECK(max_uses>=0),
    used INTEGER NOT NULL DEFAULT 0,
    expires_at INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','disabled','replaced')),
    created_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_invite_owner ON invite_codes(tenant_id) WHERE tenant_id IS NOT NULL AND status<>'replaced';

CREATE TABLE IF NOT EXISTS rebates (
    order_id TEXT PRIMARY KEY REFERENCES shop_orders(id),
    tenant_id TEXT NOT NULL REFERENCES tenants(id),
    amount INTEGER NOT NULL CHECK(amount>=0),
    due_at INTEGER NOT NULL,
    status TEXT NOT NULL CHECK(status IN ('pending','paid','void'))
);
CREATE INDEX IF NOT EXISTS idx_rebates_due ON rebates(due_at) WHERE status='pending';
CREATE INDEX IF NOT EXISTS idx_rebates_tenant ON rebates(tenant_id, due_at DESC);
