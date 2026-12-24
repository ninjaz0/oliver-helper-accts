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

export function productCard(p, shop, orders, compared = false) {
  const [stock, can] = availability(p, orders), big = p.effect === 'exclusive', text = describe(p.description, compared);
  return `<article class="product${p.plan === 'pro' ? ' product--pro' : ''}${big ? '' : ' product--small'}" data-key="${esc(p.id)}">
    <div class="product__top"><span class="product__line">${esc(text.line)}</span>
      ${big && (p.stock > 0 || !p.allowQueue) ? `<span class="product__stock"><span class="dot ${p.stock > 0 ? 'dot--online' : 'dot--offline'}"></span>${p.stock > 0 ? '有货' : '暂时无货'}</span>` : ''}</div>
    <h2 class="product__name">${esc(big && plans[p.plan] || p.name)}</h2>
    ${text.more ? `<p class="product__text">${esc(text.more)}</p>` : ''}
    <div class="product__foot"><div>${p.special ? '<div class="product__special">老用户价</div>' : ''}<div class="product__give">${esc(big ? facts(p)[1][1] : stock.replace(' · ', '，'))}${p.maxPerUser ? `，每人限购 ${p.maxPerUser} 件` : ''}</div>
      <div class="product__price"><strong class="num">${price(p.price)}</strong>${p.days ? `<span>${p.days} 天</span>` : ''}</div></div>
      <button type="button" class="btn btn--lg btn--primary" data-buy="${esc(p.id)}" ${can && !shop.paused ? '' : 'disabled'}>${p.effect === 'exclusive_renew' ? '续费' : '购买'}</button></div></article>`;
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
  const about = [esc(o.cardEmail || ''), refunded && `已退回余额 ${yuan(refunded)}`, o.helpReply && `管理员回复：${esc(o.helpReply)}`].filter(Boolean).join('<br>');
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
  let view = '', shop, orders = [], orderNext = 0, bills = null, kind = 'all', watching, returning, session = 0;
  let request, wanted; // a purchase to open in the shop, and one that waits for a top-up
  let retry; // the last top-up that failed, for the same request number
  let aim = false; // somebody came to type an amount
  const seen = new Map(); // what each view showed last, until the session ends
  const $ = sel => root.querySelector(sel);
  const panel = (title, body, extra = '') => `<section class="panel" data-key="${title}"><div class="panel__head"><h2 class="panel__title">${title}</h2>${extra}</div>${body}</section>`;
  const page = (title, body, extra = '') => `<div class="wrap page"><div class="page__head"><h1>${title}</h1>${extra}</div>${body}</div>`;

  function paint(html, remembered = html) {
    seen.set(view, remembered);
    remember(false);
    if (root.dataset.view === view) morph(root, html);
    else { root.dataset.view = view; root.innerHTML = html; }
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
  const paying = name => name === 'shop' || name === 'wallet';
  async function load(name, read, draw) {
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
      if (requests.isCurrent(task)) draw(data, task);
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
      <button type="button" class="btn ${days < 3 ? 'btn--primary' : ''}" data-renew="${esc(o.id)}" ${shop.paused ? 'disabled' : ''}>续费 ${price(product.price)}</button>
      ${other ? `<button type="button" class="link-btn" data-renew="${esc(other.id)}" ${shop.paused ? 'disabled' : ''}><span>续费其他账号</span><svg class="icon" aria-hidden="true"><use href="#i-chevron"></use></svg></button>` : ''}</div>`;
  }

  const views = {
    shop: () => load('shop', task => Promise.all([api.shop(task), ordersWith('active', task)]), ([data, list]) => {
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
      // The requested purchase opens once.
      const { id, plan, parent } = request || {}, asked = !!request;
      request = null;
      if (!asked || shop.paused || modal?.instanceId) return;
      const product = shop.products.find(p => id ? p.id === id : p.effect === 'exclusive_renew' && p.plan === plan);
      if (parent && (product?.effect !== 'exclusive_renew' || !renewable(orders, product.plan).some(o => o.id === parent))) {
        go('orders');
        return;
      }
      buy(product, parent);
    }),
    wallet: () => load('wallet', async task => {
      // Start together, but a slow order history must not hold up a payment.
      const history = readHistory(task), active = watching;
      const [w, data] = await Promise.all([api.wallet({}, task), api.shop(task)]);
      return { w, data, history, active };
    }, ({ w, data, history, active }) => {
      // What the page says about the balance is what a renewal reckons with.
      shop = { ...data, wallet: w.wallet };
      // A check may have confirmed expiry while this read was on its way.
      const topups = active?.expired ? markExpired(w.topups, active.no) : w.topups;
      const open = topups.find(payable);
      bills = { wallet: w.wallet, open, topups, entries: w.entries, more: w.entries.length === 50 ? w.entries.at(-1).id : 0 };
      useHistory(history);
      onMoney(w.wallet);
      drawBills({ fresh: true });
      retry = null;
      const input = $('#topup-amount');
      if (wanted && input && (!input.value || input.value === wanted.filled)) {
        input.value = wanted.filled = (Math.max(wanted.short, data.topupMin) / 100).toFixed(2);
      }
      if (aim) { aim = false; input?.focus(); }
      if (open) watch(open);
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

  function readHistory(task) {
    const history = { task };
    history.read = api.orders({ limit: 100 }, task).then(list => { history.list = list; },
      err => { if (err.status !== 401) history.list = null; });
    return history;
  }

  function useHistory(history) {
    const { task } = history;
    // Orders carry actions, so none are offered before they were read.
    const applyOrders = () => {
      const { list } = history;
      bills.partial = list === null;
      bills.loading = list === undefined ? task : null;
      orders = list?.orders || []; orderNext = list?.next || 0;
    };
    applyOrders();
    if (bills.loading) history.read.then(() => {
      if (!requests.isCurrent(task)) return;
      applyOrders();
      drawBills();
    });
  }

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

  function drawBills({ fresh = false } = {}) {
    const w = bills.wallet, { topups, entries, more } = bills;
    const rows = { all: () => entries.map(entryRow), orders: () => orders.map(orderRow), topups: () => topups.map(topupRow), rebates: () => entries.filter(e => e.kind.startsWith('rebate')).map(entryRow) }[kind]();
    const rest = kind === 'orders' ? !!orderNext : kind === 'topups' ? false : !!more;
    const next = !rest ? '' : `<div class="shop-more"><button type="button" class="btn" ${kind === 'orders' ? 'data-more-orders' : `data-more-entries="${more}"`}>更早的记录</button></div>`;
    const history = `<div class="segmented" id="bill-kinds" role="group" aria-label="记录种类" data-key="kinds">${kinds.map(([id, name]) => `<button type="button" class="segmented__item${id === kind ? ' is-active' : ''}" aria-pressed="${id === kind}" data-key="${id}" data-bills="${id}">${name}</button>`).join('')}</div>
      ${bills.partial ? '<div class="banner banner--warn" role="alert" data-key="partial"><div class="banner__body">订单暂时读不到<button type="button" class="btn btn--sm" data-reload>重试</button></div></div>' : ''}<div id="bill-list" data-key="list">${rows.length ? byMonth(rows, !rest) : kind === 'orders' && bills.loading ? '<div class="empty is-late" role="status">载入中…</div>' : kind === 'orders' && bills.partial ? '' : `<div class="empty"><div class="empty__title">${{ orders: '还没有订单', topups: '还没有充值', rebates: '还没有返利' }[kind] || '还没有记录'}</div>${kind === 'orders' || kind === 'all' ? '<button type="button" class="btn" data-go="shop">去商店</button>' : ''}</div>`}${next}</div>`;
    const page = status => `<div class="band" data-key="money"><div class="wrap lead lead--money"><div><div class="lead__label">余额</div><h1 class="lead__sum num">${yuan(w.cash + w.bonus)}</h1>${w.bonus ? `<div class="lead__note">其中返利 ${yuan(w.bonus)}</div>` : ''}</div>
        ${shop.canTopup ? `<form class="topup" id="topup-form" novalidate><div class="field"><label class="field__label" for="topup-amount">充值金额（元）</label>
          <input class="input num" id="topup-amount" inputmode="decimal" autocomplete="off" placeholder="${plainRange(shop)}" ${shop.paused ? 'disabled' : ''}></div>
          <button type="submit" class="btn btn--primary btn--lg" ${shop.paused ? 'disabled' : ''}>支付宝充值</button><div class="form-error" id="topup-error" role="alert" hidden></div><p class="topup__note">余额不能提现</p></form>`
          : '<p class="lead__note">在线充值还没开通，请联系管理员加款</p>'}</div>
        <div class="wrap" id="topup-status" aria-live="polite">${status}</div></div>
      ${paused()}<div class="wrap home home--bills">${history}</div>`;
    // The next visit starts without the payment that is open now.
    if (fresh) paint(page(bills.open ? waiting(bills.open) : ''), page(''));
    else {
      // Filters, pagination and late orders must leave the live form and its feedback alone.
      seen.set(view, page(''));
      morph($('.home--bills'), history);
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
    open(p.effect === 'exclusive_renew' ? '续费' : '确认购买', `<form class="form-stack" id="buy-form">
      <div class="shop-what"><strong>${esc(p.name)}</strong>${p.days ? `<span>${p.days} 天</span>` : ''}</div>
      ${choices.length ? `<div class="field"><label class="field__label" for="buy-parent">续费的账号</label><select class="select" id="buy-parent">${choices.map(o =>
        `<option value="${esc(o.id)}" ${o.id === parent ? 'selected' : ''}>${esc(o.cardEmail || o.name)} · ${esc(fmtDateTime(o.endsAt))} 到期</option>`).join('')}</select></div>` : ''}
      <dl class="shop-sum">${waits ? `<div><dt>交付</dt><dd>补货后交付</dd></div>` : ''}<div><dt>价格</dt><dd class="num">${yuan(p.price)}</dd></div><div><dt>账户余额</dt><dd class="num">${yuan(have)}</dd></div>
        <div><dt>${pay ? '支付宝支付' : short > 0 ? '还差' : '付款后余额'}</dt><dd class="num">${yuan(pay || Math.abs(short))}</dd></div>${pay > short && short > 0 ? `<div><dt>多付的进余额</dt><dd class="num">${yuan(pay - short)}</dd></div>` : ''}</dl></form>`,
    `<button type="button" class="btn" data-modal-cancel>取消</button>${short > 0
      ? `<button type="${pay ? 'button' : 'submit'}" ${pay ? 'id="buy-topup"' : 'form="buy-form"'} class="btn ${pay ? '' : 'btn--primary'}">${shop.canTopup ? '去充值' : '余额不足'}</button>${pay ? `<button type="submit" form="buy-form" class="btn btn--primary">支付宝支付 ${yuan(pay)}</button>` : ''}`
      : `<button type="submit" form="buy-form" class="btn btn--primary">付款 ${yuan(p.price)}</button>`}`, trigger);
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
    // Open during the click, or the browser blocks it.
    let page = null, made;
    try { page = window.open('about:blank', '_blank'); } catch { /* the wallet shows a link */ }
    const send = async () => { made = await api.createTopup(body); };
    const paid = () => { wanted = null; go('wallet', { paid: true }); };
    const result = await modal.runPending(send, { message: '正在打开支付宝…', async verify(task) {
      try {
        await send();
        if (modal.isCurrent(task)) paid();
        return { adopted: true, committed: true };
      } catch (err) {
        return { adopted: err.status >= 400 && err.status < 500 && err.status !== 408, committed: false };
      }
    } });
    if (result?.ok && made) {
      if (page && !page.closed) page.location.replace(made.payUrl);
      paid();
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
    open('取消订单', `<form id="cancel-form"><p>取消「${esc(o.name)}」，${yuan(o.cash + o.bonus)} 全额退回余额。</p></form>`,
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

  // --- Topping up ---

  const payable = t => t.status === 'pending' && Date.parse(t.expiresAt) > now();

  async function startTopup(form) {
    const button = form.querySelector('[type="submit"]'), error = $('#topup-error');
    if (button.disabled) return;
    const owner = session, shown = bills;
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
    try {
      const { topup, payUrl } = await api.createTopup(retry);
      if (owner !== session) { page?.close(); return; }
      // Retrying the same number can return a payment that has already ended.
      const pending = payable(topup), current = form.isConnected && shown === bills;
      // A later wallet read may already offer another payment, or none at all.
      const canOpen = current || (offered() && watching.no === topup.no);
      if (!pending || !canOpen) page?.close();
      else if (page && !page.closed) page.location.replace(payUrl);
      if (current) {
        retry = null;
        // An earlier wallet read predates this payment. Orders may still come.
        if (!requests.isCurrent(bills.loading)) {
          // A refresh already cancelled our history. Replace just that read.
          if (bills.loading) useHistory(readHistory(requests.next('wallet')));
          else requests.abort();
        }
        if (pending) watch(topup);
        else if (topup.status === 'expired' || topup.status === 'pending') expire(topup.no);
        else if (!settle(topup)) views.wallet();
      } else if (view === 'wallet') {
        // A refresh keeps this form and its purchase. A new visit does not.
        if (form.isConnected && wanted) {
          const known = bills.topups.find(t => t.no === topup.no);
          const latest = ['paid', 'refunding', 'refunded'].includes(known?.status) ? known : topup;
          if (settle(latest)) return;
        }
        views.wallet();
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

  const waiting = t => `<div class="banner banner--info"><div class="banner__body">等待付款 ${yuan(t.amount)}，${t.purchase ? `用于购买「${esc(t.purchase.name)}」，` : ''}${esc(fmtDateTime(t.expiresAt))} 前有效
      <div class="toolbar"><a class="btn btn--sm btn--primary" href="/pay/${esc(t.no)}" target="_blank" rel="noopener">打开付款页</a>
      <button type="button" class="btn btn--sm" data-check-topup="${esc(t.no)}">我已付款</button></div></div></div>`;

  function stopWatching() {
    clearTimeout(watching?.timer);
    clearTimeout(watching?.again);
    watching = null;
    returning = false;
  }

  // The payment on screen is over.
  function clearPayment(html = '') {
    stopWatching();
    if (bills) bills.open = null;
    if ($('#topup-status')) morph($('#topup-status'), html);
  }
  const markExpired = (list, no) => list.map(t => t.no === no && t.status === 'pending' ? { ...t, status: 'expired' } : t);
  function expire(no = watching.no) {
    if (watching?.no === no) watching.expired = true;
    bills.topups = markExpired(bills.topups, no);
    clearPayment('<div class="banner banner--info"><div class="banner__body">这笔充值已超时。如果已经付款，仍会自动到账，请稍后刷新。</div></div>');
    if (kind === 'topups' && $('.home--bills')) drawBills();
  }

  function watch(t) {
    if (watching && watching.no !== t.no) stopWatching();
    const active = watching ??= { no: t.no };
    if (!$('#topup-status')) return;
    bills.open = t;
    morph($('#topup-status'), waiting(t));
    if (active.timer) return;
    const poll = async () => {
      let latest;
      try { latest = await api.topup(t.no); } catch (err) { if (err.status === 401) return; }
      if (watching !== active || (latest && settle(latest))) return;
      if (latest?.status === 'expired') { expire(); return; }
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
    if (t.status === 'expired') { expire(); return; }
    if (manual) toast(t.status === 'paid' ? '付款已到账，正在下单' : '还没有查到付款，请稍候再试', '');
    return t;
  }

  function settle(t) {
    if (t.status !== 'paid' || t.purchase?.status === 'waiting') return false;
    clearPayment();
    if (t.purchase) {
      const placed = t.purchase.status === 'placed';
      toast(placed ? `付款成功，${purchaseNote(t)}` : purchaseNote(t), placed ? 'success' : 'error');
      go(placed ? 'orders' : 'wallet');
      if (placed) refresh();
      return true;
    }
    toast(`充值 ${yuan(t.amount)} 已到账`, 'success');
    // Back to what the money was for. Paying still needs a click.
    if (wanted) go('shop', { id: wanted.id, parent: wanted.parent });
    else if (view === 'wallet') views.wallet();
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
    else if (d.bills) { kind = d.bills; drawBills(); }
    else if ('reload' in d) views[view]();
    else if (d.buy) buy(shop.products.find(p => p.id === d.buy));
    else if (d.renew) buy(shop.products.find(p => p.effect === 'exclusive_renew' && p.plan === orders.find(o => o.id === d.renew)?.plan), d.renew);
    else if (d.cancelOrder) cancelOrder(orders.find(o => o.id === d.cancelOrder));
    else if (d.help) requestHelp(orders.find(o => o.id === d.help));
    else if (d.copy) copyFrom(btn, d.copy);
    else if ('moreOrders' in d || d.moreEntries || d.checkTopup || 'endSessions' in d) {
      const at = view, shown = bills, owner = session; // only a new wallet read replaces the bills
      setBusy(btn, true, '载入中…');
      try {
        if ('moreOrders' in d) {
          const page = await api.orders({ before: orderNext });
          if (owner !== session || view !== at || !btn.isConnected) return;
          if (bills !== shown) { views[view](); return; }
          orders = orders.concat(page.orders); orderNext = page.next;
          drawBills();
        } else if (d.moreEntries) {
          const page = await api.wallet({ before: d.moreEntries });
          if (owner !== session || view !== at || !btn.isConnected) return;
          if (bills !== shown) { views[view](); return; }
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
      const enters = name === 'orders' || view !== name || !!purchase?.short || !!purchase?.paid;
      if (name === 'orders') name = 'wallet';
      if (enters) { stopWatching(); delete root.dataset.view; }
      if (purchase || enters) request = name === 'shop' ? purchase : null;
      if (name === 'shop') wanted = null;
      else if (purchase?.short) wanted = purchase;
      aim = name === 'wallet' && !!(purchase?.short || purchase?.topup);
      view = name;
      views[name]();
    },
    hide() { remember(false); request = null; view = ''; stopWatching(); requests.abort(); root.replaceChildren(); delete root.dataset.view; },
    /** The page is looked at again. */
    back() {
      if (offered()) lookUp();
      else if (view === 'wallet') returning = true;
    },
    /** Opens the renewal of this order. Paying still needs a click. */
    renew(order) { go('shop', { plan: order.plan, parent: order.id }); },
    reset() { session++; asked.clear(); this.hide(); wanted = retry = null; aim = false; orderNext = 0; bills = null; kind = 'all'; seen.clear(); shop = undefined; orders = []; },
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
