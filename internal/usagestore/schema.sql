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
    status_reported_at INTEGER NOT NULL DEFAULT 0,
    last_sync_at        INTEGER NOT NULL DEFAULT 0,
    covered_seconds_24h INTEGER NOT NULL DEFAULT 0,
    gap_not_managed_min INTEGER NOT NULL DEFAULT 0,
    gap_agent_down_min  INTEGER NOT NULL DEFAULT 0,
    oversize_lines      INTEGER NOT NULL DEFAULT 0,
    unknown_format      INTEGER NOT NULL DEFAULT 0,
    dropped_outbox      INTEGER NOT NULL DEFAULT 0,
    updated_at          INTEGER NOT NULL
) STRICT;

CREATE TABLE IF NOT EXISTS usage_device_gaps (
    device_id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL,
    reason TEXT NOT NULL, previous_account INTEGER NOT NULL, unconfirmed_time INTEGER NOT NULL,
    clock INTEGER NOT NULL, format INTEGER NOT NULL,
    unconfirmed_homes INTEGER NOT NULL, pending_upload INTEGER NOT NULL,
    reported_at INTEGER NOT NULL
) STRICT;
CREATE TRIGGER IF NOT EXISTS usage_gaps_cleanup AFTER DELETE ON usage_device_status
BEGIN
    DELETE FROM usage_device_gaps WHERE device_id=OLD.device_id;
END;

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

-- How much was left of the limits of an account, for the chart in the console.
-- One row for as long as the readings say the same, see quota_history.go. An
-- earlier server does not mind this table, so user_version stays.
CREATE TABLE IF NOT EXISTS quota_history (
    account_id     TEXT    NOT NULL,
    window_seconds INTEGER NOT NULL,
    from_at        INTEGER NOT NULL,
    to_at          INTEGER NOT NULL,
    remaining      REAL    NOT NULL,
    reset_at       INTEGER NOT NULL,
    tenant_id      TEXT    NOT NULL,
    PRIMARY KEY (account_id, window_seconds, from_at)
) STRICT, WITHOUT ROWID;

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

