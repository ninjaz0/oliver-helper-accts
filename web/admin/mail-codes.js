// Customers whose sign-in waits for a code that OpenAI has sent by email. The
// server holds the question until there is news: a browser slows down the timers
// of a page in the background, but not an answer.
import { api } from '../api.js';
import { esc, fmtDateTime } from '../format.js';

const URGENT = 60000;
const USE = 120000; // for the steps after a code, as on the server

/** Minutes and seconds until a moment, never below zero. */
export function timeLeft(until, now) {
  const s = Math.max(0, Math.ceil((until - now) / 1000));
  return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, '0')}`;
}

const safeSite = site => /^https:\/\//.test(site || '');
const swap = (m, key) => m.orderId ? `<button type="button" class="btn btn--ghost" data-mail-swap="${esc(key)}">换一个账号</button>` : '';

/** The computer matters only if two of them wait for the same address. */
export function mailRow(m, now, list = []) {
  const twice = list.some(o => o.flow !== m.flow && o.email === m.email);
  const why = m.passwordRefused ? '密码没有被接受' : m.wrong ? '验证码不对，请用最新一封' : m.resent ? '已重新发送，请用最新一封' : '';
  const auto = m.auto ? `<div class="row-note">正在从「${esc(m.siteName)}」自动取码</div>` : '';
  return `<form class="todo todo--code" data-key="mail:${esc(m.flow)}" data-mail-code="${esc(m.flow)}"><div><div class="row-title">${esc(m.customer || '用户')}在等邮箱验证码</div>
      <div class="row-note">${esc(m.email)}${twice ? `，${esc(m.device)}` : ''}</div><div class="row-note">还剩 <span class="num${m.until - now < URGENT ? ' is-warn' : ''}" data-mail-until="${m.until}">${timeLeft(m.until, now)}</span></div>${why ? `<div class="row-note is-warn">${why}</div>` : ''}${auto}${!m.auto && safeSite(m.site) ? `<div class="todo__site"><a class="btn btn--sm" href="${esc(m.site)}" target="_blank" rel="noopener noreferrer">${m.siteName ? `打开「${esc(m.siteName)}」` : '打开取件网站'}</a><button type="button" class="btn btn--sm" data-copy-mail="${esc(m.email)}">复制邮箱</button></div>` : ''}</div>
    <div class="todo__code">${m.auto ? '' : swap(m, m.flow)}<input class="input num" name="code" inputmode="numeric" autocomplete="off" maxlength="9" required aria-label="${esc(m.customer || '用户')}的邮箱验证码" placeholder="6 位验证码"><button class="btn btn--primary">提交</button></div></form>`;
}

/** Somebody who got no code in time, and cannot use the account yet. */
export const missedRow = m => `<div class="todo" data-key="missed:${esc(m.cardId)}"><div><div class="row-title">${esc(m.customer || '用户')}没等到验证码</div><div class="row-note">${esc(m.email)}，${esc(fmtDateTime(m.at))}</div></div>
    ${swap(m, m.cardId) || `<button type="button" class="btn" data-account-show="exclusive:${esc(m.cardId)}">查看</button>`}</div>`;

/**
 * Gives a customer another account, unless one can sign in by now. key is the
 * sign-in or the card that the question was asked for.
 */
export async function swapAccount(m, key, { refresh, waits, change }) {
  if (!(await refresh())?.ok) throw new Error('读不到最新情况，请重试');
  if (!waits(key) && !waits(m.cardId)) throw new Error('这个客户已经不在等验证码，请刷新后再看');
  await change('POST', `/orders/${encodeURIComponent(m.orderId)}/reissue`, { cardId: m.cardId, note: '收不到邮箱验证码', unused: true });
  return '已转入补发';
}

/** Follows who waits. changed is called when the list is another one. */
export function createMailCodes({ clock, changed, workspace }) {
  let run = null, list = [], timer;
  const entered = new Map();
  const pause = ms => new Promise(done => setTimeout(done, ms));
  const waiting = () => list.filter(m => m.until > clock.now());
  function show(next) {
    list = next;
    clearInterval(timer);
    timer = list.length ? setInterval(tick, 1000) : undefined;
    changed();
  }
  function tick() {
    const now = clock.now();
    if (waiting().length !== list.length) { show(waiting()); return; }
    for (const el of workspace()?.querySelectorAll('[data-mail-until]') || []) {
      const until = Number(el.dataset.mailUntil);
      el.textContent = timeLeft(until, now);
      el.classList.toggle('is-warn', until - now < URGENT);
    }
  }
  async function follow(me) {
    let known = '';
    while (run === me) {
      const asked = Date.now();
      try {
        const answer = await api.mailCodes(known, { signal: me.signal });
        if (run !== me) return;
        if (answer.known !== known) { known = answer.known; show(answer.waiting || []); } else if (Date.now() - asked < 1000) await pause(1000);
      } catch (err) {
        if (run !== me) return;
        if ([401, 403].includes(err.status)) { stop(); return; }
        known = '';
        await pause(3000);
      }
    }
  }
  function stop() {
    run?.abort();
    run = null;
    list = [];
    entered.clear();
    clearInterval(timer);
  }
  return {
    waiting, stop,
    start() { if (!run) { run = new AbortController(); follow(run); } },
    /** Whether a card has just got a code, whatever an older snapshot says. */
    served: card => clock.now() - entered.get(card) < USE,
    find: flow => list.find(m => m.flow === flow),
    async enter(flow, code) {
      const card = list.find(m => m.flow === flow)?.cardId;
      await api.enterMailCode(flow, code);
      if (card) entered.set(card, clock.now());
      show(list.filter(m => m.flow !== flow));
    },
  };
}
