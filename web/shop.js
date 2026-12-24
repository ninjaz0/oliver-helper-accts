// The customer's shop: products, orders, balance, invitations and security.
// Amounts are whole cents everywhere, prices always come from the server.
import { api, createLatestRequest } from './api.js';
import { copyFrom, esc, fmtDateTime, labelled, setBusy } from './format.js';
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
  return p.allowQueue ? [p.waiting ? `暂时无货 · ${p.waiting} 人排队` : '暂时无货 · 可排队', true] : ['暂时无货', false];
}

const price = cents => yuan(cents).replace(/\.00$/, '');
/** What the page itself knows about a product. The rest is up to its description. */
const facts = p => [['有效期', p.days ? `${p.days} 天` : '—'], ['交付', p.effect === 'manual' ? '管理员处理' : p.stock > 0 ? '立即交付' : p.allowQueue ? p.waiting ? `排队，前面 ${p.waiting} 人` : '排队，补货后交付' : '暂时无货']];
/** A line like "代码审查：不限" belongs into the comparison, other lines are text. */
export function describe(text = '', compareRows = true) {
  const lines = String(text || '').split('\n').map(line => line.trim()).filter(Boolean), rows = [], rest = [];
  for (const line of lines) {
    const m = /^([^：:]{1,12})[：:](?!\/\/)\s*(\S.{0,39})$/.exec(line);
    if (compareRows && m) rows.push([m[1].trim(), m[2].trim()]); else rest.push(line);
  }
  return { rows, line: rest[0] || '', more: rest.slice(1).join('\n') };
}

export function productCard(p, shop, orders, compared = false) {
  const [stock, can] = availability(p, orders), big = p.effect === 'exclusive', text = describe(p.description, compared);
  return `<article class="product${p.plan === 'pro' ? ' product--pro' : ''}${big ? '' : ' product--small'}" data-key="${esc(p.id)}">
    <div class="product__top"><span class="product__line">${esc(text.line)}</span>
      ${big ? `<span class="product__stock"><span class="dot ${p.stock > 0 ? 'dot--online' : 'dot--offline'}"></span>${p.stock > 0 ? '有货' : '暂时无货'}</span>` : ''}</div>
    <h2 class="product__name">${esc(big && plans[p.plan] || p.name)}</h2>
    ${text.more ? `<p class="product__text">${esc(text.more)}</p>` : ''}
    <div class="product__foot"><div>${p.special ? '<div class="product__special">老用户价</div>' : ''}<div class="product__give">${esc(big ? facts(p)[1][1] : stock.replace(' · ', '，'))}${p.maxPerUser ? `，每人限购 ${p.maxPerUser} 件` : ''}</div>
      <div class="product__price"><strong class="num">${price(p.price)}</strong>${p.days ? `<span>${p.days} 天</span>` : ''}</div></div>
      <button type="button" class="btn btn--lg${p.stock > 0 || !big ? ' btn--primary' : ''}" data-buy="${esc(p.id)}" ${can && !shop.paused ? '' : 'disabled'}>${p.effect === 'exclusive_renew' ? '续费' : big && !p.stock && p.allowQueue ? '付款排队' : '购买'}</button></div></article>`;
}

/** Two products or more side by side, only with what is really known. */
export function compare(products) {
  if (products.length < 2) return '';
  const all = products.map(p => new Map([...describe(p.description).rows, ...facts(p)])), names = [...new Set(all.flatMap(m => [...m.keys()]))];
  return `<section class="compare" data-key="compare"><h2 class="panel__title">差在哪</h2><div class="table-wrap"><table><thead><tr><th><span class="sr-only">项目</span></th>${products.map(p => `<th scope="col">${esc(plans[p.plan] || p.name)}</th>`).join('')}</tr></thead>
    <tbody>${names.map(n => `<tr data-key="${esc(n)}"><th scope="row">${esc(n)}</th>${all.map(m => `<td>${esc(m.get(n) || '—')}</td>`).join('')}</tr>`).join('')}</tbody></table></div></section>`;
}

