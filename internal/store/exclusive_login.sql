-- One sign-in of a computer to an exclusive card. The computer renews it, and
-- what is kept here is its backup: for the administrator, and to revoke it when
-- the service ends. No foreign keys: a sign-in must outlive its card and its
-- computer until it is revoked.
CREATE TABLE IF NOT EXISTS exclusive_logins (
    id TEXT PRIMARY KEY,
    card_id TEXT NOT NULL,
    device_id TEXT NOT NULL,
    tenant_id TEXT NOT NULL,
    -- Counts the renewals of this sign-in. The computer counts, except when the
    -- administrator renews for it.
    version INTEGER NOT NULL CHECK(version>0),
    state TEXT NOT NULL CHECK(state IN ('active','broken','ending','ended')),
    -- Sealed for this row. Present while active, and while waiting to be revoked.
    enc_tokens BLOB,
    rt_fingerprint TEXT NOT NULL DEFAULT '',
    -- As the computer reported them. They may be made up, so nothing else
    -- relies on them.
    chatgpt_account_id TEXT NOT NULL DEFAULT '',
    chatgpt_user_id TEXT NOT NULL DEFAULT '',
    plan_type TEXT NOT NULL DEFAULT '',
    at_expires_at INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    uploaded_at INTEGER NOT NULL,
    used_at INTEGER NOT NULL DEFAULT 0,
    -- When OpenAI stopped accepting it, see LoseDeviceLogin.
    lost_at INTEGER NOT NULL DEFAULT 0,
    ended_at INTEGER NOT NULL DEFAULT 0,
    end_reason TEXT NOT NULL DEFAULT '',
    -- Revocation: '' none needed, then pending, accepted or failed.
    revoke_status TEXT NOT NULL DEFAULT '' CHECK(revoke_status IN ('','pending','accepted','failed')),
    revoke_attempts INTEGER NOT NULL DEFAULT 0,
    next_attempt_at INTEGER NOT NULL DEFAULT 0,
    CHECK(state<>'active' OR enc_tokens IS NOT NULL),
    CHECK((state='ending') = (revoke_status='pending'))
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_exclusive_logins_open ON exclusive_logins(card_id,device_id) WHERE state IN ('active','broken');
CREATE UNIQUE INDEX IF NOT EXISTS idx_exclusive_logins_rt ON exclusive_logins(rt_fingerprint) WHERE rt_fingerprint<>'' AND state IN ('active','ending');
CREATE INDEX IF NOT EXISTS idx_exclusive_logins_device ON exclusive_logins(device_id,state);
CREATE INDEX IF NOT EXISTS idx_exclusive_logins_revoke ON exclusive_logins(next_attempt_at) WHERE state='ending';

-- A sign-in that a computer has begun. Its result only counts while the card is
-- still in the same turn: a later one worked or was corrected meanwhile.
CREATE TABLE IF NOT EXISTS exclusive_signins (
    flow TEXT PRIMARY KEY,
    card_id TEXT NOT NULL,
    device_id TEXT NOT NULL,
    turn INTEGER NOT NULL,
    began_at INTEGER NOT NULL
);
