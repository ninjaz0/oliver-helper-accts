-- Membership levels and what a price was made of. An older server ignores these
-- tables, so nothing here may keep it from deleting a product or a user.
CREATE TABLE IF NOT EXISTS member_levels (
    rank INTEGER PRIMARY KEY CHECK(rank BETWEEN 1 AND 3),
    name TEXT NOT NULL,
    -- What somebody has to have paid in total, in fen.
    spent INTEGER NOT NULL CHECK(spent>0),
    -- The same in every row. Whatever the administrator changes about levels,
    -- their prices or who has them counts it up.
    version INTEGER NOT NULL DEFAULT 1
);
INSERT INTO member_levels(rank,name,spent) SELECT column1,column2,column3 FROM (VALUES(1,'新月',10000),(2,'弦月',30000),(3,'满月',80000))
 WHERE NOT EXISTS(SELECT 1 FROM member_levels);

-- Fixed prices, never a share of the normal price. Without a row a level pays
-- what the one below it pays.
CREATE TABLE IF NOT EXISTS level_prices (
    rank INTEGER NOT NULL REFERENCES member_levels(rank),
    product_id TEXT NOT NULL REFERENCES shop_products(id) ON DELETE CASCADE,
    price INTEGER NOT NULL CHECK(price>0),
    PRIMARY KEY(rank, product_id)
);

-- What somebody has paid is added up from the orders each time, never stored.
CREATE TABLE IF NOT EXISTS member_users (
    tenant_id TEXT PRIMARY KEY REFERENCES tenants(id) ON DELETE CASCADE,
    -- The administrator gave this level, whatever has been paid.
    at_least INTEGER NOT NULL DEFAULT 0 CHECK(at_least BETWEEN 0 AND 3),
    -- The highest level whose arrival the user has seen.
    told INTEGER NOT NULL DEFAULT 0 CHECK(told BETWEEN 0 AND 3)
);

-- No offer goes below this. Prices of a group are not offers.
CREATE TABLE IF NOT EXISTS product_floors (
    product_id TEXT PRIMARY KEY REFERENCES shop_products(id) ON DELETE CASCADE,
    price INTEGER NOT NULL CHECK(price>0)
);

-- What was agreed, see Quote. ref is an order or a payment.
CREATE TABLE IF NOT EXISTS price_quotes (
    ref TEXT PRIMARY KEY,
    list INTEGER NOT NULL,
    -- What the user would have paid without a level.
    base INTEGER NOT NULL,
    own INTEGER NOT NULL,
    pay INTEGER NOT NULL CHECK(pay>0),
    kind TEXT NOT NULL DEFAULT '',
    kind_id TEXT NOT NULL DEFAULT '',
    kind_name TEXT NOT NULL DEFAULT '',
    coupon_id TEXT NOT NULL DEFAULT '',
    coupon_name TEXT NOT NULL DEFAULT '',
    coupon_off INTEGER NOT NULL DEFAULT 0
);