const day = iso => { const d = new Date(iso); return Number.isNaN(d.getTime()) ? '' : `${d.getMonth() + 1} 月 ${d.getDate()} 日`; };
const month = iso => { const d = new Date(iso); return { key: `${d.getFullYear()}-${d.getMonth()}`, name: `${d.getFullYear() === new Date().getFullYear() ? '' : d.getFullYear() + ' 年 '}${d.getMonth() + 1} 月` }; };

/** What an order is about now, and how urgent that is. */
export function orderNote(o, now = Date.now()) {
  const [label] = orderStatus(o);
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
  const about = [esc(o.cardEmail || ''), refunded && `已退 ${yuan(refunded)}`, o.helpReply && `管理员回复：${esc(o.helpReply)}`].filter(Boolean).join('<br>');
  const cancel = o.status === 'queued' ? `<button type="button" class="btn btn--sm" data-cancel-order="${esc(o.id)}">取消并退款</button>` : '';
  const renew = canRenew ? `<button type="button" class="btn btn--sm${tone && !o.help ? ' btn--primary' : ''}" data-renew="${esc(o.id)}">续费</button>` : '';
  const times = [`${fmtDateTime(o.paidAt)} 付款`, o.startedAt && `${fmtDateTime(o.startedAt)} 开始`, o.endsAt && `${fmtDateTime(o.endsAt)} 到期`, o.renewsAt && `${fmtDateTime(o.renewsAt)} 换新账号`].filter(Boolean);
  return billRow({ key: o.id, at: o.paidAt, name: o.name, about, note, tone, amount: -(o.cash + o.bonus), action: cancel || renew, head: times.map(esc).join('<br>'),
    more: (forCard(o) && !o.help && (o.status === 'active' || o.status === 'aftersale') ? menuItem(`data-help="${esc(o.id)}"`, '申请售后', { icon: 'i-help' }) : '') + menuItem(`data-copy="${esc(o.id)}"`, '复制订单号', { icon: 'i-copy' }) });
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
  if (p.status === 'placed') return `已购买「${p.name}」`;
  if (p.status === 'failed') return `未能购买「${p.name}」：${p.reason}。款项在充值余额中`;
  return t.status === 'paid' ? `正在购买「${p.name}」` : `用于购买「${p.name}」`;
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
 * modal its controller. refresh reloads the account snapshot.
 */
export function createShop({ root, open, modal, toast, refresh, now = Date.now, go, onMoney = () => {} }) {
  const requests = createLatestRequest();
  let view = '', shop, orders = [], orderNext = 0, bills = null, kind = 'all', afterTopup, watching, returning, draws = 0, session = 0;
  let newest, turns = 0; // the payment asked for last, and when: { t, turn }
  const seen = new Map(); // what each view showed last, until the session ends
  const $ = sel => root.querySelector(sel);
  const panel = (title, body, extra = '') => `<section class="panel" data-key="${title}"><div class="panel__head"><h2 class="panel__title">${title}</h2>${extra}</div>${body}</section>`;
  const page = (title, body, extra = '') => `<div class="wrap page"><div class="page__head"><h1>${title}</h1>${extra}</div>${body}</div>`;

  function paint(html) {
    draws++;
    // A cached button must look up its own order and cursor, even if a
    // different tab has loaded another subset of orders in the meantime.
    seen.set(view, { html, shop, orders, orderNext, bills });
    if (root.dataset.view === view) morph(root, html);
    else { root.dataset.view = view; root.innerHTML = html; }
  }

  // A view that was open before shows what it showed then and is brought up to
  // date in place. Prices and balances are checked by the server on every order.
  async function load(name, read, draw) {
    const task = requests.next(name);
    // A direct payment may be the first visit, before any wallet is cached.
    const offer = () => name === 'wallet' && watching && newest?.t.no === watching.no
      ? paymentSlot(newest.t) : '';
    if (root.dataset.view !== name) {
      const cached = seen.get(name);
      if (cached) {
        ({ shop, orders, orderNext, bills } = cached);
        root.dataset.view = name;
      } else delete root.dataset.view;
      root.innerHTML = cached?.html || offer() + '<section class="wrap empty is-late" role="status">载入中…</section>';
      if (name === 'wallet' && cached && !watching && bills.open) watch(bills.open);
    }
    try {
      const data = await read(task);
      if (requests.isCurrent(task)) draw(data);
    } catch (err) {
      if (!requests.isCurrent(task) || err.status === 401) return;
      if (root.dataset.view === name) { toast(err.message, 'error'); return; }
      root.innerHTML = offer() + `<section class="wrap empty" role="alert"><p>${esc(err.message)}</p><button type="button" class="btn" data-reload>重试</button></section>`;
    }
  }

  const paused = () => shop.unavailable
    ? `<section class="wrap empty" role="alert"><p>${esc(shop.unavailable.message)}</p><button type="button" class="btn" data-reload>重试</button></section>`
    : shop.paused ? '<div class="wrap"><div class="banner banner--info" role="status">商店维护中，暂时不能下单和充值，已有服务不受影响。</div></div>' : '';

  // The account that ends first, and one press to go on with it.
  function renewLine(products) {
    const list = renewable(orders).filter(o => products.some(p => p.plan === o.plan));
    if (!list.length) return '';
    const o = list[0], product = products.find(p => p.plan === o.plan), days = Math.floor((Date.parse(o.endsAt) - now()) / 86400000);
    const other = list.find(x => x.plan !== o.plan) || list[1];
    return `<div class="renew-line" data-key="renew"><strong>${esc(o.cardEmail || o.name)}</strong><span class="${days < 3 ? 'is-warn' : 'row-note'}">${days >= 1 ? `还剩 ${days} 天` : '今天到期'}</span>
      <button type="button" class="btn ${days < 3 ? 'btn--primary' : ''}" data-renew="${esc(o.id)}" ${shop.paused ? 'disabled' : ''}>续费 ${price(product.price)}</button>
      ${other ? `<button type="button" class="link-btn" data-renew="${esc(other.id)}" ${shop.paused ? 'disabled' : ''}><span>续费其他账号</span><svg class="icon" aria-hidden="true"><use href="#i-chevron"></use></svg></button>` : ''}</div>`;
  }

  const views = {
    shop: wanted => load('shop', task => Promise.all([api.shop(task), ordersWith('active', task)]), ([data, list]) => {
      shop = data; orders = list;
      onMoney(shop.wallet);
      const own = shop.products.filter(p => p.effect === 'exclusive');
      const renewals = shop.products.filter(p => p.effect === 'exclusive_renew' && availability(p, orders)[1]);
      // The shortcuts cover the first product of each plan. Keep alternate offers for sale.
      const other = shop.products.filter(p => p.effect === 'manual' ||
        (renewals.includes(p) && p !== renewals.find(r => r.plan === p.plan)));
      paint(paused() + `<div class="wrap page page--shop"><h1 class="sr-only">商店</h1>${renewLine(renewals)}${own.length || other.length || renewals.length ? `${own.length ? `<div class="products${own.length % 2 ? ' products--odd' : ''}">${own.map(p => productCard(p, shop, orders, own.length > 1)).join('')}</div>` : ''}
        ${other.length ? `<div class="products products--small">${other.map(p => productCard(p, shop, orders)).join('')}</div>` : ''}${compare(own)}`
        : '<div class="empty"><div class="empty__title">暂无上架商品</div></div>'}</div>`);
      // Only this read may open the requested purchase. A later refresh or
      // another purchase on the cached page supersedes it.
      if (!wanted || shop.paused || modal?.instanceId) return;
      const { id, plan, parent } = wanted;
      const product = shop.products.find(p => id ? p.id === id : p.effect === 'exclusive_renew' && p.plan === plan);
      if (parent && (product?.effect !== 'exclusive_renew' || !renewable(orders, product.plan).some(o => o.id === parent))) {
        go('orders');
        return;
      }
      buy(product, parent);
    }),
    wallet: wanted => load('wallet', async task => {
      // Start together, but a slow order history must not hold up a payment.
      const history = {};
      history.read = api.orders({ limit: 100 }, task).then(list => { history.list = list; },
        err => { if (err.status !== 401) history.list = null; });
      const [w, data] = await Promise.all([api.wallet({}, task), api.shop(task).catch(err => {
        if (err.status === 401) throw err;
        // Keep an existing draft, but wait for current limits before accepting it.
        return { ...seen.get('wallet')?.shop, products: [], unavailable: err };
      })]);
      return { w, data, history, task };
    }, ({ w, data, history, task }) => {
      shop = { ...data, wallet: w.wallet };
      if (!seen.has('wallet')) { orders = []; orderNext = 0; }
      bills = { topups: w.topups, entries: w.entries, more: w.entries.length === 50 ? w.entries.at(-1).id : 0 };
      const applyOrders = () => {
        const { list } = history;
        bills.partial = list === null;
        bills.loading = list === undefined ? task : null;
        if (list) { orders = list.orders || []; orderNext = list.next || 0; }
      };
      applyOrders();
      if (bills.loading) history.read.then(() => {
        if (!requests.isCurrent(task)) return;
        applyOrders();
        drawBills();
      });
      onMoney(w.wallet);
      // The list holds the latest few, and may have been read before the payment was made.
      const current = w.topups.find(t => t.no === watching?.no) || (watching && newest?.t.no === watching.no ? newest.t : undefined);
      const pending = t => t.status === 'pending' && Date.parse(t.expiresAt) > now();
      const open = current && (pending(current) || current.purchase?.status === 'waiting' && current.status === 'paid')
        ? current : w.topups.find(pending);
      if (current && current.no === newest?.t.no) {
        if (open === current) newest.t = current;
        else newest = null;
      }
      bills.wallet = w.wallet;
      bills.open = open;
      drawBills();
      // Settlement can start another read. Keep this complete snapshot if it fails.
      if (current && settle(current)) return;
      if (wanted?.short && $('#topup-amount') && !$('#topup-amount').value) $('#topup-amount').value = (Math.max(wanted.short, data.topupMin) / 100).toFixed(2);
      if (wanted?.short || wanted?.topup) $('#topup-amount')?.focus();
      if (open) watch(open);
      else stopWatching();
      if (returning) { returning = false; lookUp(); }
    }),
    invite: () => load('invite', task => api.invite(task), (v) => {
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

  // ---------- orders and money on one page ----------

  const kinds = [['all', '全部'], ['orders', '订单'], ['topups', '充值'], ['rebates', '返利']];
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

  const paymentSlot = t => `<div class="wrap" id="topup-status" aria-live="polite">${t ? waiting(t) : ''}</div>`;
  function drawBills() {
    const w = bills.wallet, { topups, entries, more } = bills;
    const rows = { all: () => entries.map(entryRow), orders: () => orders.map(orderRow), topups: () => topups.map(topupRow), rebates: () => entries.filter(e => e.kind.startsWith('rebate')).map(entryRow) }[kind]();
    const rest = kind === 'orders' ? !!orderNext : kind === 'topups' ? false : !!more;
    const next = !rest ? '' : `<div class="shop-more"><button type="button" class="btn" ${kind === 'orders' ? 'data-more-orders' : `data-more-entries="${more}"`}>更早的记录</button></div>`;
    paint(`<div class="band" data-key="money"><div class="wrap lead lead--money"><div><div class="lead__label">余额</div><h1 class="lead__sum num">${yuan(w.cash + w.bonus)}</h1>${w.bonus ? `<div class="lead__note">其中返利 ${yuan(w.bonus)}</div>` : ''}</div>
        ${shop.canTopup ? `<form class="topup" id="topup-form" novalidate><div class="field"><label class="field__label" for="topup-amount">充值金额（元）</label>
          <input class="input num" id="topup-amount" inputmode="decimal" autocomplete="off" placeholder="${plainRange(shop)}" ${shop.paused || shop.unavailable ? 'disabled' : ''}></div>
          <button type="submit" class="btn btn--primary btn--lg" ${shop.paused || shop.unavailable ? 'disabled' : ''}>支付宝充值</button><div class="form-error" id="topup-error" role="alert" hidden></div><p class="topup__note">余额不能提现</p></form>`
          : shop.unavailable ? '' : '<p class="lead__note">在线充值还没开通，请联系管理员加款</p>'}</div>
        ${paymentSlot(bills.open)}</div>
      ${paused()}<div class="wrap home home--bills"><div class="segmented" id="bill-kinds" role="group" aria-label="记录种类" data-key="kinds">${kinds.map(([id, name]) => `<button type="button" class="segmented__item${id === kind ? ' is-active' : ''}" aria-pressed="${id === kind}" data-key="${id}" data-bills="${id}">${name}</button>`).join('')}</div>
      ${bills.partial ? '<div class="banner banner--warn" role="alert" data-key="partial"><div class="banner__body">订单暂时读不到<button type="button" class="btn btn--sm" data-reload>重试</button></div></div>' : ''}<div id="bill-list" data-key="list">${rows.length ? byMonth(rows, !rest) : kind === 'orders' && bills.loading ? '<div class="empty is-late" role="status">载入中…</div>' : `<div class="empty"><div class="empty__title">${{ orders: '还没有订单', topups: '还没有充值', rebates: '还没有返利' }[kind] || '还没有记录'}</div>${kind === 'orders' || kind === 'all' ? '<button type="button" class="btn" data-go="shop">去商店</button>' : ''}</div>`}${next}</div></div>`);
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

  function buy(p, parent = '') {
    if (shop.paused) return;
    if (!p) { toast('商品已下架', 'error'); return; }
    if (p.effect === 'exclusive' && !availability(p)[1]) return;
    const choices = p.effect === 'exclusive_renew' ? renewable(orders, p.plan) : [];
    if (p.effect === 'exclusive_renew' && !choices.length) { toast('没有可续费的订单', 'error'); return; }
    const have = shop.wallet.cash + shop.wallet.bonus, short = p.price - have;
    const pay = directPay(p.price, shop);
    const waits = p.effect === 'exclusive' && !p.stock;
    const trigger = $(`[data-buy="${CSS.escape(p.id)}"]`) || undefined;
    open(p.effect === 'exclusive_renew' ? '续费' : waits ? '付款排队' : '确认购买', `<form class="form-stack" id="buy-form">
      <div class="shop-what"><strong>${esc(p.name)}</strong>${p.days ? `<span>${p.days} 天</span>` : ''}</div>
      ${choices.length ? `<div class="field"><label class="field__label" for="buy-parent">续费的账号</label><select class="select" id="buy-parent">${choices.map(o =>
        `<option value="${esc(o.id)}" ${o.id === parent ? 'selected' : ''}>${esc(o.cardEmail || o.name)} · ${esc(fmtDateTime(o.endsAt))} 到期</option>`).join('')}</select></div>` : ''}
      <dl class="shop-sum">${waits ? `<div><dt>排队</dt><dd>${p.waiting ? `前面 ${p.waiting} 人` : '下一个'}</dd></div>` : ''}<div><dt>价格</dt><dd class="num">${yuan(p.price)}</dd></div><div><dt>账户余额</dt><dd class="num">${yuan(have)}</dd></div>
        <div><dt>${pay ? '支付宝支付' : short > 0 ? '还差' : '付款后余额'}</dt><dd class="num">${yuan(pay || Math.abs(short))}</dd></div>${pay > short && short > 0 ? `<div><dt>多付的进余额</dt><dd class="num">${yuan(pay - short)}</dd></div>` : ''}</dl></form>`,
    `<button type="button" class="btn" data-modal-cancel>取消</button>${short > 0
      ? `<button type="${pay ? 'button' : 'submit'}" ${pay ? 'id="buy-topup"' : 'form="buy-form"'} class="btn ${pay ? '' : 'btn--primary'}">${shop.canTopup ? '去充值' : '余额不足'}</button>${pay ? `<button type="submit" form="buy-form" class="btn btn--primary">${waits ? '付款排队' : '支付宝支付'} ${yuan(pay)}</button>` : ''}`
      : `<button type="submit" form="buy-form" class="btn btn--primary">${waits ? '付款排队' : '付款'} ${yuan(p.price)}</button>`}`, trigger);
    const form = document.querySelector('#buy-form');
    if (!form) return;
    const body = { productId: p.id, parentId: '', price: p.price, idem: newIdem() };
    const chosen = () => document.querySelector('#buy-parent')?.value || '';
    const topUpFirst = () => {
      if (!shop.canTopup) { toast('余额不足，请联系管理员加款', 'error'); return; }
      const purchase = { id: p.id, parent: chosen(), short };
      modal.close();
      go('wallet', purchase);
    };
    if (pay) document.querySelector('#buy-topup').onclick = topUpFirst;
    form.onsubmit = async (event) => {
      event.preventDefault();
      const parentId = chosen();
      if (pay) { await payDirectly({ amount: pay, idem: body.idem, buy: { productId: p.id, parentId, price: p.price } }); return; }
      if (short > 0) { topUpFirst(); return; }
      let placed;
      // Sending the same number again returns the order that exists, so a lost
      // reply can be settled without paying twice.
      const send = async () => { placed = await api.placeOrder({ ...body, parentId }); };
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
        } catch (err) {
          return { adopted: err.status >= 400 && err.status < 500 && err.status !== 408, committed: false };
        }
      } });
      if (result?.ok && placed) complete();
      else if (['price_changed', 'insufficient_balance', 'sold_out', 'renewal_exists', 'not_renewable'].includes(result?.error?.code)) {
        toast(result.error.message, 'error');
        modal.close();
        views[view]();
      }
    };
  }

  /** Pays for one product. The server orders it once the money has arrived. */
  async function payDirectly(body) {
    const turn = ++turns, owner = session;
    // Open during the click, or the browser blocks it.
    let page = null, made;
    try { page = window.open('about:blank', '_blank'); } catch { /* the wallet shows a link */ }
    const send = async () => { made = await api.createTopup(body); if (owner === session) prefer(made.topup, turn); };
    const result = await modal.runPending(send, { message: '正在打开支付宝…', async verify(task) {
      try {
        await send();
        if (modal.isCurrent(task)) go('wallet', { payment: made.topup });
        return { adopted: true, committed: true };
      } catch (err) {
        return { adopted: err.status >= 400 && err.status < 500 && err.status !== 408, committed: false };
      }
    } });
    if (result?.ok && made) {
      if (page && !page.closed) page.location.replace(made.payUrl);
      go('wallet', { payment: made.topup });
      return;
    }
    page?.close();
    if (['price_changed', 'amount_changed', 'balance_enough', 'sold_out', 'renewal_exists', 'not_renewable'].includes(result?.error?.code)) {
      toast(result.error.message, 'error');
      modal.close();
      views[view]();
    }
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
    open('取消订单', `<form id="cancel-form"><p>取消「${esc(o.name)}」，${yuan(o.cash + o.bonus)} 按原来的余额类型全额退回。</p></form>`,
      '<button type="button" class="btn" data-modal-cancel>返回</button><button type="submit" form="cancel-form" class="btn btn--danger">取消订单</button>');
    const form = document.querySelector('#cancel-form');
    if (form) form.onsubmit = async (event) => {
      event.preventDefault();
      const result = await modal.runPending(() => api.cancelOrder(o.id), { verify: async () => {
        const list = await api.orders({ limit: 100 });
        const latest = list.orders.find(x => x.id === o.id);
        return { adopted: !!latest, committed: latest?.status === 'cancelled' };
      } });
      if (result?.ok) toast('订单已取消，金额已退回', 'success');
      if (result?.ok || result?.error?.status === 409) views[view]();
    };
  }

  // --- Topping up ---

  // morph reconciles markup, so the retry key lives with the form object.
  const retries = new WeakMap();
  async function startTopup(form) {
    const button = form.querySelector('[type="submit"]'), error = $('#topup-error');
    if (button.disabled) return;
    const owner = session;
    const amount = parseYuan($('#topup-amount').value);
    const bad = !(amount >= shop.topupMin && amount <= shop.topupMax);
    error.textContent = bad ? `请输入 ${yuan(shop.topupMin)} 至 ${yuan(shop.topupMax)}，最多两位小数` : '';
    error.hidden = !bad;
    if (bad) { $('#topup-amount').focus(); return; }
    const turn = ++turns;
    // Open during the click, or the browser blocks it.
    let page = null;
    try { page = window.open('about:blank', '_blank'); } catch { /* the link below remains */ }
    setBusy(button, true, '正在创建…');
    if (retries.get(form)?.amount !== amount) retries.set(form, { amount, idem: newIdem() });
    try {
      const { topup, payUrl } = await api.createTopup(retries.get(form));
      if (owner !== session) { page?.close(); return; }
      retries.delete(form);
      if (page && !page.closed) page.location.replace(payUrl);
      if (prefer(topup, turn) && view === 'wallet') {
        if (form.isConnected) {
          if (!requests.isCurrent(bills.loading)) requests.abort(); // an earlier wallet read predates this payment
          if (afterTopup) afterTopup.no = topup.no;
        }
        watch(topup);
      }
    } catch (err) {
      page?.close();
      if (!form.isConnected) return;
      error.textContent = err.message;
      error.hidden = false;
    } finally {
      if (form.isConnected) setBusy(button, false);
    }
  }

  const waiting = t => t.status === 'paid' ? `<p role="status">${esc(purchaseNote(t))}</p>` : `<div class="banner banner--info"><div class="banner__body">等待付款 ${yuan(t.amount)}，${t.purchase ? `用于购买「${esc(t.purchase.name)}」，` : ''}${esc(fmtDateTime(t.expiresAt))} 前有效
      <div class="toolbar"><a class="btn btn--sm btn--primary" href="/pay/${esc(t.no)}" target="_blank" rel="noopener">打开付款页</a>
      <button type="button" class="btn btn--sm" data-check-topup="${esc(t.no)}">我已付款</button></div></div></div>`;

  // The wallet offers the payment asked for last. Replies can arrive in another
  // order, and the server may answer with one it made earlier.
  function prefer(t, turn) {
    if (newest && turn < newest.turn) return false;
    newest = { t, turn };
    return true;
  }

  function stopWatching() {
    clearTimeout(watching?.timer);
    clearTimeout(watching?.again);
    watching = null;
    returning = false;
  }

  function expire(t) {
    stopWatching();
    if (newest?.t.no === t.no) newest = null;
    if (bills) bills.open = null;
    seen.delete('wallet');
    const slot = $('#topup-status');
    if (slot) slot.innerHTML = '<div class="banner banner--info"><div class="banner__body">这笔充值已超时。如果已经付款，仍会自动到账，请稍后刷新。</div></div>';
  }

  function watch(t) {
    if (t.status === 'pending' && Date.parse(t.expiresAt) <= now()) { expire(t); return; }
    if (watching && watching.no !== t.no) stopWatching();
    const active = watching ??= { no: t.no };
    if (newest?.t.no === t.no) newest.t = t;
    if (bills) bills.open = t;
    const slot = $('#topup-status');
    if (!slot) return;
    morph(slot, waiting(t));
    if (active.timer) return;
    const poll = async () => {
      let latest;
      try { latest = await api.topup(t.no); } catch (err) { if (err.status === 401) return; }
      if (watching !== active || (latest && settle(latest))) return;
      if (latest?.status === 'expired') { expire(latest); return; }
      if (latest?.status === 'paid') watch(latest); // the order is still being placed
      active.timer = setTimeout(poll, document.hidden ? 15000 : 3000);
    };
    active.timer = setTimeout(poll, 3000);
  }

  // The button and both return events share one check per payment. A new
  // visit has its own timers even if the same payment is still pending.
  const asked = new Map();
  async function lookUp(manual = false, last = false) {
    const active = watching;
    if (!active) return;
    if (active.checking) {
      if (manual) active.manual = true;
      return active.checking;
    }
    const { no } = active;
    if (asked.has(no) && now() - asked.get(no) < 10000) {
      if (manual) toast('还没有查到付款，请稍候再试', '');
      return;
    }
    clearTimeout(active.again);
    asked.set(no, now());
    active.manual = manual;
    active.checking = checkPayment(active, !manual && !last);
    try { await active.checking; } finally { active.checking = null; }
  }

  async function checkPayment(active, repeat) {
    let t;
    try {
      t = await api.checkTopup(active.no);
    } catch (err) {
      if (active.manual && active === watching && err.status !== 401) toast(err.message, 'error');
      return;
    }
    if (active !== watching || t.no !== active.no || settle(t)) return;
    if (t.status === 'expired') { expire(t); return; }
    if (t.status === 'paid') watch(t);
    if (active.manual) toast(t.status === 'paid' ? '付款已到账，正在下单' : '还没有查到付款，请稍候再试', '');
    if (repeat && t.status === 'pending') {
      active.again = setTimeout(() => { if (active === watching) lookUp(false, true); }, 10500);
    }
  }

  function settle(t) {
    if (t.status !== 'paid' || t.purchase?.status === 'waiting') return false;
    stopWatching();
    if (newest?.t.no === t.no) newest = null;
    if (bills) bills.open = null;
    seen.delete('wallet');
    if ($('#topup-status')) morph($('#topup-status'), ''); // the next read may fail
    if (t.purchase) {
      const placed = t.purchase.status === 'placed';
      toast(placed ? `付款成功，${purchaseNote(t)}` : purchaseNote(t), placed ? 'success' : 'error');
      go(placed ? 'orders' : 'wallet');
      if (placed) refresh();
      return true;
    }
    toast(`充值 ${yuan(t.amount)} 已到账`, 'success');
    // Back to what the money was for. Paying still needs a click.
    if (afterTopup?.no === t.no) go('shop', afterTopup);
    else if (view === 'wallet') views.wallet();
    return true;
  }

  root.addEventListener('submit', (event) => {
    event.preventDefault();
    if (event.target.id === 'topup-form') startTopup(event.target);
    if (event.target.id === 'password-form') savePassword(event.target);
  });

  root.addEventListener('click', async (event) => {
    const btn = event.target.closest('button');
    if (!btn) return;
    const d = btn.dataset;
    if (d.go) go(d.go);
    else if (d.bills) { kind = d.bills; drawBills(); }
    else if ('reload' in d) views[view]();
    else if (d.buy) buy(shop.products.find(p => p.id === d.buy));
    else if (d.renew) buy(shop.products.find(p => p.effect === 'exclusive_renew' && p.plan === orders.find(o => o.id === d.renew)?.plan), d.renew);
    else if (d.cancelOrder) cancelOrder(orders.find(o => o.id === d.cancelOrder));
    else if (d.help) requestHelp(orders.find(o => o.id === d.help));
    else if (d.copy) copyFrom(btn, d.copy);
    else if ('moreOrders' in d || d.moreEntries || d.checkTopup || 'endSessions' in d) {
      const at = view, drawn = draws, owner = session; // the view may be drawn again meanwhile
      setBusy(btn, true, '载入中…');
      try {
        if ('moreOrders' in d) {
          const page = await api.orders({ before: orderNext });
          if (owner !== session || view !== at || !btn.isConnected) return;
          if (draws !== drawn) { views[view](); return; }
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
          if (watching?.no === d.checkTopup) await lookUp(true);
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
      // Orders are a part of the bills. Who asks for them has finished with a payment.
      if (name === 'orders') { name = 'wallet'; purchase = null; afterTopup = null; }
      // A cached top-up form can be submitted before the wallet read returns.
      if (name !== 'wallet' || purchase) afterTopup = name === 'wallet' && purchase?.short ? { ...purchase } : null;
      if (purchase?.payment) prefer(purchase.payment, turns);
      const enters = view !== name || purchase?.payment;
      if (enters) stopWatching();
      const mine = enters && name === 'wallet' && newest && (newest.t.status === 'paid' || Date.parse(newest.t.expiresAt) > now()) ? newest.t : null;
      if (mine) watching = { no: mine.no };
      view = name;
      views[name](purchase);
      // The remembered page may offer another payment, and stays if the read fails.
      if (mine) watch(mine);
    },
    hide() { afterTopup = null; view = ''; stopWatching(); requests.abort(); root.replaceChildren(); delete root.dataset.view; },
    /** The page is looked at again. */
    back() {
      if (watching) lookUp();
      else if (view === 'wallet') returning = true;
    },
    /** Opens the renewal of this order. Paying still needs a click. */
    renew(order) { go('shop', { plan: order.plan, parent: order.id }); },
    reset() { session++; newest = null; asked.clear(); this.hide(); orderNext = 0; bills = null; kind = 'all'; seen.clear(); shop = undefined; orders = []; },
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
