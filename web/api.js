// Shared REST client for Oliver ACCTS Control Plane & Customer Portal.
// Strict CSP safe, same-origin HttpOnly cookies, zero secret storage in browser.

export class APIError extends Error {
  constructor(message, status, data) {
    super(message || '请求失败');
    this.name = 'APIError';
    this.status = status;
    this.reason = data?.reason;
    this.flow = data?.flow;
  }
}

let unauthorizedHandler = null;
let announceSessionChange = () => {};

// Cookies are shared by tabs, including across the portal and admin console.
// Signal only the event. Never send credentials or an identity to another tab.
export function watchSessionChanges(clearView) {
  const key = 'accts-session-change';
  const invalidate = () => {
    clearView();
    window.location.reload();
  };
  let channel;
  try {
    if (typeof window.BroadcastChannel === 'function') channel = new window.BroadcastChannel(key);
  } catch { /* Fall through to the storage event when messaging is unavailable. */ }
  if (channel) {
    channel.onmessage = invalidate;
    announceSessionChange = () => channel.postMessage('changed');
  } else {
    window.addEventListener('storage', (e) => {
      if (e.key === key && e.newValue) invalidate();
    });
    announceSessionChange = () => {
      try {
        localStorage.setItem(key, 'changed');
        localStorage.removeItem(key);
      } catch { /* Browser storage may be disabled. */ }
    };
  }
  window.addEventListener('pageshow', (event) => {
    if (event.persisted) invalidate();
  });
}

export function setUnauthorizedHandler(fn) {
  unauthorizedHandler = fn;
}

