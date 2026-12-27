// The customer's shop: products, orders, balance, invitations and security.
// Amounts are whole cents everywhere, prices always come from the server.
import { api, createLatestRequest } from './api.js';
import { copyFrom, esc, fmtDateTime, labelled, setBusy } from './format.js';
import { costOf, couponList, couponRow, couponSelect, fitOf, redeemLink, ticket, untold } from './coupons.js';
import { thumbnail, coverOf, writeCard } from './gift-card.js';
import { giftStates, giftText, giftWhat } from './gifts.js';
import { canShare, ended, teamLine, teamList, teamOffer, teamPage, teamParts, teamsLink, teamText, tickTeams } from './teams.js';
import { goalPage } from './invites.js';
import { levelLine, levelTable, priceParts } from './levels.js';
import { menu, menuItem } from './menu.js';
import { morph } from './motion.js';
import { passwordProblem } from './session.js';

export function yuan(cents) {
  const n = Math.abs(cents);
  return `${cents < 0 ? '-' : ''}¥${Math.floor(n / 100)}.${String(n % 100).padStart(2, '0')}`;
}

/** Whole cents from what somebody typed, or NaN. Never through a float. */
export function parseYuan(text) {
  const m = /^(\d{1,7})(?:\.(\d{1,2}))?$/.exec(String(text).trim());
  return m ? Number(m[1]) * 100 + Number((m[2] || '').padEnd(2, '0')) : NaN;
}

