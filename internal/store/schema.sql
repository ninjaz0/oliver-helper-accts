CREATE TABLE IF NOT EXISTS meta (
    key TEXT PRIMARY KEY,
    value BLOB NOT NULL
);

CREATE TABLE IF NOT EXISTS tenants (
    id TEXT PRIMARY KEY,
    name TEXT UNIQUE NOT NULL,
    username TEXT NOT NULL DEFAULT '',
    password_hash TEXT NOT NULL DEFAULT '',
    key_version INTEGER NOT NULL DEFAULT 1,
    status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','suspended')),
    plan_name TEXT NOT NULL DEFAULT 'Standard',
    max_devices INTEGER NOT NULL DEFAULT 10 CHECK(max_devices >= 1),
    max_shared_grants INTEGER NOT NULL DEFAULT 10 CHECK(max_shared_grants >= 0),
    max_leases INTEGER NOT NULL DEFAULT 2 CHECK(max_leases >= 0),
    user_kind TEXT NOT NULL DEFAULT 'pool' CHECK(user_kind IN ('exclusive','pool')),
    exclusive_auto_switch INTEGER NOT NULL DEFAULT 0,
    exclusive_auto_chosen INTEGER NOT NULL DEFAULT 0,
    access_mode TEXT NOT NULL DEFAULT 'pool_free' CHECK(access_mode IN ('single','pool_free','pool_managed')),
    single_account_id TEXT NOT NULL DEFAULT '',
    current_account_id TEXT NOT NULL DEFAULT '',
    swap_policy TEXT NOT NULL DEFAULT 'manual' CHECK(swap_policy IN ('manual','auto')),
    swap_auto_triggers TEXT NOT NULL DEFAULT 'banned,auth_invalid,downgraded',
    swap_silent_auto INTEGER NOT NULL DEFAULT 0,
    swap_daily_limit INTEGER NOT NULL DEFAULT 3,
    -- 1 = this user may also sign in to the web Admin Console (platform role).
    -- Never grants anything to desktop devices.
    is_admin INTEGER NOT NULL DEFAULT 0,
    -- Set once at registration. invited_by is empty for official codes.
    invited_by TEXT NOT NULL DEFAULT '',
    invite_code TEXT NOT NULL DEFAULT '',
    price_group TEXT NOT NULL DEFAULT '',
    -- 0, or until when the current password is a temporary one.
    temp_password_until INTEGER NOT NULL DEFAULT 0,
    -- Two-step codes of administrators.
    enc_totp BLOB,
    totp_ready INTEGER NOT NULL DEFAULT 0,
    totp_last INTEGER NOT NULL DEFAULT 0,
    -- 1 for an insider: gets releases of the desktop client before the others,
    -- and signs in to exclusive cards on their computer while that is tried.
    insider INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_tenants_price_group ON tenants(price_group) WHERE price_group<>'';
CREATE INDEX IF NOT EXISTS idx_tenants_invited ON tenants(invited_by) WHERE invited_by<>'';
CREATE UNIQUE INDEX IF NOT EXISTS idx_tenants_username ON tenants(username) WHERE username <> '';

CREATE TABLE IF NOT EXISTS pools (
    version INTEGER NOT NULL DEFAULT 1,
    id TEXT PRIMARY KEY,
    name TEXT UNIQUE NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    show_active_users INTEGER NOT NULL DEFAULT 1,
    created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS tenant_pools (
    tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    pool_id TEXT NOT NULL REFERENCES pools(id) ON DELETE CASCADE,
    -- Per tenant x pool entitlement end (unix seconds); 0 = permanent.
    -- Expired rows are kept so they can be renewed by editing the date.
    expires_at INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (tenant_id, pool_id)
);

CREATE TABLE IF NOT EXISTS accounts (
    deleted_at INTEGER NOT NULL DEFAULT 0,
    exclusive_id TEXT REFERENCES exclusive_accounts(id) CHECK(exclusive_id IS NULL OR exclusive_id=id),
    id TEXT PRIMARY KEY,
    label TEXT NOT NULL,
    email TEXT NOT NULL DEFAULT '',
    chatgpt_account_id TEXT NOT NULL DEFAULT '',
    chatgpt_user_id TEXT NOT NULL DEFAULT '',
    org_id TEXT NOT NULL DEFAULT '',
    plan_type TEXT NOT NULL DEFAULT '',
    dispatch_mode TEXT NOT NULL DEFAULT 'share' CHECK(dispatch_mode IN ('share','lease')),
    mode TEXT NOT NULL DEFAULT 'idle' CHECK(mode IN ('idle','shared','leased','needs_relogin','lease_lost')),
    refresh_owner TEXT NOT NULL DEFAULT 'server',
    generation INTEGER NOT NULL DEFAULT 1,
    proxy_url TEXT NOT NULL DEFAULT '',
    has_refresh_token INTEGER NOT NULL DEFAULT 0,
    rt_fingerprint TEXT NOT NULL DEFAULT '',
    max_shared INTEGER NOT NULL DEFAULT 5 CHECK(max_shared BETWEEN 1 AND 1000),
    at_expires_at INTEGER NOT NULL DEFAULT 0,
    last_refresh_at INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    quota_json TEXT NOT NULL DEFAULT '',
    quota_updated_at INTEGER NOT NULL DEFAULT 0,
    health_status TEXT NOT NULL DEFAULT 'healthy' CHECK(health_status IN ('healthy','rate_limited','downgraded','banned','auth_invalid','probe_error')),
    health_code TEXT NOT NULL DEFAULT '',
    health_reason TEXT NOT NULL DEFAULT '',
    health_probe_level TEXT NOT NULL DEFAULT '',
    health_checked_at INTEGER NOT NULL DEFAULT 0,
    rate_limit_reset_at INTEGER NOT NULL DEFAULT 0,
    consec_403_count INTEGER NOT NULL DEFAULT 0,
    consec_403_window_at INTEGER NOT NULL DEFAULT 0,
    consec_401_count INTEGER NOT NULL DEFAULT 0,
    expected_plan_type TEXT NOT NULL DEFAULT '',
    enc_tokens BLOB NOT NULL,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_accounts_rt_fingerprint ON accounts(rt_fingerprint) WHERE rt_fingerprint <> '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_accounts_upstream_identity ON accounts(chatgpt_account_id, chatgpt_user_id)
    WHERE chatgpt_account_id <> '' AND chatgpt_user_id <> '';

CREATE TABLE IF NOT EXISTS pool_accounts (
    pool_id TEXT NOT NULL REFERENCES pools(id) ON DELETE CASCADE,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    PRIMARY KEY (pool_id, account_id)
);

CREATE TABLE IF NOT EXISTS devices (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    os TEXT NOT NULL DEFAULT '',
    arch TEXT NOT NULL DEFAULT '',
    hostname TEXT NOT NULL DEFAULT '',
    app_info_json TEXT NOT NULL DEFAULT '{}',
    -- Unused since 0.7.0, with revoked_certs and enrollment_codes: the command
    -- line client had certificates, and a protocol of its own.
    cert_fingerprint TEXT UNIQUE,
    cert_issued_at INTEGER NOT NULL DEFAULT 0,
    cert_expires_at INTEGER NOT NULL DEFAULT 0,
    token_hash TEXT UNIQUE,
    grant_seq INTEGER NOT NULL DEFAULT 0,
    protocol_version INTEGER NOT NULL DEFAULT 1, -- unused as well
    device_seq INTEGER NOT NULL DEFAULT 0,
    dispatch_enabled INTEGER NOT NULL DEFAULT 1,
    -- The deleted card whose removal stopped this computer. It goes on with the
    -- card that takes its place, unless its user has stopped it as well.
    resume_card_id TEXT NOT NULL DEFAULT '',
    excluded_account_id TEXT NOT NULL DEFAULT '',
    -- The exclusive card this computer uses; '' until one is first delivered.
    exclusive_current_id TEXT NOT NULL DEFAULT '',
    exclusive_switch_reason TEXT NOT NULL DEFAULT '',
    exclusive_switch_at INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','revoked')),
    last_seen_at INTEGER NOT NULL DEFAULT 0,
    last_client_seen_at INTEGER NOT NULL DEFAULT 0,
    client_local_state TEXT NOT NULL DEFAULT '',
    -- 1 when its client can sign in to exclusive cards by itself.
    client_login INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_devices_tenant ON devices(tenant_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_devices_token_hash ON devices(token_hash) WHERE token_hash IS NOT NULL;

CREATE TABLE IF NOT EXISTS revoked_certs (
    fingerprint TEXT PRIMARY KEY,
    device_id TEXT NOT NULL,
    tenant_id TEXT NOT NULL,
    reason TEXT NOT NULL DEFAULT '',
    revoked_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS enrollment_codes (
    code_hash TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    label TEXT NOT NULL DEFAULT '',
    expires_at INTEGER NOT NULL,
    created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS grants (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK(kind IN ('share','lease')),
    status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','standby','returning','revoked','expired') AND (status <> 'standby' OR kind = 'share')),
    starts_at INTEGER NOT NULL,
    ends_at INTEGER NOT NULL,
    last_ack_generation INTEGER NOT NULL DEFAULT 0,
    last_ack_at INTEGER NOT NULL DEFAULT 0,
    return_uploaded_gen INTEGER NOT NULL DEFAULT 0,
    last_push_at INTEGER NOT NULL DEFAULT 0,
    return_outcome TEXT NOT NULL DEFAULT '',
    final_generation INTEGER NOT NULL DEFAULT 0,
    closed_at INTEGER NOT NULL DEFAULT 0,
    late_returned_at INTEGER NOT NULL DEFAULT 0,
    -- 1 when the grant is bound by the tenant's pool entitlement (reclaimed once no valid pool covers it).
    via_pool INTEGER NOT NULL DEFAULT 0,
    -- 1 when ends_at tracks the covering pools' expiry (0 = permanent while a permanent pool covers it).
    follow_pool_expiry INTEGER NOT NULL DEFAULT 0,
    -- 1 for a share that has its account to itself (单设备租用).
    rental INTEGER NOT NULL DEFAULT 0,
    -- The computer's own sign-in to an exclusive card that this delivers.
    login_id TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_grants_account_status ON grants(account_id, status);
CREATE INDEX IF NOT EXISTS idx_grants_device_status ON grants(device_id, status);
CREATE INDEX IF NOT EXISTS idx_grants_ends_at ON grants(ends_at);
CREATE UNIQUE INDEX IF NOT EXISTS idx_grants_device_active ON grants(device_id) WHERE status IN ('active','returning');
CREATE UNIQUE INDEX IF NOT EXISTS idx_grants_device_account_open ON grants(device_id, account_id) WHERE status IN ('active','standby','returning');
CREATE UNIQUE INDEX IF NOT EXISTS idx_grants_account_lease_active ON grants(account_id) WHERE kind='lease' AND status IN ('active','returning');
CREATE UNIQUE INDEX IF NOT EXISTS idx_grants_rental ON grants(account_id) WHERE rental=1 AND status IN ('active','standby','returning');

CREATE TABLE IF NOT EXISTS token_events (
    id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    generation INTEGER NOT NULL DEFAULT 0,
    source TEXT NOT NULL,
    kind TEXT NOT NULL,
    detail TEXT NOT NULL DEFAULT '',
    at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_token_events_at ON token_events(at DESC);
CREATE INDEX IF NOT EXISTS idx_token_events_account ON token_events(account_id, at DESC);

CREATE TABLE IF NOT EXISTS audit_logs (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL DEFAULT '',
    actor TEXT NOT NULL,
    action TEXT NOT NULL,
    target_type TEXT NOT NULL DEFAULT '',
    target_id TEXT NOT NULL DEFAULT '',
    detail TEXT NOT NULL DEFAULT '',
    at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_audit_logs_at ON audit_logs(at DESC);
CREATE INDEX IF NOT EXISTS idx_audit_logs_tenant ON audit_logs(tenant_id, at DESC);

CREATE TABLE IF NOT EXISTS sessions (
    token_hash TEXT PRIMARY KEY,
    role TEXT NOT NULL CHECK(role IN ('platform','tenant')),
    tenant_id TEXT NOT NULL DEFAULT '',
    expires_at INTEGER NOT NULL,
    created_at INTEGER NOT NULL DEFAULT 0,
    seen_at INTEGER NOT NULL DEFAULT 0,
    -- When the second factor was last proved; needed for changes to money.
    verified_at INTEGER NOT NULL DEFAULT 0,
    ip TEXT NOT NULL DEFAULT '',
    agent TEXT NOT NULL DEFAULT '',
    restricted TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_sessions_expires ON sessions(expires_at);

CREATE TABLE IF NOT EXISTS swap_requests (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    device_id TEXT NOT NULL DEFAULT '',
    old_account_id TEXT NOT NULL DEFAULT '',
    new_account_id TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '',
    trigger_source TEXT NOT NULL DEFAULT 'user_portal' CHECK(trigger_source IN ('user_portal','user_client','background_silent')),
    probe_level TEXT NOT NULL DEFAULT '',
    probe_health_status TEXT NOT NULL DEFAULT '',
    probe_health_code TEXT NOT NULL DEFAULT '',
    probe_detail TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','auto_approved','approved','rejected','failed')),
    resolution_note TEXT NOT NULL DEFAULT '',
    reviewed_by TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    resolved_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_swap_requests_tenant ON swap_requests(tenant_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_swap_requests_status ON swap_requests(status, created_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS idx_swap_requests_tenant_pending ON swap_requests(tenant_id) WHERE status = 'pending';

-- 客户端上报（用户主动反馈 / 崩溃 / 错误提示处一键上报）
CREATE TABLE IF NOT EXISTS client_reports (
    version INTEGER NOT NULL DEFAULT 1,
    id TEXT PRIMARY KEY,                 -- 对用户展示的短编号，如 R-7K3F9Q（大写，无易混字符）
    request_hash TEXT NOT NULL UNIQUE,
    tenant_id TEXT NOT NULL DEFAULT '',  -- 未认证上报为空
    device_id TEXT NOT NULL DEFAULT '',
    verified INTEGER NOT NULL DEFAULT 0, -- 1 = 通过设备身份认证上报
    kind TEXT NOT NULL CHECK(kind IN ('manual','crash','error')),
    category TEXT NOT NULL DEFAULT 'other', -- connect | switch | login | update | crash | other
    title TEXT NOT NULL DEFAULT '',      -- 一行摘要（崩溃取 panic 首行；错误取 lastError）
    description TEXT NOT NULL DEFAULT '',-- 用户填写，≤ 4000 字符
    contact TEXT NOT NULL DEFAULT '',    -- 可选，≤ 200 字符
    app_version TEXT NOT NULL DEFAULT '',
    os TEXT NOT NULL DEFAULT '',
    arch TEXT NOT NULL DEFAULT '',
    fingerprint TEXT NOT NULL DEFAULT '',-- 崩溃/错误归并用：sha256(kind|title 规范化|栈顶 3 帧)
    payload BLOB,                        -- gzip(JSON)：diagnostics、日志尾部、崩溃栈、UI 错误
    payload_size INTEGER NOT NULL DEFAULT 0, -- 解压后字节数
    status TEXT NOT NULL DEFAULT 'new' CHECK(status IN ('new','triaged','resolved','ignored')),
    admin_note TEXT NOT NULL DEFAULT '',
    client_ip TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_client_reports_created ON client_reports(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_client_reports_status ON client_reports(status, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_client_reports_device ON client_reports(device_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_client_reports_fp ON client_reports(fingerprint);

-- 服务端自身错误（按指纹聚合，避免刷屏）
CREATE TABLE IF NOT EXISTS server_errors (
    fingerprint TEXT PRIMARY KEY,        -- sha256(component|level|message 规范化(去数字/ID)|栈顶帧)
    level TEXT NOT NULL CHECK(level IN ('error','panic')),
    component TEXT NOT NULL,             -- http | agent_gateway | scheduler | oauth | store | hub | ...
    message TEXT NOT NULL,               -- 最近一次原文（已脱敏，≤ 2000 字符）
    stack TEXT NOT NULL DEFAULT '',      -- panic 栈（已脱敏，≤ 32 KB）
    context TEXT NOT NULL DEFAULT '',    -- 最近一次上下文 JSON：method、path(不含 query)、status、tenant/device/account id
    count INTEGER NOT NULL DEFAULT 1,
    first_seen INTEGER NOT NULL,
    last_seen INTEGER NOT NULL,
    reopened INTEGER NOT NULL DEFAULT 0,
    resolved_at INTEGER NOT NULL DEFAULT 0 -- 标记已处理；之后再次出现则自动清零并视为「复发」
);
CREATE INDEX IF NOT EXISTS idx_server_errors_last ON server_errors(last_seen DESC);

CREATE TABLE IF NOT EXISTS report_limits (
    device_id TEXT NOT NULL,
    client_ip TEXT NOT NULL,
    at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_report_limits ON report_limits(device_id, at);

-- A delivery carrier has no upstream identity or credentials of its own.
CREATE UNIQUE INDEX IF NOT EXISTS idx_exclusive_carrier ON accounts(exclusive_id) WHERE exclusive_id IS NOT NULL;
CREATE TRIGGER IF NOT EXISTS pool_no_exclusive BEFORE INSERT ON pool_accounts
WHEN EXISTS(SELECT 1 FROM accounts WHERE id=NEW.account_id AND exclusive_id IS NOT NULL)
BEGIN SELECT RAISE(ABORT, 'exclusive_carrier'); END;

-- NULL enc_tokens means that the admin has not completed device authorization.
CREATE TABLE IF NOT EXISTS exclusive_accounts (
    id TEXT PRIMARY KEY,
    email TEXT NOT NULL COLLATE NOCASE UNIQUE,
    enc_profile BLOB NOT NULL,
    created_at INTEGER NOT NULL,
    ends_at INTEGER NOT NULL CHECK(ends_at > created_at),
    tenant_id TEXT REFERENCES tenants(id),
    chatgpt_account_id TEXT NOT NULL DEFAULT '',
    chatgpt_user_id TEXT NOT NULL DEFAULT '',
    plan_type TEXT NOT NULL DEFAULT '',
    enc_tokens BLOB,
    rt_fingerprint TEXT NOT NULL DEFAULT '',
    generation INTEGER NOT NULL DEFAULT 0,
    at_expires_at INTEGER NOT NULL DEFAULT 0,
    authorized_at INTEGER NOT NULL DEFAULT 0,
    needs_relogin INTEGER NOT NULL DEFAULT 0,
    quota_json TEXT NOT NULL DEFAULT '',
    quota_updated_at INTEGER NOT NULL DEFAULT 0,
    quota_error TEXT NOT NULL DEFAULT '',
    sample_id TEXT NOT NULL DEFAULT '',
    checked_at INTEGER NOT NULL DEFAULT 0,
    -- When a card in use has to be read again because it runs out. 0 for the usual time.
    quota_due_at INTEGER NOT NULL DEFAULT 0,
    -- When the last check began, in milliseconds. Checks can end in another order.
    quota_read_ms INTEGER NOT NULL DEFAULT 0,
    -- Service starts at delivery. Until then ends_at is a far-future placeholder.
    service_days INTEGER NOT NULL DEFAULT 28 CHECK(service_days>0),
    service_started_at INTEGER NOT NULL DEFAULT 0,
    -- When somebody first signed in to the card. 0 for a card sold unseen.
    verified_at INTEGER NOT NULL DEFAULT 0,
    -- Why OpenAI refused the account itself, see signin.Fault*. '' if it did not.
    fault TEXT NOT NULL DEFAULT '',
    fault_at INTEGER NOT NULL DEFAULT 0,
    fault_count INTEGER NOT NULL DEFAULT 0,
    login_note TEXT NOT NULL DEFAULT '',
    has_inbox INTEGER NOT NULL DEFAULT 0,
    -- Counts what makes earlier sign-ins meaningless, see exclusive_signins.
    signin_turn INTEGER NOT NULL DEFAULT 0,
    -- The administrator's own words, for nobody else, see addNotesTx.
    note TEXT NOT NULL DEFAULT '',
    hide_info INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_exclusive_owner ON exclusive_accounts(tenant_id, ends_at);
CREATE UNIQUE INDEX IF NOT EXISTS idx_exclusive_identity ON exclusive_accounts(chatgpt_account_id, chatgpt_user_id)
    WHERE chatgpt_account_id <> '' AND chatgpt_user_id <> '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_exclusive_rt ON exclusive_accounts(rt_fingerprint) WHERE rt_fingerprint <> '';

-- Legacy onboarding and refresh have several write paths. Protect all of them.
CREATE TRIGGER IF NOT EXISTS accounts_exclusive_insert BEFORE INSERT ON accounts
WHEN EXISTS (SELECT 1 FROM exclusive_accounts x WHERE x.email=trim(NEW.email)
    OR (x.chatgpt_account_id<>'' AND x.chatgpt_account_id=NEW.chatgpt_account_id AND (NEW.chatgpt_user_id='' OR x.chatgpt_user_id=NEW.chatgpt_user_id))
    OR (x.rt_fingerprint<>'' AND x.rt_fingerprint=NEW.rt_fingerprint))
BEGIN SELECT RAISE(ABORT, 'exclusive_identity_conflict'); END;
CREATE TRIGGER IF NOT EXISTS accounts_exclusive_update BEFORE UPDATE OF email,chatgpt_account_id,chatgpt_user_id,rt_fingerprint ON accounts
WHEN EXISTS (SELECT 1 FROM exclusive_accounts x WHERE x.email=trim(NEW.email)
    OR (x.chatgpt_account_id<>'' AND x.chatgpt_account_id=NEW.chatgpt_account_id AND (NEW.chatgpt_user_id='' OR x.chatgpt_user_id=NEW.chatgpt_user_id))
    OR (x.rt_fingerprint<>'' AND x.rt_fingerprint=NEW.rt_fingerprint))
BEGIN SELECT RAISE(ABORT, 'exclusive_identity_conflict'); END;

-- Account metadata edits also change pool membership.
CREATE TRIGGER IF NOT EXISTS pool_edit_version AFTER UPDATE OF name,description,show_active_users ON pools
WHEN NEW.name<>OLD.name OR NEW.description<>OLD.description OR NEW.show_active_users<>OLD.show_active_users
BEGIN UPDATE pools SET version=version+1 WHERE id=NEW.id; END;
CREATE TRIGGER IF NOT EXISTS pool_member_added AFTER INSERT ON pool_accounts
BEGIN UPDATE pools SET version=version+1 WHERE id=NEW.pool_id; END;
CREATE TRIGGER IF NOT EXISTS pool_member_removed AFTER DELETE ON pool_accounts
BEGIN UPDATE pools SET version=version+1 WHERE id=OLD.pool_id; END;

-- Sanitized batch-import reconciliation receipts (never stores tokens, raw JSON or proxy secrets).
CREATE TABLE IF NOT EXISTS import_receipts (
    actor_key TEXT NOT NULL,
    client_batch_id TEXT NOT NULL,
    item_index INTEGER NOT NULL,
    status TEXT NOT NULL CHECK(status IN ('pending','committed','failed','unknown','interrupted')),
    account_id TEXT NOT NULL DEFAULT '',
    detail TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (actor_key, client_batch_id, item_index)
);
CREATE INDEX IF NOT EXISTS idx_import_receipts_updated ON import_receipts(updated_at);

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
    uncertain_reason TEXT NOT NULL DEFAULT '',
    frozen INTEGER NOT NULL DEFAULT 0,
    enforced INTEGER NOT NULL DEFAULT 0,
    exhaustion_seq INTEGER NOT NULL DEFAULT 0,
    exhaustion_latched INTEGER NOT NULL DEFAULT 0,
    UNIQUE(tenant_id,scope,target_id)
);
