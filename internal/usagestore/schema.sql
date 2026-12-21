-- Server-side usage ledger (data/usage.db). Fully separate from accts.db:
-- zero foreign keys, zero cross-database ATTACH, zero PII columns.

CREATE TABLE IF NOT EXISTS meta (
    k TEXT PRIMARY KEY,
    v BLOB NOT NULL
) STRICT;

-- Raw accepted events, retained 90 days (accept window is 45 days).
CREATE TABLE IF NOT EXISTS usage_event (
    tenant_id        TEXT    NOT NULL,
    eid              BLOB    NOT NULL CHECK (length(eid) = 32),
    device_id        TEXT    NOT NULL,
    account_id       TEXT    NOT NULL,
    grant_id         TEXT    NOT NULL,
    logged_ms        INTEGER NOT NULL CHECK (logged_ms > 0),
    hour_utc         INTEGER NOT NULL,
    received_ms      INTEGER NOT NULL,
    model            TEXT    NOT NULL,
    service_tier     TEXT    NOT NULL DEFAULT '',
    source           INTEGER NOT NULL CHECK (source IN (1, 2)),
    quality          INTEGER NOT NULL CHECK (quality IN (1, 2)),
    semantics        INTEGER NOT NULL CHECK (semantics = 1),
    key_version      INTEGER NOT NULL CHECK (key_version >= 1),
    inp              INTEGER NOT NULL CHECK (inp BETWEEN 0 AND 100000000),
    cached           INTEGER NOT NULL CHECK (cached >= 0 AND cached <= inp),
    cache_write      INTEGER NOT NULL CHECK (cache_write >= 0 AND cached + cache_write <= inp),
    outp             INTEGER NOT NULL CHECK (outp BETWEEN 0 AND 100000000),
    reasoning        INTEGER NOT NULL CHECK (reasoning >= 0 AND reasoning <= outp),
    reported         INTEGER NOT NULL CHECK (reported = inp + outp AND reported > 0),
    device_conflict  INTEGER NOT NULL DEFAULT 0 CHECK (device_conflict IN (0, 1)),
    payload_conflict INTEGER NOT NULL DEFAULT 0 CHECK (payload_conflict IN (0, 1)),
    xdev_dup_count   INTEGER NOT NULL DEFAULT 0 CHECK (xdev_dup_count >= 0),
    PRIMARY KEY (tenant_id, eid)
) STRICT;
CREATE INDEX IF NOT EXISTS idx_ue_age ON usage_event (logged_ms);
CREATE INDEX IF NOT EXISTS idx_ue_tenant_time ON usage_event (tenant_id, logged_ms);

-- UTC hour buckets, retained 13 months. Regular ROWID table + UNIQUE.
CREATE TABLE IF NOT EXISTS usage_hourly (
    tenant_id   TEXT    NOT NULL,
    hour_utc    INTEGER NOT NULL,
    account_id  TEXT    NOT NULL,
    device_id   TEXT    NOT NULL,
    model       TEXT    NOT NULL,
    quality     INTEGER NOT NULL CHECK (quality IN (1, 2)),
    event_count INTEGER NOT NULL DEFAULT 0,
    inp         INTEGER NOT NULL DEFAULT 0,
    cached      INTEGER NOT NULL DEFAULT 0,
    cache_write INTEGER NOT NULL DEFAULT 0,
    outp        INTEGER NOT NULL DEFAULT 0,
    reasoning   INTEGER NOT NULL DEFAULT 0,
    CHECK (event_count >= 0 AND inp >= 0 AND cached >= 0 AND cache_write >= 0 AND outp >= 0 AND reasoning >= 0),
    UNIQUE (tenant_id, hour_utc, account_id, device_id, model, quality)
) STRICT;
CREATE INDEX IF NOT EXISTS idx_uh_account_time ON usage_hourly (account_id, hour_utc);
CREATE INDEX IF NOT EXISTS idx_uh_time ON usage_hourly (hour_utc);

-- Hour buckets older than 13 months, compacted into platform-timezone local days.
CREATE TABLE IF NOT EXISTS usage_day_archive (
    tenant_id   TEXT    NOT NULL,
    local_date  TEXT    NOT NULL,
    timezone    TEXT    NOT NULL,
    account_id  TEXT    NOT NULL,
    device_id   TEXT    NOT NULL,
    model       TEXT    NOT NULL,
    quality     INTEGER NOT NULL CHECK (quality IN (1, 2)),
    event_count INTEGER NOT NULL DEFAULT 0,
    inp         INTEGER NOT NULL DEFAULT 0,
    cached      INTEGER NOT NULL DEFAULT 0,
    cache_write INTEGER NOT NULL DEFAULT 0,
    outp        INTEGER NOT NULL DEFAULT 0,
    reasoning   INTEGER NOT NULL DEFAULT 0,
    CHECK (event_count >= 0 AND inp >= 0 AND cached >= 0 AND cache_write >= 0 AND outp >= 0 AND reasoning >= 0),
    UNIQUE (tenant_id, local_date, timezone, account_id, device_id, model, quality)
) STRICT;
CREATE INDEX IF NOT EXISTS idx_uda_account_date ON usage_day_archive (account_id, local_date);

CREATE TABLE IF NOT EXISTS usage_device_status (
    device_id           TEXT    PRIMARY KEY,
    tenant_id           TEXT    NOT NULL,
    collection_state    TEXT    NOT NULL,
    collector_version   TEXT    NOT NULL DEFAULT '',
    last_sync_at        INTEGER NOT NULL DEFAULT 0,
    covered_seconds_24h INTEGER NOT NULL DEFAULT 0,
    gap_not_managed_min INTEGER NOT NULL DEFAULT 0,
    gap_agent_down_min  INTEGER NOT NULL DEFAULT 0,
    oversize_lines      INTEGER NOT NULL DEFAULT 0,
    unknown_format      INTEGER NOT NULL DEFAULT 0,
    dropped_outbox      INTEGER NOT NULL DEFAULT 0,
    updated_at          INTEGER NOT NULL
) STRICT;

-- Latest upstream quota percentage snapshot per account per UTC hour.
-- NULL means the window was absent; 0.0 means an explicit 0%.
CREATE TABLE IF NOT EXISTS account_quota_hourly (
    account_id               TEXT    NOT NULL,
    hour_utc                 INTEGER NOT NULL,
    sampled_at               INTEGER NOT NULL,
    primary_percent          REAL,
    primary_window_seconds   INTEGER,
    primary_reset_at         INTEGER,
    secondary_percent        REAL,
    secondary_window_seconds INTEGER,
    secondary_reset_at       INTEGER,
    PRIMARY KEY (account_id, hour_utc)
) STRICT;

CREATE TABLE IF NOT EXISTS grant_activity_log (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    grant_id   TEXT    NOT NULL,
    tenant_id  TEXT    NOT NULL,
    device_id  TEXT    NOT NULL,
    account_id TEXT    NOT NULL,
    action     TEXT    NOT NULL,
    at_ms      INTEGER NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS idx_gal_grant_time ON grant_activity_log (grant_id, at_ms);

CREATE TABLE IF NOT EXISTS tenant_erasure_tombstones (
    tenant_id        TEXT    PRIMARY KEY,
    erased_before_ms INTEGER NOT NULL,
    status           TEXT    NOT NULL CHECK (status IN ('pending', 'done')),
    updated_at       INTEGER NOT NULL
) STRICT;
