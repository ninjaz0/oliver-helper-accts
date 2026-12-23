-- The database that the main branch at 55f5a52 creates, 0.6.0 with direct purchases, from its sqlite_master.
CREATE TABLE meta (
    key TEXT PRIMARY KEY,
    value BLOB NOT NULL
);
CREATE TABLE tenants (
    id TEXT PRIMARY KEY,
    name TEXT UNIQUE NOT NULL,
    username TEXT NOT NULL DEFAULT '',
    password_hash TEXT NOT NULL DEFAULT '',
    key_hash TEXT UNIQUE NOT NULL,
    key_version INTEGER NOT NULL DEFAULT 1,
    status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','suspended')),
    plan_name TEXT NOT NULL DEFAULT 'Standard',
    max_devices INTEGER NOT NULL DEFAULT 10 CHECK(max_devices >= 1),
    max_shared_grants INTEGER NOT NULL DEFAULT 10 CHECK(max_shared_grants >= 0),
    max_leases INTEGER NOT NULL DEFAULT 2 CHECK(max_leases >= 0),
    -- Legacy column kept for compatibility; always 0. Expiry lives on tenant_pools.
    expires_at INTEGER NOT NULL DEFAULT 0,
    user_kind TEXT NOT NULL DEFAULT 'pool' CHECK(user_kind IN ('exclusive','pool')),
    exclusive_auto_switch INTEGER NOT NULL DEFAULT 0,
    -- Retired: 0.5.0 shared one selection between all of a user's devices.
    exclusive_current_id TEXT NOT NULL DEFAULT '',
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
    created_at INTEGER NOT NULL
);
CREATE TABLE pools (
    version INTEGER NOT NULL DEFAULT 1,
    id TEXT PRIMARY KEY,
    name TEXT UNIQUE NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    show_active_users INTEGER NOT NULL DEFAULT 1,
    created_at INTEGER NOT NULL
);
CREATE TABLE tenant_pools (
    tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    pool_id TEXT NOT NULL REFERENCES pools(id) ON DELETE CASCADE,
    -- Per tenant x pool entitlement end (unix seconds); 0 = permanent.
    -- Expired rows are kept so they can be renewed by editing the date.
    expires_at INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (tenant_id, pool_id)
);
CREATE TABLE accounts (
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
CREATE TABLE pool_accounts (
    pool_id TEXT NOT NULL REFERENCES pools(id) ON DELETE CASCADE,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    PRIMARY KEY (pool_id, account_id)
);
CREATE TABLE devices (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    os TEXT NOT NULL DEFAULT '',
    arch TEXT NOT NULL DEFAULT '',
    hostname TEXT NOT NULL DEFAULT '',
    app_info_json TEXT NOT NULL DEFAULT '{}',
    cert_fingerprint TEXT UNIQUE,
    cert_issued_at INTEGER NOT NULL DEFAULT 0,
    cert_expires_at INTEGER NOT NULL DEFAULT 0,
    token_hash TEXT UNIQUE,
    grant_seq INTEGER NOT NULL DEFAULT 0,
    protocol_version INTEGER NOT NULL DEFAULT 1,
    device_seq INTEGER NOT NULL DEFAULT 0,
    dispatch_enabled INTEGER NOT NULL DEFAULT 1,
    excluded_account_id TEXT NOT NULL DEFAULT '',
    -- The exclusive card this computer uses; '' until one is first delivered.
    exclusive_current_id TEXT NOT NULL DEFAULT '',
    exclusive_switch_reason TEXT NOT NULL DEFAULT '',
    exclusive_switch_at INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','revoked')),
    last_seen_at INTEGER NOT NULL DEFAULT 0,
    last_client_seen_at INTEGER NOT NULL DEFAULT 0,
    client_local_state TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL
);
CREATE TABLE revoked_certs (
    fingerprint TEXT PRIMARY KEY,
    device_id TEXT NOT NULL,
    tenant_id TEXT NOT NULL,
    reason TEXT NOT NULL DEFAULT '',
    revoked_at INTEGER NOT NULL
);
CREATE TABLE enrollment_codes (
    code_hash TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    label TEXT NOT NULL DEFAULT '',
    expires_at INTEGER NOT NULL,
    created_at INTEGER NOT NULL
);
CREATE TABLE grants (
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
    created_at INTEGER NOT NULL
);
CREATE TABLE token_events (
    id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    generation INTEGER NOT NULL DEFAULT 0,
    source TEXT NOT NULL,
    kind TEXT NOT NULL,
    detail TEXT NOT NULL DEFAULT '',
    at INTEGER NOT NULL
);
CREATE TABLE audit_logs (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL DEFAULT '',
    actor TEXT NOT NULL,
    action TEXT NOT NULL,
    target_type TEXT NOT NULL DEFAULT '',
    target_id TEXT NOT NULL DEFAULT '',
    detail TEXT NOT NULL DEFAULT '',
    at INTEGER NOT NULL
);
CREATE TABLE sessions (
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
CREATE TABLE swap_requests (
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
CREATE TABLE client_reports (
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
CREATE TABLE server_errors (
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
CREATE TABLE report_limits (
    device_id TEXT NOT NULL,
    client_ip TEXT NOT NULL,
    at INTEGER NOT NULL
);
CREATE TABLE exclusive_accounts (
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
    -- Retired: a saved login is enough to deliver a card.
    login_verified INTEGER NOT NULL DEFAULT 0,
    quota_json TEXT NOT NULL DEFAULT '',
    quota_updated_at INTEGER NOT NULL DEFAULT 0,
    quota_error TEXT NOT NULL DEFAULT '',
    sample_id TEXT NOT NULL DEFAULT '',
    checked_at INTEGER NOT NULL DEFAULT 0,
    -- Service starts at delivery. Until then ends_at is a far-future placeholder.
    service_days INTEGER NOT NULL DEFAULT 28 CHECK(service_days>0),
    service_started_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE import_receipts (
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
CREATE TABLE budget_rules (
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
CREATE TABLE budget_calibration (
    singleton INTEGER PRIMARY KEY CHECK(singleton=1),
    account_ids TEXT NOT NULL, published TEXT NOT NULL
);
CREATE TABLE budget_coverage (
    id INTEGER PRIMARY KEY,
    grant_id TEXT NOT NULL, tenant_id TEXT NOT NULL, device_id TEXT NOT NULL,
    account_id TEXT NOT NULL, pool_id TEXT NOT NULL, starts_at INTEGER NOT NULL,
    ends_at INTEGER NOT NULL, from_ms INTEGER NOT NULL, to_ms INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE budget_devices (
    device_id TEXT PRIMARY KEY REFERENCES devices(id) ON DELETE CASCADE,
    capable INTEGER NOT NULL DEFAULT 0,
    first_at INTEGER NOT NULL DEFAULT 0,
    reported_at INTEGER NOT NULL DEFAULT 0,
    healthy_at INTEGER NOT NULL DEFAULT 0,
    health TEXT NOT NULL DEFAULT ''
);
CREATE TABLE budget_cleanup (
    id TEXT PRIMARY KEY, device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    grant_id TEXT NOT NULL UNIQUE, seq INTEGER NOT NULL, reason TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending', created_at INTEGER NOT NULL, confirmed_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE budget_resumes (
    device_id TEXT PRIMARY KEY REFERENCES devices(id) ON DELETE CASCADE,
    rule_id TEXT NOT NULL REFERENCES budget_rules(id) ON DELETE CASCADE,
    cleanup_id TEXT NOT NULL REFERENCES budget_cleanup(id) ON DELETE CASCADE,
    start_ms INTEGER NOT NULL
);
CREATE TABLE budget_radar (
    singleton INTEGER PRIMARY KEY CHECK(singleton=1), snapshot TEXT NOT NULL
);
CREATE TABLE budget_prices (
    version INTEGER PRIMARY KEY, book TEXT NOT NULL
);
CREATE TABLE budget_swap_waits (
    tenant_id TEXT PRIMARY KEY REFERENCES tenants(id) ON DELETE CASCADE,
    pool_id TEXT NOT NULL,
    old_account_id TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '',
    attempts INTEGER NOT NULL DEFAULT 0,
    next_check_at INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE TABLE account_deletions (
    account_id TEXT PRIMARY KEY,
    deleted_at INTEGER NOT NULL,
    actor TEXT NOT NULL,
    reason TEXT NOT NULL,
    impact_json TEXT NOT NULL,
    identity_hash TEXT NOT NULL,
    login_generation INTEGER NOT NULL,
    revoke_status TEXT NOT NULL CHECK(revoke_status IN ('skipped','unavailable','pending','retry','accepted','failed'))
);
CREATE TABLE token_revocations (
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
CREATE TABLE shop_settings (
    key TEXT PRIMARY KEY,
    value INTEGER NOT NULL
);
CREATE TABLE shop_products (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    price INTEGER NOT NULL CHECK(price>0),
    effect TEXT NOT NULL CHECK(effect IN ('exclusive','exclusive_renew','manual')),
    plan TEXT NOT NULL DEFAULT '',
    days INTEGER NOT NULL DEFAULT 0 CHECK(days>=0),
    -- Basis points; -1 follows the shop setting.
    rebate_bp INTEGER NOT NULL DEFAULT -1 CHECK(rebate_bp BETWEEN -1 AND 10000),
    max_per_user INTEGER NOT NULL DEFAULT 0 CHECK(max_per_user>=0),
    allow_queue INTEGER NOT NULL DEFAULT 1,
    listed INTEGER NOT NULL DEFAULT 0,
    sort INTEGER NOT NULL DEFAULT 0,
    version INTEGER NOT NULL DEFAULT 1,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE TABLE price_groups (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    version INTEGER NOT NULL DEFAULT 1,
    created_at INTEGER NOT NULL
);
CREATE TABLE group_prices (
    group_id TEXT NOT NULL REFERENCES price_groups(id) ON DELETE CASCADE,
    product_id TEXT NOT NULL REFERENCES shop_products(id),
    price INTEGER NOT NULL CHECK(price>0),
    PRIMARY KEY(group_id, product_id)
);
CREATE TABLE shop_orders (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    id TEXT NOT NULL UNIQUE,
    tenant_id TEXT NOT NULL REFERENCES tenants(id),
    product_id TEXT NOT NULL REFERENCES shop_products(id),
    name TEXT NOT NULL,
    effect TEXT NOT NULL,
    plan TEXT NOT NULL,
    days INTEGER NOT NULL,
    rebate_bp INTEGER NOT NULL,
    group_id TEXT NOT NULL DEFAULT '',
    group_name TEXT NOT NULL DEFAULT '',
    -- cash+bonus is the price that was agreed.
    cash INTEGER NOT NULL CHECK(cash>=0),
    bonus INTEGER NOT NULL CHECK(bonus>=0),
    refunded_cash INTEGER NOT NULL DEFAULT 0 CHECK(refunded_cash BETWEEN 0 AND cash),
    refunded_bonus INTEGER NOT NULL DEFAULT 0 CHECK(refunded_bonus BETWEEN 0 AND bonus),
    status TEXT NOT NULL CHECK(status IN ('queued','active','aftersale','ended','cancelled','refunded')),
    -- A renewal names the order it extends.
    parent_id TEXT NOT NULL DEFAULT '',
    card_id TEXT NOT NULL DEFAULT '',
    paid_at INTEGER NOT NULL,
    started_at INTEGER NOT NULL DEFAULT 0,
    ends_at INTEGER NOT NULL DEFAULT 0,
    -- While in aftersale the clock stands still at this moment.
    paused_at INTEGER NOT NULL DEFAULT 0,
    -- 1 while an aftersale order waits for a replacement card.
    reissue INTEGER NOT NULL DEFAULT 0,
    closed_at INTEGER NOT NULL DEFAULT 0,
    -- An open request of the user, then the answer to the last one.
    help TEXT NOT NULL DEFAULT '',
    -- Counts the requests, so a late answer cannot settle a newer one.
    help_no INTEGER NOT NULL DEFAULT 0,
    help_reply TEXT NOT NULL DEFAULT '',
    idem TEXT NOT NULL,
    UNIQUE(tenant_id, idem)
);
CREATE TABLE shop_order_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    order_id TEXT NOT NULL REFERENCES shop_orders(id),
    status TEXT NOT NULL,
    actor TEXT NOT NULL,
    note TEXT NOT NULL DEFAULT '',
    at INTEGER NOT NULL
);
CREATE TABLE wallets (
    tenant_id TEXT PRIMARY KEY REFERENCES tenants(id),
    cash INTEGER NOT NULL DEFAULT 0 CHECK(cash>=0),
    bonus INTEGER NOT NULL DEFAULT 0 CHECK(bonus>=0),
    -- Rebates that were already spent when their order was refunded.
    owed INTEGER NOT NULL DEFAULT 0 CHECK(owed>=0)
);
CREATE TABLE wallet_entries (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    tenant_id TEXT NOT NULL REFERENCES tenants(id),
    kind TEXT NOT NULL CHECK(kind IN ('topup','topup_refund','topup_refund_undo','order','order_refund','rebate','rebate_revoke','adjust')),
    cash INTEGER NOT NULL,
    bonus INTEGER NOT NULL,
    cash_after INTEGER NOT NULL,
    bonus_after INTEGER NOT NULL,
    ref TEXT NOT NULL,
    note TEXT NOT NULL DEFAULT '',
    actor TEXT NOT NULL,
    at INTEGER NOT NULL
);
CREATE TABLE topups (
    no TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL REFERENCES tenants(id),
    provider TEXT NOT NULL,
    amount INTEGER NOT NULL CHECK(amount>0),
    -- expired is only a display state. A late payment is still credited.
    status TEXT NOT NULL CHECK(status IN ('pending','expired','paid','refunding','refunded')),
    provider_no TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    paid_at INTEGER NOT NULL DEFAULT 0,
    checked_at INTEGER NOT NULL DEFAULT 0,
    next_check_at INTEGER NOT NULL,
    checks INTEGER NOT NULL DEFAULT 0,
    problem TEXT NOT NULL DEFAULT '',
    idem TEXT NOT NULL,
    UNIQUE(tenant_id, idem)
);
CREATE TABLE topup_purchases (
    topup_no TEXT PRIMARY KEY REFERENCES topups(no),
    product_id TEXT NOT NULL,
    parent_id TEXT NOT NULL DEFAULT '',
    name TEXT NOT NULL,
    price INTEGER NOT NULL CHECK(price>0),
    status TEXT NOT NULL DEFAULT 'waiting' CHECK(status IN ('waiting','placed','failed')),
    order_id TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT ''
);
CREATE TABLE invite_codes (
    code TEXT PRIMARY KEY,
    -- NULL for codes issued by the administrator. Those earn no rebate.
    tenant_id TEXT REFERENCES tenants(id),
    -- Only official codes put new users into a price group.
    price_group TEXT NOT NULL DEFAULT '' CHECK(price_group='' OR tenant_id IS NULL AND max_uses>0 AND expires_at>0),
    note TEXT NOT NULL DEFAULT '',
    max_uses INTEGER NOT NULL DEFAULT 0 CHECK(max_uses>=0),
    used INTEGER NOT NULL DEFAULT 0,
    expires_at INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','disabled','replaced')),
    created_at INTEGER NOT NULL
);
CREATE TABLE rebates (
    order_id TEXT PRIMARY KEY REFERENCES shop_orders(id),
    tenant_id TEXT NOT NULL REFERENCES tenants(id),
    amount INTEGER NOT NULL CHECK(amount>=0),
    due_at INTEGER NOT NULL,
    status TEXT NOT NULL CHECK(status IN ('pending','paid','void'))
);
CREATE TABLE auth_limits (
    key TEXT PRIMARY KEY,
    n INTEGER NOT NULL,
    since INTEGER NOT NULL,
    until INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE auth_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    tenant_id TEXT NOT NULL,
    kind TEXT NOT NULL,
    ok INTEGER NOT NULL,
    ip TEXT NOT NULL DEFAULT '',
    agent TEXT NOT NULL DEFAULT '',
    at INTEGER NOT NULL
);
CREATE TABLE security_alerts (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    kind TEXT NOT NULL,
    subject TEXT NOT NULL,
    detail TEXT NOT NULL,
    n INTEGER NOT NULL DEFAULT 1,
    first_at INTEGER NOT NULL,
    last_at INTEGER NOT NULL,
    seen INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_tenants_price_group ON tenants(price_group) WHERE price_group<>'';
CREATE INDEX idx_tenants_invited ON tenants(invited_by) WHERE invited_by<>'';
CREATE UNIQUE INDEX idx_tenants_username ON tenants(username) WHERE username <> '';
CREATE UNIQUE INDEX idx_accounts_rt_fingerprint ON accounts(rt_fingerprint) WHERE rt_fingerprint <> '';
CREATE UNIQUE INDEX idx_accounts_upstream_identity ON accounts(chatgpt_account_id, chatgpt_user_id)
    WHERE chatgpt_account_id <> '' AND chatgpt_user_id <> '';
CREATE INDEX idx_devices_tenant ON devices(tenant_id);
CREATE UNIQUE INDEX idx_devices_token_hash ON devices(token_hash) WHERE token_hash IS NOT NULL;
CREATE INDEX idx_grants_account_status ON grants(account_id, status);
CREATE INDEX idx_grants_device_status ON grants(device_id, status);
CREATE INDEX idx_grants_ends_at ON grants(ends_at);
CREATE UNIQUE INDEX idx_grants_device_active ON grants(device_id) WHERE status IN ('active','returning');
CREATE UNIQUE INDEX idx_grants_device_account_open ON grants(device_id, account_id) WHERE status IN ('active','standby','returning');
CREATE UNIQUE INDEX idx_grants_account_lease_active ON grants(account_id) WHERE kind='lease' AND status IN ('active','returning');
CREATE INDEX idx_token_events_at ON token_events(at DESC);
CREATE INDEX idx_token_events_account ON token_events(account_id, at DESC);
CREATE INDEX idx_audit_logs_at ON audit_logs(at DESC);
CREATE INDEX idx_audit_logs_tenant ON audit_logs(tenant_id, at DESC);
CREATE INDEX idx_sessions_expires ON sessions(expires_at);
CREATE INDEX idx_swap_requests_tenant ON swap_requests(tenant_id, created_at DESC);
CREATE INDEX idx_swap_requests_status ON swap_requests(status, created_at DESC);
CREATE UNIQUE INDEX idx_swap_requests_tenant_pending ON swap_requests(tenant_id) WHERE status = 'pending';
CREATE INDEX idx_client_reports_created ON client_reports(created_at DESC);
CREATE INDEX idx_client_reports_status ON client_reports(status, created_at DESC);
CREATE INDEX idx_client_reports_device ON client_reports(device_id, created_at DESC);
CREATE INDEX idx_client_reports_fp ON client_reports(fingerprint);
CREATE INDEX idx_server_errors_last ON server_errors(last_seen DESC);
CREATE INDEX idx_report_limits ON report_limits(device_id, at);
CREATE UNIQUE INDEX idx_exclusive_carrier ON accounts(exclusive_id) WHERE exclusive_id IS NOT NULL;
CREATE TRIGGER pool_no_exclusive BEFORE INSERT ON pool_accounts
WHEN EXISTS(SELECT 1 FROM accounts WHERE id=NEW.account_id AND exclusive_id IS NOT NULL)
BEGIN SELECT RAISE(ABORT, 'exclusive_carrier'); END;
CREATE INDEX idx_exclusive_owner ON exclusive_accounts(tenant_id, ends_at);
CREATE UNIQUE INDEX idx_exclusive_identity ON exclusive_accounts(chatgpt_account_id, chatgpt_user_id)
    WHERE chatgpt_account_id <> '' AND chatgpt_user_id <> '';
CREATE UNIQUE INDEX idx_exclusive_rt ON exclusive_accounts(rt_fingerprint) WHERE rt_fingerprint <> '';
CREATE TRIGGER accounts_exclusive_insert BEFORE INSERT ON accounts
WHEN EXISTS (SELECT 1 FROM exclusive_accounts x WHERE x.email=trim(NEW.email)
    OR (x.chatgpt_account_id<>'' AND x.chatgpt_account_id=NEW.chatgpt_account_id AND (NEW.chatgpt_user_id='' OR x.chatgpt_user_id=NEW.chatgpt_user_id))
    OR (x.rt_fingerprint<>'' AND x.rt_fingerprint=NEW.rt_fingerprint))
BEGIN SELECT RAISE(ABORT, 'exclusive_identity_conflict'); END;
CREATE TRIGGER accounts_exclusive_update BEFORE UPDATE OF email,chatgpt_account_id,chatgpt_user_id,rt_fingerprint ON accounts
WHEN EXISTS (SELECT 1 FROM exclusive_accounts x WHERE x.email=trim(NEW.email)
    OR (x.chatgpt_account_id<>'' AND x.chatgpt_account_id=NEW.chatgpt_account_id AND (NEW.chatgpt_user_id='' OR x.chatgpt_user_id=NEW.chatgpt_user_id))
    OR (x.rt_fingerprint<>'' AND x.rt_fingerprint=NEW.rt_fingerprint))
BEGIN SELECT RAISE(ABORT, 'exclusive_identity_conflict'); END;
CREATE TRIGGER pool_edit_version AFTER UPDATE OF name,description,show_active_users ON pools
WHEN NEW.name<>OLD.name OR NEW.description<>OLD.description OR NEW.show_active_users<>OLD.show_active_users
BEGIN UPDATE pools SET version=version+1 WHERE id=NEW.id; END;
CREATE TRIGGER pool_member_added AFTER INSERT ON pool_accounts
BEGIN UPDATE pools SET version=version+1 WHERE id=NEW.pool_id; END;
CREATE TRIGGER pool_member_removed AFTER DELETE ON pool_accounts
BEGIN UPDATE pools SET version=version+1 WHERE id=OLD.pool_id; END;
CREATE INDEX idx_import_receipts_updated ON import_receipts(updated_at);
CREATE UNIQUE INDEX idx_budget_open ON budget_coverage(grant_id) WHERE to_ms=0;
CREATE INDEX idx_budget_history ON budget_coverage(device_id,grant_id);
CREATE TRIGGER budget_close AFTER UPDATE OF status ON grants
WHEN OLD.kind='share' AND OLD.status='active' AND NEW.status<>'active'
BEGIN
    UPDATE budget_coverage SET to_ms=MAX(from_ms,CAST(unixepoch('subsec')*1000 AS INTEGER)),
        ends_at=NEW.ends_at WHERE grant_id=OLD.id AND to_ms=0;
END;
CREATE TRIGGER budget_delete BEFORE DELETE ON grants WHEN OLD.kind='share'
BEGIN
    UPDATE budget_coverage SET to_ms=MAX(from_ms,CAST(unixepoch('subsec')*1000 AS INTEGER))
        WHERE grant_id=OLD.id AND to_ms=0;
END;
CREATE TRIGGER budget_verified_close AFTER UPDATE OF status ON grants
WHEN OLD.kind='share' AND OLD.status='active' AND NEW.status<>'active'
BEGIN
    UPDATE budget_devices SET first_at=0, healthy_at=0
        WHERE device_id=OLD.device_id AND first_at>0 AND healthy_at>=first_at;
END;
CREATE INDEX idx_budget_cleanup ON budget_cleanup(device_id,status);
CREATE INDEX idx_budget_resume_rule ON budget_resumes(rule_id);
CREATE TRIGGER budget_resume_cancel AFTER UPDATE ON budget_rules
WHEN NEW.state<>'enforce' OR NEW.frozen<>0 OR NEW.spent>=NEW.cap OR NEW.start_ms<>OLD.start_ms
BEGIN
    DELETE FROM budget_resumes WHERE rule_id=NEW.id;
END;
CREATE TRIGGER budget_resume_conflict AFTER UPDATE OF status ON budget_cleanup
WHEN NEW.status='conflict'
BEGIN
    DELETE FROM budget_resumes WHERE device_id=NEW.device_id AND cleanup_id=NEW.id;
END;
CREATE TRIGGER budget_exhaustion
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
CREATE INDEX idx_deletion_time ON account_deletions(deleted_at DESC,account_id);
CREATE INDEX idx_deletion_attention ON account_deletions(revoke_status) WHERE revoke_status IN ('retry','failed');
CREATE INDEX idx_audit_target_action ON audit_logs(target_id,action,at DESC);
CREATE INDEX idx_revocations_due ON token_revocations(next_attempt_at) WHERE enc_payload IS NOT NULL;
CREATE INDEX idx_revocation_account ON token_revocations(account_id);
CREATE TRIGGER account_deleted_readonly BEFORE UPDATE ON accounts
WHEN OLD.deleted_at<>0 BEGIN SELECT RAISE(IGNORE); END;
CREATE TRIGGER account_deleted_keep BEFORE DELETE ON accounts
WHEN OLD.deleted_at<>0 BEGIN SELECT RAISE(ABORT,'account_deleted'); END;
CREATE TRIGGER account_deleted_grant BEFORE INSERT ON grants
WHEN EXISTS(SELECT 1 FROM accounts WHERE id=NEW.account_id AND deleted_at<>0)
BEGIN SELECT RAISE(ABORT,'account_deleted'); END;
CREATE TRIGGER account_deleted_reopen BEFORE UPDATE OF status,account_id ON grants
WHEN NEW.status IN ('active','standby','returning') AND EXISTS(SELECT 1 FROM accounts WHERE id=NEW.account_id AND deleted_at<>0)
BEGIN SELECT RAISE(ABORT,'account_deleted'); END;
CREATE TRIGGER account_deleted_pool BEFORE INSERT ON pool_accounts
WHEN EXISTS(SELECT 1 FROM accounts WHERE id=NEW.account_id AND deleted_at<>0)
BEGIN SELECT RAISE(ABORT,'account_deleted'); END;
CREATE TRIGGER account_deleted_pool_change BEFORE UPDATE OF account_id ON pool_accounts
WHEN EXISTS(SELECT 1 FROM accounts WHERE id=NEW.account_id AND deleted_at<>0)
BEGIN SELECT RAISE(ABORT,'account_deleted'); END;
CREATE TRIGGER account_deleted_tenant BEFORE UPDATE OF current_account_id,single_account_id ON tenants
WHEN EXISTS(SELECT 1 FROM accounts WHERE id IN (NEW.current_account_id,NEW.single_account_id) AND deleted_at<>0)
BEGIN SELECT RAISE(ABORT,'account_deleted'); END;
CREATE TRIGGER account_deleted_binding BEFORE INSERT ON tenants
WHEN EXISTS(SELECT 1 FROM accounts WHERE id IN (NEW.current_account_id,NEW.single_account_id) AND deleted_at<>0)
BEGIN SELECT RAISE(ABORT,'account_deleted'); END;
CREATE TRIGGER account_deleted_budget BEFORE INSERT ON budget_rules
WHEN NEW.scope='account' AND EXISTS(SELECT 1 FROM accounts WHERE id=NEW.target_id AND deleted_at<>0)
BEGIN SELECT RAISE(ABORT,'account_deleted'); END;
CREATE TRIGGER account_deleted_budget_edit BEFORE UPDATE OF target_id,state,policy,next_policy,extra ON budget_rules
WHEN NEW.scope='account' AND EXISTS(SELECT 1 FROM accounts WHERE id=NEW.target_id AND deleted_at<>0)
BEGIN SELECT RAISE(ABORT,'account_deleted'); END;
CREATE TRIGGER account_revoking_insert BEFORE INSERT ON accounts
WHEN NEW.rt_fingerprint<>'' AND EXISTS(SELECT 1 FROM token_revocations WHERE fingerprint=NEW.rt_fingerprint)
BEGIN SELECT RAISE(ABORT,'login_revoked'); END;
CREATE TRIGGER account_revoking_update BEFORE UPDATE OF rt_fingerprint ON accounts
WHEN OLD.deleted_at=0 AND NEW.rt_fingerprint<>'' AND EXISTS(SELECT 1 FROM token_revocations WHERE fingerprint=NEW.rt_fingerprint)
BEGIN SELECT RAISE(ABORT,'login_revoked'); END;
CREATE TRIGGER exclusive_revoking_insert BEFORE INSERT ON exclusive_accounts
WHEN NEW.rt_fingerprint<>'' AND EXISTS(SELECT 1 FROM token_revocations WHERE fingerprint=NEW.rt_fingerprint)
BEGIN SELECT RAISE(ABORT,'login_revoked'); END;
CREATE TRIGGER exclusive_revoking_update BEFORE UPDATE OF rt_fingerprint ON exclusive_accounts
WHEN NEW.rt_fingerprint<>'' AND EXISTS(SELECT 1 FROM token_revocations WHERE fingerprint=NEW.rt_fingerprint)
BEGIN SELECT RAISE(ABORT,'login_revoked'); END;
CREATE INDEX idx_orders_tenant ON shop_orders(tenant_id, seq DESC);
CREATE INDEX idx_orders_open ON shop_orders(status, plan) WHERE status IN ('queued','active','aftersale');
CREATE UNIQUE INDEX idx_orders_card ON shop_orders(card_id) WHERE card_id<>'' AND status IN ('active','aftersale');
CREATE INDEX idx_orders_parent ON shop_orders(parent_id) WHERE parent_id<>'';
CREATE INDEX idx_order_events ON shop_order_events(order_id, id);
CREATE INDEX idx_wallet_entries ON wallet_entries(tenant_id, id DESC);
CREATE UNIQUE INDEX idx_wallet_once ON wallet_entries(kind, ref) WHERE kind IN ('topup','order','rebate');
CREATE TRIGGER wallet_entries_keep BEFORE DELETE ON wallet_entries
BEGIN SELECT RAISE(ABORT, 'wallet_ledger'); END;
CREATE TRIGGER wallet_entries_fixed BEFORE UPDATE ON wallet_entries
BEGIN SELECT RAISE(ABORT, 'wallet_ledger'); END;
CREATE INDEX idx_topups_due ON topups(next_check_at) WHERE next_check_at>0;
CREATE INDEX idx_topups_tenant ON topups(tenant_id, created_at DESC);
CREATE UNIQUE INDEX idx_topups_provider ON topups(provider, provider_no) WHERE provider_no<>'';
CREATE INDEX idx_topup_purchases_waiting ON topup_purchases(topup_no) WHERE status='waiting';
CREATE UNIQUE INDEX idx_invite_owner ON invite_codes(tenant_id) WHERE tenant_id IS NOT NULL AND status<>'replaced';
CREATE INDEX idx_rebates_due ON rebates(due_at) WHERE status='pending';
CREATE INDEX idx_rebates_tenant ON rebates(tenant_id, due_at DESC);
CREATE INDEX idx_auth_events ON auth_events(tenant_id, id DESC);
CREATE INDEX idx_auth_events_at ON auth_events(at);
CREATE INDEX idx_alerts ON security_alerts(seen, last_at DESC);
CREATE TRIGGER grants_exclusive_owner BEFORE INSERT ON grants
WHEN EXISTS(SELECT 1 FROM exclusive_accounts x WHERE x.id=NEW.account_id AND x.tenant_id IS NOT NEW.tenant_id)
BEGIN SELECT RAISE(ABORT, 'exclusive_carrier_owner'); END;
CREATE TRIGGER grants_exclusive_owner_update BEFORE UPDATE OF tenant_id,account_id ON grants
WHEN EXISTS(SELECT 1 FROM exclusive_accounts x WHERE x.id=NEW.account_id AND x.tenant_id IS NOT NEW.tenant_id)
BEGIN SELECT RAISE(ABORT, 'exclusive_carrier_owner'); END;
