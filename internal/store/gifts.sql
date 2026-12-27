-- Gift codes. An older server ignores these tables. It cannot delete a product
-- that a code stands for: codes have been paid for and must never go with it.

-- Codes that the administrator has made to sell somewhere else.
CREATE TABLE IF NOT EXISTS gift_batches (
    id TEXT PRIMARY KEY,
    product_id TEXT NOT NULL REFERENCES shop_products(id),
    note TEXT NOT NULL DEFAULT '',
    disabled INTEGER NOT NULL DEFAULT 0,
    idem TEXT NOT NULL UNIQUE,
    actor TEXT NOT NULL,
    created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS gift_codes (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    id TEXT NOT NULL UNIQUE,
    code_hash TEXT NOT NULL UNIQUE,
    -- The last four characters, to tell codes apart.
    tail TEXT NOT NULL,
    -- For its buyer or the one export. Gone once nobody needs it any more.
    enc_code BLOB,
    -- When a code of a batch was read out. That can be done once, see giftExport.
    exported_at INTEGER NOT NULL DEFAULT 0,
    -- Either made by the administrator or bought by a user.
    batch_id TEXT REFERENCES gift_batches(id),
    buyer_id TEXT REFERENCES tenants(id),
    -- What it stands for, as it was agreed. Later edits of the product do not matter.
    product_id TEXT NOT NULL REFERENCES shop_products(id),
    name TEXT NOT NULL,
    plan TEXT NOT NULL,
    days INTEGER NOT NULL CHECK(days>0),
    rebate_bp INTEGER NOT NULL DEFAULT 0,
    -- What the buyer has paid. The order of whoever got the code says 0.
    cash INTEGER NOT NULL DEFAULT 0 CHECK(cash>=0),
    bonus INTEGER NOT NULL DEFAULT 0 CHECK(bonus>=0),
    refunded_cash INTEGER NOT NULL DEFAULT 0 CHECK(refunded_cash BETWEEN 0 AND cash),
    refunded_bonus INTEGER NOT NULL DEFAULT 0 CHECK(refunded_bonus BETWEEN 0 AND bonus),
    status TEXT NOT NULL DEFAULT 'open' CHECK(status IN ('open','disabled','redeemed','returned')),
    order_id TEXT UNIQUE REFERENCES shop_orders(id),
    idem TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    -- When it was redeemed or returned.
    closed_at INTEGER NOT NULL DEFAULT 0,
    -- Set once the delivery was booked for its buyer, and once a cancelled or
    -- refunded order was paid back to them. An older server does neither.
    delivered_at INTEGER NOT NULL DEFAULT 0,
    settled_at INTEGER NOT NULL DEFAULT 0,
    -- For the greeting card that will come with it.
    card_cover TEXT NOT NULL DEFAULT '',
    card_to TEXT NOT NULL DEFAULT '',
    card_from TEXT NOT NULL DEFAULT '',
    card_text TEXT NOT NULL DEFAULT '',
    card_opened_at INTEGER NOT NULL DEFAULT 0,
    CHECK((batch_id IS NULL)<>(buyer_id IS NULL)),
    CHECK(buyer_id IS NOT NULL OR cash+bonus=0),
    CHECK((status='redeemed')=(order_id IS NOT NULL))
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_gift_idem ON gift_codes(buyer_id, idem) WHERE buyer_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_gift_batch ON gift_codes(batch_id) WHERE batch_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_gift_product ON gift_codes(product_id);
-- Every visit to the shop asks whether there is any.
CREATE INDEX IF NOT EXISTS idx_gift_open ON gift_codes(status) WHERE status='open';

-- A complaint identifies one frozen revision. No copy of the message.
CREATE TABLE IF NOT EXISTS gift_card_reports (
    gift_id TEXT PRIMARY KEY REFERENCES gift_codes(id),
    id TEXT NOT NULL UNIQUE,
    state TEXT NOT NULL CHECK(state IN ('pending','kept','hidden'))
);
