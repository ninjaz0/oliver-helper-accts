-- Installed after the legacy grants-table rebuild and budget migration.
-- A draft exclusive card need not have a carrier in accounts.
CREATE TABLE IF NOT EXISTS account_deletions (
    account_id TEXT PRIMARY KEY,
    deleted_at INTEGER NOT NULL,
    actor TEXT NOT NULL,
    reason TEXT NOT NULL,
    impact_json TEXT NOT NULL,
    identity_hash TEXT NOT NULL,
    login_generation INTEGER NOT NULL,
    revoke_status TEXT NOT NULL CHECK(revoke_status IN ('skipped','unavailable','pending','retry','accepted','failed'))
);
CREATE INDEX IF NOT EXISTS idx_deletion_time ON account_deletions(deleted_at DESC,account_id);
CREATE INDEX IF NOT EXISTS idx_deletion_attention ON account_deletions(revoke_status) WHERE revoke_status IN ('retry','failed');
CREATE INDEX IF NOT EXISTS idx_audit_target_action ON audit_logs(target_id,action,at DESC);

-- Only unfinished jobs have a sealed payload. Keep the keyed fingerprint to
-- reject stale imports even after the credential itself has been erased.
CREATE TABLE IF NOT EXISTS token_revocations (
    id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL REFERENCES account_deletions(account_id),
    fingerprint TEXT NOT NULL UNIQUE CHECK(fingerprint<>''),
    enc_payload BLOB,
    state TEXT NOT NULL CHECK(state IN ('pending','retry','accepted','failed')),
    attempts INTEGER NOT NULL DEFAULT 0,
    next_attempt_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    CHECK((enc_payload IS NULL) = (state IN ('accepted','failed')))
);
CREATE INDEX IF NOT EXISTS idx_revocations_due ON token_revocations(next_attempt_at) WHERE enc_payload IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_revocation_account ON token_revocations(account_id);

CREATE TRIGGER IF NOT EXISTS account_deleted_readonly BEFORE UPDATE ON accounts
WHEN OLD.deleted_at<>0 BEGIN SELECT RAISE(IGNORE); END;
CREATE TRIGGER IF NOT EXISTS account_deleted_keep BEFORE DELETE ON accounts
WHEN OLD.deleted_at<>0 BEGIN SELECT RAISE(ABORT,'account_deleted'); END;
CREATE TRIGGER IF NOT EXISTS account_deleted_grant BEFORE INSERT ON grants
WHEN EXISTS(SELECT 1 FROM accounts WHERE id=NEW.account_id AND deleted_at<>0)
BEGIN SELECT RAISE(ABORT,'account_deleted'); END;
CREATE TRIGGER IF NOT EXISTS account_deleted_reopen BEFORE UPDATE OF status,account_id ON grants
WHEN NEW.status IN ('active','standby','returning') AND EXISTS(SELECT 1 FROM accounts WHERE id=NEW.account_id AND deleted_at<>0)
BEGIN SELECT RAISE(ABORT,'account_deleted'); END;
CREATE TRIGGER IF NOT EXISTS account_deleted_pool BEFORE INSERT ON pool_accounts
WHEN EXISTS(SELECT 1 FROM accounts WHERE id=NEW.account_id AND deleted_at<>0)
BEGIN SELECT RAISE(ABORT,'account_deleted'); END;
CREATE TRIGGER IF NOT EXISTS account_deleted_pool_change BEFORE UPDATE OF account_id ON pool_accounts
WHEN EXISTS(SELECT 1 FROM accounts WHERE id=NEW.account_id AND deleted_at<>0)
BEGIN SELECT RAISE(ABORT,'account_deleted'); END;
CREATE TRIGGER IF NOT EXISTS account_deleted_tenant BEFORE UPDATE OF current_account_id,single_account_id ON tenants
WHEN EXISTS(SELECT 1 FROM accounts WHERE id IN (NEW.current_account_id,NEW.single_account_id) AND deleted_at<>0)
BEGIN SELECT RAISE(ABORT,'account_deleted'); END;
CREATE TRIGGER IF NOT EXISTS account_deleted_binding BEFORE INSERT ON tenants
WHEN EXISTS(SELECT 1 FROM accounts WHERE id IN (NEW.current_account_id,NEW.single_account_id) AND deleted_at<>0)
BEGIN SELECT RAISE(ABORT,'account_deleted'); END;
CREATE TRIGGER IF NOT EXISTS account_deleted_budget BEFORE INSERT ON budget_rules
WHEN NEW.scope='account' AND EXISTS(SELECT 1 FROM accounts WHERE id=NEW.target_id AND deleted_at<>0)
BEGIN SELECT RAISE(ABORT,'account_deleted'); END;
CREATE TRIGGER IF NOT EXISTS account_deleted_budget_edit BEFORE UPDATE OF target_id,state,policy,next_policy,extra ON budget_rules
WHEN NEW.scope='account' AND EXISTS(SELECT 1 FROM accounts WHERE id=NEW.target_id AND deleted_at<>0)
BEGIN SELECT RAISE(ABORT,'account_deleted'); END;

CREATE TRIGGER IF NOT EXISTS account_revoking_insert BEFORE INSERT ON accounts
WHEN NEW.rt_fingerprint<>'' AND EXISTS(SELECT 1 FROM token_revocations WHERE fingerprint=NEW.rt_fingerprint)
BEGIN SELECT RAISE(ABORT,'login_revoked'); END;
CREATE TRIGGER IF NOT EXISTS account_revoking_update BEFORE UPDATE OF rt_fingerprint ON accounts
WHEN OLD.deleted_at=0 AND NEW.rt_fingerprint<>'' AND EXISTS(SELECT 1 FROM token_revocations WHERE fingerprint=NEW.rt_fingerprint)
BEGIN SELECT RAISE(ABORT,'login_revoked'); END;
CREATE TRIGGER IF NOT EXISTS exclusive_revoking_insert BEFORE INSERT ON exclusive_accounts
WHEN NEW.rt_fingerprint<>'' AND EXISTS(SELECT 1 FROM token_revocations WHERE fingerprint=NEW.rt_fingerprint)
BEGIN SELECT RAISE(ABORT,'login_revoked'); END;
CREATE TRIGGER IF NOT EXISTS exclusive_revoking_update BEFORE UPDATE OF rt_fingerprint ON exclusive_accounts
WHEN NEW.rt_fingerprint<>'' AND EXISTS(SELECT 1 FROM token_revocations WHERE fingerprint=NEW.rt_fingerprint)
BEGIN SELECT RAISE(ABORT,'login_revoked'); END;
