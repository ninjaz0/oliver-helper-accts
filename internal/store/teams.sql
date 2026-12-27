-- Buying together: so many people pay a lower price, and each of them gets an order
-- of their own. An older server ignores these tables: it neither delivers nor pays
-- back what waits here, and it takes a payment for a team for one of a single product.
-- So once there was a team or such a payment, nobody goes back to one that knows no
-- teams. Rows are never deleted, see docs/shop/group-buy.md for the question to ask.

-- What can be bought together. The administrator changes it, teams keep their terms.
CREATE TABLE IF NOT EXISTS team_offers (
    product_id TEXT PRIMARY KEY REFERENCES shop_products(id) ON DELETE CASCADE,
    active INTEGER NOT NULL DEFAULT 0,
    price INTEGER NOT NULL CHECK(price>0),
    need INTEGER NOT NULL CHECK(need BETWEEN 2 AND 10),
    hours INTEGER NOT NULL CHECK(hours BETWEEN 1 AND 72),
    -- How many may be sold like this altogether, 0 for any number.
    total INTEGER NOT NULL DEFAULT 0 CHECK(total>=0),
    -- Of what a buyer agrees to: price, need and hours.
    version INTEGER NOT NULL DEFAULT 1
);

-- product_id is no foreign key: an older server could not delete the product.
CREATE TABLE IF NOT EXISTS team_buys (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    id TEXT NOT NULL UNIQUE,
    -- In the link. Whoever has it can join.
    code TEXT NOT NULL UNIQUE,
    -- Everything that was agreed when it was started. Later edits do not matter.
    product_id TEXT NOT NULL,
    name TEXT NOT NULL,
    plan TEXT NOT NULL,
    days INTEGER NOT NULL CHECK(days>0),
    rebate_bp INTEGER NOT NULL,
    list INTEGER NOT NULL,
    price INTEGER NOT NULL CHECK(price>0),
    floor INTEGER NOT NULL CHECK(floor>0),
    need INTEGER NOT NULL CHECK(need BETWEEN 2 AND 10),
    status TEXT NOT NULL DEFAULT 'waiting' CHECK(status IN ('waiting','done','failed')),
    -- Of a failed one: late, left or ended.
    reason TEXT NOT NULL DEFAULT '',
    -- How many have registered with the link.
    signups INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    ends_at INTEGER NOT NULL,
    closed_at INTEGER NOT NULL DEFAULT 0,
    -- When the administrator was told that a payment for it is stuck.
    reported_at INTEGER NOT NULL DEFAULT 0,
    CHECK((status='waiting')=(closed_at=0))
);
CREATE INDEX IF NOT EXISTS idx_team_waiting ON team_buys(ends_at) WHERE status='waiting';
CREATE INDEX IF NOT EXISTS idx_team_product ON team_buys(product_id, status);

-- One for everybody who has paid. The ID is that of the order it becomes, so the
-- entries in the ledger and the quote belong to it from the first moment.
CREATE TABLE IF NOT EXISTS team_seats (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    id TEXT NOT NULL UNIQUE,
    team_id TEXT NOT NULL REFERENCES team_buys(id),
    tenant_id TEXT NOT NULL REFERENCES tenants(id),
    product_id TEXT NOT NULL,
    cash INTEGER NOT NULL CHECK(cash>=0),
    bonus INTEGER NOT NULL CHECK(bonus>=0),
    -- refunded with the whole team, or left before.
    status TEXT NOT NULL DEFAULT 'waiting' CHECK(status IN ('waiting','done','refunded','left')),
    idem TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    closed_at INTEGER NOT NULL DEFAULT 0,
    CHECK(cash+bonus>0),
    UNIQUE(tenant_id, idem)
);
CREATE INDEX IF NOT EXISTS idx_team_seats ON team_seats(team_id, seq);
CREATE UNIQUE INDEX IF NOT EXISTS idx_team_seat_once ON team_seats(team_id, tenant_id) WHERE status<>'left';
CREATE UNIQUE INDEX IF NOT EXISTS idx_team_seat_product ON team_seats(tenant_id, product_id) WHERE status='waiting';

-- A payment for a place in a team, or for a new one (team_id empty) at these terms.
CREATE TABLE IF NOT EXISTS team_payments (
    -- Its counter tells for good that there was one.
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    topup_no TEXT NOT NULL UNIQUE REFERENCES topups(no),
    team_id TEXT NOT NULL DEFAULT '',
    price INTEGER NOT NULL,
    floor INTEGER NOT NULL,
    need INTEGER NOT NULL,
    hours INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_team_payments ON team_payments(team_id);
