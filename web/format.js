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

export function buildAgentCommands(agentEndpoint, code, deviceName = '我的工作站', { includeCode = false } = {}) {
  const url = parseWebURL(agentEndpoint);
  if (!url || url.protocol !== 'https:' || /[?#]/.test(agentEndpoint)) {
    throw new Error('Agent 端点无效，请配置有效的 HTTPS 地址后再生成命令。');
  }
  if (/[\x00-\x1f\x7f\u0085\u2028\u2029]/.test(deviceName + code)) {
    throw new Error('设备名称或注册码包含控制字符，无法生成命令。');
  }
  const posix = (value) => `'${value.replaceAll("'", "'\\''")}'`;
  // PowerShell also recognizes typographic single quotes as delimiters.
  const powershell = (value) => `'${value.replace(/['‘’‚‛]/g, "''")}'`;
  const endpoint = url.href.replace(/\/$/, '');
  const command = (exe, quote, join, end = '') => {
    const agent = `${exe} -server ${quote(endpoint)}`;
    const flag = includeCode ? ` -code ${quote(code)}` : '';
    // Keep both steps on a single line so stdin is free for the enrollment prompt.
    return `${agent} -name ${quote(deviceName)}${flag} enroll${join}${agent} run${end}`;
  };
  return {
    unix: command('./accts-agent', posix, ' && '),
    windows: command('.\\accts-agent.exe', powershell, '; if ($LASTEXITCODE -eq 0) { ', ' }'),
  };
}

export function renderEnrollment(box, endpoint, { code, expiresAt }, name, toast) {
  if (typeof code !== 'string' || !code) throw new Error('服务端未返回注册码');
  const copy = (getText) => async () => {
    const ok = await copyText(getText());
    toast(ok ? '已复制到剪贴板' : '复制失败，请手动复制', ok ? 'success' : 'error');
  };
  box.hidden = false;
  box.innerHTML = `
    <div class="highlight-code">
      <div>
        <div class="field__hint">一次性注册码（${esc(fmtRemaining(expiresAt))}失效）</div>
        <div class="highlight-code__val">${esc(code)}</div>
      </div>
      <button type="button" class="btn btn--sm" data-copy-code>复制注册码</button>
    </div>
  `;
  box.querySelector('[data-copy-code]').addEventListener('click', copy(() => code));

  // Keep the code available even if the gateway URL fails validation.
  const interactive = buildAgentCommands(endpoint, code, name);
  box.insertAdjacentHTML('beforeend', `
    <div class="toolbar">
      <div class="segmented">
        <button type="button" class="segmented__item is-active" data-os="unix">macOS / Linux</button>
        <button type="button" class="segmented__item" data-os="windows">Windows PowerShell</button>
      </div>
      <button type="button" class="btn btn--sm" data-copy-cmd>复制命令</button>
    </div>
    <label class="checkbox-row">
      <input type="checkbox" data-include-code>
      <span>显示含 -code 的一键命令（注册码可能留在终端历史和进程列表中）</span>
    </label>
    <span class="field__hint" data-prompt>推荐在终端运行命令后，按提示输入注册码，避免写入 Shell 历史。</span>
    <pre class="code-box"></pre>
    <span class="field__hint">使用自签证书时，请在两处 <span class="mono">-server</span> 前加上 <span class="mono">-ca data/agent-server.crt</span>。</span>
  `);
  const output = box.querySelector('.code-box');
  const toggle = box.querySelector('[data-include-code]');
  const buttons = box.querySelectorAll('[data-os]');
  let os = 'unix';
  function update() {
    box.querySelector('[data-prompt]').hidden = toggle.checked;
    const commands = toggle.checked ? buildAgentCommands(endpoint, code, name, { includeCode: true }) : interactive;
    output.textContent = commands[os];
    for (const btn of buttons) btn.classList.toggle('is-active', btn.dataset.os === os);
  }
  update();
  for (const btn of buttons) {
    btn.addEventListener('click', () => {
      os = btn.dataset.os;
      update();
    });
  }
  toggle.addEventListener('change', update);
  box.querySelector('[data-copy-cmd]').addEventListener('click', copy(() => output.textContent));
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