async function request(method, path, body, { signal, timeoutMs = 30000 } = {}) {
  const controller = new AbortController();
  const opts = {
    method,
    credentials: 'same-origin',
    headers: { Accept: 'application/json' },
    signal: controller.signal,
  };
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
    if (res.status === 401 && path !== '/api/auth/login' && path !== '/api/auth/logout') {
      unauthorizedHandler?.();
      // Session cleanup may abort the request before its body can be read.
      throw new APIError('会话已过期，请重新登录', 401);
    }
    if (res.ok) {
      const type = res.headers.get('Content-Type')?.split(';')[0].trim().toLowerCase();
      if (type !== 'application/json') {
        throw new APIError('服务端未返回 application/json 响应', res.status);
      }
    }

    const text = await res.text();
    let data;
    try {
      data = JSON.parse(text);
    } catch {
      if (res.ok) throw new APIError('服务端返回的 JSON 无效', res.status);
    }
    if (!res.ok) {
      throw new APIError(data?.error || `请求失败 (${res.status})`, res.status, data);
    }
    if (path === '/api/auth/login' || path === '/api/auth/logout') announceSessionChange();
    return data;
  } catch (err) {
    if (err instanceof APIError) throw err;
    if (controller.signal.aborted) {
      throw new APIError(signal?.aborted ? '请求已取消' : '请求超时，请重试', 0);
    }
    throw new APIError('无法连接到服务器，请检查服务是否已启动', 0);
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
  errorLogs: (path, method = 'GET', body) => request(method, `/api/${path}`, body),
  // Auth
  login: (key, opts) => request('POST', '/api/auth/login', { key }, opts),
  loginCredentials: (username, password, opts) => request('POST', '/api/auth/login', { username, password }, opts),
  logout: (opts) => request('POST', '/api/auth/logout', {}, opts),
  me: (opts) => request('GET', '/api/auth/me', undefined, opts),
  state: (opts) => request('GET', '/api/state', undefined, opts),

  // Published desktop client (public; works before login)
  latestRelease: (opts) => request('GET', '/api/releases/latest', undefined, opts),

  // Exclusive preferences. Only platform sessions specify a tenant.
  setExclusiveCurrent: (id, deviceId, tenantId) => request('POST', '/api/exclusive/current', { id, deviceId, tenantId }),
  setExclusiveAutoSwitch: (enabled, tenantId) => request('PUT', '/api/exclusive/auto-switch', { enabled, tenantId }),

  // Account onboarding
  addExclusive: (body) => request('POST', '/api/admin/exclusive', body),
  authorizeExclusive: (id, body = {}) => request('POST', `/api/admin/exclusive/${encodeURIComponent(id)}/authorize`, body),
  startExclusivePKCE: (id, body) => request('POST', `/api/admin/exclusive/${encodeURIComponent(id)}/pkce/start`, body),
  completeExclusivePKCE: (id, body) => request('POST', `/api/admin/exclusive/${encodeURIComponent(id)}/pkce/complete`, body),
  loginProgress: (id, opts) => request('GET', `/api/accounts/login/flows/${encodeURIComponent(id)}`, undefined, opts),
  lookupLogin: (requestId, opts) => request('POST', '/api/accounts/login/flows/lookup', { requestId }, opts),
  cancelLogin: (id) => request('POST', `/api/accounts/login/flows/${encodeURIComponent(id)}/cancel`, {}),
  checkExclusive: (id, { signal } = {}) => request('POST', `/api/admin/exclusive/${encodeURIComponent(id)}/check`, {}, { signal, timeoutMs: 75000 }),
  assignExclusive: (id, tenantId, sampleId) => request('POST', `/api/admin/exclusive/${encodeURIComponent(id)}/assign`, { tenantId, sampleId }),
  startDeviceLogin: (payload, opts) => request('POST', '/api/accounts/login/device/start', payload, opts),
  pollDeviceLogin: (flowId, opts) => request('GET', `/api/accounts/login/device/${encodeURIComponent(flowId)}`, undefined, opts),
  cancelDeviceLogin: (flowId, opts) => request('POST', `/api/accounts/login/device/${encodeURIComponent(flowId)}/cancel`, {}, opts),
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
  deletePool: (id, opts) => request('DELETE', `/api/pools/${encodeURIComponent(id)}`, undefined, opts),

  // Devices
  revokeDevice: (id, reason, opts) => request('POST', `/api/devices/${encodeURIComponent(id)}/revoke`, { reason }, opts),

  // Grants & Leases
  createGrant: (payload, opts) => request('POST', '/api/grants', payload, opts),
  releaseGrant: (id, force = false, opts) => request('POST', `/api/grants/${encodeURIComponent(id)}/release`, { force }, opts),
  rotateGrant: (id, targetAccountId = '', opts) => request('POST', `/api/grants/${encodeURIComponent(id)}/rotate`, { targetAccountId }, opts),

  // Managed-pool swap requests
  requestSwap: (reason = '', tenantId = '', opts) => request('POST', '/api/swap-requests', { reason, tenantId }, { timeoutMs: 90000, ...opts }),
  approveSwap: (id, targetAccountId = '', note = '', opts) => request('POST', `/api/swap-requests/${encodeURIComponent(id)}/approve`, { targetAccountId, note }, { timeoutMs: 90000, ...opts }),
  rejectSwap: (id, note = '', opts) => request('POST', `/api/swap-requests/${encodeURIComponent(id)}/reject`, { note }, opts),

  // Personal A-mode budgets are distinct from an account's upstream limits.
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
  egressViews: ({ summary, ...opts } = {}) => request('GET', '/api/admin/egress/views' + (summary ? '?summary=1' : ''), undefined, opts),
};

// A refresh requested during a fetch (e.g. after a mutation) invalidates that
// snapshot. Coalesce all such requests into one follow-up before polling again.
export function createStatePoller({ canPoll, onSnapshot, onError }) {
  let requestSeq = 0;
  let inFlight = null;
  let controller = null;
  let timer;
  let reportErrors = false;

  function schedule() {
    timer = setTimeout(() => {
      if (canPoll()) refresh(true);
      else schedule();
    }, 8000);
  }

  async function load(signal) {
    let seq;
    do {
      seq = requestSeq;
      try {
        const snap = await api.state({ signal });
        if (seq === requestSeq) onSnapshot(snap);
      } catch (err) {
        if (seq === requestSeq && reportErrors) onError(err);
      }
    } while (!signal.aborted && seq !== requestSeq);

    if (!signal.aborted) {
      inFlight = null;
      reportErrors = false;
      schedule();
    }
  }

  function refresh(silent = false) {
    if (!controller) return;
    clearTimeout(timer);
    requestSeq++;
    if (!silent) reportErrors = true;
    inFlight ??= load(controller.signal);
    return inFlight;
  }

  function stop() {
    clearTimeout(timer);
    requestSeq++;
    controller?.abort();
    controller = null;
    inFlight = null;
    reportErrors = false;
  }

  function start() {
    stop();
    controller = new AbortController();
    schedule();
  }

  return { start, stop, refresh };
}
