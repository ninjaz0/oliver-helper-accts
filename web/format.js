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

export function shortID(s, len = 12) {
  if (!s) return '—';
  return s.length > len ? `${s.slice(0, len)}…` : s;
}

export function accountModeMeta(mode) {
  switch (mode) {
    case 'idle':
      return { label: '空闲', cls: 'badge--neutral' };
    case 'shared':
      return { label: 'A 模式共享', cls: 'badge--brand' };
    case 'leased':
      return { label: 'B 模式独占', cls: 'badge--success' };
    case 'needs_relogin':
      return { label: '需重新登录', cls: 'badge--warn' };
    case 'lease_lost':
      return { label: '租约失联', cls: 'badge--danger' };
    default:
      return { label: mode || '未知', cls: 'badge--neutral' };
  }
}

export function grantKindMeta(kind) {
  if (kind === 'lease') return { label: 'B · 独占租约', cls: 'badge--success' };
  return { label: 'A · 共享 AT', cls: 'badge--brand' };
}

export function grantStatusMeta(status) {
  switch (status) {
    case 'active':
      return { label: '生效中', cls: 'badge--success' };
    case 'returning':
      return { label: '等待归还', cls: 'badge--warn' };
    case 'revoked':
      return { label: '已收回', cls: 'badge--neutral' };
    case 'expired':
      return { label: '已到期', cls: 'badge--neutral' };
    default:
      return { label: status || '—', cls: 'badge--neutral' };
  }
}

export function eventKindLabel(kind) {
  const map = {
    login: 'OAuth 登录',
    import: '凭据导入',
    relogin: '重新登录',
    refresh: '服务端续签',
    push: '下发推送',
    upload: 'RT 轮换回传',
    lease_start: '移交刷新权',
    lease_return: '归还刷新权',
    wipe: '清除本地文件',
    revoke: '强制吊销',
    error: '异常告警',
  };
  return map[kind] || kind;
}

export function fmtOwner(owner, devicesById) {
  if (!owner || owner === 'server') {
    return { text: '服务端托管', cls: 'owner--server' };
  }
  if (owner === 'none') {
    return { text: '已锁定 (待重登)', cls: 'owner--none' };
  }
  if (owner.startsWith('device:')) {
    const did = owner.slice('device:'.length);
    const dev = devicesById && devicesById.get(did);
    return { text: `设备独占 · ${dev ? dev.name : shortID(did, 10)}`, cls: 'owner--device' };
  }
  return { text: owner, cls: 'owner--none' };
}

export function renderQuotaMini(quota) {
  if (!quota) {
    return '<span class="muted">未探测</span>';
  }
  const p5 = Math.max(0, Math.min(100, Number(quota.primaryUsedPercent || 0)));
  const p7 = Math.max(0, Math.min(100, Number(quota.secondaryUsedPercent || 0)));
  const barCls = (pct) => (pct >= 90 ? 'meter__fill--danger' : pct >= 70 ? 'meter__fill--warn' : 'meter__fill--brand');
  const limitTag = quota.limitReached ? '<span class="badge badge--danger">限流中</span>' : '';
  const creditText = quota.hasCredits
    ? `<span class="quota-credit">余额 ${quota.unlimited ? '无限' : esc(quota.balance || '0')}</span>`
    : '';
  return `
    <div class="quota-stack">
      <div class="quota-row">
        <span class="quota-label">5h</span>
        <div class="meter"><div class="meter__fill ${barCls(p5)}" style="width:${p5.toFixed(0)}%"></div></div>
        <span class="quota-val num">${p5.toFixed(0)}%</span>
      </div>
      <div class="quota-row">
        <span class="quota-label">7d</span>
        <div class="meter"><div class="meter__fill ${barCls(p7)}" style="width:${p7.toFixed(0)}%"></div></div>
        <span class="quota-val num">${p7.toFixed(0)}%</span>
      </div>
      ${limitTag || creditText ? `<div class="quota-foot">${limitTag}${creditText}</div>` : ''}
    </div>
  `;
}

export function buildAgentCommands(agentEndpoint, code, deviceName = '我的工作站') {
  const ep = agentEndpoint || 'https://127.0.0.1:8788';
  const safeName = deviceName.replaceAll('"', '\\"');
  return {
    unix: `# 1. 登记设备（仅首次执行，自动生成 Ed25519 mTLS 证书）\n./accts-agent -server "${ep}" -name "${safeName}" -code ${code} enroll\n\n# 2. 启动常驻同步守护进程\n./accts-agent -server "${ep}" run`,
    windows: `# 1. 登记设备（PowerShell，仅首次执行）\n.\\accts-agent.exe -server "${ep}" -name "${safeName}" -code ${code} enroll\n\n# 2. 启动常驻同步守护进程\n.\\accts-agent.exe -server "${ep}" run`,
  };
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
  ta.style.position = 'fixed';
  ta.style.opacity = '0';
  document.body.appendChild(ta);
  ta.select();
  let ok = false;
  try {
    ok = document.execCommand('copy');
  } catch {
    ok = false;
  }
  document.body.removeChild(ta);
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
    if (!btn.dataset.origText) btn.dataset.origText = btn.textContent;
    btn.disabled = true;
    if (label) btn.textContent = label;
  } else {
    btn.disabled = false;
    if (btn.dataset.origText) {
      btn.textContent = btn.dataset.origText;
      delete btn.dataset.origText;
    }
  }
}
