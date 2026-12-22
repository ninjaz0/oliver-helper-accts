// exclusive.js — the account card of an exclusive user (docs/exclusive/prototype.html).
// Shared by the popover and the settings window; each window owns one instance.
import {
  h, btn, icon, spinner, toggle, toggleBusy, openMenu, closeMenu, call, copyText, copySecret, accountsLocked, viewNow,
} from './ui.js';

const PASSWORD_MS = 15000; // a revealed password hides itself
const COPIED_MS = 1500;
const CLIP_MS = 15000; // the shell clears a copied password or code
const RETRY_MS = 10000;
const CODE_GUARD = 2; // a code this close to its end is not worth copying
const PERIOD = 30;
const RING = 2 * Math.PI * 14;
const MASK = '••••••••';
const OFFLINE = '网络已断开，暂时无法查看密码和动态码。';

const pad2 = (n) => String(n).padStart(2, '0');
function dateText(iso, withYear) {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '';
  const day = `${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
  return withYear ? `${d.getFullYear()}-${day}` : day;
}

/** Time left on the service term; a started day counts as a day. */
export function termLeft(end, now) {
  const sec = Math.floor((Date.parse(end) - now) / 1000);
  if (!Number.isFinite(sec)) return '期限未知';
  if (sec <= 0) return '已到期';
  if (sec < 60) return `剩 ${sec} 秒`;
  if (sec < 3600) return `剩 ${Math.floor(sec / 60)} 分钟`;
  if (sec < 86400) return `剩 ${Math.floor(sec / 3600)} 小时`;
  return `剩 ${Math.ceil(sec / 86400)} 天`;
}

const WINDOW_NAMES = { 18000: '5 小时', 604800: '本周' };
// Plus needs both windows; Pro has only the weekly window.
const requiredWindows = (card) => card.planType === 'plus' ? [18000, 604800] : card.planType === 'pro' ? [604800] : [];
const planName = (card) => card.planType === 'plus' ? 'Plus' : card.planType === 'pro' ? 'Pro' : '套餐未知';
// A window past its reset time is no longer a reading.
const liveWindow = (card, seconds, now) => {
  const w = (card.quota || []).find((q) => q.seconds === seconds);
  return w && Number.isFinite(w.remaining) && w.remaining >= 0 && w.remaining <= 100 &&
    !(w.resetAt && !(Date.parse(w.resetAt) > now)) ? w : null;
};

/** A required window last read at 0% before its reset: the card cannot be used now. */
export function exclusiveExhausted(card, now) {
  return requiredWindows(card).some((seconds) => liveWindow(card, seconds, now)?.remaining === 0);
}

const isUsable = (card, now) => card.status === 'assigned' && Date.parse(card.endsAt) > now;

function stateText(card, now) {
  if (!isUsable(card, now)) {
    return card.status === 'needs_relogin' ? '需重新授权' : card.status === 'quota_pending' ? '核验中' :
      Date.parse(card.endsAt) <= now ? '已到期' : '不可用';
  }
  if (exclusiveExhausted(card, now)) return '额度已用完';
  // Without one current reading the card may work, but its quota is not known.
  return requiredWindows(card).some((seconds) => liveWindow(card, seconds, now)) ? '可用' : '额度待更新';
}

function blockedText(card, now) {
  switch (stateText(card, now)) {
    case '需重新授权': return '账号需要管理员重新授权，暂时无法查看密码和动态码。';
    case '核验中': return '账号正在核验，完成后即可查看密码和动态码。';
    case '已到期': return '账号已到期，密码和动态码已停止提供。';
    default: return '账号暂不可用，请联系管理员。';
  }
}

// The order automatic switching tries.
const byTerm = (a, b) => (Date.parse(a.endsAt) || Infinity) - (Date.parse(b.endsAt) || Infinity) ||
  (a.id < b.id ? -1 : a.id > b.id ? 1 : 0);

// Whichever clock ran further since the start: a monotonic clock may pause
// while the computer sleeps, and the wall clock may be set back.
const t0 = [performance.now(), Date.now()];
const elapsed = () => Math.max(performance.now() - t0[0], Date.now() - t0[1]);

const watching = () => !document.hidden && document.hasFocus();

/**
 * createExclusiveCard({op, onError, redraw}) — op(key, fn) runs an account
 * change with the window's busy state, redraw() renders the window again.
 * Secrets live only in this closure, for the card on screen, while the window
 * has focus.
 */
export function createExclusiveCard({ op, onError, redraw }) {
  let view = null, busy = null, shown = false;
  let viewed = '', picked = false;    // the card on screen, and whether the user chose it
  let password = null;                // {value, until}
  let code = null;                    // {value, until}
  let codeError = '', retryAt = 0;
  let asking = 0, reading = false;    // current code request; a password request is running
  let epoch = 0;                      // moves when the card or the focus changes
  let copied = '';
  let redrawTimer, tickTimer, copiedTimer;
  let dom = {};
  let autoRow, autoToggle;

  const cards = () => (view?.exclusiveAccounts || []).slice().sort(byTerm);
  const current = () => cards().find((a) => a.id === viewed);
  const signing = () => busy === 'exclusive-login' || busy === 'exclusive-logout';
  /** The login details of this card may be on screen now. */
  const open = (card) => shown && !!card && isUsable(card, viewNow(view)) && !signing();

  function forget() {
    password = code = null;
    codeError = '';
    retryAt = 0;
    asking++;
    epoch++;
  }

  function choose(id) {
    if (id === viewed) return;
    forget();
    copied = '';
    viewed = id;
    picked = true;
    redraw();
  }

  // ---------- secrets ----------

  // Offline, both fields go away together and a code read retries.
  function offline() {
    password = code = null;
    asking++;
    epoch++;
    retryAt = elapsed() + RETRY_MS;
    codeError = OFFLINE;
  }
  const isOffline = (e) => /网络/.test(e.message);

  async function fetchCode(card) {
    const id = card.id, turn = ++asking;
    retryAt = Infinity;
    const start = elapsed();
    try {
      const res = await call('exclusive_secret', { id, field: 'code' });
      if (turn !== asking || !watching()) return;
      if (!/^\d{6}$/.test(res?.value)) throw new Error('服务器响应无效，请稍后重试');
      // Counting from the request start never shows a code past its end.
      code = { value: res.value, until: start + Math.min(PERIOD * 1000, Math.max(0, res.expiresInMs || 0)) };
      retryAt = 0;
      const had = codeError;
      codeError = '';
      // An offline notice may still stand where the code belongs.
      if (had || !dom.code) redraw(); else paint();
    } catch (e) {
      if (turn !== asking) return;
      const before = codeError;
      if (isOffline(e)) offline();
      else {
        password = code = null;
        retryAt = elapsed() + RETRY_MS;
        codeError = e.message;
      }
      if (codeError !== before) redraw();
    }
  }

  async function readPassword(card) {
    if (password) return password.value;
    const turn = epoch;
    reading = true;
    try {
      const res = await call('exclusive_secret', { id: card.id, field: 'password' });
      if (typeof res?.value !== 'string' || !res.value) throw new Error('服务器响应无效，请稍后重试');
      return turn === epoch && watching() && open(current()) ? res.value : null;
    } catch (e) {
      if (turn !== epoch) return null;
      if (!isOffline(e)) throw e;
      offline();
      return null;
    } finally { reading = false; }
  }

  async function togglePassword(card) {
    if (reading) return;
    if (password) { password = null; redraw(); return; }
    try {
      const value = await readPassword(card);
      if (value != null) password = { value, until: elapsed() + PASSWORD_MS };
    } catch (e) { onError(e.message); }
    redraw();
  }

  async function copy(kind, card) {
    if (reading) return;
    try {
      let text = card.email;
      if (kind === 'password') text = await readPassword(card);
      if (kind === 'code') text = codeLeft() > CODE_GUARD ? code.value : null;
      if (text == null) { redraw(); return; }
      if (kind === 'email') await copyText(text);
      else {
        const end = kind === 'code' ? code.until - elapsed() : Date.parse(card.endsAt) - viewNow(view);
        await copySecret(text, Math.min(CLIP_MS, end));
      }
      copied = kind;
      clearTimeout(copiedTimer);
      copiedTimer = setTimeout(() => { copied = ''; redraw(); }, COPIED_MS);
      copiedTimer?.unref?.();
    } catch (e) { onError(e.message); }
    redraw();
  }

  const codeLeft = () => (code ? Math.max(0, Math.ceil((code.until - elapsed()) / 1000)) : 0);

  // ---------- clock ----------

  /** Updates the code and its ring in place. */
  function paint() {
    if (!dom.code) return;
    const left = codeLeft();
    dom.code.textContent = left ? code.value.slice(0, 3) + ' ' + code.value.slice(3) : '••• •••';
    dom.code.classList.toggle('is-hidden', !left);
    dom.seconds.textContent = left ? String(left) : '';
    dom.arc.setAttribute('stroke-dashoffset', String(RING * (1 - left / PERIOD)));
    dom.copyCode.disabled = left <= CODE_GUARD;
  }

  function tick() {
    const card = current();
    if (!watching() || !open(card)) {
      stopTick();
      const had = password || code;
      forget();
      if (had) redraw();
      return;
    }
    const now = elapsed();
    if (code && now >= code.until) code = null;
    if (!code && now >= retryAt) fetchCode(card);
    if (password && now >= password.until) { password = null; redraw(); }
    paint();
  }

  function stopTick() { clearInterval(tickTimer); tickTimer = null; }
  function startTick() {
    if (tickTimer || !watching() || !open(current())) return;
    tickTimer = setInterval(tick, 250);
    tickTimer?.unref?.();
    tick();
  }

  function leave() {
    stopTick();
    const had = password || code;
    forget();
    if (had) redraw();
  }
  window.addEventListener('blur', leave);
  window.addEventListener('focus', () => startTick());
  document.addEventListener('visibilitychange', () => (document.hidden ? leave() : startTick()));

  // Redraw at the next expiry, reset or countdown step while cards are shown.
  function schedule(list, now) {
    clearTimeout(redrawTimer);
    if (!list.length) return;
    let next = 60000;
    for (const a of list) {
      for (const t of [Date.parse(a.endsAt), ...(a.quota || []).map((w) => Date.parse(w.resetAt))]) {
        if (t > now) next = Math.min(next, t - now + 50);
      }
      // Count down each second only before expiry; an expired card waits for a snapshot.
      const end = Date.parse(a.endsAt);
      if (end > now && end - now < 60000) next = Math.min(next, 1000);
    }
    redrawTimer = setTimeout(redraw, Math.max(next, 250));
    redrawTimer?.unref?.();
  }

  // ---------- parts ----------

  const act = (label, name, key, onClick, extra) => btn({
    icon: name, iconOnly: true, variant: 'ghost', size: 'sm', title: label, cls: 'xc-act', fkey: 'xc:' + key, onClick, ...extra,
  });
  const copyButton = (kind, label, card, extra) => act(copied !== kind ? label : kind === 'email' ? '已复制' : '已复制，最多保留 15 秒',
    copied === kind ? 'check' : 'copy', 'copy-' + kind, () => copy(kind, card), extra);

  function identity(card, list, now) {
    const who = [h('span', { class: 'xc-mail', title: card.email }, card.email), h('span', { class: 'xc-tag' }, planName(card))];
    const row = h('div', { class: 'xc-id' });
    if (list.length > 1) {
      const b = h('button', {
        type: 'button', class: 'xc-pick', disabled: signing(), 'aria-haspopup': 'menu', 'aria-expanded': 'false',
        'aria-label': '选择要查看的账号，当前 ' + card.email, dataset: { fkey: 'xc:pick' },
      }, ...who, icon('chevron-down'));
      b.addEventListener('click', () => {
        if (b.getAttribute('aria-expanded') === 'true') { closeMenu(); return; }
        if (password) { password = null; showMask(); }
        openMenu(b, list.map((a) => ({
          label: a.email, checked: a.id === viewed, onSelect: () => choose(a.id),
          detail: planName(a) + ' · ' + stateText(a, now) + (a.email === view.installedEmail ? ' · 本机使用中' : ''),
        })), true, row);
      });
      row.append(b);
    } else row.append(h('div', { class: 'xc-pick' }, ...who));
    row.append(copyButton('email', '复制邮箱', card));
    return row;
  }

  // Masks in place: a redraw would detach the button the menu hangs on.
  function showMask() {
    if (!dom.password) return;
    dom.password.textContent = MASK;
    dom.password.classList.add('is-hidden');
    dom.eye.replaceChildren(icon('eye'));
    dom.eye.setAttribute('title', '显示密码');
    dom.eye.setAttribute('aria-label', '显示密码');
  }

  function details(card, now) {
    dom = {};
    const blocked = signing() ? '切换期间已收起登录资料。' : !isUsable(card, now) ? blockedText(card, now) : codeError;
    if (blocked) return [h('div', { class: 'xc-callout', role: 'status' }, blocked)];
    dom.password = h('span', { class: 'xc-value mono' + (password ? '' : ' is-hidden') }, password ? password.value : MASK);
    dom.code = h('span', { class: 'xc-code' });
    dom.seconds = h('b', null);
    const ring = svg('svg', { viewBox: '0 0 32 32' }, svg('circle', { class: 'xc-ring__track', cx: 16, cy: 16, r: 14 }),
      dom.arc = svg('circle', { class: 'xc-ring__arc', cx: 16, cy: 16, r: 14, 'stroke-dasharray': RING }));
    dom.copyCode = copyButton('code', '复制当前验证码', card);
    const rows = [
      h('div', { class: 'xc-line' }, h('span', { class: 'xc-label' }, '密码'), dom.password,
        dom.eye = act(password ? '隐藏密码' : '显示密码', password ? 'eye-off' : 'eye', 'eye', () => togglePassword(card)),
        copyButton('password', '复制密码', card)),
      h('div', { class: 'xc-line' }, h('span', { class: 'xc-label' }, '两步码'), dom.code,
        h('span', { class: 'xc-ring', 'aria-hidden': 'true' }, ring, dom.seconds), dom.copyCode),
    ];
    paint();
    return rows;
  }

  function quota(card, now) {
    const list = requiredWindows(card);
    const rows = list.map((seconds) => {
      const w = liveWindow(card, seconds, now), name = WINDOW_NAMES[seconds];
      const r = w?.remaining;
      const value = !w ? '—' : r === 0 ? '已用完' : r < 1 ? '不足 1%' : Number(r.toFixed(1)) + '%';
      const reset = !w ? '待更新' : w.resetAt ? dateText(w.resetAt) + ' 重置' : r === 0 ? '重置时间待更新' : '';
      return h('div', { class: 'xc-window' + (w && r <= 10 ? ' is-low' : '') },
        h('div', { class: 'xc-window__head' }, h('span', null, name), h('small', null, reset), h('strong', null, value)),
        w ? h('progress', { class: seconds === 604800 ? 'is-week' : null, max: 100, value: r, 'aria-label': name + '剩余额度' }) : null);
    });
    const note = card.quotaError || (card.status === 'quota_pending' ? '正在等待读数' : '');
    const refreshing = busy === 'exclusive-refresh';
    const cut = codeError === OFFLINE;
    return h('div', { class: 'xc-surface xc-quota num' },
      h('div', { class: 'xc-quota__head' }, h('h3', null, '剩余额度'),
        h('small', null, card.quotaUpdatedAt ? (cut ? '离线 · 上次读数 ' : note ? '上次读数 ' : '更新于 ') + dateText(card.quotaUpdatedAt) : '待更新'),
        h('button', {
          type: 'button', class: 'btn btn--ghost btn--sm btn--icon xc-act', title: '刷新额度', 'aria-label': '刷新额度',
          'aria-busy': refreshing ? 'true' : null, dataset: { fkey: 'xc:refresh' }, disabled: !!busy || cut || !isUsable(card, now),
          on: { click: () => op('exclusive-refresh', () => call('refresh_exclusive', { id: card.id })) },
        }, refreshing ? spinner() : icon('refresh'))),
      ...rows, note ? h('div', { class: 'xc-warn' }, note) : null);
  }

  // One switch node per window, so a click never loses focus to a rebuilt row.
  function auto() {
    if (!autoRow) {
      autoToggle = toggle({ checked: false, labelledby: 'exclusive-auto', fkey: 'exclusive-auto',
        onChange: async (enabled, revert) => {
          toggleBusy(autoToggle, true);
          let ok = false;
          try { ok = await op('exclusive-auto', () => call('set_exclusive_auto_switch', { enabled })); }
          finally { toggleBusy(autoToggle, false); }
          if (!ok) revert();
        } });
      autoRow = h('div', { class: 'xc-auto' }, h('span', { id: 'exclusive-auto' }, '额度用完自动切换'), autoToggle);
    }
    if (!autoToggle.hasAttribute('aria-disabled')) autoToggle.setAttribute('aria-checked', view.exclusiveAutoSwitch ? 'true' : 'false');
    autoToggle.disabled = accountsLocked(view) || (!!busy && busy !== 'exclusive-auto');
    return autoRow;
  }

  function login(card, now) {
    const installed = view.installedEmail || '';
    const active = installed === card.email;
    const pending = !active && !!view.exclusiveSwitching && card.isCurrent;
    // With automatic switching the server would leave an empty card at once.
    const empty = !active && isUsable(card, now) && exclusiveExhausted(card, now);
    let label = installed ? '切换到此账号' : '一键上号', run = () => call('set_exclusive_current', { id: card.id });
    let status = installed ? view.restoreRestartsDesktop ? '切换会重启 ChatGPT，运行中的任务会中断' : '本机当前使用 ' + installed :
      view.restartsDesktop ? '上号会重启 ChatGPT，运行中的任务会中断' : '本机未上号 · ChatGPT 与 Codex CLI';
    if (active) {
      label = '退出本机登录';
      run = () => call('restore_personal');
      status = view.restoreRestartsDesktop ? '退出会重启 ChatGPT，运行中的任务会中断' : '本机正在使用 · ChatGPT 与 Codex CLI';
    } else if (pending) {
      label = installed ? '切换中…' : '取消上号';
      run = () => call('stop_hosting');
      status = '正在将此账号用于本机';
    } else if (empty) status = '额度已用完，重置后可用于本机';
    const key = active || pending ? 'exclusive-logout' : 'exclusive-login';
    const working = busy === 'exclusive-login' || busy === 'exclusive-logout';
    return h('div', { class: 'xc-login' },
      btn({
        label, block: true, variant: active || pending ? 'secondary' : 'primary', fkey: 'xc:login',
        busy: working, busyLabel: busy === 'exclusive-logout' ? '退出中…' : installed ? '切换中…' : '上号中…',
        disabled: !!busy || accountsLocked(view) || empty || (pending && !!installed) ||
          // Signing out and cancelling stay possible without a network.
          (!active && !pending && (!isUsable(card, now) || codeError === OFFLINE)),
        onClick: () => op(key, run),
      }),
      h('div', { class: 'xc-status', role: 'status' }, status));
  }

  // ---------- render ----------

  function render(v, busyKey) {
    view = v;
    busy = busyKey;
    shown = true;
    const now = viewNow(v);
    const list = cards();
    schedule(list, now);
    if (!list.length) {
      stopTick();
      forget();
      dom = {};
      viewed = '';
      picked = false;
      return [h('div', { class: 'xc-surface empty-state' }, icon('user', 'xc-empty'),
        h('div', { class: 'empty-state__title' }, '等待管理员开通'),
        h('div', { class: 'empty-state__sub' }, '分配后，你的账号会出现在这里。'),
        btn({ label: '刷新账号列表', variant: 'secondary', size: 'sm', fkey: 'xc:reload', disabled: !!busy,
          busy: busy === 'exclusive-reload', busyLabel: '刷新中…', onClick: () => op('exclusive-reload', () => call('pull_now')) }))];
    }
    // Follow this computer's card until the user looks at another one.
    if (!picked || !list.some((a) => a.id === viewed)) {
      picked = false;
      const next = (list.find((a) => a.email === v.installedEmail) || list.find((a) => a.isCurrent && isUsable(a, now)) ||
        list.find((a) => isUsable(a, now)) || list[0]).id;
      if (next !== viewed) { forget(); viewed = next; }
    }
    const card = current();
    if (!open(card)) forget();
    const nodes = [
      v.exclusiveAllExhausted ? h('div', { class: 'xc-callout xc-callout--warn', role: 'status' },
        '所有账号的额度都已用完，恢复后会自动使用。') : null,
      h('div', { class: 'xc-surface' }, identity(card, list, now), ...details(card, now)),
      quota(card, now),
      h('div', { class: 'xc-term' }, icon('calendar'),
        h('div', { class: 'xc-term__text' }, h('strong', null, '服务有效期'), h('small', { class: 'num' }, dateText(card.endsAt, true) + ' 到期 · 本地时间')),
        h('span', { class: 'xc-term__left num' }, termLeft(card.endsAt, now))),
      list.some((a) => isUsable(a, now)) ? auto() : null,
      login(card, now),
    ].filter(Boolean);
    queueMicrotask(startTick);
    return nodes;
  }

  return {
    render,
    /** Escape hides a revealed password first. */
    escape() {
      if (!password) return false;
      password = null;
      redraw();
      return true;
    },
    /** The window shows something else: wipe the hidden card and stop asking. */
    hide() {
      if (!shown) return;
      shown = false;
      stopTick();
      clearTimeout(redrawTimer);
      forget();
      showMask();
      paint();
      dom = {};
    },
    /** The window closed: the next opening starts on this computer's card. */
    reset() { leave(); picked = false; },
  };
}

function svg(tag, attrs, ...kids) {
  const el = document.createElementNS('http://www.w3.org/2000/svg', tag);
  for (const [k, v] of Object.entries(attrs)) el.setAttribute(k, String(v));
  el.append(...kids);
  return el;
}
