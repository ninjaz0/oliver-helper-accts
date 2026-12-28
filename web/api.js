// Shared REST client for Oliver ACCTS Control Plane & Customer Portal.
// Strict CSP safe, same-origin HttpOnly cookies, zero secret storage in browser.

export class APIError extends Error {
  constructor(message, status, data) {
    super(message || '请求失败');
    this.name = 'APIError';
    this.status = status;
    for (const key of ['reason', 'flow', 'code', 'impact', 'imported', 'failed', 'details', 'currentStatus', 'challenge', 'bits', 'computers', 'totp', 'passkey']) {
      if (data && Object.hasOwn(data, key)) this[key] = data[key];
    }
  }
}

const noticeKey = 'accts-session-notice';
export function consumeSessionChangeNotice() {
  try {
    const reason = window.sessionStorage.getItem(noticeKey);
    window.sessionStorage.removeItem(noticeKey);
    if (reason === 'changed') return '其他标签页已变更会话，未提交内容已清除。';
    if (reason === 'restored') return '已从历史记录恢复并重新核对会话，未提交内容已清除。';
  } catch { /* storage disabled */ }
  return '';
}

let loginGeneration = 0;
let unauthorizedHandler = null;
let announceSessionChange = () => {};

// Cookies are shared by tabs, including across the portal and admin console.
// Signal only the event. Never send credentials or an identity to another tab.
export function watchSessionChanges(clearView) {
  const key = 'accts-session-change';
  const invalidate = (reason) => {
    try {
      loginGeneration++;
      clearView();
    } finally {
      try { window.sessionStorage.setItem(noticeKey, reason); } catch { /* storage disabled */ }
      window.location.reload();
    }
  };
  let channel;
  try {
    if (typeof window.BroadcastChannel === 'function') channel = new window.BroadcastChannel(key);
  } catch { /* Fall through to the storage event when messaging is unavailable. */ }
  if (channel) {
    channel.onmessage = () => invalidate('changed');
    announceSessionChange = () => channel.postMessage('changed');
  } else {
    window.addEventListener('storage', (e) => {
      if (e.key === key && e.newValue) invalidate('changed');
    });
    announceSessionChange = () => {
      try {
        localStorage.setItem(key, 'changed');
        localStorage.removeItem(key);
      } catch { /* Browser storage may be disabled. */ }
    };
  }
  window.addEventListener('pageshow', (event) => {
    if (event.persisted) invalidate('restored');
  });
}

export function setUnauthorizedHandler(fn) {
  unauthorizedHandler = fn;
}

let verifyHandler = null;
/** Set what asks an administrator to prove who they are. It resolves to whether they did. */
export function setVerifyHandler(fn) {
  verifyHandler = fn;
}

// The server ends an administrator's session after two hours without a person.
// Polling does not count, so tell it when somebody was here.
let present = false;
for (const event of ['pointerdown', 'keydown']) globalThis.window?.addEventListener?.(event, () => { present = true; }, true);

async function request(...args) {
  try {
    return await send(...args);
  } catch (err) {
    if (err.code !== 'verify_required' || !verifyHandler) throw err;
    if (!await verifyHandler()) throw new APIError('未完成身份验证，操作没有执行', 403, { code: 'verify_cancelled' });
    return send(...args);
  }
}

// No answer from this server: no network, or a proxy or sign-in page answered instead.
const unreachable = '连不上服务器，请检查网络或代理后重试';

