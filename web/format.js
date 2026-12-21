// Shared formatting, DOM helpers, clipboard, and toast utilities.

export function esc(str) {
  return String(str ?? '')
    .replaceAll('&', '&amp;')
    .replaceAll('<', '&lt;')
    .replaceAll('>', '&gt;')
    .replaceAll('"', '&quot;')
    .replaceAll("'", '&#39;');
}

export function fmtDateTime(iso) {
  if (!iso) return '—';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '—';
  const pad = (n) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

export function fmtRelative(iso, nowMs = Date.now()) {
  if (!iso) return '从未';
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return '—';
  const diffSec = Math.round((nowMs - t) / 1000);
  if (diffSec < 10 && diffSec >= -10) return '刚刚';
  if (diffSec > 0) {
    if (diffSec < 60) return `${diffSec} 秒前`;
    const min = Math.floor(diffSec / 60);
    if (min < 60) return `${min} 分钟前`;
    const hr = Math.floor(min / 60);
    if (hr < 24) return `${hr} 小时前`;
    return `${Math.floor(hr / 24)} 天前`;
  }
  return fmtRemaining(iso, nowMs);
}

export function deviceStatusText(device) {
  if (device.status === 'revoked') return '已吊销';
  if (!device.online) {
    const suffix = device.localState === 'unconfirmed' ? ' · 本机状态未确认' : '';
    return `离线 (${fmtRelative(device.lastSeenAt)})${suffix}`;
  }
  if (!device.hosting) {
    switch (device.localState) {
      case 'stopped_cleanup': return '在线 · 云端已停用，本机待清理';
      case 'cleanup': return '在线 · 本机待清理';
      case 'switching': return '在线 · 等待切换';
      case 'conflict': return '在线 · 本机登录待核对';
      case 'unconfirmed': return '在线 · 本机状态未确认';
      case 'installed': return '在线 · 托管连接中断';
    }
  }
  if (device.hosting == null) return '在线';
  return device.hosting ? '在线 · 托管中' : '在线 · 未托管';
}

export function fmtRemaining(iso, nowMs = Date.now()) {
  if (!iso) return '永久';
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return '—';
  const sec = Math.floor((t - nowMs) / 1000);
  if (sec <= 0) return '已过期';
  if (sec < 60) return `剩 ${sec} 秒`;
  const min = Math.floor(sec / 60);
  if (min < 60) return `剩 ${min} 分钟`;
  const hr = Math.floor(min / 60);
  const remMin = min % 60;
  if (hr < 48) return remMin > 0 ? `剩 ${hr} 小时 ${remMin} 分` : `剩 ${hr} 小时`;
  const days = Math.floor(hr / 24);
  const remHr = hr % 24;
  return remHr > 0 ? `剩 ${days} 天 ${remHr} 小时` : `剩 ${days} 天`;
}

// Local calendar date (YYYY-MM-DD) for an RFC3339 instant, as used by <input type="date">.
export function fmtDate(iso) {
  if (!iso) return '';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '';
  const pad = (n) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
}

// Human file size, e.g. 12.4 MB / 380 KB.
export function fmtBytes(n) {
  const v = Number(n);
  if (!Number.isFinite(v) || v <= 0) return '—';
  const units = ['B', 'KB', 'MB', 'GB'];
  let x = v;
  let i = 0;
  while (x >= 1024 && i < units.length - 1) {
    x /= 1024;
    i++;
  }
  return `${i === 0 ? Math.round(x) : x >= 100 ? Math.round(x) : x.toFixed(1)} ${units[i]}`;
}

// End of the given local calendar day (23:59:59) as RFC3339, so a date picked
// in UTC+8 is not shifted by the timezone offset. '' stays '' (permanent).
export function endOfLocalDayISO(dateStr) {
  const m = /^(\d{4})-(\d{2})-(\d{2})$/.exec(dateStr || '');
  if (!m) return '';
  return new Date(Number(m[1]), Number(m[2]) - 1, Number(m[3]), 23, 59, 59).toISOString();
}

// Pool entitlement status: 永久 / 已过期 / 剩 X 天 (within 30 days) / 至 YYYY-MM-DD.
export function fmtPoolExpiry(iso, nowMs = Date.now()) {
  if (!iso) return { label: '永久', cls: 'badge--success', expired: false };
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return { label: '—', cls: 'badge--neutral', expired: false };
  if (t <= nowMs) return { label: '已过期', cls: 'badge--danger', expired: true };
  const days = (t - nowMs) / 86400000;
  if (days <= 30) {
    const label = days >= 2 ? `剩 ${Math.floor(days)} 天` : fmtRemaining(iso, nowMs);
    return { label, cls: days <= 7 ? 'badge--warn' : 'badge--brand', expired: false };
  }
  return { label: `至 ${fmtDate(iso)}`, cls: 'badge--brand', expired: false };
}

export function shortID(s, len = 12) {
  if (!s) return '—';
  return s.length > len ? `${s.slice(0, len)}…` : s;
}

export function dispatchModeMeta(dispatchMode) {
  if (dispatchMode === 'lease') return { label: 'B 独占', cls: 'badge--success' };
  if (dispatchMode === 'share') return { label: 'A 共享', cls: 'badge--brand' };
  // Never present an unknown value as "A / B": an account is dispatchable in exactly one mode.
  return { label: '未分类', cls: 'badge--warn' };
}

export function accountModeMeta(mode) {
  switch (mode) {
    case 'idle':
      return { label: '空闲', cls: 'badge--neutral' };
    case 'shared':
      return { label: 'A 共享中', cls: 'badge--brand' };
    case 'leased':
      return { label: 'B 独占中', cls: 'badge--success' };
    case 'needs_relogin':
      return { label: '需重登', cls: 'badge--warn' };
    case 'lease_lost':
      return { label: '失联', cls: 'badge--danger' };
    default:
      return { label: mode || '未知', cls: 'badge--neutral' };
  }
}

export function grantKindMeta(kind) {
  if (kind === 'lease') return { label: 'B 独占', cls: 'badge--success' };
  return { label: 'A 共享', cls: 'badge--brand' };
}

// Customer-portal variant: dispatch modes are never shown to end users.
export function portalAccountModeMeta(mode) {
  if (mode === 'shared') return { label: '使用中', cls: 'badge--brand' };
  if (mode === 'leased') return { label: '使用中', cls: 'badge--success' };
  return accountModeMeta(mode);
}

// Account health from the three-level probe (admin wording).
export function healthMeta(status) {
  switch (status) {
    case 'rate_limited':
      return { label: '限流', cls: 'badge--warn' };
    case 'downgraded':
      return { label: '降级', cls: 'badge--warn' };
    case 'banned':
      return { label: '封禁', cls: 'badge--danger' };
    case 'auth_invalid':
      return { label: '失效', cls: 'badge--danger' };
    case 'probe_error':
      return { label: '探测异常', cls: 'badge--neutral' };
    default:
      return { label: '健康', cls: 'badge--success' };
  }
}

// Customer-portal health wording: only states that matter to the user.
export function portalHealthMeta(status) {
  switch (status) {
    case 'rate_limited':
      return { label: '限流中', cls: 'badge--warn' };
    case 'downgraded':
      return { label: '会员已降级', cls: 'badge--warn' };
    case 'banned':
    case 'auth_invalid':
      return { label: '账号异常', cls: 'badge--danger' };
    default:
      return null;
  }
}

export function accessModeLabel(mode) {
  if (mode === 'single') return '固定单账号';
  if (mode === 'pool_managed') return '托管号池';
  return '自选号池';
}

export function probeLevelLabel(level) {
  return { l1_refresh: 'L1', l2_usage: 'L2', l3_responses: 'L3' }[level] || '';
}

export function swapStatusMeta(status) {
  switch (status) {
    case 'pending':
      return { label: '待审批', cls: 'badge--warn' };
    case 'auto_approved':
      return { label: '自动换号', cls: 'badge--brand' };
    case 'approved':
      return { label: '已批准', cls: 'badge--success' };
    case 'rejected':
      return { label: '已驳回', cls: 'badge--neutral' };
    case 'failed':
      return { label: '失败', cls: 'badge--danger' };
    default:
      return { label: status || '—', cls: 'badge--neutral' };
  }
}

export function swapSourceLabel(source) {
  return { user_portal: '门户', user_client: '客户端', background_silent: '后台体检' }[source] || source || '—';
}

export function grantStatusMeta(status) {
  switch (status) {
    case 'active':
      return { label: '生效', cls: 'badge--success' };
    case 'standby':
      return { label: '待命', cls: 'badge--neutral' };
    case 'returning':
      return { label: '归还中', cls: 'badge--warn' };
    case 'revoked':
      return { label: '已收回', cls: 'badge--neutral' };
    case 'expired':
      return { label: '已过期', cls: 'badge--neutral' };
    default:
      return { label: status || '—', cls: 'badge--neutral' };
  }
}

export function eventKindLabel(kind) {
  const map = {
    login: '登录',
    import: '导入',
    relogin: '重登',
    refresh: '续签',
    push: '下发',
    upload: '回传',
    lease_start: '移交',
    lease_return: '归还',
    wipe: '清除',
    revoke: '吊销',
    error: '异常',
  };
  return map[kind] || kind;
}

export function fmtOwner(owner, devicesById) {
  if (!owner || owner === 'server') {
    return { text: '服务端', cls: 'owner--server' };
  }
  if (owner === 'none') {
    return { text: '待重登', cls: 'owner--none' };
  }
  if (owner.startsWith('device:')) {
    const did = owner.slice('device:'.length);
    const dev = devicesById && devicesById.get(did);
    return { text: dev ? dev.name : shortID(did, 10), cls: 'owner--device' };
  }
  return { text: owner, cls: 'owner--none' };
}

export function renderQuotaMini(quota, loading = false) {
  if (!quota) {
    return loading ? '<span class="muted">刷新中…</span>' : '<span class="muted">—</span>';
  }
  const p5 = Math.max(0, Math.min(100, Number(quota.primaryUsedPercent || 0)));
  const p7 = Math.max(0, Math.min(100, Number(quota.secondaryUsedPercent || 0)));
  const barCls = (pct) => (pct >= 90 ? 'meter--danger' : pct >= 70 ? 'meter--warn' : 'meter--brand');
  const limitTag = quota.limitReached ? '<span class="badge badge--danger">限流中</span>' : '';
  const creditText = quota.hasCredits
    ? `<span class="quota-credit">余额 ${quota.unlimited ? '无限' : esc(quota.balance || '0')}</span>`
    : '';
  return `
    <div class="quota-stack">
      <div class="quota-row">
        <span class="quota-label">5h</span>
        <progress class="meter ${barCls(p5)}" max="100" value="${p5.toFixed(0)}"></progress>
        <span class="quota-val num">${p5.toFixed(0)}%</span>
      </div>
      <div class="quota-row">
        <span class="quota-label">7d</span>
        <progress class="meter ${barCls(p7)}" max="100" value="${p7.toFixed(0)}"></progress>
        <span class="quota-val num">${p7.toFixed(0)}%</span>
      </div>
      ${limitTag || creditText ? `<div class="quota-foot">${limitTag}${creditText}</div>` : ''}
    </div>
  `;
}

function parseWebURL(raw) {
  if (typeof raw !== 'string' || !/^https?:\/\/[^/?#]/i.test(raw) || /[\s\\\x00-\x1f\x7f]/.test(raw)) return null;
  try {
    const url = new URL(raw);
    return url.hostname && !url.username && !url.password ? url : null;
  } catch {
    return null;
  }
}

export function safeOAuthURL(raw) {
  const url = parseWebURL(raw);
  if (!url) return '';
  if (url.protocol === 'https:' && url.hostname === 'auth.openai.com' && !url.port) return url.href;
  const local = (host) => host === '127.0.0.1' || host === 'localhost';
  return local(globalThis.location?.hostname) && local(url.hostname) ? url.href : '';
}

export async function copyText(text) {
  if (navigator.clipboard && window.isSecureContext) {
    try {
      await navigator.clipboard.writeText(text);
      return true;
    } catch {
      // fall through
    }
  }
  const ta = document.createElement('textarea');
  ta.value = text;
  ta.setAttribute('readonly', '');
  ta.className = 'clipboard-fallback';
  const parent = document.querySelector('dialog[open]') || document.body;
  parent.appendChild(ta);
  ta.select();
  let ok = false;
  try {
    ok = document.execCommand('copy');
  } catch {
    ok = false;
  }
  ta.remove();
  return ok;
}

export function createToaster(container) {
  return function showToast(message, kind = 'info') {
    if (!container) return;
    const el = document.createElement('div');
    el.className = `toast toast--${kind}`;
    el.setAttribute('role', kind === 'error' ? 'alert' : 'status');
    el.textContent = message;
    container.appendChild(el);
    requestAnimationFrame(() => el.classList.add('is-visible'));
    window.setTimeout(() => {
      el.classList.remove('is-visible');
      window.setTimeout(() => el.remove(), 220);
    }, 3400);
  };
}

export function setBusy(btn, busy, label) {
  if (!btn) return;
  if (busy) {
    btn.disabled = true;
    if (label) {
      if (!btn.dataset.origText) btn.dataset.origText = btn.textContent;
      btn.textContent = label;
    }
  } else {
    btn.disabled = false;
    if (btn.dataset.origText) {
      btn.textContent = btn.dataset.origText;
      delete btn.dataset.origText;
    }
  }
}
