// Customers whose sign-in waits for a code that OpenAI has sent by email. The
// server holds the question until there is news: a browser slows down the timers
// of a page in the background, but not an answer.
import { api } from '../api.js';
import { esc } from '../format.js';

const URGENT = 60000;

/** Minutes and seconds until a moment, never below zero. */
export function timeLeft(until, now) {
  const s = Math.max(0, Math.ceil((until - now) / 1000));
  return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, '0')}`;
}

export function mailRow(m, now) {
  const why = m.passwordRefused ? '密码没有被接受' : m.wrong ? '验证码不对，请用最新一封' : m.resent ? '已重新发送，请用最新一封' : '';
  return `<form class="todo todo--code" data-key="mail:${esc(m.flow)}" data-mail-code="${esc(m.flow)}"><div><div class="row-title">${esc(m.customer || '用户')}在等邮箱验证码</div>
      <div class="row-note">${esc(m.email)}</div><div class="row-note">还剩 <span class="num${m.until - now < URGENT ? ' is-warn' : ''}" data-mail-until="${m.until}">${timeLeft(m.until, now)}</span></div>${why ? `<div class="row-note is-warn">${why}</div>` : ''}</div>
    <div class="todo__code">${m.orderId ? `<button type="button" class="btn btn--ghost" data-mail-swap="${esc(m.flow)}">换一个账号</button>` : ''}<input class="input num" name="code" inputmode="numeric" autocomplete="off" maxlength="9" required aria-label="${esc(m.customer || '用户')}的邮箱验证码" placeholder="6 位验证码"><button class="btn btn--primary">提交</button></div></form>`;
}

/** Follows who waits. changed is called when the list is another one. */
export function createMailCodes({ clock, changed, workspace }) {
  let run = null, list = [], timer;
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
    clearInterval(timer);
  }
  return {
    waiting, stop,
    start() { if (!run) { run = new AbortController(); follow(run); } },
    find: flow => list.find(m => m.flow === flow),
    async enter(flow, code) {
      await api.enterMailCode(flow, code);
      show(list.filter(m => m.flow !== flow));
    },
  };
}