async function send(method, path, body, { signal, timeoutMs = 30000 } = {}) {
  const generation = loginGeneration;
  const controller = new AbortController();
  const opts = {
    method,
    credentials: 'same-origin',
    headers: { Accept: 'application/json' },
    signal: controller.signal,
  };
  if (present) opts.headers['X-User-Active'] = '1';
  present = false;
  if (body !== undefined) {
    opts.headers['Content-Type'] = 'application/json';
    opts.body = JSON.stringify(body);
  }

  const abort = () => controller.abort();
  if (signal?.aborted) abort();
  else signal?.addEventListener('abort', abort, { once: true });
  const timer = setTimeout(abort, timeoutMs);
  try {
    const res = await fetch(path, opts);
    // A late response from a stopped session must not clear a new identity.
    controller.signal.throwIfAborted();
    if (res.status === 401 && path !== '/api/auth/login' && path !== '/api/auth/logout') {
      if (generation === loginGeneration) {
        loginGeneration++;
        unauthorizedHandler?.();
      }
      // Session cleanup may abort the request before its body can be read.
      throw new APIError('会话已过期，请重新登录', 401);
    }
    if (res.ok) {
      const type = res.headers.get('Content-Type')?.split(';')[0].trim().toLowerCase();
      if (type !== 'application/json') {
        throw new APIError(unreachable, res.status);
      }
    }

    const text = await res.text();
    controller.signal.throwIfAborted();
    let data;
    try {
      data = JSON.parse(text);
    } catch {
      if (res.ok) throw new APIError(unreachable, res.status);
    }
    if (!res.ok) {
      // Drop the entire address view (including dialogs) before rechecking the role.
      if (res.status === 403 && generation === loginGeneration && data?.code !== 'verify_required' &&
          (path.startsWith('/api/admin/ip/') || path.startsWith('/api/admin/egress/') || path.startsWith('/api/admin/finance'))) {
        unauthorizedHandler?.(403);
      }
      throw new APIError(data?.error || `请求失败 (${res.status})`, res.status, data);
    }
    if (['/api/auth/login', '/api/auth/passkey/login', '/api/auth/logout', '/api/auth/register'].includes(path)) {
      loginGeneration++;
      announceSessionChange();
    }
    return data;
  } catch (err) {
    if (err instanceof APIError) throw err;
    if (controller.signal.aborted) {
      throw new APIError(signal?.aborted ? '请求已取消' : '请求超时，请核对最新状态', 0);
    }
    throw new APIError(unreachable, 0);
  } finally {
    clearTimeout(timer);
    signal?.removeEventListener('abort', abort);
  }
}

// Query string from a plain object: drops empty values, booleans become 1/0.
function query(params = {}) {
  const q = new URLSearchParams();
  for (const [key, value] of Object.entries(params)) {
    if (value === undefined || value === null || value === '') continue;
    q.set(key, typeof value === 'boolean' ? (value ? '1' : '0') : String(value));
  }
  const s = q.toString();
  return s ? `?${s}` : '';
}

