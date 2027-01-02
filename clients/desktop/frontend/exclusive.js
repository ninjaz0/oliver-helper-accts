// exclusive.js — the account card of an exclusive user (docs/exclusive/prototype.html).
// Shared by the popover and the settings window; each window owns one instance.
import {
  refresh as renew, h, btn, icon, spinner, toggle, toggleBusy, openMenu, closeMenu, call, copyText, copySecret, accountsLocked, viewNow, liveSnapshot, addressRow, openModal,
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

/** Within the last three days, as on the website. */
const endsSoon = (card, now) => !card.renewed && Date.parse(card.endsAt) > now && Date.parse(card.endsAt) - now <= 3 * 86400000;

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

// Match the server's quotaShown. An older reading remains useful as a value but
// does not prove that a card is used up or has quota left.
const SAMPLE_MS = 45 * 60000;
function trustedQuota(card, now) {
  const age = now - Date.parse(card.quotaUpdatedAt);
  const windows = requiredWindows(card);
  return card.status === 'assigned' && !card.quotaError && age >= 0 && age < SAMPLE_MS &&
    windows.length > 0 && windows.every(seconds => liveWindow(card, seconds, now));
}
// Keep the wording in sync with the portal. The server supplies the estimate.
const DAY = 86400000;
const weekday = date => '周' + '日一二三四五六'[date.getDay()];

function forecastText(seconds, empty, reset, now) {
  const delta = empty - now;
  if (delta <= 1800000) return '半小时内用完';
  if (delta > 2 * DAY) return '撑不到' + weekday(new Date(reset)) + '重置';
  if (delta > DAY) return weekday(new Date(empty)) + '用完';
  const short = seconds === 18000;
  const d = new Date(empty);
  if (short) d.setMinutes(d.getMinutes() + 30);
  const h = d.getHours(), today = d.toDateString() === new Date(now).toDateString();
  const day = today ? '今天' : '明天';
  const when = h >= 18 ? (today ? '今晚' : '明晚') : day + (h < 6 ? '凌晨' : h < 12 ? '上午' : h < 13 ? '中午' : '下午');
  return when + (short ? ` ${h > 12 ? h - 12 : h} 点左右` : '') + '用完';
}

function forecast(card, w, now) {
  const p = card.quotaForecast;
  if (!p || p.seconds !== w?.seconds || !card.autoCandidate || card.signinLost || card.quotaFailed ||
      !trustedQuota(card, now) || now - Date.parse(card.quotaUpdatedAt) >= 15 * 60000 ||
      !(Date.parse(card.quotaValidUntil) > now && Date.parse(p.validUntil) > now) ||
      !card.quota.every(q => q.remaining > 0 && Date.parse(q.resetAt) > now)) return null;
  const empty = Date.parse(p.emptyAt);
  if (!(empty > now && empty < Math.min(Date.parse(w.resetAt), Date.parse(card.endsAt)))) return null;
  return h('div', { class: 'xc-warn xc-forecast' }, '照现在的速度，' + forecastText(w.seconds, empty, w.resetAt, now));
}

export function exclusiveExhausted(card, now) {
  return trustedQuota(card, now) && requiredWindows(card).some(seconds => liveWindow(card, seconds, now).remaining === 0);
}

// Without an end the clock of the service stands still.
const isUsable = (card, now) => card.status === 'assigned' && (!card.endsAt || Date.parse(card.endsAt) > now);

// A card counts until its term ends, also while something is wrong with it, so
// that what depends on the number does not come and go. web/exclusive.js counts
// the same way.
export const cardsInService = (cards, now) => (cards || []).filter((a) =>
  a.status !== 'expired' && (!a.endsAt || Date.parse(a.endsAt) > now)).length;

/** A sign-in to one of the cards is under way in a window of its own. */
const signingIn = (s) => ['preparing', 'window', 'browser', 'saving', 'installing'].includes(s?.phase);

// Nobody has signed in to this card on this computer, or that login has ended.
const needsLogin = (card) => card.login === 'required' || card.login === 'broken';

function stateText(card, now) {
  if (!isUsable(card, now)) {
    return { needs_relogin: '需重新授权', quota_pending: '核验中', update_required: '需更新客户端', fault: '等待处理' }[card.status] ||
      (Date.parse(card.endsAt) <= now ? '已到期' : '不可用');
  }
  if (needsLogin(card)) return card.login === 'broken' ? '需重新登录' : '本机未登录';
  if (exclusiveExhausted(card, now)) return '额度已用完';
  return trustedQuota(card, now) ? '可用' : '额度待核验';
}

function blockedText(card, now) {
  switch (stateText(card, now)) {
    case '需重新授权': return '账号需要管理员重新授权，暂时无法查看密码和动态码。';
    case '核验中': return '账号正在核验，完成后即可查看密码和动态码。';
    case '已到期': return '账号已到期，密码和动态码已停止提供。';
    case '需更新客户端': return '这个账号要在电脑上登录，请先把 Oliver ACCTS 更新到最新版本。';
    case '等待处理': return 'OpenAI 没有接受这个账号的登录，请联系管理员处理。处理期间不扣服务时间。';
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
 * held() says that nothing may begin here before an update.
 * Secrets live only in this closure, for the card on screen, while the window
 * has focus.
 */
export function createExclusiveCard({ op, onError, redraw, refresh, confirmExit, signin = () => null, held = () => false, openShop, install = () => ({ leads: false, nodes: [] }) }) {
  let view = null, busy = null, shown = false;
  let viewed = '', picked = false;    // the card on screen, and whether the user chose it
  let sought = '';                    // the email of one that may still be on its way
  let password = null;                // {value, until}
  let code = null;                    // {value, until}
  let codeError = '', retryAt = 0;
  let asking = 0, reading = false;    // current code request; a password request is running
  let epoch = 0;                      // moves when the card or the focus changes
  let copied = '', copySeq = 0, refreshStatus = '';
  let windowVisible = true, menu = false, focused = true, menuKey, cardKey;
  let copyNotice;
  const visible = () => windowVisible && focused && shown && watching();
  const same = (turn, id) => turn === epoch && id === viewed && visible() && !menu && !accountsLocked(view);
  let redrawTimer, tickTimer, copiedTimer, asked = false;
  let dom = {};

  const cards = () => (view?.exclusiveAccounts || []).slice().sort(byTerm);
  const current = () => cards().find((a) => a.id === viewed);
  const signing = () => !!view?.exclusiveSwitching || busy === 'exclusive-login' || busy === 'exclusive-logout' || signin()?.phase === 'installing';
  const running = () => signingIn(signin());
  // Once the account is on its way here it is too late, unless that waits for
  // another address.
  const tooLate = () => signin()?.phase === 'installing' && !signin().ask;
  /** The login details of this card may be on screen now. */
  // A sign-in waits for another address. The server gives nothing meanwhile.
  const stopped = () => signin()?.show === 'paused';
  const open = (card) => visible() && !menu && !view?.pause && !stopped() && !view?.secretsPaused && !view?.pauseOver && !accountsLocked(view) && !!card && !card.hideInfo && isUsable(card, viewNow(view)) && !signing();

  // Losing permission or reaching the deadline must not wait for a window redraw.
  function conceal() {
    password = null;
    showMask();
  }

  // The user goes on with an address of a low score, and has read what that means.
  const pauseKey = (p) => p?.canContinue && p.rule === 'score' && p.cardId && Number.isSafeInteger(p.heldAt) && p.heldAt > 0 &&
    p.title && p.notice ? JSON.stringify([p.cardId, p.heldAt, p.line, p.title, p.notice]) : '';
  // Either the account in use is paused, or a sign-in to one was refused.
  const pauseFor = (v, refused) => refused ? v.signinPause : v.pause;
  // An account that shall only be able to take over is of no use without that.
  const wanted = () => !signin()?.spare || view.exclusiveAutoSwitch;
  function mayAsk(refused) {
    const id = pauseFor(view, refused)?.cardId, card = refused ? cards().find((a) => a.id === id) : current();
    return visible() && !menu && !busy && !held() && !accountsLocked(view) &&
      card && card.id === id && isUsable(card, viewNow(view)) && !(refused && (view.pause || running() || !wanted()));
  }
  let question = null;
  function goOn(p, refused = false) {
    const key = pauseKey(p);
    if (question || !key || !mayAsk(refused) || key !== pauseKey(pauseFor(view, refused))) return;
    const close = () => {
      if (question?.close !== close) return;
      question = null;
      m.close();
    };
    const m = openModal({ role: 'dialog', labelledby: 'ip-go-on', onCancel: close });
    const change = btn({ label: '换 IP', variant: 'primary', onClick: close });
    question = { key, close, refused };
    m.dialog.append(h('h2', { class: 'modal__title', id: 'ip-go-on' }, p.title), h('p', { class: 'modal__body' }, p.notice),
      h('div', { class: 'modal__btns' }, btn({ label: '仍要继续', variant: 'secondary', onClick: () => {
        if (question?.close !== close) return;
        if (!mayAsk(refused) || key !== pauseKey(pauseFor(view, refused))) return close();
        close();
        const spare = signin()?.spare, answer = { cardId: p.cardId, heldAt: p.heldAt, ...(p.line && { line: p.line }) };
        if (!refused) op('ip-continue', () => call('ip_continue', answer));
        else op('exclusive-signin', async () => {
          await call('ip_continue', { ...answer, signin: true });
          // One that shall only be able to take over must not end up in use.
          return call('start_card_signin', ...(spare ? [] : [{ id: p.cardId }]));
        });
      } }), change));
    change.focus();
  }

  function forget() {
    clearTimeout(copiedTimer);
    copySeq++;
    reading = false;
    copied = refreshStatus = '';
    if (copyNotice) copyNotice.textContent = '';
    conceal();
    code = null;
    paint();
    codeError = '';
    retryAt = 0;
    asking++;
    epoch++;
  }

  function choose(id) {
    if (id === viewed || !cards().some(a => a.id === id)) return;
    forget();
    copied = '';
    viewed = id;
    picked = true;
    redraw();
  }

  // ---------- secrets ----------

  // Offline, both fields go away together and a code read retries.
  function offline() {
    forget();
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
      if (turn !== asking || id !== viewed || !open(current())) return;
      if (!/^\d{6}$/.test(res?.value)) throw new Error('服务器响应无效，请稍后重试');
      // Counting from the request start never shows a code past its end.
      code = { value: res.value, until: start + Math.min(PERIOD * 1000, Math.max(0, res.expiresInMs || 0)) };
      retryAt = 0;
      const had = codeError;
      codeError = '';
      // An offline notice may still stand where the code belongs.
      if (had || !dom.code) redraw(); else paint();
    } catch (e) {
      if (turn !== asking || id !== viewed || !open(current())) return;
      const before = codeError;
      if (isOffline(e)) offline();
      else {
        conceal();
        code = null;
        paint();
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
    redraw();
    try {
      const res = await call('exclusive_secret', { id: card.id, field: 'password' });
      if (typeof res?.value !== 'string' || !res.value) throw new Error('服务器响应无效，请稍后重试');
      return turn === epoch && watching() && open(current()) ? res.value : null;
    } catch (e) {
      if (turn !== epoch) return null;
      if (!isOffline(e)) throw e;
      offline();
      redraw();
      return null;
    } finally { if (turn === epoch) reading = false; }
  }

  async function togglePassword(card) {
    if (watching()) focused = true;
    if (reading || !open(card) || viewed !== card.id) return;
    const turn = epoch;
    if (password) { conceal(); redraw(); return; }
    try {
      const value = await readPassword(card);
      if (value != null && same(turn, card.id) && open(current())) password = { value, until: elapsed() + PASSWORD_MS };
    } catch (e) { onError(e.message); }
    redraw();
  }

  async function copy(kind, card) {
    const turn = epoch;
    if (!same(turn, card.id) || (kind !== 'email' && (reading || !open(card)))) return;
    const seq = ++copySeq;
    clearTimeout(copiedTimer);
    copied = '';
    const valid = () => seq === copySeq && same(turn, card.id) && (kind === 'email' || open(current()));
    try {
      let text = card.email;
      if (kind === 'password') text = await readPassword(card);
      if (kind === 'code') text = codeLeft() > CODE_GUARD ? code.value : null;
      if (!valid()) return;
      if (text == null) { redraw(); return; }
      if (kind === 'email') await copyText(text);
      else {
        const end = kind === 'code' ? code.until - elapsed() : card.endsAt ? Date.parse(card.endsAt) - viewNow(view) : CLIP_MS;
        await copySecret(text, Math.min(CLIP_MS, end));
      }
      if (!valid()) return;
      copied = kind;
      clearTimeout(copiedTimer);
      copiedTimer = setTimeout(() => { if (valid()) { copied = ''; redraw(); } }, COPIED_MS);
      copiedTimer?.unref?.();
    } catch (e) { if (valid()) onError(e.message); }
    if (valid()) redraw();
  }

  const codeLeft = () => (code ? Math.max(0, Math.ceil((code.until - elapsed()) / 1000)) : 0);

  // ---------- clock ----------

  /** Updates the code and its ring in place. */
  function paint() {
    if (!dom.code) return;
    const left = codeLeft(), text = left ? code.value.slice(0, 3) + ' ' + code.value.slice(3) : '••• •••';
    if (dom.code.textContent !== text) {
      const had = !!dom.code.textContent;
      dom.code.textContent = text;
      if (had) renew(dom.code);
    }
    dom.code.classList.toggle('is-hidden', !left);
    dom.seconds.textContent = left ? String(left) : '';
    dom.arc.setAttribute('stroke-dashoffset', String(RING * (1 - (left ? (code.until - elapsed()) / 1000 : 0) / PERIOD)));
    dom.copyCode.disabled = reading || left <= CODE_GUARD;
    const hint = left > 0 && left <= CODE_GUARD ? '即将刷新，请稍候' : '';
    if (dom.guard.textContent !== hint) dom.guard.textContent = hint;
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
    if (password && now >= password.until) { conceal(); redraw(); }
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
    focused = false;
    question?.close();
    stopTick();
    forget();
    if (menu) closeMenu();
    if (shown) redraw();
  }
  function resume() {
    focused = true;
    if (shown && windowVisible) { redraw(); startTick(); }
  }
  window.addEventListener('blur', leave);
  window.addEventListener('focus', resume);
  document.addEventListener('visibilitychange', () => document.hidden ? leave() : resume());

  // Redraw at the next expiry, reset or countdown step while cards are shown.
  function schedule(list, now) {
    clearTimeout(redrawTimer);
    if (!list.length) return;
    let next = 60000;
    for (const a of list) {
      const deadlines = [Date.parse(a.endsAt), ...(a.quota || []).map((w) => Date.parse(w.resetAt))];
      if (a.quotaForecast) deadlines.push(Date.parse(a.quotaForecast.validUntil), Date.parse(a.quotaForecast.emptyAt),
        Date.parse(a.quotaUpdatedAt) + 15 * 60000, Date.parse(a.quotaValidUntil));
      for (const t of deadlines) {
        if (t > now) next = Math.min(next, t - now + 50);
      }
      // Count down each second only before expiry; an expired card waits for a snapshot.
      const end = Date.parse(a.endsAt);
      const staleAt = Date.parse(a.quotaUpdatedAt) + SAMPLE_MS;
      if (end > now && staleAt > now) next = Math.min(next, staleAt - now + 10);
      if (end > now) next = Math.min(next, end - now <= 60000 ? 1000 : end - now - 60000 + 20);
    }
    redrawTimer = setTimeout(redraw, Math.max(next, 250));
    redrawTimer?.unref?.();
  }

  // ---------- parts ----------

  const act = (label, name, key, onClick, extra) => btn({
    icon: name, iconOnly: true, variant: 'ghost', size: 'sm', title: label, cls: 'xc-act', fkey: 'xc:' + key, onClick, ...extra,
  });
  const copyButton = (kind, label, card, extra) => act(copied !== kind ? label : kind === 'email' ? '已复制' : '已复制，最迟 15 秒后尝试清空，系统占用时自动重试',
    copied === kind ? 'check' : 'copy', 'copy-' + kind, () => copy(kind, card), extra);

  function identity(card, list, now) {
    const who = [h('span', { class: 'xc-mail', title: card.email, dataset: { part: 'mail' } }, card.email), h('span', { class: 'xc-tag' }, planName(card))];
    const row = h('div', { class: 'xc-id' });
    if (list.length > 1) {
      const b = h('button', {
        type: 'button', class: 'xc-pick', disabled: signing(), 'aria-haspopup': 'menu', 'aria-expanded': 'false',
        'aria-label': '选择要查看的账号，当前 ' + card.email, dataset: { fkey: 'xc:pick' },
      }, ...who, icon('chevron-down'));
      b.addEventListener('click', () => {
        if (b.getAttribute('aria-expanded') === 'true') { closeMenu(); return; }
        if (!visible() || viewed !== card.id || signing()) return;
        menu = true;
        stopTick();
        forget();
        for (const [button, label] of [[dom.copyEmail, '复制邮箱'], [dom.copyPassword, '复制密码'], [dom.copyCode, '复制当前验证码']]) {
          if (!button) continue;
          button.replaceChildren(icon('copy'));
          button.title = label;
          button.setAttribute('aria-label', label);
        }
        const turn = epoch;
        openMenu(b, list.map((a) => ({
          label: a.email, checked: a.id === viewed, onSelect: () => { if (turn === epoch && visible()) choose(a.id); },
          detail: planName(a) + ' · ' + stateText(a, now) + (a.email === view.installedEmail ? ' · 本机使用中' : ''),
        })), true, row, () => {
          menu = false;
          const restore = b;
          queueMicrotask(() => {
            if (!visible()) return;
            const refocus = document.activeElement === restore || !restore?.isConnected && document.activeElement === document.body;
            redraw();
            if (refocus) document.querySelector('[data-fkey="xc:pick"],[data-fkey="xc:copy-email"]')?.focus();
          });
        });
      });
      row.append(b);
    } else row.append(h('div', { class: 'xc-pick' }, ...who));
    if (!card.hideInfo) row.append(dom.copyEmail = copyButton('email', '复制邮箱', card));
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
    if (card.hideInfo) {
      if (isUsable(card, now)) return [];
      const text = card.status === 'fault' || card.status === 'update_required' ? blockedText(card, now) : stateText(card, now);
      return [h('div', { class: 'xc-callout', role: 'status' }, text)];
    }
    const blocked = accountsLocked(view) ? '当前只读或操作受限，已收起登录资料。' : signing() ? '切换期间已收起登录资料。' : !isUsable(card, now) ? blockedText(card, now) : codeError;
    if (blocked) return [h('div', { class: 'xc-callout', role: 'status' }, blocked)];
    dom.password = h('span', { class: 'xc-value mono' + (password ? '' : ' is-hidden'), dataset: { part: 'password' } }, password ? password.value : MASK);
    dom.code = h('span', { class: 'xc-code' });
    dom.seconds = h('b', null);
    const ring = svg('svg', { viewBox: '0 0 32 32' }, svg('circle', { class: 'xc-ring__track', cx: 16, cy: 16, r: 14 }),
      dom.arc = svg('circle', { class: 'xc-ring__arc', cx: 16, cy: 16, r: 14, 'stroke-dasharray': RING }));
    dom.copyCode = copyButton('code', '复制当前验证码', card);
    dom.guard = h('small', { role: 'status', class: 'xc-warn' });
    const rows = [
      h('div', { class: 'xc-line' }, h('span', { class: 'xc-label' }, '密码'), dom.password,
        dom.eye = act(password ? '隐藏密码' : '显示密码', password ? 'eye-off' : 'eye', 'eye', () => togglePassword(card), { disabled: reading }),
        dom.copyPassword = copyButton('password', '复制密码', card, { disabled: reading })),
      h('div', { class: 'xc-line' }, h('span', { class: 'xc-label' }, '两步码'), dom.code,
        h('span', { class: 'xc-ring', 'aria-hidden': 'true' }, ring, dom.seconds), dom.copyCode),
      dom.guard,
      reading ? h('small', { role: 'status' }, '正在读取密码，暂不能复制两步码') : null,
      copyNotice = copied && copied !== 'email' ? h('small', { role: 'status' }, '已复制，最迟 15 秒后尝试清空，系统占用时自动重试') : null,
    ];
    paint();
    return rows.filter(Boolean);
  }

  function quota(card, now) {
    const unknown = needsLogin(card) && !card.quota?.length;
    const list = unknown ? [] : requiredWindows(card);
    const rows = list.map((seconds) => {
      const w = liveWindow(card, seconds, now), name = WINDOW_NAMES[seconds];
      const r = w?.remaining;
      const value = !w ? '—' : r === 0 ? (trustedQuota(card, now) ? '已用完' : '上次 0%') : r < 1 ? '不足 1%' : Number(r.toFixed(1)) + '%';
      const reset = !w ? '待更新 · 待核验' : w.resetAt ? dateText(w.resetAt) + ' 重置' : r === 0 ? '重置时间待更新' : '';
      return h('div', { class: 'xc-window' + (w && r <= 10 ? ' is-low' : '') },
        h('div', { class: 'xc-window__head' }, h('span', null, name), h('small', null, reset), h('strong', null, value)),
        w ? h('progress', { class: seconds === 604800 ? 'is-week' : null, max: 100, value: r, dataset: { bar: seconds }, 'aria-label': name + '剩余额度' }) : null,
        w && liveSnapshot(view) && codeError !== OFFLINE ? forecast(card, w, now) : null);
    });
    const uncertain = stateText(card, now) === '额度待核验' || card.status === 'quota_pending';
    const note = [card.quotaError, uncertain ? '额度待核验，请刷新重查' : '', refreshStatus].filter(Boolean).join(' · ');
    const refreshing = refreshStatus === '正在刷新…';
    const cut = codeError === OFFLINE;
    return h('div', { class: 'xc-surface xc-quota num' },
      h('div', { class: 'xc-quota__head' }, h('h3', null, '剩余额度'),
        h('small', null, unknown ? '上号后显示' : card.quotaUpdatedAt ? (cut ? '离线 · 上次读数 ' : uncertain ? '上次读数 ' : '更新于 ') + dateText(card.quotaUpdatedAt) : '待更新'),
        h('button', {
          type: 'button', class: 'btn btn--ghost btn--sm btn--icon xc-act', title: '刷新额度', 'aria-label': '刷新额度',
          'aria-busy': refreshing ? 'true' : null, dataset: { fkey: 'xc:refresh' }, disabled: !!busy || cut || accountsLocked(view) || signing() || needsLogin(card) || !isUsable(card, now) && card.status !== 'quota_pending',
          on: { click: async () => {
            const turn = epoch, valid = () => same(turn, card.id);
            if (!valid() || view.pause || view.pauseOver || busy || signing() || cut) return;
            refreshStatus = '正在刷新…';
            const ok = await op('exclusive-refresh', () => call('refresh_exclusive', { id: card.id }), valid);
            if (!valid()) return;
            refreshStatus = ok ? '已请求刷新' : '刷新失败';
            redraw();
          } },
        }, refreshing ? spinner() : icon('refresh'))),
      ...rows, note ? h('div', { class: 'xc-warn' }, note) : null);
  }

  const restarts = (first) => first ? !!(view?.restartsDesktop || view?.restoreRestartsDesktop) :
    !!(view?.installedEmail ? view.restoreRestartsDesktop : view?.restartsDesktop);

  // ChatGPT may have been started since the last push. Look again, and if the
  // card did not say what a click interrupts, say it first.
  async function press(card, first, run) {
    if (asked) return;
    const told = restarts(first), installed = view?.installedEmail, wanted = view?.exclusiveCurrentId;
    asked = true;
    try { await refresh?.(); } catch (e) { onError(e.message); return; } finally { asked = false; }
    // Each of these has redrawn the button. A window that lost the focus has not:
    // the click still counts.
    if (!shown || view?.pause || view?.pauseOver || busy || installed !== view?.installedEmail || wanted !== view?.exclusiveCurrentId || card.id !== viewed || accountsLocked(view) || signing() || running()) return;
    if (!told && restarts(first)) redraw();
    else run();
  }

  /** Where login has no place, a sign-in under way can still be cancelled. */
  const cancelSignin = () => h('div', { class: 'xc-login' },
    btn({ label: '取消登录', block: true, variant: 'secondary', fkey: 'xc:login', disabled: !!busy || tooLate(),
      onClick: () => op('exclusive-signin', () => call('cancel_card_signin')) }));

  function login(card, now) {
    const installed = view.installedEmail || '';
    const active = installed === card.email;
    const pending = !active && !!view.exclusiveSwitching && card.isCurrent;
    let label = installed ? '切换到此账号' : '一键上号', run = () => call('set_exclusive_current', { id: card.id });
    let status = installed ? view.restoreRestartsDesktop ? '切换会重启 ChatGPT，运行中的任务会中断' : '本机当前使用 ' + installed :
      view.restartsDesktop ? '上号会重启 ChatGPT，运行中的任务会中断' : '';
    // The server can still deliver some cards, but this computer should have
    // its own login. A sign-in goes on in a window and ends by using the card.
    const first = !active && isUsable(card, now) && (needsLogin(card) || card.login === 'server' && !!view.exclusiveClientLogin);
    // With automatic switching the server would leave an empty card at once. A
    // sign-in stays possible: it is the way to a new reading.
    const empty = !active && !first && isUsable(card, now) && exclusiveExhausted(card, now);
    if (first) {
      run = () => call('start_card_signin', { id: card.id });
      status = (card.login === 'broken' ? '这台电脑的登录已失效，需要重新登录一次。' : '第一次上号会打开登录窗口，自动完成登录。') +
        (view.restartsDesktop || view.restoreRestartsDesktop ? '完成后会重启 ChatGPT' : '');
    }
    if (running()) {
      return h('div', { class: 'xc-login' }, ...install(active).nodes,
        btn({ label: '取消登录', block: true, variant: 'secondary', fkey: 'xc:login', disabled: !!busy || tooLate(),
          onClick: () => op('exclusive-signin', () => call('cancel_card_signin')) }));
    }
    if (active) {
      label = '退出本机登录';
      run = () => call('restore_personal');
      status = view.restoreRestartsDesktop ? '退出会重启 ChatGPT，运行中的任务会中断' : '';
    } else if (pending) {
      label = installed ? '切换中…' : '取消上号';
      run = () => call('stop_hosting', { cancel: card.id });
      status = '正在将此账号用于本机';
    } else if (empty) status = '额度已用完，重置后可用于本机';
    const key = active || pending ? 'exclusive-logout' : first ? 'exclusive-signin' : 'exclusive-login';
    const working = busy === 'exclusive-login' || busy === 'exclusive-logout';
    const chatgpt = install(active);
    return h('div', { class: 'xc-login' }, ...chatgpt.nodes,
      btn({
        label, block: true, variant: active || pending || chatgpt.leads ? 'secondary' : 'primary', fkey: 'xc:login',
        busy: working, busyLabel: busy === 'exclusive-logout' ? '退出中…' : installed ? '切换中…' : '上号中…',
        disabled: !!busy || accountsLocked(view) || empty || (pending && !!installed) ||
          // Signing out and cancelling stay possible without a network.
          (!active && !pending && (held() || !isUsable(card, now) || codeError === OFFLINE)),
        onClick: () => pending ? op(key, run) : press(card, first, () => active && confirmExit ? confirmExit(run) : op(key, run)),
      }),
      status ? h('div', { class: 'xc-status', role: 'status' }, status) : null);
  }

  /** How the sign-in in the window is getting on, or why it failed. */
  function progress(list) {
    const s = signin();
    if (!s?.phase || s.phase === 'done' || (s.phase === 'failed' || s.show === 'paused') && view.pause) return null; // the notice above says what matters now
    const act = (label, method, key, params) => btn({ label, variant: 'ghost', size: 'sm', fkey: 'xc:' + key, disabled: !!busy,
      onClick: () => op('exclusive-signin', () => call(method, params)) });
    if (s.phase === 'failed') {
      if (s.kept && !view.signinWaits?.includes(s.id)) return null; // the server has it by now, or did not want it
      const old = !view.pause && !view.pauseOver && list.find((a) => a.id === s.id && a.login === 'server');
      const p = view.signinPause, low = !view.pause && wanted() && pauseKey(p) && p.cardId === s.id && list.some((a) => a.id === s.id && isUsable(a, viewNow(view)));
      return h('div', { class: 'xc-callout xc-callout--warn', role: 'alert', dataset: { part: 'signin', enter: '' } }, h('div', null, s.error || '没有登录成功，请重试。'),
        h('div', { class: 'xc-callout__end' }, low ? btn({ label: '继续使用', variant: 'ghost', size: 'sm', fkey: 'xc:signin-go-on', disabled: !!busy || held() || accountsLocked(view),
          onClick: () => goOn(p, true) }) : null, act('知道了', 'stop_card_signin', 'signin-ok'),
          old ? act('先用原来的方式上号', 'set_exclusive_current', 'signin-old', { id: old.id }) : null));
    }
    const email = list.length > 1 && s.id !== viewed && list.find((a) => a.id === s.id)?.email;
    return h('div', { class: 'xc-callout' + (s.ask ? ' xc-callout--warn' : ''), role: 'status', dataset: { part: 'signin', enter: '' } },
      h('div', { class: 'xc-callout__head' }, s.ask ? null : spinner(), h('strong', null, s.phase === 'window' && !s.ask && !s.until ? '正在登录' : s.step || '正在登录'), email ? h('small', null, email) : null),
      s.note && (s.ask || s.phase !== 'window') ? h('div', null, s.note) : null,
      s.phase === 'window' ? h('div', { class: 'xc-callout__end' }, act('显示登录窗口', 'show_card_signin', 'signin-show')) : null);
  }

  // ---------- render ----------

  const fingerprint = card => card && JSON.stringify([card.id, card.email, card.hideInfo, card.status, card.endsAt, card.renewed, card.isCurrent, card.login]);

  function render(v, busyKey) {
    if (view && (v.installedEmail !== view.installedEmail || v.exclusiveCurrentId !== view.exclusiveCurrentId ||
        v.exclusiveSwitching !== view.exclusiveSwitching)) {
      question?.close();
      forget();
      if (menu) closeMenu();
    }
    view = v;
    busy = busyKey;
    shown = true;
    const now = viewNow(v);
    const list = cards();
    const signature = JSON.stringify(list.map(a => [a.id, a.email, stateText(a, now)]));
    if (menu && (signature !== menuKey || signing() || accountsLocked(view) || !visible())) {
      forget();
      closeMenu();
    }
    menuKey = signature;
    if (windowVisible) schedule(list, now);
    if (!list.length) {
      question?.close();
      stopTick();
      forget();
      dom = {};
      viewed = '';
      picked = false;
      return [progress(list), h('div', { class: 'xc-surface empty-state' }, icon('user', 'xc-empty'),
        h('div', { class: 'empty-state__title' }, v.shop ? '还没有账号' : '等待管理员开通'),
        v.shop ? btn({ label: '去商店', variant: 'primary', size: 'sm', fkey: 'xc:shop', onClick: () => openShop() }) : null,
        v.shop ? null : h('div', { class: 'empty-state__sub' }, '分配后，你的账号会出现在这里。'),
        v.shop ? null : btn({ label: '刷新账号列表', variant: 'secondary', size: 'sm', fkey: 'xc:reload', disabled: !!busy || accountsLocked(v),
          busy: busy === 'exclusive-reload', busyLabel: '刷新中…', onClick: () => op('exclusive-reload', () => call('pull_now')) })),
        running() ? cancelSignin() : null].filter(Boolean);
    }
    const bought = sought && list.find((a) => a.email === sought);
    if (bought) {
      sought = '';
      if (bought.id !== viewed) { forget(); viewed = bought.id; }
      picked = true;
    }
    // Follow this computer's card until the user looks at another one.
    if (!picked || !list.some((a) => a.id === viewed)) {
      picked = false;
      const next = (list.find((a) => a.email === v.installedEmail) || list.find((a) => a.isCurrent && isUsable(a, now)) ||
        list.find((a) => isUsable(a, now)) || list[0]).id;
      if (next !== viewed) { forget(); viewed = next; }
    }
    const card = current();
    const key = fingerprint(card);
    if (key !== cardKey) {
      question?.close();
      forget();
      cardKey = key;
    }
    if (question && (!mayAsk(question.refused) || question.key !== pauseKey(pauseFor(v, question.refused)))) question.close();
    if (!open(card) && (password || code || reading || signing() || stopped() || accountsLocked(v) || tickTimer)) {
      stopTick();
      forget();
    }
    dom = {};
    // Nothing of this can be used now. The notice above says why, and what to do.
    const resting = v.pause || v.pauseOver;
    const nodes = [
      progress(list),
      !resting && v.exclusiveAllExhausted ? h('div', { class: 'xc-callout xc-callout--warn', role: 'status' },
        list.every(a => exclusiveExhausted(a, now)) ? '所有账号的额度都已用完，恢复后会自动使用。' :
          '当前账号额度已用完，暂无已确认可用的替代账号。') : null,
      h('div', { class: 'xc-surface' }, identity(card, list, now), ...(resting || v.secretsPaused || stopped() ? [] : details(card, now))),
      resting ? null : quota(card, now),
      h('div', { class: 'xc-term' }, icon('calendar'),
        h('div', { class: 'xc-term__text' }, h('strong', null, '服务有效期'),
          h('small', { class: 'num' }, card.endsAt ? dateText(card.endsAt, true) + (card.renewed ? ' 换新账号' : ' 到期') : '已暂停计时，登录成功后继续')),
        h('span', { class: 'xc-term__left num' }, card.endsAt ? termLeft(card.endsAt, now) : ''),
        endsSoon(card, now) && v.shop && v.renewOrders?.[card.id] ? btn({ label: '续费', variant: 'secondary', size: 'sm', fkey: 'xc:renew',
          onClick: () => openShop(v.renewOrders[card.id]) }) : null),
      addressRow(v.address),
      // What already runs can still be followed and cancelled.
      ...(resting ? install(true, true).nodes : []),
      !resting ? login(card, now) : running() ? cancelSignin() : pauseKey(v.pause) && v.pause.cardId === card.id ? h('div', { class: 'xc-login' },
        btn({ label: '继续使用', block: true, variant: 'secondary', fkey: 'xc:go-on', busy: busy === 'ip-continue', busyLabel: '恢复中…', disabled: !!busy || held() || accountsLocked(v) || !isUsable(card, now), onClick: () => goOn(v.pause) })) : null,
    ].filter(Boolean);
    queueMicrotask(startTick);
    return nodes;
  }

  return {
    render,
    get viewed() { return viewed; },
    // A push can revoke this card while a pointer is still down.
    checkAccess(v, busyKey) {
      if (!shown) return;
      const card = v?.exclusiveAccounts?.find(a => a.id === viewed);
      if (!card || fingerprint(card) !== cardKey || accountsLocked(v) || !isUsable(card, viewNow(v)) ||
          !v.secretsPaused !== !view.secretsPaused || !v.pauseOver !== !view.pauseOver ||
          !v.pause !== !view.pause || pauseKey(v.pause) !== pauseKey(view.pause) || pauseKey(v.signinPause) !== pauseKey(view.signinPause) || (question && (busyKey || held())) ||
          v.installedEmail !== view.installedEmail || v.exclusiveCurrentId !== view.exclusiveCurrentId ||
          v.exclusiveSwitching || busyKey === 'exclusive-login' || busyKey === 'exclusive-logout' || signin()?.phase === 'installing') this.hide();
    },
    /** Shows a card that was just bought, as soon as it is here. */
    look(email) {
      sought = email;
      redraw();
    },
    /** Escape hides a revealed password first. */
    escape() {
      if (!password) return false;
      conceal();
      redraw();
      return true;
    },
    /** The window shows something else: wipe the hidden card and stop asking. */
    hide() {
      if (!shown) return;
      shown = false;
      if (menu) closeMenu();
      stopTick();
      clearTimeout(redrawTimer);
      question?.close();
      forget();
      dom = {};
    },
    /** The window closed: the next opening starts on this computer's card. */
    reset() { sought = ''; windowVisible = false; clearTimeout(redrawTimer); leave(); picked = false; },
    show() { windowVisible = true; resume(); },
  };
}

/**
 * The switch 额度用完自动切换 of the settings window. Its state belongs to the
 * user, not to a card. identity() names the user that is signed in, so that an
 * answer for somebody else is dropped.
 */
export function createAutoSwitch({ op, redraw, refresh, identity, labelledby, signin = () => null }) {
  let view = null, busy = null, online = true, owner, status = '', expected;
  const locked = () => !online || !!view?.exclusiveSwitching || signingIn(signin()) || accountsLocked(view) || (!!busy && busy !== 'exclusive-auto');
  const control = toggle({ checked: false, labelledby, fkey: 'exclusive-auto', onChange: async (enabled, revert) => {
    const id = identity(), valid = () => id === identity() && !accountsLocked(view);
    if (locked()) { revert(); return; }
    toggleBusy(control, true);
    status = '保存中…';
    redraw();
    let ok;
    try { ok = await op('exclusive-auto', () => call('set_exclusive_auto_switch', { enabled }), valid); }
    finally { toggleBusy(control, false); }
    if (id === identity()) {
      // The others can only take over once this computer is signed in to them.
      if (ok && enabled && view.installedEmail && !signingIn(signin()) &&
          (view.exclusiveAccounts || []).some((a) => isUsable(a, viewNow(view)) && needsLogin(a))) {
        op('exclusive-signin', () => call('start_card_signin'));
      }
      expected = ok && view.exclusiveAutoSwitch !== enabled ? enabled : undefined;
      status = !ok ? '保存失败，已恢复原来的设置' : expected === undefined ? '' : '保存结果待核实';
      if (expected !== undefined) refresh?.();
    }
    redraw();
  } });
  const desc = h('div', { class: 'setting-row__desc', role: 'status' });
  return {
    control, desc,
    /** Updates the switch and says whether there is anything to switch between. */
    render(v, busyKey, connected = true) {
      if (owner !== identity()) {
        owner = identity();
        status = '';
        expected = undefined;
      }
      view = v;
      busy = busyKey;
      online = connected;
      if (expected !== undefined && v?.exclusiveAutoSwitch === expected) {
        status = '';
        expected = undefined;
      }
      if (!control.hasAttribute('aria-disabled')) control.setAttribute('aria-checked', v?.exclusiveAutoSwitch ? 'true' : 'false');
      control.disabled = locked();
      desc.textContent = status || (!online ? '网络已断开，恢复后可以更改' :
        signingIn(signin()) ? '正在登录账号，可在「账号」查看进度' : '');
      return v?.userKind === 'exclusive' && cardsInService(v.exclusiveAccounts, viewNow(v)) > 1;
    },
  };
}

function svg(tag, attrs, ...kids) {
  const el = document.createElementNS('http://www.w3.org/2000/svg', tag);
  for (const [k, v] of Object.entries(attrs)) el.setAttribute(k, String(v));
  el.append(...kids);
  return el;
}
