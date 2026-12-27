-- Coupons. An older server ignores these tables, so nothing here may keep it
-- from deleting a product or a user.

-- An activity gives out coupons by itself or for a password.
CREATE TABLE IF NOT EXISTS coupon_kinds (
    id TEXT PRIMARY KEY,
    way TEXT NOT NULL CHECK(way IN ('code','signup','lapsed','days')),
    name TEXT NOT NULL,
    -- As it is compared, see couponCode. Only for the way code.
    code TEXT NOT NULL DEFAULT '',
    amount INTEGER NOT NULL CHECK(amount>0),
    min_own INTEGER NOT NULL DEFAULT 0 CHECK(min_own>=0),
    -- How many days a coupon is good for.
    days INTEGER NOT NULL CHECK(days>0),
    -- A JSON list of id and name, [] for every product. Without a reference, or
    -- an older server could not delete one of them.
    products TEXT NOT NULL DEFAULT '[]',
    total INTEGER NOT NULL DEFAULT 0 CHECK(total>=0),
    per_user INTEGER NOT NULL DEFAULT 0 CHECK(per_user>=0),
    after_days INTEGER NOT NULL DEFAULT 0 CHECK(after_days>=0),
    again_days INTEGER NOT NULL DEFAULT 0 CHECK(again_days>=0),
    every_days INTEGER NOT NULL DEFAULT 0 CHECK(every_days>=0),
    active INTEGER NOT NULL DEFAULT 1,
    -- Nothing that happened before counts.
    created_at INTEGER NOT NULL,
    -- When its days were changed last. Whoever had reached them before gets nothing.
    changed_at INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_coupon_way ON coupon_kinds(way) WHERE way<>'code' AND active=1;
CREATE UNIQUE INDEX IF NOT EXISTS idx_coupon_code ON coupon_kinds(code) WHERE way='code' AND active=1;

-- Each coupon keeps the terms under which it was given out.
CREATE TABLE IF NOT EXISTS coupons (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    -- Empty for one the administrator gave to this user.
    kind_id TEXT NOT NULL DEFAULT '',
    -- Why it was given out: one reason gives one coupon, however often it is looked at.
    key TEXT NOT NULL,
    name TEXT NOT NULL,
    message TEXT NOT NULL DEFAULT '',
    amount INTEGER NOT NULL CHECK(amount>0),
    min_own INTEGER NOT NULL DEFAULT 0 CHECK(min_own>=0),
    products TEXT NOT NULL DEFAULT '[]',
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    -- When the administrator took it back.
    taken_at INTEGER NOT NULL DEFAULT 0,
    -- 1: the user knows that it is there. 2: and that it ends soon. Added up.
    told INTEGER NOT NULL DEFAULT 0,
    UNIQUE(tenant_id, kind_id, key)
);
CREATE INDEX IF NOT EXISTS idx_coupons_kind ON coupons(kind_id, created_at DESC);

-- Which order a coupon went into. What it took off is in price_quotes. The index
-- is what keeps one coupon from being used twice.
CREATE TABLE IF NOT EXISTS coupon_uses (
    order_id TEXT PRIMARY KEY REFERENCES shop_orders(id),
    coupon_id TEXT NOT NULL REFERENCES coupons(id) ON DELETE CASCADE,
    -- From then on its time stands still, in case the order is cancelled.
    used_at INTEGER NOT NULL,
    -- Also set if another order had the coupon already, see usedTwiceTx.
    returned_at INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_coupon_once ON coupon_uses(coupon_id) WHERE returned_at=0;
CREATE INDEX IF NOT EXISTS idx_coupon_uses ON coupon_uses(coupon_id);