export const api = {
  consoleOptions: opts => request('GET', '/api/auth/console', undefined, opts),
  keyOptions: (purpose, opts) => request('POST', purpose === 'login' ? '/api/auth/passkey/options' : `/api/admin/passkeys/${purpose}/options`, {}, opts),
  finishKey: (purpose, body, opts) => request('POST', purpose === 'login' ? '/api/auth/passkey/login' : `/api/admin/passkeys/${purpose}/finish`, body, opts),
  methods: opts => request('GET', '/api/admin/methods', undefined, opts),
  editKey: body => request('POST', '/api/admin/passkeys/edit', body),
  administrators: opts => request('GET', '/api/admin/administrators', undefined, opts),
  newAdministrator: body => request('POST', '/api/admin/administrators', body),
  changeAdministrator: (id, action) => request('POST', `/api/admin/administrators/${encodeURIComponent(id)}/${action}`, {}),
  errorLogs: (path, method = 'GET', body) => request(method, `/api/${path}`, body),
  badges: opts => request('GET', '/api/badges', undefined, opts),
  claimBadges: opts => request('POST', '/api/badges/claim', {}, opts),
  badgeNotifications: (notify, opts) => request('PUT', '/api/badges/notifications', { notify }, opts),
  badgeMode: opts => request('GET', '/api/admin/badges', undefined, opts),
  setBadgeMode: (mode, opts) => request('PUT', '/api/admin/badges', { mode }, opts),
  getUsageReport: (params, opts) => request('GET', `/api/usage/report${query({ granularity: 'day', ...params })}`, undefined, opts),
  getBudgetEligibility: (tenantId, opts) => request('GET', `/api/budgets/eligibility${query({ tenantId })}`, undefined, opts),
  postPortalCheckUsage: ({ tenantId, force = false } = {}, opts) =>
    request('POST', `/api/portal/check-usage${query({ tenantId })}`, { force }, opts),
  getPoolDeletePreview: (id, opts) => request('GET', `/api/pools/${encodeURIComponent(id)}/delete-preview`, undefined, opts),
  postPoolMembershipPreview: (id, accountIds, opts) =>
    request('POST', `/api/pools/${encodeURIComponent(id)}/membership-preview`, { accountIds }, opts),
  getTenantPoolUnbindPreview: (tenantId, poolId, others = [], opts) =>
    request('GET', `/api/tenants/${encodeURIComponent(tenantId)}/pools/${encodeURIComponent(poolId)}/unbind-preview${
      others.length ? '?' + new URLSearchParams(others.map(id => ['with', id])) : ''}`, undefined, opts),
  getImportReceipt: (batchId, opts) => request('GET', `/api/import-receipts/${encodeURIComponent(batchId)}`, undefined, opts),
  listSwapRequests: (params, opts) => request('GET', `/api/swap-requests${query(params)}`, undefined, opts),
  swapTargets: (id, opts) => request('GET', `/api/swap-requests/${encodeURIComponent(id)}/targets`, undefined, opts),
  listTokenEvents: (params, opts) => request('GET', `/api/token-events${query(params)}`, undefined, opts),
  listAuditLogs: (params, opts) => request('GET', `/api/audit-logs${query(params)}`, undefined, opts),
  listReports: (params, opts) => request('GET', `/api/reports${query(params)}`, undefined, opts),

  // Auth
  login: (key, opts) => request('POST', '/api/auth/login', { key }, opts),
  signIn: (credentials, opts) => request('POST', '/api/auth/login', credentials, opts),
  register: (body, opts) => request('POST', '/api/auth/register', body, opts),
  changePassword: (body) => request('POST', '/api/auth/password', body),
  startTOTP: () => request('POST', '/api/auth/totp/start', {}),
  confirmTOTP: (code) => request('POST', '/api/auth/totp/confirm', { code }),
  verifySession: (body) => request('POST', '/api/auth/verify', body),
  sessions: (opts) => request('GET', '/api/auth/sessions', undefined, opts),
  endOtherSessions: (devices) => request('POST', '/api/auth/sessions/end-others', { devices }),
  resetPassword: (id, logoutDevices) => request('POST', `/api/tenants/${encodeURIComponent(id)}/reset-password`, { logoutDevices }),
  resetTOTP: (id) => request('POST', `/api/tenants/${encodeURIComponent(id)}/reset-totp`, {}),
  alerts: (opts) => request('GET', '/api/admin/alerts', undefined, opts),
  alertsSeen: (upTo) => request('POST', '/api/admin/alerts/seen', { upTo }),

  // Shop. All amounts are whole cents.
  shop: (opts) => request('GET', '/api/shop', undefined, opts),
  levelSeen: (rank) => request('POST', '/api/shop/level/seen', { rank }),
  couponsSeen: (ids) => request('POST', '/api/shop/coupons/seen', { ids }),
  redeemLook: (code) => request('POST', '/api/shop/redeem/look', { code }),
  gifts: (opts) => request('GET', '/api/shop/gifts', undefined, opts),
  buyGift: (body) => request('POST', '/api/shop/gifts', body),
  editGiftCard: (id, card) => request('POST', `/api/shop/gifts/${encodeURIComponent(id)}/card`, { card }),
  coverGift: code => request('POST', '/api/gift/cover', { code }, { timeoutMs: 8000 }),
  reportGiftCard: (code, card) => request('POST', '/api/gift/report', { code, card }),
  returnGift: (id) => request('POST', `/api/shop/gifts/${encodeURIComponent(id)}/return`, {}),
  giftsOpen: (opts) => request('GET', '/api/gift', undefined, opts),
  lookGift: (code) => request('POST', '/api/gift/look', { code }),
  teams: (opts) => request('GET', '/api/shop/teams', undefined, opts),
  joinTeam: (body) => request('POST', '/api/shop/teams', body),
  lookTeam: (code, opts) => request('POST', '/api/shop/teams/look', { code }, opts),
  leaveTeam: (id, seat) => request('POST', `/api/shop/teams/${encodeURIComponent(id)}/leave`, { seat }),
  teamCover: (code, opts) => request('POST', '/api/team/look', { code }, opts),
  redeem: (code, idem) => request('POST', '/api/shop/redeem', { code, idem }),
  orders: (params, opts) => request('GET', `/api/shop/orders${query(params)}`, undefined, opts),
  placeOrder: (body) => request('POST', '/api/shop/orders', body),
  cancelOrder: (id) => request('POST', `/api/shop/orders/${encodeURIComponent(id)}/cancel`, {}),
  requestHelp: (id, text) => request('POST', `/api/shop/orders/${encodeURIComponent(id)}/help`, { text }),
  wallet: (params, opts) => request('GET', `/api/wallet${query(params)}`, undefined, opts),
  createTopup: (body) => request('POST', '/api/wallet/topups', body),
  topup: (no, opts) => request('GET', `/api/wallet/topups/${encodeURIComponent(no)}`, undefined, opts),
  checkTopup: (no) => request('POST', `/api/wallet/topups/${encodeURIComponent(no)}/check`, {}),
  invite: (opts) => request('GET', '/api/invite', undefined, opts),
  inviteSeen: (kind, steps) => request('POST', '/api/invite/seen', { kind, steps }),
  finance: (params, opts) => request('GET', '/api/admin/finance' + query(params), undefined, opts),
  saveFinance: (items) => request('POST', '/api/admin/finance', { items }),
  // Shop administration, path relative to /api/admin/shop.
  visits: (view, offset, opts) => request('GET', '/api/admin/churn?view=' + view + '&offset=' + offset, undefined, opts),
  visitAction: (id, action, version, opts) => request('POST', '/api/admin/churn/' + encodeURIComponent(id), { action, version }, opts),
  shopAdmin: (path = '', opts) => request('GET', '/api/admin/shop' + path, undefined, opts),
  shopChange: (method, path, body = {}) => request(method, '/api/admin/shop' + path, body),
  logout: (opts) => request('POST', '/api/auth/logout', {}, opts),
  me: (opts) => request('GET', '/api/auth/me', undefined, opts),
  state: (opts) => request('GET', '/api/state', undefined, opts),

  // Published desktop client (public; works before login)
  latestRelease: (opts) => request('GET', '/api/releases/latest', undefined, opts),

  // Exclusive preferences. Only platform sessions specify a tenant.
  setExclusiveCurrent: (id, deviceId, tenantId, opts) => request('POST', '/api/exclusive/current', { id, deviceId, tenantId }, opts),
  setExclusiveAutoSwitch: (enabled, tenantId, opts) => request('PUT', '/api/exclusive/auto-switch', { enabled, tenantId }, opts),

  // Account onboarding
  addExclusive: (body) => request('POST', '/api/admin/exclusive', body),
  authorizeExclusive: (id, body = {}) => request('POST', `/api/admin/exclusive/${encodeURIComponent(id)}/authorize`, body),
  startExclusivePKCE: (id, body) => request('POST', `/api/admin/exclusive/${encodeURIComponent(id)}/pkce/start`, body),
  startMoveToPool: (id, body) => request('POST', `/api/admin/exclusive/${encodeURIComponent(id)}/pool/start`, body),
  completeExclusivePKCE: (id, body) => request('POST', `/api/admin/exclusive/${encodeURIComponent(id)}/pkce/complete`, body),
  loginProgress: (id, opts) => request('GET', `/api/accounts/login/flows/${encodeURIComponent(id)}`, undefined, opts),
  lookupLogin: (requestId, opts) => request('POST', '/api/accounts/login/flows/lookup', { requestId }, opts),
  cancelLogin: (id) => request('POST', `/api/accounts/login/flows/${encodeURIComponent(id)}/cancel`, {}),
  checkExclusive: (id, { signal } = {}) => request('POST', `/api/admin/exclusive/${encodeURIComponent(id)}/check`, {}, { signal, timeoutMs: 75000 }),
  mailCodes: (known, opts) => request('GET', `/api/admin/mail-codes${query({ known })}`, undefined, opts),
  enterMailCode: (flow, code) => request('POST', `/api/admin/mail-codes/${encodeURIComponent(flow)}`, { code }),
  checkMailbox: (id, opts) => request('POST', `/api/admin/exclusive/${encodeURIComponent(id)}/mail-check`, {}, opts),
  editExclusive: (id, body) => request('PATCH', `/api/admin/exclusive/${encodeURIComponent(id)}/profile`, body),
  renewExclusiveLogin: (id, login) => request('POST', `/api/admin/exclusive/${encodeURIComponent(id)}/logins/${encodeURIComponent(login)}/renew`, {}, { timeoutMs: 45000 }),
  revokeExclusiveLogin: (id, login) => request('DELETE', `/api/admin/exclusive/${encodeURIComponent(id)}/logins/${encodeURIComponent(login)}`),
  clientLogin: () => request('GET', '/api/admin/client-login'),
  saveClientLogin: (body) => request('PUT', '/api/admin/client-login', body),
  announcements: (id, opts) => request('GET', '/api/announcements' + (id ? '?id=' + encodeURIComponent(id) : ''), undefined, opts),
  readAnnouncement: ({ id, revision }) => request('POST', '/api/announcements/read', { id, revision }),
  adminAnnouncements: (offset, opts) => request('GET', '/api/admin/announcements?offset=' + offset, undefined, opts),
  changeAnnouncement: body => request('POST', '/api/admin/announcements', body),
  openaiStatus: opts => request('GET', '/api/admin/openai-status', undefined, opts),
  changeOpenAIStatus: body => request('POST', '/api/admin/openai-status', body),
  clientUpdates: (opts) => request('GET', '/api/admin/client-updates', undefined, opts),
  pushClientUpdate: (build, to, untested = false) => request('POST', '/api/admin/client-updates/push', { build, to, untested }),
  holdClientUpdate: () => request('POST', '/api/admin/client-updates/hold', {}),
  assignExclusive: (id, tenantId, validDays) => request('POST', `/api/admin/exclusive/${encodeURIComponent(id)}/assign`, { tenantId, validDays }),
  startDeviceLogin: (payload, opts) => request('POST', '/api/accounts/login/device/start', payload, opts),
  startPKCE: (payload, opts) => request('POST', '/api/accounts/login/pkce/start', payload, opts),
  completePKCE: (payload, opts) => request('POST', '/api/accounts/login/pkce/complete', payload, opts),
  importAccounts: (payload, opts) => request('POST', '/api/accounts/import', payload, opts),

  // Account maintenance
  updateAccount: (id, payload, opts) => request('PATCH', `/api/accounts/${encodeURIComponent(id)}`, payload, opts),
  refreshAccount: (id, opts) => request('POST', `/api/accounts/${encodeURIComponent(id)}/refresh`, {}, opts),
  checkAccountUsage: (id, opts) => request('POST', `/api/accounts/${encodeURIComponent(id)}/check-usage`, {}, opts),
  checkAllUsage: (force = false, opts) => request('POST', '/api/accounts/check-usage', { force }, opts),
  markAccountLost: (id, reason, opts) => request('POST', `/api/accounts/${encodeURIComponent(id)}/mark-lost`, { reason }, opts),
  previewAccountDeletion: (id, opts) => request('GET', `/api/accounts/${encodeURIComponent(id)}/deletion`, undefined, opts),
  confirmAccountDeletion: (id, payload, opts) => request('POST', `/api/accounts/${encodeURIComponent(id)}/deletion`, payload, opts),
  accountDeletions: (params, opts) => request('GET', `/api/account-deletions${query(params)}`, undefined, opts),
  probeAccount: (id, deep = true, opts) => request('POST', `/api/accounts/${encodeURIComponent(id)}/probe`, { deep }, { timeoutMs: 90000, ...opts }),

  // Tenants & Pools
  createTenant: (payload, opts) => request('POST', '/api/tenants', payload, opts),
  updateTenant: (id, payload, opts) => request('PATCH', `/api/tenants/${encodeURIComponent(id)}`, payload, opts),
  createPool: (payload, opts) => request('POST', '/api/pools', payload, opts),
  updatePool: (id, payload, opts) => request('PATCH', `/api/pools/${encodeURIComponent(id)}`, payload, opts),
  deletePool: (id, opts) => request('DELETE', `/api/pools/${encodeURIComponent(id)}${query({ expectedDigest: opts?.expectedDigest })}`, undefined, opts),

  // Devices
  revokeDevice: (id, reason, opts) => request('POST', `/api/devices/${encodeURIComponent(id)}/revoke`, { reason }, opts),

  // Grants & Leases
  createGrant: (payload, opts) => request('POST', '/api/grants', payload, opts),
  releaseGrant(id, { force = false, expectedStatus, ...opts } = {}) {
    return request('POST', `/api/grants/${encodeURIComponent(id)}/release`, { force, expectedStatus }, opts);
  },
  rotateGrant: (id, targetAccountId = '', { expectedStatus, ...opts } = {}) =>
    request('POST', `/api/grants/${encodeURIComponent(id)}/rotate`, { targetAccountId, expectedStatus }, opts),

  // Managed-pool swap requests
  requestSwap: (reason = '', tenantId = '', opts) => request('POST', '/api/swap-requests', { reason, tenantId }, { timeoutMs: 90000, ...opts }),
  approveSwap: (id, targetAccountId = '', note = '', opts) => request('POST', `/api/swap-requests/${encodeURIComponent(id)}/approve`, { targetAccountId, note }, { timeoutMs: 90000, ...opts }),
  rejectSwap: (id, note = '', opts) => request('POST', `/api/swap-requests/${encodeURIComponent(id)}/reject`, { note }, opts),

  // Personal A-mode budgets are distinct from an account's upstream limits.
  budgetReview: (tenantId, reviewId, opts) => request('GET', `/api/budgets${query({ tenantId, reviewId })}`, undefined, opts),
  budgets: (tenantId, opts) => request('GET', `/api/budgets${query({ tenantId })}`, undefined, opts),
  saveBudget: (payload, opts) => request('POST', '/api/admin/budgets', payload, opts),
  refreshBudgetRadar: () => request('POST', '/api/admin/budgets/refresh-radar', {}),
  retryBudgetStartup: (deviceId, firstAt) => request('POST', '/api/admin/budgets/retry-start', { deviceId, firstAt }),
  calibrateBudget: (payload, opts) => request('POST', '/api/admin/budgets/calibrate', payload, opts),

  // Observed token usage (on demand; never part of /api/state polling).
  // params: { from, to, tz, granularity, includeEstimated, tenantId, accountId, deviceId, by }
  usageSummary: (params, opts) => request('GET', `/api/usage/summary${query(params)}`, undefined, opts),
  usageSeries: (params, opts) => request('GET', `/api/usage/series${query(params)}`, undefined, opts),
  usageBreakdown: (params, opts) => request('GET', `/api/usage/breakdown${query(params)}`, undefined, opts),
  usageDevices: (params, opts) => request('GET', `/api/usage/devices${query(params)}`, undefined, opts),
  // Upstream quota percentages (platform only). Never mixed with token counts.
  accountQuotaHistory: (accountId, params, opts) =>
    request('GET', `/api/admin/accounts/${encodeURIComponent(accountId)}/quota-history${query(params)}`, undefined, opts),
  eraseTenantUsage: (tenantId, opts) =>
    request('POST', `/api/admin/tenants/${encodeURIComponent(tenantId)}/usage/erase`, {}, { timeoutMs: 90000, ...opts }),

  // Observed exit addresses (platform only, never part of /api/state).
  // poll marks an automatic refresh of a page that is already open.
  egressCurrent: (params, opts) => request('GET', `/api/admin/egress/current${query(params)}`, undefined, opts),
  egressHistory: (params, opts) => request('GET', `/api/admin/egress/history${query(params)}`, undefined, opts),
  egressViews: (opts) => request('GET', '/api/admin/egress/views', undefined, opts),
  ipOverview: (params, opts) => request('GET', `/api/admin/ip/overview${query(params)}`, undefined, opts),
  ipChanges: (params, opts) => request('GET', `/api/admin/ip/changes${query(params)}`, undefined, opts),
  ipAddress: (ip, opts) => request('GET', `/api/admin/ip/address${query({ ip })}`, undefined, opts),
  ipRaw: (id, opts) => request('GET', `/api/admin/ip/raw${query({ id })}`, undefined, opts),
  ipLookup: (ip, opts) => request('POST', '/api/admin/ip/lookup', { ip }, { timeoutMs: 45000, ...opts }),
  ipPreview: (rules, opts) => request('POST', '/api/admin/ip/rules/preview', rules, opts),
  ipSaveRules: (rules, confirm, opts) => request('PUT', '/api/admin/ip/rules', { ...rules, confirm }, opts),
  ipConfirm: (deviceIds, opts) => request('POST', '/api/admin/ip/confirm', { deviceIds }, opts),
  ipPass: (tenantId, days, opts) => request('PUT', `/api/admin/ip/passes/${encodeURIComponent(tenantId)}`, { days }, opts),
  ipUnpass: (tenantId, opts) => request('DELETE', `/api/admin/ip/passes/${encodeURIComponent(tenantId)}`, undefined, opts),
  // A customer goes on with an address of a low score, see docs/ip-quality.
  ipContinue: (input, opts) => request('POST', '/api/ip/continue', input, opts),
};