/** The code is behind the #, which a browser sends to nobody. */
export const inviteLink = (code, origin = location.origin) => `${origin}/#invite=${encodeURIComponent(code)}`;
export function inviteFrom(hash) {
  const code = new URLSearchParams(String(hash).replace(/^#/, '')).get('invite') || '';
  return /^[\w-]{1,64}$/.test(code) ? code : '';
}

export const newIdem = () => Array.from(crypto.getRandomValues(new Uint8Array(16)), b => b.toString(16).padStart(2, '0')).join('');

const plans = { plus: 'Plus', pro: 'Pro' };
export const effects = { exclusive: '独享账号', exclusive_renew: '独享续费', manual: '人工服务' };
export const productTerms = p => p.effect === 'manual' ? effects.manual : `${effects[p.effect]} · ${plans[p.plan] || ''} · ${p.days} 天`;

/** Orders that come with an account of their own. */
export const forCard = o => o.effect === 'exclusive' || o.effect === 'exclusive_renew';

export function orderStatus(o) {
  if (o.pending) return ['待生效', 'brand'];
  if (o.status === 'queued') return o.effect === 'manual' ? ['等待处理', 'warn'] : [o.ahead ? `排队中 · 前面 ${o.ahead} 单` : '排队中 · 下一个', 'warn'];
  if (o.status === 'aftersale') return [o.reissue ? `等待补发${o.ahead ? ` · 前面 ${o.ahead} 单` : ''}` : '售后中 · 已暂停计时', 'danger'];
  return { active: ['使用中', 'success'], ended: [forCard(o) && !extended(o) ? '已结束' : '已完成', 'neutral'], cancelled: ['已取消', 'neutral'], refunded: ['已退款', 'neutral'] }[o.status] || ['待核对', 'neutral'];
}

// Up to 0.6.0 a renewal was done at once, long before the time it added was over.
const extended = o => o.effect === 'exclusive_renew' && Date.parse(o.closedAt) < Date.parse(o.endsAt);

/** What can be renewed, soonest end first: the first one is what a renewal is for. */
export const renewable = (orders, plan) => orders.filter(o => forCard(o) && o.status === 'active' && !o.renewalId && (!plan || o.plan === plan))
  .sort((a, b) => (Date.parse(a.endsAt) || Infinity) - (Date.parse(b.endsAt) || Infinity));

/** Orders that end within three days, soonest first. */
export function endingSoon(orders, now) {
  return renewable(orders).filter(o => { const left = Date.parse(o.endsAt) - now; return left > 0 && left <= 3 * 86400000; });
}

export function availability(p, orders = []) {
  if (p.effect === 'exclusive_renew') return renewable(orders, p.plan).length ? ['可续费', true] : ['没有可续费的订单', false];
  if (p.effect === 'manual') return ['下单后由管理员处理', true];
  if (p.stock > 0) return ['有货 · 立即交付', true];
  return p.allowQueue ? ['补货后交付', true] : ['暂时无货', false];
}

const price = cents => yuan(cents).replace(/\.00$/, '');
/** What the page itself knows about a product. The rest is up to its description. */
const facts = p => [['有效期', p.days ? `${p.days} 天` : '—'], ['交付', p.effect === 'manual' ? '管理员处理' : p.stock > 0 ? '立即交付' : p.allowQueue ? '补货后交付' : '暂时无货']];
/** A line like "代码审查：不限" belongs into the comparison, other lines are text. */
export function describe(text = '', compareRows = true) {
  const lines = String(text || '').split('\n').map(line => line.trim()).filter(Boolean), rows = [], rest = [];
  for (const line of lines) {
    const m = /^([^：:]{1,12})[：:](?!\/\/)\s*(\S.{0,39})$/.exec(line);
    if (compareRows && m) rows.push([m[1].trim(), m[2].trim()]); else rest.push(line);
  }
  return { rows, line: rest[0] || '', more: rest.slice(1).join('\n') };
}

export function productCard(p, shop, orders, compared = false, now = 0) {
  const [stock, can] = availability(p, orders), big = p.effect === 'exclusive', text = describe(p.description, compared);
  // With a coupon the price is what is left to pay, and what it was is crossed out.
  const fit = fitOf(p), cost = costOf(p), kind = [p.special ? '老用户价' : p.priceName ? `${esc(p.priceName)}价` : '', fit && '券后'].filter(Boolean).join('，');
  const together = big && !shop.paused ? teamOffer(p, shop.teams, now) : '', send = shop.gifts && big;
  const [wasName, was] = p.listPrice > p.price ? [p.listName, p.listPrice] : fit ? [p.ownName, p.price] : [];
  return `<article class="product${p.plan === 'pro' ? ' product--pro' : ''}${big ? '' : ' product--small'}" data-key="${esc(p.id)}">
    <div class="product__top"><span class="product__line">${esc(text.line)}</span>
      ${big && (p.stock > 0 || !p.allowQueue) ? `<span class="product__stock"><span class="dot ${p.stock > 0 ? 'dot--online' : 'dot--offline'}"></span>${p.stock > 0 ? '有货' : '暂时无货'}</span>` : ''}</div>
    <h2 class="product__name">${esc(big && plans[p.plan] || p.name)}</h2>
    ${text.more ? `<p class="product__text">${esc(text.more)}</p>` : ''}
    <div class="product__foot"><div>${kind ? `<div class="product__special">${kind}</div>` : ''}<div class="product__give">${esc(big ? facts(p)[1][1] : stock.replace(' · ', '，'))}${p.maxPerUser ? `，每人限购 ${p.maxPerUser} 件` : ''}</div>
      <div class="product__price"><strong class="num">${price(cost)}</strong>${was ? `<s class="num"><span class="sr-only">${esc(wasName)} </span>${price(was)}</s>` : ''}${p.days ? `<span>${p.days} 天</span>` : ''}</div>${send ? '' : together}</div>${send ? together : ''}
      ${send ? `<div class="product__do"><button type="button" class="btn btn--lg" data-gift="${esc(p.id)}" ${p.gift && !shop.paused ? '' : 'disabled'}>送人</button>` : ''}<button type="button" class="btn btn--lg btn--primary" data-buy="${esc(p.id)}" ${can && !shop.paused ? '' : 'disabled'}>${p.effect === 'exclusive_renew' ? '续费' : '购买'}</button>${send ? '</div>' : ''}</div></article>`;
}

/** Two products or more side by side, only with what is really known. */
export function compare(products) {
  const described = products.map(p => describe(p.description).rows);
  // The term and the delivery alone are on the cards already.
  if (products.length < 2 || !described.some(rows => rows.length)) return '';
  const all = products.map((p, i) => new Map([...described[i], ...facts(p)])), names = [...new Set(all.flatMap(m => [...m.keys()]))];
  return `<section class="compare" data-key="compare"><h2 class="panel__title">差在哪</h2><div class="table-wrap"><table><thead><tr><th><span class="sr-only">项目</span></th>${products.map(p => `<th scope="col">${esc(plans[p.plan] || p.name)}</th>`).join('')}</tr></thead>
    <tbody>${names.map(n => `<tr data-key="${esc(n)}"><th scope="row">${esc(n)}</th>${all.map(m => `<td>${esc(m.get(n) || '—')}</td>`).join('')}</tr>`).join('')}</tbody></table></div></section>`;
}

const day = iso => { const d = new Date(iso); return Number.isNaN(d.getTime()) ? '' : `${d.getMonth() + 1} 月 ${d.getDate()} 日`; };
const month = iso => { const d = new Date(iso); return { key: `${d.getFullYear()}-${d.getMonth()}`, name: `${d.getFullYear() === new Date().getFullYear() ? '' : d.getFullYear() + ' 年 '}${d.getMonth() + 1} 月` }; };

/** What an order is about now, and how urgent that is. */
export function orderNote(o, now = Date.now()) {
  const [label] = orderStatus(o);
  if (o.excluded) return ['被封，不在质保内', 'warn'];
  if (o.help) return ['售后处理中', 'warn'];
  if (o.pending) return [o.renewsAt ? `${day(o.renewsAt)}换新账号` : label, ''];
  if (o.status === 'active' && o.renewalId) return ['已续费', ''];
  if (o.status === 'active' && o.endsAt) return [`${day(o.endsAt)}到期`, Date.parse(o.endsAt) - now <= 3 * 86400000 ? 'warn' : ''];
  return [label.replaceAll(' · ', '，'), ['danger', 'warn'].includes(orderStatus(o)[1]) ? 'warn' : ''];
}

function billRow({ key, at, name, about = '', note = '', tone = '', amount, moved = true, action = '', more = '', head = '' }) {
  return `<article class="bill" data-key="${esc(key)}"><time class="bill__day" datetime="${esc(at)}" title="${esc(fmtDateTime(at))}">${new Date(at).getDate()} 日</time>
    <div class="bill__name"><div class="row-title">${esc(name)}</div>${about ? `<div class="row-note">${about}</div>` : ''}</div>
    <div class="bill__note${tone ? ' is-warn' : ''}">${esc(note)}</div><div class="bill__do">${action}</div>
    <strong class="bill__amount num${!moved ? ' is-idle' : amount > 0 ? ' is-in' : ''}">${amount ? (moved && amount > 0 ? '+' : '') + yuan(amount) : ''}</strong>${more ? menu('bill-' + key, '更多操作', more, { head }) : '<span></span>'}</article>`;
}

export function orderCard(o, canRenew, now) {
  const refunded = o.refundedCash + o.refundedBonus, [note, tone] = orderNote(o, now);
  const about = [esc(o.cardEmail || ''), o.gift && '礼品码兑换', o.couponOff && `优惠券减 ${yuan(o.couponOff)}`, refunded && `已退回余额 ${yuan(refunded)}`, o.helpReply && `管理员回复：${esc(o.helpReply)}`].filter(Boolean).join('<br>');
  const cancel = o.status === 'queued' && !o.gift ? `<button type="button" class="btn btn--sm" data-cancel-order="${esc(o.id)}">取消并退款</button>` : '';
  const renew = canRenew ? `<button type="button" class="btn btn--sm${tone && !o.help ? ' btn--primary' : ''}" data-renew="${esc(o.id)}">续费</button>` : '';
  const times = [`${fmtDateTime(o.paidAt)} ${o.gift ? '兑换' : '付款'}`, o.startedAt && `${fmtDateTime(o.startedAt)} 开始`, o.endsAt && `${fmtDateTime(o.endsAt)} 到期`, o.renewsAt && `${fmtDateTime(o.renewsAt)} 换新账号`].filter(Boolean);
  return billRow({ key: o.id, at: o.paidAt, name: o.name, about, note, tone, amount: -(o.cash + o.bonus), action: cancel || renew, head: times.map(esc).join('<br>'),
    more: (forCard(o) && !o.help && !o.excluded && (o.status === 'active' || o.status === 'aftersale') ? menuItem(`data-help="${esc(o.id)}"`, '申请售后', { icon: 'i-help' }) : '') + menuItem(`data-copy="${esc(o.id)}"`, '复制订单号', { icon: 'i-copy' }) });
}

/** Rows under the month they belong to. sums is false where older rows are missing. */
export function byMonth(rows, complete) {
  const months = [];
  for (const row of rows) {
    const m = month(row.at);
    if (months.at(-1)?.key !== m.key) months.push({ ...m, rows: [], paid: 0 });
    months.at(-1).rows.push(row.html);
    months.at(-1).paid += row.paid || 0;
  }
  return months.map((m, i) => `<section class="bills" data-key="${m.key}"><div class="bills__month"><h2 class="panel__title">${m.name}</h2>${m.paid && (complete || i < months.length - 1) ? `<div class="row-note">付款 <span class="num">${yuan(m.paid)}</span></div>` : ''}</div><div>${m.rows.join('')}</div></section>`).join('');
}

export const entryNames = {
  topup: '充值', topup_refund: '充值退款', topup_refund_undo: '退款未成功，退回', order: '购买', order_refund: '订单退款',
  rebate: '返利', rebate_revoke: '返利扣回', adjust: '管理员调整',
};
export const topupNames = { pending: ['待付款', 'warn'], expired: ['已超时', 'neutral'], paid: ['已到账', 'success'], refunding: ['退款处理中', 'warn'], refunded: ['已退款', 'neutral'] };

/** What the payment page must charge for a product, or 0 when it is not needed or not possible. */
export function directPay(price, shop) {
  const short = price - shop.wallet.cash - shop.wallet.bonus, pay = Math.max(short, shop.topupMin);
  return short > 0 && shop.canTopup && pay <= shop.topupMax ? pay : 0;
}

/** What became of the product a payment was made for. */
export function purchaseNote(t) {
  const p = t.purchase;
  if (!p) return '';
  // A place in a team is not an order yet.
  const doing = p.team ? '拼团' : '购买';
  if (p.status === 'placed') return p.team ? `已参加「${p.name}」的拼团` : `已购买「${p.name}」`;
  // Nothing went wrong with a payment that was never made, and there is no money.
  if (p.status === 'failed') return t.status === 'paid' ? `未能${doing}「${p.name}」：${p.reason}。款项在充值余额中` : `「${p.name}」：${p.reason}`;
  return t.status === 'paid' ? `正在${doing}「${p.name}」` : `用于${doing}「${p.name}」`;
}

export function entriesTable(entries, who) {
  if (!entries.length) return '<div class="empty"><div class="empty__title">还没有流水</div></div>';
  const signed = n => n ? (n > 0 ? '+' : '') + yuan(n) : '—';
  return labelled(`<div class="table-wrap"><table class="list-table"><thead><tr><th>时间</th>${who ? '<th>用户</th>' : ''}<th>类型</th><th>充值余额</th><th>返利余额</th><th>说明</th></tr></thead><tbody>
    ${entries.map(e => `<tr data-key="${esc(e.id)}"><td class="num muted">${esc(fmtDateTime(e.at))}</td>${who ? `<td>${esc(who(e.tenantId))}</td>` : ''}<td>${esc(entryNames[e.kind] || e.kind)}</td>
      <td class="num">${signed(e.cash)}<div class="cell-sub">余 ${yuan(e.cashAfter)}</div></td><td class="num">${signed(e.bonus)}<div class="cell-sub">余 ${yuan(e.bonusAfter)}</div></td>
      <td>${esc(e.note || '')}${who && e.ref ? `<details class="raw"><summary>单号</summary><code>${esc(e.ref)}</code></details>` : ''}</td></tr>`).join('')}</tbody></table></div>`);
}

/** A short name for a browser, enough to recognize one's own. */
export function browser(agent = '') {
  const app = [['Edg/', 'Edge'], ['Firefox/', 'Firefox'], ['Chrome/', 'Chrome'], ['Safari/', 'Safari']].find(([key]) => agent.includes(key))?.[1];
  const os = [['iPhone', 'iPhone'], ['iPad', 'iPad'], ['Android', 'Android'], ['Windows', 'Windows'], ['Mac OS', 'macOS'], ['Linux', 'Linux']].find(([key]) => agent.includes(key))?.[1];
  return [app, os].filter(Boolean).join(' · ') || '其他设备';
}

const eventNames = { web: '网页登录', desktop: '客户端登录', register: '注册' };

/** Every order in one state. An old order may be the one that ends first. */
export async function ordersWith(status, opts) {
  const all = [];
  let before;
  do {
    const list = await api.orders({ status, limit: 100, before }, opts);
    all.push(...list.orders);
    before = list.next;
  } while (before);
  return all;
}

/**
 * root holds the five views. open(modal arguments) is the page's own dialog,
 * modal its controller. refresh reloads the account snapshot. moneyMark changes with
 * every balance that is shown.
 */
export function createShop({ root, open, modal, toast, refresh, now = Date.now, go, onMoney = () => {}, moneyMark = () => 0, onInvite = () => {} }) {
  const requests = createLatestRequest();
  let view = '', shop, orders = [], orderNext = 0, bills = null, kind = 'all', watching, returning, draws = 0, session = 0;
  // One pending purchase per product. Keep the same request number even if
  // its receipt was lost and the buyer closes the dialog or edits the card.
  const giftDrafts = new Map();
  let gifts = []; // the codes this user has bought, or null if they cannot be read
  let team, teamCode = '', teamPaid = 0; // the team on screen, and what was paid too late for it
  let request, wanted; // a purchase to open in the shop, and one that waits for a top-up
  let retry; // the last top-up that failed, for the same request number
  // The payment that was opened last, also after the page was loaded again. There
  // may be others, and the newest need not be the one that is being paid.
  const chosen = {
    get no() { try { return sessionStorage.getItem('accts-topup') || ''; } catch { return ''; } },
    set no(v) { try { if (v) sessionStorage.setItem('accts-topup', v); else sessionStorage.removeItem('accts-topup'); } catch { /* the newest then */ } },
  };
  /** For one request to pay. The last one that succeeds counts, whenever its reply
   * comes. A clear refusal made nothing, so the one before stays. After a lost
   * reply the newest payment is shown, it may be the one. */
  let requested = 0, latest = 0, before = '';
  function opener() {
    const mine = ++requested;
    if (chosen.no) before = chosen.no;
    chosen.no = '';
    return {
      made(t) { if (mine > latest) { latest = mine; chosen.no = t.no; before = ''; } },
      failed(err) {
        if (clearly(err)) chosen.no ||= before;
        else if (mine === requested) { before = chosen.no || before; chosen.no = ''; }
      },
    };
  }
  let aim = false; // somebody came to type an amount
  const seen = new Map(); // what each view showed last, until the session ends
  const $ = sel => root.querySelector(sel);
  const panel = (title, body, extra = '') => `<section class="panel" data-key="${title}"><div class="panel__head"><h2 class="panel__title">${title}</h2>${extra}</div>${body}</section>`;
  const page = (title, body, extra = '') => `<div class="wrap page"><div class="page__head"><h1>${title}</h1>${extra}</div>${body}</div>`;

  function paint(html, remembered = html) {
    draws++;
    seen.set(view, remembered);
    remember(false);
    if (root.dataset.view === view) morph(root, html);
    else { root.dataset.view = view; root.innerHTML = html; }
    tick();
  }

  // The clocks of teams run here. Once one has reached the end nobody can join or be
  // invited, and the server is asked every few seconds what became of it, for as long
  // as it takes. A team on screen is asked about anyway while it fills up. All of this
  // is quiet, and whatever somebody does themselves comes first: see polls.
  //
  // Only the teams are asked about. The page is read once more when one of them is over.
  const polls = createLatestRequest();
  let ticking, turns = 0;
  const listed = async task => (await api.teams(task)).teams;
  const pages = {
    shop: { look: listed, read: task => readShop(task), draw: (v, money) => drawShop(v, money), again: () => drawShop([shop, orders], false), teams: () => shop?.teams },
    teams: { look: listed, read: task => readTeams(task), draw: v => drawTeams(v), again: () => drawTeams([{ teams: mine }, { orders }]), teams: () => mine },
    team: { look: async task => [await api.lookTeam(teamCode, task)], read: task => readTeam(task), draw: (v, money) => drawTeam(v, money), again: () => drawTeam(shownTeam, false), teams: () => team ? [team] : [] },
  };
  function tick() {
    clearInterval(ticking);
    const waits = () => (pages[view]?.teams() || []).filter(t => t.status === 'waiting');
    if (!waits().length) return;
    turns = 0;
    ticking = setInterval(() => {
      const over = tickTeams(root, now());
      if (document.hidden || modal?.instanceId || root.inert) return;
      if (over) { pages[view].again(); poll(view); } // which starts to count anew
      else if ((view === 'team' || waits().some(t => ended(t, now()))) && ++turns % 8 === 0) poll(view);
    }, 1000);
  }
  /** Without an answer a page stays as it is until the next turn. */
  async function poll(name) {
    const task = polls.next(name), mark = moneyMark(), page = pages[name];
    const current = () => polls.isCurrent(task) && view === name && !root.inert && !modal?.instanceId;
    try {
      const latest = await page.look(task);
      if (!current()) return;
      const waits = page.teams().filter(t => t.status === 'waiting'), as = t => latest.find(x => x.id === t.id);
      if (waits.some(t => as(t)?.status !== t.status)) {
        const v = await page.read(task);
        if (current()) page.draw(v, mark === moneyMark());
      } else if (name === 'team' && JSON.stringify(latest[0]) !== JSON.stringify(team)) {
        const [, data, order] = shownTeam;
        drawTeam([latest[0], data, order], false); // somebody has come or gone
      }
    } catch { /* next time then */ }
  }

  // A remembered page with prices or payments can be looked at, not used.
  // It fades when the answer takes a moment, counted anew for every page.
  let fading;
  function remember(on) {
    root.inert = on;
    clearTimeout(fading);
    root.classList?.toggle('is-stale', false);
    if (on) fading = setTimeout(() => root.classList?.toggle('is-stale', true), 300);
  }

  // A view that was open before shows what it showed then, without the payment
  // that was open, and is brought up to date in place.
  const paying = name => name === 'shop' || name === 'wallet' || name === 'team';
  async function load(name, read, draw) {
    polls.abort();
    const task = requests.next(name);
    if (root.dataset.view !== name) {
      const cached = seen.get(name);
      if (cached) root.dataset.view = name;
      else delete root.dataset.view;
      remember(!!cached && paying(name));
      root.innerHTML = cached || '<section class="wrap empty is-late" role="status">载入中…</section>';
    }
    try {
      const data = await read(task);
      if (requests.isCurrent(task)) draw(data);
    } catch (err) {
      if (!requests.isCurrent(task) || err.status === 401) return;
      if (root.dataset.view === name && !paying(name)) { toast(err.message, 'error'); return; }
      remember(false);
      seen.delete(name);
      delete root.dataset.view;
      root.innerHTML = `<section class="wrap empty" role="alert"><p>${esc(err.message)}</p><button type="button" class="btn" data-reload>重试</button></section>`;
    }
  }

  const paused = () => shop.paused ? '<div class="wrap"><div class="banner banner--info" role="status">商店维护中，暂时不能下单和充值，已有服务不受影响。</div></div>' : '';

  // The account that ends first, and one press to go on with it.
  function renewLine(products) {
    const list = renewable(orders).filter(o => products.some(p => p.plan === o.plan));
    if (!list.length) return '';
    const o = list[0], product = products.find(p => p.plan === o.plan), days = Math.floor((Date.parse(o.endsAt) - now()) / 86400000);
    const other = list.find(x => x.plan !== o.plan) || list[1];
    return `<div class="renew-line" data-key="renew"><strong>${esc(o.cardEmail || o.name)}</strong><span class="${days < 3 ? 'is-warn' : 'row-note'}">${days >= 1 ? `还剩 ${days} 天` : '今天到期'}</span>
      <button type="button" class="btn ${days < 3 ? 'btn--primary' : ''}" data-renew="${esc(o.id)}" ${shop.paused ? 'disabled' : ''}>续费 ${price(costOf(product))}</button>
      ${other ? `<button type="button" class="link-btn" data-renew="${esc(other.id)}" ${shop.paused ? 'disabled' : ''}><span>续费其他账号</span><svg class="icon" aria-hidden="true"><use href="#i-chevron"></use></svg></button>` : ''}</div>`;
  }

  /** The renewal on the left, what there is besides prices on the right. */
  const shopTop = renew => shop.redeem || shop.hasTeams && !shop.teams ? `<div class="shop-top" data-key="top">${renew}<div class="shop-top__side" data-key="side">${shop.level ? levelLine(shop.level) : ''}${shop.hasTeams && !shop.teams ? teamsLink : ''}${shop.redeem ? redeemLink : ''}</div></div>`
    : shop.level ? `<div class="shop-top" data-key="top">${renew}${levelLine(shop.level)}</div>` : renew;
  /** Where a top-up came from, with the coupon that was chosen there. */
  const back = w => ({ id: w.id, parent: w.parent, ...('coupon' in w && { coupon: w.coupon }), ...(w.gift && { gift: true }), ...(w.team && { team: true }) });
  /** Goes on with what the money was for. */
  const resume = w => w.teamCode ? go('team', { code: w.teamCode, join: true }) : go('shop', back(w));

  const readShop = task => Promise.all([api.shop(task), ordersWith('active', task)]);
  // money: this balance is news. Drawn from what was known, or overtaken, it is not.
  function drawShop([data, list], money = true) {
    shop = data; orders = list;
    if (money) onMoney(shop.wallet, shop);
    const own = shop.products.filter(p => p.effect === 'exclusive');
    const renewals = shop.products.filter(p => p.effect === 'exclusive_renew' && availability(p, orders)[1]);
    // The shortcuts cover the first product of each plan. Keep alternate offers for sale.
    const other = shop.products.filter(p => p.effect === 'manual' ||
      (renewals.includes(p) && p !== renewals.find(r => r.plan === p.plan)));
    paint(paused() + `<div class="wrap page page--shop"><h1 class="sr-only">商店</h1>${teamLine(shop.teams?.[0], now())}${shopTop(renewLine(renewals))}${couponRow(shop.coupons, now())}${own.length || other.length || renewals.length ? `${own.length ? `<div class="products${own.length % 2 ? ' products--odd' : ''}">${own.map(p => productCard(p, shop, orders, own.length > 1, now())).join('')}</div>` : ''}
      ${other.length ? `<div class="products products--small">${other.map(p => productCard(p, shop, orders)).join('')}</div>` : ''}${compare(own)}`
      : '<div class="empty"><div class="empty__title">暂无上架商品</div></div>'}</div>`);
  }

  const views = {
    shop: () => load('shop', readShop, (v) => {
      drawShop(v);
      // Here they are, so there is nothing left to tell about them.
      const news = untold(shop.coupons).map(c => c.id);
      if (news.length) {
        for (const c of shop.coupons) delete c.tell;
        api.couponsSeen(news).catch(() => {}); // said once more next time then
      }
      // The requested purchase opens once.
      const { id, plan, parent, coupon, gift, team: together } = request || {}, asked = !!request;
      request = null;
      if (!asked || shop.paused || modal?.instanceId) return;
      const product = shop.products.find(p => id ? p.id === id : p.effect === 'exclusive_renew' && p.plan === plan);
      if (parent && (product?.effect !== 'exclusive_renew' || !renewable(orders, product.plan).some(o => o.id === parent))) {
        go('orders');
        return;
      }
      if (gift) give(product); else if (together) startTeam(product); else buy(product, parent, coupon);
    }),
    wallet: () => load('wallet', (task) => { readOrders(); return Promise.all([api.wallet({}, task), api.shop(task).then(async data => [data, await readGifts(data, task)])]); }, ([w, [data, codes]]) => {
      shop = data; gifts = codes;
      // Those with a code are paid in the client and have no page.
      const unpaid = w.topups.filter(t => t.status === 'pending' && !t.byCode && Date.parse(t.expiresAt) > now());
      const own = w.topups.find(t => t.no === chosen.no);
      const open = own?.status === 'paid' && own.purchase?.status === 'waiting' ? own : unpaid.find(t => t === own) || unpaid[0];
      bills = { wallet: w.wallet, topups: w.topups, entries: w.entries, more: w.entries.length === 50 ? w.entries.at(-1).id : 0 };
      // Orders carry actions, so none are offered before they were read.
      if (orderState !== 'read') { orders = []; orderNext = 0; }
      onMoney(w.wallet, data);
      drawBills({ status: open ? waiting(open) : '' });
      retry = null;
      // One of these has arrived, and this read is the first to know. Another
      // unpaid one would take its place on the screen without a word.
      const forProduct = !!wanted, done = [own, w.topups.find(t => t.no === watching?.no)].find(t => t && settle(t, true));
      if (done?.status === 'paid' && (done.purchase || forProduct)) return; // it has led elsewhere
      const target = wanted && data.products?.find(p => p.id === wanted.id);
      const cost = wanted && (target && !wanted.team && !wanted.teamCode ? 'coupon' in wanted ? costOf(target, wanted.coupon) : target.price : wanted.price);
      if (cost) { // the balance or the price may be another one since the window was open
        wanted.short = cost - w.wallet.cash - w.wallet.bonus;
        if (wanted.short <= 0) { resume(wanted); return; }
      }
      const input = $('#topup-amount');
      if (wanted && input && (!input.value || input.value === wanted.filled)) {
        input.value = wanted.filled = (Math.max(wanted.short, data.topupMin) / 100).toFixed(2);
      }
      if (aim) { aim = false; input?.focus(); }
      if (open) watch(open);
      if (returning) { returning = false; lookUp(); }
    }),
    teams: () => load('teams', readTeams, drawTeams),
    team: () => load('team', readTeam, (v) => {
      drawTeam(v);
      const { join } = request || {};
      request = null;
      if (join && team.deal && !team.in && team.status === 'waiting' && !shop.paused && !modal?.instanceId) joinTeam();
    }),
    invite: () => load('invite', task => api.invite(task), (v) => {
      if (v.goal) {
        const html = goal => goalPage({ ...v, goal }, { now: now(), link: inviteLink, yuan, panel }), { fresh, ...rest } = v.goal;
        paint(html(v.goal), html(rest));
        // Said here, it need not be said on the first page. If this gets lost, it is once more.
        if (fresh) { onInvite(); api.inviteSeen('got', fresh.steps).catch(() => {}); }
        return;
      }
      const ready = v.code && v.status === 'active';
      paint(`<div class="band"><div class="wrap lead">${ready ? `<div class="lead__label">我的邀请码</div><div class="lead__code" id="invite-code">${esc(v.code)}</div>
          <div class="lead__do"><button type="button" class="btn btn--primary btn--lg" data-copy="${esc(inviteLink(v.code))}">复制邀请链接</button><button type="button" class="btn btn--lg" data-copy="${esc(v.code)}">复制邀请码</button></div>
          <p class="lead__note">好友下单返 ${v.rebateBp / 100}%，交付 ${v.rebateDays} 天后到账。${v.maxUses ? `可邀请 ${v.maxUses} 人，已用 ${v.used} 人。` : ''}</p>`
        : `<h1>${v.code ? '邀请码已停用' : '还没有邀请码'}</h1><p class="lead__note">${v.code ? '请联系管理员。' : '首笔使用充值余额的订单交付后，会自动获得一个固定邀请码。'}</p>`}</div></div>
        <div class="wrap home"><section class="stats" data-key="sums"><div class="stat"><span class="stat__label">已邀请</span><span class="stat__value num">${v.invited} 人</span></div>
          <div class="stat"><span class="stat__label">待到账</span><span class="stat__value num">${yuan(v.pending)}</span></div><div class="stat"><span class="stat__label">累计到账</span><span class="stat__value num">${yuan(v.earned)}</span></div></section>
        ${v.rebates.length ? panel('返利', `<div class="table-wrap"><table class="table-rows"><thead><tr><th>好友</th><th>返利</th><th>状态</th><th>到账时间</th></tr></thead><tbody>${v.rebates.map(r =>
            `<tr><td class="cell-main">${esc(r.invitee)}</td><td class="num">${yuan(r.amount)}</td><td>${{ pending: '待到账', paid: '已到账', void: '已取消' }[r.status] || esc(r.status)}</td><td class="num">${esc(fmtDateTime(r.dueAt))}</td></tr>`).join('')}</tbody></table></div>`) : ''}</div>`);
    }),
    security: () => load('security', task => api.sessions(task), (v) => {
      paint(page('账号安全', `<div class="home__pair">${panel('修改密码', `<form class="form-stack" id="password-form" novalidate>
          <div class="field"><label class="field__label" for="pw-old">原密码</label><input class="input" id="pw-old" type="password" autocomplete="current-password"></div>
          <div class="field"><label class="field__label" for="pw-new">新密码</label><input class="input" id="pw-new" type="password" autocomplete="new-password" placeholder="至少 10 位"></div>
          <div class="field"><label class="field__label" for="pw-again">再次输入新密码</label><input class="input" id="pw-again" type="password" autocomplete="new-password"></div>
          <label class="checkbox-row"><input type="checkbox" id="pw-devices"><span>同时退出全部电脑</span></label>
          <div class="form-error" id="pw-error" role="alert" hidden></div><div><button type="submit" class="btn btn--primary">保存新密码</button></div></form>`)}
        ${panel('登录中的网页', v.sessions.map(x => `<div class="login" data-key="${esc(x.createdAt + x.ip)}"><div class="row-title">${esc(browser(x.agent).replace(' · ', '，'))}${x.current ? '<span class="badge badge--neutral">这个网页</span>' : ''}</div><div class="row-note">${esc(fmtDateTime(x.createdAt))} 登录，<span class="num">${esc(x.ip)}</span></div></div>`).join(''),
        v.sessions.length > 1 ? '<button type="button" class="btn btn--sm" data-end-sessions>退出其他网页</button>' : '')}</div>` +
        panel('最近登录', v.events.length ? `<div class="table-wrap"><table class="table-rows"><thead><tr><th>时间</th><th>方式</th><th>结果</th><th>来源</th><th>设备</th></tr></thead><tbody>${v.events.map(x =>
          `<tr><td class="num">${esc(fmtDateTime(x.at))}</td><td>${eventNames[x.kind] || esc(x.kind)}</td><td>${x.ok ? '成功' : '<span class="is-wrong">失败</span>'}</td><td class="num">${esc(x.ip)}</td><td>${esc(x.kind === 'desktop' ? x.agent : browser(x.agent).replace(' · ', '，'))}</td></tr>`).join('')}</tbody></table></div>`
          : '<div class="empty">暂无记录</div>')));
    }),
  };

  // ---------- buying together ----------

  let mine = []; // the teams of this user, on the page that lists them
  const readTeams = task => Promise.all([api.teams(task), api.orders({ limit: 100 }, task)]);
  function drawTeams([v, list]) {
    mine = v.teams; orders = list.orders;
    paint(teamList(mine, now(), orders));
  }
  const known = code => [team, ...(shop?.teams || []), ...mine].find(t => t?.code === code);

  async function readTeam(task) {
    const [t, data] = await Promise.all([api.lookTeam(teamCode, task), api.shop(task)]);
    return [t, data, t.order ? (await api.orders({ limit: 100 }, task)).orders.find(o => o.id === t.order) : null];
  }
  let shownTeam;
  function drawTeam(v, money = true) {
    const [t, data, order] = shownTeam = v;
    team = t; shop = data;
    if (money) onMoney(shop.wallet, shop);
    paint(paused() + teamPage(t, { now: now(), order, paid: teamPaid }), ''); // never shown for another one
  }

  /** The window before paying, for a new team or a place in the one on screen. */
  function payTeam({ product, name, plan, days, deal, code, title, act, trigger }) {
    const cost = deal.price, have = shop.wallet.cash + shop.wallet.bonus, short = cost - have, pay = directPay(cost, shop);
    const line = (label, n) => `<div><dt>${esc(label)}</dt><dd class="num${n < 0 ? ' is-off' : ''}">${yuan(n)}</dd></div>`;
    open(title, `<form class="form-stack" id="team-form" data-pays>
      <div class="shop-what"><strong>${esc(name)}</strong><span>${[plans[plan], `${days} 天`].filter(Boolean).join(' · ')}</span></div>
      <dl class="shop-sum">${teamParts(deal).map(([label, n]) => line(label, n)).join('')}${line('价格', cost)}${line('账户余额', have)}${line(pay ? '支付宝支付' : short > 0 ? '还差' : '付款后余额', pay || Math.abs(short))}${pay > short && short > 0 ? line('多付的进余额', pay - short) : ''}</dl>
      <p class="muted">${deal.hours ? `${deal.hours} 小时内` : ''}凑够 ${deal.need} 人就各自交付，没凑够全额退回余额。</p></form>`,
    `<button type="button" class="btn" data-modal-cancel>取消</button>${short > 0
      ? `<button type="${pay ? 'button' : 'submit'}" ${pay ? 'id="team-topup"' : 'form="team-form"'} class="btn ${pay ? '' : 'btn--primary'}">${shop.canTopup ? '去充值' : '余额不足'}</button>${pay ? `<button type="submit" form="team-form" class="btn btn--primary">支付宝支付 ${yuan(pay)}</button>` : ''}`
      : `<button type="submit" form="team-form" class="btn btn--primary">${act} ${yuan(cost)}</button>`}`, trigger);
    const form = document.querySelector('#team-form');
    if (!form) return;
    const idem = newIdem(), listed = shop.products.find(p => p.id === product);
    // For a new team also which conditions this window is about.
    const claim = { code, ...(code ? {} : { offer: deal.offer }) };
    const seen = { after: shop.lastOrder || '', version: listed?.version || 0 };
    const topUpFirst = () => {
      if (!shop.canTopup) { toast('余额不足，请联系管理员加款', 'error'); return; }
      modal.close();
      go('wallet', { id: product, short, price: cost, ...(code ? { teamCode: code } : { team: true }) });
    };
    if (pay) document.querySelector('#team-topup').onclick = topUpFirst;
    form.onsubmit = async (event) => {
      event.preventDefault();
      if (pay) { await payDirectly({ amount: pay, idem, buy: { productId: product, parentId: '', price: cost, seen, team: claim } }, name); return; }
      if (short > 0) { topUpFirst(); return; }
      let got;
      // The same number gives the same place, so a lost reply costs nothing.
      const send = async () => { got = await api.joinTeam({ productId: product, ...claim, price: cost, seen, idem }); };
      const complete = () => {
        toast(got.status === 'done' ? '拼成了' : code ? '已参团' : '已开团', 'success');
        go('team', { code: got.code });
        refresh();
      };
      const result = await modal.runPending(send, { message: '正在付款…', async verify(task) {
        try {
          await send();
          if (modal.isCurrent(task)) complete();
          return { adopted: true, committed: true };
        } catch (err) { return refused(err, task); }
      } });
      if (result?.ok && got) complete();
      else startOver(result?.error);
    };
  }
  function startTeam(p) {
    if (shop.paused) return;
    if (!p?.team) { toast('这件商品现在不能拼团', 'error'); return; }
    payTeam({ product: p.id, name: p.name, plan: p.plan, days: p.days, deal: p.team, code: '', title: '开团', act: '付款开团', trigger: $(`[data-team-new="${CSS.escape(p.id)}"]`) || undefined });
  }
  const joinTeam = () => payTeam({ product: team.productId, name: team.name, plan: team.plan, days: team.days, deal: team.deal, code: team.code, title: '参团', act: '付款参团' });

  function leaveTeam(t) {
    open('退出拼团', `<form id="leave-form"><p>${yuan(t.price)} 退回余额。${t.people.length > 1 ? '其他人留在团里，空位可以再找人。' : '团里没有其他人，这个团就结束了。'}</p></form>`,
      '<button type="button" class="btn" data-modal-cancel>取消</button><button type="submit" form="leave-form" class="btn btn--danger">退出并退款</button>');
    const form = document.querySelector('#leave-form');
    if (form) form.onsubmit = async (event) => {
      event.preventDefault();
      const owner = session;
      const done = () => { if (owner !== session) return; toast('已退出，款项已退回余额', 'success'); views[view]?.(); };
      const result = await modal.runPending(() => api.leaveTeam(t.id, t.seat), { verify: async (task) => {
        const latest = await api.lookTeam(t.code), committed = latest.seat !== t.seat || !latest.in;
        if (committed && modal.isCurrent(task)) setTimeout(done);
        return { adopted: true, committed };
      } });
      if (result?.ok) done();
      else if (result?.error?.status === 409) views[view]();
    };
  }

  async function shareTeam(btn, t) {
    if (!t) return;
    const text = teamText(t);
    if (canShare()) {
      try { await navigator.share({ text }); return; } catch (err) { if (err.name === 'AbortError') return; }
    }
    copyFrom(btn, text);
  }

  // ---------- orders and money on one page ----------

  // Orders are read beside the money. Neither waits for the other, and a new
  // payment, which overtakes an older wallet read, leaves them alone.
  const orderReads = createLatestRequest();
  let orderState = ''; // loading, read or failed
  async function readOrders() {
    const task = orderReads.next('orders');
    let list = null;
    orderState = 'loading';
    try { list = await api.orders({ limit: 100 }, task); } catch (err) { if (err.status === 401) return; }
    if (!orderReads.isCurrent(task)) return;
    orderState = list ? 'read' : 'failed';
    orders = list?.orders || []; orderNext = list?.next || 0;
    if (bills && !root.inert && $('.home--bills')) drawBills();
  }

  const kinds = [['all', '全部'], ['orders', '订单'], ['topups', '充值'], ['rebates', '返利']];
  /** Codes that were paid for. The rest of the page does not wait for a repair. */
  async function readGifts(data, task) {
    if (!data.giftCodes) return [];
    try { return (await api.gifts(task)).gifts; } catch (err) { if (err.status === 401 || err.name === 'AbortError') throw err; return null; }
  }
  const giftRow = g => ({ at: g.at, paid: g.status === 'returned' ? 0 : g.price, html: billRow({ key: g.id, at: g.at, name: g.name, amount: -g.price, moved: g.status !== 'returned', note: giftStates[g.status] || '待核对',
    about: [`尾号 <span class="mono">${esc(g.tail)}</span>`, g.status === 'refunded' && g.refunded && `已退回余额 ${yuan(g.refunded)}`].filter(Boolean).join('<br>'),
    action: g.code ? `<button type="button" class="btn btn--sm" data-copy="${esc(giftText(g))}">复制给朋友</button>` : '',
    more: g.status === 'open' ? (shop.gifts && !g.cardLocked && g.code ? menuItem(`data-edit-card="${esc(g.id)}"`, g.card ? '修改贺卡' : '写贺卡') : '') + (g.code ? menuItem(`data-copy="${esc(g.code)}"`, '复制礼品码', { icon: 'i-copy' }) : '') + menuItem(`data-return-gift="${esc(g.id)}"`, '退回余额', { icon: 'i-refresh' }) : '' }) });
  const renews = o => !shop.paused && renewable([o]).length > 0 && shop.products.some(p => p.effect === 'exclusive_renew' && p.plan === o.plan);
  const orderRow = o => ({ at: o.paidAt, paid: o.cash + o.bonus, html: orderCard(o, renews(o), now()) });
  const topupRow = (t) => {
    const [label, tone] = topupNames[t.status] || ['待核对', 'neutral'];
    return { at: t.createdAt, html: billRow({ key: t.no, at: t.createdAt, name: '充值', about: esc(purchaseNote(t)), note: label, tone: tone === 'warn' ? tone : '', amount: t.amount, moved: t.status === 'paid',
      more: menuItem(`data-copy="${esc(t.no)}"`, '复制充值单号', { icon: 'i-copy' }) }) };
  };
  // What moved the balance. A purchase shows its order, with what can be done.
  function entryRow(e) {
    const order = e.kind === 'order' && orders.find(o => o.id === e.ref);
    if (order) return { ...orderRow(order), at: e.at };
    const topup = e.kind === 'topup' && bills.topups.find(t => t.no === e.ref), amount = e.cash + e.bonus;
    const note = topup?.status === 'refunding' ? '退款处理中' : topup?.status === 'refunded' ? '已退款' : '';
    // References are for the administrator, and in the menu for whoever is asked for one.
    return { at: e.at, paid: e.kind === 'order' ? -amount : 0, html: billRow({ key: e.id, at: e.at, name: e.kind === 'order' ? e.note || entryNames.order : entryNames[e.kind] || e.kind,
      about: esc(e.kind === 'order' ? '' : e.note || (topup ? '支付宝' : '')), note, tone: topup?.status === 'refunding' ? 'warn' : '', amount,
      more: ['order', 'order_refund', 'topup', 'topup_refund'].includes(e.kind) && e.ref ? menuItem(`data-copy="${esc(e.ref)}"`, '复制单号', { icon: 'i-copy' }) : '', head: `余额 ${yuan(e.cashAfter + e.bonusAfter)}` }) };
  }

  /** With a status the whole page is new, otherwise only the list of what happened. */
  function drawBills({ status } = {}) {
    const w = bills.wallet, { topups, entries, more } = bills, coded = !gifts || gifts.length > 0;
    if (kind === 'gifts' && !coded) kind = 'all';
    const rows = { all: () => entries.map(entryRow), orders: () => orders.map(orderRow), topups: () => topups.map(topupRow), rebates: () => entries.filter(e => e.kind.startsWith('rebate')).map(entryRow), gifts: () => (gifts || []).map(giftRow) }[kind]();
    const rest = kind === 'orders' ? !!orderNext : kind === 'topups' || kind === 'gifts' ? false : !!more;
    const next = !rest ? '' : `<div class="shop-more"><button type="button" class="btn" ${kind === 'orders' ? 'data-more-orders' : `data-more-entries="${more}"`}>更早的记录</button></div>`;
    const list = `<div class="segmented" id="bill-kinds" role="group" aria-label="记录种类" data-key="kinds">${(coded ? [...kinds, ['gifts', '礼品码']] : kinds).map(([id, name]) => `<button type="button" class="segmented__item${id === kind ? ' is-active' : ''}" aria-pressed="${id === kind}" data-key="${id}" data-bills="${id}">${name}</button>`).join('')}</div>
      ${orderState === 'failed' || kind === 'gifts' && !gifts ? `<div class="banner banner--warn" role="alert" data-key="partial"><div class="banner__body">${kind === 'gifts' && !gifts ? '礼品码' : '订单'}暂时读不到<button type="button" class="btn btn--sm" data-reload>重试</button></div></div>` : ''}<div id="bill-list" data-key="list">${rows.length ? byMonth(rows, !rest) : kind === 'orders' && orderState === 'loading' ? '<div class="empty is-late" role="status">载入中…</div>' : kind === 'orders' && orderState === 'failed' || kind === 'gifts' ? '' : `<div class="empty"><div class="empty__title">${{ orders: '还没有订单', topups: '还没有充值', rebates: '还没有返利' }[kind] || '还没有记录'}</div>${kind === 'orders' || kind === 'all' ? '<button type="button" class="btn" data-go="shop">去商店</button>' : ''}</div>`}${next}</div>`;
    const page = status => `<div class="band" data-key="money"><div class="wrap lead lead--money"><div><div class="lead__label">余额</div><h1 class="lead__sum num">${yuan(w.cash + w.bonus)}</h1>${w.bonus ? `<div class="lead__note">其中返利 ${yuan(w.bonus)}</div>` : ''}</div>
        ${shop.canTopup ? `<form class="topup" id="topup-form" novalidate><div class="field"><label class="field__label" for="topup-amount">充值金额（元）</label>
          <input class="input num" id="topup-amount" inputmode="decimal" autocomplete="off" placeholder="${plainRange(shop)}" ${shop.paused ? 'disabled' : ''}></div>
          <button type="submit" class="btn btn--primary btn--lg" ${shop.paused ? 'disabled' : ''}>支付宝充值</button><div class="form-error" id="topup-error" role="alert" hidden></div></form>`
          : '<p class="lead__note">在线充值还没开通，请联系管理员加款</p>'}</div>
        <div class="wrap" id="topup-status" aria-live="polite">${status}</div></div>
      ${paused()}<div class="wrap home home--bills">${list}</div>`;
    // The next visit starts without the payment that is open now.
    if (status !== undefined) paint(page(status), page(''));
    else {
      // Filters, pagination and late orders leave the form and the payment alone.
      seen.set(view, page(''));
      morph($('.home--bills'), list);
    }
  }
  const plainRange = s => `${s.topupMin / 100} 至 ${s.topupMax / 100}`;

  async function savePassword(form) {
    const error = $('#pw-error'), button = form.querySelector('[type="submit"]');
    const old = $('#pw-old').value, next = $('#pw-new').value;
    const problem = !old ? '请输入原密码' : passwordProblem(next, $('#pw-again').value);
    error.textContent = problem;
    error.hidden = !problem;
    if (problem) $(!old ? '#pw-old' : /不一致/.test(problem) ? '#pw-again' : '#pw-new').focus();
    if (problem || button.disabled) return;
    setBusy(button, true, '保存中…');
    try {
      const res = await api.changePassword({ old, new: next, logoutDevices: $('#pw-devices').checked });
      if (!form.isConnected) return;
      form.reset();
      setBusy(button, false);
      toast(res.devicesLeft ? '密码已修改，部分电脑未能退出，请在设备列表核对' : '密码已修改', res.devicesLeft ? 'error' : 'success');
      views.security();
    } catch (err) {
      if (!form.isConnected) return;
      setBusy(button, false);
      error.textContent = err.message;
      error.hidden = false;
    }
  }

  // --- Buying ---

  const outdated = ['price_changed', 'amount_changed', 'balance_enough', 'insufficient_balance', 'sold_out', 'renewal_exists', 'not_renewable',
    'payment_unclear', 'purchase_waiting', 'already_bought', 'product_changed', 'request_ended',
    'gifts_closed', 'shop_paused', 'team_full', 'team_over', 'team_mine', 'team_gone', 'team_changed', 'teams_closed', 'team_no_use', 'coupon_used', 'coupon_expired', 'coupon_gone', 'coupon_unfit', 'coupon_no_use', 'payment_arrived'];
  /** The window no longer says what is to be paid: close it and read again. */
  function startOver(error) {
    if (!outdated.includes(error?.code)) return false;
    toast(error.message, 'error');
    remember(true); // the old price is still visible until the read finishes
    modal.close();
    views[view]();
    return true;
  }
  /** What a check of a lost reply found. Closing is left to the check. */
  const clearly = err => err.status >= 400 && err.status < 500 && err.status !== 408;
  const refused = (err, task) => ({ adopted: clearly(err),
    committed: modal.isCurrent(task) && startOver(err) });

  // couponId: the one to begin with, none for '', the best one if nobody has chosen yet.
  function buy(p, parent = '', couponId) {
    if (shop.paused) return;
    if (!p) { toast('商品已下架', 'error'); return; }
    if (p.effect === 'exclusive' && !availability(p)[1]) return;
    const choices = p.effect === 'exclusive_renew' ? renewable(orders, p.plan) : [];
    if (p.effect === 'exclusive_renew' && !choices.length) { toast('没有可续费的订单', 'error'); return; }
    const have = shop.wallet.cash + shop.wallet.bonus;
    let coupon = fitOf(p, couponId), cost, short, pay;
    const total = () => { cost = coupon ? coupon.price : p.price; short = cost - have; pay = directPay(cost, shop); };
    total();
    const waits = p.effect === 'exclusive' && !p.stock;
    const sum = () => `<dl class="shop-sum">${waits ? `<div><dt>交付</dt><dd>补货后交付</dd></div>` : ''}${priceParts(p, coupon).map(([name, n]) => `<div><dt>${esc(name)}</dt><dd class="num${n < 0 ? ' is-off' : ''}">${yuan(n)}</dd></div>`).join('')}<div><dt>价格</dt><dd class="num">${yuan(cost)}</dd></div><div><dt>账户余额</dt><dd class="num">${yuan(have)}</dd></div>
        <div><dt>${pay ? '支付宝支付' : short > 0 ? '还差' : '付款后余额'}</dt><dd class="num">${yuan(pay || Math.abs(short))}</dd></div>${pay > short && short > 0 ? `<div><dt>多付的进余额</dt><dd class="num">${yuan(pay - short)}</dd></div>` : ''}</dl>`;
    const foot = () => `<button type="button" class="btn" data-modal-cancel>取消</button>${short > 0
      ? `<button type="${pay ? 'button' : 'submit'}" ${pay ? 'id="buy-topup"' : 'form="buy-form"'} class="btn ${pay ? '' : 'btn--primary'}">${shop.canTopup ? '去充值' : '余额不足'}</button>${pay ? `<button type="submit" form="buy-form" class="btn btn--primary">支付宝支付 ${yuan(pay)}</button>` : ''}`
      : `<button type="submit" form="buy-form" class="btn btn--primary">付款 ${yuan(cost)}</button>`}`;
    const trigger = $(`[data-buy="${CSS.escape(p.id)}"]`) || undefined;
    open(p.effect === 'exclusive_renew' ? '续费' : '确认购买', `<form class="form-stack" id="buy-form" data-pays>
      <div class="shop-what"><strong>${esc(p.name)}</strong>${p.days ? `<span>${[plans[p.plan], `${p.days} 天`].filter(Boolean).join(' · ')}</span>` : ''}</div>
      ${choices.length ? `<div class="field"><label class="field__label" for="buy-parent">续费的账号</label><select class="select" id="buy-parent">${choices.map(o =>
        `<option value="${esc(o.id)}" ${o.id === parent ? 'selected' : ''}>${esc(o.cardEmail || o.name)} · ${esc(fmtDateTime(o.endsAt))} 到期</option>`).join('')}</select></div>` : ''}
      ${couponSelect(p, shop.coupons || [], coupon, now())}${sum()}</form>`, foot(), trigger);
    const form = document.querySelector('#buy-form');
    if (!form) return;
    // What this window goes by, for the server to compare.
    const seen = { after: shop.lastOrder || '', version: p.version || 0 };
    const idem = newIdem(), terms = () => ({ price: cost, seen, ...(coupon && { coupon: coupon.id }) });
    const chosenParent = () => document.querySelector('#buy-parent')?.value || '';
    const topUpFirst = () => {
      if (!shop.canTopup) { toast('余额不足，请联系管理员加款', 'error'); return; }
      const purchase = { id: p.id, parent: chosenParent(), short, price: cost, ...(p.coupons?.length && { coupon: coupon?.id || '' }) };
      modal.close();
      go('wallet', purchase);
    };
    if (pay) document.querySelector('#buy-topup').onclick = topUpFirst;
    const choice = p.coupons?.length ? document.querySelector('#buy-coupon') : null;
    if (choice) choice.onchange = () => {
      coupon = fitOf(p, choice.value);
      total();
      form.querySelector('.shop-sum').outerHTML = sum();
      const slot = form.closest('dialog').querySelector('.modal__foot');
      slot.innerHTML = foot();
      if (pay) slot.querySelector('#buy-topup').onclick = topUpFirst;
    };
    form.onsubmit = async (event) => {
      event.preventDefault();
      const parentId = chosenParent();
      if (pay) { await payDirectly({ amount: pay, idem, buy: { productId: p.id, parentId, ...terms() } }, p.name); return; }
      if (short > 0) { topUpFirst(); return; }
      let placed;
      // Sending the same number again returns the order that exists, so a lost
      // reply can be settled without paying twice.
      const body = { productId: p.id, parentId, ...terms(), idem };
      const send = async () => { placed = await api.placeOrder(body); };
      const complete = () => {
        toast(p.effect === 'exclusive_renew' ? '续费成功' : placed.status === 'queued' ? '付款成功，已进入队列' : '购买成功，请在客户端点「一键上号」', 'success');
        go('orders');
        refresh();
      };
      const result = await modal.runPending(send, { message: '正在付款…', async verify(task) {
        try {
          await send();
          if (modal.isCurrent(task)) complete();
          return { adopted: true, committed: true };
        } catch (err) { return refused(err, task); }
      } });
      if (result?.ok && placed) complete();
      else startOver(result?.error);
    };
  }

  /** Pays for one product. The server orders it once the money has arrived. */
  async function payDirectly(body, name) {
    // Open during the click, or the browser blocks it.
    let page = null, made;
    try { page = window.open('about:blank', '_blank'); } catch { /* the wallet shows a link */ }
    const opens = opener();
    const send = async () => {
      try { made = await api.createTopup(body); } catch (err) { opens.failed(err); throw err; }
      opens.made(made.topup);
    };
    // A lost reply is asked for again, by then it may have been paid.
    const paid = () => { wanted = null; if (!settle(made.topup)) go('wallet', { paid: true }); };
    const result = await modal.runPending(send, { message: '正在打开支付宝…', async verify(task) {
      try {
        await send();
        if (modal.isCurrent(task)) paid();
        return { adopted: true, committed: true };
      } catch (err) { return refused(err, task); }
    } });
    if (result?.ok && made) {
      const { status, amount, purchase: q } = made.topup;
      const agreed = amount === body.amount && q?.productId === body.buy.productId && (q?.parentId || '') === body.buy.parentId && q?.price === body.buy.price && (q?.coupon || '') === (body.buy.coupon || '') && !!q?.team === !!body.buy.team && q?.name === name;
      if (status !== 'pending' || !agreed) page?.close();
      else if (page && !page.closed) page.location.replace(made.payUrl);
      paid();
      return;
    }
    page?.close();
    startOver(result?.error);
  }

  function requestHelp(o, done = () => views[view]()) {
    if (!o) return;
    open('申请售后', `<form class="form-stack" id="help-form" novalidate><p class="cell-sub">${esc(o.name)} · ${esc(o.cardEmail || '')}</p>
      <div class="field"><label class="field__label" for="help-text">遇到的问题</label><textarea class="textarea" id="help-text" maxlength="200" placeholder="例如无法登录、提示的错误和出现时间"></textarea>
      <span class="field__hint">${o.status === 'aftersale' ? '账号恢复前不计时。' : '处理期间照常计时。'}</span></div><div class="form-error" role="alert" id="help-error" hidden></div></form>`,
    '<button type="button" class="btn" data-modal-cancel>取消</button><button type="submit" form="help-form" class="btn btn--primary">提交</button>');
    const form = document.querySelector('#help-form');
    if (form) form.onsubmit = async (event) => {
      event.preventDefault();
      const text = form.querySelector('#help-text').value.trim(), error = form.querySelector('#help-error');
      error.textContent = '请填写遇到的问题';
      error.hidden = !!text;
      if (!text) return;
      const result = await modal.runPending(() => api.requestHelp(o.id, text), { verify: async () => {
        const latest = (await ordersWith(o.status)).find(x => x.id === o.id);
        return { adopted: !!latest, committed: !!latest?.help };
      } });
      if (result?.ok) toast('已提交，请等待管理员处理', 'success');
      if (result?.ok || result?.error?.status === 409) done();
    };
  }

  function cancelOrder(o) {
    open('取消订单', `<form id="cancel-form"><p>取消「${esc(o.name)}」，${yuan(o.cash + o.bonus)} 全额退回余额${o.couponOff && !o.couponTaken ? '，优惠券也退回' : ''}。</p></form>`,
      '<button type="button" class="btn" data-modal-cancel>返回</button><button type="submit" form="cancel-form" class="btn btn--danger">取消订单</button>');
    const form = document.querySelector('#cancel-form');
    if (form) form.onsubmit = async (event) => {
      event.preventDefault();
      const result = await modal.runPending(() => api.cancelOrder(o.id), { verify: async () => {
        const list = await api.orders({ limit: 100 });
        const latest = list.orders.find(x => x.id === o.id);
        return { adopted: !!latest, committed: latest?.status === 'cancelled' };
      } });
      if (result?.ok) toast('订单已取消，金额已退回余额', 'success');
      if (result?.ok || result?.error?.status === 409) views[view]();
    };
  }

  // --- Redeeming a code ---

  // The server tells what a code is for. It is looked at first and taken with a
  // second press. A wrong one counts as a guess, so nothing is asked while typing.
  /** A code for somebody else, from the balance. It never uses a coupon. */
  function give(p, omitCard = false) {
    if (shop.paused || !shop.gifts) return;
    if (!p) { toast('商品已下架', 'error'); return; }
    if (!p.gift) return;
    if (!giftDrafts.has(p.id)) giftDrafts.set(p.id, { idem: newIdem(), card: { cover: 'moon' } });
    const draft = giftDrafts.get(p.id), { idem } = draft;
    const card = omitCard ? null : draft.card;
    const cover = draft.editing?.cover || card?.cover;
    const cost = p.price, have = shop.wallet.cash + shop.wallet.bonus, short = cost - have;
    const line = (name, n) => `<div><dt>${esc(name)}</dt><dd class="num${n < 0 ? ' is-off' : ''}">${yuan(n)}</dd></div>`;
    open('送人', `<form class="form-stack" id="gift-form" data-pays>
      <div class="shop-what"><strong>${esc(p.name)}</strong><span>${plans[p.plan]} · ${p.days} 天</span></div>
      ${short > 0 || !card ? '' : `<button class="card-choice" type="button"><img src="${thumbnail(cover)}" alt=""><strong>${coverOf(cover)[2]}</strong><span>${draft.editing ? '继续写' : '写贺卡'} ›</span></button>`}
      <dl class="shop-sum">${priceParts(p).map(([name, n]) => line(name, n)).join('')}${line('价格', cost)}${line('账户余额', have)}${line(short > 0 ? '还差' : '付款后余额', Math.abs(short))}</dl></form>`,
    `<button type="button" class="btn" data-modal-cancel>取消</button><button type="submit" form="gift-form" class="btn btn--primary">${short <= 0 ? draft.editing ? '继续写贺卡' : `付款 ${yuan(cost)}` : shop.canTopup ? '去充值' : '余额不足'}</button>`,
    $(`[data-gift="${CSS.escape(p.id)}"]`) || undefined);
    const form = document.querySelector('#gift-form');
    if (!form) return;
    const choice = form.querySelector('.card-choice');
    // An outside click keeps unfinished edits. Only “写好了” applies them.
    const resume = next => {
      draft.card = next;
      delete draft.editing;
      give(p);
    };
    if (choice) choice.onclick = () => writeCard(open, p, draft.editing || card, resume,
      () => resume(card), next => { draft.editing = next; });
    const body = { productId: p.id, price: cost, seen: { version: p.version || 0 }, idem, ...(card ? { card } : {}) };
    form.onsubmit = async (event) => {
      event.preventDefault();
      if (short > 0) {
        if (!shop.canTopup) { toast('余额不足，请联系管理员加款', 'error'); return; }
        modal.close();
        go('wallet', { id: p.id, short, price: cost, gift: true });
        return;
      }
      if (draft.editing && choice) { choice.click(); return; }
      let made, notice;
      // A retry can find the original purchase even after its price or status changed.
      const send = async () => {
        try {
          made = await api.buyGift(body);
        } catch (err) {
          // BuyGift returns this only after finding a purchase by this buyer and idem.
          if (err.status !== 409 || err.code !== 'order_reused') throw err;
          notice = '上次已经付款，礼品码在账单里';
          return;
        }
        if (!made.code) {
          notice = ['returned', 'redeemed', 'refunded'].includes(made.status)
            ? '上次那份已退回或已兑换，请重新购买'
            : '礼品码暂时无法读取，请在账单里查看';
        }
      };
      const complete = () => {
        if (giftDrafts.get(p.id) !== draft) return; // session changed
        giftDrafts.delete(p.id);
        refresh();
        if (notice) {
          kind = 'gifts';
          go('wallet');
          toast(notice, 'info');
          return;
        }
        if (view === 'shop') views.shop();
        showGift(made);
        if (made.card && ['cover', 'to', 'from', 'text'].some(key => made.card[key] !== card?.[key])) {
          toast('这份礼物已付款，贺卡仍是原来的内容。可在账单里修改。', 'info');
        }
      };
      const result = await modal.runPending(send, { message: '正在付款…', async verify(task) {
        try {
          await send();
          if (modal.isCurrent(task)) setTimeout(complete); // this window has to close before the code is shown
          return { adopted: true, committed: true };
        } catch (err) { return refused(err, task); }
      } });
      if (result?.ok) complete();
      else if (choice && clearly(result?.error || {}) && ['cards_closed', 'card_link', 'card_length', 'card_format', 'card_cover'].includes(result.error.code)) {
        // Never silently discard a greeting or retry a payment with a new key.
        const omit = document.createElement('button');
        omit.type = 'button';
        omit.className = 'link-btn';
        omit.textContent = '不附贺卡';
        omit.onclick = () => give(p, true); // omit only for this confirmation
        form.querySelector('.link-btn')?.remove();
        choice.after(omit);
      } else startOver(result?.error);
    };
  }

  function showGift(g) {
    open('礼品码', `<div class="form-stack"><div class="shop-what"><strong>${esc(g.name)}</strong><span>${plans[g.plan] || ''} · ${g.days} 天</span></div>
      ${g.card ? `<div class="card-sent"><img src="${thumbnail(g.card.cover)}" alt="${coverOf(g.card.cover)[2]}"><p>拿到链接或礼品码的人都能兑换，请私下发送。</p></div>` :
        `<div class="gift-code mono" data-sensitive>${esc(g.code)}</div><p class="dl-notes gift-text" data-sensitive>${esc(giftText(g))}</p>`}</div>`,
    '<button type="button" class="btn" id="gift-copy">复制礼品码</button><button type="button" class="btn btn--primary" id="gift-share">复制给朋友</button>');
    const copy = document.querySelector('#gift-copy'), share = document.querySelector('#gift-share');
    if (copy) copy.onclick = () => copyFrom(copy, g.code);
    if (share) share.onclick = () => copyFrom(share, giftText(g));
  }

  function editCard(g) {
    if (!g?.code || g.cardLocked || !shop.gifts) return;
    writeCard(open, g, g.card, async card => {
      const done = () => { toast('贺卡已保存', 'success'); views[view]?.(); };
      const result = await modal.runPending(() => api.editGiftCard(g.id, card), { verify: async task => {
        const latest = (await api.gifts()).gifts.find(x => x.id === g.id);
        const committed = !!latest?.card && ['cover', 'to', 'from', 'text'].every(k => latest.card[k] === card[k]);
        if (committed && modal.isCurrent(task)) setTimeout(done);
        return { adopted: true, committed };
      } });
      if (result?.ok) done();
      else if (result?.error?.status === 409) views[view]?.();
    });
  }

  function returnGift(g) {
    if (!g) return;
    open('退回礼品码', `<form id="return-form"><p>退回后这个码不能再兑换，${yuan(g.price)} 退回余额。</p></form>`,
      '<button type="button" class="btn" data-modal-cancel>取消</button><button type="submit" form="return-form" class="btn btn--danger">退回</button>');
    const form = document.querySelector('#return-form');
    if (form) form.onsubmit = async (event) => {
      event.preventDefault();
      const done = () => { toast('礼品码已退回，金额已退回余额', 'success'); views[view]?.(); };
      const result = await modal.runPending(() => api.returnGift(g.id), { verify: async (task) => {
        const latest = (await api.gifts()).gifts.find(x => x.id === g.id), committed = latest?.status === 'returned';
        if (committed && modal.isCurrent(task)) setTimeout(done);
        return { adopted: !!latest, committed };
      } });
      if (result?.ok) done();
      else if (result?.error?.status === 409) views[view]();
    };
  }

  /** For gift codes and for the words of coupons. code: from a gift link. */
  function redeem(given = '') {
    open('兑换', `<form class="form-stack" id="redeem-form" novalidate><div class="field"><label class="field__label" for="redeem-code">兑换码</label>
        <input class="input" id="redeem-code" autocomplete="off" autocapitalize="characters" spellcheck="false" maxlength="60" value="${esc(given)}"></div>
      <div id="redeem-what" aria-live="polite"></div><div class="form-error" id="redeem-error" role="alert" hidden></div></form>`,
    '<button type="button" class="btn" data-modal-cancel>取消</button><button type="submit" form="redeem-form" class="btn btn--primary" id="redeem-ok">兑换</button>');
    const form = document.querySelector('#redeem-form');
    if (!form) return;
    const input = form.querySelector('#redeem-code'), what = form.querySelector('#redeem-what'), error = form.querySelector('#redeem-error'), ok = document.querySelector('#redeem-ok');
    const looks = createLatestRequest(), idem = newIdem();
    let found = '';
    const say = (text = '') => { error.textContent = text; error.hidden = !text; };
    const clear = () => { looks.abort(); found = ''; what.innerHTML = ''; say(); setBusy(ok, false); ok.textContent = '兑换'; };
    const show = v => v.kind === 'coupon' ? ticket(v.coupon, now()) : v.kind === 'gift' ? giftWhat(v.gift) : '';
    async function look() {
      const code = input.value.trim(), task = looks.next('look');
      if (!code) { say('请输入兑换码'); input.focus(); return; }
      setBusy(ok, true, '核对中…');
      try {
        const v = await api.redeemLook(code);
        if (!looks.isCurrent(task) || !form.isConnected) return;
        setBusy(ok, false);
        if (!(what.innerHTML = show(v))) { say('请刷新页面后再兑换'); return; }
        found = code;
        ok.textContent = '领取';
        ok.focus();
      } catch (err) {
        if (!looks.isCurrent(task) || !form.isConnected) return;
        setBusy(ok, false);
        say(err.message);
      }
    }
    input.oninput = clear;
    input.addEventListener('paste', () => setTimeout(look));
    if (given) look(); else input.focus();
    form.onsubmit = async (event) => {
      event.preventDefault();
      if (ok.disabled) return;
      say();
      if (!found) { look(); return; }
      let got;
      const send = async () => { got = await api.redeem(found, idem); };
      const done = () => {
        if (got.kind === 'coupon') { toast(`领到 ${price(got.coupon.amount)} 优惠券`, 'success'); if (view === 'shop') views.shop(); return; }
        toast(got.order.status === 'queued' ? '领取成功，已进入队列' : '领取成功，请在客户端点「一键上号」', 'success');
        go('orders');
        refresh();
      };
      const result = await modal.runPending(send, { message: '正在领取…', async verify(task) {
        try {
          await send();
          if (modal.isCurrent(task)) done();
          return { adopted: true, committed: true };
        } catch (err) { return { adopted: clearly(err), committed: false }; }
      } });
      if (result?.ok && got) done();
    };
  }

  // --- Topping up ---

  async function startTopup(form) {
    const button = form.querySelector('[type="submit"]'), error = $('#topup-error');
    if (button.disabled) return;
    const owner = session, drawn = draws;
    const amount = parseYuan($('#topup-amount').value);
    const bad = !(amount >= shop.topupMin && amount <= shop.topupMax);
    error.textContent = bad ? `请输入 ${yuan(shop.topupMin)} 至 ${yuan(shop.topupMax)}，最多两位小数` : '';
    error.hidden = !bad;
    if (bad) { $('#topup-amount').focus(); return; }
    // Open during the click, or the browser blocks it.
    let page = null;
    try { page = window.open('about:blank', '_blank'); } catch { /* the link below remains */ }
    setBusy(button, true, '正在创建…');
    if (retry?.amount !== amount) retry = { amount, idem: newIdem() };
    const opens = opener();
    try {
      const { topup, payUrl } = await createTopup(retry);
      if (owner !== session) { page?.close(); return; }
      opens.made(topup);
      if (page && !page.closed) page.location.replace(payUrl);
      if (form.isConnected && drawn === draws) {
        retry = null;
        requests.abort(); // an earlier wallet read predates this payment
        watch(topup);
      } else if (view === 'wallet') views.wallet(); // drawn again in the meantime
    } catch (err) {
      opens.failed(err);
      page?.close();
      if (!form.isConnected) return;
      error.textContent = err.message;
      error.hidden = false;
    } finally {
      if (form.isConnected) setBusy(button, false);
    }
  }

  /** A lost reply is asked for again. The number is the same, so is the payment:
   * otherwise the page would go on with an older one. */
  async function createTopup(body) {
    const owner = session;
    try { return await api.createTopup(body); } catch (err) {
      if (owner !== session || clearly(err)) throw err;
      return api.createTopup(body);
    }
  }

  const waiting = t => t.status === 'paid' ? `<div class="banner banner--info"><div class="banner__body">${esc(purchaseNote(t))}</div></div>` : `<div class="banner banner--info"><div class="banner__body">等待付款 ${yuan(t.amount)}，${t.purchase ? `${esc(purchaseNote(t))}，` : ''}${esc(fmtDateTime(t.expiresAt))} 前有效
      <div class="toolbar"><a class="btn btn--sm btn--primary" href="/pay/${esc(t.no)}" target="_blank" rel="noopener">打开付款页</a>
      <button type="button" class="btn btn--sm" data-check-topup="${esc(t.no)}">我已付款</button></div></div></div>`;

  function stopWatching() {
    clearTimeout(watching?.timer);
    clearTimeout(watching?.again);
    watching = null;
    returning = false;
  }

  function watch(t) {
    if (watching && watching.no !== t.no) stopWatching();
    const active = watching ??= { no: t.no };
    if (!$('#topup-status')) return;
    morph($('#topup-status'), waiting(t));
    if (active.timer) return;
    const poll = async () => {
      let latest;
      try { latest = await api.topup(t.no); } catch (err) { if (err.status === 401) return; }
      if (watching !== active || (latest && settle(latest))) return;
      if (latest?.status === 'expired') {
        stopWatching();
        if ($('#topup-status')) $('#topup-status').innerHTML = '<div class="banner banner--info"><div class="banner__body">这笔充值已超时。如果已经付款，仍会自动到账，请稍后刷新。</div></div>';
        return;
      }
      if (latest?.status === 'paid' && $('#topup-status')) morph($('#topup-status'), waiting(latest));
      active.timer = setTimeout(poll, document.hidden ? 15000 : 3000);
    };
    active.timer = setTimeout(poll, 3000);
  }

  // Coming back asks about the payment on screen, at most twice and not more
  // often than every ten seconds. The button always asks, an answer that is
  // still on its way may be older than the payment.
  const asked = new Map();
  const offered = () => watching && $('[data-check-topup]')?.dataset.checkTopup === watching.no;
  async function lookUp(last = false) {
    const active = watching;
    if (!offered() || asked.has(active.no) && now() - asked.get(active.no) < 10000) return;
    const t = await checkPayment(active);
    if (t?.status === 'pending' && !last && active === watching) {
      clearTimeout(active.again);
      active.again = setTimeout(() => { if (active === watching) lookUp(true); }, 10500);
    }
  }

  /** What the server says about the payment, unless that is settled or no longer watched. */
  async function checkPayment(active, manual = false) {
    clearTimeout(active.again);
    asked.set(active.no, now());
    let t;
    try {
      t = await api.checkTopup(active.no);
    } catch (err) {
      if (manual && active === watching && err.status !== 401) toast(err.message, 'error');
      return;
    }
    if (active !== watching || t.no !== active.no || settle(t)) return;
    if (manual) toast(t.status === 'paid' ? '付款已到账，正在下单' : '还没有查到付款，请稍候再试', '');
    return t;
  }

  const forget = no => { if (no === chosen.no) chosen.no = ''; if (no === before) before = ''; };

  /** read: the wallet on screen already knows, and need not be read again. */
  function settle(t, read = false) {
    if (t.status === 'refunding' || t.status === 'refunded') {
      stopWatching();
      forget(t.no);
      toast(`充值 ${yuan(t.amount)} ${topupNames[t.status][0]}`, '');
      if (view === 'wallet' && !read) views.wallet();
      return true;
    }
    if (t.status !== 'paid' || t.purchase?.status === 'waiting') return false;
    stopWatching();
    forget(t.no);
    if (t.purchase) {
      const placed = t.purchase.status === 'placed';
      toast(placed ? `付款成功，${purchaseNote(t)}` : purchaseNote(t), placed ? 'success' : 'error');
      const code = t.purchase.team; // 'new' if there is none after all
      if (code && code !== 'new') go('team', { code, paid: placed ? 0 : t.amount });
      else go(placed ? 'orders' : 'wallet');
      if (placed) refresh();
      return true;
    }
    toast(`充值 ${yuan(t.amount)} 已到账`, 'success');
    // Back to what the money was for. Paying still needs a click.
    if (wanted) resume(wanted);
    else if (view === 'wallet' && !read) views.wallet();
    return true;
  }

  root.addEventListener('submit', (event) => {
    event.preventDefault();
    if (root.inert) return;
    if (event.target.id === 'topup-form') startTopup(event.target);
    if (event.target.id === 'password-form') savePassword(event.target);
  });

  root.addEventListener('click', async (event) => {
    const btn = event.target.closest('button');
    if (!btn || root.inert) return;
    const d = btn.dataset;
    if (d.go) go(d.go);
    else if ('levels' in d) open('会员等级', levelTable(shop));
    else if ('coupons' in d) open('优惠券', couponList(shop.coupons, now()), '<button type="button" class="btn" data-modal-cancel>关闭</button>');
    else if ('redeem' in d) redeem();
    else if (d.gift) give(shop.products.find(p => p.id === d.gift));
    else if (d.editCard) editCard(gifts?.find(g => g.id === d.editCard));
    else if (d.team) go('team', { code: d.team });
    else if (d.teamNew) startTeam(shop.products.find(p => p.id === d.teamNew));
    else if (d.teamAgain) go('shop', { id: d.teamAgain, team: true });
    else if (d.teamAlone) go('shop', { id: d.teamAlone });
    else if ('teamJoin' in d) joinTeam();
    else if ('teamLeave' in d) leaveTeam(team);
    else if (d.teamShare) shareTeam(btn, known(d.teamShare));
    else if (d.returnGift) returnGift(gifts?.find(g => g.id === d.returnGift));
    else if (d.bills) { kind = d.bills; drawBills(); }
    else if ('reload' in d) views[view]();
    else if (d.buy) buy(shop.products.find(p => p.id === d.buy));
    // The bills show orders and money read apart. What a renewal costs is read together, in the shop.
    else if (d.renew && view === 'wallet') go('shop', { plan: orders.find(o => o.id === d.renew)?.plan, parent: d.renew });
    else if (d.renew) buy(shop.products.find(p => p.effect === 'exclusive_renew' && p.plan === orders.find(o => o.id === d.renew)?.plan), d.renew);
    else if (d.cancelOrder) cancelOrder(orders.find(o => o.id === d.cancelOrder));
    else if (d.help) requestHelp(orders.find(o => o.id === d.help));
    else if (d.copy) copyFrom(btn, d.copy);
    else if ('moreOrders' in d || d.moreEntries || d.checkTopup || 'endSessions' in d) {
      const at = view, drawn = draws, known = orders, owner = session; // the view may be drawn again meanwhile
      setBusy(btn, true, '载入中…');
      try {
        if ('moreOrders' in d) {
          const page = await api.orders({ before: orderNext });
          if (owner !== session || view !== at || !btn.isConnected || root.inert) return;
          if (draws !== drawn || orders !== known) { views[view](); return; }
          orders = orders.concat(page.orders); orderNext = page.next;
          drawBills();
        } else if (d.moreEntries) {
          const page = await api.wallet({ before: d.moreEntries });
          if (owner !== session || view !== at || !btn.isConnected) return;
          if (draws !== drawn) { views[view](); return; }
          bills.entries = bills.entries.concat(page.entries);
          bills.more = page.entries.length === 50 ? page.entries.at(-1).id : 0;
          drawBills();
        } else if (d.checkTopup) {
          if (watching?.no === d.checkTopup) await checkPayment(watching, true);
        } else {
          await api.endOtherSessions(false);
          if (owner !== session) return;
          toast('其他网页已退出', 'success');
          if (view === at) views.security();
        }
      } catch (err) {
        if (owner === session && err.status !== 401) toast(err.message, 'error');
      } finally {
        if (btn.isConnected) setBusy(btn, false);
      }
    }
  });

  return {
    show(name, purchase) {
      // Orders are a part of the bills. Whoever comes from a purchase gets there
      // anew, also from the bills themselves: nothing old can be paid meanwhile.
      const enters = name === 'orders' || view !== name || !!purchase?.short || !!purchase?.paid || name === 'team' && !!purchase;
      if (name === 'orders') name = 'wallet';
      if (enters) { stopWatching(); delete root.dataset.view; }
      if (purchase || enters) request = name === 'shop' || name === 'team' ? purchase : null;
      if (name === 'team' && purchase) {
        if (purchase.code !== teamCode) team = shownTeam = null;
        teamCode = purchase.code; teamPaid = purchase.paid || 0;
      }
      if (name === 'shop' || name === 'team') wanted = null;
      else if (purchase?.short) wanted = purchase;
      aim = name === 'wallet' && !!(purchase?.short || purchase?.topup);
      view = name;
      if (name !== 'wallet') orderReads.abort();
      views[name]();
    },
    hide() { clearInterval(ticking); polls.abort(); remember(false); request = null; view = ''; stopWatching(); requests.abort(); orderReads.abort(); root.replaceChildren(); delete root.dataset.view; },
    /** The page is looked at again. */
    back() {
      if (offered()) lookUp();
      else if (view === 'wallet') returning = true;
    },
    /** Opens the renewal of this order. Paying still needs a click. */
    renew(order) { go('shop', { plan: order.plan, parent: order.id }); },
    redeem,
    reset() { session++; latest = ++requested; asked.clear(); this.hide(); wanted = retry = null; chosen.no = before = ''; aim = false; orderNext = 0; bills = null; kind = 'all'; seen.clear(); giftDrafts.clear(); shop = undefined; orders = []; gifts = []; team = shownTeam = null; teamCode = ''; teamPaid = 0; mine = []; },
    /** Reports a problem with an order from another page. */
    help(order) { requestHelp(order, refresh); },
    /** The shop and every order that has an account, or nothing when it cannot be read. */
    async market(task) {
      try {
        const [data, ...lists] = await Promise.all([api.shop(task), ordersWith('active', task), ordersWith('aftersale', task)]);
        return Array.isArray(data.products) ? { shop: data, orders: lists.flat().filter(forCard) } : null;
      } catch { return null; }
    },
  };
}
