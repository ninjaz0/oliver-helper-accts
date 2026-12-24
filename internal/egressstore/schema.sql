-- egress.db: exit addresses observed by the ACCTS entry.
--
-- Times are UTC milliseconds of the server clock. The file has no foreign keys
-- into accts.db: a revoked device keeps its history until it ages out, and a
-- deleted user is erased by the maintenance loop.

CREATE TABLE IF NOT EXISTS tenant (
    id INTEGER PRIMARY KEY,
    tenant_id TEXT NOT NULL UNIQUE,
    -- Changes whenever a record of this user is added, closed or removed, so a
    -- page knows when to reload its history. Seeded from the clock.
    revision INTEGER NOT NULL,
    -- 1 while the history of a deleted user is being removed. Never readable.
    erasing INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS device (
    id INTEGER PRIMARY KEY,
    tenant INTEGER NOT NULL,
    device_id TEXT NOT NULL UNIQUE,
    -- Snapshot, so an old device can still be told apart.
    name TEXT NOT NULL DEFAULT '',
    os TEXT NOT NULL DEFAULT '',
    -- The running session. Empty when nothing is expected from this device.
    session_id TEXT NOT NULL DEFAULT '',
    generation INTEGER NOT NULL DEFAULT 0,
    -- The latest round that arrived, and when it stops accepting the other family.
    last_round INTEGER NOT NULL DEFAULT 0,
    round_deadline INTEGER NOT NULL DEFAULT 0,
    -- Round ref_round was due (or arrived) at ref_at. Later rounds follow from it.
    ref_round INTEGER NOT NULL DEFAULT 0,
    ref_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_device_tenant ON device(tenant);

-- Where the timeline of one device and family currently stands.
CREATE TABLE IF NOT EXISTS head (
    device INTEGER NOT NULL,
    family INTEGER NOT NULL CHECK(family IN (4, 6)),
    live INTEGER NOT NULL DEFAULT 0,
    -- Round of the running session that brought the latest sample. 0 = none yet.
    seen_round INTEGER NOT NULL DEFAULT 0,
    -- When the oldest outstanding round was due, and when it counts as missed.
    -- miss_at is NULL while a gap is open or nothing is expected.
    due_at INTEGER NOT NULL DEFAULT 0,
    miss_at INTEGER,
    -- The open record in span. 0 = none.
    span INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (device, family)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_head_miss ON head(miss_at) WHERE miss_at IS NOT NULL;

-- One row per address segment or gap.
CREATE TABLE IF NOT EXISTS span (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    tenant INTEGER NOT NULL,
    device INTEGER NOT NULL,
    family INTEGER NOT NULL CHECK(family IN (4, 6)),
    kind TEXT NOT NULL CHECK(kind IN ('address', 'gap')),
    -- What started the row, see Event.
    event TEXT NOT NULL,
    open INTEGER NOT NULL,
    -- 1 = the real start was before the retention window and is no longer known.
    clipped INTEGER NOT NULL DEFAULT 0,
    -- First seen, or the first missing round.
    start_at INTEGER NOT NULL,
    -- Last seen, or when the gap ended. NULL while a gap is open.
    end_at INTEGER,
    ip BLOB,
    country TEXT NOT NULL DEFAULT '',
    region TEXT NOT NULL DEFAULT '',
    city TEXT NOT NULL DEFAULT '',
    geo_version TEXT NOT NULL DEFAULT '',
    CHECK (kind = 'address' AND length(ip) = (CASE family WHEN 4 THEN 4 ELSE 16 END) AND end_at >= start_at
        OR kind = 'gap' AND ip IS NULL AND (end_at IS NULL) = (open = 1))
);
CREATE INDEX IF NOT EXISTS idx_span_tenant ON span(tenant, start_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_span_device ON span(device, family, start_at DESC, id DESC);
-- Open rows are never due for removal, so the frequent last-seen updates do
-- not touch this index.
CREATE INDEX IF NOT EXISTS idx_span_end ON span(end_at) WHERE open = 0;
CREATE UNIQUE INDEX IF NOT EXISTS idx_span_open ON span(device, family) WHERE open = 1;

-- What a lookup service said about an address, see docs/ip-quality. An address
-- stays here for as long as a record above has it, 180 days at most. Nothing
-- in these tables says who used it.
CREATE INDEX IF NOT EXISTS idx_span_ip ON span(ip) WHERE ip IS NOT NULL;

-- One row per answer. The columns are for sorting and for the rules. NULL and
-- '' mean that the answer did not say.
CREATE TABLE IF NOT EXISTS ip_lookup (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    ip BLOB NOT NULL,
    at INTEGER NOT NULL,
    source TEXT NOT NULL,
    score INTEGER,
    grade TEXT NOT NULL DEFAULT '',
    ip_type TEXT NOT NULL DEFAULT '',
    nature TEXT NOT NULL DEFAULT '',
    ai_score INTEGER,
    iso TEXT NOT NULL DEFAULT '',
    city TEXT NOT NULL DEFAULT '',
    vpn INTEGER, proxy INTEGER, residential_proxy INTEGER, tor INTEGER, relay INTEGER,
    hosting INTEGER, abuser INTEGER, mobile INTEGER, anycast INTEGER,
    abuse_reports INTEGER,
    level TEXT NOT NULL DEFAULT '',
    asn INTEGER,
    organization TEXT NOT NULL DEFAULT '',
    -- When the service last examined the address, 0 if it did not say.
    data_at INTEGER NOT NULL DEFAULT 0,
    raw INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_ip_lookup_ip ON ip_lookup(ip, at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_ip_lookup_at ON ip_lookup(at);
CREATE INDEX IF NOT EXISTS idx_ip_lookup_raw ON ip_lookup(raw);

-- The whole answer, compressed. The same answer is kept once, until the last
-- lookup that refers to it is gone.
CREATE TABLE IF NOT EXISTS ip_raw (
    id INTEGER PRIMARY KEY,
    hash BLOB NOT NULL UNIQUE,
    data BLOB NOT NULL
);

-- When an address last counted against the quota of the service.
CREATE TABLE IF NOT EXISTS ip_quota (
    ip BLOB PRIMARY KEY,
    at INTEGER NOT NULL
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_ip_quota_at ON ip_quota(at);