// One manager per independent request stream. Identity matters even for A → B → A.
export function createLatestRequest() {
  let current, controller;
  let version = 0;
  function abort() {
    current = null;
    controller?.abort();
  }
  return {
    next(key) {
      abort();
      controller = new AbortController();
      current = Object.freeze({ key, version: ++version, signal: controller.signal });
      return current;
    },
    isCurrent: token => !!token && token === current && !token.signal.aborted,
    abort,
  };
}

// sentMs and recvMs must come from the same timer. The server sampled its
// clock somewhere inside that interval. No assumption of symmetric latency.
export function createServerClock({ monotonic = () => performance.now(), wall = Date.now } = {}) {
  let sample;
  function reading() {
    if (!sample) return { time: wall(), error: Infinity };
    const elapsed = Math.max(0, monotonic() - sample.tick);
    const drift = wall() - sample.wall - elapsed;
    // A sleeping monotonic clock and a wall-clock jump are indistinguishable.
    // Widen the band until the next sample; never resurrect an expired value.
    sample.drift = Math.max(sample.drift, Math.abs(drift) > 1000 ? Math.abs(drift) : 0);
    sample.elapsed = Math.max(sample.elapsed, elapsed, drift > 1000 ? elapsed + drift : 0);
    return { time: sample.mid + sample.elapsed, error: sample.error + sample.drift };
  }
  return {
    record(serverTimeISO, sentMs, recvMs) {
      const stamp = Date.parse(serverTimeISO);
      if (![stamp, sentMs, recvMs].every(Number.isFinite) || recvMs < sentMs ||
          (sample && (stamp < sample.stamp || sentMs < sample.sentMs))) return false;
      const half = (recvMs - sentMs) / 2;
      // Reject a delayed sample wholly behind our previous lower bound.
      const previous = reading();
      if (stamp + 2 * half + 1 < previous.time - previous.error) return false;
      const mid = stamp + half;
      sample = { stamp, sentMs, mid, error: half, tick: monotonic(), wall: wall(), elapsed: 0, drift: 0 };
      return true;
    },
    now: () => reading().time,
    uncertaintyMs: () => reading().error,
    inBand(deadlineMs) {
      const { time, error } = reading();
      return Math.abs(deadlineMs - time) <= error;
    },
  };
}