-- A grant's historical attribution is captured alongside the first accepted
-- event. Existing report rows without this evidence are deliberately uncharged.
CREATE TABLE IF NOT EXISTS budget_attribution (
    tenant_id TEXT NOT NULL,
    eid BLOB NOT NULL,
    kind TEXT NOT NULL,
    pool_id TEXT NOT NULL,
    eligible INTEGER NOT NULL CHECK (eligible IN (0,1)),
    PRIMARY KEY (tenant_id, eid)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_ue_account_time ON usage_event (account_id, logged_ms);

CREATE TABLE IF NOT EXISTS budget_revision (
    tenant_id TEXT PRIMARY KEY,
    revision INTEGER NOT NULL CHECK (revision >= 1)
) STRICT;

-- Preserve sub-hour start times of one-off packs when compacting the 90-day
-- raw ledger. No event, device or grant identifier survives compaction.
CREATE TABLE IF NOT EXISTS budget_boundary (
    tenant_id TEXT NOT NULL,
    at_ms INTEGER NOT NULL,
    PRIMARY KEY (tenant_id, at_ms)
) STRICT;
CREATE TABLE IF NOT EXISTS budget_rollup (
    tenant_id TEXT NOT NULL,
    account_id TEXT NOT NULL,
    pool_id TEXT NOT NULL,
    start_ms INTEGER NOT NULL,
    model TEXT NOT NULL,
    service_tier TEXT NOT NULL,
    first_ms INTEGER NOT NULL,
    last_ms INTEGER NOT NULL,
    net INTEGER NOT NULL,
    cached INTEGER NOT NULL,
    written INTEGER NOT NULL,
    outp INTEGER NOT NULL,
    PRIMARY KEY (tenant_id, start_ms, account_id, pool_id, model, service_tier)
) STRICT;

-- Use the same mapping for a first insert and for splitting a bucket when
-- an allocation starts mid-hour. An erasure creates a permanent split too.
CREATE VIEW IF NOT EXISTS budget_source AS
SELECT e.tenant_id, e.eid, e.account_id, a.pool_id, e.model, e.service_tier, e.logged_ms,
       max(e.hour_utc * 1000, coalesce(t.erased_before_ms+1,0),
           coalesce((SELECT max(at_ms) FROM budget_boundary
                     WHERE tenant_id=e.tenant_id AND at_ms<=e.logged_ms),0)) AS start_ms,
       e.inp-e.cached-e.cache_write AS net, e.cached, e.cache_write AS written, e.outp
  FROM usage_event e JOIN budget_attribution a USING (tenant_id,eid)
  LEFT JOIN tenant_erasure_tombstones t USING (tenant_id)
 WHERE a.eligible=1 AND e.logged_ms>coalesce(t.erased_before_ms,0);

-- One credit per newly accepted event, committed with the raw ledger and
-- revision. Duplicates never insert a second attribution.
CREATE TRIGGER IF NOT EXISTS budget_credit AFTER INSERT ON budget_attribution
WHEN NEW.eligible=1
BEGIN
    INSERT INTO budget_rollup(tenant_id,account_id,pool_id,start_ms,model,service_tier,
                                first_ms,last_ms,net,cached,written,outp)
    SELECT tenant_id,account_id,pool_id,start_ms,model,service_tier,
           logged_ms,logged_ms,net,cached,written,outp
      FROM budget_source WHERE tenant_id=NEW.tenant_id AND eid=NEW.eid
    ON CONFLICT DO UPDATE SET
      first_ms=min(first_ms,excluded.first_ms), last_ms=max(last_ms,excluded.last_ms),
      net=net+excluded.net, cached=cached+excluded.cached,
      written=written+excluded.written, outp=outp+excluded.outp;
END;

CREATE TRIGGER IF NOT EXISTS budget_retire AFTER DELETE ON usage_event
BEGIN
    DELETE FROM budget_attribution WHERE tenant_id=OLD.tenant_id AND eid=OLD.eid;
END;

-- Retain the numerical samples used to validate a Plus reference no longer
-- than the matching raw ledger. The existing hourly report remains unchanged.
CREATE TABLE IF NOT EXISTS budget_probe (
    account_id TEXT NOT NULL,
    sampled_at INTEGER NOT NULL,
    plan TEXT NOT NULL,
    extra INTEGER NOT NULL,
    primary_percent REAL,
    primary_window_seconds INTEGER,
    primary_reset_at INTEGER,
    secondary_percent REAL,
    secondary_window_seconds INTEGER,
    secondary_reset_at INTEGER
) STRICT;
CREATE INDEX IF NOT EXISTS idx_bp_account_time ON budget_probe(account_id,sampled_at);
CREATE INDEX IF NOT EXISTS idx_bp_time ON budget_probe(sampled_at);

-- Never match the upstream account's aggregate against an incomplete ledger
-- after one participant has been erased. This marker has no tenant identity.
CREATE TABLE IF NOT EXISTS budget_probe_floor (
    account_id TEXT PRIMARY KEY,
    through_ms INTEGER NOT NULL
) STRICT;

CREATE TABLE IF NOT EXISTS budget_coverage (
    tenant_id TEXT NOT NULL,
    device_id TEXT NOT NULL,
    at_ms INTEGER NOT NULL,
    healthy INTEGER NOT NULL,
    gap_managed INTEGER NOT NULL,
    gap_agent INTEGER NOT NULL,
    UNIQUE (tenant_id,device_id,at_ms)
) STRICT;
CREATE INDEX IF NOT EXISTS idx_bc_time ON budget_coverage(at_ms);

CREATE TABLE IF NOT EXISTS usage_gap_day (
    day INTEGER NOT NULL, device_id TEXT NOT NULL, tenant_id TEXT NOT NULL,
    start_ms INTEGER NOT NULL, matched INTEGER NOT NULL, matched_tokens INTEGER NOT NULL,
    previous_account INTEGER NOT NULL, previous_tokens INTEGER NOT NULL,
    other INTEGER NOT NULL, other_tokens INTEGER NOT NULL,
    unconfirmed_time INTEGER NOT NULL, unconfirmed_tokens INTEGER NOT NULL,
    PRIMARY KEY(day,device_id)
) STRICT;
CREATE INDEX IF NOT EXISTS gap_day_owner ON usage_gap_day(tenant_id,device_id);
CREATE TRIGGER IF NOT EXISTS usage_gap_day_cleanup AFTER DELETE ON usage_device_status
BEGIN
    DELETE FROM usage_gap_day WHERE tenant_id=OLD.tenant_id AND device_id=OLD.device_id;
END;
CREATE TRIGGER IF NOT EXISTS usage_gap_day_erase AFTER INSERT ON tenant_erasure_tombstones
BEGIN
    DELETE FROM usage_gap_day WHERE tenant_id=NEW.tenant_id AND start_ms<=NEW.erased_before_ms;
END;
CREATE TRIGGER IF NOT EXISTS usage_gap_day_reerase AFTER UPDATE OF erased_before_ms ON tenant_erasure_tombstones
BEGIN
    DELETE FROM usage_gap_day WHERE tenant_id=NEW.tenant_id AND start_ms<=NEW.erased_before_ms;
END;
