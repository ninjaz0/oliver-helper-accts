// Shared REST client for Oliver ACCTS Control Plane & Customer Portal.
// Strict CSP safe, same-origin HttpOnly cookies, zero secret storage in browser.

export class APIError extends Error {
  constructor(message, status) {
    super(message || '请求失败');
    this.name = 'APIError';
    this.status = status;
  }
}

async function request(method, path, body) {
  const opts = {
    method,
    credentials: 'same-origin',
    headers: { Accept: 'application/json' },
  };
  if (body !== undefined) {
    opts.headers['Content-Type'] = 'application/json';
    opts.body = JSON.stringify(body);
  }
  let res;
  try {
    res = await fetch(path, opts);
  } catch {
    throw new APIError('无法连接到服务器，请检查服务是否已启动', 0);
  }
  let data = null;
  const text = await res.text();
  if (text) {
    try {
      data = JSON.parse(text);
    } catch {
      data = null;
    }
  }
  if (!res.ok) {
    const msg = (data && data.error) || `请求失败 (${res.status})`;
    throw new APIError(msg, res.status);
  }
  return data || {};
}

export const api = {
  // Auth
  login: (key) => request('POST', '/api/auth/login', { key }),
  logout: () => request('POST', '/api/auth/logout', {}),
  me: () => request('GET', '/api/auth/me'),
  state: () => request('GET', '/api/state'),

  // Account onboarding
  startDeviceLogin: (payload) => request('POST', '/api/accounts/login/device/start', payload),
  pollDeviceLogin: (flowId) => request('GET', `/api/accounts/login/device/${encodeURIComponent(flowId)}`),
  cancelDeviceLogin: (flowId) => request('POST', `/api/accounts/login/device/${encodeURIComponent(flowId)}/cancel`, {}),
  startPKCE: (payload) => request('POST', '/api/accounts/login/pkce/start', payload),
  completePKCE: (payload) => request('POST', '/api/accounts/login/pkce/complete', payload),
  importAccounts: (payload) => request('POST', '/api/accounts/import', payload),

  // Account maintenance
  updateAccount: (id, payload) => request('PATCH', `/api/accounts/${encodeURIComponent(id)}`, payload),
  refreshAccount: (id) => request('POST', `/api/accounts/${encodeURIComponent(id)}/refresh`, {}),
  checkAccountUsage: (id) => request('POST', `/api/accounts/${encodeURIComponent(id)}/check-usage`, {}),
  markAccountLost: (id, reason) => request('POST', `/api/accounts/${encodeURIComponent(id)}/mark-lost`, { reason }),
  deleteAccount: (id) => request('DELETE', `/api/accounts/${encodeURIComponent(id)}`),

  // Tenants & Pools
  createTenant: (payload) => request('POST', '/api/tenants', payload),
  updateTenant: (id, payload) => request('PATCH', `/api/tenants/${encodeURIComponent(id)}`, payload),
  rotateTenantKey: (id) => request('POST', `/api/tenants/${encodeURIComponent(id)}/rotate-key`, {}),
  createPool: (payload) => request('POST', '/api/pools', payload),
  updatePool: (id, payload) => request('PATCH', `/api/pools/${encodeURIComponent(id)}`, payload),
  deletePool: (id) => request('DELETE', `/api/pools/${encodeURIComponent(id)}`),

  // Devices & Enrollment Codes
  createCode: (payload) => request('POST', '/api/codes', payload),
  revokeDevice: (id, reason) => request('POST', `/api/devices/${encodeURIComponent(id)}/revoke`, { reason }),

  // Grants & Leases
  createGrant: (payload) => request('POST', '/api/grants', payload),
  releaseGrant: (id, force = false) => request('POST', `/api/grants/${encodeURIComponent(id)}/release`, { force }),
  rotateGrant: (id, targetAccountId = '') => request('POST', `/api/grants/${encodeURIComponent(id)}/rotate`, { targetAccountId }),
};