// Coalesce invalidated snapshots into a follow-up. Only the most recent
// refresh caller can claim adoption, even when callers share a fetch loop.
// A page that was hidden or slept is only old: wake() reads again and forgets
// what failed before. slow means that a read has been out for slowMs, and
// lasts until one succeeds.
export function createStatePoller({
  canPoll = () => true, onSnapshot, onError, onStatusChange, clock,
  interval = () => 8000, staleMs = 24000, slowMs = 10000, loadState = api.state,
}) {
  let version = 0;
  let session;
  const initial = () => ({ lastSyncedAt: null, consecutiveFailures: 0, slow: false, stale: true, offline: false, lastError: null });
  let status = initial();
  function publish(next) {
    status = next;
    onStatusChange?.({ ...status });
  }
  // A timer is always due soon. A minute overdue, the computer slept, with or
  // without the page hidden.
  function arm(s, ms, fn) {
    clearTimeout(s.timer);
    s.due = Date.now() + ms;
    s.timer = setTimeout(fn, ms);
  }
  const slept = s => Date.now() > s.due + 60000;
  function calm() {
    if (status.consecutiveFailures || status.slow) publish({ ...status, consecutiveFailures: 0, slow: false, offline: false });
  }
  function schedule(s) {
    if (s !== session) return;
    arm(s, interval(), () => {
      if (slept(s)) calm();
      if (canPoll()) refresh(true);
      else schedule(s);
    });
  }
  // Counts the seconds that somebody could have waited, not those asleep.
  function watch(s, out = 0) {
    arm(s, 1000, () => {
      if (slept(s)) { wake(); return; }
      if (out + 1000 >= slowMs && !status.slow) publish({ ...status, slow: true });
      watch(s, out + 1000);
    });
  }
  function wake() {
    const s = session;
    calm();
    if (!s) return;
    if (!s.flight) { if (canPoll()) refresh(true); return; }
    watch(s); // the time before does not count
    // A read ends by itself after half a minute. One that is older slept, and
    // nothing may ever answer it: it is asked again for whoever waits for it.
    // Any other gets its time, however often somebody comes and goes.
    if (!canPoll() || Date.now() - s.read.at < 40000) return;
    s.read.again = true;
    s.read.abort();
  }
  async function load(s) {
    while (session === s) {
      const seq = version;
      const sent = performance.now();
      const read = s.read = Object.assign(new AbortController(), { at: Date.now() });
      watch(s);
      try {
        const snap = await loadState({ signal: read.signal });
        if (seq !== version || read.again) continue;
        const received = performance.now();
        const calibrated = clock?.record(snap.serverTime, sent, received);
        const adopted = calibrated !== false && onSnapshot(snap, { version: seq, sentMs: sent, recvMs: received }) !== false;
        if (seq !== version) continue;
        if (adopted) {
          clearTimeout(s.expiry);
          s.expiry = setTimeout(() => {
            if (session === s && !status.stale) publish({ ...status, stale: true });
          }, staleMs);
          publish({ ...initial(), lastSyncedAt: Date.now(), stale: false });
        } else calm(); // the server answers
        if (seq === version) return { adopted, version: seq, ok: true, error: null };
      } catch (error) {
        if (seq !== version || read.again) continue;
        if (slept(s)) calm();
        const failures = status.consecutiveFailures + 1;
        publish({ ...status, stale: true, offline: error.status === 0 || globalThis.navigator?.onLine === false,
          consecutiveFailures: failures, lastError: error });
        if (s.report || (!onStatusChange && failures === 2)) onError?.(error);
        if (seq === version) return { adopted: false, version: seq, ok: false, error };
      }
    }
  }
  async function refresh(silent = false) {
    const s = session;
    const seq = ++version;
    const skipped = { adopted: false, version: seq, ok: false, error: null };
    if (!s) return skipped;
    if (!s.flight) clearTimeout(s.timer);
    if (!silent) s.report = true;
    s.flight ??= load(s);
    let result = await s.flight;
    if (s !== session || seq !== version) return skipped;
    // A refresh can arrive between load resolving and this continuation.
    if (result.version !== seq) {
      s.flight = load(s);
      result = await s.flight;
      if (s !== session || seq !== version) return skipped;
    }
    s.flight = null;
    s.report = false;
    schedule(s);
    return result;
  }
  function stop() {
    const s = session;
    if (!s) return;
    session = null;
    version++;
    clearTimeout(s.timer);
    clearTimeout(s.expiry);
    status = initial();
    s.read?.abort();
  }
  function start() {
    stop();
    session = {};
    schedule(session);
  }
  return { start, stop, refresh, wake, get status() { return { ...status }; } };
}
