// The first page of the console: what somebody has to do now, what has to be
// delivered, and who ends soon. It only reads; the buttons lead to the place
// where the work is done.
import { api, createLatestRequest } from '../api.js';
import { esc, fmtDateTime, fmtRelative } from '../format.js';
import { morph } from '../motion.js';
import { yuan } from '../shop.js';
import { accountItems } from './accounts.js';
import { createMailCodes, mailRow, missedRow } from './mail-codes.js';

const DAY = 86400000;
const quote = text => text ? `「${text}」` : '';

/** Everything that waits for a person, the most urgent first. */
export function todos(snap, more = {}, clock = Date) {
  const now = typeof clock === 'number' ? clock : clock.now(), list = [], shop = more.shop?.overview;
  const add = (key, title, about, attrs, label) => list.push({ key, title, about, attrs, label });
  // Somebody sits in front of the sign-in right now.
  const codes = more.codes || [];
  for (const m of codes) list.push({ key: 'mail:' + m.flow, html: mailRow(m, now, codes) });
  if (shop?.mismatches?.length) add('mismatch', `${shop.mismatches.length} 个用户的余额和流水对不上`, '先暂停商店再核对', 'data-goto-tab="shop"', '查看');
  const wrong = accountItems(snap, { clock, checks: more.checks }).filter(i => i.wrong);
  const account = i => add(i.key, i.kind === 'exclusive' && i.who ? `${i.who}的账号${i.wrong}` : `账号${i.wrong}`, `${i.email}${i.kind === 'pool' ? '，' + i.who : ''}`, i.action ? i.action[0] : `data-account-show="${esc(i.key)}"`, i.action ? i.action[1] : '查看');
  // Whoever has paid and cannot work comes first.
  const stuck = i => i.kind === 'exclusive' && i.raw.tenantId && i.wrong !== '读不到额度';
  wrong.filter(stuck).forEach(account);
  for (const m of snap.mailMissed || []) if (!codes.some(c => c.cardId === m.cardId) && !more.served?.(m.cardId)) list.push({ key: 'missed:' + m.cardId, html: missedRow(m) });
  for (const o of more.help || []) add('help:' + o.id, `${o.tenantName || '用户'}申请售后`, quote(o.help), `data-shop-order="${esc(o.id)}"`, '处理');
  const unseen = (shop?.help || 0) - (more.help?.length || 0);
  if (unseen > 0) add('help', `${more.help?.length ? '还有 ' : ''}${unseen} 个售后申请`, '', 'data-goto-shop="orders"', '查看');
  for (const t of more.topups || []) add('topup:' + t.no, `${t.tenantName || '用户'}充值 ${yuan(t.amount)} 待核对`, t.problem || fmtDateTime(t.createdAt), 'data-goto-shop="issues"', '核对');
  if (shop?.manual) add('manual', `${shop.manual} 个人工服务订单`, '', 'data-goto-shop="queued"', '处理');
  for (const r of more.swaps || []) add('swap:' + r.id, `${r.tenantName || '用户'}申请换号`, quote(r.reason) || fmtRelative(r.createdAt, now), 'data-goto-tab="swaps"', '处理');
  const swaps = (snap.summary?.pendingSwapRequests || 0) - (more.swaps?.length || 0);
  if (swaps > 0) add('swaps', `${more.swaps?.length ? '还有 ' : ''}${swaps} 个换号申请`, '', 'data-goto-tab="swaps"', '处理');
  wrong.filter(i => !stuck(i)).forEach(account);
  if (snap.summary?.deletionAttention) add('deletion', `${snap.summary.deletionAttention} 个已删除的账号还没退出登录`, '请在 ChatGPT 设置里退出所有设备', 'data-deletion-review', '查看');
  if (more.alerts) add('alerts', `${more.alerts} 条安全或资金提醒`, '', 'data-goto-shop="alerts"', '查看');
  if (more.errors) add('errors', `${more.errors} 条错误还没看`, '', 'data-goto-tab="errors"', '查看');
  return list;
}

function delivery(o) {
  if (!o) return '';
  return ['plus', 'pro'].map((p) => {
    const renew = o.renewals?.[p] || 0, wait = o.waiting?.[p] || 0, have = o.stock?.[p] || 0, want = renew + wait, short = want - have;
    const text = [renew && `3 天内换新 ${renew} 个`, wait && `排队 ${wait} 个`, `有 ${have} 个`].filter(Boolean).join('，');
    return `<div class="deliver" data-key="${p}"><div class="deliver__head"><strong>${p === 'plus' ? 'Plus' : 'Pro'}</strong><strong class="${short > 0 ? 'is-warn' : 'is-fine'}">${short > 0 ? `缺 ${short} 个` : want ? '够' : ''}</strong></div>
      <div class="row-note">${text}</div>${want ? `<div class="pips" aria-hidden="true">${Array.from({ length: Math.min(want, 12) }, (_, i) => `<i class="${i < have ? '' : 'is-short'}"></i>`).join('')}</div>` : ''}</div>`;
  }).join('');
}

/** The sold accounts that end within a week, under their day. */
export function endingWeek(snap, now) {
  const start = new Date(now); start.setHours(0, 0, 0, 0);
  const users = new Map((snap.tenants || []).map(t => [t.id, t.name]));
  return Array.from({ length: 7 }, (_, i) => {
    const from = new Date(start), to = new Date(start); from.setDate(start.getDate() + i); to.setDate(start.getDate() + i + 1);
    const who = new Map();
    for (const a of snap.exclusiveAccounts || []) {
      const end = Date.parse(a.endsAt);
      if (a.tenantId && a.status !== 'expired' && end >= Math.max(from, now) && end < to) who.set(a.tenantId, (who.get(a.tenantId) || 0) + 1);
    }
    return { date: from, who: [...who].map(([id, n]) => ({ name: users.get(id) || '用户', n })) };
  });
}

