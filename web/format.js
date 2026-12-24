import { quotaFreshness } from './freshness.js';
import { enter, flip, pop, refresh, restoreButton, still, timing } from './motion.js';

// Shared formatting, DOM helpers, clipboard, and toast utilities.

export function esc(str) {
  return String(str ?? '')
    .replaceAll('&', '&amp;')
    .replaceAll('<', '&lt;')
    .replaceAll('>', '&gt;')
    .replaceAll('"', '&quot;')
    .replaceAll("'", '&#39;');
}

// ChatGPT plan names as products spell them (plus -> Plus, pro -> Pro).
export function fmtPlan(plan) {
  const value = String(plan ?? '').trim();
  return value ? value.charAt(0).toUpperCase() + value.slice(1) : '';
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
  const sec = Math.ceil((t - nowMs) / 1000);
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

// Local time of day, the same everywhere (24 hours, no seconds).
export function fmtTime(at) {
  const d = new Date(at);
  const pad = (n) => String(n).padStart(2, '0');
  return Number.isNaN(d.getTime()) ? '—' : `${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

/** A computer's system as people call it. */
export const fmtSystem = (d) => ({ darwin: 'macOS', windows: 'Windows', linux: 'Linux' })[d.os] || d.os || '系统未知';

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
  if (dispatchMode === 'lease') return { label: '单设备租用', cls: 'badge--success' };
  if (dispatchMode === 'share') return { label: '共享', cls: 'badge--brand' };
  // Never guess for an unknown value: an account is dispatchable in exactly one mode.
  return { label: '未分类', cls: 'badge--warn' };
}

// A rented account stays with the server, like a shared one. What tells them
// apart is how the account is handed out.
export const accountUse = (a) => (a.mode === 'shared' && a.dispatchMode === 'lease' ? 'leased' : a.mode);

export function accountModeMeta(mode) {
  switch (mode) {
    case 'idle':
      return { label: '空闲', cls: 'badge--neutral' };
    case 'shared':
      return { label: '共享中', cls: 'badge--brand' };
    case 'leased':
      return { label: '租用中', cls: 'badge--success' };
    case 'needs_relogin':
      return { label: '需重登', cls: 'badge--warn' };
    case 'lease_lost':
      return { label: '失联', cls: 'badge--danger' };
    default:
      return { label: mode || '未知', cls: 'badge--neutral' };
  }
}

// Leases from servers before 0.7 end through a return. A rental is a share
// that has its account to itself.
export function grantKindMeta(g) {
  if (g.kind === 'lease' || g.rental) return { label: '单设备租用', cls: 'badge--success' };
  return { label: '共享', cls: 'badge--brand' };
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
    case 'pending':
      return { label: '状态待复核', cls: 'badge--warn' };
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
    case 'pending':
      return { label: '状态待复核', cls: 'badge--warn' };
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

export function accessModeLabel(mode, userKind) {
  if (userKind === 'exclusive' || mode === 'exclusive') return '个人独享';
  if (mode === 'single') return '固定单账号（旧）';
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

export function renderQuotaMini(quota, loading = false, clock = Date, rateLimitResetAt) {
  if (!quota) {
    return loading ? '<span class="muted">刷新中…</span>' : '<span class="muted">—</span>';
  }
  const freshness = quotaFreshness(quota, clock, rateLimitResetAt);
  const barCls = (pct) => (pct >= 90 ? 'meter--danger' : pct >= 70 ? 'meter--warn' : 'meter--brand');
  // Upstream can return just a weekly window, in either slot. Only a presence
  // flag distinguishes an explicit 0% from the zero value of an absent field.
  // Older snapshots without flags can still establish nonzero readings.
  const rows = ['primary', 'secondary'].map((key, index) => {
    const pct = quotaPct(quota[`${key}UsedPercent`]);
    const present = index ? quota.hasSecondaryWindow : quota.hasPrimaryWindow;
    if (pct === null || present === false || (!present && pct === 0)) return '';
    const label = windowLabel(quota[`${key}WindowSeconds`]) || (index ? '次窗' : '主窗');
    if (freshness[key].stale) return `<div class="quota-stale">${label} · ${freshness[key].label}</div>`;
    return `<div class="quota-row">
      <span class="quota-label">${label}</span>
      <progress aria-label="账号 ${label} 已用" class="meter ${barCls(pct)}" max="100" value="${pct}"></progress>
      <span class="quota-val num">${esc(fmtPct(pct))}</span>
    </div>`;
  }).join('');
  const limitTag = freshness.limitStale ? '<span class="badge badge--warn">限流状态待复核</span>' :
    freshness.limitReached ? '<span class="badge badge--danger">限流中</span>' : '';
  const creditText = quota.hasCredits
    ? `<span class="quota-credit">余额 ${quota.unlimited ? '无限' : esc(quota.balance || '0')}</span>`
    : '';
  return `
    <div class="quota-stack">
      ${rows || '<span class="muted">暂无窗口读数</span>'}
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

export function safeOAuthURL(raw, method) {
  const url = parseWebURL(raw);
  if (!url || url.hash) return '';
  if (method === 'device' && (url.pathname !== '/codex/device' || url.search)) return '';
  if (method === 'pkce') {
    const q = url.searchParams;
    if (url.pathname !== '/oauth/authorize' ||
      ['state', 'code_challenge', 'code_challenge_method', 'redirect_uri'].some((k) => q.getAll(k).length !== 1 || !q.get(k)) ||
      q.get('redirect_uri') !== 'http://localhost:1455/auth/callback' || q.get('code_challenge_method') !== 'S256') return '';
  }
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

// A copy button says so itself, for a moment, whatever it looked like before.
const copyTimers = new WeakMap();
export async function copyFrom(btn, text) {
  const ok = await copyText(text);
  if (!btn.isConnected) return ok;
  const label = btn.querySelector?.('span') || btn;
  btn.dataset.copyText ??= label.textContent;
  label.textContent = ok ? '已复制' : '请手动复制';
  btn.classList.toggle('is-done', ok);
  refresh(label);
  clearTimeout(copyTimers.get(btn));
  copyTimers.set(btn, setTimeout(() => {
    if (btn.dataset.copyText === undefined) return; // a redraw already restored the label
    label.textContent = btn.dataset.copyText;
    delete btn.dataset.copyText;
    btn.classList.remove('is-done');
    if (btn.isConnected) refresh(label);
  }, 1500));
  return ok;
}

// A message must not lie on something one may want to press. Of the places it can
// take, the first with nothing to press under it wins, else the least busy one.
const places = ['bottom', 'right', 'left', 'top'];
function settle(container, layer) {
  const targets = [...layer.querySelectorAll('button, a[href], input, select, textarea, summary, [tabindex="0"]')]
    .filter((el) => !el.matches('.table-wrap, .table-scroll') && !el.closest('[inert]'))
    .map((el) => el.getBoundingClientRect()).filter((r) => r.width && r.bottom > 0 && r.top < innerHeight);
  let best, least = Infinity;
  const spots = [0, 56, 112, 168].flatMap((lift) => places.map((place) => [place, lift]));
  const put = ([place, lift]) => { container.dataset.place = place; container.style.setProperty('--lift', lift + 'px'); };
  // Only the four base positions need layout. A lift just moves that box.
  const boxes = new Map();
  for (const spot of spots) {
    const [place, lift] = spot;
    if (!lift) {
      put(spot);
      boxes.set(place, container.getBoundingClientRect());
    }
    const box = boxes.get(place), dy = place === 'top' ? lift : -lift;
    if (lift && (box.top + dy < 0 || box.bottom + dy > innerHeight)) continue;
    const n = targets.filter((r) => r.left < box.right + 8 && r.right > box.left - 8 && r.top < box.bottom + dy + 8 && r.bottom > box.top + dy - 8).length;
    if (n < least) { best = spot; least = n; }
    if (!n) break;
  }
  put(best);
}

export function createToaster(container) {
  function present(el) {
    const dialog = document.activeElement?.closest?.('dialog[open]') ?? [...document.querySelectorAll('dialog[open]')].at(-1);
    // A verifier can open over the first dialog while a message is still up.
    if (dialog && container.showPopover) {
      container.popover = 'manual';
      if (container.matches(':popover-open')) container.hidePopover();
      container.showPopover();
    }
    if (container.getBoundingClientRect) settle(container, dialog || document);
    // showModal makes the page inaccessible even when its popover is visible.
    // Keep these announcements separate from the dialog's own pending state.
    const live = dialog?.querySelector('.toast-live');
    el.notice?.remove();
    if (live) {
      el.notice = document.createElement('span');
      el.notice.setAttribute('role', el.getAttribute('role'));
      el.notice.textContent = el.textContent;
      live.append(el.notice);
    }
  }
  function leave(el) {
    if (el.dataset.leaving) return;
    el.dataset.leaving = 'true';
    el.notice?.remove();
    const gone = () => flip(container, () => el.remove(), '.toast');
    if (still()) { gone(); return; }
    el.animate([{ opacity: 0, transform: 'translateY(4px)' }], { ...timing(1, 'exit'), fill: 'forwards' }).onfinish = gone;
  }
  return function showToast(message, kind = 'info') {
    if (!container) return;
    // The same message again: the one on screen stays longer.
    const same = [...container.children || []].find(el => el.textContent === message && !el.dataset.leaving);
    if (same) { same.hold?.(); present(same); pop(same); return; }
    const el = document.createElement('div');
    el.className = `toast toast--${kind || 'info'}`;
    el.setAttribute('role', kind === 'error' ? 'alert' : 'status');
    el.textContent = message;
    flip(container, () => container.appendChild(el), '.toast');
    present(el);
    enter(el, { y: container.dataset?.place === 'top' ? -12 : 12 });
    // What went wrong takes longer to read.
    let timer;
    el.hold = () => {
      clearTimeout(timer);
      timer = window.setTimeout(() => leave(el), kind === 'error' ? 6000 : 3400);
    };
    el.hold();
  };
}

/** Shows or hides what is in a password field. */
export function reveal(btn, input, show) {
  if ((input.type === 'text') === show) return;
  input.type = show ? 'text' : 'password';
  btn.setAttribute('aria-pressed', String(show));
  btn.setAttribute('aria-label', show ? '隐藏密码' : '显示密码');
  const icon = btn.querySelector?.('use');
  if (!icon) return;
  icon.setAttribute('href', show ? '#i-eye-off' : '#i-eye');
  pop(icon.parentElement);
}

/** The icon of a button turns into a tick for a moment. */
export function ticked(btn) {
  const use = btn.querySelector?.('use');
  if (!use || btn.dataset.done) return;
  const icon = use.getAttribute('href');
  const show = (href) => { use.setAttribute('href', href); pop(use.parentElement); };
  btn.dataset.done = 'true';
  show('#i-check');
  setTimeout(() => { delete btn.dataset.done; show(icon); }, 1200);
}

/** The first press of a button that destroys something only asks. It forgets the
 * question when nobody answers. Returns whether this press is the answer. */
export function sure(btn, question) {
  if (btn.dataset.sure) return true;
  const text = btn.textContent;
  const forget = () => {
    clearTimeout(timer);
    btn.removeEventListener('blur', forget);
    delete btn.dataset.sure;
    if (btn.isConnected && !btn.dataset.busy) { btn.textContent = text; refresh(btn); }
  };
  const timer = setTimeout(forget, 4000);
  btn.addEventListener('blur', forget);
  btn.dataset.sure = 'true';
  btn.textContent = question;
  return false;
}

const resting = new WeakMap(); // what a busy button says otherwise
/** A button at work keeps its width, so nothing around it moves. */
export function setBusy(btn, busy, label) {
  if (!btn) return;
  btn.disabled = busy;
  if (!globalThis.HTMLElement) { // no page to draw on
    if (busy && label) { btn.dataset.origText ||= btn.textContent; btn.textContent = label; }
    if (!busy && btn.dataset.origText) { btn.textContent = btn.dataset.origText; delete btn.dataset.origText; }
    return;
  }
  if (busy) {
    btn.dataset.busy = 'true';
    btn.setAttribute('aria-busy', 'true');
    if (!label) return;
    if (!resting.has(btn)) {
      resting.set(btn, [...btn.childNodes]);
      if (btn.offsetWidth) btn.style.minWidth = btn.offsetWidth + 'px';
    }
    const spinner = document.createElement('span');
    spinner.className = 'spinner';
    spinner.setAttribute('aria-hidden', 'true');
    btn.replaceChildren(spinner, label);
    return;
  }
  delete btn.dataset.busy;
  btn.removeAttribute('aria-busy');
  if (resting.has(btn)) {
    btn.replaceChildren(...resting.get(btn));
    btn.style.minWidth = '';
    resting.delete(btn);
  }
  restoreButton(btn);
}

// ===== Observed token usage =====
// All usage views are Beijing natural days / hours (Asia/Shanghai has no DST).

export const USAGE_TZ = 'Asia/Shanghai';
const BJ_OFFSET_MS = 8 * 3600000;
const HOUR_MS = 3600000;
const DAY_MS = 86400000;

function rfc3339(ms) {
  return new Date(ms).toISOString().replace(/\.\d{3}Z$/, 'Z');
}
function bjDate(ms) {
  return new Date(ms + BJ_OFFSET_MS).toISOString().slice(0, 10);
}
function bjHour(ms) {
  return new Date(ms + BJ_OFFSET_MS).toISOString().slice(11, 13);
}
function finiteNum(v) {
  const n = Number(v);
  return Number.isFinite(n) ? n : 0;
}

// Epoch milliseconds from an RFC3339 string or a numeric epoch (seconds or ms).
export function toEpochMs(v) {
  if (v === null || v === undefined || v === '') return null;
  if (typeof v === 'number') {
    if (!Number.isFinite(v) || v <= 0) return null;
    return v < 1e12 ? v * 1000 : v;
  }
  const t = Date.parse(v);
  return Number.isNaN(t) ? null : t;
}

// ISO string for fmtDateTime/fmtRelative from any epoch/RFC3339 value ('' when absent).
export function toISOTime(v) {
  const ms = toEpochMs(v);
  return ms === null ? '' : new Date(ms).toISOString();
}

// Query window for a preset: 1 day = the last 24 Beijing hours (hourly);
// N days = N Beijing calendar days ending today (daily). `buckets` lists every
// expected bucket key so charts can show empty periods as zero.
export function usageRange(days, nowMs = Date.now()) {
  const to = rfc3339(Math.ceil(nowMs / 1000) * 1000 + 1000);
  if (days <= 1) {
    const start = Math.floor(nowMs / HOUR_MS) * HOUR_MS - 23 * HOUR_MS;
    return {
      from: rfc3339(start),
      to,
      granularity: 'hour',
      buckets: Array.from({ length: 24 }, (_, i) => start + i * HOUR_MS),
    };
  }
  const today = Math.floor((nowMs + BJ_OFFSET_MS) / DAY_MS) * DAY_MS - BJ_OFFSET_MS;
  const start = today - (days - 1) * DAY_MS;
  return {
    from: rfc3339(start),
    to,
    granularity: 'day',
    buckets: Array.from({ length: days }, (_, i) => bjDate(start + i * DAY_MS)),
  };
}

const TOTAL_FIELDS = ['eventCount', 'input', 'nonCachedInput', 'cachedInput', 'cacheWriteInput', 'output', 'reasoningOutput', 'observedTotal'];

// Normalised UsageTotals (missing fields read as 0).
export function usageTotals(t) {
  const out = {};
  for (const k of TOTAL_FIELDS) out[k] = finiteNum(t?.[k]);
  if (t?.cacheWriteInput == null) out.cacheWriteInput = finiteNum(t?.cacheWrite);
  if (t?.nonCachedInput == null) out.nonCachedInput = Math.max(0, out.input - out.cachedInput - out.cacheWriteInput);
  if (t?.input == null) out.input = out.nonCachedInput + out.cachedInput + out.cacheWriteInput;
  if (t?.observedTotal == null) out.observedTotal = out.input + out.output;
  return out;
}

export function fmtMicroUSD(value) {
  if (!/^-?\d+$/.test(String(value)) || (typeof value === 'number' && !Number.isSafeInteger(value))) return '—';
  const micro = BigInt(value);
  const abs = micro < 0n ? -micro : micro;
  const fraction = String(abs % 1000000n).padStart(6, '0').replace(/0+$/, '').padEnd(2, '0');
  return `US$${micro < 0n ? '-' : ''}${(abs / 1000000n).toLocaleString('en-US')}.${fraction}`;
}

export function fmtRatio(part, total) {
  if (part == null || part === '' || !Number.isFinite(+part) || !Number.isFinite(+total) || total <= 0) return '—';
  const value = (part / total) * 100;
  const rounded = Number(value.toFixed(2));
  if (part > 0 && !rounded) return '<0.01%';
  if (+part < +total && rounded === 100) return '>99.99%';
  if (+part > +total && rounded === 100) return '>100%';
  return `${rounded}%`;
}

// Compact token count: 0, 842, 12.4K, 3.28M, 1.05B.
export function fmtTokens(n) {
  if (n === null || n === undefined || n === '' || !Number.isFinite(Number(n))) return '—';
  const v = Number(n);
  const sign = v < 0 ? '-' : '';
  let a = Math.abs(v);
  if (a < 1000) return `${sign}${Math.round(a)}`;
  const units = ['K', 'M', 'B', 'T'];
  let i = -1;
  while (i < units.length - 1 && a >= 1000) {
    a /= 1000;
    i++;
  }
  let digits = a >= 100 ? 0 : a >= 10 ? 1 : 2;
  let s = a.toFixed(digits);
  // 999.96K rounds to "1000K": promote to the next unit instead.
  if (Number(s) >= 1000 && i < units.length - 1) {
    a /= 1000;
    i++;
    digits = 2;
    s = a.toFixed(digits);
  }
  return `${sign}${String(Number(s))}${units[i]}`;
}

// Exact integer with thousands separators, for tooltips and details.
export function fmtExactInt(n) {
  const v = Number(n);
  if (!Number.isFinite(v)) return '—';
  return Math.round(v).toLocaleString('en-US');
}

/** On a phone a row becomes a block, where every value needs the name of its column. */
export function labelled(html) {
  const heads = [...html.slice(0, html.indexOf('</thead>')).matchAll(/<th\b[^>]*>([^]*?)<\/th>/g)].map(m => m[1].includes('<') ? '' : m[1]);
  const at = html.indexOf('<tbody');
  if (at < 0) return html;
  return html.slice(0, at) + html.slice(at).split(/(?=<tr[ >])/).map((row) => {
    let i = 0;
    return row.replace(/<td\b(?! data-label)/g, () => { const name = heads[i++]; return i > 1 && name ? `<td data-label="${name}"` : '<td'; });
  }).join('');
}

// Device usage-collection state badge.
export function usageStateMeta(state) {
  switch (state) {
    case 'active':
      return { label: '采集中', cls: 'badge--success' };
    case 'partial':
      return { label: '部分覆盖', cls: 'badge--warn' };
    case 'paused_by_server':
      return { label: '服务端已暂停', cls: 'badge--neutral' };
    case 'degraded':
      return { label: '采集异常', cls: 'badge--danger' };
    case 'unsupported':
      return { label: '暂不支持', cls: 'badge--neutral' };
    default:
      return { label: state ? String(state) : '未上报', cls: 'badge--neutral' };
  }
}

// 4 小时 12 分 / 35 分 / 不足 1 分.
export function fmtDurationCompact(sec) {
  if (sec === null || sec === undefined || sec === '' || !Number.isFinite(Number(sec))) return '—';
  const s = Math.max(0, Math.floor(Number(sec)));
  if (s === 0) return '0 分';
  if (s < 60) return '不足 1 分';
  const days = Math.floor(s / 86400);
  const h = Math.floor((s % 86400) / 3600);
  const m = Math.floor((s % 3600) / 60);
  if (days > 0) return h > 0 ? `${days} 天 ${h} 小时` : `${days} 天`;
  if (h > 0) return m > 0 ? `${h} 小时 ${m} 分` : `${h} 小时`;
  return `${m} 分`;
}

function niceScale(max, ticks = 4) {
  const raw = max / ticks;
  const mag = 10 ** Math.floor(Math.log10(raw));
  let step = mag * 10;
  for (const m of [1, 2, 2.5, 5, 10]) {
    if (m * mag * ticks >= max) {
      step = m * mag;
      break;
    }
  }
  step = Math.max(1, step);
  return { step, top: step * ticks };
}

const pctStr = (v) => `${Number(v.toFixed(3))}%`;

function trendRows(points, { granularity, buckets }) {
  const list = Array.isArray(points) ? points : [];
  const hourly = granularity === 'hour';
  const keyOf = (bucket) => {
    if (hourly) {
      const t = toEpochMs(bucket);
      return t === null ? null : Math.floor(t / HOUR_MS) * HOUR_MS;
    }
    return /^\d{4}-\d{2}-\d{2}/.test(String(bucket ?? '')) ? String(bucket).slice(0, 10) : null;
  };

  let cols = list.map((p) => ({ key: keyOf(p.bucket), raw: p.bucket, p }));
  if (Array.isArray(buckets) && buckets.length) {
    const byKey = new Map(cols.filter((c) => c.key !== null).map((c) => [c.key, c.p]));
    if (buckets.some((k) => byKey.has(k))) {
      cols = buckets.map((k) => ({ key: k, raw: k, p: byKey.get(k) || null }));
    }
  }
  return cols.map((c, index) => {
    const f = usageTotals(c.p?.formal);
    const e = usageTotals(c.p?.estimated);
    const label = c.key === null ? `#${index + 1}` : hourly ? `${bjHour(c.key)}:00` : c.key.slice(5);
    const when = c.key === null ? String(c.raw ?? '') : hourly ? `${bjDate(c.key)} ${bjHour(c.key)}:00` : c.key;
    return { f, e, label, when };
  });
}

// Stacked daily/hourly token bars as inline SVG markup (no script, no handlers).
// Formal segments: non-cached input · cache write (if any) · cached input · output.
// The legacy estimate, when shown, is a separate thin bar and never stacked on top.
export function renderUsageTrendSVG(points, opts = {}) {
  return trendSVG(trendRows(points, opts), opts);
}

function trendSVG(data, { granularity, showEstimated = false, height = 220 }) {
  const empty = '<div class="usage-chart-empty">所选时间范围内暂无已观测用量</div>';
  const hourly = granularity === 'hour';
  const formalSum = (f) => f.nonCachedInput + f.cacheWriteInput + f.cachedInput + f.output;
  const maxV = Math.max(0, ...data.map((d) => Math.max(formalSum(d.f), showEstimated ? d.e.observedTotal : 0)));
  if (maxV <= 0) return empty;
  const hasWrite = data.some((d) => d.f.cacheWriteInput > 0);
  const hasEst = showEstimated && data.some((d) => d.e.observedTotal > 0);

  const H = Math.max(140, Number(height) || 220);
  const top = 10;
  const bottom = 24;
  const plotH = H - top - bottom;
  const { step, top: topV } = niceScale(maxV);
  const y = (v) => top + plotH * (1 - v / topV);

  const n = data.length;
  const slot = 100 / n;
  const fw = slot * (hasEst ? 0.5 : 0.62);
  const ew = hasEst ? slot * 0.2 : 0;
  const gap = hasEst ? slot * 0.05 : 0;
  const groupW = fw + gap + ew;

  let axis = '';
  let grid = '';
  for (let i = 0; i <= 4; i++) {
    const v = step * i;
    const yy = y(v).toFixed(1);
    grid += `<line class="uc-grid${i === 0 ? ' uc-grid--base' : ''}" x1="0" x2="100%" y1="${yy}" y2="${yy}"></line>`;
    axis += `<text class="uc-tick" x="40" y="${(y(v) + 4).toFixed(1)}" text-anchor="end">${esc(fmtTokens(v))}</text>`;
  }

  // At most four labels on the 240px minimum plot. Center each on a
  // real column, avoiding clipped endpoints and collisions with the axis.
  const ticks = Math.min(n, 4);
  const labelIndices = new Set(Array.from({ length: ticks }, (_, i) => Math.floor((i + 0.5) * n / ticks)));
  let hasTiny = false;
  let bars = '';
  let labels = '';
  data.forEach((d, i) => {
    const x0 = i * slot + (slot - groupW) / 2;
    const segs = [
      ['input', d.f.nonCachedInput],
      ['write', d.f.cacheWriteInput],
      ['cached', d.f.cachedInput],
      ['output', d.f.output],
    ];
    let cum = 0;
    let rects = '';
    const total = formalSum(d.f);
    if (total > 0 && y(0) - y(total) < 2) {
      hasTiny = true;
      rects = `<rect class="uc-tiny" x="${pctStr(x0)}" width="${pctStr(fw)}" y="${y(0) - 2}" height="2"></rect>`;
    } else {
      for (const [cls, v] of segs) {
        if (v <= 0) continue;
        const y1 = y(cum);
        cum += v;
        const y2 = y(cum);
        const h = y1 - y2;
        rects += `<rect class="uc-seg uc-seg--${cls}" x="${pctStr(x0)}" width="${pctStr(fw)}" y="${y2}" height="${h}"></rect>`;
      }
    }
    if (hasEst && d.e.observedTotal > 0) {
      const h = Math.max(1, y(0) - y(d.e.observedTotal));
      rects += `<rect class="uc-seg uc-seg--est" x="${pctStr(x0 + fw + gap)}" width="${pctStr(ew)}" y="${(y(0) - h).toFixed(1)}" height="${h.toFixed(1)}"></rect>`;
    }
    const tip = [
      `${d.when}（北京时间）`,
      `正式合计 ${fmtExactInt(d.f.observedTotal)} Token · ${fmtExactInt(d.f.eventCount)} 次请求`,
      `非缓存输入 ${fmtExactInt(d.f.nonCachedInput)}`,
      `缓存命中 ${fmtExactInt(d.f.cachedInput)}`,
      ...(d.f.cacheWriteInput > 0 ? [`缓存写入 ${fmtExactInt(d.f.cacheWriteInput)}`] : []),
      `输出 ${fmtExactInt(d.f.output)}（其中推理 ${fmtExactInt(d.f.reasoningOutput)}）`,
      ...(showEstimated ? [`旧版估算 ${fmtExactInt(d.e.observedTotal)}（独立分列，未计入正式合计）`] : []),
    ].join('\n');
    bars += `<g class="uc-col"><title>${esc(tip)}</title><rect class="uc-hit" x="${pctStr(i * slot)}" width="${pctStr(slot)}" y="${top}" height="${plotH}"></rect>${rects}</g>`;
    if (labelIndices.has(i)) {
      labels += `<text class="uc-tick" x="${pctStr(Math.max(10, Math.min(90, (i + 0.5) * slot)))}" y="${H - 7}" text-anchor="middle">${esc(d.label)}</text>`;
    }
  });

  const legend = [
    ['input', '非缓存输入'],
    ...(hasWrite ? [['write', '缓存写入']] : []),
    ['cached', '缓存命中'],
    ['output', '输出（含推理）'],
    ...(hasTiny ? [['tiny', '微量（非零）']] : []),
    ...(hasEst ? [['est', '旧版估算（独立分列）']] : []),
  ].map(([cls, label]) => `<span class="usage-legend__item"><span class="usage-legend__swatch usage-legend__swatch--${cls}"></span>${label}</span>`).join('');

  return `<div class="usage-chart">
    <div class="usage-chart__frame">
      <svg class="usage-chart__axis" width="44" height="${H}" aria-hidden="true">${axis}</svg>
      <svg class="usage-chart__plot" width="100%" height="${H}" role="img" aria-label="Token 用量趋势，共 ${n} 个${hourly ? '小时' : '自然日'}">${grid}${bars}${labels}</svg>
    </div>
    <div class="usage-legend">${legend}</div>
  </div>`;
}

// Native details works with touch, keyboard, and screen readers without
// event handlers. Gaps, timezone and estimates use the very same SVG rows.
export function renderUsageTrendChart(points, opts = {}) {
  const rows = trendRows(points, opts);
  const svg = trendSVG(rows, opts);
  if (!rows.length) return svg;
  const name = opts.granularity === 'hour' ? '逐小时明细' : '逐日明细';
  const headers = ['北京时间', '正式合计', '请求数', '输入合计', '非缓存输入', '缓存读取', '缓存写入', '输出（含推理）', '其中推理'];
  if (opts.showEstimated) headers.push('旧版估算（另列）');
  const content = rows.map(({ when, f, e }) => {
    const values = [f.observedTotal, f.eventCount, f.input, f.nonCachedInput, f.cachedInput, f.cacheWriteInput, f.output, f.reasoningOutput];
    if (opts.showEstimated) values.push(e.observedTotal);
    return `<tr><th scope="row">${esc(when)}</th>${values.map(v => `<td>${fmtExactInt(v)}</td>`).join('')}</tr>`;
  }).join('');
  return `${svg}<details class="usage-details"><summary>${name}（${rows.length}）</summary>
    <div class="table-scroll" role="region" aria-label="${name}，可横向滚动" tabindex="0">
      <table><caption>Token 用量 · ${name}</caption>
        <thead><tr>${headers.map(h => `<th scope="col">${h}</th>`).join('')}</tr></thead>
        <tbody>${content}</tbody>
      </table>
    </div></details>`;
}

function quotaPct(v) {
  if (v === null || v === undefined || v === '') return null;
  const n = Number(v);
  return Number.isFinite(n) ? Math.max(0, Math.min(100, n)) : null;
}

function windowLabel(sec) {
  const s = Number(sec);
  if (!Number.isFinite(s) || s <= 0) return '';
  if (s >= DAY_MS / 1000 && s % (DAY_MS / 1000) === 0) return `${s / 86400}d`;
  if (s >= 3600) return `${Math.round(s / 3600)}h`;
  return `${Math.round(s / 60)}m`;
}

const fmtPct = v => fmtRatio(v, 100);

// Upstream quota usage (%) as step lines on a fixed 0–100% axis. Null samples
// are gaps (never drawn as 0%). Percentages only; never mixed with token counts.
export function renderQuotaHistorySVG(points, { from = '', to = '', height = 200 } = {}) {
  const pts = (Array.isArray(points) ? points : [])
    .map((p) => ({
      t: toEpochMs(p.hourUtc),
      sampled: toEpochMs(p.sampledAt),
      p1: quotaPct(p.primaryPercent),
      p2: quotaPct(p.secondaryPercent),
      w1: windowLabel(p.primaryWindowSeconds),
      w2: windowLabel(p.secondaryWindowSeconds),
    }))
    .filter((p) => p.t !== null)
    .sort((a, b) => a.t - b.t);
  if (!pts.length || pts.every((p) => p.p1 === null && p.p2 === null)) {
    return '<div class="usage-chart-empty">所选时间范围内暂无额度采样</div>';
  }

  const tMin = Math.min(toEpochMs(from) ?? pts[0].t, pts[0].t);
  const tMax = Math.max(toEpochMs(to) ?? 0, pts[pts.length - 1].t + HOUR_MS);
  const VB = 1000;
  const H = Math.max(140, Number(height) || 200);
  const top = 10;
  const bottom = 24;
  const plotH = H - top - bottom;
  const x = (t) => ((t - tMin) / (tMax - tMin)) * VB;
  const y = (v) => plotH * (1 - v / 100);

  const pathFor = (field) => {
    let d = '';
    let prevEnd = null;
    pts.forEach((p, i) => {
      const v = p[field];
      if (v === null) {
        prevEnd = null;
        return;
      }
      const next = pts[i + 1];
      const end = next && next.t - p.t <= HOUR_MS * 1.5 ? next.t : p.t + HOUR_MS;
      const yy = y(v).toFixed(2);
      if (prevEnd !== null && p.t - prevEnd <= HOUR_MS * 0.5) d += `V${yy}`;
      else d += `M${x(p.t).toFixed(2)} ${yy}`;
      d += `H${x(end).toFixed(2)}`;
      prevEnd = end;
    });
    return d;
  };

  let axis = '';
  let grid = '';
  for (const v of [0, 25, 50, 75, 100]) {
    const yy = y(v).toFixed(2);
    grid += `<line class="uc-grid${v === 0 ? ' uc-grid--base' : ''}" x1="0" x2="${VB}" y1="${yy}" y2="${yy}" vector-effect="non-scaling-stroke"></line>`;
    axis += `<text class="uc-tick" x="40" y="${(top + y(v) + 4).toFixed(1)}" text-anchor="end">${v}%</text>`;
  }

  const lastLabel = (field) => [...pts].reverse().find((p) => p[field])?.[field] || '';
  const w1 = lastLabel('w1');
  const w2 = lastLabel('w2');
  const name1 = `主窗口${w1 ? ` ${w1}` : ''}`;
  const name2 = `次窗口${w2 ? ` ${w2}` : ''}`;

  let hits = '';
  for (const p of pts) {
    const x0 = x(p.t);
    const w = Math.max(0.5, x(p.t + HOUR_MS) - x0);
    const tip = [
      `${bjDate(p.t)} ${bjHour(p.t)}:00（北京时间）`,
      ...(p.p1 !== null ? [`${p.w1 ? `主窗口 ${p.w1}` : name1} · ${fmtPct(p.p1)}`] : []),
      ...(p.p2 !== null ? [`${p.w2 ? `次窗口 ${p.w2}` : name2} · ${fmtPct(p.p2)}`] : []),
      ...(p.sampled ? [`采样于 ${fmtDateTime(new Date(p.sampled).toISOString())}`] : []),
    ].join('\n');
    hits += `<rect class="uq-hit" x="${x0.toFixed(2)}" width="${w.toFixed(2)}" y="0" height="${plotH}"><title>${esc(tip)}</title></rect>`;
  }

  const span = tMax - tMin;
  let labels = '';
  const ticks = 3;
  for (let i = 0; i <= ticks; i++) {
    const t = tMin + (span * i) / ticks;
    const text = span <= 2 * DAY_MS ? `${bjHour(t)}:00` : bjDate(t).slice(5);
    const anchor = i === 0 ? 'start' : i === ticks ? 'end' : 'middle';
    labels += `<text class="uc-tick" x="${pctStr((100 * i) / ticks)}" y="${H - 7}" text-anchor="${anchor}">${esc(text)}</text>`;
  }

  const d1 = pathFor('p1');
  const d2 = pathFor('p2');
  return `<div class="usage-chart">
    <div class="usage-chart__frame">
      <svg class="usage-chart__axis" width="44" height="${H}" aria-hidden="true">${axis}</svg>
      <svg class="usage-chart__plot" width="100%" height="${H}" role="img" aria-label="上游额度使用率历史（百分比）">
        <svg x="0" y="${top}" width="100%" height="${plotH}" viewBox="0 0 ${VB} ${plotH}" preserveAspectRatio="none" overflow="visible">
          ${grid}${hits}
          ${d2 ? `<path class="uq-line uq-line--secondary" d="${d2}" vector-effect="non-scaling-stroke"></path>` : ''}
          ${d1 ? `<path class="uq-line uq-line--primary" d="${d1}" vector-effect="non-scaling-stroke"></path>` : ''}
        </svg>
        ${labels}
      </svg>
    </div>
    <div class="usage-legend">
      ${d1 ? `<span class="usage-legend__item"><span class="usage-legend__swatch usage-legend__swatch--primary"></span>${esc(name1)}</span>` : ''}
      ${d2 ? `<span class="usage-legend__item"><span class="usage-legend__swatch usage-legend__swatch--secondary"></span>${esc(name2)}</span>` : ''}
      <span class="usage-legend__item muted">空白 = 该时段无上游窗口数据（非 0%）</span>
    </div>
  </div>`;
}
