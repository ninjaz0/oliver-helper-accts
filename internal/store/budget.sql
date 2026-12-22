-- Rules survive removing and re-adding members: the stable key is the
-- customer and allocation, never a grant, credential or device.
CREATE TABLE IF NOT EXISTS budget_rules (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    scope TEXT NOT NULL CHECK(scope IN ('pool','account')),
    target_id TEXT NOT NULL,
    state TEXT NOT NULL CHECK(state IN ('off','observe','enforce')),
    version INTEGER NOT NULL,
    policy TEXT NOT NULL,
    next_policy TEXT NOT NULL DEFAULT '',
    start_ms INTEGER NOT NULL,
    end_at INTEGER NOT NULL,
    extra INTEGER NOT NULL DEFAULT 0,
    calibration TEXT NOT NULL DEFAULT '',
    cap INTEGER NOT NULL CHECK(cap>=0),
    spent INTEGER NOT NULL DEFAULT 0 CHECK(spent>=0),
    checked_at INTEGER NOT NULL DEFAULT 0,
    generation TEXT NOT NULL DEFAULT '',
    revision INTEGER NOT NULL DEFAULT 0,
    uncertain INTEGER NOT NULL DEFAULT 0,
    frozen INTEGER NOT NULL DEFAULT 0,
    enforced INTEGER NOT NULL DEFAULT 0,
    exhaustion_seq INTEGER NOT NULL DEFAULT 0,
    exhaustion_latched INTEGER NOT NULL DEFAULT 0,
    UNIQUE(tenant_id,scope,target_id)
);
CREATE TABLE IF NOT EXISTS budget_calibration (
    singleton INTEGER PRIMARY KEY CHECK(singleton=1),
    account_ids TEXT NOT NULL, published TEXT NOT NULL
);
-- Independent of the live grant FK cascade. A late report is charged to the
-- original allocation, including when an upstream account has been retired.
CREATE TABLE IF NOT EXISTS budget_coverage (
    id INTEGER PRIMARY KEY,
    grant_id TEXT NOT NULL, tenant_id TEXT NOT NULL, device_id TEXT NOT NULL,
    account_id TEXT NOT NULL, pool_id TEXT NOT NULL, starts_at INTEGER NOT NULL,
    ends_at INTEGER NOT NULL, from_ms INTEGER NOT NULL, to_ms INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_budget_open ON budget_coverage(grant_id) WHERE to_ms=0;
CREATE INDEX IF NOT EXISTS idx_budget_history ON budget_coverage(device_id,grant_id);
CREATE TRIGGER IF NOT EXISTS budget_close AFTER UPDATE OF status ON grants
WHEN OLD.kind='share' AND OLD.status='active' AND NEW.status<>'active'
BEGIN
    UPDATE budget_coverage SET to_ms=MAX(from_ms,CAST(unixepoch('subsec')*1000 AS INTEGER)),
        ends_at=NEW.ends_at WHERE grant_id=OLD.id AND to_ms=0;
END;
CREATE TRIGGER IF NOT EXISTS budget_delete BEFORE DELETE ON grants WHEN OLD.kind='share'
BEGIN
    UPDATE budget_coverage SET to_ms=MAX(from_ms,CAST(unixepoch('subsec')*1000 AS INTEGER))
        WHERE grant_id=OLD.id AND to_ms=0;
END;
CREATE TABLE IF NOT EXISTS budget_devices (
    device_id TEXT PRIMARY KEY REFERENCES devices(id) ON DELETE CASCADE,
    capable INTEGER NOT NULL DEFAULT 0,
    first_at INTEGER NOT NULL DEFAULT 0,
    reported_at INTEGER NOT NULL DEFAULT 0,
    healthy_at INTEGER NOT NULL DEFAULT 0,
    health TEXT NOT NULL DEFAULT ''
);
-- A successful collection interval earns the next grant a bounded startup
-- window. A reconnect or repeated failed activations cannot extend the window.
CREATE TRIGGER IF NOT EXISTS budget_verified_close AFTER UPDATE OF status ON grants
WHEN OLD.kind='share' AND OLD.status='active' AND NEW.status<>'active'
BEGIN
    UPDATE budget_devices SET first_at=0, healthy_at=0
        WHERE device_id=OLD.device_id AND first_at>0 AND healthy_at>=first_at;
END;
CREATE TABLE IF NOT EXISTS budget_cleanup (
    id TEXT PRIMARY KEY, device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    grant_id TEXT NOT NULL UNIQUE, seq INTEGER NOT NULL, reason TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending', created_at INTEGER NOT NULL, confirmed_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_budget_cleanup ON budget_cleanup(device_id,status);

-- Consent to resume belongs to the exact device that received the wait wipe.
-- Exhaustion invalidates it even if a top-up arrives before the next poll.
CREATE TABLE IF NOT EXISTS budget_resumes (
    device_id TEXT PRIMARY KEY REFERENCES devices(id) ON DELETE CASCADE,
    rule_id TEXT NOT NULL REFERENCES budget_rules(id) ON DELETE CASCADE,
    cleanup_id TEXT NOT NULL REFERENCES budget_cleanup(id) ON DELETE CASCADE,
    start_ms INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_budget_resume_rule ON budget_resumes(rule_id);
CREATE TRIGGER IF NOT EXISTS budget_resume_cancel AFTER UPDATE ON budget_rules
WHEN NEW.state<>'enforce' OR NEW.frozen<>0 OR NEW.spent>=NEW.cap OR NEW.start_ms<>OLD.start_ms
BEGIN
    DELETE FROM budget_resumes WHERE rule_id=NEW.id;
END;
CREATE TRIGGER IF NOT EXISTS budget_resume_conflict AFTER UPDATE OF status ON budget_cleanup
WHEN NEW.status='conflict'
BEGIN
    DELETE FROM budget_resumes WHERE device_id=NEW.device_id AND cleanup_id=NEW.id;
END;

-- One cache for public weekly amounts, with immutable, versioned price tables.
CREATE TABLE IF NOT EXISTS budget_radar (
    singleton INTEGER PRIMARY KEY CHECK(singleton=1), snapshot TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS budget_prices (
    version INTEGER PRIMARY KEY, book TEXT NOT NULL
);

-- Only a known balance can re-arm an exhaustion notification. In particular
-- an incomplete ledger total may transiently read as zero. A zero limit is
-- an administrative pause. Sequence numbers survive calendar rollover.
CREATE TRIGGER IF NOT EXISTS budget_exhaustion
AFTER UPDATE OF cap,spent,checked_at,uncertain,frozen,start_ms,state ON budget_rules
WHEN NEW.start_ms<>OLD.start_ms OR
     (NEW.state<>'off' AND NEW.cap>0 AND NEW.checked_at>0 AND NEW.uncertain=0 AND NEW.frozen=0
      AND (NEW.end_at=0 OR NEW.checked_at<NEW.end_at)
      AND (NEW.spent>=NEW.cap)<>OLD.exhaustion_latched)
BEGIN
    UPDATE budget_rules SET
        exhaustion_latched=CASE WHEN NEW.start_ms<>OLD.start_ms THEN 0 ELSE NEW.spent>=NEW.cap END,
        exhaustion_seq=exhaustion_seq+(NEW.start_ms=OLD.start_ms AND NEW.spent>=NEW.cap)
    WHERE id=NEW.id;
END;