export function overviewHTML(snap, more, clock, visits = '') {
  const now = clock.now(), list = todos(snap, more, clock), o = more.shop?.overview;
  const week = ['周日', '周一', '周二', '周三', '周四', '周五', '周六'];
  return `<div class="today" data-key="today"><section class="todo-list" aria-label="要处理的">${list.map((t, i) => t.html || `<div class="todo" data-key="${esc(t.key)}"><div><div class="row-title">${esc(t.title)}</div>${t.about ? `<div class="row-note">${esc(t.about)}</div>` : ''}</div>
        <button type="button" class="btn ${i ? '' : 'btn--primary'}" ${t.attrs}>${esc(t.label)}</button></div>`).join('')}
        ${more.failed ? `<div class="todo"><div class="row-note">商店和申请暂时读不到：${esc(more.failed)}</div></div>` : ''}</section>
      <section class="today__side"><h2 class="panel__title">要交付</h2>${o ? delivery(o) : ''}
        <div class="today__sums">${o ? `<div><span>今天充值</span><strong class="num">${yuan(o.todayTopups).replace(/\.00$/, '')}</strong></div><div><span>今天订单</span><strong class="num">${yuan(o.todayOrders).replace(/\.00$/, '')}</strong></div>` : ''}
          <div><span>在线电脑</span><strong class="num">${snap.summary?.onlineDevices ?? 0}</strong></div></div></section></div>
    ${visits}<section class="ending" data-key="ending"><h2 class="panel__title">7 天内到期</h2><div class="ending__days">${endingWeek(snap, now).map((d, i) => `<div class="ending__day${i ? '' : ' is-today'}" data-key="${d.date.getDate()}"><div><strong>${i ? d.date.getDate() : '今天'}</strong><span>${week[d.date.getDay()]}</span></div>
      ${d.who.slice(0, 3).map(w => `<p>${esc(w.name)}${w.n > 1 ? ` ${w.n}` : ''}</p>`).join('')}${d.who.length > 3 ? `<p class="row-note">还有 ${d.who.length - 3} 人</p>` : ''}</div>`).join('')}</div></section>`;
}

/** Reads what the snapshot does not have. Old answers stay until new ones are here. */
export function createOverview({ workspace, snapshot, clock, checks, visits, onCount, onTitle }) {
  const requests = createLatestRequest();
  let more = {}, readAt = 0, shown = false;
  const title = globalThis.document?.title;
  const codes = createMailCodes({ clock, workspace, changed: () => draw() });
  const draw = () => {
    const snap = snapshot();
    if (!snap) return;
    more.checks = checks;
    more.codes = codes.waiting();
    more.served = codes.served;
    // Where the server still looks for the code, nobody has to do anything yet.
    const auto = more.codes.filter(m => m.auto).length, asked = more.codes.length - auto;
    document.title = asked ? `(${asked}) ${title}` : title;
    const n = todos(snap, more, clock).length - auto, today = new Date(clock.now());
    onCount(n);
    if (!shown) return;
    onTitle(n ? `${n} 件事要处理` : more.loaded ? '今天没有要处理的' : '总览', `${today.getMonth() + 1} 月 ${today.getDate()} 日，${'周日 周一 周二 周三 周四 周五 周六'.split(' ')[today.getDay()]}`, !n && !!more.loaded);
    morph(workspace(), overviewHTML(snap, more, clock, visits?.()));
  };
  async function load() {
    const task = requests.next('overview');
    readAt = Date.now();
    const jobs = { shop: api.shopAdmin('', task), help: Promise.all(['active', 'aftersale'].map(s => api.shopAdmin(`/orders?limit=100&status=${s}`, task))), topups: api.shopAdmin('/topups?limit=50&attention=1', task),
      swaps: api.listSwapRequests({ status: 'pending', limit: 50 }, task), alerts: api.alerts(task) };
    const names = Object.keys(jobs), answers = await Promise.allSettled(Object.values(jobs));
    if (!requests.isCurrent(task)) return;
    const got = Object.fromEntries(names.map((name, i) => [name, answers[i].status === 'fulfilled' ? answers[i].value : undefined]));
    const failed = answers.find(a => a.status === 'rejected' && a.reason?.status !== 404 && a.reason?.status !== 401)?.reason?.message || '';
    const help = got.help?.every(page => Array.isArray(page?.orders)) ? got.help.flatMap(p => p.orders).filter(o => o.help) : null;
    more = { loaded: true, failed, shop: got.shop ?? more.shop, help: help ?? more.help, topups: got.topups?.topups ?? more.topups, swaps: got.swaps?.items ?? more.swaps,
      alerts: got.alerts?.alerts?.filter(a => !a.seen).length ?? more.alerts, errors: more.errors };
    draw();
    // Only order dialogs reconcile here. A silent error can leave old orders on screen.
    return !!help;
  }
  return {
    /** Called with every snapshot. shows: whether this is the page on screen. */
    render(shows) { shown = shows; codes.start(); draw(); if (Date.now() - readAt > (shows ? 30000 : 120000)) load(); },
    setErrors(n) { if (more.errors !== n) { more.errors = n; draw(); } },
    draw, reload: load,
    order: id => more.help?.find(o => o.id === id),
    codes,
    /** Whom another account can still be given to: by sign-in, or by card once it is over. */
    waits: key => codes.find(key) || (snapshot()?.mailMissed || []).find(m => m.cardId === key),
    reset() { codes.stop(); document.title = title; requests.abort(); more = {}; readAt = 0; shown = false; },
  };
}
